package plan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/walk"
)

// twin makes a copy of a folder that keeps names, sizes, times and links, but with other contents.
func (w *world) twin(from, to string) {
	w.t.Helper()
	w.check(filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		at := filepath.Join(to, strings.TrimPrefix(path, from))
		st, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(at, 0o755)
		case d.Type() == fs.ModeSymlink:
			link, err := os.Readlink(path)
			return errors.Join(err, os.Symlink(link, at))
		}
		return errors.Join(os.WriteFile(at, []byte("y"), 0o600), os.Truncate(at, st.Size()), os.Chtimes(at, st.ModTime(), st.ModTime()))
	}))
}

func (w *world) shift(path string, by time.Duration) {
	w.t.Helper()
	st, err := os.Lstat(path)
	w.check(err)
	w.check(os.Chtimes(path, st.ModTime().Add(by), st.ModTime().Add(by)))
}

// tree adds a third file, an empty folder and a link to Documents/old, and copies it all to the drive.
func (w *world) tree() (there string) {
	w.t.Helper()
	w.file(w.old+"/sub/deep/third", 7, 700)
	w.mkdir(w.old + "/empty")
	w.check(os.Symlink("video", w.old+"/link"))
	at := unix.NsecToTimespec(time.Now().AddDate(-3, 0, 0).UnixNano())
	w.check(unix.UtimesNanoAt(unix.AT_FDCWD, w.old+"/link", []unix.Timespec{at, at}, unix.AT_SYMLINK_NOFOLLOW))
	there = w.drive + "/Docs/old"
	w.twin(w.old, there)
	return there
}

