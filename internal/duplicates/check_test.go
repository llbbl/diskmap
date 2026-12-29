package duplicates

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/transfer"
)

// disk has a home folder with real files, as they were when they were scanned.
type disk struct {
	t                *testing.T
	home             string
	items            []item
	req              CheckRequest
	files, all, read int64            // what Start and Progress got
	opened           []string         // below home
	bytes            map[string]int64 // read after opening each of them
}

func newDisk(t *testing.T) *disk {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := &disk{t: t, home: base + "/home/me", bytes: map[string]int64{}}
	real := open
	open = func(l transfer.Listed) (*transfer.Reading, error) {
		d.opened = append(d.opened, strings.TrimPrefix(filepath.Join(l.Root, l.Path), d.home+"/"))
		return real(l)
	}
	t.Cleanup(func() { open = real })
	return d
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func (d *disk) write(name, content string) {
	d.t.Helper()
	path, when := filepath.Join(d.home, name), time.Unix(7, 5e8)
	must(d.t, os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o600), os.Chtimes(path, when, when))
}

// list adds what is at name to the scan.
func (d *disk) list(name string) {
	d.t.Helper()
	var st unix.Stat_t
	must(d.t, unix.Lstat(filepath.Join(d.home, name), &st))
	d.items = append(d.items, item{path: filepath.Join(d.home, name), size: st.Size, dev: uint64(st.Dev), ino: st.Ino, mode: uint32(st.Mode) & unix.S_IFMT})
}

func (d *disk) put(name, content string) {
	d.t.Helper()
	d.write(name, content)
	d.list(name)
}

func (d *disk) link(name, to string) {
	d.t.Helper()
	must(d.t, os.Link(filepath.Join(d.home, to), filepath.Join(d.home, name)))
}

// scan makes the index. What a test does to the files after that, the index doesn't have.
func (d *disk) scan() {
	d.t.Helper()
	d.req = CheckRequest{Request: Request{Index: build(d.t, index.Scan{Roots: []string{d.home}}, d.items...), Least: 1},
		Start:    func(files, bytes int64) { d.files, d.all = files, bytes },
		Progress: d.progress}
}

func (d *disk) progress(n int) {
	d.read += int64(n)
	d.bytes[d.opened[len(d.opened)-1]] += int64(n)
}

func (d *disk) check() *Checked {
	d.t.Helper()
	d.read, d.opened, d.bytes = 0, nil, map[string]int64{}
	r, err := Check(d.t.Context(), d.req)
	if err != nil {
		d.t.Fatal(err)
	}
	if d.read != r.Checked.Read {
		d.t.Errorf("progress of %d bytes, and %d in the result", d.read, r.Checked.Read)
	}
	return r.Checked
}

// groups has a string for each row, such as "5: a=b+c d" for three files, of which a has a hard link b and a clone c.
func (d *disk) groups(c *Checked) (found []string) {
	for _, g := range c.Groups.Rows {
		var files []string
		for _, f := range g.Copies {
			files = append(files, d.copied(f))
		}
		found = append(found, fmt.Sprintf("%d: %s", g.Size, strings.Join(files, " ")))
	}
	return found
}

func (d *disk) names(s Section) string {
	var names []string
	for _, row := range s.Rows {
		names = append(names, strings.TrimPrefix(row.Path, d.home+"/"))
	}
	return strings.Join(names, " ")
}

func (d *disk) unmatched(c *Checked) string {
	var files []string
	for _, f := range c.Unmatched.Rows {
		files = append(files, d.copied(f))
	}
	return strings.Join(files, " ")
}

func (d *disk) copied(f Copy) string {
	var names []string
	for _, n := range f.Names {
		names = append(names, strings.TrimPrefix(n.Path, d.home+"/"))
	}
	files := []string{strings.Join(names, "=")}
	for _, clone := range f.Clones {
		files = append(files, d.copied(clone))
	}
	return strings.Join(files, "+")
}

