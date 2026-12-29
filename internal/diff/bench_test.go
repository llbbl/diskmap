package diff

import (
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/index"
)

// With six files each, and a few folders left out of each scan, this makes a million files.
const benchFolders = 168_000

// writeHistory writes scan 0 or 1 of a tree seven folders deep, with the columns that a walk fills
// in. Between the scans, 1% of the folders disappear, 1% are new and a file grows in 2%.
func writeHistory(b *testing.B, dir string, scan int64) index.Result {
	b.Helper()
	w, err := index.Create(dir)
	if err != nil {
		b.Fatal(err)
	}
	names := []string{"index.js", "package.json", "component-button.test.tsx", "IMG_4821.jpeg", "2c26b46b68ffc68ff99b453c1d304134", "README.md"}
	for id := int64(1); id <= benchFolders; id++ {
		d := index.Dir{ID: id, Parent: (id + 6) / 8, Name: "folder-" + strconv.FormatInt(id, 10), Mtime: 1_700_000_000 + id}
		if id == 1 {
			d.Name = "/home/me"
		}
		// Only a folder without folders can be left out.
		if id > benchFolders/8+1 && id%100 == scan {
			continue
		}
		if err := w.AddDir(d); err != nil {
			b.Fatal(err)
		}
		for i, name := range names {
			n := id*int64(len(names)) + int64(i)
			f := index.File{Dir: id, Name: name, Size: n * 7919 % 200_000, Mtime: 1_700_000_000 + n, Dev: 16_777_234, Ino: uint64(100_000_000 + n), Nlink: 1}
			if i == 0 && id%50 == 3 {
				f.Size += scan * 1_000_000
			}
			// Half of the folders share one file with the folder next to them.
			if i == 4 && id%4 < 2 {
				f.Size, f.Ino, f.Nlink = 50_000, uint64(100_000_000+n-id%4*int64(len(names))), 2
			}
			f.Allocated = (f.Size + 4095) / 4096 * 4096
			if err := w.AddFile(f); err != nil {
				b.Fatal(err)
			}
		}
	}
	res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/home/me"}, FinishedAt: 1_800_000_000 + scan, Scope: &index.Scope{OneFilesystem: true}})
	if err != nil {
		b.Fatal(err)
	}
	return res
}

func BenchmarkHistoryWrite(b *testing.B) {
	dir := b.TempDir()
	var res index.Result
	for b.Loop() {
		res = writeHistory(b, dir, 0)
	}
	b.ReportMetric(float64(res.Files), "files")
	b.ReportMetric(float64(res.File.Size())/1e6, "index-MB")
	b.ReportMetric(float64(res.File.Size())/float64(res.Files), "index-B/file")
}

func BenchmarkHistoryDiff(b *testing.B) {
	dir := b.TempDir()
	before, after := writeHistory(b, dir, 0), writeHistory(b, dir, 1)
	debug.FreeOSMemory() // or the peak would include what writing left behind
	peak := peakMemory()
	var c *Comparison
	for b.Loop() {
		c = open(b, before.Path, after.Path)
	}
	b.ReportMetric(float64(peak())/1e6, "peak-MB")
	b.ReportMetric(float64(c.Total(All, 0).Rows), "rows")
	for _, s := range []State{Added, Removed, Changed} {
		if c.State(s).Rows < benchFolders/200 {
			b.Errorf("only %d rows are %s", c.State(s).Rows, s)
		}
	}
}

// peakMemory watches the memory that the Go runtime holds until the returned function is called.
// The program itself and the memory of SQLite come on top.
func peakMemory() func() uint64 {
	stop, result := make(chan struct{}), make(chan uint64)
	go func() {
		held := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		var peak uint64
		for {
			metrics.Read(held)
			peak = max(peak, held[0].Value.Uint64()-held[1].Value.Uint64())
			select {
			case <-tick.C:
			case <-stop:
				result <- peak
				return
			}
		}
	}()
	return func() uint64 {
		close(stop)
		return <-result
	}
}
