package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

const topRows = 10

func printReport(ctx context.Context, args []string, lastUsed report.LastUsed, out io.Writer) error {
	flags := newFlags("report", usageReport)
	all := flags.Bool("all", false, "show every row, not only the largest of each section")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return errors.New("usage: " + usageReport)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path, err := resolveIndex(cfg, flags.Args())
	if err != nil {
		return err
	}
	// Nothing is written until all is known, so a stopped report doesn't look like a complete one.
	p := printer{home: home, all: *all}
	err = p.report(ctx, report.Request{Path: path, Home: home, Rules: cfg.Rules, LastUsed: lastUsed})
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("report stopped: %w", ctx.Err())
	case errors.Is(err, index.ErrUnclassified):
		return fmt.Errorf("%w. To classify it, run: %s", err, text.Clean(classifyCommand(path)))
	case err != nil:
		return err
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

func (p *printer) report(ctx context.Context, req report.Request) error {
	r, err := report.Open(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }() // it was only read

	p.WriteString("Index " + text.Clean(req.Path) + "\n")
	if end := r.Summary.FinishedAt; r.AsOf.Equal(end) {
		p.line(0, "Scanned %s. Ages are counted up to then.", end.Format("2006-01-02 15:04"))
	} else {
		p.line(0, "The end of the scan is unknown or in the future. Ages are counted up to %s.", r.AsOf.Format("2006-01-02 15:04"))
	}
	if r.RulesChanged {
		p.line(0, "The [rules] in the config are different now. This report uses those stored in the index. To apply the new ones, run:")
		p.WriteString("  " + text.Clean(classifyCommand(req.Path)) + "\n")
	}

	p.line(0, "\nStale build output: %s, idle for more than %s", total(r.Total(report.Stale, 0), "project"), count(r.Rules.StaleDays, "day"))
	if err := p.rows(ctx, r, report.Stale); err != nil {
		return err
	}
	p.line(2, "Active projects, not listed: %s", total(r.Total(report.Active, 0), "project"))
	reasons := r.Reasons()
	for _, reason := range slices.Sorted(maps.Keys(reasons)) {
		what, noun := "Unknown activity", "project"
		if reason == report.NoOwner {
			what, noun = "Unknown owner", "folder"
		}
		p.line(2, "%s, so not called stale: %s. Reason: %s.", what, total(reasons[reason], noun), text.Clean(report.Reason(reason)))
	}
	if p.all && len(reasons) > 0 {
		p.line(0, "\nBuild output with unknown activity or owner")
		if err := p.rows(ctx, r, report.Unclear); err != nil {
			return err
		}
	}

	p.line(0, "\nTool caches: %s", total(r.Total(report.Caches, 0), "folder"))
	if err := p.rows(ctx, r, report.Caches); err != nil {
		return err
	}
	if p.commands {
		p.line(2, "%s", report.CommandNote)
	}
	if err := p.unused(ctx, r); err != nil {
		return err
	}
	p.line(0, "\nReview by hand: %s", total(r.Total(report.Review, 0), "folder"))
	if err := p.rows(ctx, r, report.Review); err != nil {
		return err
	}
	p.line(0, "\nSizes are allocated space, not a promise of what would be freed. A file with hard links in "+
		"several rows is in the size of each, but only once in the total of a section. This report changed nothing.")
	return nil
}

func (p *printer) unused(ctx context.Context, r *report.Report) error {
	// The rows come first, because reading them leaves out folders with a recent use.
	rows := printer{home: p.home, all: p.all}
	if err := rows.rows(ctx, r, report.Unused); err != nil {
		return err
	}
	p.line(0, "\nUser data that may be unused: %s", total(r.Total(report.Unused, 0), "folder"))
	p.line(2, "Folders of at least %s, not modified for more than %s. Check them before you act.",
		size(int64(r.Rules.MinUnusedSize)), count(r.Rules.NASAfterDays, "day"))
	if known, unknown := r.LastUses(); known.Rows+unknown.Rows > 0 {
		p.line(2, "Large files last used long ago: %s. Last use unknown: %s.", total(known, "folder"), total(unknown, "folder"))
	}
	if r.BelowHome {
		p.line(2, "The scan started below your home folder, so these could belong to a project above the scanned folder.")
	}
	p.WriteString(rows.String())
	used, changed := r.LeftOut()
	if used.Rows > 0 {
		p.line(2, "Left out, used recently according to Spotlight now: %s", total(used, "folder"))
	}
	if changed.Rows > 0 {
		p.line(2, "Left out, a large file changed since the scan: %s", total(changed, "folder"))
	}
	if r.Undecided > 0 {
		p.line(2, "Undecided, because contents or usable file times are missing: %s", count(int64(r.Undecided), "folder"))
	}
	return nil
}

// rows writes the first rows of a section, or all of them, and adds up the rest.
func (p *printer) rows(ctx context.Context, r *report.Report, s report.Section) error {
	limit, shown := topRows, 0
	if p.all {
		limit = index.MaxPage
	}
	for {
		page, err := r.Page(ctx, s, shown, limit)
		if err != nil {
			return err
		}
		for _, row := range page {
			p.row(row)
		}
		if shown += len(page); !p.all || len(page) < limit {
			break
		}
	}
	if rest := r.Total(s, shown); rest.Rows > 0 {
		unchecked := ""
		if s == report.Unused {
			unchecked = ", not checked for a recent use"
		}
		p.line(2, "and %s more, %s%s", humanize.Comma(int64(rest.Rows)), size(rest.Allocated), unchecked)
	}
	return nil
}

func (p *printer) row(row report.Row) {
	age := ""
	switch row.Section {
	case report.Stale:
		age = count(row.IdleDays, "day") + " idle  "
	case report.Unused:
		age = count(row.IdleDays, "day") + " old  "
	}
	path := text.Clean(p.short(row.Path))
	if row.FilesOnly {
		path += " (only the files directly in it)"
	}
	// The path comes last and is never cut, so that it can be copied.
	_, _ = fmt.Fprintf(p, "  %10s  %s%s\n", size(row.Allocated), age, path)
	p.line(14, "%s", text.Clean(row.Explanation))
	if row.Command != "" {
		p.commands = true
		p.WriteString(strings.Repeat(" ", 14) + "Command: " + row.Command + "\n")
	}
}

// short replaces the home folder with "~", also where a scan of the macOS data volume has it.
func (p *printer) short(path string) string {
	for _, home := range []string{p.home, "/System/Volumes/Data" + p.home} {
		if p.home != "/" && config.Within(home, path) {
			return "~" + strings.TrimPrefix(path, strings.TrimSuffix(home, "/"))
		}
	}
	return path
}

func total(t report.Total, noun string) string {
	if t.Rows == 0 {
		return "none"
	}
	return count(int64(t.Rows), noun) + ", " + size(t.Allocated)
}

func count(n int64, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return humanize.Comma(n) + " " + noun
}

func size(n int64) string { return humanize.IBytes(uint64(max(0, n))) }
