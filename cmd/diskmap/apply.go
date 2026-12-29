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
	if path == "" || approve != nil && remove != nil {
		return errors.New("usage: " + usageApply)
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
	command := "  diskmap apply '" + strings.ReplaceAll(text.Clean(path), "'", `'\''`) + "' "
	p := printer{home: req.Home}
	p.lines(checked.Earlier(req.Home))
	if err != nil {
		err = apply.Explain(ctx, "the check was stopped, and nothing was copied", err)
	} else {
		lines, code := checked.Approval(req.File)
		if code != "" && checked.Plan != nil {
			p.plan(checked.Plan)
		}
		p.withCode(lines, code, "To copy the entries and keep the originals, run:", command+"--approve ")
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
		var start printer
		if c.removing {
			c.clear() // the entry before can have ended without Removed
			start.lines(p.Comparing(c.home))
		} else {
			start.lines(p.Copying(c.home))
		}
		_, _ = io.WriteString(c.out, start.String())
	case apply.Copied:
		c.clear()
		_, _ = fmt.Fprintf(c.out, "  Copied and checked %s in %s\n", size, time.Since(c.since).Round(time.Second))
	case apply.Removed:
		c.clear()
		_, _ = fmt.Fprintf(c.out, "  Removed in %s\n", time.Since(c.since).Round(time.Second))
	default:
		if !c.live || time.Since(c.last) < 100*time.Millisecond {
			return
		}
		c.last = time.Now()
		_, _ = io.WriteString(c.out, "\r\x1b[K  "+p.Read())
	}
}

func (c *copying) clear() {
	if c.live {
		_, _ = io.WriteString(c.out, "\r\x1b[K")
	}
}
