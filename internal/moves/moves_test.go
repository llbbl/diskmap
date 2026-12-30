package moves

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/plan"
)

// odd has a control character, a newline, a direction change and invalid UTF-8.
const odd = "a\x1b[2J\n\u202e\xff b"

// place is a data_dir with an index and a folder with the config.
type place struct {
	data, config string
	paths        [2]string
}

func newPlace(t *testing.T) place {
	t.Helper()
	base := t.TempDir()
	p := place{data: base + "/data", config: base + "/conf/config.toml"}
	if err := errors.Join(os.Mkdir(p.data, 0o755), os.Mkdir(base+"/conf", 0o755), os.WriteFile(p.data+"/index", nil, 0o600), os.WriteFile(p.config, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	p.paths = [2]string{p.data + "/moves.db", base + "/conf/moves.db"}
	return p
}

func (p place) open(t *testing.T) *Record {
	t.Helper()
	r, err := Open(p.data, p.config)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func shut(t *testing.T, r *Record) {
	t.Helper()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

// disk returns the contents of everything below the place, apart from the lock and empty journals.
func (p place) disk(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{}
	if err := filepath.WalkDir(filepath.Dir(p.data), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		found[path] = d.Type().String()
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			found[path] += string(data)
			if d.Name() == "moves.lock" || strings.HasSuffix(path, "-journal") && len(data) == 0 {
				delete(found, path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func (p place) unchanged(t *testing.T, before map[string]string) {
	t.Helper()
	after := p.disk(t)
	if !maps.Equal(before, after) {
		t.Errorf("files changed: before %q, after %q", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
}

// sql runs a statement on one of the files without any check.
func (p place) sql(t *testing.T, i int, query string) {
	t.Helper()
	db, err := connect("file:" + p.paths[i] + "?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(query)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

type contents struct {
	Moves []Move
	Files map[string][]File
}

func (p place) contents(t *testing.T, i int) contents {
	t.Helper()
	db, err := open(p.paths[i], readOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	c := contents{Files: map[string][]File{}}
	if c.Moves, err = db.moves(); err != nil {
		t.Fatal(err)
	}
	for _, m := range c.Moves {
		for f, err := range db.files(m.ID) {
			if err != nil {
				t.Fatal(err)
			}
			c.Files[m.ID] = append(c.Files[m.ID], f)
		}
	}
	return c
}

// same returns what both files have.
func (p place) same(t *testing.T) contents {
	t.Helper()
	a, b := p.contents(t, 0), p.contents(t, 1)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("the files differ:\n%+v\n%+v", a, b)
	}
	return a
}

func sample() Move {
	return Move{Plan: "abc", Entry: "e1", Source: "/home/" + odd, DestinationName: "nas", Root: "/drive",
		Destination: "/drive/" + odd, VolumeUUID: "u-u", Kind: plan.Folder, Files: 2, Bytes: 10}
}

func sampleFiles() []File {
	return []File{
		{Path: ".", Kind: Folder, Mtime: 5, Mode: 0o700, UID: 501, GID: 20, Created: 3},
		{Path: odd, Kind: Regular, Size: 7, SHA256: [32]byte{1, 31: 2}, Mtime: 1_700_000_000_123_456_789, Mode: 0o4755, UID: 1 << 31, Dev: 1<<63 + 1, Ino: 1<<64 - 1, Ctime: -7, Lost: "owner"},
		{Path: "dir", Kind: Folder, Mtime: -5, Mode: 0o755},
		{Path: "dir/empty", Kind: Regular, SHA256: [32]byte{9}, Mtime: 1},
		{Path: "dir/link", Kind: Link, Size: 3, Target: "\xfe\n\x00", Mode: 0o777},
	}
}

func begin(t *testing.T, r *Record) string {
	t.Helper()
	id, err := r.Begin(sample())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// returning stands for the mark that a copy back began, which is no state.
const returning State = 100

// enter makes one state change, or sets that mark.
func enter(r *Record, id string, to State) error {
	switch to {
	case Verified:
		return r.Verify(id, sampleFiles())
	case returning:
		return r.BeginReturn(id)
	}
	return r.Change(id, to)
}

func entered(m Move, to State) bool {
	if to == returning {
		return m.Returning()
	}
	return m.State == to && m.At[to] != 0
}

// ways has the states on the way to each state. Failed is possible from two.
var ways = map[string][]State{
	"copying": nil, "verified": {Verified}, "removing": {Verified, Removing}, "done": {Verified, Removing, Done},
	"failed early": {Failed}, "failed late": {Verified, Failed},
	"returning from verified": {Verified, returning}, "returning from removing": {Verified, Removing, returning}, "returning from done": {Verified, Removing, Done, returning},
	"returned from verified": {Verified, returning, Returned}, "returned from removing": {Verified, Removing, returning, Returned}, "returned": {Verified, Removing, Done, returning, Returned},
}

func reach(t *testing.T, r *Record, way []State) string {
	t.Helper()
	id := begin(t, r)
	for _, s := range way {
		if err := enter(r, id, s); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestRecord_KeepsEverythingInBoth(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	id := begin(t, r)
	if strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" || len(id) < 20 {
		t.Errorf("ID %q", id)
	}
	want := sample()
	want.ID = id
	files := sampleFiles()
	for i, s := range []State{Copying, Verified, Removing, Done, returning, Returned} {
		if s != Copying {
			if err := enter(r, id, s); err != nil {
				t.Fatal(err)
			}
		}
		c := p.same(t)
		if !entered(c.Moves[0], s) {
			t.Errorf("no time for step %d", i)
		}
		if s == returning {
			want.ReturningAt = c.Moves[0].ReturningAt
			s = Done // the state stays
		} else {
			want.State, want.At[s] = s, c.Moves[0].At[s]
		}
		if s == Verified {
			want.Manifest = c.Moves[0].Manifest
		}
		if (c.Moves[0].Manifest == [32]byte{}) != (s == Copying) {
			t.Errorf("%s: manifest %x", s, c.Moves[0].Manifest)
		}
		if len(c.Moves) != 1 || c.Moves[0] != want {
			t.Errorf("%s: got %+v, want %+v", s, c.Moves, want)
		}
		var stored []File
		for f, err := range r.Files(id) {
			if err != nil {
				t.Fatal(err)
			}
			stored = append(stored, f)
		}
		if i == 0 && stored != nil || i > 0 && !(len(stored) == len(files) && !slices.ContainsFunc(files, func(f File) bool { return !slices.Contains(stored, f) })) {
			t.Errorf("%s: files %+v", s, stored)
		}
		if all, err := r.All(); err != nil || !slices.Equal(all, c.Moves) {
			t.Errorf("%s: all %v, %v", s, all, err)
		}
	}
	shut(t, r)
	for _, path := range p.paths {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%v, %v", st.Mode(), err)
		}
	}
	before := p.disk(t)
	shut(t, p.open(t))
	p.unchanged(t, before)
}

func TestChange_OnlyForward(t *testing.T) {
	allowed := map[string][]State{"copying": {Verified, Failed}, "verified": {Removing, Failed, returning}, "removing": {Done, returning}, "done": {returning},
		"returning from verified": {Returned}, "returning from removing": {Returned}, "returning from done": {Returned}}
	for name, way := range ways {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPlace(t)
			r := p.open(t)
			defer shut(t, r)
			for _, to := range []State{Copying, Verified, Failed, Removing, Done, returning, Returned} {
				id := reach(t, r, way)
				before := p.disk(t)
				err := enter(r, id, to)
				if slices.Contains(allowed[name], to) {
					if m := byID(p.same(t).Moves)[id]; err != nil || !entered(m, to) {
						t.Errorf("to %d: %v, now %s", to, err, m.Status())
					}
					continue
				}
				// A copy back that is tried again keeps its first mark.
				if again := to == returning && strings.HasPrefix(name, "returning"); (err == nil) != again {
					t.Errorf("to %d: err = %v", to, err)
				}
				p.unchanged(t, before)
			}
		})
	}
}

func TestVerify_Refuses(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	defer shut(t, r)
	id := begin(t, r)
	before := p.disk(t)
	edited := func(edit func(f []File)) []File {
		f := sampleFiles()
		edit(f)
		return f
	}
	for name, files := range map[string][]File{
		"none":       nil,
		"too few":    sampleFiles()[:3],
		"other size": edited(func(f []File) { f[1].Size++ }),
		"outside":    edited(func(f []File) { f[2].Path = "../x" }),
		"absolute":   edited(func(f []File) { f[2].Path = "/x" }),
		"not clean":  edited(func(f []File) { f[2].Path = "x/../y" }),
		"no name":    edited(func(f []File) { f[2].Path = "" }),
		"overflow":   edited(func(f []File) { f[1].Size, f[3].Size, f[4].Size = math.MaxInt64, math.MaxInt64, 12 }),
	} {
		if err := r.Verify(id, files); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := r.Change(id, Verified); err == nil {
		t.Error("verified without files")
	}
	if err := r.Change("nothing", Failed); err == nil {
		t.Error("changed an unknown move")
	}
	p.unchanged(t, before)
	if err := r.Verify(id, sampleFiles()); err != nil {
		t.Error(err)
	}
}

func TestSchema_Refuses(t *testing.T) {
	for name, edit := range map[string]func(*Move, []File){
		"no files":       func(m *Move, _ []File) { m.Files = 0 },
		"no source":      func(m *Move, _ []File) { m.Source = "" },
		"unknown kind":   func(m *Move, _ []File) { m.Kind = "x" },
		"no hash":        func(_ *Move, f []File) { f[1].SHA256 = [32]byte{} },
		"hash of folder": func(_ *Move, f []File) { f[0].SHA256[0] = 1 },
		"no target":      func(_ *Move, f []File) { f[4].Target = "" },
		"negative size":  func(_ *Move, f []File) { f[1].Size, f[3].Size = 8, -1 },
		"same path":      func(_ *Move, f []File) { f[0].Path = "dir" },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t)
			r := p.open(t)
			defer shut(t, r)
			m, files := sample(), sampleFiles()
			edit(&m, files)
			id, err := r.Begin(m)
			before := p.disk(t)
			if err == nil {
				err = r.Verify(id, files)
			}
			if err == nil {
				t.Error("no error")
			}
			p.unchanged(t, before)
		})
	}
}

// failing makes one of the files refuse the next change until fix is called. The files of a move
// come after its state, so a failure there also shows that the state is rolled back.
func (p place) failing(t *testing.T, i int, to State) (fix func()) {
	t.Helper()
	table := "moves"
	if to == Verified {
		table = "files"
	}
	p.sql(t, i, "CREATE TRIGGER fail BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT, 'broken drive'); END")
	return func() { p.sql(t, i, "DROP TRIGGER fail") }
}

func TestWrite_StoppedBetweenTheFiles(t *testing.T) {
	for name, way := range ways {
		for _, failed := range []int{0, 1} {
			for _, swapped := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, file %d fails, swapped %t", name, failed, swapped), func(t *testing.T) {
					t.Parallel()
					p := newPlace(t)
					r := p.open(t)
					begin(t, r) // another one, which must stay as it is
					var id string
					to := Copying
					if len(way) > 0 {
						to = way[len(way)-1]
						id = reach(t, r, way[:len(way)-1])
					}
					old := p.same(t)
					fix := p.failing(t, failed, to)
					before := p.disk(t)

					var err error
					if to == Copying {
						_, err = r.Begin(sample())
					} else {
						err = enter(r, id, to)
					}
					if err == nil || !strings.Contains(err.Error(), "broken drive") || !strings.Contains(err.Error(), p.paths[failed]) {
						t.Fatalf("err = %v", err)
					}
					if failed == 0 {
						p.unchanged(t, before)
					} else if now := p.contents(t, 0); reflect.DeepEqual(now, old) || !reflect.DeepEqual(p.contents(t, 1), old) {
						t.Error("the first file must be one step ahead of the second")
					}
					if _, err := r.Begin(sample()); err == nil || !strings.Contains(err.Error(), "opened again") {
						t.Errorf("err = %v", err)
					}
					if _, err := r.All(); err == nil {
						t.Error("listed moves after a failed change")
					}
					shut(t, r)
					fix()

					if swapped {
						if err := errors.Join(os.Rename(p.paths[0], p.data+"/x"), os.Rename(p.paths[1], p.paths[0]), os.Rename(p.data+"/x", p.paths[1])); err != nil {
							t.Fatal(err)
						}
					}
					ahead := p.contents(t, 0)
					if swapped {
						ahead = p.contents(t, 1)
					}
					shut(t, p.open(t))
					if now := p.same(t); !reflect.DeepEqual(now, ahead) {
						t.Errorf("repaired to %+v\nwant %+v", now, ahead)
					} else if failed == 1 && !slices.ContainsFunc(now.Moves, func(m Move) bool { return entered(m, to) }) {
						t.Errorf("no move is at step %d", to)
					}
				})
			}
		}
	}
}

func TestOpen_SeveralStepsBehind(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	id := begin(t, r)
	shut(t, r)
	old, err := os.ReadFile(p.paths[1])
	if err != nil {
		t.Fatal(err)
	}
	r = p.open(t)
	for _, s := range ways["returned"] {
		if err := enter(r, id, s); err != nil {
			t.Fatal(err)
		}
	}
	begin(t, r)
	shut(t, r)
	want := p.same(t)
	if err := os.WriteFile(p.paths[1], old, 0o600); err != nil {
		t.Fatal(err)
	}
	shut(t, p.open(t))
	if now := p.same(t); !reflect.DeepEqual(now, want) {
		t.Errorf("got %+v, want %+v", now, want)
	}
}

func TestOpen_Contradiction(t *testing.T) {
	for name, tc := range map[string]struct {
		way    []State
		change string
	}{
		"source":              {nil, "UPDATE moves SET source = x'2f78'"},
		"target":              {nil, "UPDATE moves SET destination = x'2f78'"},
		"plan":                {nil, "UPDATE moves SET plan = 'x'"},
		"time":                {nil, "UPDATE moves SET copying_at = copying_at + 1"},
		"behind, other time":  {ways["done"], "UPDATE moves SET done_at = NULL, removing_at = 1"},
		"failed and removing": {ways["removing"], "UPDATE moves SET removing_at = NULL, failed_at = 1"},
		"failed and verified": {ways["verified"], "DELETE FROM files; UPDATE moves SET manifest = NULL, verified_at = NULL, failed_at = 1"},
		"failed twice":        {ways["failed late"], "DELETE FROM files; UPDATE moves SET manifest = NULL, verified_at = NULL"},

		"other mark":                         {ways["returning from done"], "UPDATE moves SET returning_at = returning_at + 1"},
		"returned, other mark":               {ways["returned"], "UPDATE moves SET returning_at = 1, returned_at = NULL"},
		"returned, other time":               {ways["returned"], "UPDATE moves SET returned_at = returned_at + 1"},
		"returning and removing":             {ways["returning from removing"], "UPDATE moves SET removing_at = 1"},
		"returned and failed":                {ways["returned from verified"], "UPDATE moves SET returned_at = NULL, returning_at = NULL, failed_at = 1"},
		"verified and removing, same mark":   {ways["returning from removing"], "UPDATE moves SET removing_at = NULL"},
		"verified and done, same mark":       {ways["returning from done"], "UPDATE moves SET removing_at = NULL, done_at = NULL"},
		"done missing in one, both returned": {ways["returned"], "UPDATE moves SET done_at = NULL"},
		"returned without a mark":            {ways["returned"], "UPDATE moves SET returned_at = NULL, returning_at = NULL, done_at = 1"},
	} {
		for i := range 2 {
			t.Run(fmt.Sprintf("%s in file %d", name, i), func(t *testing.T) {
				t.Parallel()
				p := newPlace(t)
				r := p.open(t)
				id := reach(t, r, tc.way)
				shut(t, r)
				p.sql(t, i, tc.change)
				// Something that could be repaired, but must not be now.
				p.sql(t, 1-i, "INSERT INTO moves (id, plan, entry, source, destination_name, root, destination, volume_uuid, kind, files, bytes, copying_at) VALUES ('A', 'p', 'e', x'2f', '', x'2f', x'2f', '', 'files', 1, 1, 1)")
				before := p.disk(t)
				_, err := Open(p.data, p.config)
				if err == nil {
					t.Fatal("no error")
				}
				for _, want := range []string{p.paths[0], p.paths[1], id, "contradict"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("err = %v, want %q", err, want)
					}
				}
				p.unchanged(t, before)
				list, err := Read(p.data, p.config)
				if err != nil || len(list.Moves) != 2 || len(list.Notes) == 0 {
					t.Errorf("read %+v, %v", list, err)
				}
				if !list.Unusable || !strings.Contains(strings.Join(list.Notes, ""), "contradict") {
					t.Errorf("notes %q", list.Notes)
				}
				if strings.Contains(strings.Join(list.Notes, ""), "about 2 moves") {
					t.Errorf("a contradiction is also described as normal: %q", list.Notes)
				}
				p.unchanged(t, before)
			})
		}
	}
}

// Both functions see the same broken files. Neither may touch what is there.
func TestOpenAndRead_Unusable(t *testing.T) {
	for name, tc := range map[string]struct {
		break_ func(p place, path, other string) error
		open   string // in the error, empty if it works
		read   string // in the note
		empty  bool   // Read finds nothing
	}{
		"missing": {break_: func(_ place, path, _ string) error { return os.Remove(path) }, read: "is missing"},
		"garbage": {break_: func(_ place, path, _ string) error {
			return os.WriteFile(path, []byte(strings.Repeat("garbage", 1000)), 0o600)
		},
			open: "not a database", read: "not a database"},
		"empty": {break_: func(_ place, path, _ string) error { return os.Truncate(path, 0) }, open: "damaged", read: "damaged"},
		"cut":   {break_: func(_ place, path, _ string) error { return os.Truncate(path, 5000) }, open: "malformed", read: "malformed"},
		"newer": {break_: func(p place, path, _ string) error {
			return exe(path, fmt.Sprint("PRAGMA user_version = ", schemaVersion+1))
		}, open: "newer diskmap", read: "newer diskmap"},
		"folder":    {break_: func(_ place, path, _ string) error { return errors.Join(os.Remove(path), os.Mkdir(path, 0o755)) }, open: "not a regular", read: "not a regular"},
		"link":      {break_: func(_ place, path, other string) error { return errors.Join(os.Remove(path), os.Symlink(other, path)) }, open: "not a regular", read: "not a regular"},
		"dead link": {break_: func(_ place, path, _ string) error { return errors.Join(os.Remove(path), os.Symlink("nowhere", path)) }, open: "not a regular", read: "not a regular"},
		"journal left": {break_: func(_ place, path, _ string) error {
			return errors.Join(os.Remove(path), os.WriteFile(path+"-journal", []byte("x"), 0o600))
		}, open: "still has a change", read: "still has a change"},
	} {
		for i := range 2 {
			t.Run(fmt.Sprintf("%s, file %d", name, i), func(t *testing.T) {
				t.Parallel()
				p := newPlace(t)
				r := p.open(t)
				reach(t, r, ways["verified"])
				shut(t, r)
				want := p.same(t)
				if err := tc.break_(p, p.paths[i], p.paths[1-i]); err != nil {
					t.Fatal(err)
				}
				before := p.disk(t)
				list, err := Read(p.data, p.config)
				if list.Unusable != (tc.open != "") {
					t.Errorf("unusable: %t", list.Unusable)
				}
				if err != nil || !reflect.DeepEqual(list.Moves, want.Moves) || len(list.Notes) != 1 ||
					!strings.Contains(list.Notes[0], tc.read) || !strings.Contains(list.Notes[0], p.paths[i]) || !strings.Contains(list.Notes[0], p.paths[1-i]) {
					t.Errorf("read %+v, %v", list, err)
				}
				p.unchanged(t, before)
				r, err = Open(p.data, p.config)
				if tc.open == "" {
					if err != nil {
						t.Fatal(err)
					}
					shut(t, r)
					if now := p.same(t); !reflect.DeepEqual(now, want) {
						t.Errorf("made again as %+v", now)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.open) || !strings.Contains(err.Error(), p.paths[i]) {
					t.Errorf("err = %v", err)
				}
				p.unchanged(t, before)

				// The other one can't help either.
				if err := os.Remove(p.paths[1-i]); err != nil {
					t.Fatal(err)
				}
				before = p.disk(t)
				if _, err := Open(p.data, p.config); err == nil {
					t.Error("opened without a usable file")
				}
				if list, err := Read(p.data, p.config); err == nil {
					t.Errorf("read %+v", list)
				}
				p.unchanged(t, before)
			})
		}
	}
}

func exe(path, query string) error {
	db, err := connect("file:" + path + "?mode=rw")
	if err != nil {
		return err
	}
	_, err = db.Exec(query)
	return errors.Join(err, db.Close())
}

func TestOpenAndRead_SameFile(t *testing.T) {
	refused := func(t *testing.T, p place) {
		t.Helper()
		before := p.disk(t)
		if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), "needs two") {
			t.Errorf("err = %v", err)
		}
		if _, err := Read(p.data, p.config); err == nil || !strings.Contains(err.Error(), "needs two") {
			t.Errorf("err = %v", err)
		}
		p.unchanged(t, before)
	}
	t.Run("folder", func(t *testing.T) {
		p := newPlace(t)
		p.data = filepath.Dir(p.config)
		refused(t, p)
	})
	t.Run("linked folder", func(t *testing.T) {
		p := newPlace(t)
		if err := errors.Join(os.RemoveAll(p.data), os.Symlink(filepath.Dir(p.config), p.data)); err != nil {
			t.Fatal(err)
		}
		refused(t, p)
	})
	t.Run("hard link", func(t *testing.T) {
		p := newPlace(t)
		shut(t, p.open(t))
		if err := errors.Join(os.Remove(p.paths[1]), os.Link(p.paths[0], p.paths[1])); err != nil {
			t.Fatal(err)
		}
		refused(t, p)
	})
}

func TestRead_NothingYet(t *testing.T) {
	p := newPlace(t)
	list, err := Read(p.data, p.config)
	if err != nil || len(list.Moves) != 0 || len(list.Notes) != 0 {
		t.Errorf("read %+v, %v", list, err)
	}
	if found := p.disk(t); len(found) != 5 {
		t.Errorf("created %q", slices.Sorted(maps.Keys(found)))
	}
	if err := os.RemoveAll(p.data); err != nil {
		t.Fatal(err)
	}
	// The drive with the other file could be unplugged, so this is not an empty record.
	if _, err := Read(p.data, p.config); err == nil || !strings.Contains(err.Error(), "drive not mounted") {
		t.Errorf("err = %v", err)
	}
	if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), "drive not mounted") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Lstat(p.data); err == nil {
		t.Error("created data_dir")
	}
}

func TestRead_FurtherAhead(t *testing.T) {
	for ahead := range 2 {
		p := newPlace(t)
		r := p.open(t)
		first := reach(t, r, ways["removing"])
		second := begin(t, r)
		shut(t, r)
		p.sql(t, 1-ahead, "UPDATE moves SET removing_at = NULL WHERE id = '"+first+"'; DELETE FROM moves WHERE id = '"+second+"'")
		before := p.disk(t)
		list, err := Read(p.data, p.config)
		if err != nil || len(list.Moves) != 2 || list.Moves[0].ID != second || list.Moves[1].ID != first || list.Moves[1].State != Removing {
			t.Errorf("read %+v, %v", list, err)
		}
		if len(list.Notes) != 1 || !strings.Contains(list.Notes[0], "differ about 2 moves") {
			t.Errorf("notes %q", list.Notes)
		}
		p.unchanged(t, before)
	}
}

// A process that dies in the middle of a change can leave a journal that has to be rolled back.
func TestOpenAndRead_InterruptedChange(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	id := begin(t, r)
	shut(t, r)
	want := p.same(t)

	db, err := connect("file:" + p.paths[1] + "?mode=rw&_pragma=cache_size(5)")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 5000) INSERT INTO files SELECT ?, CAST(i AS BLOB), 'folder', 0, NULL, 0, 0, 0, 0, NULL, NULL, 0, 0, 0, NULL FROM n", id)
	if err != nil {
		t.Fatal(err)
	}
	half, errHalf := os.ReadFile(p.paths[1])
	journal, errJournal := os.ReadFile(p.paths[1] + "-journal")
	if err := errors.Join(errHalf, errJournal, tx.Rollback(), db.Close(), os.WriteFile(p.paths[1], half, 0o600), os.WriteFile(p.paths[1]+"-journal", journal, 0o600)); err != nil {
		t.Fatal(err)
	}
	if len(journal) == 0 || len(half) < 100_000 {
		t.Fatalf("not interrupted: journal %d, file %d", len(journal), len(half))
	}

	before := p.disk(t)
	list, err := Read(p.data, p.config)
	if err != nil || list.Unusable || !reflect.DeepEqual(list.Moves, want.Moves) || len(list.Notes) != 1 || !strings.Contains(list.Notes[0], p.paths[1]+" can't be used: a change to it was interrupted") {
		t.Errorf("read %+v, %v", list, err)
	}
	p.unchanged(t, before)
	shut(t, p.open(t))
	if now := p.same(t); !reflect.DeepEqual(now, want) {
		t.Errorf("got %+v, want %+v", now, want)
	}
}

func TestReady_FileReplaced(t *testing.T) {
	for i := range 2 {
		p := newPlace(t)
		r := p.open(t)
		id := begin(t, r)
		if err := os.Rename(p.paths[i], p.paths[i]+".old"); err != nil {
			t.Fatal(err)
		}
		before := p.disk(t)
		if err := r.Change(id, Failed); err == nil {
			t.Error("wrote to a file that is gone")
		}
		p.unchanged(t, before)
		shut(t, r)
	}
}

func TestOpen_OneRunAtATime(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	begin(t, r)
	start := time.Now()
	if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), "another run of diskmap") {
		t.Errorf("err = %v", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Errorf("waited %s", waited)
	}
	if list, err := Read(p.data, p.config); err != nil || len(list.Moves) != 1 {
		t.Errorf("read %+v, %v", list, err)
	}
	shut(t, r)
	shut(t, p.open(t))
}

