package present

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
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/transfer"
)

// disk has a home folder and a destination with real files, both as they were when they were scanned.
type disk struct {
	t                *testing.T
	data, home, nas  string
	here, there      []item
	req              CheckRequest
	files, all, read int64 // what Start and Progress got
}

func newDisk(t *testing.T) *disk {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &disk{t: t, data: t.TempDir(), home: base + "/home/me", nas: base + "/archive"}
}

func (d *disk) write(path, content string) {
	d.t.Helper()
	when := time.Unix(scanEnd-day, 5e8)
	if strings.HasPrefix(path, d.nas+"/") {
		when = when.Add(time.Hour)
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o600), os.Chtimes(path, when, when)); err != nil {
		d.t.Fatal(err)
	}
}

// put makes a file in the mirrored folder and one at the same path in its copy, an hour later.
func (d *disk) put(name, here, there string) {
	d.t.Helper()
	d.write(d.home+"/docs/"+name, here)
	d.write(d.nas+"/docs/"+name, there)
	d.here = append(d.here, file(d.home+"/docs/"+name, int64(len(here))))
	d.there = append(d.there, at(d.nas+"/docs/"+name, int64(len(there)), 3600))
}

// scan makes both indexes. What a test does to the files after that, the indexes don't have.
func (d *disk) scan() {
	d.t.Helper()
	path := build(d.t, d.data, d.home, index.Scan{FinishedAt: scanEnd}, d.here...)
	build(d.t, d.data, d.nas, index.Scan{FinishedAt: scanEnd, Destination: "nas", VolumeUUID: "U-1"}, d.there...)
	d.req = CheckRequest{
		Request: Request{Config: &config.Config{DataDir: d.data, Destinations: map[string]config.Destination{
			"nas": {Root: d.nas, VolumeUUID: "U-1", Mirror: map[string]string{d.home + "/docs": d.nas + "/docs"}}}}, Index: path, Names: []string{"nas"}},
		Volume:   volumeAt,
		Start:    func(files, bytes int64) { d.files, d.all = files, bytes },
		Progress: func(n int) { d.read += int64(n) },
	}
}

func volumeAt(root string) (mount.Volume, error) {
	var st unix.Stat_t
	err := unix.Lstat(root, &st)
	return mount.Volume{Mounted: true, UUID: "U-1", Device: uint64(st.Dev), Free: 1 << 30, Total: 2 << 30}, err
}

func (d *disk) check() Mirror {
	d.t.Helper()
	r, err := Check(d.t.Context(), d.req)
	if err != nil {
		d.t.Fatal(err)
	}
	return r.Destinations[0].Mirrors[0]
}