func TestMake_ComparesWhatIsAtTheTarget(t *testing.T) {
	const counts = "By size and time, "
	for name, tc := range map[string]struct {
		change func(w *world, there string)
		want   string // after the path of the target, or "seen"
	}{
		"everything":         {func(*world, string) {}, "seen"},
		"a second later":     {func(w *world, there string) { w.shift(there+"/sub/small", time.Second) }, "seen"},
		"an hour later":      {func(w *world, there string) { w.shift(there+"/sub/small", time.Hour) }, counts + "2 of 3 files are already there, 1 differs, 0 are new"},
		"an hour earlier":    {func(w *world, there string) { w.shift(there+"/sub/small", -time.Hour) }, counts + "2 of 3 files are already there, 1 differs, 0 are new"},
		"3 seconds later":    {func(w *world, there string) { w.shift(there+"/sub/small", 3*time.Second) }, counts + "2 of 3 files are already there, 1 differs, 0 are new"},
		"3 seconds earlier":  {func(w *world, there string) { w.shift(there+"/sub/small", -3*time.Second) }, counts + "2 of 3 files are already there, 1 differs, 0 are new"},
		"another size":       {func(w *world, there string) { w.file(there+"/sub/small", 11, 700) }, counts + "2 of 3 files are already there, 1 differs, 0 are new"},
		"a file missing":     {func(w *world, there string) { w.check(os.Remove(there + "/video")) }, counts + "2 of 3 files are already there, 0 differ, 1 is new"},
		"a folder missing":   {func(w *world, there string) { w.check(os.RemoveAll(there + "/sub")) }, counts + "1 of 3 files is already there, 0 differ, 2 are new, 2 links or folders are not there"},
		"no empty folder":    {func(w *world, there string) { w.check(os.Remove(there + "/empty")) }, counts + "3 of 3 files are already there, 0 differ, 0 are new, 1 link or folder is not there"},
		"in an empty folder": {func(w *world, there string) { w.file(there+"/empty/x", 1, 1) }, counts + "3 of 3 files are already there, 0 differ, 0 are new, 1 other item is only there"},
		"more there":         {func(w *world, there string) { w.file(there+"/x", 1, 1); w.file(there+"/more/a/b", 1, 1) }, counts + "3 of 3 files are already there, 0 differ, 0 are new, 2 other items are only there"},
		"an empty target":    {func(w *world, there string) { w.check(os.RemoveAll(there)); w.mkdir(there) }, counts + "0 of 3 files are already there, 0 differ, 3 are new, 4 links or folders are not there"},
		"a bit of each": {func(w *world, there string) {
			w.file(there+"/video", 1, 1)
			w.check(os.Remove(there + "/sub/small"))
		}, counts + "1 of 3 files is already there, 1 differs, 1 is new"},
		"a link for a file": {func(w *world, there string) {
			w.check(os.Rename(there+"/video", w.drive+"/video"))
			w.check(os.Symlink(w.drive+"/video", there+"/video"))
		}, counts + "2 of 3 files are already there, 1 differs, 0 are new"},
		"a folder for a file": {func(w *world, there string) {
			w.check(os.Remove(there + "/video"))
			w.mkdir(there + "/video")
		}, counts + "2 of 3 files are already there, 1 differs, 0 are new"},
		"a file for a link": {func(w *world, there string) {
			w.check(os.Remove(there + "/link"))
			w.file(there+"/link", 5, 1)
		}, counts + "3 of 3 files are already there, 0 differ, 0 are new, 1 link differs"},
		"a link elsewhere": {func(w *world, there string) {
			w.check(os.Remove(there + "/link"))
			w.check(os.Symlink("vide0", there+"/link")) // of the same length
		}, counts + "3 of 3 files are already there, 0 differ, 0 are new, 1 link differs"},
		"no link": {func(w *world, there string) { w.check(os.Remove(there + "/link")) }, counts + "3 of 3 files are already there, 0 differ, 0 are new, 1 link or folder is not there"},
		"two names in another case": {func(w *world, there string) {
			before := listAt // not every filesystem can have both
			w.t.Cleanup(func() { listAt = before })
			listAt = func(path string) ([]string, error) {
				names, err := before(path)
				if path == there {
					names = append(names, "VIDEO")
				}
				return names, err
			}
		}, ""},
		"a file for a folder": {func(w *world, there string) {
			w.check(os.RemoveAll(there + "/sub"))
			w.file(there+"/sub", 1, 1)
		}, ""},
		"a link for a folder": {func(w *world, there string) {
			w.check(os.Rename(there+"/sub", w.drive+"/sub"))
			w.check(os.Symlink(w.drive+"/sub", there+"/sub"))
		}, ""},
		"a file for all": {func(w *world, there string) { w.check(os.RemoveAll(there)); w.file(there, 1, 1) }, ""},
		"another volume": {func(w *world, there string) { w.elsewhere(there+"/sub", 1) }, ""},
		"another case": {func(w *world, there string) {
			before := lstat // as if the filesystem told the two names apart
			lstat = func(path string, st *unix.Stat_t) error {
				if path == there+"/video" {
					return unix.ENOENT
				}
				return before(path, st)
			}
			w.check(os.Rename(there+"/video", there+"/VIDEO"))
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			there := w.tree()
			tc.change(w, there)
			path := w.scan(w.home)
			before := snapshot(t, w.drive)
			p, err := Make(t.Context(), w.request(path))
			w.check(err)
			if after := snapshot(t, w.drive); !maps.Equal(before, after) {
				t.Errorf("before %v\nafter  %v", before, after)
			}
			if len(p.Entries) != 0 || len(p.Targets()) != 0 || p.Needed() != 0 {
				t.Fatalf("entries %q", w.moves(p))
			}
			if tc.want == "seen" {
				if len(p.Seen) != 1 || len(p.Undecided) != 0 || p.Seen[0].Source != w.old || p.Seen[0].Destination != there || p.Seen[0].Files != 3 {
					t.Errorf("seen %+v, undecided %q", p.Seen, w.why(p))
				}
				if e := p.Seen[0]; !e.Adopt || len(p.Destinations) != 1 {
					t.Errorf("entry %+v, destinations %+v", e, p.Destinations)
				}
				return
			}
			want := "Documents/old: something is already at its target " + there
			if tc.want != "" {
				want += ". " + tc.want
			}
			if got := w.why(p); got != want || len(p.Seen) != 0 || (p.Undecided[0].Found == nil) != (tc.want == "") {
				t.Errorf("seen %d, undecided\n%q, want\n%q", len(p.Seen), got, want)
			}
		})
	}
}

