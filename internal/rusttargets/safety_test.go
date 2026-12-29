package rusttargets

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
)

// staged is where a move to the destination called name is prepared.
func (f *fixture) staged(name string) string {
	return filepath.Join(f.dest.RustTargets, ".diskmap-staging", name)
}

// ownerJSON is the owner file of a move of folder that is or was at source.
func (f *fixture) ownerJSON(source, folder string) string {
	f.t.Helper()
	ino, born, err := identity(folder)
	must(f.t, err)
	out, err := json.Marshal(map[string]string{
		"source": source,
		"id":     fmt.Sprintf("%x-%x", ino, born),
	})
	must(f.t, err)
	return string(out)
}

func (f *fixture) assertUnchanged(what, path string, want map[string]entry) {
	f.t.Helper()
	if !isDir(path) {
		f.t.Errorf("%s is gone from %s", what, path)
	} else if !maps.Equal(want, f.snapshot(path)) {
		f.t.Errorf("%s changed", what)
	}
}

func (f *fixture) assertNoSuccess() {
	f.t.Helper()
	if out := f.out.String(); strings.Contains(out, "done ") || strings.Contains(out, "Moved ") && !strings.Contains(out, "Moved 0 ") {
		f.t.Errorf("success was reported:\n%s", out)
	}
}

func appendTo(t *testing.T, path, body string) {
	t.Helper()
	w, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	_, err = w.WriteString(body)
	must(t, err)
	must(t, w.Close())
}

func TestApply_DestinationNamedLikeAPartialSurvives(t *testing.T) {
	f := newFixture(t)
	first := f.project("app.diskmap-partial")
	target, _ := paths(first)
	want := f.snapshot(target)
	must(t, f.run([]string{first}, true))
	must(t, f.run([]string{f.project("app")}, true))
	f.assertMoved(first, filepath.Join(f.dest.RustTargets, "app.diskmap-partial"), want)
}

func TestApply_OldStylePartialIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	partial := filepath.Join(f.dest.RustTargets, "app.diskmap-partial")
	write(t, filepath.Join(partial, "keep"), "unknown")
	before := f.snapshot(partial)
	f.project("app")
	must(t, f.apply())
	f.assertUnchanged("the old-style partial", partial, before)
}

func TestApply_UnknownStagingStopsTheProject(t *testing.T) {
	for name, fill := range map[string]func(f *fixture, entry, target, folder string){
		"no owner file": func(f *fixture, entry, _, _ string) {},
		"broken owner file": func(f *fixture, entry, _, _ string) {
			write(f.t, filepath.Join(entry, "owner.json"), "{")
		},
		"another project's": func(f *fixture, entry, target, folder string) {
			write(f.t, filepath.Join(entry, "owner.json"), f.ownerJSON(target+"2", folder))
		},
		"an earlier target of this project": func(f *fixture, entry, target, _ string) {
			write(f.t, filepath.Join(entry, "owner.json"), f.ownerJSON(target, f.src))
		},
		"unknown file next to the copy": func(f *fixture, entry, target, folder string) {
			write(f.t, filepath.Join(entry, "owner.json"), f.ownerJSON(target, folder))
			write(f.t, filepath.Join(entry, "notes"), "unknown")
		},
		"symlink to a matching entry": func(f *fixture, entry, target, folder string) {
			write(f.t, filepath.Join(entry, "owner.json"), f.ownerJSON(target, folder))
			must(f.t, os.Rename(entry, entry+"-real"))
			must(f.t, os.Symlink(entry+"-real", entry))
		},
	} {
		for _, interrupted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/interrupted=%v", name, interrupted), func(t *testing.T) {
				f := newFixture(t)
				target, old := paths(f.project("app"))
				want := f.snapshot(target)
				folder := target
				if interrupted {
					must(t, os.Rename(target, old))
					folder = old
				}
				write(t, filepath.Join(f.staged("app"), "data", "keep"), "unknown")
				fill(f, f.staged("app"), target, folder)
				before := f.snapshot(f.dest.RustTargets)

				if err := f.apply(); err == nil || !strings.Contains(err.Error(), f.staged("app")) {
					t.Errorf("err = %v", err)
				}
				f.assertUnchanged("the unknown copy", f.dest.RustTargets, before)
				f.assertUnchanged("the original", target, want)
				f.assertNoSuccess()
			})
		}
	}
}

func TestApply_StagingOutsideRootIsKept(t *testing.T) {
	f := newFixture(t)
	target, _ := paths(f.project("app"))
	want := f.snapshot(target)
	outside := filepath.Join(f.base, "outside")
	write(t, filepath.Join(outside, "app", "owner.json"), f.ownerJSON(target, target))
	write(t, filepath.Join(outside, "app", "data", "keep"), "not ours")
	must(t, os.Mkdir(f.dest.RustTargets, 0o755))
	must(t, os.Symlink(outside, filepath.Dir(f.staged("app"))))
	before := f.snapshot(outside)
	if err := f.apply(); err == nil {
		t.Error("a staging folder outside the root was accepted")
	}
	f.assertUnchanged("the outside folder", outside, before)
	f.assertUnchanged("the original", target, want)
}

