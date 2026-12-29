package index

import (
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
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

// linked makes an index with 1M rows, where every third file is one of two hard links.
func linked(b *testing.B, size func(row int64) int64) (*Reader, Result) {
	b.Helper()
	const rows = 1_000_000
	w, err := Create(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	var id int64
	for i := range int64(rows) {
		f := File{Dir: id, Name: "some-file-name-" + strconv.FormatInt(i, 10) + ".txt", Size: size(i), Allocated: 4096, Mtime: 1_700_000_000,
			Dev: 1, Ino: uint64(rows + i), Nlink: 1, Mode: unix.S_IFREG}
		switch i % 7 {
		case 0:
			id++
			err = w.AddDir(Dir{ID: id, Parent: (id + 6) / 8, Name: "folder-" + strconv.FormatInt(id, 10)})
		case 1, 2:
			f.Ino, f.Nlink = uint64(id), 2
			err = w.AddFile(f)
		default:
			err = w.AddFile(f)
		}
		if err != nil {
			b.Fatal(err)
		}
	}
	res, err := w.Finish(Scan{Source: "walk", Roots: []string{"/root"}})
	if err != nil {
		b.Fatal(err)
	}
	r, err := Open(res.Path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = r.Close() })
	return r, res
}

// BenchmarkReclaim estimates the root of the whole index.
func BenchmarkReclaim(b *testing.B) {
	r, res := linked(b, func(row int64) int64 { return row })
	for b.Loop() {
		if e, err := r.Reclaim(b.Context(), []int64{1}, nil); err != nil || e.Files != res.Files || e.Reclaimable != res.Allocated {
			b.Fatalf("%+v, %v, want all of %+v", e, err, res)
		}
	}
}

// BenchmarkEachSameSize has about 86 files of each size. With the lower limit, all of them get sorted.
func BenchmarkEachSameSize(b *testing.B) {
	r, res := linked(b, func(row int64) int64 { return 1 + row/7%10_000 })
	for least, part := range map[int64]int64{1: 1, 9_001: 10} {
		b.Run("1/"+strconv.FormatInt(part, 10), func(b *testing.B) {
			for b.Loop() {
				var n int64
				if err := r.EachSameSize(b.Context(), nil, least, func(Sized) error { n++; return nil }); err != nil || n < res.Files/part*9/10 || n > res.Files/part*11/10 {
					b.Fatalf("%d of %d files, %v", n, res.Files, err)
				}
			}
		})
	}
}
