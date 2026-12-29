package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/present"
	"github.com/llbbl/diskmap/internal/text"
)

func printPresent(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("present", usagePresent)
	all := flags.Bool("all", false, "show every file, not only the first of each section")
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() > 1 {
		return usageError{errors.New("usage: " + usagePresent)}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	names := slices.Sorted(maps.Keys(cfg.Destinations))
	if flags.NArg() == 1 {
		names = flags.Args()
		if err := knownDestination(cfg, names[0]); err != nil {
			return usageError{err}
		}
	}
	if !slices.ContainsFunc(names, func(name string) bool { return len(cfg.Destinations[name].Mirror) > 0 }) {
		return errors.New("there is nothing to compare. Mirrored folders go in the config, in [destinations.<name>.mirror]")
	}
	path, err := currentIndex(cfg.DataDir)
	if err != nil {
		return err
	}
	limit := topRows
	if *all {
		limit = 0
	}
	result, err := present.Compare(ctx, present.Request{Config: cfg, Index: path, Names: names, Limit: limit})
	if ctx.Err() != nil {
		return fmt.Errorf("comparison stopped: %w", ctx.Err())
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(out, presentJSON(path, result))
	}
	p := printer{home: home, all: *all}
	p.present(path, result)
	_, err = io.WriteString(out, p.String())
	return err
}

func (p *printer) present(path string, r *present.Result) {
	p.WriteString("Internal index " + text.Clean(path) + "\n")
	p.line(2, "Scanned %s", minute(r.Internal.FinishedAt))
	p.line(0, "%s", present.Note)
	for _, d := range r.Destinations {
		p.WriteString("\nDestination " + text.Clean(d.Name) + " at " + text.Clean(d.Root) + "\n")
		if len(d.Mirrors) == 0 {
			p.line(2, "Nothing is compared, because the config has no mirrored folders for it.")
			continue
		}
		scanned := "Not scanned yet"
		if d.Index != "" {
			p.WriteString("  Index " + text.Clean(d.Index) + "\n")
			scanned = "Scanned " + minute(d.Scan.FinishedAt)
		}
		p.line(2, "%s, volume UUID %s", scanned, text.Clean(cmp.Or(d.Scan.VolumeUUID, "unknown")))
		// These aren't wrapped, so that their paths and commands can be copied.
		for _, w := range d.Warnings {
			p.WriteString("  Warning: " + text.Clean(w.Message) + "\n")
		}
		for _, m := range d.Mirrors {
			p.mirror(m)
		}
	}
}

func minute(t time.Time) string {
	if t.IsZero() {
		return "at an unknown time"
	}
	return t.Format("2006-01-02 15:04")
}

var stateTitles = map[present.State]string{
	present.Present:      "Listed at the destination, same size and time",
	present.Differing:    "Listed differently at the destination",
	present.OnlyInternal: "Nothing listed at that path",
	present.Ambiguous:    "Ambiguous, because several names there or here differ only in case or Unicode form",
	present.Unknown:      "Unknown",
}

func (p *printer) mirror(m present.Mirror) {
	p.WriteString("\n  " + text.Clean(text.Short(p.home, m.From)+" -> "+m.To) + "\n")
	if m.Problem != "" {
		p.line(4, "Not compared")
		return
	}
	for _, s := range present.States {
		p.files(stateTitles[s], *m.Sections[s])
	}
	if m.Elsewhere.Files > 0 {
		p.files("Of those with nothing listed at that path, the same name and size is listed elsewhere, which is only a hint", m.Elsewhere)
	}
	if m.Others > 0 {
		p.line(4, "Symlinks and special files, not compared: %s", humanize.Comma(m.Others))
	}
	if m.Nested > 0 {
		p.line(4, "Folders with a mirror of their own, not compared here: %s", humanize.Comma(m.Nested))
	}
}

func (p *printer) files(title string, s present.Section) {
	if s.Files == 0 {
		p.line(4, "%s: none", title)
		return
	}
	p.line(4, "%s: %s, %s", title, text.Count(s.Files, "file"), text.Size(s.Bytes))
	for _, row := range s.Rows {
		_, _ = fmt.Fprintf(p, "  %10s  %s\n", text.Size(row.Size), text.Clean(text.Short(p.home, row.Original)))
		if row.Candidates > 0 {
			more := ""
			if row.Candidates > 1 {
				more = " and " + text.Count(int64(row.Candidates-1), "other place")
			}
			p.WriteString(strings.Repeat(" ", 14) + "Candidate: " + text.Clean(row.Copy) + more + "\n")
			continue
		}
		if name := filepath.Base(row.Copy); row.Copy != "" && name != filepath.Base(row.Original) {
			p.WriteString(strings.Repeat(" ", 14) + "Listed as " + text.Clean(name) + "\n")
		}
		if why := explain(row); why != "" {
			p.line(14, "%s", why)
		}
	}
	if more := s.Files - int64(len(s.Rows)); more > 0 {
		p.line(4, "and %s more", humanize.Comma(more))
	}
}

func explain(row present.Row) string {
	const second = "2006-01-02 15:04:05"
	sizes := fmt.Sprintf("%s bytes here, %s there.", humanize.Comma(row.Size), humanize.Comma(row.CopySize))
	times := fmt.Sprintf("Modified %s here, %s there.", row.Modified.Format(second), row.CopyModified.Format(second))
	switch row.Reason {
	case "":
		return ""
	case present.Size:
		return sizes
	case present.Time:
		return times
	case present.SizeAndTime:
		return sizes + " " + times
	case present.Kind:
		return "What is there is not a regular file."
	case present.BehindLink:
		return "A symlink is on the way there, and a scan doesn't follow it."
	case present.Undated:
		return "The size is the same, but a time is not recorded."
	}
	return "A folder on the way there: " + diff.Reason(index.Reason(row.Reason)) + "."
}
