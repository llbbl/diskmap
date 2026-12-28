package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

// Earlier runs can have removed originals, and so can anyone else, so this is only about the run that prints it.
const originalsUntouched = "This run didn't change or delete any original."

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
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	file, err := plan.Read(ctx, path)
	if err != nil {
		return applyError(ctx, "the check was stopped, and nothing was copied or removed", err)
	}
	req := apply.Request{File: file, Home: home, LastUsed: lastUsed, Volume: volume}
	if approve != nil {
		return copyPlan(ctx, req, *approve, out)
	}
	if remove != nil {
		return removeOriginals(ctx, req, *remove, out)
	}

	checked, err := apply.Check(ctx, req)
	command := "  diskmap apply '" + strings.ReplaceAll(text.Clean(path), "'", `'\''`) + "' "
	p := printer{home: home}
	p.warnings(checked.Notes)
	p.earlier("Interrupted. A run finishes these, or cleans up if the originals pass its check", checked.Interrupted, nil)
	switch {
	case err != nil:
		err = applyError(ctx, "the check was stopped, and nothing was copied", err)
	case len(checked.Before) == len(file.Entries()):
		p.line(0, "Everything in this plan was copied before.\n%s", originalsUntouched)
	default:
		if checked.Plan != nil {
			p.plan(checked.Plan)
			p.line(0, "\nThe plan still holds. Approval code: %s", file.Code)
		} else {
			p.line(0, "Approval code: %s", file.Code)
		}
		p.line(0, "The code changes when the file changes. To copy the entries and keep the originals, run:")
		p.WriteString(command + "--approve " + file.Code + "\n")
	}
	p.removable(checked, volume, command)
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