func TestMake_ComparesFilesOnly(t *testing.T) {
	w := newWorld(t)
	w.mirror(w.home+"/Videos", w.drive+"/Videos")
	w.file(w.home+"/Videos/film", big, 800)
	w.file(w.home+"/Videos/notes", 5, 800)
	w.file(w.home+"/Videos/app/go.mod", 5, 1) // with a project below it, only its own files are user data
	w.file(w.drive+"/Videos/other", 5, 1)     // not in the way of the files
	w.twin(w.home+"/Videos/film", w.drive+"/Videos/film")
	p := w.make()
	want := "Videos: something is already at its target " + w.drive + "/Videos/film. By size and time, 1 of 2 files is already there, 0 differ, 1 is new"
	if got := w.why(p); got != want || w.moves(p) != "folder Documents/old > Docs/old" {
		t.Errorf("undecided\n%q, want\n%q", got, want)
	}
	w.twin(w.home+"/Videos/notes", w.drive+"/Videos/notes")
	p = w.make()
	if len(p.Seen) != 1 || p.Seen[0].Kind != Files || p.Seen[0].Files != 2 || len(p.Undecided) != 0 || w.moves(p) != "folder Documents/old > Docs/old" {
		t.Errorf("seen %+v, entries %q, undecided %q", p.Seen, w.moves(p), w.why(p))
	}
}

// Two files of the source can't both have the one that is there.
func TestCompare_SameNamesInTheSource(t *testing.T) {
	w := newWorld(t)
	w.file(w.drive+"/V/a", 5, 800)
	var st unix.Stat_t
	w.check(lstat(w.drive+"/V/a", &st))
	d, e := &Destination{Root: w.drive, volume: w.volume}, Entry{Kind: Files, Destination: w.drive + "/V"}
	a := item{"a", unix.S_IFREG, 5, st.Mtim}
	other := a
	other.name = "A"
	if c, err := compare(t.Context(), d, e, map[string][]item{"": {a}}); err != nil || *c != (Comparison{There: 1}) {
		t.Errorf("one: %+v, %v", c, err)
	}
	if c, err := compare(t.Context(), d, e, map[string][]item{"": {a, other}}); c != nil || !errors.Is(err, errUnclear) {
		t.Errorf("both: %+v, %v", c, err)
	}
}

func TestMake_ComparesNothingInTheCloud(t *testing.T) {
	t.Cleanup(func() { placeholder = walk.Placeholder })
	w := newWorld(t)
	there := w.tree()
	var small unix.Stat_t
	w.check(lstat(there+"/sub/small", &small))
	placeholder = func(st *unix.Stat_t) bool { return st.Ino == small.Ino }
	if p := w.make(); len(p.Seen) != 0 || w.why(p) != "Documents/old: something is already at its target "+there {
		t.Errorf("seen %d, undecided %q", len(p.Seen), w.why(p))
	}
}

func TestMake_LookupAtTheTargetFails(t *testing.T) {
	for name, tc := range map[string]struct {
		fail func(w *world, there string)
		want string
	}{
		"unreadable folder": {func(w *world, there string) {
			w.check(os.Chmod(there+"/sub", 0))
			w.t.Cleanup(func() { _ = os.Chmod(there+"/sub", 0o700) })
		}, "sub: permission denied"},
		"error": {func(_ *world, there string) { failAt(there+"/video", unix.EIO) }, "video: input/output error"},
		"gone":  {func(_ *world, there string) { failAt(there+"/video", unix.ENOENT) }, "video: no such file or directory"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			there := w.tree()
			tc.fail(w, there)
			p := w.make()
			if got, want := w.why(p), "Documents/old: its target can't be checked: "+there+"/"+tc.want; got != want || len(p.Seen) != 0 || p.Undecided[0].Found != nil {
				t.Errorf("seen %d, undecided\n%q, want\n%q", len(p.Seen), got, want)
			}
		})
	}
}

