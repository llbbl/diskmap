package rusttargets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
)

type fixture struct {
	t    *testing.T
	base string // holds everything below
	src  string // folder with projects
	ext  string // fake external drive
	cfg  *config.Config
	out  bytes.Buffer
	*runner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	// Resolved because the macOS temp folder is behind a symlink, and discovery reports real paths.
	base, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	f := &fixture{t: t, base: base, src: filepath.Join(base, "src"), ext: filepath.Join(base, "ext")}
	for _, dir := range []string{f.src, f.ext, filepath.Join(base, "data"), filepath.Join(base, "conf")} {
		must(t, os.MkdirAll(dir, 0o755))
	}
	t.Setenv("HOME", f.src)
	f.cfg = &config.Config{
		Path:    filepath.Join(base, "conf", "config.toml"),
		DataDir: filepath.Join(base, "data"),
		Destinations: map[string]config.Destination{
			"external": {Root: f.ext, RustTargets: filepath.Join(f.ext, "rust")},
		},
	}
	f.runner = f.newRunner(f.cfg)
	return f
}

// newRunner stubs only what depends on the machine the tests run on.
func (f *fixture) newRunner(cfg *config.Config) *runner {
	f.t.Helper()
	r, err := newRunner(cfg, &f.out)
	must(f.t, err)
	r.mounted = func(string) (bool, error) { return true, nil }
	r.free = func(string) (int64, error) { return 1 << 40, nil }
	return r
}

// repo turns a folder below src into the root of a git repo.
func (f *fixture) repo(rel string) {
	f.t.Helper()
	must(f.t, os.MkdirAll(filepath.Join(f.src, rel, ".git"), 0o755))
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, []byte(body), 0o644))
}