func TestApply_OwnStagingIsDiscarded(t *testing.T) {
	for name, fill := range map[string]func(f *fixture, entry, target, old string){
		"half a copy": func(f *fixture, entry, target, old string) {
			write(f.t, filepath.Join(entry, "owner.json"), f.ownerJSON(target, old))
			write(f.t, filepath.Join(entry, "data", "stray"), "half")
		},
		"died while discarding": func(f *fixture, entry, target, old string) {
			write(f.t, filepath.Join(entry, "owner.json"), f.ownerJSON(target, old))
		},
		"empty": func(f *fixture, entry, _, _ string) { must(f.t, os.MkdirAll(entry, 0o755)) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, old := paths(dir)
			want := f.snapshot(target)
			must(t, os.Rename(target, old))
			fill(f, f.staged("app"), target, old)
			must(t, f.apply())
			f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
			if exists(f.staged("app")) {
				t.Error("the staging entry was left behind")
			}
		})
	}
}

func TestApply_StagingNameIsReserved(t *testing.T) {
	for _, name := range []string{".diskmap-staging", ".Diskmap-Staging"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project(name)
			target, _ := paths(dir)
			want := f.snapshot(target)
			must(t, f.apply())
			link, err := os.Readlink(target)
			must(t, err)
			if !strings.HasPrefix(filepath.Base(link), name+"-") {
				t.Fatalf("moved to the reserved name: %s", link)
			}
			f.assertMoved(dir, link, want)
		})
	}
}

func TestApply_RecoveryChecksTheCopyDespiteLogs(t *testing.T) {
	const unique = "debug/unique"
	for name, damage := range map[string]func(dest string) error{
		"missing file": func(d string) error { return os.Remove(filepath.Join(d, unique)) },
		"changed file": func(d string) error { return os.WriteFile(filepath.Join(d, unique), []byte("changed"), 0o644) },
		"unreadable":   func(d string) error { return os.Chmod(filepath.Join(d, "debug"), 0) },
	} {
		for logged := 1; logged <= 2; logged++ {
			t.Run(fmt.Sprintf("%s/logged-%d", name, logged), func(t *testing.T) {
				f := newFixture(t)
				target, old := paths(f.project("app"))
				write(t, filepath.Join(target, unique), "only here")
				want := f.snapshot(target)
				f.dieAt("logged", logged)
				must(t, damage(filepath.Join(f.dest.RustTargets, "app")))

				if err := f.apply(); err == nil || !strings.Contains(err.Error(), old) {
					t.Errorf("err = %v", err)
				}
				f.assertUnchanged("the original", old, want)
				f.assertNoSuccess()
				if got := len(f.logged(f.logs[1])); got != logged-1 {
					t.Errorf("the second log has %d lines, want %d", got, logged-1)
				}
			})
		}
	}
}

// halfRemove leaves a moved project's original the way a crash during its removal does.
func (f *fixture) halfRemove(old string) {
	f.t.Helper()
	must(f.t, filepath.WalkDir(old, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			err = os.Chmod(p, 0o700)
		}
		return err
	}))
	must(f.t, os.Remove(filepath.Join(old, "CACHEDIR.TAG")))
	must(f.t, os.RemoveAll(filepath.Join(old, "debug", "deps")))
}

func TestApply_ResumesRemovalAfterModeChanges(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(fmt.Sprintf("linked=%v", linked), func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, old := paths(dir)
			want := f.snapshot(target)
			f.dieAt("logged", 2)
			f.halfRemove(old)
			if !linked { // cargo clean removes the link
				must(t, os.Remove(target))
			}
			must(t, f.apply())
			f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
		})
	}
}

func TestApply_HalfRemovedOriginalIsNeverPutBack(t *testing.T) {
	f := newFixture(t)
	target, old := paths(f.project("app"))
	f.dieAt("logged", 2)
	f.halfRemove(old)
	must(t, os.Remove(target))
	dest := filepath.Join(f.dest.RustTargets, "app")
	must(t, os.Chmod(filepath.Join(dest, "debug", "readonly"), 0o755))
	must(t, os.Remove(filepath.Join(dest, "debug", "readonly", "file")))
	left, copied := f.snapshot(old), f.snapshot(dest)

	if err := f.apply(); err == nil {
		t.Error("no error for a copy that lacks a file")
	}
	if exists(target) {
		t.Error("a half-removed folder was put back as target")
	}
	f.assertUnchanged("the rest of the original", old, left)
	f.assertUnchanged("the copy", dest, copied)
	f.assertNoSuccess()
}

