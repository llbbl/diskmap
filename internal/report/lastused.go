package report

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/walk"
)

// Checks touch the disk as it is now, so they stay small. The limits on all files and on the
// time are for a whole Report.
const (
	LargeFile  = 100_000_000 // only files with more bytes are checked for their last use
	maxRowFile = 50          // the largest files of one row, which are one batch
	maxFiles   = 500
	maxWait    = 10 * time.Second
)

// LastUse is what Spotlight says now about the large files of a row. It is no evidence for
// the time of the scan.
type LastUse struct {
	CheckedAt time.Time // zero if nothing was checked
	Files     int       // over 100 MB
	Dated     int       // of those, with a date
	Latest    time.Time // of these dates, zero if there are none
	// Modified is the time of a large file that changed since the scan, and recently. It comes
	// from the file itself, and is zero if there is none.
	Modified time.Time
	// Checked are the files that were looked up. A date only says something about these.
	Checked []Checked
}

// Checked is a file as it was just before its last use was looked up.
type Checked struct {
	Rel      string // the path from the row's folder
	Dev, Ino uint64
	Size     int64
	Mtime    unix.Timespec
}

// LastUsed returns the current last use of each file, zero if unknown.
type LastUsed func(ctx context.Context, paths []string) ([]time.Time, error)

// Spotlight returns the lookup for this system, nil if it has none.
func Spotlight() LastUsed {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return mdls
}

// mdls needs absolute paths, because it would take one with a leading "-" for an option.
func mdls(ctx context.Context, paths []string) ([]time.Time, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/mdls", append([]string{"-raw", "-name", "kMDItemLastUsedDate"}, paths...)...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("mdls: %w", err)
	}
	return parseDates(string(out))
}

// parseDates reads the values that mdls separates with NUL characters.
func parseDates(out string) ([]time.Time, error) {
	var dates []time.Time
	for value := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		var at time.Time
		if value != "(null)" {
			var err error
			if at, err = time.Parse("2006-01-02 15:04:05 -0700", value); err != nil {
				return nil, fmt.Errorf("mdls: %w", err)
			}
		}
		dates = append(dates, at)
	}
	return dates, nil
}

// recent reports whether t is too late for a row of s to be unused.
func (r *Report) recent(s Section, t time.Time) bool {
	if s == LargeFiles {
		return !r.Older(t, r.days)
	}
	return !r.Older(t, r.Rules.NASAfterDays)
}

// checkUse checks the rows of a section up to end, and removes those with a recent use.
func (r *Report) checkUse(ctx context.Context, s Section, end int) error {
	for r.checked[s] < min(end, len(r.rows[s])) {
		row := r.rows[s][r.checked[s]]
		var err error
		if s == Unused {
			if row.Path, err = r.reader.Path(ctx, row.Dir); err != nil {
				return err
			}
		}
		if row.Unknown, err = r.checkRow(ctx, row); err != nil {
			return err
		}
		// The end of the scan is no later than now, so counting from there keeps more folders out.
		use := row.LastUse
		changed, used := !use.Modified.IsZero(), use.Dated > 0 && r.recent(s, use.Latest)
		if changed {
			r.changed[s] = append(r.changed[s], row)
		} else if used {
			r.used[s] = append(r.used[s], row)
		}
		if changed || used {
			r.rows[s] = slices.Delete(r.rows[s], r.checked[s], r.checked[s]+1)
			r.frees[s] = nil // it included this row
			continue
		}
		row.Explanation = row.ExplainUse()
		r.checked[s]++
	}
	return ctx.Err()
}

// checkRow returns an error only if ctx is cancelled. Anything else that goes wrong leaves
// the last use unknown.
func (r *Report) checkRow(ctx context.Context, row *Row) (index.Unknown, error) {
	files := r.large[row]
	row.LastUse.Files = len(files)
	ask := files[:min(len(files), maxRowFile, r.files)]
	switch {
	case r.lastUsed == nil:
		return NoSpotlight, nil
	case len(files) == 0:
		return NoLargeFile, nil
	case len(ask) == 0 || r.wait <= 0:
		return NotChecked, nil
	}
	paths := make([]string, len(ask))
	for i, f := range ask {
		dir, err := r.reader.Path(ctx, f.Dir)
		if err != nil {
			return "", err
		}
		paths[i] = filepath.Join(dir, f.Name)
	}

	start := time.Now()
	row.LastUse.CheckedAt = start
	limited, cancel := context.WithTimeout(ctx, r.wait)
	defer cancel()
	recent := func(t time.Time) bool { return r.recent(row.Section, t) && !t.After(start) }
	type answer struct {
		dates    []time.Time
		checked  []Checked
		modified time.Time
		err      error
	}
	// A drive that doesn't respond, or a privacy question, can block a call for longer than ctx allows.
	done := make(chan answer, 1)
	go func() {
		dates, checked, modified, err := lookUp(limited, r.lastUsed, recent, ask, paths)
		done <- answer{dates, checked, modified, err}
	}()
	var got answer
	select {
	case got = <-done:
	case <-limited.Done():
		got.err = limited.Err()
	}
	r.files -= len(ask)
	r.wait -= time.Since(start)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case got.err != nil && limited.Err() != nil:
		return NotChecked, nil
	case got.err != nil:
		return CheckFailed, nil
	}

	row.LastUse.Modified = got.modified
	for _, c := range got.checked {
		rel, err := filepath.Rel(row.Path, c.Rel)
		if err != nil {
			return CheckFailed, nil
		}
		c.Rel = rel
		row.LastUse.Checked = append(row.LastUse.Checked, c)
	}
	for _, at := range got.dates {
		if !at.IsZero() {
			row.LastUse.Dated++
			if at.After(row.LastUse.Latest) {
				row.LastUse.Latest = at
			}
		}
	}
	switch {
	case len(got.dates) < len(ask):
		return Changed, nil
	case len(ask) < len(files):
		return NotChecked, nil
	case row.LastUse.Dated < len(files):
		return NoDate, nil
	}
	return "", nil
}