// TestHelper_BeginForever is the process that TestOpen_AfterKill kills.
func TestHelper_BeginForever(t *testing.T) {
	data := os.Getenv("DISKMAP_TEST_DATA")
	if data == "" {
		t.Skip("only for another test")
	}
	r, err := Open(data, os.Getenv("DISKMAP_TEST_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	ready := false
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); {
		id, err := r.Begin(sample())
		if err == nil {
			err = r.Verify(id, sampleFiles())
		}
		if err != nil {
			t.Fatal(err)
		}
		if !ready {
			ready = true
			fmt.Println("ready")
		}
	}
}

func TestOpen_AfterKill(t *testing.T) {
	p := newPlace(t)
	for round := range 5 {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelper_BeginForever$")
		cmd.Env = append(os.Environ(), "DISKMAP_TEST_DATA="+p.data, "DISKMAP_TEST_CONFIG="+p.config)
		out, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
			t.Fatalf("%q, %v", line, err)
		}
		if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), "another run of diskmap") {
			t.Errorf("err = %v", err)
		}
		time.Sleep(time.Duration(50+13*round) * time.Millisecond)
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait() // it was killed
		cancel()
		if _, err := Read(p.data, p.config); err != nil {
			t.Error(err)
		}
		shut(t, p.open(t))
		if c := p.same(t); len(c.Moves) == 0 {
			t.Error("nothing was recorded")
		}
	}
}