func TestApply_WriteBeforeSymlinkRestoresOriginal(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, old := paths(dir)
	// Opened before the move, so the writer follows the folder through its rename.
	w, err := os.OpenFile(filepath.Join(target, "CACHEDIR.TAG"), os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	f.step = func(name string) {
		if name == "placed" {
			_, err := w.WriteString("late")
			must(t, err)
			must(t, w.Close())
		}
	}
	if err := f.apply(); err == nil || !strings.Contains(err.Error(), "restored") {
		t.Errorf("err = %v", err)
	}
	f.assertNoSuccess()
	if !isDir(target) || exists(old) {
		t.Fatal("the original was not restored")
	}
	want := f.snapshot(target)
	if data, _ := os.ReadFile(filepath.Join(target, "CACHEDIR.TAG")); !strings.HasSuffix(string(data), "late") {
		t.Error("the late write was lost")
	}

	f.step = func(string) {}
	must(t, f.apply())
	f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
}

func TestApply_UnprovenCopyIsNotMovedBackToStaging(t *testing.T) {
	f := newFixture(t)
	target, old := paths(f.project("app"))
	f.dieAt("placed", 1)
	dest := filepath.Join(f.dest.RustTargets, "app")
	copied := f.snapshot(dest)
	must(t, os.MkdirAll(f.staged("app"), 0o755))
	must(t, os.WriteFile(filepath.Join(f.staged("app"), "owner.json"), []byte(f.ownerJSON(target+"2", old)), 0o644))
	f.step = func(name string) {
		if name == "placed" {
			appendTo(t, filepath.Join(old, "CACHEDIR.TAG"), "late")
		}
	}
	if err := f.apply(); err == nil || !strings.Contains(err.Error(), "both were kept") {
		t.Errorf("err = %v", err)
	}
	f.assertUnchanged("the copy", dest, copied)
	if !isDir(old) || exists(target) {
		t.Error("the original was moved")
	}
}

func TestApply_WriteBeforeRemovalKeepsBoth(t *testing.T) {
	f := newFixture(t)
	target, old := paths(f.project("app"))
	n := 0
	f.step = func(name string) {
		if name == "logged" {
			if n++; n == 2 {
				appendTo(t, filepath.Join(old, "CACHEDIR.TAG"), "late")
			}
		}
	}
	for range 2 { // the rerun must not remove it either
		if err := f.apply(); err == nil || !strings.Contains(err.Error(), old) {
			t.Errorf("err = %v", err)
		}
		f.assertNoSuccess()
		if data, _ := os.ReadFile(filepath.Join(old, "CACHEDIR.TAG")); !strings.HasSuffix(string(data), "late") {
			t.Fatal("the late write was lost")
		}
		if !exists(filepath.Join(target, "CACHEDIR.TAG")) {
			t.Error("the copy was lost")
		}
	}
}

func TestRun_RefusesDestinationOutsideRoot(t *testing.T) {
	for name, redirect := range map[string]func(f *fixture, outside string){
		"destination": func(f *fixture, outside string) {
			must(f.t, os.Symlink(outside, f.dest.RustTargets))
		},
		"intermediate folder": func(f *fixture, outside string) {
			must(f.t, os.Symlink(outside, filepath.Join(f.ext, "a")))
			f.dest.RustTargets = filepath.Join(f.ext, "a", "b", "rust")
		},
		"dangling": func(f *fixture, outside string) {
			must(f.t, os.Symlink(filepath.Join(outside, "nope"), f.dest.RustTargets))
		},
	} {
		for _, apply := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/apply=%v", name, apply), func(t *testing.T) {
				f := newFixture(t)
				f.project("app")
				outside := filepath.Join(f.base, "ext-outside")
				write(t, filepath.Join(outside, "keep"), "not ours")
				redirect(f, outside)
				before := f.snapshot(f.base)
				if err := f.run([]string{f.src}, apply); err == nil {
					t.Error("a destination outside the root was accepted")
				}
				f.assertUnchanged("the disk", f.base, before)
			})
		}
	}
}

func TestRun_RefusesDestinationOnAnotherVolume(t *testing.T) {
	f := newFixture(t)
	f.project("app")
	// /dev is always its own filesystem on macOS. A dry run only reads.
	f.dest = config.Destination{Root: "/", RustTargets: "/dev/diskmap-missing"}
	if err := f.run([]string{f.src}, false); err == nil {
		t.Error("a destination on another volume was accepted")
	}
}

