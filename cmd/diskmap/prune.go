package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
)

// pruneHistory lists the indexes that are over the budget, or if the code for that list is given, deletes them.
func pruneHistory(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("prune", usagePrune)
	var code *string // an empty code is wrong, not missing
	flags.Func("remove", "delete the listed indexes, if `code` is the one that was printed with the list", func(s string) error {
		code = &s
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: " + usagePrune)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	budget := int64(cfg.History.Budget)
	var p printer
	var found history.Pruning
	if code == nil {
		if found, err = history.Preview(cfg.DataDir, budget); err == nil {
			p.preview(cfg, found)
		}
	} else {
		var deleted int
		found, deleted, err = history.Prune(ctx, cfg.DataDir, budget, *code)
		if errors.Is(err, history.ErrCode) {
			p.preview(cfg, found)
			err = fmt.Errorf("%w. What prune would do now is shown above", err)
		} else {
			p.pruned(cfg.DataDir, found.Delete, deleted)
		}
	}
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("prune stopped: %w", err)
	}
	if err != nil {
		err = errors.New(text.Clean(err.Error()))
	}
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

func (p *printer) preview(cfg *config.Config, found history.Pruning) {
	budget := int64(cfg.History.Budget)
	if budget <= 0 {
		p.line(0, "No budget is set in [history], so there is nothing to prune.")
		return
	}
	used := atLeast(found.Used, found.Incomplete)
	over := found.Used - budget
	if over <= 0 {
		p.line(0, "Scan history uses %s, within the %s budget. Nothing to prune.", used, text.Size(budget))
	} else {
		p.line(0, "Scan history uses %s, %s over the %s budget.", used, atLeast(over, found.Incomplete), text.Size(budget))
	}
	if found.Incomplete != nil {
		p.WriteString("Warning: The total size is incomplete: " + text.Clean(found.Incomplete.Error()) + "\n")
	}
	if len(found.Delete) > 0 {
		p.deletions(cfg.DataDir, found)
	}
	const kept = "is current, pinned, renamed, among the newest two of its folders, or can't be read."
	switch rest := over - found.Size; {
	case rest <= 0:
	case rest <= found.Leftovers && len(found.Delete) == 0:
		p.line(0, "The scans fit the budget without the leftovers of unfinished ones. Nothing to prune.")
	case rest <= found.Leftovers:
		p.line(0, "The other scans fit the budget without the leftovers of unfinished ones.")
	case len(found.Delete) == 0:
		p.line(0, "Nothing can be deleted. Every scan %s", kept)
	default:
		p.line(0, "That leaves %s over the budget. Every other scan %s", atLeast(rest, found.Incomplete), kept)
	}
	if found.Leftovers > 0 {
		p.line(0, "Leftovers of unfinished scans use %s. prune leaves them alone. If no scan, import or classification is running, "+
			"you can delete them by hand. In data_dir, their names have \".db.partial\" in them.", text.Size(found.Leftovers))
	}
	if found.Code != "" {
		p.line(0, "This deletes only diskmap's own index files, never scanned files. A summary of each stays in \"%s\".", usageHistory)
		p.line(0, "Nothing was deleted. To delete them, run:")
		p.WriteString("  diskmap prune --remove " + found.Code + "\n")
	}
}

func (p *printer) deletions(dataDir string, found history.Pruning) {
	p.line(0, "Would delete %s, %s:", indexes(len(found.Delete)), text.Size(found.Size))
	plans, err := plan.List(dataDir)
	for _, s := range found.Delete {
		ended := "-"
		if end := s.Summary.FinishedAt; !end.IsZero() {
			ended = end.Format("2006-01-02")
		}
		name := filepath.Base(s.Path)
		_, _ = fmt.Fprintf(p, "  %s  %s  %s\n", text.Clean(name), ended, text.Size(s.Size))
		for _, f := range plans {
			// The path can lead to the same folder in another way, and the time in the name is enough.
			if filepath.Base(f.Index) == name {
				p.line(4, "A saved plan reads this index: %s. It could not copy anything more.", text.Clean(filepath.Base(f.Path)))
			}
		}
	}
	if err != nil {
		p.WriteString("Warning: Saved plans that read these are not listed: " + text.Clean(err.Error()) + "\n")
	}
}

// pruned says what was deleted and what is left after a failure.
func (p *printer) pruned(dataDir string, scans []history.Scan, deleted int) {
	var size int64
	for i, s := range scans {
		name := text.Clean(filepath.Base(s.Path))
		if i >= deleted {
			p.WriteString("Not deleted: " + name + "\n")
			continue
		}
		size += s.Size
		p.WriteString("Deleted " + name + ", " + text.Size(s.Size) + "\n")
	}
	if deleted > 0 {
		used, err := history.Usage(dataDir)
		p.line(0, "Deleted %s, %s. Scan history now uses %s.", indexes(deleted), text.Size(size), atLeast(used, err))
	}
}

// warnOverBudget says after a scan or import that the budget is exceeded.
func warnOverBudget(cfg *config.Config, out io.Writer) {
	budget := int64(cfg.History.Budget)
	// What can't be read makes used a minimum, and that is enough here.
	if used, err := history.Usage(cfg.DataDir); budget > 0 && used > budget {
		_, _ = fmt.Fprintf(out, "Scan history uses %s, over the %s budget. To see what could go, run: diskmap prune\n", atLeast(used, err), text.Size(budget))
	}
}

func atLeast(size int64, incomplete error) string {
	if incomplete != nil {
		return "at least " + text.Size(size)
	}
	return text.Size(size)
}

func indexes(n int) string {
	if n == 1 {
		return "1 index"
	}
	return text.Count(int64(n), "indexe")
}
