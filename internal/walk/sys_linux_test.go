package walk

import (
	"strings"
	"testing"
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
