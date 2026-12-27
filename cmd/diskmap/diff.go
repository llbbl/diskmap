package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

func printDiff(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("diff", usageDiff)
	all := flags.Bool("all", false, "show every row, not only the largest")
	if err := flags.Parse(args); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	before, after, err := indexPair(flags.Args())
	if err != nil {
		return err
	}
	c, err := diff.Open(ctx, before, after)
	if ctx.Err() != nil {
		return fmt.Errorf("comparison stopped: %w", ctx.Err())
	}
	if err != nil {
		return err
	}
	p := printer{home: home, all: *all}
	p.side("Old", before, c.Old)
	p.side("New", after, c.New)
	if err := p.diff(c); err != nil {
		return err
	}
	_, err = io.WriteString(out, p.String())
	return err
}

// indexPair returns the two indexes in args, or else the two whose scans ended last. Links are
// resolved here, so a scan that ends meanwhile doesn't change what is compared.
func indexPair(args []string) (before, after string, err error) {
	switch len(args) {
	case 0:
	case 2:
		if before, err = filepath.EvalSymlinks(args[0]); err == nil {
			after, err = filepath.EvalSymlinks(args[1])
		}
		return before, after, err
	default:
		return "", "", errors.New("usage: " + usageDiff)
	}
	cfg, err := config.Load()
	if err != nil {
		return "", "", err
	}
	snapshots, err := index.Snapshots(cfg.DataDir)
	if err != nil {
		return "", "", err
	}
	if len(snapshots) < 2 {
		return "", "", fmt.Errorf("a comparison needs two indexes, and data_dir has %d. Make one with \"%s\"", len(snapshots), usageScan)
	}
	// A name has the time when its scan started, and scans can overlap.
	ended := map[string]int64{}
	for _, s := range snapshots {
		ended[s.Path] = endOf(s.Path)
	}
	slices.SortStableFunc(snapshots, func(a, b index.Snapshot) int {
		if c := cmp.Compare(ended[b.Path], ended[a.Path]); c != 0 || a.Current == b.Current {
			return c
		}
		if a.Current {
			return -1
		}
		return 1
	})
	return snapshots[1].Path, snapshots[0].Path, nil
}

// endOf returns when a scan ended, or else the time in the name of its index. An index that can't
// be opened keeps its place that way, and the comparison says what is wrong with it.
func endOf(path string) int64 {
	if r, err := index.Open(path); err == nil {
		defer func() { _ = r.Close() }() // it was only read
		if end := r.Summary().FinishedAt; !end.IsZero() {
			return end.Unix()
		}
	}
	return index.NameTime(path).Unix()
}

func (p *printer) side(name, path string, s index.Summary) {
	p.WriteString(name + " index " + text.Clean(path) + "\n")
	end := "at an unknown time"
	if !s.FinishedAt.IsZero() {
		end = s.FinishedAt.Format("2006-01-02 15:04")
	}
	p.line(2, "Scanned %s, source %s, %s in %s", end, text.Clean(s.Source), text.Count(s.Files, "file"), text.Count(s.Dirs, "folder"))
	for _, root := range s.Roots {
		p.WriteString("  Root " + text.Clean(text.Short(p.home, root)) + "\n")
	}
}

func (p *printer) diff(c *diff.Comparison) error {
	for _, w := range c.Warnings {
		p.line(0, "Warning: %s", diff.Explain(w))
	}
	for _, only := range []struct {
		side  string
		roots []string
	}{{"old", c.OnlyOld}, {"new", c.OnlyNew}} {
		for _, root := range only.roots {
			p.WriteString("Not compared, only in the " + only.side + " index: " + text.Clean(text.Short(p.home, root)) + "\n")
		}
	}

	p.line(0, "\nOverall change")
	for _, r := range c.Roots {
		_, _ = fmt.Fprintf(p, "  %10s  %s before, %s now  %s\n", growth(r.Delta()), text.Size(r.Old), text.Size(r.New), text.Clean(text.Short(p.home, r.Path)))
	}
	unknown := c.State(diff.Unknown)
	if unknown.Old != 0 || unknown.New != 0 {
		p.line(2, "This includes the unknown folders below, so not all of it has to be real.")
	}
	p.line(0, "")
	for _, s := range []struct {
		name  string
		state diff.State
	}{{"Added", diff.Added}, {"Removed", diff.Removed}, {"Changed", diff.Changed}} {
		what := "none"
		if t := c.State(s.state); t.Rows > 0 {
			what = text.Count(int64(t.Rows), "folder") + ", " + growth(t.Delta())
		}
		p.line(0, "%s: %s", s.name, what)
	}
	p.line(0, "Unknown: %s", unsure(unknown))

	for _, s := range []struct {
		title string
		rows  diff.Selection
	}{{"Largest increases", diff.Growth}, {"Largest decreases", diff.Shrinkage}, {"Added or removed, without a size", diff.Empty},
		{"Unknown, because the scans don't say enough", diff.Unresolved}} {
		if err := p.changes(c, s.title, s.rows); err != nil {
			return err
		}
	}
	p.line(0, "\nSizes are allocated space. This comparison only read the indexes and changed nothing.")
	return nil
}

func (p *printer) changes(c *diff.Comparison, title string, s diff.Selection) error {
	rows := c.Total(s, 0).Rows
	if rows == 0 {
		return nil
	}
	p.line(0, "\n%s: %s", title, text.Count(int64(rows), "folder"))
	if !p.all {
		rows = topRows
	}
	page, err := c.Page(s, 0, rows)
	if err != nil {
		return err
	}
	for _, row := range page {
		p.change(row)
	}
	if rest := c.Total(s, rows); rest.Rows > 0 {
		what := growth(rest.Delta())
		if s == diff.Unresolved {
			what = sizes(rest.Old, rest.New)
		}
		p.line(2, "and %s more, %s", humanize.Comma(int64(rest.Rows)), what)
	}
	return nil
}

func (p *printer) change(row diff.Row) {
	path := text.Clean(text.Short(p.home, row.Path))
	if row.FilesOnly {
		path += " (only the files directly in it)"
	}
	if row.State != diff.Unknown {
		_, _ = fmt.Fprintf(p, "  %10s  %-7s  %s\n", growth(row.Delta()), row.State, path)
	} else {
		_, _ = fmt.Fprintf(p, "  %10s  %s\n", row.State, path)
	}
	switch row.State {
	case diff.Changed:
		p.line(14, "%s before, %s now.", text.Size(row.Old), text.Size(row.New))
	case diff.Unknown:
		p.line(14, "%s.", sizes(row.Old, row.New))
		if row.OldMissing != "" {
			p.line(14, "Old index: %s.", text.Clean(diff.Reason(row.OldMissing)))
		}
		if row.NewMissing != "" {
			p.line(14, "New index: %s.", text.Clean(diff.Reason(row.NewMissing)))
		}
	}
	if row.Incomplete {
		p.line(14, "Contents are missing, so the size is a minimum.")
	}
}

func unsure(t diff.Total) string {
	if t.Rows == 0 {
		return "none"
	}
	return text.Count(int64(t.Rows), "folder") + ", " + sizes(t.Old, t.New)
}

func sizes(before, after int64) string {
	return text.Size(before) + " in the old index and " + text.Size(after) + " in the new one"
}

func growth(n int64) string {
	switch {
	case n > 0:
		return "+" + text.Size(n)
	case n < 0:
		return "-" + text.Size(-n)
	}
	return text.Size(0)
}