func TestApply_DestinationInsideRootWorks(t *testing.T) {
	for name, setup := range map[string]func(f *fixture){
		"new folders": func(f *fixture) { f.dest.RustTargets = filepath.Join(f.ext, "new", "deep", "rust") },
		"symlink within the root": func(f *fixture) {
			must(f.t, os.Mkdir(filepath.Join(f.ext, "real"), 0o755))
			must(f.t, os.Symlink(filepath.Join(f.ext, "real"), f.dest.RustTargets))
		},
		"root behind a symlink": func(f *fixture) {
			must(f.t, os.Symlink(f.ext, filepath.Join(f.base, "drive")))
			f.dest.Root = filepath.Join(f.base, "drive")
			f.dest.RustTargets = filepath.Join(f.dest.Root, "rust")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			setup(f)
			dir := f.project("app")
			target, _ := paths(dir)
			want := f.snapshot(target)
			must(t, f.apply())
			f.assertMoved(dir, filepath.Join(f.dest.RustTargets, "app"), want)
		})
	}
}

func TestApply_DestinationRedirectedDuringMoveKeepsOriginal(t *testing.T) {
	f := newFixture(t)
	target, old := paths(f.project("app"))
	want := f.snapshot(target)
	outside := filepath.Join(f.base, "outside")
	n := 0
	f.step = func(name string) {
		if name == "logged" {
			if n++; n == 2 {
				must(t, os.Rename(f.dest.RustTargets, outside))
				must(t, os.Symlink(outside, f.dest.RustTargets))
			}
		}
	}
	if err := f.apply(); err == nil {
		t.Error("no error for a destination that left its root")
	}
	f.assertUnchanged("the original", old, want)
	f.assertNoSuccess()
}

func TestRun_ExcludedTargetIsSkipped(t *testing.T) {
	for name, exclude := range map[string]func(f *fixture, target string) string{
		"target":        func(_ *fixture, target string) string { return target },
		"folder inside": func(_ *fixture, target string) string { return filepath.Join(target, "debug", "deps") },
		"file inside":   func(_ *fixture, target string) string { return filepath.Join(target, "CACHEDIR.TAG") },
		"other letter case": func(f *fixture, target string) string {
			path := filepath.Join(filepath.Dir(target), "TARGET", "DEBUG")
			if !exists(path) {
				f.t.Skip("case-sensitive filesystem")
			}
			return path
		},
		"through a symlink": func(f *fixture, target string) string {
			link := filepath.Join(f.base, "alias")
			must(f.t, os.Symlink(filepath.Join(target, "debug"), link))
			return link
		},
	} {
		for i := range 8 {
			explicit, apply, protect := i&1 != 0, i&2 != 0, i&4 != 0
			t.Run(fmt.Sprintf("%s/explicit=%v/apply=%v/protect=%v", name, explicit, apply, protect), func(t *testing.T) {
				f := newFixture(t)
				dir, sibling := f.project("app"), f.project("sibling")
				target, _ := paths(dir)
				want := f.snapshot(target)
				list, why := &f.exclude, "it is excluded"
				if protect {
					list, why = &f.protect, "it is protected"
				}
				*list = []string{exclude(f, target)}
				roots := []string{f.src}
				if explicit {
					roots = []string{dir, sibling}
				}
				must(t, f.run(roots, apply))
				f.assertUnchanged("the excluded target", target, want)
				out := f.out.String()
				if !strings.Contains(out, "skipped "+target+": "+why) || strings.Contains(out, target+" -> ") {
					t.Errorf("the excluded target was not skipped:\n%s", out)
				}
				siblingTarget, _ := paths(sibling)
				if !strings.Contains(out, siblingTarget+" -> ") || apply == isDir(siblingTarget) {
					t.Errorf("the sibling was not handled:\n%s", out)
				}
				if apply {
					for _, log := range f.logs {
						if recs := f.logged(log); len(recs) != 1 || recs[0].Source != siblingTarget {
							t.Errorf("%s has %+v", log, recs)
						}
					}
				}
			})
		}
	}
}

func TestApply_InterruptedMoveOfExcludedTargetIsLeftAlone(t *testing.T) {
	for name, set := range map[string]func(f *fixture, dir, target string){
		"excluded":          func(f *fixture, _, target string) { f.exclude = []string{target} },
		"protected":         func(f *fixture, _, target string) { f.protect = []string{target} },
		"protected project": func(f *fixture, dir, _ string) { f.protect = []string{dir} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, old := paths(dir)
			want := f.snapshot(target)
			f.dieAt("renamed", 1)
			set(f, dir, target)
			must(t, f.apply())
			f.assertUnchanged("the original", old, want)
			if exists(target) {
				t.Error("the target was moved")
			}
			if out := f.out.String(); !strings.Contains(out, "skipped "+dir) {
				t.Errorf("not reported:\n%s", out)
			}
		})
	}
}