func same(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

func TestCheck_Groups(t *testing.T) {
	d := newDisk(t)
	d.put("z", "first")
	d.put("b/other name", "first")
	d.put("a", "again")
	d.put("c", "again")
	d.put("d", "again")
	d.put("alone", "alone")
	d.put("large", "larger")
	d.put("large2", "larger")
	d.put("differs", "123")
	d.put("differs2", "124")
	d.scan()
	c := d.check()
	same(t, "groups", d.groups(c), []string{"6: large large2", "5: a c d", "5: b/other name z"})
	if g := c.Groups; g.Count != 3 || g.Files != 7 || g.Extra != 6+2*5+5 || g.Rows[0].Sum != sha256.Sum256([]byte("larger")) || !g.Rows[0].Copies[0].Modified.Equal(time.Unix(7, 0)) {
		t.Errorf("%+v", g)
	}
	if got := d.unmatched(c); got != "alone differs differs2" || c.Unmatched.Files != 3 || c.Unmatched.Bytes != 11 {
		t.Errorf("unmatched: %+v", c.Unmatched)
	}
	if d.files != 10 || d.all != 48 || d.read != 48 || c.NotRead != nil {
		t.Errorf("announced %d files with %d bytes, read %d: %+v", d.files, d.all, d.read, c)
	}
}

func TestCheck_OpensOnlyCandidates(t *testing.T) {
	d := newDisk(t)
	d.put("docs/a", "12345")
	d.put("docs/b", "12345")
	d.link("docs/alias", "docs/b")
	d.list("docs/alias")
	d.put("docs/single", "123456")
	d.put("docs/linked", "1234567")
	d.link("docs/linked2", "docs/linked")
	d.list("docs/linked2")
	d.put("docs/small", "12")
	d.put("docs/small2", "12")
	d.put("docs/half", "1234")
	d.put("music/half", "1234")
	d.put("music/c", "12345")
	must(t, os.Symlink("12345", d.home+"/docs/symlink"))
	d.list("docs/symlink")
	d.scan()
	d.req.Least, d.req.Folders = 3, []string{d.home + "/docs"}
	if _, err := Find(t.Context(), d.req.Request); err != nil || d.opened != nil {
		t.Errorf("without a check: %v, opened %q", err, d.opened)
	}
	c := d.check()
	slices.Sort(d.opened)
	same(t, "opened", d.opened, []string{"docs/a", "docs/alias", "docs/b"})
	if d.bytes["docs/a"] != 5 || d.bytes["docs/alias"]+d.bytes["docs/b"] != 5 || d.bytes["docs/alias"]*d.bytes["docs/b"] != 0 {
		t.Errorf("read %v, and a hard link must not be read again", d.bytes)
	}
	same(t, "groups", d.groups(c), []string{"5: docs/a docs/alias=docs/b"})
	if g := c.Groups.Rows[0]; g.Files != 2 || g.Names != 3 || c.Groups.Extra != 5 || d.files != 2 || d.read != 10 {
		t.Errorf("%+v, read %d bytes of %d files", g, d.read, d.files)
	}
}

func TestCheck_HardLinkedSinceTheScan(t *testing.T) {
	d := newDisk(t)
	for _, name := range []string{"a", "b", "c"} {
		d.put(name, "12345")
	}
	d.put("x", "123456")
	d.put("y", "123456")
	d.scan()
	must(t, os.Remove(d.home+"/b"), os.Remove(d.home+"/y"))
	d.link("b", "a")
	d.link("y", "x")
	c := d.check()
	same(t, "groups", d.groups(c), []string{"5: a=b c"})
	if d.unmatched(c) != "x=y" || c.Unmatched.Files != 1 || c.Groups.Files != 2 || c.Groups.Extra != 5 || d.read != 16 {
		t.Errorf("read %d bytes, found %+v", d.read, c)
	}
}

// Each name is looked at, because one can lead elsewhere since the scan.
func TestCheck_NamesThatAreNoLongerLinks(t *testing.T) {
	d := newDisk(t)
	d.put("a", "12345")
	for _, name := range []string{"a-edited", "a-gone", "a-longer", "a-still"} {
		d.link(name, "a")
		d.list(name)
	}
	d.put("b1", "54321")
	d.link("b2", "b1")
	d.list("b2")
	d.put("c", "54321")
	d.put("z", "12345")
	d.scan()
	for _, name := range []string{"a-edited", "a-gone", "a-longer", "b1"} {
		must(t, os.Remove(d.home+"/"+name))
	}
	d.write("a-edited", "12x45")
	d.write("a-longer", "123456")
	c := d.check()
	same(t, "groups", d.groups(c), []string{"5: a=a-still z", "5: b2 c"})
	why := map[string]string{}
	for _, row := range c.Failed[Stale].Rows {
		why[strings.TrimPrefix(row.Path, d.home+"/")] = row.Why
	}
	if want := map[string]string{"a-edited": `"a-edited" is no longer the same file as its other names in the scan`, "a-gone": `"a-gone" is no longer there`,
		"a-longer": `"a-longer" has another size or time than in the scan`, "b1": `"b1" is no longer there`}; !maps.Equal(why, want) {
		t.Errorf("got  %q\nwant %q", why, want)
	}
	if d.read != 20 || d.files != 4 || c.Groups.Files != 4 || c.Failed[Stale].Files != 4 || c.Unmatched.Files != 0 {
		t.Errorf("read %d bytes, found %+v", d.read, c)
	}
}

// The scan has names by folder, in the order that it found these.
func TestCheck_SortsNames(t *testing.T) {
	d := newDisk(t)
	d.put("z/f", "12345")
	d.put("b/g", "other")
	d.link("b/f", "z/f")
	d.list("b/f")
	// Whichever inode comes first, one of these pairs is joined in the wrong order.
	for _, name := range []string{"m", "c", "d", "n"} {
		d.put(name, map[string]string{"m": "123456", "c": "123456", "d": "1234567", "n": "1234567"}[name])
	}
	d.scan()
	must(t, os.Remove(d.home+"/c"), os.Remove(d.home+"/n"))
	d.link("c", "m")
	d.link("n", "d")
	if got := d.unmatched(d.check()); got != "d=n c=m b/f=z/f b/g" {
		t.Errorf("got %q", got)
	}
}

func TestCheck_LinkToAFileThatFailed(t *testing.T) {
	d := newDisk(t)
	d.put("a", "12345")
	d.put("b", "12345")
	d.scan()
	must(t, os.Remove(d.home+"/b"))
	d.link("b", "a")
	replaced := false
	d.req.Progress = func(n int) {
		if d.progress(n); n > 0 && !replaced {
			replaced = true
			name := d.opened[0]
			must(t, os.Rename(d.home+"/"+name, d.home+"/moved"))
			d.write(name, "12345")
		}
	}
	c := d.check()
	if s := c.Failed[Stale]; d.names(*s) != "a b" || s.Rows[0].Why != s.Rows[1].Why || !strings.Contains(s.Rows[0].Why, "changed just now") || c.Unmatched.Files != 0 || d.read != 5 {
		t.Errorf("read %d bytes, found %+v, %+v", d.read, s, c)
	}
}

func TestCheck_OneInodeNumberOnTwoDevices(t *testing.T) {
	d := newDisk(t)
	d.put("a", "12345")
	d.put("b", "12345")
	d.scan()
	real := idOf
	idOf = func(*transfer.Reading) (dev, ino uint64) { return uint64(len(d.opened)), 5 }
	t.Cleanup(func() { idOf = real })
	same(t, "groups", d.groups(d.check()), []string{"5: a b"})
}

func TestCheck_IndexReplacedMeanwhile(t *testing.T) {
	d := newDisk(t)
	d.put("a", "12345")
	d.put("b", "12345")
	d.scan()
	d.req.Start = func(int64, int64) {
		content, err := os.ReadFile(d.req.Index)
		must(t, err, os.WriteFile(d.req.Index+".new", content, 0o600), os.Rename(d.req.Index+".new", d.req.Index))
	}
	if r, err := Check(t.Context(), d.req); r != nil || !errors.Is(err, index.ErrReplaced) || d.opened != nil {
		t.Errorf("%+v, %v, opened %q", r, err, d.opened)
	}
}

// Two files of the same size and time stay as they were, and the third one has a problem.
func TestCheck_NotCompared(t *testing.T) {
	for name, tc := range map[string]struct {
		after func(d *disk, path string)
		want  Outcome
		why   string
	}{
		"size":   {func(d *disk, _ string) { d.write("dir/f", "123456") }, Stale, `"f" has another size or time than in the scan`},
		"time":   {func(d *disk, path string) { must(d.t, os.Chtimes(path, time.Time{}, time.Unix(8, 0))) }, Stale, `"f" has another size or time than in the scan`},
		"gone":   {func(d *disk, path string) { must(d.t, os.Remove(path)) }, Stale, `"f" is no longer there`},
		"a link": {func(d *disk, path string) { must(d.t, os.Remove(path), os.Symlink("../a", path)) }, Stale, `"f" was replaced by something else`},
		"a pipe": {func(d *disk, path string) { must(d.t, os.Remove(path), unix.Mkfifo(path, 0o600)) }, Stale, `"f" was replaced by something else`},
		"link on the way": {func(d *disk, path string) {
			dir := filepath.Dir(path)
			must(d.t, os.Rename(dir, dir+"2"), os.Symlink("dir2", dir))
		}, Stale, `"dir" was replaced by something else`},
		"link loop on the way": {func(d *disk, path string) {
			dir := filepath.Dir(path)
			must(d.t, os.RemoveAll(dir), os.Symlink("dir", dir))
		}, Stale, `"dir" was replaced by something else`},
		"no permission": {func(d *disk, path string) { must(d.t, os.Chmod(path, 0)) }, Unread, `open "f": permission denied`},
		"written while read": {func(d *disk, _ string) {
			d.hook("dir/f", func() { d.write("dir/f", "1234567") })
		}, Stale, `"f" changed just now`},
		"replaced while read": {func(d *disk, path string) {
			d.hook("dir/f", func() { must(d.t, os.Rename(path, path+"2")); d.write("dir/f", "12345") })
		}, Stale, `"f" changed just now`},
		"in the cloud": {func(d *disk, path string) {
			before := open
			open = func(l transfer.Listed) (*transfer.Reading, error) {
				if "/"+l.Path == path {
					return nil, evicted{}
				}
				return before(l)
			}
		}, InCloud, "evicted"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.want == Unread && os.Geteuid() == 0 {
				t.Skip("root can read everything")
			}
			d := newDisk(t)
			for _, name := range []string{"a", "b", "dir/f"} {
				d.put(name, "12345")
			}
			d.scan()
			tc.after(d, d.home+"/dir/f")
			c := d.check()
			same(t, "groups", d.groups(c), []string{"5: a b"})
			for o, s := range c.Failed {
				if o != tc.want && s.Files > 0 || o == tc.want && (s.Files != 1 || s.Bytes != 5 || d.names(*s) != "dir/f" || s.Rows[0].Why != tc.why) {
					t.Errorf("%s: %+v", o, s)
				}
			}
			if c.Unmatched.Files != 0 || c.Groups.Files != 2 {
				t.Errorf("%+v", c)
			}
		})
	}
}