// failAt makes lookups of path fail until newWorld's cleanup.
func failAt(path string, with error) {
	before := lstat
	lstat = func(at string, st *unix.Stat_t) error {
		if at == path {
			return with
		}
		return before(at, st)
	}
}

// Only the real path shows that the target is protected, so the comparison must not come first.
func TestMake_SeenIsNotProtected(t *testing.T) {
	for name, protected := range map[string]bool{"free": false, "protected": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.tree()
			base := filepath.Dir(w.drive)
			w.check(os.Symlink(base, base+"/mnt"))
			w.elsewhere(base+"/mnt/drive", 1000)
			w.cfg.Destinations["nas"] = config.Destination{Root: base + "/mnt/drive", Mirror: map[string]string{w.home + "/Documents": base + "/mnt/drive/Docs"}}
			if protected {
				w.cfg.Protect.Paths = []string{w.drive + "/Docs"}
			}
			p := w.make()
			if got := len(p.Seen) == 1; got == protected || protected && w.why(p) != "Documents/old: something is already at its target "+base+"/mnt/drive/Docs/old" {
				t.Errorf("seen %d, undecided %q", len(p.Seen), w.why(p))
			}
		})
	}
}

func TestMake_ComparisonIsCancelled(t *testing.T) {
	w := newWorld(t)
	there := w.tree()
	path := w.scan(w.home)
	ctx, cancel := context.WithCancel(t.Context())
	before, lookups := lstat, 0
	lstat = func(at string, st *unix.Stat_t) error {
		if strings.HasPrefix(at, there+"/") {
			cancel()
			lookups++
		}
		return before(at, st)
	}
	if p, err := Make(ctx, w.request(path)); p != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("%v, %v", p, err)
	}
	if lookups != 1 {
		t.Errorf("%d lookups at the target, and the first one was cancelled", lookups)
	}
}

func TestMake_SeenNeedsTheSameVolume(t *testing.T) {
	for name, more := range map[string]bool{"alone": false, "next to an entry": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.tree()
			entries := 0
			if more {
				w.file(w.home+"/Documents/more/film", big, 800)
				entries = 1
			}
			req, lookups := w.request(w.scan(w.home)), 0
			req.Volume = func(string) (mount.Volume, error) {
				v := w.volume
				if lookups++; lookups > 1 {
					v.UUID = "U-2"
				}
				return v, nil
			}
			p, err := Make(t.Context(), req)
			w.check(err)
			if len(p.Seen) != 0 || lookups != 2 || w.why(p) != "Documents/old: its target can't be checked: another volume was connected there during the check" {
				t.Fatalf("seen %d, %d lookups, undecided %q", len(p.Seen), lookups, w.why(p))
			}
			if c := p.Undecided[0]; c.Dir == 0 || c.Indexed != w.old {
				t.Errorf("undecided %+v", c)
			}
			if len(p.Entries) != entries || len(p.Destinations) != entries || more && p.Destinations[0].Problem != ProblemSwapped {
				t.Errorf("entries %q, destinations %+v", w.moves(p), p.Destinations)
			}
		})
	}
}

// A saved plan gets the refusal that it always had, without a comparison.
func TestCheck_RefusesWhatIsThereByNow(t *testing.T) {
	w := newWorld(t)
	path := w.saved()
	there := w.drive + "/Docs/old"
	w.twin(w.old, there)
	before := lstat
	lstat = func(at string, st *unix.Stat_t) error {
		if strings.HasPrefix(at, there+"/") {
			t.Errorf("looked at %s", at)
		}
		return before(at, st)
	}
	_, _, err := w.recheck(path)
	want := "~/Documents/old: it is not in a plan made now: something is already at its target " + there + "\n" + makeNew
	if !errors.As(err, new(Refused)) || err.Error() != want {
		t.Errorf("err = %v, want %s", err, want)
	}
}