// project creates a Cargo project with a target folder that has the features a copy can lose.
func (f *fixture) project(rel string) string {
	f.t.Helper()
	dir := filepath.Join(f.src, rel)
	target := filepath.Join(dir, "target")
	write(f.t, filepath.Join(dir, "Cargo.toml"), "[package]\n")
	write(f.t, filepath.Join(target, "CACHEDIR.TAG"), "Signature: 8a477f597d28d172789f06886806bc55\n")
	bin := filepath.Join(target, "debug", "deps", "app-123")
	write(f.t, bin, strings.Repeat("binary "+rel, 5000))
	must(f.t, os.Chmod(bin, 0o755))
	must(f.t, os.Link(bin, filepath.Join(target, "debug", "app")))
	must(f.t, os.Symlink("deps/app-123", filepath.Join(target, "debug", "latest")))
	ro := filepath.Join(target, "debug", "readonly")
	write(f.t, filepath.Join(ro, "file"), "read-only")
	must(f.t, os.Chmod(filepath.Join(ro, "file"), 0o444))
	stamp := time.Unix(1700000000, 123456789)
	for _, p := range []string{bin, filepath.Join(ro, "file"), ro} {
		must(f.t, os.Chtimes(p, stamp, stamp))
	}
	must(f.t, os.Chmod(ro, 0o555))
	f.t.Cleanup(func() {
		// t.TempDir can't delete read-only folders.
		_ = filepath.WalkDir(f.base, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})
	return dir
}

func (f *fixture) snapshot(root string) map[string]entry {
	f.t.Helper()
	entries, _, err := scan(root)
	must(f.t, err)
	return entries
}

type crash struct{ step string }

// dieAt runs the move and kills it at the nth occurrence of a step, skipping all error handling.
func (f *fixture) dieAt(step string, n int) {
	f.t.Helper()
	f.step = func(name string) {
		if name == step {
			if n--; n == 0 {
				panic(crash{step})
			}
		}
	}
	defer func() {
		f.t.Helper()
		f.step = func(string) {}
		if got, ok := recover().(crash); !ok || got.step != step {
			f.t.Fatalf("run did not reach step %q", step)
		}
	}()
	_ = f.run([]string{f.src}, true)
}

func (f *fixture) apply() error { return f.run([]string{f.src}, true) }

func (f *fixture) logged(log string) []record {
	f.t.Helper()
	data, err := os.ReadFile(log)
	must(f.t, err)
	var recs []record
	for line := range bytes.Lines(data) {
		var rec record
		must(f.t, json.Unmarshal(line, &rec))
		recs = append(recs, rec)
	}
	return recs
}

// assertMoved checks the end state of a single completed move.
func (f *fixture) assertMoved(dir, dest string, want map[string]entry) {
	f.t.Helper()
	target, old := paths(dir)
	if link, err := os.Readlink(target); err != nil || link != dest {
		f.t.Errorf("target links to %q (%v), want %q", link, err, dest)
	}
	if got := f.snapshot(dest); !maps.Equal(got, want) {
		f.t.Errorf("copy differs from the original:\n got %v\nwant %v", got, want)
	}
	for _, leftover := range []string{old, f.staged(filepath.Base(dest))} {
		if exists(leftover) {
			f.t.Errorf("%s was left behind", leftover)
		}
	}
	for _, log := range f.logs {
		n := 0
		for _, rec := range f.logged(log) {
			if rec.Source == target && rec.Dest == dest {
				n++
				if rec.Files != 5 || rec.Bytes == 0 || rec.ID == "" || rec.Time.IsZero() {
					f.t.Errorf("incomplete record: %+v", rec)
				}
			}
		}
		if n != 1 {
			f.t.Errorf("%s has %d lines for this move, want 1", log, n)
		}
	}
}

func TestDiscover(t *testing.T) {
	f := newFixture(t)
	f.project("one")
	f.project("workspace")
	write(t, filepath.Join(f.src, "workspace", "member", "Cargo.toml"), "[package]\n")
	f.project("a/app")
	f.repo("a/app")
	f.project("b/App")
	f.repo("b/App")
	f.project("secret/hidden")
	f.project("secretive")
	f.project("one/node_modules/dep")
	f.project("one/target/package/nested")
	write(t, filepath.Join(f.src, "untagged", "Cargo.toml"), "")
	write(t, filepath.Join(f.src, "untagged", "target", "notes"), "not cargo's")
	write(t, filepath.Join(f.src, "notrust", "target", "CACHEDIR.TAG"), "")
	interrupted := f.project("interrupted")
	target, old := paths(interrupted)
	must(t, os.Rename(target, old))
	must(t, os.Symlink(f.src, filepath.Join(f.src, "loop")))
	f.exclude = []string{filepath.Join(f.src, "secret"), filepath.Join(f.base, "missing")}

	projects, err := f.discover([]string{f.src, filepath.Join(f.src, "one")})
	must(t, err)
	got := map[string]string{}
	for _, p := range projects {
		rel, _ := filepath.Rel(f.src, p.dir)
		dest, _, err := f.chooseDest(p)
		must(t, err)
		got[rel] = filepath.Base(dest)
	}
	if want := []string{"a/app", "b/App", "interrupted", "one", "secretive", "workspace"}; !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
		t.Fatalf("found %v, want %v", got, want)
	}
	for _, name := range []string{"one", "workspace", "interrupted", "secretive"} {
		if got[name] != name {
			t.Errorf("%s goes to %s", name, got[name])
		}
	}
	a, b := got["a/app"], got["b/App"]
	if len(a) != len("app-12345678") || len(b) != len(a) || strings.EqualFold(a, b) {
		t.Errorf("colliding names go to %q and %q", a, b)
	}
}

func TestDiscover_ExplicitPath(t *testing.T) {
	f := newFixture(t)
	outer := f.project("outer")
	f.project("outer/fuzz")
	projects, err := f.discover([]string{outer})
	must(t, err)
	if len(projects) != 1 || projects[0].dir != outer {
		t.Errorf("naming one project found %v", projects)
	}

	f.exclude = []string{f.src}
	projects, err = f.discover([]string{outer})
	must(t, err)
	if len(projects) != 0 {
		t.Errorf("a path inside an excluded folder found %v", projects)
	}
	if _, err := f.discover([]string{filepath.Join(f.src, "nope")}); err == nil {
		t.Error("a missing path was accepted")
	}
}