// outcomes returns what was found for each file by its path in the mirrored folder, and checks the sums.
func (d *disk) outcomes(m Mirror) map[string]string {
	d.t.Helper()
	found := map[string]string{}
	var files, bytes int64
	for _, o := range Outcomes {
		s := m.Checked[o]
		for _, row := range s.Rows {
			rel, err := filepath.Rel(m.From, row.Original)
			if err != nil || found[rel] != "" || (row.Why == "") != (row.Side == "") {
				d.t.Errorf("row %+v, %v", row, err)
			}
			found[rel] = strings.TrimSpace(fmt.Sprintf("%s %s %s", o, row.Side, row.Why))
		}
		files, bytes = files+s.Files, bytes+s.Bytes
	}
	late := 0
	for _, row := range m.Sections[Differing].Rows {
		if row.Reason == Time {
			late++
		}
	}
	if late != len(found) || files != int64(late) || d.files != files || d.all != 2*bytes {
		d.t.Errorf("checked %d files with %d bytes, announced %d with %d, and %d have another time", files, bytes, d.files, d.all, late)
	}
	return found
}

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func TestCheck_Outcomes(t *testing.T) {
	const changed, unreadable = "changed-since-scan ", "unreadable "
	for name, tc := range map[string]struct {
		after func(d *disk, here, there string) // the scans, with the paths of the file dir/f
		want  string
	}{
		"same":          {func(*disk, string, string) {}, "same-content"},
		"other content": {func(d *disk, _, there string) { d.write(there, "12x45") }, "other-content"},
		"size here":     {func(d *disk, here, _ string) { d.write(here, "123456") }, changed + `original "f" has another size or time than in the scan`},
		"size there":    {func(d *disk, _, there string) { d.write(there, "123456") }, changed + `copy "f" has another size or time than in the scan`},
		"time here":     {func(d *disk, here, _ string) { must(d.t, os.Chtimes(here, time.Time{}, time.Unix(scanEnd, 0))) }, changed + `original "f" has another size or time than in the scan`},
		"time there":    {func(d *disk, _, there string) { must(d.t, os.Chtimes(there, time.Time{}, time.Unix(scanEnd-day+1, 0))) }, changed + `copy "f" has another size or time than in the scan`},
		"gone here":     {func(d *disk, here, _ string) { must(d.t, os.Remove(here)) }, changed + `original "f" is no longer there`},
		"folder gone":   {func(d *disk, _, there string) { must(d.t, os.RemoveAll(filepath.Dir(there))) }, changed + `copy "dir" is no longer there`},
		"link there":    {func(d *disk, here, there string) { must(d.t, os.Remove(there), os.Symlink(here, there)) }, changed + `copy "f" was replaced by something else`},
		"link here":     {func(d *disk, here, there string) { must(d.t, os.Remove(here), os.Symlink(there, here)) }, changed + `original "f" was replaced by something else`},
		"link on the way": {func(d *disk, here, there string) {
			must(d.t, os.RemoveAll(filepath.Dir(there)), os.Symlink(filepath.Dir(here), filepath.Dir(there)))
		}, changed + `copy "dir" was replaced by something else`},
		"pipe there":       {func(d *disk, _, there string) { must(d.t, os.Remove(there), unix.Mkfifo(there, 0o600)) }, changed + `copy "f" was replaced by something else`},
		"unreadable here":  {func(d *disk, here, _ string) { must(d.t, os.Chmod(here, 0)) }, unreadable + `original open "f": permission denied`},
		"unreadable there": {func(d *disk, _, there string) { must(d.t, os.Chmod(there, 0)) }, unreadable + `copy open "f": permission denied`},
		"written while read here": {func(d *disk, here, _ string) {
			d.req.Progress = func(int) { d.write(here, "1234567") }
		}, changed + `original "f" changed just now`},
		"replaced while read there": {func(d *disk, _, there string) {
			d.req.Progress = func(int) { must(d.t, os.Remove(there)); d.write(there, "12345") }
		}, changed + `copy "f" changed just now`},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.HasPrefix(tc.want, unreadable) && os.Geteuid() == 0 {
				t.Skip("root can read everything")
			}
			d := newDisk(t)
			d.put("dir/f", "12345", "12345")
			d.put("later/f", "same", "same") // one bad file must not keep the others from being checked
			d.scan()
			tc.after(d, d.home+"/docs/dir/f", d.nas+"/docs/dir/f")
			if got, want := d.outcomes(d.check()), map[string]string{"dir/f": tc.want, "later/f": "same-content"}; !maps.Equal(got, want) {
				t.Errorf("got  %q\nwant %q", got, want)
			}
		})
	}
}

func TestCheck_OpensOnlyWhatDiffersByTime(t *testing.T) {
	d := newDisk(t)
	for _, name := range []string{"late", "same", "both", "Twice", "undated", "kind"} {
		d.put(name, "12345", "12345")
	}
	d.put("size", "12345", "123456")
	d.there[1].mtime, d.there[6].mtime = 0, 0
	d.there[2].size = 6
	d.here[4].mtime = undated
	d.there[5].mode = unix.S_IFLNK
	d.there = append(d.there, at(d.nas+"/docs/TWICE", 5, 3600))
	d.write(d.home+"/docs/new", "12345")
	d.here = append(d.here, file(d.home+"/docs/new", 5))
	d.scan()
	var opened []string
	real := open
	open = func(l transfer.Listed) (*transfer.Reading, error) {
		opened = append(opened, filepath.Join(l.Root, l.Path))
		return real(l)
	}
	t.Cleanup(func() { open = real })
	m := d.check()
	if got := d.outcomes(m); !maps.Equal(got, map[string]string{"late": "same-content"}) || d.read != 10 {
		t.Errorf("read %d bytes, found %q", d.read, got)
	}
	if want := []string{d.home + "/docs/late", d.nas + "/docs/late"}; !slices.Equal(opened, want) {
		t.Errorf("opened %q", opened)
	}
	want := map[string]string{"late": "differing time", "same": "present", "both": "differing size-and-time", "Twice": "ambiguous", "undated": "unknown undated",
		"kind": "differing other-kind", "size": "differing size", "new": "only-internal"}
	if got := states(t, m); !maps.Equal(got, want) {
		t.Errorf("the sections have %q", got)
	}
}

