package walk

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
)

func TestScan_BothPathsOfTheDataVolumeAreTheSame(t *testing.T) {
	root := tree(t, "a/b/f", "a/bc/f", "a/file")
	long := dataVolume + root
	if alias(root) != long || alias(long) != root || alias(long+"/none/x") != root+"/none/x" {
		t.Skipf("%s has no second path", root)
	}
	want := []string{"a/ excluded-files", "a/b/ excluded", "a/bc/", "a/bc/f"}
	for from, other := range map[string]string{root: long, long: root} {
		res := scan(t, Request{Roots: []string{from}, Exclude: []string{other + "/a/b", other + "/a/file"}, OneFilesystem: true})
		if got := paths(t, res, from); !slices.Equal(got, want) {
			t.Errorf("%s has %q, want %q", from, got, want)
		}
		if req, err := Check(Request{Roots: []string{from, other}}); err != nil || len(req.Roots) != 1 {
			t.Errorf("roots = %q, %v, want one", req.Roots, err)
		}
		if _, err := Check(Request{Roots: []string{from, other + "/a"}}); err == nil {
			t.Error("overlapping roots were accepted")
		}
	}
}

func TestScan_ExcludesAFolderSpelledInAnotherCase(t *testing.T) {
	root := tree(t, "Cache/f")
	var st unix.Stat_t
	if lstat(filepath.Join(root, "cache"), &st) != nil {
		t.Skip("this filesystem is case-sensitive")
	}
	res := scan(t, Request{Roots: []string{root}, Exclude: []string{root + "/cache"}})
	if got := paths(t, res, root); !slices.Equal(got, []string{"Cache/ excluded"}) {
		t.Errorf("index has %q", got)
	}
}

func TestDuplicate_SkipsOnlyWhatHasAnotherPath(t *testing.T) {
	for _, tc := range []struct {
		root, path string
		want       bool
	}{
		{"/", dataVolume + "/Users", true},
		{"/", "/Users", false},
		{"/", dataVolume, false},
		{dataVolume, dataVolume + "/Users", false},
		{"/System", dataVolume + "/Users", false},
		{"/System", dataVolume + "/System/Library/Caches", alias("/System/Library/Caches") != ""},
	} {
		if got := duplicate(tc.root, tc.path); got != tc.want {
			t.Errorf("scan of %s at %s: %v, want %v", tc.root, tc.path, got, tc.want)
		}
	}
}

func TestSkip_CloudFoldersAreNotListed(t *testing.T) {
	k := &walker{plan: &plan{}}
	if got := k.skip(folder{}, folder{}, &unix.Stat_t{Flags: unix.SF_DATALESS}, false); got != index.Placeholder {
		t.Errorf("reason = %q", got)
	}
}

func TestCheck_RefusesAVirtualFilesystem(t *testing.T) {
	if _, err := Check(Request{Roots: []string{"/dev"}}); err == nil || !strings.Contains(err.Error(), "virtual") {
		t.Errorf("err = %v", err)
	}
}

func TestCheck_RootsKeepTheCaseOnDisk(t *testing.T) {
	root := tree(t, "Cache/")
	var st unix.Stat_t
	if lstat(root+"/cache", &st) != nil {
		t.Skip("this filesystem is case-sensitive")
	}
	if req, err := Check(Request{Roots: []string{root + "/cache"}}); err != nil || !slices.Equal(req.Roots, []string{root + "/Cache"}) {
		t.Errorf("roots = %q, %v", req.Roots, err)
	}
}

func TestScan_ProtectedFoldersAreNoWarning(t *testing.T) {
	asUser(t)
	root := tree(t, "sys/closed/f", "sys/ok/f", "own/closed/f")
	defer func(old []string) { systemFolders = old }(systemFolders)
	systemFolders = []string{filepath.Join(root, "sys")}
	for _, dir := range []string{"sys", "own"} {
		closed := filepath.Join(root, dir, "closed")
		must(t, os.Chmod(closed, 0))
		t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	}
	res := scan(t, Request{Roots: []string{root}})
	want := []string{"own/", "own/closed/ unreadable", "sys/", "sys/closed/ protected", "sys/ok/", "sys/ok/f"}
	if got := paths(t, res, root); !slices.Equal(got, want) {
		t.Errorf("index has %q, want %q", got, want)
	}
	if res.Protected != 1 || res.Warnings != 1 || len(res.Unreadable) != 1 || !strings.Contains(res.Unreadable[0], "own/closed") {
		t.Errorf("result = %+v", res)
	}
}

