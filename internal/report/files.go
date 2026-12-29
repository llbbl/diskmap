package report

import (
	"cmp"
	"context"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
)

// FileSearch asks for LargeFiles. It changes nothing in the other sections.
type FileSearch struct {
	Days         int64                         // since the last change, 0 for NASAfterDays in the stored rules
	Destinations map[string]config.Destination // whose mirrors count as archive routes
}

// Window is what was not modified for more than some days, whatever its last use.
type Window struct {
	Days int64
	Total
}

func (t *Total) count(f index.File) {
	t.Rows++
	t.Allocated += f.Allocated
}

// Windows returns the numbers of days to compare, the shortest first: the usual ones and days.
func Windows(days int64) []int64 {
	all := []int64{90, 180, 365, days}
	slices.Sort(all)
	return slices.Compact(all)
}

type inode struct{ dev, ino uint64 }

// dateLinks gives each hard link in files the newest time that the index has for any of its names,
// because the file can have changed between reading two of them. Without a time for one, it has none.
func (r *Report) dateLinks(files []index.File) {
	times := map[inode]int64{}
	for _, f := range files {
		if f.Ino != 0 {
			times[inode{f.Dev, f.Ino}] = f.Mtime
		}
	}
	for _, l := range r.links {
		id := inode{l.dev, l.ino}
		if at, ok := times[id]; ok && at != 0 {
			if l.mtime != 0 {
				l.mtime = max(l.mtime, at)
			}
			times[id] = l.mtime
		}
	}
	for i, f := range files {
		if f.Ino != 0 {
			files[i].Mtime = times[inode{f.Dev, f.Ino}]
		}
	}
}

// loadFiles finds the rows of LargeFiles. The rows of all folders and r.links must be complete.
func (r *Report) loadFiles(ctx context.Context, nodes []node, large []index.File) error {
	type found struct {
		index.File
		dir, path string
		unit      bool // in one, so it is only counted
	}
	limit := max(1, int64(r.Rules.MinUnusedSize)) // a file in the cloud has nothing allocated
	var files []found
	for _, f := range large {
		n := &nodes[f.Dir]
		if n.row != nil || !n.user && !n.files || f.Allocated < min(limit, LargeFile) {
			continue
		}
		if _, covered := slices.BinarySearchFunc(r.links, f, func(l link, f index.File) int {
			return cmp.Or(cmp.Compare(l.dev, f.Dev), cmp.Compare(l.ino, f.Ino))
		}); covered {
			continue
		}
		dir, err := r.reader.Path(ctx, f.Dir)
		if err != nil {
			return err
		}
		files = append(files, found{f, dir, filepath.Join(dir, f.Name), n.within || n.unit})
	}
	slices.SortFunc(files, func(a, b found) int {
		if a.unit != b.unit { // a hard link counts where it can be listed
			if a.unit {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(b.Allocated, a.Allocated), cmp.Compare(a.path, b.path))
	})

	for _, d := range Windows(r.days) {
		r.windows = append(r.windows, Window{Days: d})
	}
	seen := map[inode]*Row{} // nil if the file has no row
	for _, f := range files {
		id := inode{f.Dev, f.Ino}
		if f.Ino != 0 {
			if row, ok := seen[id]; ok {
				if row != nil && !f.unit { // its last use can depend on the name
					r.large[row] = append(r.large[row], f.File)
				}
				continue
			}
			seen[id] = nil
		}
		at := time.Unix(f.Mtime, 0)
		dated := r.recorded() && f.Mtime != 0 && !r.future(at)
		old := dated && r.Older(at, r.days)
		if f.unit {
			if old && f.Allocated >= limit {
				r.inUnits.count(f.File)
			}
			continue
		}
		if f.Allocated < limit {
			if old {
				r.small.count(f.File)
			}
			continue
		}
		if !dated {
			r.undated.count(f.File)
			continue
		}
		for i := range r.windows {
			if r.Older(at, r.windows[i].Days) {
				r.windows[i].count(f.File)
			}
		}
		if old {
			row := &Row{Section: LargeFiles, Category: index.UserData, Dir: f.Dir, Path: f.path,
				Allocated: f.Allocated, Unknown: NotChecked, Routes: routes(r.destinations, f.dir)}
			r.date(row, at)
			r.add(row)
			r.large[row] = []index.File{f.File}
			if f.Ino != 0 {
				seen[id] = row
			}
		}
	}
	r.folders = r.Total(Unused, 0) // before Page leaves some out
	return ctx.Err()
}

// routes names the destinations that mirror the closest folder at or above dir. Only a single one is
// a route. It just compares paths, and touches nothing on the disk.
func routes(destinations map[string]config.Destination, dir string) (names []string) {
	dir = plain(dir)
	closest := 0
	for _, name := range slices.Sorted(maps.Keys(destinations)) {
		for from := range destinations[name].Mirror {
			from = plain(from)
			if len(from) < closest || !config.Within(from, dir) {
				continue
			}
			if len(from) > closest {
				closest, names = len(from), nil
			}
			names = append(names, name)
		}
	}
	return names
}

// plain is path without the second name that macOS has for most folders.
func plain(path string) string {
	path = filepath.Clean(path)
	if config.Within(index.DataVolume, path) {
		return filepath.Join("/", path[len(index.DataVolume):])
	}
	return path
}

// FileTotals has what Text says about LargeFiles, apart from its rows.
type FileTotals struct {
	Days                    int64 // since the last change
	Windows                 []Window
	Undated, Small, InUnits Total         // not in a row
	WhyUndated              index.Unknown // Undated or NotRecorded
	Folders                 Total         // rows of Unused, whose files are not in LargeFiles
	Routed, Unrouted        Total         // rows with a single archive route, and the others
}

// FileTotals is only of use if the request had a FileSearch.
func (r *Report) FileTotals() FileTotals {
	t := FileTotals{Days: r.days, Windows: r.windows, Undated: r.undated, Small: r.small, InUnits: r.inUnits,
		WhyUndated: index.Undated, Folders: r.folders}
	if !r.recorded() {
		t.WhyUndated = index.NotRecorded
	}
	t.Routed, t.Unrouted = r.split(LargeFiles, func(row *Row) bool { return len(row.Routes) == 1 })
	return t
}
