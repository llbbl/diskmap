package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

const topRows = 10

func printReport(ctx context.Context, args []string, lastUsed report.LastUsed, out io.Writer) error {
	flags := newFlags("report", usageReport)
	all := flags.Bool("all", false, "show every row, not only the largest of each section")
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() > 1 {
		return usageError{errors.New("usage: " + usageReport)}
	}
	return writeReport(ctx, flags.Args(), *all, *asJSON, report.Request{LastUsed: lastUsed}, out)
}

const maxDays = 36_500

func printFiles(ctx context.Context, args []string, lastUsed report.LastUsed, out io.Writer) error {
	flags := newFlags("files", usageFiles)
	all := flags.Bool("all", false, "show every file, not only the largest")
	asJSON := jsonFlag(flags)
	search := &report.FileSearch{}
	flags.Func("days", "list files not modified for more than `N` days (default nas_after_days, as stored in the index)", func(s string) error {
		days, err := strconv.ParseInt(s, 10, 64)
		if err != nil || days < 1 || days > maxDays {
			return fmt.Errorf("must be a whole number of days from 1 to %d", maxDays)
		}
		search.Days = days
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() > 1 {
		return usageError{errors.New("usage: " + usageFiles)}
	}
	return writeReport(ctx, flags.Args(), *all, *asJSON, report.Request{LastUsed: lastUsed, Files: search}, out)
}

// writeReport writes the report on folders, large files or developer tooling that req asks for. It
// fills in the rest of req from the config.
func writeReport(ctx context.Context, args []string, all, asJSON bool, req report.Request, out io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx = memlimit.With(ctx, cfg.Memory.Limit)
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path, err := resolveIndex(cfg, args)
	if err != nil {
		return err
	}
	if req.Files != nil {
		req.Files.Destinations = cfg.Destinations
	}
	// Nothing is written until all is known, so a stopped report doesn't look like a complete one.
	p := printer{home: home, all: all}
	var result envelope
	protected, problems, err := plan.Protection(ctx, cfg.Protect.Paths)
	if err == nil {
		req.Path, req.Home, req.Rules, req.Protected = path, home, cfg.Rules, protected
		if asJSON {
			result, err = reportJSON(ctx, req, all, problems)
		} else {
			err = p.report(ctx, req, problems)
		}
	}
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("report stopped: %w", ctx.Err())
	case errors.Is(err, index.ErrUnclassified):
		return fmt.Errorf("%w. To classify it, run: %s", err, text.Clean(classify.Command(path)))
	case err != nil:
		return err
	}
	if asJSON {
		return writeJSON(out, result)
	}
	_, err = io.WriteString(out, p.String())
	return err
}

type printer struct {
	strings.Builder
	home     string
	all      bool
	commands bool // a row had one
}

// line writes text that is at most 80 columns wide. Only paths and commands can be longer.
func (p *printer) line(indent int, format string, args ...any) {
	space := strings.Repeat(" ", indent)
	wrapped := ansi.Wordwrap(fmt.Sprintf(format, args...), 80-indent, "")
	p.WriteString(space + strings.ReplaceAll(wrapped, "\n", "\n"+space) + "\n")
}

func (p *printer) report(ctx context.Context, req report.Request, problems []string) error {
	r, err := report.Open(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }() // it was only read

	p.WriteString("Index " + text.Clean(req.Path) + "\n")
	p.line(0, "%s", r.About())
	for _, problem := range problems {
		p.line(0, "%s", text.Clean(problem))
	}
	if r.RulesChanged {
		p.line(0, "%s", report.RulesNote)
		p.WriteString("  " + text.Clean(classify.Command(req.Path)) + "\n")
	}
	if req.Inventory {
		return p.inventory(ctx, r)
	}
	shown, note := []report.Section{report.Stale, report.Unclear, report.Caches, report.Unused, report.Review}, report.SizeNote
	if req.Files != nil {
		shown, note = []report.Section{report.LargeFiles}, report.FilesNote
	}
	for _, s := range shown {
		if s == report.Unclear && (!p.all || r.Total(s, 0).Rows == 0) {
			continue
		}
		if err := p.section(ctx, r, s); err != nil {
			return err
		}
	}
	p.line(0, "\n%s", note)
	return nil
}

func (p *printer) section(ctx context.Context, r *report.Report, s report.Section) error {
	// The rows come first, because reading them can leave out some.
	rows := printer{home: p.home, all: p.all}
	if err := rows.rows(ctx, r, s); err != nil {
		return err
	}
	if err := r.Estimate(ctx, s); err != nil {
		return err
	}
	title, above, below := r.Text(s)
	p.line(0, "\n%s", title)
	for _, note := range above {
		p.line(2, "%s", text.Clean(note))
	}
	p.WriteString(rows.String())
	if rows.commands {
		p.line(2, "%s", report.CommandNote)
	}
	for _, note := range below {
		p.line(2, "%s", text.Clean(note))
	}
	return nil
}

// listed returns the first rows of a section, or all of them.
func listed(ctx context.Context, r *report.Report, s report.Section, all bool) ([]report.Row, error) {
	var rows []report.Row
	limit := topRows
	if all {
		limit = index.MaxPage
	}
	for {
		page, err := r.Page(ctx, s, len(rows), limit)
		if err != nil {
			return nil, err
		}
		if rows = append(rows, page...); !all || len(page) < limit {
			return rows, nil
		}
	}
}

// rows writes the first rows of a section, or all of them, and adds up the rest.
func (p *printer) rows(ctx context.Context, r *report.Report, s report.Section) error {
	list, err := listed(ctx, r, s, p.all)
	if err != nil {
		return err
	}
	for _, row := range list {
		p.row(row)
	}
	if more := r.More(s, len(list)); more != "" {
		p.line(2, "%s", more)
	}
	return nil
}

func (p *printer) row(row report.Row) {
	age := row.Age()
	if age != "" {
		age += "  "
	}
	if row.Protected != "" {
		age += "protected  "
	}
	// The path comes last and is never cut, so that it can be copied.
	_, _ = fmt.Fprintf(p, "  %10s  %s%s\n", text.Size(row.Allocated), age, text.Clean(row.Place(p.home)))
	p.line(14, "%s", text.Clean(row.Explanation))
	if row.Command != "" {
		p.commands = true
		p.WriteString(strings.Repeat(" ", 14) + "Command: " + row.Command + "\n")
	}
	if row.Inspect != "" {
		p.WriteString(strings.Repeat(" ", 14) + "To see which folder it uses: " + row.Inspect + "\n")
	}
}
