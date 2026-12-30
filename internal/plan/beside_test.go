package plan

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// keepsBoth sets a fixed time near midnight for the newest file of Documents/old, so that its date is another one in most
// time zones, and the rule for these mirrored folders.
func (w *world) keepsBoth(folders ...string) {
	w.t.Helper()
	at := time.Date(2020, 5, 31, 23, 30, 0, 0, time.UTC)
	w.check(errors.Join(os.Chtimes(w.old+"/sub/small", at, at), os.Chtimes(w.old+"/video", at.AddDate(-1, 0, 0), at.AddDate(-1, 0, 0))))
	d := w.cfg.Destinations["nas"]
	d.Taken = map[string]any{}
	for _, folder := range folders {
		d.Taken[folder] = "keep-both"
	}
	w.cfg.Destinations["nas"] = d
}

const datedOld = "Docs/old (diskmap 2020-05-31)"

func TestMake_KeepsBoth(t *testing.T) {
	const second, third = "Docs/old (diskmap 2020-05-31 2)", "Docs/old (diskmap 2020-05-31 3)"
	taken := func(names ...string) func(w *world) {
		return func(w *world) {
			for _, name := range names {
				w.file(w.drive+"/"+name+"/other", 1, 1)
			}
		}
	}
	for name, tc := range map[string]struct {
		change func(w *world)
		entry  string // where it would be copied to
		seen   string // or where it is already
		why    string // or why it is left out, with DRIVE for the path of the drive
	}{
		"free":                   {func(*world) {}, "Docs/old", "", ""},
		"taken":                  {taken("Docs/old"), datedOld, "", ""},
		"taken by an empty one":  {func(w *world) { w.mkdir(w.drive + "/Docs/old") }, datedOld, "", ""},
		"taken by a file":        {func(w *world) { w.file(w.drive+"/Docs/old", 1, 1) }, datedOld, "", ""},
		"two are taken":          {taken("Docs/old", datedOld), second, "", ""},
		"the second is a file":   {func(w *world) { taken("Docs/old")(w); w.file(w.drive+"/"+datedOld, 1, 1) }, second, "", ""},
		"three are taken":        {taken("Docs/old", datedOld, second), third, "", ""},
		"only another is taken":  {taken(datedOld), "Docs/old", "", ""},
		"the same is there":      {func(w *world) { w.twin(w.old, w.drive+"/Docs/old") }, "", "Docs/old", ""},
		"the same is beside it":  {func(w *world) { taken("Docs/old")(w); w.twin(w.old, w.drive+"/"+datedOld) }, "", datedOld, ""},
		"the same is the second": {func(w *world) { taken("Docs/old", datedOld)(w); w.twin(w.old, w.drive+"/"+second) }, "", second, ""},
		"the same and more": {func(w *world) {
			w.twin(w.old, w.drive+"/Docs/old")
			w.file(w.drive+"/Docs/old/.DS_Store", 1, 1)
		}, datedOld, "", ""},
		"can't be compared": {func(w *world) {
			w.twin(w.old, w.drive+"/Docs/old")
			w.check(os.RemoveAll(w.drive + "/Docs/old/sub"))
			w.file(w.drive+"/Docs/old/sub", 1, 1)
		}, datedOld, "", ""},
		"all are taken": {func(w *world) {
			taken("Docs/old", datedOld)(w)
			for n := 2; n <= 99; n++ {
				w.mkdir(fmt.Sprintf("%s/Docs/old (diskmap 2020-05-31 %d)", w.drive, n))
			}
		}, "", "", "something is already at its target DRIVE/Docs/old. By size and time, 0 of 2 files are already there, 0 differ, 2 are new, 1 link or folder is not there, 1 other item is only there"},
		"98 are taken": {func(w *world) {
			taken("Docs/old", datedOld)(w)
			for n := 2; n <= 98; n++ {
				w.mkdir(fmt.Sprintf("%s/Docs/old (diskmap 2020-05-31 %d)", w.drive, n))
			}
		}, "Docs/old (diskmap 2020-05-31 99)", "", ""},
		"a lookup fails": {func(w *world) {
			w.twin(w.old, w.drive+"/Docs/old")
			failAt(w.drive+"/Docs/old/video", unix.EIO)
		}, "", "", "its target can't be checked: DRIVE/Docs/old/video: input/output error"},
		"a link has the name": {func(w *world) {
			w.mkdir(w.drive + "/Docs")
			w.check(os.Symlink("/none", w.drive+"/Docs/old"))
		}, "", "", "DRIVE/Docs/old, on the way to its target, is a symlink"},
		"the target is protected": {func(w *world) {
			taken("Docs/old")(w)
			w.cfg.Protect.Paths = []string{w.drive + "/Docs/old"}
		}, "", "", "its target DRIVE/Docs/old is in DRIVE/Docs/old, which the config protects"},
		"the other name is protected": {func(w *world) {
			taken("Docs/old")(w)
			w.cfg.Protect.Paths = []string{w.drive + "/" + datedOld}
		}, "", "", "its target DRIVE/" + datedOld + " is in DRIVE/" + datedOld + ", which the config protects"},
		"the target is the root": {func(w *world) {
			w.mirror(w.old, w.drive)
			w.keepsBoth(w.old)
			w.file(w.drive+"/x", 1, 1)
		}, "", "", "something is already at its target DRIVE. By size and time, 0 of 2 files are already there, 0 differ, 2 are new, 1 link or folder is not there, 1 other item is only there"},
		"refuse": {func(w *world) {
			taken("Docs/old")(w)
			w.cfg.Destinations["nas"].Taken[w.home+"/Documents"] = "refuse"
		}, "", "", "something is already at its target DRIVE/Docs/old. By size and time, 0 of 2 files are already there, 0 differ, 2 are new, 1 link or folder is not there, 1 other item is only there"},
		"only a rule further up": {func(w *world) {
			taken("Docs/old")(w)
			w.mirror(w.home, w.drive+"/Home")
			w.keepsBoth(w.home)
		}, "", "", "something is already at its target DRIVE/Docs/old. By size and time, 0 of 2 files are already there, 0 differ, 2 are new, 1 link or folder is not there, 1 other item is only there"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.keepsBoth(w.home + "/Documents")
			tc.change(w)
			path, before := w.scan(w.home), snapshot(t, w.drive)
			p, err := Make(t.Context(), w.request(path))
			w.check(err)
			if after := snapshot(t, w.drive); fmt.Sprint(before) != fmt.Sprint(after) {
				t.Errorf("before %v\nafter  %v", before, after)
			}
			if tc.why != "" {
				if got, want := w.why(p), "Documents/old: "+strings.ReplaceAll(tc.why, "DRIVE", w.drive); got != want || len(p.All()) != 0 {
					t.Errorf("entries %+v, undecided\n%q, want\n%q", p.All(), got, want)
				}
				return
			}
			if len(p.All()) != 1 || len(p.Undecided) != 0 {
				t.Fatalf("entries %+v, undecided %q", p.All(), w.why(p))
			}
			e, warnings := p.All()[0], []string{}
			if tc.entry+tc.seen != "Docs/old" {
				warnings = append(warnings, "something that isn't known to be the same is already at "+w.drive+"/Docs/old, so this is kept beside it")
			}
			if e.Destination != w.drive+"/"+tc.entry+tc.seen || e.Adopt != (tc.seen != "") || !slices.Equal(e.Warnings, warnings) {
				t.Errorf("entry %+v", e)
			}
		})
	}
}