// Two configs can share a data_dir, and one config can be reached through a link in another folder.
func TestOpen_OneRunPerDataDir(t *testing.T) {
	p := newPlace(t)
	other := filepath.Dir(p.data) + "/other/config.toml"
	if err := errors.Join(os.Mkdir(filepath.Dir(other), 0o755), os.Symlink(p.config, other)); err != nil {
		t.Fatal(err)
	}
	r := p.open(t)
	defer shut(t, r)
	begin(t, r)
	before := p.disk(t)
	if _, err := Open(p.data, other); err == nil || !strings.Contains(err.Error(), "another run of diskmap") {
		t.Errorf("err = %v", err)
	}
	p.unchanged(t, before)
}

func TestReady_LockReplaced(t *testing.T) {
	for i := range 2 {
		p := newPlace(t)
		r := p.open(t)
		id := begin(t, r)
		if err := os.Remove(filepath.Dir(p.paths[i]) + "/moves.lock"); err != nil {
			t.Fatal(err)
		}
		if err := r.Change(id, Failed); err == nil {
			t.Error("went on without its lock")
		}
		shut(t, r)
	}
}

func TestOpenAndRead_EmptyMountFolder(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	id := begin(t, r)
	shut(t, r)
	if err := errors.Join(os.Rename(p.data, p.data+".unplugged"), os.Mkdir(p.data, 0o755)); err != nil {
		t.Fatal(err)
	}
	before := p.disk(t)
	if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), "drive not mounted") {
		t.Errorf("err = %v", err)
	}
	if list, err := Read(p.data, p.config); err != nil || len(list.Moves) != 1 || list.Moves[0].ID != id || len(list.Notes) != 1 || !strings.Contains(list.Notes[0], "drive not mounted") {
		t.Errorf("read %+v, %v", list, err)
	}
	p.unchanged(t, before)
	if err := os.Remove(p.paths[1]); err != nil {
		t.Fatal(err)
	}
	if list, err := Read(p.data, p.config); err == nil {
		t.Errorf("read %+v", list)
	}
}

