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
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

const originalsUntouched = apply.Untouched

// applyPlan checks a saved plan, or if the code for that is given, copies what is in it or removes the originals of
// what was copied.
func applyPlan(ctx context.Context, args []string, lastUsed report.LastUsed, volume volumeLookup, out io.Writer) error {
	flags := newFlags("apply", usageApply)
	var approve, remove *string // an empty code is wrong, not missing
	flags.Func("approve", "copy the entries, if `code` is the approval code that the check printed", func(s string) error {
		approve = &s
		return nil
	})
	flags.Func("remove", "delete the originals of what was copied, if `code` is the removal code that the check printed", func(s string) error {
		remove = &s
		return nil
	})
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	path := flags.Arg(0)
	if flags.NArg() > 1 { // package flag stops at the plan
		if err := flags.Parse(flags.Args()[1:]); err != nil {
			return usageError{err}
		}
		if flags.NArg() > 0 {
			path = ""
		}
	}
	// The arguments count, not the parsed flag: in "--remove --json" the flag would be taken for a code.
	if wantsJSON(args) && (approve != nil || remove != nil) {
		return usageError{errors.New("--json is only for the check, not for --approve or --remove. Nothing was copied or removed")}
	}
	if path == "" || approve != nil && remove != nil {
		return usageError{errors.New("usage: " + usageApply)}
	}
	req, err := apply.NewRequest(ctx, path, lastUsed, volume)
	if err != nil {
		return err
	}
	if approve != nil {
		return copyPlan(ctx, req, *approve, out)
	}
	if remove != nil {
		return removeOriginals(ctx, req, *remove, out)
	}

	checked, err := apply.Check(ctx, req)
	if *asJSON {
		result, err := checkJSON(ctx, req, checked, err)
		if err = errors.Join(err, writeJSON(out, result)); err != nil {
			return shownError{err}
		}
		return nil
	}
	command := "  diskmap apply '" + strings.ReplaceAll(text.Clean(path), "'", `'\''`) + "' "
	p := printer{home: req.Home}
	p.withCode(checked.Earlier(req.Home), checked.FinishCode(), "To finish only what was interrupted, run:", command+"--approve ")
	if err != nil {
		err = apply.Explain(ctx, checkStopped, err)
	} else {
		lines, code := checked.Approval(req.File)
		if code != "" && checked.Plan != nil {
			p.plan(checked.Plan)
		}
		use := "To copy the entries and keep the originals, run:"
		if checked.Plan != nil && len(checked.Plan.Seen) > 0 {
			use = "The originals stay. To " + checked.Work() + ", run:"
		}
		p.withCode(lines, code, use, command+"--approve ")
	}
	if lines := checked.Removals(req.Home, volume); len(lines) > 0 {
		if p.Len() > 0 && !strings.HasSuffix(p.String(), "\n\n") {
			p.WriteString("\n")
		}
		p.withCode(lines, checked.RemovalCode, "To delete the originals, run:", command+"--remove ")
	}
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

func (p *printer) lines(lines []apply.Line) {
	for _, l := range lines {
		if l.Whole {
			p.WriteString(strings.Repeat(" ", l.Indent) + l.Text + "\n")
		} else {
			p.line(l.Indent, "%s", l.Text)
		}
	}
}

// withCode writes lines, and if there is a code, also use after the last one and the command with the code.
func (p *printer) withCode(lines []apply.Line, code, use, command string) {
	if code == "" {
		p.lines(lines)
		return
	}
	lines[len(lines)-1].Text += " " + use
	p.lines(lines)
	p.WriteString(command + code + "\n")
}

func copyPlan(ctx context.Context, req apply.Request, code string, out io.Writer) error {
	file, _ := out.(*os.File)
	shown := copying{out: out, home: req.Home, live: file != nil && term.IsTerminal(file.Fd())}
	req.Progress = shown.progress
	res, err := apply.Run(ctx, req, code)
	shown.clear()
	lines, err := res.Lines(ctx, req.Home, err)
	p := printer{home: req.Home}
	p.lines(lines)
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

func removeOriginals(ctx context.Context, req apply.Request, code string, out io.Writer) error {
	file, _ := out.(*os.File)
	shown := copying{out: out, home: req.Home, live: file != nil && term.IsTerminal(file.Fd()), removing: true}
	req.Progress = shown.progress
	res, err := apply.Remove(ctx, req, code)
	shown.clear()
	lines, err := res.Lines(ctx, req.Home, err)
	p := printer{home: req.Home}
	p.lines(lines)
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

// copying prints a line when an entry starts and one when it is done. If live is set, a line in between
// shows the bytes and is written over again and again.
type copying struct {
	out      io.Writer
	home     string
	live     bool
	removing bool      // the originals, instead of copying them
	since    time.Time // of the entry
	last     time.Time // when the live line changed
}

func (c *copying) progress(p apply.Progress) {
	size := text.Size(p.Entry.Logical)
	switch p.Phase {
	case apply.Started:
		c.since = time.Now()
		c.clear() // the entry before can have ended without Copied or Removed
		var start printer
		if c.removing {
			start.lines(p.Comparing(c.home))
		} else {
			start.lines(p.Copying(c.home))
		}
		_, _ = io.WriteString(c.out, start.String())
	case apply.Copied:
		c.clear()
		done := "Copied and checked"
		if p.Entry.Adopt {
			done = "Compared and recorded"
		}
		_, _ = fmt.Fprintf(c.out, "  %s %s in %s\n", done, size, time.Since(c.since).Round(time.Second))
	case apply.Removed:
		c.clear()
		_, _ = fmt.Fprintf(c.out, "  Removed in %s\n", time.Since(c.since).Round(time.Second))
	default:
		c.show(p.Read)
	}
}

// show replaces the live line, if there is one and it isn't too new.
func (c *copying) show(line func() string) {
	if !c.live || time.Since(c.last) < 100*time.Millisecond {
		return
	}
	c.last = time.Now()
	_, _ = io.WriteString(c.out, "\r\x1b[K  "+line())
}

func (c *copying) clear() {
	if c.live {
		_, _ = io.WriteString(c.out, "\r\x1b[K")
	}
}
