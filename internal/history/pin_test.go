package history

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/index"
)

// scanIn makes a file that is listed as a scan, because pinning doesn't open it.
func scanIn(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "index-1.db")
	if err := os.WriteFile(path, []byte("scan"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSetPin_CanBeRepeated(t *testing.T) {
	dir := t.TempDir()
	path := scanIn(t, dir)
	for _, step := range []struct{ pin, changed bool }{{true, true}, {true, false}, {false, true}, {false, false}} {
		if changed, err := SetPin(dir, path, step.pin); changed != step.changed || err != nil {
			t.Errorf("%+v: changed = %v, %v", step, changed, err)
		}
		if scans, err := List(dir); err != nil || len(scans) != 1 || scans[0].Pinned != step.pin || scans[0].PinErr != nil {
			t.Errorf("%+v: listed %+v, %v", step, scans, err)
		}
	}
}

func TestSetPin_WaitsForTheLock(t *testing.T) {
	dir := t.TempDir()
	path := scanIn(t, dir)
	unlock, err := index.LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := SetPin(dir, path, true)
		done <- err
	}()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("did not wait: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path + ".pin"); err != nil {
		t.Error(err)
	}
}
