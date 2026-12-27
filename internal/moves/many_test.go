//go:build !race

package moves

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// The race detector makes SQLite about 30 times slower, and nothing here runs concurrently.
func TestRecord_ManyFiles(t *testing.T) {
	const n = 50_000
	p := newPlace(t)
	r := p.open(t)
	m := sample()
	m.Files, m.Bytes = n, n
	files := make([]File, n)
	for i := range files {
		files[i] = File{Path: fmt.Sprintf("folder/%d/%s-%d", i%100, odd, i), Kind: Regular, Size: 1, SHA256: [32]byte{1}, Mtime: int64(i)}
	}
	start := time.Now()
	id, err := r.Begin(m)
	if err == nil {
		err = r.Verify(id, files)
	}
	if err != nil {
		t.Fatal(err)
	}
	stored := time.Since(start)
	shut(t, r)
	if err := os.Remove(p.paths[1]); err != nil {
		t.Fatal(err)
	}
	r = p.open(t)
	defer shut(t, r)
	var count int
	for f, err := range r.Files(id) {
		if err != nil || f.Size != 1 {
			t.Fatal(f, err)
		}
		count++
	}
	if count != n {
		t.Errorf("%d files", count)
	}
	t.Logf("stored in %s, all in %s", stored, time.Since(start))
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("took %s", took)
	}
}
