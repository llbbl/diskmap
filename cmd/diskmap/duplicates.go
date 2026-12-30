package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/duplicates"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
)

const defaultLeast = 1 << 20

// printDuplicates tells status what --check reads.
func printDuplicates(ctx context.Context, args []string, out, status io.Writer) error {
	flags := newFlags("duplicates", usageDuplicates)
	asJSON := jsonFlag(flags)
	check := flags.Bool("check", false, "also read these files in full, and show which have the same content")
	all := flags.Bool("all", false, "with --check, show every file, not only the first of each list")
	least, most := config.Size(defaultLeast), config.Size(0)
	flags.Func("min-size", "leave out files smaller than this `size`, such as \"500 MB\" (default 1 MiB)", sizeValue(&least))
	flags.Func("max-read", "with --check, read the largest files first, and stop before it is more than this `size` in all", sizeValue(&most))
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if !*check && (*all || most > 0) {
		return usageError{errors.New("--all and --max-read need --check. usage: " + usageDuplicates)}
	}
	var folders []string
	for _, arg := range flags.Args() {
		if arg == "" { // such as from an unset variable, which must not mean the current folder
			return usageError{errors.New("the name of a folder is empty")}
		}
		path, err := filepath.Abs(arg)
		if err != nil {
			return err
		}
		// The scan has real paths. One that is gone by now can still be in it.
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			path = resolved
		}
		folders = append(folders, path)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx = memlimit.With(ctx, cfg.Memory.Limit)
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path, err := currentIndex(cfg.DataDir)
	if err != nil {
		return err
	}
	req := duplicates.Request{Index: path, Least: int64(least), Folders: folders}
	var result *duplicates.Result
	var problems []string // with the protected paths
	if *check {
		limit := topRows
		if *all {
			limit = 0
		}
		checked := duplicates.CheckRequest{Request: req, MaxRead: int64(most), Limit: limit}
		if checked.Protected, problems, err = plan.Protection(ctx, cfg.Protect.Paths); err == nil {
			result, err = checkDuplicates(ctx, checked, status)
		}
	} else {
		result, err = duplicates.Find(ctx, req)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("search stopped: %w", ctx.Err())
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(out, duplicatesJSON(req, result, problems))
	}
	p := printer{home: home}
	p.duplicates(req, result, problems)
	_, err = io.WriteString(out, p.String())
	return err
}

// checkDuplicates clears the live line before the result is printed.
func checkDuplicates(ctx context.Context, req duplicates.CheckRequest, status io.Writer) (*duplicates.Result, error) {
	shown := readingOn(status)
	defer shown.clear()
	req.Progress = shown.progress
	req.Start = func(files, bytes int64) {
		shown.total = bytes
		_, _ = fmt.Fprintf(status, "Reading %s, %s in all.\n", text.Count(files, "file"), text.Size(bytes))
	}
	return duplicates.Check(ctx, req)
}

func (p *printer) duplicates(req duplicates.Request, r *duplicates.Result, problems []string) {
	p.WriteString("Index " + text.Clean(req.Index) + "\n")
	p.line(2, "Scanned %s", minute(r.Scan.FinishedAt))
	for _, folder := range req.Folders {
		p.WriteString("  Only below " + text.Clean(text.Short(p.home, folder)) + "\n")
	}
	note := duplicates.Note
	if r.Checked != nil {
		note = duplicates.CheckNote
	}
	p.line(0, "%s", note)
	found := "none"
	if r.Files > 0 {
		found = fmt.Sprintf("%s in %s, %s", text.Count(r.Files, "file"), text.Count(r.Sizes, "size"), text.Size(r.Bytes))
	}
	p.line(2, "Regular files of %s or more, hard links counted once: %s", text.Size(req.Least), found)
	p.line(2, "Empty files, not counted above: %s", humanize.Comma(r.Empty))
	switch {
	case r.Checked != nil:
		p.checkedDuplicates(r.Checked, problems)
	case r.Files > 0 && len(req.Folders) == 0 && req.Least == defaultLeast:
		p.WriteString("To read and compare them, run: diskmap duplicates --check\n")
	case r.Files > 0:
		p.WriteString("To read and compare them, add --check to this command.\n")
	}
}

var notCompared = map[duplicates.Outcome]string{
	duplicates.Stale:   "Changed since the scan or while read",
	duplicates.InCloud: "In the cloud, not downloaded",
	duplicates.Unread:  "Not readable",
}

