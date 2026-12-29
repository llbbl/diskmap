package history

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestUsage_CountsWhatItCanRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every folder")
	}
	dir := t.TempDir()
	closed := filepath.Join(dir, "index-1.db.partial-1")
	if err := errors.Join(os.Mkdir(closed, 0o700), os.WriteFile(filepath.Join(closed, "index.db"), make([]byte, 100), 0o600),
		os.WriteFile(filepath.Join(dir, "index-0.db"), make([]byte, 20), 0o600), os.WriteFile(filepath.Join(dir, "index-2.db"), make([]byte, 3), 0o600)); err != nil {
		t.Fatal(err)
	}
	if used, err := Usage(dir); used != 123 || err != nil {
		t.Errorf("used = %d, %v", used, err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) }) // TempDir has to remove it
	if used, err := Usage(dir); used != 23 || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("with a closed folder: used = %d, %v", used, err)
	}
}
