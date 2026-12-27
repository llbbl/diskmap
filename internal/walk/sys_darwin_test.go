package walk

import (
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