func (p *printer) checkedDuplicates(c *duplicates.Checked, problems []string) {
	if left := c.NotRead; left != nil {
		p.line(2, "Partial, because of --max-read: files of %s or less were not read. That is %s in %s, %s",
			text.Count(left.Largest, "byte"), text.Count(left.Files, "file"), text.Count(left.Sizes, "size"), text.Size(left.Bytes))
	}
	for _, problem := range problems {
		p.line(2, "%s", text.Clean(problem))
	}
	if c.Groups.Count == 0 {
		p.WriteString("\nSame content: none\n")
	} else {
		p.WriteString("\n")
		p.line(0, "Same content: %s in %s. The extra copies are %s long.", text.Count(c.Groups.Files, "file"), text.Count(c.Groups.Count, "group"), text.Size(c.Groups.Extra))
		p.line(0, "They take up to %s. %s", text.Size(c.Space.UpTo), text.Caveat)
		for _, cause := range c.Space.Causes {
			p.line(0, "Unsure: %s.", cause)
		}
	}
	for _, g := range c.Groups.Rows {
		names := ""
		if g.Names > g.Files {
			names = " under " + text.Count(g.Names, "name")
		}
		p.line(2, "%s each, %s copies%s", text.Size(g.Size), humanize.Comma(g.Files), names)
		for _, file := range g.Copies {
			p.names("      ", 8, file)
		}
		p.more(6, g.More(), "file")
	}
	p.more(2, c.Groups.Count-int64(len(c.Groups.Rows)), "group")
	p.WriteString("\nNot compared\n")
	for _, o := range duplicates.Outcomes {
		p.single(2, notCompared[o], *c.Failed[o])
	}
	p.WriteString("\n")
	if p.total(0, "Read without a match", c.Unmatched.Files, c.Unmatched.Bytes) {
		for _, file := range c.Unmatched.Rows {
			p.names(fmt.Sprintf("  %10s  ", text.Size(file.Size)), 14, file)
		}
		p.more(4, c.Unmatched.Files-int64(len(c.Unmatched.Rows)), "file")
	}
}

// names shows a file after start, with its hard links and clones indented below it.
func (p *printer) names(start string, indent int, file duplicates.Copy) {
	space := strings.Repeat(" ", indent)
	for i, n := range file.Names {
		if i > 0 {
			start = space + "hard link: "
		}
		p.WriteString(start + text.Clean(text.Short(p.home, n.Path)) + "\n")
		if n.Protected != "" {
			p.WriteString(space + "protected by " + text.Clean(text.Short(p.home, n.Protected)) + "\n")
		}
	}
	p.more(indent, file.Count-int64(len(file.Names)), "hard link")
	for _, clone := range file.Clones {
		p.names(space+"same blocks (clone): ", indent+2, clone)
	}
}

// total reports whether there are any files.
func (p *printer) total(indent int, title string, files, bytes int64) bool {
	if files == 0 {
		p.line(indent, "%s: none", title)
		return false
	}
	p.line(indent, "%s: %s, %s", title, text.Count(files, "file"), text.Size(bytes))
	return true
}

func (p *printer) more(indent int, n int64, noun string) {
	if n > 0 {
		p.line(indent, "and %s", text.Count(n, "more "+noun))
	}
}

func (p *printer) single(indent int, title string, s duplicates.Section) {
	if !p.total(indent, title, s.Files, s.Bytes) {
		return
	}
	for _, row := range s.Rows {
		_, _ = fmt.Fprintf(p, "  %10s  %s\n", text.Size(row.Size), text.Clean(text.Short(p.home, row.Path)))
		p.line(14, "%s.", text.Clean(row.Why))
	}
	p.more(4, s.Files-int64(len(s.Rows)), "file")
}

func minSizeFlag(flags *flag.FlagSet, least *config.Size, usage string) {
	flags.Func("min-size", usage, sizeValue(least))
}

// sizeValue reads a size of at least one byte into a flag's variable.
func sizeValue(into *config.Size) func(string) error {
	return func(s string) error {
		if err := into.UnmarshalText([]byte(s)); err != nil {
			return err
		}
		if *into < 1 {
			return errors.New("must be at least 1 byte")
		}
		return nil
	}
}
