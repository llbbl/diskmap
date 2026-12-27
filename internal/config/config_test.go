package config

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoad_LookupOrder(t *testing.T) {
	base := t.TempDir()
	env := filepath.Join(base, "custom.toml")
	xdg := filepath.Join(base, "xdg")
	write(t, env, `data_dir = "/from-env"`)
	write(t, filepath.Join(xdg, "diskmap", "config.toml"), `data_dir = "/from-xdg"`)
	write(t, filepath.Join(base, ".config", "diskmap", "config.toml"), `data_dir = "/from-home"`)
	t.Setenv("HOME", base)

	for _, tc := range []struct{ name, env, xdg, want string }{
		{"DISKMAP_CONFIG first", env, xdg, "/from-env"},
		{"then XDG_CONFIG_HOME", "", xdg, "/from-xdg"},
		{"then ~/.config", "", "", "/from-home"},
		{"missing DISKMAP_CONFIG file is an error", filepath.Join(base, "nope.toml"), xdg, ""},
		{"missing XDG file is an error", "", filepath.Join(base, "nope"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DISKMAP_CONFIG", tc.env)
			t.Setenv("XDG_CONFIG_HOME", tc.xdg)
			cfg, err := Load()
			if tc.want == "" {
				if err == nil {
					t.Fatalf("fell back to %s", cfg.Path)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DataDir != tc.want {
				t.Errorf("data_dir = %q, want %q", cfg.DataDir, tc.want)
			}
		})
	}
}

func TestLoad_ExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	write(t, path, `
data_dir = "~/data"
[scan]
roots = ["~/scan"]
exclude = ["~", "/abs/", "~/a/b"]
[destinations.ext]
root = "~/ext"
rust_targets = "~/ext/rust"
volume_uuid = "some-uuid"
`)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	dest, err := cfg.RustTargets()
	if err != nil {
		t.Fatal(err)
	}
	got := append([]string{cfg.DataDir, dest.Root, dest.RustTargets, dest.VolumeUUID, cfg.Scan.Roots[0]}, cfg.Scan.Exclude...)
	want := []string{home + "/data", home + "/ext", home + "/ext/rust", "some-uuid", home + "/scan", home, "/abs", home + "/a/b"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("path %d = %q, want %q", i, got[i], want[i])
		}
	}

	for _, bad := range []string{"relative/dir", "~other/dir"} {
		write(t, path, `data_dir = "`+bad+`"`)
		if _, err := Load(); err == nil {
			t.Errorf("data_dir %q was accepted", bad)
		}
	}
}

func TestLoad_ExampleConfig(t *testing.T) {
	t.Setenv("DISKMAP_CONFIG", "../../config.example.toml")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.RustTargets(); err != nil {
		t.Error(err)
	}
}

func TestRustTargets_RejectsUnusableDestinations(t *testing.T) {
	ok := Destination{Root: "/ext", RustTargets: "/ext/rust"}
	for name, dests := range map[string]map[string]Destination{
		"none":         {"nas": {Root: "/nas"}},
		"two":          {"a": ok, "b": ok},
		"outside root": {"a": {Root: "/ext", RustTargets: "/extra/rust"}},
		"no root":      {"a": {RustTargets: "/ext/rust"}},
	} {
		if _, err := (&Config{Destinations: dests}).RustTargets(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoad_OneFilesystemUnlessTurnedOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	for body, want := range map[string]bool{"": true, "[scan]\none_filesystem = true": true, "[scan]\none_filesystem = false": false} {
		write(t, path, body)
		if cfg, err := Load(); err != nil || cfg.Scan.OneFilesystem != want {
			t.Errorf("%q: %v, %v, want %v", body, cfg, err, want)
		}
	}
}