// Every byte is from before a plan looked at what is there, so an earlier diskmap reads the file too.
func TestSave_Bytes(t *testing.T) {
	w := newWorld(t)
	p := w.make()
	path, err := p.Save(t.Context(), w.data)
	w.check(err)
	got, err := os.ReadFile(path)
	w.check(err)
	e := p.Entries[0]
	stamp := func(at time.Time) string { return at.Format(time.RFC3339Nano) }
	if want := fmt.Sprintf(`{
  "format": 2,
  "id": %q,
  "created": %q,
  "index": %q,
  "scan_id": %q,
  "scan_ended": %q,
  "destinations": [
    {
      "name": "nas",
      "root": %q,
      "volume_uuid": "U-1"
    }
  ],
  "entries": [
    {
      "id": %q,
      "source": %q,
      "destination_name": "nas",
      "destination": %q,
      "kind": "folder",
      "files": 2,
      "folders": 1,
      "links": 0,
      "logical_bytes": %d,
      "allocated_bytes": %d,
      "newest": %q,
      "contents": %q,
      "reason": %q,
      "warnings": []
    }
  ]
}
`, p.ID, stamp(p.Created), p.Index, p.ScanID, stamp(p.ScanEnded), w.drive, e.ID, w.old, w.drive+"/Docs/old", int64(big+10), e.Allocated, stamp(e.Newest), e.Contents, e.Reason); string(got) != want {
		t.Errorf("saved\n%s\nwant\n%s", got, want)
	}
}

func TestPlan_SeenText(t *testing.T) {
	e := Entry{Source: "/home/me/a", DestinationName: "nas", Destination: "/mnt/nas/a", Files: 1200}
	p := &Plan{}
	if got := p.SeenTitle(); got != "" {
		t.Errorf("title without rows %q", got)
	}
	p.Seen = []Entry{e}
	if got := p.SeenTitle(); got != "Already at the destination, not verified: 1 folder" {
		t.Errorf("title %q", got)
	}
	const note = "In a run of a saved plan, this folder will be read and recorded, not copied. This check did not compare the contents, so keep the originals. If diskmap made the copy itself, diskmap moves says whether it was verified."
	if got := p.SeenNote(); got != note {
		t.Errorf("note %q", got)
	}
	p.Seen = append(p.Seen, e)
	if got := p.SeenNote(); got != strings.Replace(note, "this folder", "these folders", 1) {
		t.Errorf("note for two %q", got)
	}
	e.Warnings = []string{WarnLeftOut}
	at := e.SeenAt()
	if !slices.Equal(at, []string{"at /mnt/nas/a on nas, 1,200 files", "Warning: links and special files directly in this folder are not included."}) {
		t.Errorf("place %q", at)
	}
	found := Comparison{There: 1, New: 1, Differing: 1, Links: 1, Others: 1, Extra: 1}
	many := Comparison{There: 4120, New: 850, Differing: 30, Links: 3, Others: 2, Extra: 2}
	for _, said := range append(at, p.SeenTitle(), p.SeenNote(), found.String(), many.String()) {
		for _, word := range []string{"safe", "delete", "remove", "removal", "free", "backed up", "backup"} {
			if strings.Contains(strings.ToLower(said), word) {
				t.Errorf("%q is in %q", word, said)
			}
		}
	}
	if got := many.String(); got != "By size and time, 4,120 of 5,000 files are already there, 30 differ, 850 are new, 3 links differ, 2 links or folders are not there, 2 other items are only there" {
		t.Errorf("counts %q", got)
	}
}
