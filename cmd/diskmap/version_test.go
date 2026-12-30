package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/buildinfo"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestVersion_NeedsNoSetup(t *testing.T) {
	base := t.TempDir()
	invalid := filepath.Join(base, "invalid.toml")
	if err := os.WriteFile(invalid, []byte("not = [toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("TERM", "")
	for _, conf := range []string{filepath.Join(base, "none", "config.toml"), invalid} {
		t.Setenv("DISKMAP_CONFIG", conf)
		for _, arg := range []string{"version", "--version"} {
			if out, stderr, code := diskmap(t, arg); out != "dev\n" || stderr != "" || code != 0 {
				t.Errorf("%s with %s: exit code %d, printed %q, stderr %q", arg, filepath.Base(conf), code, out, stderr)
			}
			if out, stderr, code := diskmap(t, arg, "extra"); out != "" || stderr != "diskmap: usage: "+usageVersion+"\n" || code != 1 {
				t.Errorf("%s extra: exit code %d, printed %q, stderr %q", arg, code, out, stderr)
			}
		}
	}
}

func packaged(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "../../scripts/package.sh", args...).CombinedOutput()
	return string(out), err
}

func TestPackage_Refuses(t *testing.T) {
	dir := t.TempDir()
	for _, version := range []string{"", "v1.2.3", "1.2", "1.2.3.4", "1.2.3-rc1", "01.2.3", "1.2.x", "1.2.3\n", "../1.2.3"} {
		if out, err := packaged(t, version, dir); err == nil || !strings.HasPrefix(out, "The version must be") {
			t.Errorf("%q: err = %v, printed %q", version, err, out)
		}
	}
	for _, name := range []string{"diskmap_1.2.3_linux_arm64.tar.gz", "checksums.txt"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("earlier"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := packaged(t, "1.2.3", dir); err == nil || !strings.Contains(out, name+" exists already") {
			t.Errorf("err = %v, printed %q", err, out)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || string(readFile(t, filepath.Join(dir, name))) != "earlier" {
			t.Errorf("err = %v, the folder has %v", err, entries)
		}
	}
	dir = t.TempDir()
	if err := os.Symlink("nowhere", filepath.Join(dir, "checksums.txt")); err != nil {
		t.Fatal(err)
	}
	if out, err := packaged(t, "1.2.3", dir); err == nil || !strings.Contains(out, "checksums.txt exists already") {
		t.Errorf("a dangling link: err = %v, printed %q", err, out)
	}
}

// It builds diskmap for every target, so only `just package-check` runs it.
func TestPackage_Archives(t *testing.T) {
	if os.Getenv("DISKMAP_PACKAGE_CHECK") == "" {
		t.Skip("run it with: just package-check")
	}
	const version = "98.76.54"
	dir := t.TempDir()
	// None of these may reach the programs.
	t.Setenv("GOFLAGS", "-cover")
	t.Setenv("GOARM64", "v9.0")
	t.Setenv("GOAMD64", "v3")
	if out, err := packaged(t, version, dir); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	var checksums strings.Builder
	for _, target := range []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"} {
		name := "diskmap_" + version + "_" + target + ".tar.gz"
		packed := readFile(t, filepath.Join(dir, name))
		fmt.Fprintf(&checksums, "%x  %s\n", sha256.Sum256(packed), name)

		raw, held := unpacked(t, packed)
		for _, s := range []string{repo, home} {
			if bytes.Contains(raw, []byte(s)) {
				t.Errorf("%s contains %q", name, s)
			}
		}
		config, levelKey, level := "config.example.toml", "GOARM64", "v8.0"
		if strings.HasPrefix(target, "linux") {
			config = "config.linux.example.toml"
		}
		if strings.HasSuffix(target, "amd64") {
			levelKey, level = "GOAMD64", "v1"
		}
		if !bytes.Equal(held["config.example.toml"], readFile(t, "../../"+config)) {
			t.Errorf("%s has another config.example.toml", name)
		}
		info, err := buildinfo.Read(bytes.NewReader(held["diskmap"]))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		built := map[string]string{}
		for _, s := range info.Settings {
			built[s.Key] = s.Value
		}
		if built["GOOS"]+"_"+built["GOARCH"] != target || built["CGO_ENABLED"] != "0" || built[levelKey] != level ||
			built["-trimpath"] != "true" || built["-cover"] != "" || built["vcs.revision"] != "" {
			t.Errorf("%s was built with %v", name, built)
		}
		if target == runtime.GOOS+"_"+runtime.GOARCH {
			program := filepath.Join(t.TempDir(), "diskmap")
			if err := os.WriteFile(program, held["diskmap"], 0o700); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.CommandContext(t.Context(), program, "version").CombinedOutput(); err != nil || string(out) != version+"\n" {
				t.Errorf("%s: err = %v, printed %q", name, err, out)
			}
		}
	}
	if got := string(readFile(t, filepath.Join(dir, "checksums.txt"))); got != checksums.String() {
		t.Errorf("checksums.txt is\n%swant\n%s", got, &checksums)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 5 {
		t.Errorf("err = %v, the folder has %v", err, entries)
	}
}

// unpacked returns the whole tar file, and the contents of the files in it by name.
func unpacked(t *testing.T, packed []byte) (raw []byte, held map[string][]byte) {
	t.Helper()
	zipped, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	if raw, err = io.ReadAll(zipped); err != nil {
		t.Fatal(err)
	}
	held = map[string][]byte{}
	var list []string
	for r := tar.NewReader(bytes.NewReader(raw)); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, fmt.Sprintf("%c %o %d:%d %s:%s %s %s", h.Typeflag, h.Mode, h.Uid, h.Gid, h.Uname, h.Gname, h.ModTime.UTC().Format("2006-01-02T15:04:05"), h.Name))
		if held[h.Name], err = io.ReadAll(r); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"0 755 0:0 root:root 2000-01-01T00:00:00 diskmap", "0 644 0:0 root:root 2000-01-01T00:00:00 config.example.toml"}
	if !slices.Equal(list, want) {
		t.Errorf("the archive holds %q, want %q", list, want)
	}
	return raw, held
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