func TestApply_ProtectedProjectStays(t *testing.T) {
	for name, protect := range map[string]func(f *fixture, dir string) string{
		"project":      func(_ *fixture, dir string) string { return dir },
		"folder above": func(_ *fixture, dir string) string { return filepath.Dir(dir) },
		"through a symlink": func(f *fixture, dir string) string {
			link := f.base + "/alias"
			must(f.t, os.Symlink(dir, link))
			return link
		},
		"other path": func(_ *fixture, dir string) string { return index.DataVolume + dir },
	} {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/explicit=%v", name, explicit), func(t *testing.T) {
				if name == "other path" && runtime.GOOS != "darwin" {
					t.Skip("only macOS has a second path for a folder")
				}
				f := newFixture(t)
				dir, sibling := f.project("work/app"), f.project("work2/app")
				want := f.snapshot(dir)
				f.protect = []string{protect(f, dir)}
				roots := []string{f.src}
				if explicit {
					roots = []string{dir, sibling}
				}
				must(t, f.run(roots, true))
				f.assertUnchanged("the protected project", dir, want)
				out := f.out.String()
				if target, _ := paths(sibling); !strings.Contains(out, ": protected") || isDir(target) {
					t.Errorf("wrong output, or the sibling was not moved:\n%s", out)
				}
			})
		}
	}
}

func TestApply_NothingGoesIntoProtected(t *testing.T) {
	for name, tc := range map[string]struct {
		protect func(f *fixture) string
		stops   bool // the whole run, and not just this project
	}{
		"rust_targets":     {func(f *fixture) string { return f.dest.RustTargets }, true},
		"drive":            {func(f *fixture) string { return f.ext }, true},
		"drive, by a link": {func(f *fixture) string { must(f.t, os.Symlink(f.ext, f.base+"/alias")); return f.base + "/alias" }, true},
		"missing copy":     {func(f *fixture) string { return f.dest.RustTargets + "/app" }, false},
		"missing copy, by a link": {func(f *fixture) string {
			must(f.t, os.Symlink(f.dest.RustTargets+"/app", f.base+"/alias"))
			return f.base + "/alias"
		}, false},
		"missing copy, drive by a link": {func(f *fixture) string {
			must(f.t, os.Symlink(f.base, f.base+"/alias"))
			f.dest.Root, f.dest.RustTargets = f.base+"/alias/ext", f.base+"/alias/ext/rust"
			return f.ext + "/rust/app"
		}, false},
		"missing copy, other path": {func(f *fixture) string { return index.DataVolume + f.dest.RustTargets + "/app" }, false},
		"missing copy, other Unicode form": {func(f *fixture) string {
			must(f.t, os.Rename(f.src+"/app", f.src+"/caf\u00e9"))
			return f.dest.RustTargets + "/cafe\u0301"
		}, false},
		"mounted elsewhere": {func(f *fixture) string { return index.DataVolume + f.ext }, true},
		"in a missing copy": {func(f *fixture) string { return f.dest.RustTargets + "/APP/debug" }, false},
		"copy, by a link": {func(f *fixture) string {
			must(f.t, os.Symlink(f.ext, f.base+"/alias"))
			return f.base + "/alias/rust/app"
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.project("app")
			f.protect = []string{tc.protect(f)}
			want := f.snapshot(f.src)
			if err := f.apply(); (err != nil) != tc.stops || err != nil && !strings.Contains(err.Error(), "which the config protects") {
				t.Fatalf("err = %v", err)
			}
			f.assertUnchanged("the original", f.src, want)
			f.assertNoSuccess()
			if made, _ := filepath.Glob(f.dest.RustTargets + "/*"); len(made) > 0 || tc.stops && exists(f.dest.RustTargets) {
				t.Error("something was made in a protected folder")
			}
			if out := f.out.String(); !tc.stops && !strings.Contains(out, "the config protects") {
				t.Errorf("not reported:\n%s", out)
			}
		})
	}
}

