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
	p.line(2, "%s", text.Clean(diff.About(s)))
	for _, root := range s.Roots {
		p.WriteString("  Root " + text.Clean(text.Short(p.home, root)) + "\n")
	}
}

func (p *printer) diff(c *diff.Comparison) error {
	for _, w := range c.Warnings {
		p.line(0, "Warning: %s", diff.Explain(w))
	}
	for _, line := range c.NotCompared(p.home) {
		p.WriteString(text.Clean(line) + "\n")
	}

	p.line(0, "\nOverall change")
	for _, r := range c.Roots {
		p.WriteString("  " + text.Clean(r.Line(p.home)) + "\n")
	}
	if doubt := c.Doubt(); doubt != "" {
		p.line(2, "%s", doubt)
	}
	p.line(0, "")
	for _, line := range c.States() {
		p.line(0, "%s", line)
	}
	for _, s := range diff.Sections {
		if err := p.changes(c, s); err != nil {
			return err
		}
	}
	p.line(0, "\n%s", diff.Note)
	return nil
}

func (p *printer) changes(c *diff.Comparison, s diff.Selection) error {
	title := c.Title(s)
	if title == "" {
		return nil
	}
	p.line(0, "\n%s", title)
	rows := topRows
	if p.all {
		rows = c.Total(s, 0).Rows
	}
	page, err := c.Page(s, 0, rows)
	if err != nil {
		return err
	}
	for _, row := range page {
		p.WriteString("  " + text.Clean(row.Line(p.home)) + "\n")
		for _, line := range row.Evidence() {
			p.line(14, "%s", text.Clean(line))
		}
	}
	if more := c.More(s, rows); more != "" {
		p.line(2, "%s", more)
	}
	return nil
}
