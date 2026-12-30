package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/text"
)

func printDiff(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("diff", usageDiff)
	all := flags.Bool("all", false, "show every row, not only the largest")
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	before, after, err := indexPair(flags.Args())
	if err != nil {
		return err
	}
	limit, err := config.MemoryLimit()
	if err != nil {
		return err
	}
	ctx = memlimit.With(ctx, limit)
	c, err := diff.Open(ctx, before, after)
	if ctx.Err() != nil {
		return fmt.Errorf("comparison stopped: %w", ctx.Err())
	}
	if err != nil {
		return err
	}
	if *asJSON {
		result, err := diffJSON(before, after, c, *all)
		if err != nil {
			return err
		}
		return writeJSON(out, result)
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

// indexPair returns the two indexes in args, or else the two whose scans ended last, apart from scans
// of destinations. Links are resolved here, so a scan that ends meanwhile doesn't change what is compared.
func indexPair(args []string) (before, after string, err error) {
	switch len(args) {
	case 0:
	case 2:
		if before, err = findIndex(args[0]); err == nil {
			after, err = findIndex(args[1])
		}
		return before, after, err
	default:
		return "", "", usageError{errors.New("usage: " + usageDiff)}
	}
	cfg, err := config.Load()
	if err != nil {
		return "", "", err
	}
	scans, err := history.List(cfg.DataDir)
	if err != nil {
		return "", "", err
	}
	all := len(scans)
	scans = slices.DeleteFunc(scans, func(s history.Scan) bool { return s.Summary.Destination != "" })
	if len(scans) < 2 {
		apart := ""
		if n := all - len(scans); n > 0 {
			apart = ", apart from " + text.Count(int64(n), "scan") + " of destinations, which can be compared by name"
		}
		return "", "", fmt.Errorf("a comparison needs two indexes, and data_dir has %d%s. Make one with \"%s\"", len(scans), apart, usageScan)
	}
	return scans[1].Path, scans[0].Path, nil
}

// findIndex resolves the links in a path. A name that isn't in the working folder is looked up in data_dir.
func findIndex(arg string) (string, error) {
	_, missing := os.Lstat(arg)
	if !errors.Is(missing, fs.ErrNotExist) || filepath.Base(arg) != arg {
		return filepath.EvalSymlinks(arg)
	}
	cfg, err := config.Load()
	if errors.Is(err, fs.ErrNotExist) {
		return "", missing // comparing two paths needs no config
	} else if err != nil {
		return "", err
	}
	if err := index.CheckDataDir(cfg.DataDir); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(filepath.Join(cfg.DataDir, arg))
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