func TestDryRun_ReportsEveryStateAndChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.project("ready")
	target, old := paths(f.project("renamed"))
	must(t, os.Rename(target, old))
	target, old = paths(f.project("cleanup"))
	must(t, os.Rename(target, old))
	must(t, os.Symlink(filepath.Join(f.dest.RustTargets, "cleanup"), target))
	target, old = paths(f.project("conflict"))
	must(t, os.Rename(target, old))
	must(t, os.Mkdir(target, 0o755))
	target, _ = paths(f.project("foreign"))
	must(t, os.Rename(target, filepath.Join(f.base, "elsewhere")))
	must(t, os.Symlink(filepath.Join(f.base, "elsewhere"), target))

	before := f.snapshot(f.base)
	must(t, f.run([]string{f.src}, false))
	if !maps.Equal(before, f.snapshot(f.base)) {
		t.Error("the dry run changed the disk")
	}
	out := f.out.String()
	for _, want := range []string{
		"move ", "/ready/target -> ", "resume ", "/renamed/target.diskmap-old -> ",
		"finish ", "/cleanup/target.diskmap-old -> ", "/conflict/target exists next to",
		"/foreign/target links to", "3 target folders to move", "Dry run",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestApply_MovesAndPreserves(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, _ := paths(dir)
	want := f.snapshot(target)
	must(t, f.apply())
	dest := filepath.Join(f.dest.RustTargets, "app")
	f.assertMoved(dir, dest, want)

	// Read through the symlink, the way cargo does.
	bin, err := os.Stat(filepath.Join(target, "debug", "deps", "app-123"))
	must(t, err)
	hard, err := os.Stat(filepath.Join(target, "debug", "app"))
	must(t, err)
	if !os.SameFile(bin, hard) || bin.Sys().(*syscall.Stat_t).Nlink != 2 {
		t.Error("the hard link became a separate file")
	}
	if ns := bin.ModTime().UnixNano(); ns != 1700000000123456789 {
		t.Errorf("mtime = %d", ns)
	}
	if bin.Mode() != 0o755 {
		t.Errorf("mode = %v", bin.Mode())
	}
	ro, err := os.Stat(filepath.Join(target, "debug", "readonly"))
	must(t, err)
	if ro.ModTime().UnixNano() != 1700000000123456789 || ro.Mode().Perm() != 0o555 {
		t.Errorf("folder mtime or mode changed: %v %v", ro.ModTime(), ro.Mode())
	}

	before := f.snapshot(f.base)
	must(t, f.apply())
	if !maps.Equal(before, f.snapshot(f.base)) {
		t.Error("the second run changed something")
	}
}

func TestApply_ResumesAfterCrash(t *testing.T) {
	for _, tc := range []struct {
		step string
		n    int
	}{
		{"renamed", 1}, {"file", 2}, {"copied", 1}, {"placed", 1}, {"linked", 1}, {"logged", 1}, {"logged", 2},
	} {
		t.Run(fmt.Sprintf("%s-%d", tc.step, tc.n), func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, old := paths(dir)
			want := f.snapshot(target)
			f.dieAt(tc.step, tc.n)
			if !maps.Equal(want, f.snapshot(old)) {
				t.Fatal("the original was touched before the move was complete")
			}

			before := f.snapshot(f.base)
			must(t, f.run([]string{f.src}, false))
			if !maps.Equal(before, f.snapshot(f.base)) {
				t.Error("the dry run changed an interrupted move")
			}

			must(t, f.apply())
			f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
		})
	}
}

func TestApply_ResumesHalfFinishedRemoval(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, old := paths(dir)
	want := f.snapshot(target)
	f.dieAt("logged", 2)
	must(t, os.Remove(filepath.Join(old, "CACHEDIR.TAG")))
	must(t, os.RemoveAll(filepath.Join(old, "debug", "deps")))
	must(t, f.apply())
	f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
}

func TestApply_UnprovenCopyKeepsOriginal(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, old := paths(dir)
	want := f.snapshot(target)
	f.dieAt("linked", 1)
	must(t, os.Remove(filepath.Join(f.dest.RustTargets, "app", "CACHEDIR.TAG")))
	if err := f.apply(); err == nil {
		t.Error("no error for a copy that can't be confirmed")
	}
	if !maps.Equal(want, f.snapshot(old)) {
		t.Error("the original was changed")
	}
	for _, log := range f.logs {
		if len(f.logged(log)) != 0 {
			t.Errorf("%s has a line for an unconfirmed move", log)
		}
	}
}

func TestApply_ResumeKeepsHashedDestination(t *testing.T) {
	f := newFixture(t)
	dir := f.project("a/app")
	f.project("b/app")
	f.repo("a/app")
	f.repo("b/app")
	target, _ := paths(dir)
	want := f.snapshot(target)
	f.dieAt("file", 2)
	// Alone, this project has no name collision.
	must(t, f.run([]string{dir}, true))
	link, err := os.Readlink(target)
	must(t, err)
	if !strings.HasPrefix(filepath.Base(link), "app-") {
		t.Errorf("resumed into %s, not the hashed folder it started with", link)
	}
	f.assertMoved(dir, link, want)
}