func TestProtected(t *testing.T) {
	for _, tc := range []struct {
		root, path string
		err        error
		want       bool
	}{
		{"/", "/private/var/db/x", unix.EACCES, true},
		{"/", "/.Spotlight-V100", unix.EPERM, true},
		{index.DataVolume, index.DataVolume + "/private/var/db/x", unix.EPERM, true},
		{index.DataVolume, index.DataVolume + "/Library/Caches/x", unix.EACCES, true},
		{index.DataVolume, index.DataVolume + "/home/me/Library/x", unix.EPERM, false},
		{index.DataVolume, index.DataVolume + "/opt/x", unix.EACCES, false},
		{"/", "/privately/x", unix.EACCES, false},
		{"/", "/private/var/db/x", unix.EIO, false},
		{"/Library", "/Library/Caches/x", unix.EACCES, false},
		{index.DataVolume + "/private/var", index.DataVolume + "/private/var/db/x", unix.EACCES, false},
	} {
		if got := protected(tc.root, tc.path, tc.err); got != tc.want {
			t.Errorf("protected(%q, %q, %v) = %v", tc.root, tc.path, tc.err, got)
		}
	}
}

func TestScan_ProtectionHidesNoOtherError(t *testing.T) {
	defer func(folders []string) { systemFolders = folders }(systemFolders)
	const denied, broken = unix.EPERM, unix.EIO
	for name, tc := range map[string]struct {
		entries   []error // of the entries that can't be read, in the order they are met
		names     error   // ends the list of names
		protected int64
	}{
		"denied, then broken":            {[]error{denied, broken}, nil, 0},
		"broken, then denied":            {[]error{broken, denied}, nil, 0},
		"denied, then a broken list":     {[]error{denied, unix.EACCES}, broken, 0},
		"broken, then a denied list":     {[]error{broken, denied}, denied, 0},
		"denied twice":                   {[]error{unix.EACCES, denied}, nil, 1},
		"denied, then a denied list too": {[]error{denied, denied}, unix.EACCES, 1},
	} {
		t.Run(name, func(t *testing.T) {
			root := tree(t, "sys/bad1", "sys/bad2", "sys/ok")
			systemFolders = []string{filepath.Join(root, "sys")}
			left := tc.entries
			fakeErrors(t, func(name string) (err error) {
				if strings.HasPrefix(name, "bad") {
					err, left = left[0], left[1:]
				}
				return err
			}, func(dir string) error {
				if filepath.Base(dir) == "sys" {
					return tc.names
				}
				return nil
			})
			res := scan(t, Request{Roots: []string{root}})
			if res.Protected != tc.protected || res.Warnings != 1-tc.protected || len(left) != 0 {
				t.Errorf("result = %+v, errors left: %v", res, left)
			}
			if tc.protected == 0 && (len(res.Unreadable) != 1 || !strings.Contains(res.Unreadable[0], broken.Error())) {
				t.Errorf("listed %q, want the I/O error", res.Unreadable)
			}
			reason := index.Unreadable
			if tc.protected == 1 {
				reason = index.Protected
			}
			if got, want := paths(t, res, root), []string{"sys/ " + string(reason), "sys/ok"}; !slices.Equal(got, want) {
				t.Errorf("index has %q, want %q", got, want)
			}
		})
	}
}

// fakeErrors makes reading an entry fail, by its name, or the end of a folder's list of names.
func fakeErrors(t *testing.T, entry, list func(name string) error) {
	t.Helper()
	oldStat, oldNames := fstatat, readNames
	t.Cleanup(func() { fstatat, readNames = oldStat, oldNames })
	fstatat = func(fd int, name string, st *unix.Stat_t, flags int) error {
		if err := entry(name); err != nil {
			return err
		}
		return oldStat(fd, name, st, flags)
	}
	readNames = func(dir *os.File, n int) ([]string, error) {
		names, err := oldNames(dir, n)
		if failed := list(dir.Name()); errors.Is(err, io.EOF) && failed != nil {
			err = failed
		}
		return names, err
	}
}