// Both kinds of volume are imitated, so that the result is the same on every system.
func TestMake_KeepsBothOtherSpelling(t *testing.T) {
	for name, tc := range map[string]struct {
		source  string
		there   func(dated string) []string // in Docs
		as      string                      // the name for which one of them is found on a volume that ignores the difference
		numbers string                      // in the name of the copy there
	}{
		"case":         {"old", func(string) []string { return []string{"OLD"} }, "old", ""},
		"Unicode form": {composed, func(string) []string { return []string{decomposed} }, composed, ""},
		"case, dated":  {"old", func(dated string) []string { return []string{"old", strings.ToUpper(dated)} }, "", " 2"},
		"Unicode, dated": {composed, func(dated string) []string {
			return []string{composed, strings.ReplaceAll(dated, composed, decomposed)}
		}, "", " 2"},
	} {
		for _, same := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, the same %t", name, same), func(t *testing.T) {
				w := newWorld(t)
				w.keepsBoth(w.home + "/Documents")
				if tc.source != "old" {
					w.check(os.Rename(w.old, w.home+"/Documents/"+tc.source))
				}
				dated := tc.source + " (diskmap 2020-05-31)"
				there := tc.there(dated)
				for _, name := range there {
					w.file(w.drive+"/Docs/"+name+"/other", 1, 1)
				}
				asked := tc.as
				if asked == "" {
					asked = dated
				}
				plain, other := w.drive+"/Docs/"+asked, w.drive+"/Docs/"+there[len(there)-1]
				look, read := lstat, listAt
				t.Cleanup(func() { listAt = read })
				lstat = func(at string, st *unix.Stat_t) error {
					if rest, ok := strings.CutPrefix(at, plain); ok && (rest == "" || rest[0] == '/') {
						if !same {
							return unix.ENOENT
						}
						at = other + rest
					}
					return look(at, st)
				}
				listAt = func(at string) ([]string, error) {
					if at == plain {
						at = other
					}
					return read(at)
				}
				p := w.make()
				if !same {
					want := "Documents/" + tc.source + ": its target " + plain + " differs from " + other + " only in case or Unicode form"
					if got := w.why(p); got != want || len(p.All()) != 0 {
						t.Errorf("entries %q, undecided\n%q, want\n%q", w.moves(p), got, want)
					}
					return
				}
				want := "folder Documents/" + tc.source + " > Docs/" + tc.source + " (diskmap 2020-05-31" + tc.numbers + ")"
				if got := w.moves(p); got != want || len(p.Undecided) != 0 {
					t.Errorf("entries\n%q, want\n%q, undecided %q", got, want, w.why(p))
				}
			})
		}
	}
}

