package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/text"
)

func listHistory(args []string, out io.Writer) error {
	flags := newFlags("history", usageHistory)
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() != 0 {
		return usageError{errors.New("usage: " + usageHistory)}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	scans, err := history.All(cfg.DataDir)
	if err != nil {
		return err
	}
	used, incomplete := history.Usage(cfg.DataDir)
	if *asJSON {
		return writeJSON(out, historyJSON(scans, used, int64(cfg.History.Budget), incomplete))
	}
	p := printer{home: home}
	p.history(scans, used, int64(cfg.History.Budget), incomplete)
	_, err = io.WriteString(out, p.String())
	return err
}

// history lists the scans and what is wrong. used is a minimum if incomplete is set.
func (p *printer) history(scans []history.Scan, used, budget int64, incomplete error) {
	if len(scans) == 0 {
		p.line(0, "No scans yet. Make one with \"%s\"", usageScan)
	} else {
		limit := ", no budget"
		if budget > 0 {
			limit = " of the " + text.Size(budget) + " budget"
		}
		p.line(0, "Scan history: %s, %s%s", text.Count(int64(len(scans)), "scan"), atLeast(used, incomplete), limit)
		p.groups(scans)
	}

	// These aren't wrapped, so that their paths can be copied.
	for i, problem := range historyProblems(scans, incomplete) {
		if i == 0 {
			p.WriteString("\n")
		}
		p.WriteString("Warning: " + text.Clean(problem) + "\n")
	}
	if budget > 0 && used > budget {
		p.line(0, "\nWarning: Scan history uses %s, %s over the %s budget. diskmap deletes nothing on its own.",
			atLeast(used, incomplete), atLeast(used-budget, incomplete), text.Size(budget))
		p.line(0, "To see what could go, run: diskmap prune")
	}
}

const sizeIncomplete = "The total size is incomplete: "

// historyProblems says what could not be read. The messages can hold any character.
func historyProblems(scans []history.Scan, incomplete error) []string {
	var problems []string
	for _, s := range scans {
		if s.Err != nil {
			problems = append(problems, s.Err.Error())
		}
		if s.PinErr != nil {
			problems = append(problems, s.PinErr.Error())
		}
	}
	if incomplete != nil {
		problems = append(problems, sizeIncomplete+incomplete.Error())
	}
	return problems
}

// groups prints one table, or one for each destination and set of roots if they differ.
func (p *printer) groups(scans []history.Scan) {
	groups := map[string][]history.Scan{}
	var titles []string
	known := 0
	for _, s := range scans {
		title := "Scanned unknown folders"
		if s.Err == nil {
			title = p.scanned(s)
		}
		if groups[title] == nil {
			titles = append(titles, title)
			if s.Err == nil {
				known++
			}
		}
		groups[title] = append(groups[title], s)
	}
	if known < 2 {
		p.scans(scans)
		return
	}
	for _, title := range titles {
		p.WriteString("\n" + title + "\n")
		p.scans(groups[title])
	}
}

// scanned names the roots of a scan, in the same order for every scan of them, and its destination.
func (p *printer) scanned(s history.Scan) string {
	roots := slices.Sorted(slices.Values(s.Summary.Roots))
	for i, root := range roots {
		roots[i] = text.Clean(text.Short(p.home, root))
	}
	title := "Scanned " + strings.Join(roots, ", ")
	if s.Summary.Destination != "" {
		title += " as destination " + text.Clean(s.Summary.Destination)
	}
	return title
}

// scans prints a table of scans that have the same roots, apart from those that can't be read.
func (p *printer) scans(scans []history.Scan) {
	w := tabwriter.NewWriter(p, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "  Ended\tFiles\tUsed\tChange\tIndex\tName")
	for i, s := range scans {
		ended, files, used, change := "-", "-", "-", ""
		var tags []string
		if s.Current {
			tags = append(tags, "current")
		}
		if s.Summary.Destination != "" {
			tags = append(tags, "destination "+text.Clean(s.Summary.Destination))
		}
		if s.Pinned {
			tags = append(tags, "pinned")
		}
		size := text.Size(s.Size)
		if s.Pruned {
			tags, size = append(tags, "summary only"), "pruned"
		}
		if s.Err != nil {
			tags = append(tags, "can't be read")
		} else {
			files, used = humanize.Comma(s.Summary.Files), text.Size(s.Summary.Allocated)
			if end := s.Summary.FinishedAt; !end.IsZero() {
				ended = end.Format("2006-01-02 15:04")
			}
			older := scans[i+1:]
			if j := slices.IndexFunc(older, func(o history.Scan) bool { return o.Err == nil }); j >= 0 {
				change = text.Change(s.Summary.Allocated - older[j].Summary.Allocated)
			}
		}
		name := text.Clean(filepath.Base(s.Path))
		if len(tags) > 0 {
			name += "  " + strings.Join(tags, ", ")
		}
		_, _ = fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\n", ended, files, used, change, size, name)
	}
	_ = w.Flush() // a strings.Builder takes everything
}