func TestOpen_ForeignDatabaseIsLeftAlone(t *testing.T) {
	for _, mode := range []string{"delete", "wal"} {
		for i := range 2 {
			p := newPlace(t)
			if err := errors.Join(os.WriteFile(p.paths[i], nil, 0o600), exe(p.paths[i], "PRAGMA journal_mode = "+mode+"; PRAGMA user_version = 1; CREATE TABLE notes (x)")); err != nil {
				t.Fatal(err)
			}
			before := p.disk(t)
			if _, err := Open(p.data, p.config); err == nil {
				t.Error("no error")
			}
			p.unchanged(t, before)
			if _, err := Read(p.data, p.config); err == nil {
				t.Error("read it")
			}
			p.unchanged(t, before)
		}
	}
}

// The list decides what will be removed, so it has to be exactly the one that was verified.
func TestOpen_ChangedList(t *testing.T) {
	behind := "DELETE FROM files; UPDATE moves SET manifest = NULL, verified_at = NULL"
	extra := func(path string) string {
		return "INSERT INTO files SELECT id, CAST('" + path + "' AS BLOB), 'folder', 0, NULL, 0, 0, 0, 0, NULL, NULL, 0, 0, 0, NULL FROM moves"
	}
	where := func(change, path string) string { return change + " WHERE path = CAST('" + path + "' AS BLOB)" }
	for name, change := range map[string]string{
		"missing file":   where("DELETE FROM files", "dir/empty"),
		"missing folder": where("DELETE FROM files", "dir"),
		"missing link":   where("DELETE FROM files", "dir/link"),
		"none":           "DELETE FROM files",
		"extra folder":   extra("dir2"),
		"renamed":        where("UPDATE files SET path = CAST('dir/other' AS BLOB)", "dir/empty"),
		"outside":        where("UPDATE files SET path = CAST('../outside' AS BLOB)", "dir/empty"),
		"hash":           where("UPDATE files SET sha256 = zeroblob(32)", "dir/empty"),
		"time":           where("UPDATE files SET ctime = 1", "dir/empty"),
		"lost":           where("UPDATE files SET lost = 'x'", "dir"),
		"source":         "UPDATE moves SET source = x'2f78'",
		"not verified":   behind + "; " + extra("dir2"),
		"of no move":     "UPDATE files SET move = 'x'",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPlace(t)
			r := p.open(t)
			reach(t, r, ways["verified"])
			shut(t, r)
			var good [2][]byte
			for i := range 2 {
				p.sql(t, i, "PRAGMA user_version") // leaves no journal
				data, err := os.ReadFile(p.paths[i])
				if err != nil {
					t.Fatal(err)
				}
				good[i] = data
			}
			for i := range 2 {
				for other, prepare := range map[string]func() error{
					"complete": func() error { return nil },
					"behind":   func() error { return exe(p.paths[1-i], behind) },
					"missing":  func() error { return os.Remove(p.paths[1-i]) },
					"the same": func() error { return exe(p.paths[1-i], change) },
				} {
					if err := errors.Join(os.WriteFile(p.paths[i], good[i], 0o600), os.WriteFile(p.paths[1-i], good[1-i], 0o600), exe(p.paths[i], change), prepare()); err != nil {
						t.Fatal(err)
					}
					before := p.disk(t)
					if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), " is damaged: ") {
						t.Errorf("file %d, other %s: err = %v", i, other, err)
					}
					p.unchanged(t, before)
				}
			}
		})
	}
}