// No part of an interrupted move changes while something in it is protected, and it goes on afterwards.
func TestApply_ProtectedInterruptedMove(t *testing.T) {
	staged := func(rel string) func(*fixture, string) string {
		return func(f *fixture, _ string) string { return f.staged("app") + rel }
	}
	// alias makes a link that leads nowhere until target is back.
	alias := func(rel string) func(*fixture, string) string {
		return func(f *fixture, target string) string {
			must(f.t, os.Symlink(target, f.base+"/alias"))
			return f.base + "/alias" + rel
		}
	}
	hardLink := func(from func(*fixture, string) string) func(*fixture, string) string {
		return func(f *fixture, target string) string {
			must(f.t, os.MkdirAll(f.base+"/kept/deep", 0o755), os.Link(from(f, target), f.base+"/kept/deep/app"))
			return f.base + "/kept"
		}
	}
	for name, tc := range map[string]struct {
		step    string
		protect func(f *fixture, target string) string
	}{
		"file in staging":         {"copied", staged("/data/keep")},
		"staging entry":           {"copied", staged("")},
		"staging folder":          {"copied", func(f *fixture, _ string) string { return filepath.Dir(f.staged("app")) }},
		"staging, not made yet":   {"renamed", staged("/data")},
		"staging, while linked":   {"linked", staged("/owner.json")},
		"link to target":          {"renamed", alias("")},
		"file through a link":     {"renamed", alias("/debug/app")},
		"link, while linked":      {"linked", alias("")},
		"old folder":              {"renamed", func(_ *fixture, target string) string { return target + oldSuffix + "/debug" }},
		"hard link to original":   {"renamed", hardLink(func(_ *fixture, target string) string { return target + oldSuffix + "/debug/app" })},
		"hard link, while linked": {"linked", hardLink(func(_ *fixture, target string) string { return target + oldSuffix + "/debug/app" })},
		"hard link into staging":  {"copied", hardLink(staged("/data/keep"))},
		"through staging and out by ..": {"copied", func(f *fixture, _ string) string {
			write(f.t, f.base+"/outside", "kept")
			must(f.t, os.Symlink(f.staged("app")+"/data/../../../../../outside", f.base+"/one"))
			return f.base + "/one"
		}},
		"link in staging, by a link": {"copied", func(f *fixture, _ string) string {
			keep := f.staged("app") + "/data/keep"
			write(f.t, f.base+"/outside", "kept")
			must(f.t, os.Remove(keep), os.Symlink(f.base+"/outside", keep), os.Symlink(filepath.Dir(keep), f.base+"/alias"))
			return f.base + "/alias/keep"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, _ := paths(dir)
			f.dieAt(tc.step, 1)
			if tc.step == "copied" {
				write(t, f.staged("app")+"/data/keep", "nowhere else")
			}
			f.protect = []string{tc.protect(f, target)}
			before := f.snapshot(f.base)
			must(t, f.run([]string{dir}, true))
			f.assertUnchanged("the interrupted move", f.base, before)
			f.assertNoSuccess()
			if out := f.out.String(); !strings.Contains(out, "skipped ") || !strings.Contains(out, "protect") {
				t.Errorf("not reported:\n%s", out)
			}
			f.protect = nil
			must(t, f.run([]string{dir}, true))
			if link, err := os.Readlink(target); err != nil || !isDir(link) {
				t.Errorf("the move didn't finish afterwards: %v", err)
			}
		})
	}
}

// A relative link in target leads somewhere else once target is moved.
func TestApply_ProtectedThroughALinkInTarget(t *testing.T) {
	for name, tc := range map[string]struct{ protect, read string }{
		"the link":             {"alias/current", "alias/current/file"},
		"below the link":       {"alias/current/file", "alias/current/file"},
		"a link to the one":    {"first", "first/file"},
		"out of target by ..":  {"out", "out/file"},
		"the same by an alias": {"out2", "out2/file"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.project("app")
			target, _ := paths(dir)
			write(t, dir+"/important/file", "kept")
			must(t, os.Symlink("../important", target+"/current"), os.Symlink(target, f.base+"/alias"),
				os.Symlink(target+"/current", f.base+"/first"),
				os.Symlink(target+"/debug/../../important", f.base+"/out"), os.Symlink("alias/../important", f.base+"/out2"))
			f.protect = []string{f.base + "/" + tc.protect}
			want := f.snapshot(dir)
			must(t, f.run([]string{dir}, true))
			f.assertUnchanged("the project", dir, want)
			if out := f.out.String(); !strings.Contains(out, "skipped ") || !strings.Contains(out, "protected") {
				t.Errorf("not reported:\n%s", out)
			}
			if got, err := os.ReadFile(f.base + "/" + tc.read); string(got) != "kept" {
				t.Errorf("read %q through the protected path: %v", got, err)
			}
		})
	}
}

// Only the link is kept, not everything else that is reached through it.
func TestApply_LinkOnTheWayToProtectedIsNoFolder(t *testing.T) {
	f := newFixture(t)
	target, _ := paths(f.project("app"))
	must(t, os.Symlink(f.base, f.base+"/alias"))
	f.dest.Root, f.dest.RustTargets = f.base+"/alias/ext", f.base+"/alias/ext/rust"
	f.protect = []string{f.base + "/alias/kept"}
	want := f.snapshot(target)
	must(t, f.apply())
	if got := f.snapshot(f.ext + "/rust/app"); !maps.Equal(got, want) {
		t.Errorf("not moved:\n%s", f.out.String())
	}
}

func TestApply_ProtectedStagingOfASibling(t *testing.T) {
	f := newFixture(t)
	target, _ := paths(f.project("app"))
	f.protect = []string{f.staged("app2")}
	want := f.snapshot(target)
	must(t, f.apply())
	f.assertMoved(filepath.Dir(target), f.dest.RustTargets+"/app", want)
}