func TestApply_VerificationFailureRestoresOriginal(t *testing.T) {
	const bin = "debug/deps/app-123"
	for name, damage := range map[string]func(partial string) error{
		"missing file": func(p string) error { return os.Remove(filepath.Join(p, "CACHEDIR.TAG")) },
		"extra file":   func(p string) error { return os.WriteFile(filepath.Join(p, "extra"), nil, 0o644) },
		"wrong size":   func(p string) error { return os.Truncate(filepath.Join(p, bin), 10) },
		"wrong mtime":  func(p string) error { return os.Chtimes(filepath.Join(p, bin), time.Now(), time.Now()) },
		"wrong mode":   func(p string) error { return os.Chmod(filepath.Join(p, bin), 0o600) },
		"wrong link": func(p string) error {
			link := filepath.Join(p, "debug", "latest")
			return errors.Join(os.Remove(link), os.Symlink("deps/other-1", link))
		},
		"split hard link": func(p string) error {
			from, to := filepath.Join(p, bin), filepath.Join(p, "debug", "app")
			info, err := os.Stat(from)
			return errors.Join(err, os.Remove(to), copyFile(from, to, info))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			target, old := paths(f.project("app"))
			f.project("later")
			want := f.snapshot(target)
			f.step = func(step string) {
				if step == "copied" {
					must(t, damage(filepath.Join(f.staged("app"), "data")))
				}
			}
			if err := f.apply(); err == nil || !strings.Contains(err.Error(), "restored") {
				t.Errorf("err = %v", err)
			}
			if !isDir(target) || exists(old) {
				t.Fatal("target was not restored")
			}
			if !maps.Equal(want, f.snapshot(target)) {
				t.Error("the original changed")
			}
			if later, _ := paths(filepath.Join(f.src, "later")); !isDir(later) {
				t.Error("the run went on after a failure")
			}

			f.step = func(string) {}
			must(t, f.apply())
			f.assertMoved(filepath.Join(f.src, "app"), filepath.Join(f.dest.RustTargets, "app"), want)
		})
	}
}

func TestApply_RecreatedTargetIsKept(t *testing.T) {
	for _, step := range []string{"renamed", "copied", "placed"} {
		t.Run(step, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, old := paths(dir)
			want := f.snapshot(target)
			f.step = func(name string) {
				if name == step {
					write(t, filepath.Join(target, "new"), "from a new build")
				}
			}
			check := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "both were kept") {
					t.Errorf("err = %v", err)
				}
				if data, _ := os.ReadFile(filepath.Join(target, "new")); string(data) != "from a new build" {
					t.Error("the recreated target was overwritten")
				}
				if !isDir(old) || !maps.Equal(want, f.snapshot(old)) {
					t.Error("the original was lost")
				}
			}
			check(f.apply())
			f.step = func(string) {}
			check(f.apply())

			// Once the user removes the new folder, the move completes.
			must(t, os.RemoveAll(target))
			must(t, f.apply())
			f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
		})
	}
}

func TestApply_RecreatedTargetDuringFailedCopy(t *testing.T) {
	f := newFixture(t)
	target, old := paths(f.project("app"))
	want := f.snapshot(target)
	f.step = func(name string) {
		if name == "copied" {
			// Empty, because rename(2) would silently replace an empty folder.
			must(t, os.Mkdir(target, 0o755))
			must(t, os.Remove(filepath.Join(f.staged("app"), "data", "CACHEDIR.TAG")))
		}
	}
	if err := f.apply(); err == nil || !strings.Contains(err.Error(), old) {
		t.Errorf("err = %v", err)
	}
	if len(f.snapshot(target)) != 1 || !maps.Equal(want, f.snapshot(old)) {
		t.Error("restoring replaced the recreated target")
	}
}

func TestApply_ExistingDestinationIsSkipped(t *testing.T) {
	f := newFixture(t)
	target, _ := paths(f.project("app"))
	other := filepath.Join(f.dest.RustTargets, "app", "other")
	write(t, other, "another project's")
	must(t, f.apply())
	if !isDir(target) || !exists(other) || !strings.Contains(f.out.String(), "log doesn't explain it") {
		t.Errorf("destination not left alone:\n%s", f.out.String())
	}
}

func TestApply_LogFailureKeepsOriginalUntilRerun(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, old := paths(dir)
	want := f.snapshot(target)
	f.step = func(name string) {
		if name == "linked" {
			must(t, os.Chmod(f.logs[1], 0o400))
		}
	}
	if err := f.apply(); err == nil {
		t.Error("no error for an unwritable log")
	}
	if !maps.Equal(want, f.snapshot(old)) {
		t.Error("the original was removed without both log lines")
	}
	f.step = func(string) {}
	must(t, os.Chmod(f.logs[1], 0o600))
	must(t, f.apply())
	f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
}