// hook calls change while name is read.
func (d *disk) hook(name string, change func()) {
	d.req.Progress = func(n int) {
		if d.progress(n); n > 0 && d.opened[len(d.opened)-1] == name {
			change()
		}
	}
}

// evicted is an InCloud with a text, which only its own package can make.
type evicted struct{}

func (evicted) Error() string { return "evicted" }
func (evicted) Unwrap() error { return transfer.InCloud{} }

func TestCheck_LinkAboveTheScannedRoot(t *testing.T) {
	d := newDisk(t)
	d.put("a", "12345")
	d.put("b", "12345")
	d.scan()
	above := filepath.Dir(d.home)
	must(t, os.Rename(above, above+"2"), os.Symlink("home2", above))
	if c := d.check(); c.Failed[Stale].Files != 2 || c.Groups.Count != 0 || d.read != 0 {
		t.Errorf("read %d bytes, found %+v", d.read, c)
	}
}

func TestCheck_SparseFile(t *testing.T) {
	d := newDisk(t)
	d.write("sparse", "")
	must(t, os.Truncate(d.home+"/sparse", 3<<20), os.Chtimes(d.home+"/sparse", time.Time{}, time.Unix(7, 0)))
	d.list("sparse")
	d.put("full", strings.Repeat("\x00", 3<<20))
	d.scan()
	c := d.check()
	same(t, "groups", d.groups(c), []string{"3145728: full sparse"})
	var full, sparse unix.Stat_t
	must(t, unix.Lstat(d.home+"/full", &full), unix.Lstat(d.home+"/sparse", &sparse))
	if sparse.Blocks >= full.Blocks {
		t.Skip("no sparse files here")
	}
	if c.Space.UpTo != full.Blocks*512 || !slices.Contains(c.Space.Causes, index.CauseThin) || c.Groups.Rows[0].Copies[0].Allocated != full.Blocks*512 {
		t.Errorf("%+v, %+v", c.Space, c.Groups)
	}
}