func TestApply_ProtectedHardLink(t *testing.T) {
	for name, tc := range map[string]struct {
		file, link string
		moves      bool
	}{
		"protected":          {"debug/app", "kept/app", false},
		"protected file":     {"debug/readonly/file", "kept", false},
		"next to protected":  {"debug/app", "other/app", true},
		"no other file name": {"", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			target, _ := paths(f.project("app"))
			if tc.file != "" {
				must(t, os.MkdirAll(filepath.Dir(f.base+"/"+tc.link), 0o755), os.Link(target+"/"+tc.file, f.base+"/"+tc.link))
			}
			f.protect = []string{f.base + "/kept", f.base + "/missing"}
			want := f.snapshot(target)
			must(t, f.apply())
			if tc.moves {
				f.assertMoved(filepath.Dir(target), f.dest.RustTargets+"/app", want)
				return
			}
			f.assertUnchanged("the target", target, want)
			a, err := os.Stat(target + "/" + tc.file)
			must(t, err)
			b, err := os.Stat(f.base + "/" + tc.link)
			must(t, err)
			if out := f.out.String(); !os.SameFile(a, b) || !strings.Contains(out, "is a hard link to") {
				t.Errorf("the link was broken or not reported:\n%s", out)
			}
		})
	}
}

func TestApply_RefusesOneFileForBothLogs(t *testing.T) {
	for name, alias := range map[string]func(f *fixture){
		"same path": func(f *fixture) { f.logs[1] = f.logs[0] },
		"symlink":   func(f *fixture) { must(f.t, os.Symlink(f.logs[0], f.logs[1])) },
		"hard link": func(f *fixture) {
			write(f.t, f.logs[0], "")
			must(f.t, os.Link(f.logs[0], f.logs[1]))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			target, _ := paths(f.project("app"))
			want := f.snapshot(target)
			alias(f)
			f.step = func(string) { t.Error("a move was started") }
			if err := f.apply(); err == nil {
				t.Error("one file was accepted as both logs")
			}
			f.assertUnchanged("the target", target, want)
		})
	}
}

func TestApply_BuildOutputInTheCopySurvivesFailedRelink(t *testing.T) {
	f := newFixture(t)
	dir := f.project("app")
	target, old := paths(dir)
	f.dieAt("logged", 1)
	dest := filepath.Join(f.dest.RustTargets, "app")
	// A build through the link, then cargo clean.
	write(t, filepath.Join(target, "release", "app"), "only in the copy")
	must(t, os.Remove(target))

	must(t, os.Chmod(dir, 0o555)) // the link can't be made
	for range 2 {
		// The folders match, so the advice must not be to delete the original.
		if err := f.apply(); err == nil || !strings.Contains(err.Error(), "both kept, run again") {
			t.Errorf("err = %v", err)
		}
	}
	must(t, os.Chmod(dir, 0o755))
	if data, _ := os.ReadFile(filepath.Join(dest, "release", "app")); string(data) != "only in the copy" {
		t.Error("the new build was lost")
	}
	if !isDir(old) {
		t.Error("the original was lost")
	}
	f.assertNoSuccess()

	must(t, f.apply())
	if data, _ := os.ReadFile(filepath.Join(target, "release", "app")); string(data) != "only in the copy" {
		t.Error("the new build was lost when the move finished")
	}
}

func TestApply_LeftoverWithoutItsCopyIsNotMoved(t *testing.T) {
	for name, change := range map[string]func(f *fixture, dir string) string{
		"copy renamed": func(f *fixture, dir string) string {
			must(f.t, os.Rename(filepath.Join(f.dest.RustTargets, "app"), filepath.Join(f.dest.RustTargets, "kept")))
			return dir
		},
		"project renamed": func(f *fixture, dir string) string {
			must(f.t, os.Rename(dir, dir+"2"))
			return dir + "2"
		},
		"project renamed onto a taken name": func(f *fixture, dir string) string {
			must(f.t, os.Rename(dir, dir+"2"))
			write(f.t, filepath.Join(f.dest.RustTargets, "app2", "other"), "another project's")
			return dir + "2"
		},
		"no room": func(f *fixture, dir string) string {
			must(f.t, os.Rename(filepath.Join(f.dest.RustTargets, "app"), filepath.Join(f.dest.RustTargets, "kept")))
			f.free = func(string) (int64, error) { return 0, nil }
			return dir
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			target, old := paths(f.project("app"))
			f.dieAt("logged", 2)
			f.halfRemove(old)
			must(t, os.Remove(target))
			target, old = paths(change(f, filepath.Dir(target)))
			left, drive := f.snapshot(old), f.snapshot(f.dest.RustTargets)

			if err := f.apply(); err == nil || !strings.Contains(err.Error(), filepath.Join(f.dest.RustTargets, "app")) {
				t.Errorf("err = %v, want one that names the logged copy", err)
			}
			f.assertUnchanged("the rest of the original", old, left)
			f.assertUnchanged("the drive", f.dest.RustTargets, drive)
			if exists(target) {
				t.Error("the leftover became target again")
			}
			f.assertNoSuccess()
		})
	}
}