func TestCheck_LimitsRowsButNotSums(t *testing.T) {
	d := newDisk(t)
	for i := range 4 {
		d.put(fmt.Sprint(i), "12345", "12345")
	}
	d.scan()
	d.req.Limit = 3
	if s := d.check().Checked[SameContent]; s.Files != 4 || s.Bytes != 20 || len(s.Rows) != 3 {
		t.Errorf("%+v", s)
	}
}

// A volume keeps its UUID if it is mounted somewhere else, and that is where the copy is read then.
func TestCheck_VolumeMountedElsewhere(t *testing.T) {
	d := newDisk(t)
	d.put("dir/f", "12345", "12345")
	d.scan()
	moved := d.nas + " 1"
	must(t, os.Rename(d.nas, moved))
	d.req.Config.Destinations["nas"] = config.Destination{Root: moved, VolumeUUID: "U-1", Mirror: map[string]string{d.home + "/docs": moved + "/docs"}}
	if rows := d.check().Checked[SameContent].Rows; len(rows) != 1 || rows[0].Copy != moved+"/docs/dir/f" {
		t.Errorf("%+v", rows)
	}
}

func TestCheck_NeedsTheDestination(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(v *mount.Volume) error
		from    int // the first lookup that is changed
		want    string
		started bool
	}{
		"not connected":           {func(*mount.Volume) error { return fs.ErrNotExist }, 1, "it is not connected", false},
		"plain folder":            {func(v *mount.Volume) error { v.Mounted = false; return nil }, 1, "only a plain folder is there", false},
		"other volume":            {func(v *mount.Volume) error { v.UUID = "U-2"; return nil }, 1, "another volume is connected there", false},
		"no UUIDs on this system": {func(v *mount.Volume) error { v.UUIDUnknown = true; return nil }, 1, "can't read the UUIDs", false},
		"leaves during the check": {func(*mount.Volume) error { return fs.ErrNotExist }, 2, "it is not connected", true},
		"swapped during the check": {func(v *mount.Volume) error { v.Device++; return nil }, 2,
			"another volume was connected there during the check", true},
	} {
		d := newDisk(t)
		d.put("f", "12345", "12345")
		d.scan()
		calls := 0
		d.req.Volume = func(root string) (mount.Volume, error) {
			v, err := volumeAt(root)
			if calls++; calls >= tc.from {
				err = errors.Join(err, tc.change(&v))
			}
			return v, err
		}
		r, err := Check(t.Context(), d.req)
		if r != nil || err == nil || !strings.HasPrefix(err.Error(), "destination nas at "+d.nas+" can't be checked: ") || !strings.Contains(err.Error(), tc.want) || (d.files > 0) != tc.started || (d.read > 0) != tc.started {
			t.Errorf("%s: %+v, %v, read %d bytes of %d files", name, r, err, d.read, d.files)
		}
	}
}

func TestCheck_AnotherVolumeBelowTheDestination(t *testing.T) {
	d := newDisk(t)
	d.put("f", "12345", "12345")
	d.scan()
	d.req.Volume = func(root string) (mount.Volume, error) {
		v, err := volumeAt(root)
		v.Device++
		return v, err
	}
	if got := d.outcomes(d.check()); got["f"] != `changed-since-scan copy "docs" is on another volume now` || d.read != 0 {
		t.Errorf("read %d bytes, found %q", d.read, got)
	}
}

func TestCheck_Stops(t *testing.T) {
	d := newDisk(t)
	d.put("a", strings.Repeat("x", 3<<20), strings.Repeat("x", 3<<20))
	d.put("b", "12345", "12345")
	d.scan()
	ctx, cancel := context.WithCancel(t.Context())
	d.req.Progress = func(n int) { d.read += int64(n); cancel() }
	if r, err := Check(ctx, d.req); r != nil || !errors.Is(err, context.Canceled) || d.read != 1<<20 {
		t.Errorf("%+v, %v after %d bytes", r, err, d.read)
	}
}

func TestCheck_WithoutAScanReadsNothing(t *testing.T) {
	d := newDisk(t)
	d.put("f", "12345", "12345")
	d.scan()
	d.req.Config.Destinations["external"] = config.Destination{Root: d.nas, Mirror: map[string]string{d.home + "/docs": d.nas + "/docs"}}
	d.req.Config.Destinations["empty"] = config.Destination{Root: d.nas}
	d.req.Names = []string{"empty", "external"}
	r, err := Check(t.Context(), d.req)
	if err != nil {
		t.Fatal(err)
	}
	if m := r.Destinations[1].Mirrors[0]; m.Problem != NoScan || m.Checked != nil || d.files != 0 || !slices.Equal(codes(r.Destinations[1]), []Code{NoScan}) {
		t.Errorf("%+v", r)
	}
}