func TestCheck_Space(t *testing.T) {
	type file struct {
		allocated  int64
		dev, clone uint64
	}
	const size = 5000
	for name, tc := range map[string]struct {
		files       map[string]file
		change      func(d *disk)
		group       string
		upTo, extra int64
		causes      []index.Cause
		more        int64
	}{
		"copies": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 1, 2}, "c": {12288, 1, 3}},
			group: "a b c", upTo: 20480, extra: 2 * size},
		"two clones and a copy": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 1, 2}, "c": {8192, 1, 1}},
			group: "a+c b", upTo: 8192, extra: 2 * size},
		"clones that differ": {files: map[string]file{"a": {12288, 1, 1}, "b": {8192, 1, 1}, "c": {8192, 1, 2}},
			group: "a+b c", upTo: 12288, extra: 2 * size},
		"only clones": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 1, 1}, "c": {8192, 1, 1}},
			group: "a+b+c", extra: 2 * size},
		"the same number on two devices": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 2, 1}},
			group: "a b", upTo: 8192, extra: size},
		"unknown": {files: map[string]file{"a": {8192, 1, 0}, "b": {8192, 1, 0}},
			group: "a b", upTo: 8192, extra: size, causes: []index.Cause{CauseClones}},
		"unknown for one": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 1, 1}, "c": {8192, 1, 0}},
			group: "a+b c", upTo: 8192, extra: 2 * size, causes: []index.Cause{CauseClones}},
		"thin": {files: map[string]file{"a": {4096, 1, 1}, "b": {8192, 1, 2}},
			group: "a b", upTo: 8192, extra: size, causes: []index.Cause{index.CauseThin}},
		"hard link of a clone": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 1, 1}, "c": {8192, 1, 2}},
			change: func(d *disk) { d.link("b2", "b"); d.list("b2") },
			group:  "a+b=b2 c", upTo: 8192, extra: 2 * size},
		"one is gone": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 1, 2}, "c": {}},
			change: func(d *disk) { must(d.t, os.Remove(d.home+"/c")) },
			group:  "a b", upTo: 8192, extra: size, causes: []index.Cause{CausePartial}},
		"not all read": {files: map[string]file{"a": {8192, 1, 0}, "b": {4096, 1, 0}},
			change: func(d *disk) { d.put("small", "1"); d.put("small2", "1"); d.req.MaxRead = 2 * size },
			group:  "a b", upTo: 8192, extra: size, causes: []index.Cause{CauseClones, CausePartial, index.CauseThin}},
		"not all shown": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 1, 2}, "c": {8192, 1, 1}, "d": {8192, 1, 4}},
			change: func(d *disk) { d.req.Limit = 2 },
			group:  "a b", upTo: 16384, extra: 3 * size, more: 2},
		"a clone not shown": {files: map[string]file{"a": {8192, 1, 1}, "b": {8192, 1, 1}, "c": {8192, 1, 1}},
			change: func(d *disk) { d.req.Limit = 2 },
			group:  "a+b", extra: 2 * size, more: 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			for name := range tc.files {
				d.put(name, strings.Repeat("x", size))
			}
			if tc.change != nil {
				tc.change(d)
			}
			most, limit := d.req.MaxRead, d.req.Limit
			d.scan()
			d.req.MaxRead, d.req.Limit = most, limit
			realID, realSpace := idOf, spaceOf
			t.Cleanup(func() { idOf, spaceOf = realID, realSpace })
			idOf = func(r *transfer.Reading) (dev, ino uint64) {
				_, ino = realID(r)
				return tc.files[d.opened[len(d.opened)-1][:1]].dev, ino
			}
			spaceOf = func(*transfer.Reading) (int64, uint64) {
				f := tc.files[d.opened[len(d.opened)-1][:1]]
				return f.allocated, f.clone
			}
			c := d.check()
			same(t, "groups", d.groups(c), []string{"5000: " + tc.group})
			if c.Space.UpTo != tc.upTo || !slices.Equal(c.Space.Causes, tc.causes) || c.Groups.Extra != tc.extra || c.Groups.Files != tc.extra/size+1 || c.Groups.Rows[0].More() != tc.more {
				t.Errorf("%+v, %+v", c.Space, c.Groups)
			}
		})
	}
}

