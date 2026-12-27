package mount

import (
	"errors"
	"io/fs"
	"testing"
)

func TestLookup(t *testing.T) {
	dir := t.TempDir()
	if v, err := Lookup(dir); err != nil || v.Mounted || v.Device == 0 || v.Total == 0 || v.Free == 0 || v.Free > v.Total {
		t.Errorf("plain folder: %+v, %v", v, err)
	}
	if v, err := Lookup("/dev"); err != nil || !v.Mounted {
		t.Errorf("/dev: %+v, %v", v, err)
	}
	if _, err := Lookup(dir + "/none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing folder: %v", err)
	}
}