func TestCheck_OtherDestinationsGoOn(t *testing.T) {
	for name, from := range map[string]int{"not connected": 1, "leaves during the check": 2} {
		d := newDisk(t)
		d.put("f", "12345", "12345")
		d.scan()
		build(t, d.data, "/mnt/fast", index.Scan{FinishedAt: scanEnd, Destination: "external"}, at("/mnt/fast/docs/f", 5, 3600))
		d.req.Config.Destinations["external"] = config.Destination{Root: "/mnt/fast", Mirror: map[string]string{d.home + "/docs": "/mnt/fast/docs"}}
		d.req.Names = []string{"external", "nas"}
		calls := 0
		d.req.Volume = func(root string) (mount.Volume, error) {
			if root == d.nas {
				return volumeAt(root)
			}
			if calls++; calls >= from {
				return mount.Volume{}, fs.ErrNotExist
			}
			return volumeAt(d.home)
		}
		r, err := Check(t.Context(), d.req)
		if err != nil {
			t.Fatal(name, err)
		}
		gone, there := r.Destinations[0], r.Destinations[1].Mirrors[0]
		if m := gone.Mirrors[0]; m.Problem != Away || m.Sections != nil || m.Checked != nil || m.To != "/mnt/fast/docs" || gone.Index == "" ||
			!slices.Equal(codes(gone), []Code{Away}) || gone.Warnings[0].Message != "Destination external can't be checked, so nothing was compared: it is not connected" {
			t.Errorf("%s: %+v", name, gone)
		}
		if there.Checked[SameContent].Files != 1 || d.read != 10 || d.files != int64(from) {
			t.Errorf("%s: read %d bytes, announced %d files, found %+v", name, d.read, d.files, there)
		}
	}
}

// The scanned root has no links in it, so one above it came later, and what it leads to was not scanned.
func TestCheck_LinkAboveTheScannedRoot(t *testing.T) {
	d := newDisk(t)
	d.put("f", "12345", "12345")
	d.scan()
	above := filepath.Dir(d.home)
	must(t, os.Rename(above, d.nas+"/moved"), os.Symlink(d.nas+"/moved", above))
	if got := d.outcomes(d.check()); got["f"] != `changed-since-scan original "home" was replaced by something else` || d.read != 0 {
		t.Errorf("read %d bytes, found %q", d.read, got)
	}
}

// Without a UUID in the config, the one in the scan still says which drive was listed.
func TestCheck_AnotherDriveThanTheScanned(t *testing.T) {
	d := newDisk(t)
	d.put("f", "12345", "12345")
	d.scan()
	conf := d.req.Config.Destinations["nas"]
	conf.VolumeUUID = ""
	d.req.Config.Destinations["nas"] = conf
	d.req.Volume = func(root string) (mount.Volume, error) {
		v, err := volumeAt(root)
		v.UUID = "u-2"
		return v, err
	}
	if r, err := Check(t.Context(), d.req); r != nil || err == nil || !strings.Contains(err.Error(), "another volume is connected there, with the UUID u-2") || d.read != 0 {
		t.Errorf("%+v, %v, read %d bytes", r, err, d.read)
	}
	d.req.Volume = func(root string) (mount.Volume, error) {
		v, err := volumeAt(root)
		v.UUID = "u-1"
		return v, err
	}
	if got := d.outcomes(d.check()); got["f"] != "same-content" {
		t.Errorf("the scanned drive in another case: %q", got)
	}
}

// A drive that was replaced, with the config updated, needs a new scan, and the message must say so.
func TestCheck_ScanOfTheDriveBefore(t *testing.T) {
	d := newDisk(t)
	d.put("f", "12345", "12345")
	d.scan()
	conf := d.req.Config.Destinations["nas"]
	conf.VolumeUUID = "U-2"
	d.req.Config.Destinations["nas"] = conf
	d.req.Volume = func(root string) (mount.Volume, error) {
		v, err := volumeAt(root)
		v.UUID = "U-2"
		return v, err
	}
	if m := d.check(); m.Problem != Changed || m.Checked != nil || d.read != 0 {
		t.Errorf("read %d bytes, found %+v", d.read, m)
	}
}