func TestCheck_MaxRead(t *testing.T) {
	for most, want := range map[int64]struct {
		opened  []string
		notRead *Left
	}{
		0:   {[]string{"a1", "a2", "b1", "b2", "c1", "c2"}, nil},
		120: {[]string{"a1", "a2", "b1", "b2", "c1", "c2"}, nil},
		119: {[]string{"a1", "a2", "b1", "b2"}, &Left{2, 1, 20, 10}},
		80:  {[]string{"a1", "a2"}, &Left{4, 2, 60, 20}}, // the smallest would still fit
		59:  {nil, &Left{6, 3, 120, 30}},
	} {
		d := newDisk(t)
		for name, size := range map[string]int{"a1": 30, "a2": 30, "b1": 20, "b2": 20, "c1": 10, "c2": 10} {
			d.put(name, strings.Repeat("x", size))
		}
		d.scan()
		d.req.MaxRead = most
		c := d.check()
		slices.Sort(d.opened)
		same(t, fmt.Sprint(most), d.opened, want.opened)
		if fmt.Sprintf("%+v", c.NotRead) != fmt.Sprintf("%+v", want.notRead) || d.files != int64(len(want.opened)) || d.all != d.read || most > 0 && d.read > most {
			t.Errorf("%d: read %d bytes of %d files with %d, not read: %+v", most, d.read, d.files, d.all, c.NotRead)
		}
	}
}

