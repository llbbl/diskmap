package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

type volumeLookup = func(root string) (mount.Volume, error)

func printPlan(ctx context.Context, args []string, lastUsed report.LastUsed, volume volumeLookup, out io.Writer) error {
	flags := newFlags("plan", usagePlan)
	all := flags.Bool("all", false, "show every folder that is left for you to decide, not only the first ones")
	save := flags.Bool("save", false, "also write the plan to a file in data_dir")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return errors.New("usage: " + usagePlan)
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
	made, err := plan.Make(ctx, plan.Request{Index: path, Home: home, Config: cfg, LastUsed: lastUsed, Volume: volume})
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("plan stopped, and nothing was written: %w", ctx.Err())
	case errors.Is(err, index.ErrUnclassified):
		return fmt.Errorf("%w. To classify it, run: %s", err, text.Clean(classify.Command(path)))
	case err != nil:
		return err
	}
	p := printer{home: home, all: *all}
	p.plan(made)
	if _, err := io.WriteString(out, p.String()); err != nil {
		return err
	}
	if !*save {
		return nil
	}
	saved, err := made.Save(ctx, cfg.DataDir)
	if err != nil {
		return errors.New("the plan was not saved: " + text.Clean(err.Error()))
	}
	_, err = fmt.Fprintf(out, "Saved the plan to %s\n", text.Clean(saved))
	return err
}

func (p *printer) plan(made *plan.Plan) {
	p.WriteString("Index " + text.Clean(made.Index) + "\n")
	p.line(0, "%s", made.About)
	if made.RulesChanged {
		p.line(0, "%s", report.RulesNote)
		p.WriteString("  " + text.Clean(classify.Command(made.Index)) + "\n")
	}
	if len(made.Entries) == 0 {
		p.line(0, "\nCould be moved: nothing")
	}
	for _, d := range made.Destinations {
		p.destination(made, d)
	}

	if len(made.Undecided) > 0 {
		p.line(0, "\nFor you to decide: %s", text.Count(int64(len(made.Undecided)), "folder"))
	}
	for i, c := range made.Undecided {
		if i == topRows && !p.all {
			p.line(2, "and %d more, shown with --all", len(made.Undecided)-i)
			break
		}
		p.planned(c.Row, c.Allocated)
		p.line(14, "Not in the plan: %s.", text.Clean(c.Why))
	}
	if made.Unjudged > 0 {
		p.line(0, "\nUndecided, because contents or usable file times are missing: %s", text.Count(int64(made.Unjudged), "folder"))
	}
	p.line(0, "\nNothing was moved. This is only a preview: diskmap can't apply a plan yet.")
}

func (p *printer) destination(made *plan.Plan, d *plan.Destination) {
	entries := 0
	for _, e := range made.Entries {
		if e.DestinationName == d.Name {
			entries++
		}
	}
	p.WriteString("\n" + text.Clean(fmt.Sprintf("To %s at %s: %s, needs %s", d.Name, d.Root, text.Count(int64(entries), "folder"), text.Size(d.Need))) + "\n")
	switch {
	case d.Problem != "":
		p.line(2, "Warning: %s. Not known: its free space, and whether something is already at a target. This plan can't be saved.", text.Clean(d.Problem))
	case d.Short:
		p.line(2, "Warning: not enough room. It has %s free, and %s must stay free. Destinations of the same total size are counted together. This plan can't be saved.", text.Size(d.Free), text.Size(plan.Margin))
	default:
		p.line(2, "It has %s free now.", text.Size(d.Free))
	}
	for _, e := range made.Entries {
		if e.DestinationName != d.Name {
			continue
		}
		p.planned(report.Row{Section: report.Unused, Path: e.Source, FilesOnly: e.Kind == plan.Files, IdleDays: e.IdleDays}, max(e.Logical, e.Allocated))
		p.WriteString("              to " + text.Clean(e.Destination) + "\n")
		p.line(14, "%s, %s allocated. %s", text.Count(e.Files, "file"), text.Size(e.Allocated), text.Clean(e.Reason))
		for _, w := range e.Warnings {
			p.line(14, "Warning: %s.", text.Clean(w))
		}
	}
}

func (p *printer) planned(row report.Row, size int64) {
	_, _ = fmt.Fprintf(p, "  %10s  %s  %s\n", text.Size(size), row.Age(), text.Clean(row.Place(p.home)))
}