func TestEnsureLogged_AfterHalfWrittenLine(t *testing.T) {
	log := filepath.Join(t.TempDir(), "moves.jsonl")
	write(t, log, `{"id":"1","dest":"/d`)
	for range 2 {
		must(t, ensureLogged(log, record{ID: "1", Dest: "/d"}))
	}
	data, err := os.ReadFile(log)
	must(t, err)
	lines := strings.Split(string(data), "\n")
	recs, err := readLog(log)
	must(t, err)
	if len(lines) != 3 || lines[2] != "" || len(recs) != 1 || recs[0].ID != "1" {
		t.Errorf("log = %q", data)
	}
}

func TestApply_RefusesToStart(t *testing.T) {
	for name, breakIt := range map[string]func(f *fixture){
		"data_dir missing": func(f *fixture) { must(f.t, os.Remove(filepath.Join(f.base, "data"))) },
		"move already running": func(f *fixture) {
			// With its own config and logs, only the destination is shared.
			cfg := *f.cfg
			cfg.DataDir = filepath.Join(f.base, "data2")
			cfg.Path = filepath.Join(f.base, "conf2", "config.toml")
			must(f.t, os.Mkdir(cfg.DataDir, 0o755))
			must(f.t, os.Mkdir(filepath.Dir(cfg.Path), 0o755))
			other := f.newRunner(&cfg)
			must(f.t, other.pinRoot())
			lock, err := other.prepare()
			must(f.t, err)
			f.t.Cleanup(func() { _ = lock.Close() })
			// The refused run may create its own empty logs, so they exist already.
			for _, log := range f.logs {
				write(f.t, log, "")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.project("app")
			breakIt(f)
			before := f.snapshot(f.base)
			if err := f.apply(); err == nil {
				t.Error("the run started")
			}
			if !maps.Equal(before, f.snapshot(f.base)) {
				t.Error("the refused run changed the disk")
			}
		})
	}
}

func TestIsMounted(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	must(t, os.Symlink("/dev", link))
	for path, want := range map[string]bool{
		"/dev":                       true, // always its own filesystem on macOS
		dir:                          false,
		filepath.Join(dir, "nope"):   false,
		link:                         false,
		filepath.Join(dir, "a", "b"): false,
	} {
		if got, err := isMounted(path); err != nil || got != want {
			t.Errorf("isMounted(%s) = %v, %v", path, got, err)
		}
	}
}

func TestRun_ChecksTheRealMount(t *testing.T) {
	f := newFixture(t)
	target, _ := paths(f.project("app"))
	for _, apply := range []bool{false, true} {
		err := Run(f.cfg, []string{f.src}, apply, &f.out)
		if err == nil || !strings.Contains(err.Error(), "not mounted") {
			t.Errorf("apply=%v: err = %v", apply, err)
		}
	}
	if !isDir(target) || exists(f.dest.RustTargets) {
		t.Error("the refused run changed the disk")
	}
}

func TestApply_ResumeRejectsUnrelatedDestination(t *testing.T) {
	f := newFixture(t)
	target, old := paths(f.project("app"))
	want := f.snapshot(target)
	must(t, os.Rename(target, old))
	dest := filepath.Join(f.dest.RustTargets, "app")
	write(t, filepath.Join(dest, "other"), "another project's")
	before := f.snapshot(dest)
	if err := f.apply(); err == nil || !strings.Contains(err.Error(), "not a copy of this target") {
		t.Errorf("err = %v", err)
	}
	if !isDir(target) || exists(old) || !maps.Equal(want, f.snapshot(target)) {
		t.Error("the original was not put back")
	}
	if !maps.Equal(before, f.snapshot(dest)) {
		t.Error("the unrelated destination changed")
	}
}