func TestCheck_LimitsRowsButNotSums(t *testing.T) {
	d := newDisk(t)
	for i := range 4 {
		for _, content := range []string{"same1", "same2", "same3"} {
			d.put(fmt.Sprint(content, "/", i), content)
		}
		d.link(fmt.Sprint("same1/0-", i), "same1/0")
		d.list(fmt.Sprint("same1/0-", i))
		d.put(fmt.Sprint("single", i), fmt.Sprint("1234", i))
		d.put(fmt.Sprint("gone", i), "gone!")
	}
	d.scan()
	for i := range 4 {
		must(t, os.Remove(fmt.Sprint(d.home, "/gone", i)))
	}
	d.req.Limit = 2
	c := d.check()
	same(t, "groups", d.groups(c), []string{"5: same1/0=same1/0-0 same1/1", "5: same2/0 same2/1"})
	if g := c.Groups; g.Count != 3 || g.Files != 12 || g.Extra != 45 || g.Rows[0].Files != 4 || g.Rows[0].Names != 8 || g.Rows[0].Copies[0].Count != 5 {
		t.Errorf("%+v", g)
	}
	if u, f := c.Unmatched, *c.Failed[Stale]; u.Files != 4 || u.Bytes != 20 || d.unmatched(c) != "single0 single1" || f.Files != 4 || f.Bytes != 20 || d.names(f) != "gone0 gone1" {
		t.Errorf("%+v, %+v", u, f)
	}
	d.req.Limit = 0
	c = d.check()
	if len(c.Groups.Rows) != 3 || len(c.Groups.Rows[0].Copies) != 4 || len(c.Groups.Rows[0].Copies[0].Names) != 5 || len(c.Unmatched.Rows) != 4 || len(c.Failed[Stale].Rows) != 4 {
		t.Errorf("%+v", c)
	}
}

