package walk

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
)

func TestCheck_RefusesAVirtualFilesystem(t *testing.T) {
	for _, root := range []string{"/proc", "/sys"} {
		if _, err := Check(Request{Roots: []string{root}}); err == nil || !strings.Contains(err.Error(), "virtual") {
			t.Errorf("%s: err = %v", root, err)
		}
	}
}

func TestVirtual_MemoryOnlyCountsAsARoot(t *testing.T) {
	if virtual("/dev", true) || !virtual("/dev", false) {
		t.Error("/dev must be skipped below a root and allowed as one")
	}
}

type skips struct {
	writer
	reasons []index.Reason
}

func (s *skips) AddSkip(_ int64, r index.Reason) error {
	s.reasons = append(s.reasons, r)
	return nil
}

// These paths are system folders only on macOS.
func TestLost_WarnsAboutEveryDeniedFolder(t *testing.T) {
	for _, path := range []string{"/private/team", "/Library/team", "/System/team", "/.Trashes"} {
		for _, err := range []error{unix.EACCES, unix.EPERM} {
			w := &skips{}
			k := &walker{w: w, c: &index.Counts{}}
			k.lost(folder{path: path, root: "/", num: 2}, err, false)
			if !slices.Equal(w.reasons, []index.Reason{index.Unreadable}) || k.c.Warnings.Load() != 1 || k.c.Protected.Load() != 0 || len(k.unreadable) != 1 {
				t.Errorf("%s, %v: recorded %q, listed %q", path, err, w.reasons, k.unreadable)
			}
		}
	}
}