func TestMake_KeepsBothNameTooLong(t *testing.T) {
	w := newWorld(t)
	w.keepsBoth(w.home + "/Documents")
	long := strings.Repeat("a", 250)
	w.check(os.Rename(w.old, w.home+"/Documents/"+long))
	w.file(w.drive+"/Docs/"+long+"/other", 1, 1)
	if p := w.make(); len(p.All()) != 0 || !strings.Contains(w.why(p), ": its target can't be checked: file name too long") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

func TestMake_KeepsBothCollision(t *testing.T) {
	w := newWorld(t)
	w.keepsBoth(w.home + "/Documents")
	w.file(w.home+"/Documents/"+filepath.Base(datedOld)+"/film", big, 800)
	w.file(w.drive+"/Docs/old/other", 1, 1)
	if p := w.make(); len(p.All()) != 1 || len(p.Undecided) != 1 || !strings.Contains(w.why(p), "its target "+w.drive+"/"+datedOld+" collides with that of ") {
		t.Errorf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
}

func TestMake_KeepsBothNotForFilesOnly(t *testing.T) {
	w := newWorld(t)
	w.mirror(w.home+"/Videos", w.drive+"/Videos")
	w.keepsBoth(w.home+"/Documents", w.home+"/Videos")
	w.file(w.home+"/Videos/film", big, 800)
	w.file(w.home+"/Videos/app/go.mod", 5, 1) // with a project below it, only its own files are user data
	w.file(w.drive+"/Videos/film", 5, 1)
	p := w.make()
	want := "Videos: something is already at its target " + w.drive + "/Videos/film. By size and time, 0 of 1 file are already there, 1 differs, 0 are new"
	if got := w.why(p); got != want || w.moves(p) != "folder Documents/old > Docs/old" {
		t.Errorf("entries %q, undecided\n%q, want\n%q", w.moves(p), got, want)
	}
}

// keptBeside returns the file of a plan for Documents/old with a dated target, and that target.
func (w *world) keptBeside(taken ...string) (path, target string) {
	w.t.Helper()
	w.keepsBoth(w.home + "/Documents")
	for _, name := range append(taken, "Docs/old") {
		w.file(w.drive+"/"+name+"/other", 1, 1)
	}
	p := w.make()
	if len(p.Entries) != 1 {
		w.t.Fatalf("entries %q, undecided %q", w.moves(p), w.why(p))
	}
	path, err := p.Save(w.t.Context(), w.data)
	w.check(err)
	return path, p.Entries[0].Destination
}

func TestCheck_KeptBesideHolds(t *testing.T) {
	before := time.Local
	t.Cleanup(func() { time.Local = before })
	for name, taken := range map[string][]string{"the first name": nil, "the second": {datedOld}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			time.Local = time.FixedZone("west", -11*60*60)
			path, target := w.keptBeside(taken...)
			for _, zone := range []int{14, 0} {
				time.Local = time.FixedZone("east", zone*60*60)
				p, _, err := w.recheck(path)
				w.check(err)
				if len(p.Entries) != 1 || p.Entries[0].Destination != target {
					t.Fatalf("entries %q, want %s", w.moves(p), target)
				}
				f, err := Read(t.Context(), path)
				w.check(err)
				if p, err = f.CheckEntry(t.Context(), w.request(""), p.Entries[0]); err != nil || p.Entries[0].Destination != target {
					t.Errorf("the entry alone: %+v, %v", p, err)
				}
			}
		})
	}
}

