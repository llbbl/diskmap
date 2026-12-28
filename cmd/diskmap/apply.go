package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

// The originals can be gone without diskmap, so this only says what it did.
const originalsUntouched = "diskmap didn't change or delete any original."

// applyPlan checks a saved plan, and copies what is in it if the code for that is given.
func applyPlan(ctx context.Context, args []string, lastUsed report.LastUsed, volume volumeLookup, out io.Writer) error {
	flags := newFlags("apply", usageApply)
	var code *string // an empty one is wrong, not missing
	flags.Func("approve", "copy the entries, if `code` is the one that the check printed", func(s string) error {
		code = &s
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	path := flags.Arg(0)
	if flags.NArg() > 1 { // package flag stops at the plan
		if err := flags.Parse(flags.Args()[1:]); err != nil {
			return err
		}
		if flags.NArg() > 0 {
			path = ""
		}
	}
	if path == "" {
		return errors.New("usage: " + usageApply)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	file, err := plan.Read(ctx, path)
	if err != nil {
		return applyError(ctx, "the check was stopped, and nothing was copied", err)
	}
	req := apply.Request{File: file, Home: home, LastUsed: lastUsed, Volume: volume}
	if code != nil {
		return copyPlan(ctx, req, *code, out)
	}

	checked, err := apply.Check(ctx, req)
	p := printer{home: home}
	p.warnings(checked.Notes)
	p.earlier("Copied before with this file", checked.Before)
	p.earlier("Interrupted. A run finishes these, or cleans up if the originals pass its check", checked.Interrupted)
	if err != nil {
		_, failed := io.WriteString(out, p.String())
		return errors.Join(applyError(ctx, "the check was stopped, and nothing was copied", err), failed)
	}
	if len(checked.Before) == len(file.Entries()) {
		p.line(0, "Everything in this plan was copied before.\n%s", originalsUntouched)
		_, err = io.WriteString(out, p.String())
		return err
	}
	if checked.Plan != nil {
		p.plan(checked.Plan)
		p.line(0, "\nThe plan still holds. Approval code: %s", file.Code)
	} else {
		p.line(0, "Approval code: %s", file.Code)
	}
	p.line(0, "The code changes when the file changes. To copy the entries and keep the originals, run:")
	p.WriteString("  diskmap apply '" + strings.ReplaceAll(text.Clean(path), "'", `'\''`) + "' --approve " + file.Code + "\n")
	_, err = io.WriteString(out, p.String())
	return err
}

// applyError says why a check or a run ended early. The error can hold names from the disk.
func applyError(ctx context.Context, stopped string, err error) error {
	var refused plan.Refused
	switch {
	case errors.As(err, &refused):
		var why strings.Builder
		for _, reason := range refused {
			why.WriteString("\n  " + text.Clean(reason))
		}
		return errors.New("the plan no longer holds:" + why.String())
	case ctx.Err() != nil && err.Error() == ctx.Err().Error():
		return fmt.Errorf("%s: %w", stopped, ctx.Err())
	case ctx.Err() != nil:
		return errors.New(stopped + ": " + text.Clean(err.Error()))
	}
	return errors.New(text.Clean(err.Error()))
}

func (p *printer) warnings(notes []string) {
	for _, note := range notes {
		p.WriteString("Warning: " + text.Clean(note) + "\n") // not wrapped, so that its paths can be copied
	}
}

func (p *printer) earlier(title string, list []moves.Move) {
	if len(list) == 0 {
		return
	}
	p.line(0, "%s:", title)
	for _, m := range list {
		source := plan.Entry{Source: m.Source, Kind: m.Kind}.Place(p.home)
		_, _ = fmt.Fprintf(p, "  %10s  %s\n              to %s\n", text.Size(m.Bytes), text.Clean(source), text.Clean(m.Destination))
	}
	p.WriteString("\n")
}

func copyPlan(ctx context.Context, req apply.Request, code string, out io.Writer) error {
	file, _ := out.(*os.File)
	shown := copying{out: out, home: req.Home, live: file != nil && term.IsTerminal(file.Fd())}
	req.Progress = shown.progress
	res, err := apply.Run(ctx, req, code)
	shown.clear()
	p := printer{home: req.Home}
	p.warnings(res.Notes)
	if err != nil && len(res.Before)+len(res.Copied)+len(res.Left) == 0 {
		_, failed := io.WriteString(out, p.String())
		return errors.Join(fmt.Errorf("nothing was copied: %w", applyError(ctx, "stopped", err)), failed)
	}

	p.earlier("Copied before with this file", res.Before)
	var size int64
	for _, e := range res.Copied {
		size += e.Logical
	}
	if len(res.Copied) > 0 {
		p.line(0, "Copied and checked %s with %s.", text.Count(int64(len(res.Copied)), "folder"), text.Size(size))
	} else if err != nil {
		p.line(0, "Nothing was copied.")
	} else {
		p.line(0, "Everything in this plan was copied before.")
	}
	if len(res.Left) > 0 {
		p.line(0, "Not copied:")
		for _, e := range res.Left {
			p.WriteString("  " + text.Clean(e.Place(p.home)) + "\n")
		}
	}
	p.line(0, "%s", originalsUntouched)
	if err != nil {
		err = applyError(ctx, "stopped before everything was copied", err)
	}
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

// copying prints a line when an entry starts and one when it is done. If live is set, a line in between
// shows the bytes and is written over again and again.
type copying struct {
	out   io.Writer
	home  string
	live  bool
	since time.Time // of the entry
	last  time.Time // when the live line changed
}

func (c *copying) progress(p apply.Progress) {
	size := text.Size(p.Entry.Logical)
	switch p.Phase {
	case apply.Started:
		c.since = time.Now()
		_, _ = fmt.Fprintf(c.out, "Copying %s, %s\n  %s\n", text.Clean(p.Entry.Place(c.home)), size, text.Clean(p.Entry.Target()))
	case apply.Copied:
		c.clear()
		_, _ = fmt.Fprintf(c.out, "  Copied and checked %s in %s\n", size, time.Since(c.since).Round(time.Second))
	default:
		if !c.live || time.Since(c.last) < 100*time.Millisecond {
			return
		}
		c.last = time.Now()
		done := "copied"
		if p.Phase == apply.Reading {
			done = "read back"
		}
		_, _ = fmt.Fprintf(c.out, "\r\x1b[K  %s of %s %s", text.Size(p.Bytes), size, done)
	}
}

func (c *copying) clear() {
	if c.live {
		_, _ = io.WriteString(c.out, "\r\x1b[K")
	}
}