// A name can get lost after a change is in the first file, while the second one is still busy.
func TestChange_NameLostMeanwhile(t *testing.T) {
	for name, path := range map[string]func(p place) string{
		"first file":  func(p place) string { return p.paths[0] },
		"first lock":  func(p place) string { return filepath.Dir(p.paths[0]) + "/moves.lock" },
		"second lock": func(p place) string { return filepath.Dir(p.paths[1]) + "/moves.lock" },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t)
			r := p.open(t)
			defer shut(t, r)
			id := reach(t, r, ways["verified"])
			busy, err := connect("file:" + p.paths[1] + "?mode=rw&_txlock=immediate")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = busy.Close() }()
			tx, err := busy.Begin()
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- r.Change(id, Removing) }()
			for start := time.Now(); p.contents(t, 0).Moves[0].State != Removing; time.Sleep(5 * time.Millisecond) {
				if time.Since(start) > 4*time.Second {
					t.Fatal("the first file wasn't written")
				}
			}
			if err := errors.Join(os.Rename(path(p), path(p)+".away"), tx.Rollback()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err == nil || !strings.Contains(err.Error(), "not in both files") {
				t.Errorf("err = %v", err)
			}
			if err := os.Rename(path(p)+".away", path(p)); err != nil {
				t.Fatal(err)
			}
			if err := r.Change(id, Done); err == nil || !strings.Contains(err.Error(), "opened again") {
				t.Errorf("went on: %v", err)
			}
		})
	}
}