// Tests replace this to imitate cloud storage.
var placeholder = walk.Placeholder

// direct returns what is at path, if that is a file that is not in the cloud, with no link and no cloud
// placeholder on the way. A lookup would leave the folder through a link, and download the contents of a placeholder.
func direct(path string) (st unix.Stat_t, ok bool) {
	at := "/"
	for part := range strings.SplitSeq(strings.Trim(filepath.Clean(path), "/"), "/") {
		if err := lstat(at, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || placeholder(&st) {
			return st, false
		}
		at = filepath.Join(at, part)
	}
	err := lstat(at, &st)
	return st, err == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && !placeholder(&st)
}

func lstat(path string, st *unix.Stat_t) error {
	return walk.Retry(func() error { return unix.Lstat(path, st) })
}

// lookUp returns the dates of the files that are still as the index has them, and those files
// with their full paths. If another one was modified since then and recently, it returns only
// that time.
func lookUp(ctx context.Context, lastUsed LastUsed, recent func(time.Time) bool, files []index.File, paths []string) (dates []time.Time, checked []Checked, modified time.Time, err error) {
	var same []string
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, nil, modified, err
		}
		if !filepath.IsAbs(paths[i]) {
			return nil, nil, modified, errors.New("the index has relative paths")
		}
		st, ok := direct(paths[i])
		if !ok {
			continue
		}
		switch at := time.Unix(st.Mtim.Unix()); {
		case at.Unix() == f.Mtime && st.Size == f.Size:
			same = append(same, paths[i])
			checked = append(checked, Checked{Rel: paths[i], Dev: uint64(st.Dev), Ino: st.Ino, Size: st.Size, Mtime: st.Mtim})
		case at.Unix() > f.Mtime && recent(at):
			return nil, nil, at, nil
		}
	}
	if len(same) == 0 {
		return nil, nil, modified, nil
	}
	if dates, err = lastUsed(ctx, same); err != nil {
		return nil, nil, modified, err
	}
	if len(dates) != len(same) {
		return nil, nil, modified, fmt.Errorf("got %d dates for %d files", len(dates), len(same))
	}
	// For a file that isn't indexed, Spotlight returns the modification time instead.
	for i, at := range dates {
		if sec, _ := checked[i].Mtime.Unix(); at.Unix() == sec {
			dates[i] = time.Time{}
		}
	}
	return dates, checked, modified, nil
}

// ExplainUse is the explanation of a row of Unused or LargeFiles. It names Newest as the time of
// the newest file.
func (row Row) ExplainUse() string {
	if row.Section == LargeFiles {
		return row.explainFile()
	}
	use := row.LastUse
	says := ""
	if use.Dated > 0 {
		says = fmt.Sprintf(" Spotlight says now: newest last use %s, for %d of %d files over 100 MB.", date(use.Latest), use.Dated, use.Files)
	}
	last := " Smaller files were not checked."
	if row.Unknown != "" {
		last = " Last use unknown: " + Reason(row.Unknown) + "."
	}
	return "Newest file " + date(row.Newest) + "." + says + last
}

func (row Row) explainFile() string {
	says := "Spotlight says now: last used " + date(row.LastUse.Latest) + "."
	switch row.Unknown {
	case "":
	case NoDate:
		says = "Last use unknown: Spotlight has no date for it."
		if row.LastUse.Dated > 0 {
			says = "Last use unknown: Spotlight has no date for one of its hard links."
		}
	case Changed:
		says = "Last use unknown: it changed, is gone, is behind a link or can't be read."
	default:
		says = "Last use unknown: " + Reason(row.Unknown) + "."
	}
	if row.Protected != "" { // so it takes no route
		return "Modified " + date(row.Newest) + ". " + says
	}
	route := "No archive route."
	if len(row.Routes) == 1 {
		route = "Archive route: " + row.Routes[0] + "."
	} else if len(row.Routes) > 1 {
		route = "No single archive route: " + strings.Join(row.Routes, " and ") + " mirror the same folder."
	}
	return "Modified " + date(row.Newest) + ". " + says + " " + route
}