func TestApply_VanishedDriveKeepsOriginal(t *testing.T) {
	for _, step := range []string{"renamed", "copied", "placed", "linked", "logged"} {
		t.Run(step, func(t *testing.T) {
			f := newFixture(t)
			target, old := paths(f.project("app"))
			want := f.snapshot(target)
			f.step = func(name string) {
				if name == step && !exists(f.ext+"-gone") {
					must(t, os.Rename(f.ext, f.ext+"-gone"))
					must(t, os.Mkdir(f.ext, 0o755)) // the empty mount point
				}
			}
			if err := f.apply(); err == nil {
				t.Error("no error for a drive that vanished")
			}
			f.assertNoSuccess()
			if step == "renamed" && len(f.snapshot(f.ext)) != 1 {
				t.Error("something was copied to the empty mount point")
			}
			if isDir(old) {
				f.assertUnchanged("the original", old, want)
			} else {
				f.assertUnchanged("the original", target, want)
			}
		})
	}
}

func TestApply_CopyThatLostRemovedFilesIsNotDone(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(fmt.Sprintf("linked=%v", linked), func(t *testing.T) {
			f := newFixture(t)
			target, old := paths(f.project("app"))
			f.dieAt("logged", 2)
			f.halfRemove(old)
			if !linked {
				must(t, os.Remove(target))
			}
			// Already gone from the original, so only the log can tell.
			must(t, os.Remove(filepath.Join(f.dest.RustTargets, "app", "CACHEDIR.TAG")))
			left := f.snapshot(old)
			if err := f.apply(); err == nil || !strings.Contains(err.Error(), "both were kept") {
				t.Errorf("err = %v", err)
			}
			f.assertUnchanged("the rest of the original", old, left)
			f.assertNoSuccess()
		})
	}
}

// A copy that something else may have written to must survive a failed check and a clean rerun.
func TestApply_ChangedCopyIsNeverDiscarded(t *testing.T) {
	const added = "written to the copy"
	for name, tc := range map[string]struct {
		dieAt  string
		n      int
		write  func(f *fixture, dest string) // at the placed step
		before func(f *fixture, target string) (atPlaced func())
	}{
		"writer through a link that was never logged": {dieAt: "linked", n: 1, before: func(f *fixture, target string) func() {
			w, err := os.OpenFile(filepath.Join(target, "CACHEDIR.TAG"), os.O_WRONLY|os.O_APPEND, 0)
			must(f.t, err)
			must(f.t, os.Remove(target))
			return func() {
				_, err := w.WriteString(added)
				must(f.t, err)
				must(f.t, w.Close())
			}
		}},
		"new file after an interrupted placement": {dieAt: "placed", n: 1, write: func(f *fixture, dest string) {
			write(f.t, filepath.Join(dest, "release", "new"), added)
		}},
		"append after an interrupted copy": {dieAt: "file", n: 3, write: func(f *fixture, dest string) {
			appendTo(f.t, filepath.Join(dest, "CACHEDIR.TAG"), added)
		}},
		"append during a fresh move": {write: func(f *fixture, dest string) {
			appendTo(f.t, filepath.Join(dest, "CACHEDIR.TAG"), added)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			target, old := paths(f.project("app"))
			want := f.snapshot(target)
			dest := filepath.Join(f.dest.RustTargets, "app")
			atPlaced := func() { tc.write(f, dest) }
			if tc.dieAt != "" {
				f.dieAt(tc.dieAt, tc.n)
			}
			if tc.before != nil {
				atPlaced = tc.before(f, target)
			}
			f.step = func(name string) {
				if name == "placed" {
					atPlaced()
				}
			}
			for i := range 3 {
				err := f.apply()
				if i == 0 && (err == nil || !strings.Contains(err.Error(), old) || !strings.Contains(err.Error(), dest)) {
					t.Errorf("err = %v, want one that names both folders", err)
				}
				f.step = func(string) {}
				f.assertNoSuccess()
				found := false
				must(t, filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
					if err == nil && d.Type().IsRegular() {
						data, _ := os.ReadFile(p)
						found = found || strings.Contains(string(data), added)
					}
					return err
				}))
				if !found {
					t.Fatalf("run %d: the new data is gone from the copy", i+1)
				}
			}
			if isDir(old) {
				f.assertUnchanged("the original", old, want)
			} else {
				f.assertUnchanged("the original", target, want)
			}
		})
	}
}