func TestCheck_KeptBesideIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(w *world)
		want   string // with DRIVE for the path of the drive
	}{
		"name taken":             {func(w *world) { w.file(w.drive+"/"+datedOld+"/x", 1, 1) }, "its target is now DRIVE/Docs/old (diskmap 2020-05-31 2) on nas"},
		"name taken by the same": {func(w *world) { w.twin(w.old, w.drive+"/"+datedOld) }, "its target is now DRIVE/Docs/old (diskmap 2020-05-31 2) on nas"},
		"other one gone":         {func(w *world) { w.check(os.RemoveAll(w.drive + "/Docs/old")) }, "its target is now DRIVE/Docs/old on nas; its warnings changed"},
		"no rule any more":       {func(w *world) { clear(w.cfg.Destinations["nas"].Taken) }, "it is not in a plan made now: something is already at its target DRIVE/Docs/old"},
		"newer file": {func(w *world) {
			at := time.Date(2020, 6, 2, 12, 0, 0, 0, time.UTC)
			w.check(os.Chtimes(w.old+"/sub/small", at, at))
		}, "its target is now DRIVE/Docs/old (diskmap 2020-06-02) on nas; its files changed"},
		"not connected": {func(w *world) { w.check(os.Rename(w.drive, w.drive+" away")) }, "destination nas at DRIVE: it is not connected"},
		"not connected, elsewhere": {func(w *world) {
			w.check(os.Rename(w.drive, w.drive+" away"))
			w.mirror(w.home+"/Documents", w.drive+"/D")
		}, "its target is now DRIVE/D/old on nas"},
		"another size": {func(w *world) {
			at := time.Date(2020, 5, 31, 23, 30, 0, 0, time.UTC)
			w.check(errors.Join(os.Truncate(w.old+"/sub/small", 11), os.Chtimes(w.old+"/sub/small", at, at)))
		}, "its files changed"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			path, _ := w.keptBeside()
			tc.change(w)
			_, _, err := w.recheck(path)
			if want := strings.ReplaceAll(tc.want, "DRIVE", w.drive); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want %s", err, want)
			}
			if name == "not connected" && strings.Contains(err.Error(), "~/Documents/old") {
				t.Errorf("err = %v, which nothing shows", err)
			}
		})
	}
}

// A plan from before the name was taken must not turn into one for the place beside it.
func TestCheck_TakenSinceIsNotKeptBeside(t *testing.T) {
	w := newWorld(t)
	w.keepsBoth(w.home + "/Documents")
	path, err := w.make().Save(t.Context(), w.data)
	w.check(err)
	w.file(w.drive+"/Docs/old/other", 1, 1)
	_, _, err = w.recheck(path)
	if want := "its target is now " + w.drive + "/" + datedOld + " on nas; its warnings changed"; !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %s", err, want)
	}
}

func TestCheck_AdoptBeside(t *testing.T) {
	w := newWorld(t)
	w.keepsBoth(w.home + "/Documents")
	w.file(w.drive+"/Docs/old/other", 1, 1)
	w.twin(w.old, w.drive+"/"+datedOld)
	path, err := w.make().Save(t.Context(), w.data)
	w.check(err)
	p, _, err := w.recheck(path)
	w.check(err)
	if len(p.Seen) != 1 || p.Seen[0].Destination != w.drive+"/"+datedOld {
		t.Errorf("seen %+v", p.Seen)
	}
	w.file(w.drive+"/"+datedOld+"/x", 1, 1)
	if _, _, err = w.recheck(path); err == nil || !strings.Contains(err.Error(), "it is no longer at its target, so it can't be recorded there") {
		t.Errorf("err = %v", err)
	}
}
