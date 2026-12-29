package doctor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/walk"
)

// linked makes a tree with the given symlinks, by path and target, and a config whose destination is the
// missing folder drive. A "BASE" in a target is replaced by base, which is above the tree.
func linked(t *testing.T, links map[string]string) (base string, p Probes) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(base, "conf", "config.toml")
	write(t, filepath.Join(base, "home", "docs", "file"), "content")
	write(t, conf, fmt.Sprintf("data_dir = %q\n[destinations.nas]\nroot = %q\n", filepath.Join(base, "data"), filepath.Join(base, "drive")))
	if err := os.Mkdir(filepath.Join(base, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, target := range links {
		path = filepath.Join(base, "home", path)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.Symlink(strings.ReplaceAll(target, "BASE", base), path)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DISKMAP_CONFIG", conf)
	_, probes := healthy()
	sys := system()
	probes.Volume, probes.Readlink, probes.Follow = sys.Volume, sys.Readlink, sys.Follow
	return base, *probes
}

func scanned(t *testing.T, base string) string {
	t.Helper()
	res, err := walk.Scan(t.Context(), walk.Request{Roots: []string{filepath.Join(base, "home")}, DataDir: filepath.Join(base, "data")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.Path
}

func about(findings []Finding) (found []Finding) {
	for _, f := range findings {
		if f.Subject == "links" {
			found = append(found, f)
		}
	}
	return found
}

func TestCheckLinks_EachResult(t *testing.T) {
	base, p := linked(t, map[string]string{
		"a/relative": "../docs/file", "a/absolute": "BASE/home/docs/file", "a/folder": "../docs", "a/chain": "relative",
		"b/relative": "../nothing", "b/absolute": "BASE/home/nothing", "b/in a file": "../docs/file/x", "b/loop": "loop2", "b/loop2": "loop",
		"b/near": "BASE/drive2/x", "c/away": "BASE/drive/x", "c/away too": "BASE/home/../drive", "c/locked": "../locked/file",
		"d/gone": "../docs", "d/replaced": "../nothing", "e/parent": "../docs",
	})
	home := filepath.Join(base, "home")
	path := scanned(t, base)
	if err := errors.Join(os.Remove(home+"/d/gone"), os.Remove(home+"/d/replaced"), os.RemoveAll(home+"/e")); err != nil {
		t.Fatal(err)
	}
	write(t, home+"/d/replaced", "x")
	write(t, home+"/e", "x")
	calls := map[string]int{}
	readlink, follow := p.Readlink, p.Follow
	p.Readlink = func(path string) (string, error) { calls["readlink "+path]++; return readlink(path) }
	p.Follow = func(path string) error {
		calls["stat "+path]++
		if path == home+"/c/locked" {
			return syscall.EACCES
		}
		return follow(path)
	}
	before := snapshot(t, base)
	findings, l, err := checkLinks(t.Context(), 0, p)
	if err != nil {
		t.Fatal(err)
	}
	if after := snapshot(t, base); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	if l.Index != path || l.FinishedAt.IsZero() || l.Fine != 4 || l.Changed != 3 || l.Unreadable != 1 || l.Total() != 16 {
		t.Errorf("got %+v", l)
	}
	broken := []Link{{home + "/b/absolute", home + "/nothing"}, {home + "/b/in a file", "../docs/file/x"}, {home + "/b/loop", "loop2"},
		{home + "/b/loop2", "loop"}, {home + "/b/near", base + "/drive2/x"}, {home + "/b/relative", "../nothing"}}
	if l.Broken.Total != 6 || !slices.Equal(l.Broken.Rows, broken) {
		t.Errorf("broken: %+v", l.Broken)
	}
	away := []Link{{home + "/c/away", base + "/drive/x"}, {home + "/c/away too", base + "/home/../drive"}}
	if l.Away.Total != 2 || !slices.Equal(l.Away.Rows, away) {
		t.Errorf("away: %+v", l.Away)
	}
	if f := about(findings); len(f) != 1 || f[0].Level != Warn || f[0].Message != "broken symlinks: 6 of the 16 in the current index. On a drive that is not connected: 2. Could not be checked: 1" {
		t.Errorf("findings %+v", f)
	}
	for call, n := range calls {
		// Folders on the way to a target are read for each broken link.
		if n != 1 && (strings.HasPrefix(call, "stat ") || strings.Contains(call, home+"/b/")) {
			t.Errorf("%d times %s", n, call)
		}
	}
}

func TestCheckLinks_ConnectedDestination(t *testing.T) {
	base, p := linked(t, map[string]string{"broken": "BASE/drive/nothing", "fine": "BASE/drive/file"})
	write(t, filepath.Join(base, "drive", "file"), "x")
	scanned(t, base)
	for _, tc := range []struct {
		volume       Volume
		err          error
		broken, away int64
	}{
		{Volume{Mounted: true}, nil, 1, 0},
		{Volume{MountPoint: "/"}, nil, 0, 1}, // a plain folder that was left behind
		{Volume{}, syscall.EIO, 0, 1},
	} {
		lookups := 0
		p.Volume = func(path string) (Volume, error) {
			if path == filepath.Join(base, "drive") {
				lookups++
				return tc.volume, tc.err
			}
			return Volume{}, nil
		}
		_, l, err := checkLinks(t.Context(), 0, p)
		if err != nil || l.Broken.Total != tc.broken || l.Away.Total != tc.away || l.Fine != 1 {
			t.Errorf("%+v: err = %v, got %+v", tc.volume, err, l)
		}
		if lookups != 2 { // once for the findings about the destination
			t.Errorf("%d lookups of the volume, want 2", lookups)
		}
	}
}

func TestCheckLinks_OnlyFine(t *testing.T) {
	base, p := linked(t, map[string]string{"fine": "docs"})
	scanned(t, base)
	findings, l, err := checkLinks(t.Context(), 1, p)
	if err != nil || l.Fine != 1 || l.Total() != 1 {
		t.Errorf("err = %v, got %+v", err, l)
	}
	if want := (Finding{OK, "links", "broken symlinks: 0 of the 1 in the current index. On a drive that is not connected: 0. Could not be checked: 0", ""}); !slices.Equal(about(findings), []Finding{want}) {
		t.Errorf("findings %+v", about(findings))
	}
}

func TestDriveOf(t *testing.T) {
	mounted := map[string]Volume{
		"/": {Mounted: true, MountPoint: "/"}, "/Volumes": {MountPoint: "/"}, "/mnt": {MountPoint: "/"}, "/media": {MountPoint: "/"},
		"/run/media":  {MountPoint: "/run"},
		"/Volumes/On": {Mounted: true, MountPoint: "/Volumes/On"}, "/Volumes/Left": {MountPoint: "/"}, "/Volumes/Internal": {MountPoint: "/"},
		"/mnt/on": {Mounted: true, MountPoint: "/mnt/on"}, "/mnt/left": {MountPoint: "/"}, "/mnt/left/deep": {MountPoint: "/"},
		"/mnt/nas": {MountPoint: "/"}, "/mnt/nas/photos": {Mounted: true, MountPoint: "/mnt/nas/photos"},
		"/media/usb": {Mounted: true, MountPoint: "/media/usb"}, "/media/me": {MountPoint: "/"}, "/media/me/on": {Mounted: true, MountPoint: "/media/me/on"},
		"/run/media/me": {MountPoint: "/run"}, "/run/media/me/on": {Mounted: true, MountPoint: "/run/media/me/on"},
		"/other": {Mounted: true, UUID: "UUID-2"}, "/case": {Mounted: true, UUID: "UUID-1"}, "/unset": {Mounted: true, UUID: "UUID-1"},
		"/none": {Mounted: true}, "/other/on": {Mounted: true}, "/Volumes/On/part": {MountPoint: "/Volumes/On"}, "/plain": {MountPoint: "/"},
	}
	destinations := map[string]config.Destination{
		"other": {Root: "/other", VolumeUUID: "UUID-1"}, "case": {Root: "/case", VolumeUUID: "uuid-1"}, "unset": {Root: "/unset"},
		"none": {Root: "/none", VolumeUUID: "UUID-1"}, "in": {Root: "/other/on"}, "part": {Root: "/Volumes/On/part"}, "plain": {Root: "/plain"},
		"gone": {Root: "/gone"}, "no root": {},
	}
	for _, tc := range []struct {
		linux  bool
		target string
		want   state
	}{
		{false, "/home/me/x", here},
		{false, "/Volumes", here},
		{false, "/Volumes/On/x/y", here},
		{false, "/Volumes/Off", missing},
		{false, "/Volumes/Left/x", missing},
		{false, "/Volumes/Left", plain},
		{false, "/Volumes/Internal/x", here}, // the internal disk, as a link
		{false, "/Volumes/Closed/x", here},
		{false, "/Volumes/On/part/x", here},
		{false, "/Volumes/Slow/x", silent},
		{false, "/Volumes/Dropped/x", away},
		{false, "/mnt/off/x", here},
		{false, "/other/x", away},
		{false, "/other/on/x", here}, // the closest destination counts
		{false, "/case/x", here},
		{false, "/unset/x", here},
		{false, "/none/x", here},
		{false, "/plain/x", away},
		{false, "/gone/x", missing},
		{true, "/mnt/on/x", here},
		{true, "/mnt/off/x", missing},
		{true, "/mnt/left/deep/x", missing},
		{true, "/mnt/nas/photos/x", here},
		{true, "/mnt/nas/music/x", missing},
		{true, "/media/usb/x", here},
		{true, "/media/me/on/x", here},
		{true, "/media/me/off/x", missing},
		{true, "/run/media/me/on/x", here},
		{true, "/run/media/you/off/x", missing},
		{true, "/Volumes/Off/x", here},
	} {
		for range 20 { // the order of the destinations changes
			l := newLinkChecker(tc.linux, mounted)
			l.destinations = destinations
			if got := l.driveOf("/home/me/link", tc.target, anyDepth); got != tc.want {
				t.Errorf("linux %v, %s: got %v, want %v", tc.linux, tc.target, got, tc.want)
				break
			}
		}
	}

	all := newLinkChecker(true, map[string]Volume{"/mnt": {Mounted: true, MountPoint: "/mnt"}, "/mnt/there": {MountPoint: "/mnt"}})
	for _, target := range []string{"/mnt/gone", "/mnt/there/gone"} {
		if got := all.driveOf("/home/me/link", target, anyDepth); got != here {
			t.Errorf("a drive at /mnt itself, %s: got %v", target, got)
		}
	}
	// A folder with the link in it is in use.
	l := newLinkChecker(true, mounted)
	if a, b := l.driveOf("/mnt/left/link", "/mnt/left/gone", anyDepth), l.driveOf("/mnt/left/link", "/mnt/off/gone", anyDepth); a != here || b != missing {
		t.Errorf("next to the link: %v, elsewhere: %v", a, b)
	}
}

// newLinkChecker makes one for a system where only these volumes and folders exist.
func newLinkChecker(linux bool, there map[string]Volume) *linkChecker {
	p := Probes{Linux: linux, Timeout: time.Minute,
		Volume: func(path string) (Volume, error) {
			switch path {
			case "/Volumes/Slow":
				return Volume{}, errTimeout
			case "/Volumes/Dropped":
				return Volume{}, syscall.EIO
			case "/Volumes/Closed":
				return Volume{Mounted: true, MountPoint: path}, nil
			}
			v, ok := there[path]
			if !ok {
				return v, fs.ErrNotExist
			}
			return v, nil
		},
		Resolve: func(path string) (Location, error) {
			if path == "/Volumes/Closed" {
				return Location{}, syscall.EPERM
			}
			return Location{Path: strings.Replace(path, "/Volumes/Internal", "/", 1)}, nil
		}}
	return &linkChecker{checker: &checker{Probes: p}, drives: map[string]state{}}
}

// Every link has the text that links gives for it, and everything else is no link.
func TestLook_ThroughAnotherLink(t *testing.T) {
	for _, tc := range []struct {
		name  string
		links map[string]string
		away  bool
	}{
		{"absolute", map[string]string{"/home/me/link": "/home/me/nas/x", "/home/me/nas": "/mnt/off"}, true},
		{"relative", map[string]string{"/home/me/link": "nas/a/b", "/home/me/nas": "../../mnt/off"}, true},
		{"to the link itself", map[string]string{"/home/me/link": "nas", "/home/me/nas": "/mnt/off/x"}, true},
		{"the rest leads to a drive", map[string]string{"/home/me/link": "nas/photos/x", "/home/me/nas": "/mnt/nas"}, false},
		{"connected", map[string]string{"/home/me/link": "nas/x", "/home/me/nas": "/mnt/on"}, false},
		{"no other link", map[string]string{"/home/me/link": "nas/x"}, false},
		{"relative, straight into a drive", map[string]string{"/home/me/link": "../../mnt/off/x"}, true},
		{"two others", map[string]string{"/home/me/link": "a", "/home/me/a": "b", "/home/me/b": "/mnt/off"}, false},
	} {
		l := newLinkChecker(true, map[string]Volume{"/mnt": {MountPoint: "/"}, "/mnt/on": {MountPoint: "/mnt/on"},
			"/mnt/nas": {MountPoint: "/"}, "/mnt/nas/photos": {MountPoint: "/mnt/nas/photos"}})
		l.Follow = func(string) error { return syscall.ENOENT }
		l.Readlink = func(path string) (string, error) {
			if target := tc.links[path]; target != "" {
				return target, nil
			}
			return "", syscall.EINVAL
		}
		l.look("/home/me/link")
		if want := map[bool]int64{true: 1}[tc.away]; l.found.Away.Total != want || l.found.Broken.Total != 1-want {
			t.Errorf("%s: got %+v", tc.name, l.found)
		}
	}
}

func TestLook_DroppedShare(t *testing.T) {
	for errno, away := range map[syscall.Errno]int64{syscall.EIO: 1, syscall.ENOTCONN: 1, syscall.ESTALE: 1, syscall.ENXIO: 1, syscall.EHOSTDOWN: 1,
		syscall.EACCES: 0, syscall.EPERM: 0} {
		l := newLinkChecker(true, nil)
		l.destinations = map[string]config.Destination{"nas": {Root: "/nas"}}
		l.Volume = func(string) (Volume, error) { return Volume{}, errno }
		l.Readlink = func(string) (string, error) { return "/nas/x", nil }
		l.Follow = func(string) error { return errno }
		if l.look("/home/me/link"); l.found.Away.Total != away || l.found.Unreadable != 1-away {
			t.Errorf("%v: got %+v", errno, l.found)
		}
		// The same errors on the disk of the link itself say nothing about a drive.
		l.Readlink = func(string) (string, error) { return "x", nil }
		if l.look("/home/me/link"); l.found.Unreadable != 2-away {
			t.Errorf("%v without a drive: got %+v", errno, l.found)
		}
	}
}

func TestLook_ManyDrivesWithoutAnAnswer(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	l := newLinkChecker(true, nil)
	l.Timeout = 50 * time.Millisecond
	var asked atomic.Int64
	l.Volume = func(path string) (Volume, error) {
		if path == "/mnt" {
			return Volume{MountPoint: "/"}, nil
		}
		asked.Add(1)
		<-release
		return Volume{}, nil
	}
	l.Readlink = func(path string) (string, error) { return "/mnt/" + filepath.Base(path) + "/x", nil }
	l.Follow = func(path string) error { t.Errorf("%s was followed", path); return nil }
	for i := range 3 * maxSilent {
		l.look(fmt.Sprint("/home/me/", i))
	}
	if n := asked.Load(); n != maxSilent || l.found.Away.Total != maxSilent || l.skipped != 2*maxSilent {
		t.Errorf("%d lookups, %d skipped, got %+v", n, l.skipped, l.found)
	}
}

func TestCheckLinks_Refused(t *testing.T) {
	links := map[string]string{"refused": "docs"}
	for i := range maxSilent + 2 {
		links[fmt.Sprint("link", i)] = "docs"
	}
	base, p := linked(t, links)
	scanned(t, base)
	readlink := p.Readlink
	p.Readlink = func(path string) (string, error) {
		if filepath.Base(path) == "refused" {
			return "", syscall.EACCES
		}
		return readlink(path)
	}
	p.Follow = func(string) error { return syscall.EACCES }
	findings, l, err := checkLinks(t.Context(), 0, p)
	if err != nil || l.Unreadable != maxSilent+3 || l.Changed != 0 {
		t.Errorf("err = %v, got %+v", err, l)
	}
	// Another finding would say that lookups got no answer.
	if f := about(findings); len(f) != 1 || f[0].Level != Unknown || f[0].Fix == "" ||
		f[0].Message != "broken symlinks: 0 of the 8 in the current index. On a drive that is not connected: 0. Could not be checked: 8" {
		t.Errorf("findings %+v", f)
	}
}

func TestCheckLinks_UsesTheCurrentIndex(t *testing.T) {
	base, p := linked(t, map[string]string{"fine": "docs"})
	current := scanned(t, base)
	time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
	w, err := index.Create(filepath.Join(base, "data"))
	if err != nil {
		t.Fatal(err)
	}
	err = w.AddDir(index.Dir{ID: 1, Name: filepath.Join(base, "drive")})
	res, finish := w.Finish(index.Scan{Source: "walk", Roots: []string{filepath.Join(base, "drive")}, Destination: "nas"})
	if err := errors.Join(err, finish); err != nil {
		t.Fatal(err)
	}
	if _, l, err := checkLinks(t.Context(), 0, p); err != nil || res.Path <= current || l == nil || l.Index != current || l.Fine != 1 {
		t.Errorf("err = %v, newer index %s, got %+v", err, res.Path, l)
	}
}

func TestCheckLinks_DriveWithoutAnAnswer(t *testing.T) {
	base, p := linked(t, map[string]string{"a": "BASE/drive/a", "b": "BASE/drive/b", "fine": "docs"})
	scanned(t, base)
	release := make(chan struct{})
	defer close(release)
	p.Timeout = 200 * time.Millisecond
	p.Volume = func(path string) (Volume, error) {
		if path == filepath.Join(base, "drive") {
			<-release
		}
		return Volume{}, nil
	}
	follow := p.Follow
	p.Follow = func(path string) error {
		if filepath.Base(path) != "fine" {
			t.Errorf("%s was followed", path)
		}
		return follow(path)
	}
	if _, l, err := checkLinks(t.Context(), 0, p); err != nil || l.Away.Total != 2 || l.Fine != 1 || l.Unreadable != 0 {
		t.Errorf("err = %v, got %+v", err, l)
	}
}

func TestCheckLinks_StopsAfterLookupsWithoutAnAnswer(t *testing.T) {
	links := map[string]string{}
	for i := range maxSilent + 3 {
		links[fmt.Sprint("link", i)] = "docs"
	}
	base, p := linked(t, links)
	scanned(t, base)
	release := make(chan struct{})
	defer close(release)
	p.Timeout = 200 * time.Millisecond
	p.Follow = func(string) error { <-release; return nil }
	findings, l, err := checkLinks(t.Context(), 0, p)
	if err != nil || l.Unreadable != maxSilent+3 || l.Total() != maxSilent+3 {
		t.Errorf("err = %v, got %+v", err, l)
	}
	if f := about(findings); len(f) != 2 || f[1].Level != Unknown || f[1].Message != "5 lookups got no answer within 200ms, so the rest was not looked at: 3 symlinks" {
		t.Errorf("findings %+v", f)
	}
}

func TestCheckLinks_Limit(t *testing.T) {
	base, p := linked(t, map[string]string{"z": "no", "a/x": "no", "a/y": "no", "b": "no", "off1": "BASE/drive/1", "off2": "BASE/drive/2", "off3": "BASE/drive/3"})
	scanned(t, base)
	_, l, err := checkLinks(t.Context(), 2, p)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	if l.Broken.Total != 4 || !slices.Equal(l.Broken.Rows, []Link{{home + "/b", "no"}, {home + "/z", "no"}}) || l.Away.Total != 3 || len(l.Away.Rows) != 2 {
		t.Errorf("got %+v", l)
	}
}

func TestCheckLinks_StopsBetweenLinks(t *testing.T) {
	base, p := linked(t, map[string]string{"a": "docs", "b": "docs", "c": "docs"})
	scanned(t, base)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	p.Follow = func(string) error { calls++; cancel(); return nil }
	findings, l, err := checkLinks(ctx, 0, p)
	if !errors.Is(err, context.Canceled) || findings != nil || l != nil || calls != 1 {
		t.Errorf("err = %v, %d links followed, got %+v", err, calls, l)
	}
}

func TestCheckLinks_NotChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, base string)
		message string
	}{
		"no index": {func(*testing.T, string) {}, "not checked, because there is no current index"},
		"no data_dir": {func(t *testing.T, base string) {
			if err := os.Remove(filepath.Join(base, "data")); err != nil {
				t.Fatal(err)
			}
		}, "not checked, because data_dir could not be read ("},
		"damaged": {func(t *testing.T, base string) { write(t, scanned(t, base), "damaged") }, "not checked: index can't be read"},
		"made by an earlier diskmap": {func(t *testing.T, base string) {
			db, err := sql.Open("sqlite", scanned(t, base))
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(`ALTER TABLE scans DROP COLUMN destination; ALTER TABLE scans DROP COLUMN volume_uuid;
				ALTER TABLE files DROP COLUMN mode; PRAGMA user_version=4`)
			if err := errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
		}, "not checked: the current index doesn't say which entries are symlinks"},
		"imported": {func(t *testing.T, base string) {
			w, err := index.Create(filepath.Join(base, "data"))
			if err != nil {
				t.Fatal(err)
			}
			err = w.AddDir(index.Dir{ID: 1, Name: filepath.Join(base, "home")})
			if _, finish := w.Finish(index.Scan{Source: "gdu", Roots: []string{filepath.Join(base, "home")}}); errors.Join(err, finish) != nil {
				t.Fatal(err, finish)
			}
		}, "not checked: the current index doesn't say which entries are symlinks"},
	} {
		t.Run(name, func(t *testing.T) {
			base, p := linked(t, map[string]string{"broken": "no"})
			tc.prepare(t, base)
			p.Readlink = func(path string) (string, error) { t.Errorf("%s was read", path); return "", nil }
			findings, l, err := checkLinks(t.Context(), 0, p)
			f := about(findings)
			if err != nil || l != nil || len(f) != 1 || f[0].Level != Unknown || !strings.HasPrefix(f[0].Message, tc.message) || f[0].Fix == "" {
				t.Errorf("err = %v, links %+v, findings %+v", err, l, f)
			}
		})
	}
}

func TestCheckLinks_UnusableConfigIsTheOnlyFinding(t *testing.T) {
	t.Setenv("DISKMAP_CONFIG", filepath.Join(t.TempDir(), "none.toml"))
	if findings, l, err := checkLinks(t.Context(), 0, Probes{Timeout: time.Minute}); err != nil || l != nil || len(findings) != 1 || findings[0].Subject != "config" {
		t.Errorf("err = %v, links %+v, findings %+v", err, l, findings)
	}
}