func TestCheck_MarksWhatIsProtected(t *testing.T) {
	d := newDisk(t)
	d.put("a", "12345")
	d.put("archive/b", "12345")
	d.link("c", "a")
	d.list("c")
	d.scan()
	d.req.Protected = func(path string, _ bool) string {
		if strings.HasPrefix(path, d.home+"/archive/") || path == d.home+"/c" {
			return "/kept"
		}
		return ""
	}
	marks := map[string]string{}
	for _, f := range d.check().Groups.Rows[0].Copies {
		for _, n := range f.Names {
			marks[strings.TrimPrefix(n.Path, d.home+"/")] = n.Protected
		}
	}
	if want := map[string]string{"a": "", "archive/b": "/kept", "c": "/kept"}; !maps.Equal(marks, want) {
		t.Errorf("got %q, want %q", marks, want)
	}
}

func TestCheck_StopsAndClosesEverything(t *testing.T) {
	d := newDisk(t)
	d.put("a", strings.Repeat("x", 3<<20))
	d.put("b", strings.Repeat("x", 3<<20))
	d.scan()
	count := func() int {
		entries, err := os.ReadDir("/dev/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	before := count()
	ctx, cancel := context.WithCancel(t.Context())
	during := 0
	d.req.Progress = func(n int) { d.read += int64(n); during = count(); cancel() }
	if r, err := Check(ctx, d.req); r != nil || !errors.Is(err, context.Canceled) || d.read != 1<<20 || len(d.opened) != 1 {
		t.Errorf("%+v, %v after %d bytes of %q", r, err, d.read, d.opened)
	}
	if after := count(); after != before || during <= before {
		t.Errorf("%d descriptors before, %d while reading, %d after", before, during, after)
	}
}

func TestCheck_SpaceOfGroupsNotShown(t *testing.T) {
	d := newDisk(t)
	for name, content := range map[string]string{"a": "12345", "b": "12345", "c": "123", "d": "123"} {
		d.put(name, content)
	}
	d.scan()
	d.req.Limit = 1
	real := spaceOf
	t.Cleanup(func() { spaceOf = real })
	spaceOf = func(*transfer.Reading) (int64, uint64) { return 4096, uint64(len(d.opened)) }
	if c := d.check(); len(c.Groups.Rows) != 1 || c.Groups.Count != 2 || c.Space.UpTo != 8192 {
		t.Errorf("%+v, %+v", c.Space, c.Groups)
	}
}
