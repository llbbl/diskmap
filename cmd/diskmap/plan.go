package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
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
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() > 1 {
		return usageError{errors.New("usage: " + usagePlan)}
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
	path, err := resolveIndex(cfg, flags.Args())
	if err != nil {
		return err
	}
	made, err := plan.Wait(ctx, func() (*plan.Plan, error) {
		made, err := plan.Make(ctx, plan.Request{Index: path, Home: home, Config: cfg, LastUsed: lastUsed, Volume: volume})
		if err != nil {
			return nil, err
		}
		return apply.Unrecorded(ctx, made, cfg), nil
	})
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("plan stopped, and nothing was written: %w", ctx.Err())
	case errors.Is(err, index.ErrUnclassified):
		return fmt.Errorf("%w. To classify it, run: %s", err, text.Clean(classify.Command(path)))
	case err != nil:
		return err
	}
	// Text comes before the save, because it is still of use if that fails.
	if !*asJSON {
		p := printer{home: home, all: *all}
		p.plan(made)
		if _, err := io.WriteString(out, p.String()); err != nil {
			return err
		}
	}
	saved := ""
	if *save {
		if saved, err = made.Save(ctx, cfg.DataDir); err != nil {
			err = errors.New(plan.NotSaved + text.Clean(err.Error()))
			if ctx.Err() != nil {
				err = stoppedError{err}
			}
			return err
		}
	}
	if *asJSON {
		return writeJSON(out, planJSON(made, *all, saved))
	}
	if *save {
		_, err = io.WriteString(out, plan.Saved+text.Clean(saved)+"\n")
	}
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
		p.line(0, "\n%s", plan.Nothing)
	}
	for _, d := range made.Targets() {
		p.destination(made, d)
	}

	if title := made.SeenTitle(); title != "" {
		p.line(0, "\n%s", title)
		p.line(2, "%s", made.SeenNote())
	}
	for _, e := range made.Seen {
		p.WriteString("  " + text.Clean(e.Line(p.home)) + "\n")
		at := e.SeenAt()
		p.WriteString("              " + text.Clean(at[0]) + "\n") // unwrapped, so that a path stays whole
		for _, line := range at[1:] {
			p.line(14, "%s", text.Clean(line))
		}
	}
	if made.RecordNote != "" {
		p.line(0, "\n%s", text.Clean(made.RecordNote))
	}
	if title := made.UndecidedTitle(); title != "" {
		p.line(0, "\n%s", title)
	}
	for i, c := range made.Undecided {
		if i == topRows && !p.all {
			p.line(2, "and %d more, shown with --all", len(made.Undecided)-i)
			break
		}
		p.WriteString("  " + text.Clean(c.Line(p.home)) + "\n")
		p.line(14, "%s", text.Clean(c.Reason()))
	}
	if note := made.UnjudgedNote(); note != "" {
		p.line(0, "\n%s", note)
	}
	p.WriteString("\n")
	for _, line := range append(made.Total(), plan.Note) {
		p.line(0, "%s", line)
	}
}

func (p *printer) destination(made *plan.Plan, d *plan.Destination) {
	p.WriteString("\n" + text.Clean(made.Title(d)) + "\n")
	p.line(2, "%s", text.Clean(d.Status()))
	p.line(2, "%s", made.Frees(d))
	for _, e := range made.To(d) {
		p.WriteString("  " + text.Clean(e.Line(p.home)) + "\n")
		p.WriteString("              " + text.Clean(e.Target()) + "\n")
		for _, line := range e.Evidence() {
			p.line(14, "%s", text.Clean(line))
		}
	}
}