// removable lists what the removal code covers, which doesn't depend on how the rest of the check went.
func (p *printer) removable(checked apply.Checked, volume volumeLookup, command string) {
	if len(checked.Removable) == 0 {
		return
	}
	if p.Len() > 0 && !strings.HasSuffix(p.String(), "\n\n") {
		p.WriteString("\n")
	}
	volumes := map[string]mount.Volume{} // by root, because a drive that is gone can take long to answer
	away := func(m moves.Move) bool {
		if m.State == moves.Done {
			return false
		}
		v, known := volumes[m.Root]
		if !known {
			if found, err := volume(m.Root); err == nil {
				v = found
			}
			volumes[m.Root] = v
		}
		return !v.Mounted || v.UUID != m.VolumeUUID
	}
	list := slices.Clone(checked.Removable)
	slices.Reverse(list) // the oldest first, as in the output of a run
	p.copied("Recorded as copied. A removal deletes the originals that still match their copy", list, away)
	if checked.RemovalCode == "" {
		return
	}
	p.line(0, "For each entry, a removal reads all of the copy again first, and each original right before it deletes it. "+
		"That takes about as long as the copy did. What doesn't match stays.")
	p.line(0, "After removal the archive has the only copy. Local Time Machine snapshots can hold the space for about a day.")
	p.line(0, "\nRemoval code: %s", checked.RemovalCode)
	p.line(0, "The code changes when another entry is copied. To delete the originals, run:")
	p.WriteString(command + "--remove " + checked.RemovalCode + "\n")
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

// copied lists moves by what became of their originals. title is for those that no removal has touched.
func (p *printer) copied(title string, list []moves.Move, away func(moves.Move) bool) {
	in := func(state moves.State) []moves.Move {
		return slices.DeleteFunc(slices.Clone(list), func(m moves.Move) bool { return m.State != state })
	}
	p.earlier(title, in(moves.Verified), away)
	p.earlier("Removal of the originals was interrupted", in(moves.Removing), away)
	p.earlier("Originals removed before", in(moves.Done), away)
}

// earlier lists moves. away is nil, or says whether to note that the drive with the copy isn't there.
func (p *printer) earlier(title string, list []moves.Move, away func(moves.Move) bool) {
	if len(list) == 0 {
		return
	}
	p.line(0, "%s:", title)
	for _, m := range list {
		p.move(m)
		if away != nil && away(m) {
			p.line(14, "The drive with this copy isn't at its recorded place now. Without it, a removal leaves this entry as it is.")
		}
	}
	p.WriteString("\n")
}

func (p *printer) move(m moves.Move) {
	source := plan.Entry{Source: m.Source, Kind: m.Kind}.Place(p.home)
	_, _ = fmt.Fprintf(p, "  %10s  %s\n              to %s\n", text.Size(m.Bytes), text.Clean(source), text.Clean(m.Destination))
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

	p.copied("Copied before with this file", res.Before, nil)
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

// removeOriginals fails if any entry isn't finished, also if a part of it was removed.
func removeOriginals(ctx context.Context, req apply.Request, code string, out io.Writer) error {
	file, _ := out.(*os.File)
	shown := copying{out: out, home: req.Home, live: file != nil && term.IsTerminal(file.Fd()), removing: true}
	req.Progress = shown.progress
	res, err := apply.Remove(ctx, req, code)
	shown.clear()
	if err != nil && len(res.Before)+len(res.Gone)+len(res.Left) == 0 {
		return fmt.Errorf("nothing was removed: %w", applyError(ctx, "stopped", err))
	}
	switch left := len(res.Left); {
	case left > 0 && ctx.Err() != nil:
		err = fmt.Errorf("stopped before the removal was finished: %w", ctx.Err())
	case left > 0: // the output has each reason
		err = fmt.Errorf("the removal isn't finished for %s", text.Count(int64(left), "folder"))
	case err != nil:
		err = applyError(ctx, "stopped", err)
	}
	p := printer{home: req.Home}
	p.removal(res)
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

func (p *printer) removal(res apply.Removal) {
	p.earlier("Originals removed before", res.Before, nil)
	var files, bytes int64
	list := func(title string, all []apply.Originals, left bool) {
		if len(all) == 0 {
			return
		}
		p.line(0, "%s:", title)
		for _, o := range all {
			files, bytes = files+int64(o.Removed.Files), bytes+o.Removed.Bytes
			p.originals(o, left)
		}
		p.WriteString("\n")
	}
	list("Originals removed", res.Gone, false)
	list("Not finished", res.Left, true)
	if files == 0 {
		p.line(0, "This run removed no file.")
	} else {
		p.line(0, "This run removed %s with %s.", text.Count(files, "file"), text.Size(bytes))
	}
}

// originals says what a run did with the originals of one move, and if some are left, why and what to do.
func (p *printer) originals(o apply.Originals, left bool) {
	p.move(o.Move)
	did := "This run removed no file of it."
	if o.Removed.Files > 0 {
		did = fmt.Sprintf("Removed %s with %s.", text.Count(int64(o.Removed.Files), "file"), text.Size(o.Removed.Bytes))
	}
	if o.Removed.Missing > 0 {
		did += fmt.Sprintf(" Already gone before: %s.", text.Count(int64(o.Removed.Missing), "file"))
	}
	p.line(14, "%s", did)
	const indent = "              "
	stuck := errors.Is(o.Err, apply.ErrNoneThere)
	if !left || stuck || o.Removed.Files > 0 { // or else all of it stays
		for _, path := range slices.Sorted(slices.Values(o.Removed.Stayed)) {
			why := "it isn't empty"
			if filepath.Base(path) == ".DS_Store" {
				why = "Finder probably changed it or its copy"
			}
			p.WriteString(indent + "Stays, because " + why + ": " + text.Clean(text.Short(p.home, filepath.Join(o.Move.Source, path))) + "\n")
		}
	}
	if o.Err != nil {
		p.WriteString(indent + "Reason: " + text.Clean(o.Err.Error()) + "\n") // not wrapped, so that its paths can be copied
	} else if left {
		p.line(14, "Reason: the run stopped before it.")
	}
	switch {
	case stuck:
		p.line(14, "If its originals are on a drive that isn't connected, connect it and run the same command again. If not, nothing is "+
			"left to remove there, and no rerun can finish this entry. Nothing is lost as long as the copy is intact: all of it was "+
			"read and compared before the first original was removed.")
	case left && o.Begun:
		p.line(14, "The removal of this entry has begun. Once the reason is dealt with, run the same command again. It goes on with what "+
			"is left, if anything.")
	}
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
		format := "Copying %s, %s\n  %s\n"
		if c.removing {
			c.clear() // the entry before can have ended without Removed
			format = "Comparing the originals and the copy of %s, %s\n  copied %s\n"
		}
		_, _ = fmt.Fprintf(c.out, format, text.Clean(p.Entry.Place(c.home)), size, text.Clean(p.Entry.Target()))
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
		done := "copied"
		switch p.Phase {
		case apply.Reading:
			done = "read back"
		case apply.Removing:
			done = "read again while removing"
		}
		_, _ = fmt.Fprintf(c.out, "\r\x1b[K  %s of %s %s", text.Size(p.Bytes), size, done)
	}
}

func (c *copying) clear() {
	if c.live {
		_, _ = io.WriteString(c.out, "\r\x1b[K")
	}
}