func TestApply_EarlierCopyIsReportedAndKept(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, _ := paths(dir)
	must(t, f.apply())
	dest := filepath.Join(f.dest.RustTargets, "app")
	earlier := f.snapshot(dest)

	// What cargo clean and a new build leave behind.
	must(t, os.Remove(target))
	write(t, filepath.Join(target, "CACHEDIR.TAG"), "rebuilt")
	rebuilt := f.snapshot(target)
	for _, apply := range []bool{false, true} {
		f.out.Reset()
		must(t, f.run([]string{f.src}, apply))
		if !strings.Contains(f.out.String(), "this project's earlier copy") {
			t.Errorf("apply=%v: output:\n%s", apply, f.out.String())
		}
	}
	if !maps.Equal(earlier, f.snapshot(dest)) || !maps.Equal(rebuilt, f.snapshot(target)) {
		t.Fatal("a skipped project was changed")
	}

	must(t, removeTree(dest, nil))
	must(t, f.apply())
	if link, _ := os.Readlink(target); link != dest || !maps.Equal(rebuilt, f.snapshot(dest)) {
		t.Errorf("not moved after the earlier copy was deleted: %q", link)
	}
}

func TestProjectName(t *testing.T) {
	f := newFixture(t)
	f.repo("work/app")
	write(t, filepath.Join(f.src, "work", "tree", ".git"), "gitdir: elsewhere")
	for dir, want := range map[string]string{
		filepath.Join(f.src, "work", "app"):                   "app",
		filepath.Join(f.src, "work", "app", "src-tauri"):      "app-src-tauri",
		filepath.Join(f.src, "work", "app", "crates", "fuzz"): "app-crates-fuzz",
		filepath.Join(f.src, "work", "tree"):                  "tree",
		filepath.Join(f.src, "work", "loose", "demo"):         "work-loose-demo",
		filepath.Join(f.src, "demo"):                          "demo",
		"/opt/code/demo":                                      "opt-code-demo",
	} {
		if got := projectName(dir, f.src); got != want {
			t.Errorf("projectName(%s) = %q, want %q", dir, got, want)
		}
	}
}

func TestApply_LoggedNameOfAnotherProjectGetsHash(t *testing.T) {
	f := newFixture(t)
	first, second := f.project("a/app"), f.project("b/app")
	f.repo("a/app")
	f.repo("b/app")
	want := f.snapshot(filepath.Join(second, "target"))
	// One at a time, so neither run sees both projects.
	must(t, f.run([]string{first}, true))
	must(t, f.run([]string{second}, true))
	plain := filepath.Join(f.dest.RustTargets, "app")
	if link, _ := os.Readlink(filepath.Join(first, "target")); link != plain {
		t.Errorf("first project went to %q", link)
	}
	link, err := os.Readlink(filepath.Join(second, "target"))
	must(t, err)
	if !strings.HasPrefix(link, plain+"-") {
		t.Fatalf("second project went to %q", link)
	}
	f.assertMoved(second, link, want)
}

func TestDiscover_PathSpellingDoesNotMatter(t *testing.T) {
	f := newFixture(t)
	dir := f.project("Work/App")
	other := filepath.Join(f.src, "work", "app")
	if !exists(other) {
		t.Skip("case-sensitive filesystem")
	}
	link := filepath.Join(f.base, "link")
	must(t, os.Symlink(dir, link))
	projects, err := f.discover([]string{other, link})
	must(t, err)
	if len(projects) != 1 || projects[0].dir != dir || filepath.Base(projects[0].plain) != "Work-App" {
		t.Errorf("found %+v", projects)
	}
}

func TestApply_NotEnoughRoom(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, old := paths(dir)
	want := f.snapshot(target)
	_, size, err := scan(target)
	must(t, err)
	need := max(size.bytes, size.allocated) + roomMargin
	free := need - 1
	f.free = func(string) (int64, error) { return free, nil }
	f.step = func(name string) {
		if name == "renamed" {
			t.Error("the target was renamed before the room check")
		}
	}
	refused := func() {
		t.Helper()
		if err := f.apply(); err == nil || !strings.Contains(err.Error(), "not enough room") {
			t.Errorf("err = %v", err)
		}
		if !isDir(target) || exists(old) || !maps.Equal(want, f.snapshot(target)) {
			t.Error("the target was not left in place")
		}
	}
	refused()

	// An interrupted move that no longer fits gives the project its target back.
	must(t, os.Rename(target, old))
	refused()

	f.step = func(string) {}
	free = need
	must(t, f.apply())
	f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
}

func TestApply_ReportsStartAndFinish(t *testing.T) {
	f := newFixture(t)
	f.project("one")
	f.project("two")
	must(t, f.apply())
	var verbs []string
	for line := range strings.Lines(f.out.String()) {
		verbs = append(verbs, strings.Fields(line)[0])
	}
	if want := []string{"move", "done", "move", "done", "Moved"}; !slices.Equal(verbs, want) {
		t.Errorf("lines start with %v, want %v:\n%s", verbs, want, f.out.String())
	}
}
