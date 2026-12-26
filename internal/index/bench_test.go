package index

import (
	"strconv"
	"testing"
)

// BenchmarkWrite sends 1M rows, one folder per six files, and builds the finished index.
func BenchmarkWrite(b *testing.B) {
	const rows = 1_000_000
	dir := b.TempDir()
	for b.Loop() {
		w, err := Create(dir)
		if err != nil {
			b.Fatal(err)
		}
		var id int64
		for i := range int64(rows) {
			if i%7 == 0 {
				id++
				err = w.AddDir(Dir{ID: id, Parent: id / 8, Name: "folder-" + strconv.FormatInt(id, 10), Mtime: 1_700_000_000 + i})
			} else {
				err = w.AddFile(File{Dir: id, Name: "some-file-name-" + strconv.FormatInt(i, 10) + ".txt",
					Size: i, Allocated: 4096, Mtime: 1_700_000_000 + i})
			}
			if err != nil {
				b.Fatal(err)
			}
		}
		if _, err := w.Finish(Scan{Source: "walk", Roots: []string{"/root"}}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(rows*float64(b.N)/b.Elapsed().Seconds(), "rows/s")
}