func TestOpenAndRead_SwitchedToWAL(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	begin(t, r)
	shut(t, r)
	p.sql(t, 0, "PRAGMA journal_mode = wal")
	before := p.disk(t)
	if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), "WAL mode") {
		t.Errorf("err = %v", err)
	}
	if list, err := Read(p.data, p.config); err != nil || len(list.Moves) != 1 || len(list.Notes) != 1 || !strings.Contains(list.Notes[0], "WAL mode") {
		t.Errorf("read %+v, %v", list, err)
	}
	p.unchanged(t, before)
}

func TestOpenAndRead_JournalIsAPipe(t *testing.T) {
	p := newPlace(t)
	shut(t, p.open(t))
	journal := p.paths[0] + "-journal"
	if err := os.Remove(journal); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(journal, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("err = %v", err)
	}
	if list, err := Read(p.data, p.config); err != nil || len(list.Notes) != 1 || !strings.Contains(list.Notes[0], "not a regular file") {
		t.Errorf("read %+v, %v", list, err)
	}
	if err := os.Remove(p.paths[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p.data, p.config); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Lstat(p.paths[0]); err == nil {
		t.Error("created the file next to a journal that can't be used")
	}
}

func TestOpen_LockIsASocket(t *testing.T) {
	p := newPlace(t)
	t.Chdir(p.data) // the path of a socket can't be long
	l, err := net.Listen("unix", "moves.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if _, err := Open(p.data, p.config); err == nil {
		t.Error("went on without a lock in data_dir")
	}
}

func TestOpen_LockIsNotAFile(t *testing.T) {
	p := newPlace(t)
	if err := os.Symlink(p.data+"/elsewhere", filepath.Dir(p.config)+"/moves.lock"); err != nil {
		t.Fatal(err)
	}
	before := p.disk(t)
	if _, err := Open(p.data, p.config); err == nil {
		t.Error("followed a link")
	}
	p.unchanged(t, before)
}

func TestOpen_FlushesEveryCommit(t *testing.T) {
	r := newPlace(t).open(t)
	defer shut(t, r)
	for _, db := range r.dbs {
		for pragma, want := range map[string]string{"journal_mode": "truncate", "synchronous": "2", "fullfsync": "1"} {
			var got string
			if err := db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
				t.Errorf("%s = %s, %v", pragma, got, err)
			}
		}
	}
}

func TestReadFiles(t *testing.T) {
	p := newPlace(t)
	r := p.open(t)
	id := reach(t, r, ways["verified"])
	shut(t, r)
	m := p.same(t).Moves[0]
	read := func() error {
		t.Helper()
		before := p.disk(t)
		files, err := ReadFiles(p.data, p.config, m)
		if err == nil && !reflect.DeepEqual(files, p.contents(t, 1).Files[id]) {
			t.Errorf("files %+v", files)
		}
		p.unchanged(t, before)
		return err
	}
	if err := read(); err != nil {
		t.Error(err)
	}
	p.sql(t, 0, "UPDATE files SET size = 8 WHERE size = 7") // the other one is still right
	if err := read(); err != nil {
		t.Error(err)
	}
	p.sql(t, 1, "UPDATE files SET mtime = 1 WHERE size = 7")
	if err := read(); err == nil || !strings.Contains(err.Error(), "another list of files") {
		t.Errorf("err = %v", err)
	}
}
