package index

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSysRename_UnknownFlagIsNotSupported(t *testing.T) {
	from := filepath.Join(t.TempDir(), "from")
	if err := os.WriteFile(from, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The kernel answers an unknown flag like a filesystem that lacks a known one.
	if err := sysRename(from, from+"2", 1<<31); !errors.Is(err, unix.ENOTSUP) {
		t.Errorf("err = %v, want ENOTSUP", err)
	}
}
