package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/text"
)

// auditMoves returns an error if the audit found anything wrong, so that the exit code shows it.
func auditMoves(ctx context.Context, args []string, volume volumeLookup, out io.Writer) error {
	flags := newFlags("audit", usageAudit)
	full := flags.Bool("full", false, "also read every copied file and compare its contents")
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() > 1 {
		return usageError{errors.New("usage: " + usageAudit)}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	res, err := apply.Audit(ctx, apply.AuditRequest{DataDir: cfg.DataDir, Config: cfg.Path, Volume: volume, Move: flags.Arg(0), Full: *full})
	wrong := len(res.Notes) > 0 || slices.ContainsFunc(res.Away, func(a apply.Away) bool { return a.Left }) ||
		slices.ContainsFunc(res.Moves, apply.Audited.Wrong)
	stopped := err != nil
	if stopped {
		how := "the audit was stopped"
		if !*asJSON { // which has no result then
			how += ", and only the moves listed here were checked"
		}
		err = apply.Explain(ctx, how, err)
	} else if wrong {
		err = errors.New("the audit found problems")
	}
	if *asJSON {
		result := auditJSON(res, *full)
		if stopped {
			result.Status, result.Error, result.Data = statusError, errorJSON(err), nil
		} else if wrong {
			result.Status = statusProblems
		}
		if err = errors.Join(err, writeJSON(out, result)); err != nil {
			return shownError{err}
		}
		return nil
	}
	p := printer{home: home}
	p.lines(apply.Warnings(res.Notes))
	for _, a := range res.Away {
		p.away(a)
	}
	for _, a := range res.Moves {
		if notable(a) {
			p.audited(a, *full)
		}
	}
	switch {
	case stopped:
	case len(res.Moves) == 0:
		p.noMoves(res.Notes)
	default:
		p.line(0, "This audit changed nothing.")
	}
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

// notable says whether a is worth listing. The rest was only counted, because its drive isn't there.
func notable(a apply.Audited) bool { return !a.Away || a.Wrong() || len(a.Altered) > 0 }

func driveAway(root string, left bool) string {
	if left {
		return "The drive for " + root + " left during the audit, or another one came there."
	}
	return "The drive for " + root + " isn't connected, or another one is there."
}

func (p *printer) away(a apply.Away) {
	unchecked := "Not checked"
	if a.Left {
		unchecked = "Not fully checked"
	}
	p.WriteString(driveAway(text.Clean(a.Root), a.Left) + "\n")
	p.WriteString("  Reason: " + text.Clean(a.Err.Error()) + "\n")
	if a.Moves > 0 {
		p.line(2, "%s: %s with %s.", unchecked, text.Count(int64(a.Moves), "move"), text.Count(a.Files, "file"))
	}
	if a.Alone > 0 {
		p.line(2, "Originals of %s are not at their source as they were copied, so the only copy may be the one on this drive.", text.Count(int64(a.Alone), "move"))
	}
	p.WriteString("\n")
}

func (p *printer) audited(a apply.Audited, full bool) {
	const indent = 14
	m := a.Move
	p.lines(apply.MoveLines(p.home, m))
	whole := func(line string) { p.lines([]apply.Line{{Indent: indent, Text: text.Clean(line), Whole: true}}) }
	whole("move " + m.ID + ", " + m.State.String())

	if m.State == moves.Copying || a.Staging != "" {
		p.line(indent, "%s", copyInterrupted(m))
	}
	if a.Staging != "" {
		whole("Leftover: " + a.Staging)
		if len(a.Missing) > 0 {
			p.line(indent, "What is missing below can still be in there, so keep it.")
		}
	}
	if m.Returning() || a.BackStaging != "" {
		p.line(indent, "%s", backInterrupted(a))
	}
	if a.BackStaging != "" {
		whole("Leftover: " + a.BackStaging)
	}
	switch {
	case m.State == moves.Returned:
		p.line(indent, "Copied back to the original place, where diskmap doesn't look at the files now. A difference in the archived copy is only a warning.")
	case m.State == moves.Removing && m.Returning():
		p.line(indent, removalBeforeBack)
	case m.State == moves.Removing:
		p.line(indent, removalInterrupted)
	case m.State == moves.Verified && a.Staging == "" && !m.Returning():
		p.line(indent, "diskmap hasn't removed the originals yet.")
	case m.State == moves.Failed && m.Adopted:
		p.line(indent, "This is no longer recorded as a copy. diskmap changed nothing there.")
	case m.State == moves.Failed:
		p.line(indent, "The copy was given up, so none of it is expected there.")
	}
	switch {
	case m.State == moves.Done:
		if a.Kept > 0 {
			whole(stillThere(a))
		}
	case len(a.Gone) > 0:
		p.line(indent, "%s", notFound(a))
	}

	switch {
	case a.NoList != nil:
		whole("Nothing can be compared: " + a.NoList.Error())
	case a.Away || m.State == moves.Failed:
	case full:
		if a.Intact > 0 {
			p.line(indent, "Contents match for %s.", text.Count(a.Intact, "file"))
		}
	default:
		p.line(indent, "%s there with the recorded size and time. Contents were not read; use --full.", are(a.Intact, "file"))
	}
	if a.Unproven {
		p.line(indent, driveUnproven)
	}
	for _, l := range auditLists(a) {
		for _, r := range l.rows {
			line := l.title
			if r.change != "" {
				line += " (" + changeText[r.change] + ")"
			}
			line += ": " + r.path
			if r.err != nil {
				line += ": " + r.err.Error()
			}
			whole(line)
		}
		if l.count > topRows {
			p.line(indent, "and %d more", l.count-topRows)
		}
		if l.kind == findNeither && l.count > 0 && !full {
			p.line(indent, "With --full, contents are compared. Without it, a copy that only has another time is listed here too.")
		}
	}
	p.WriteString("\n")
}

const (
	removalInterrupted = "Removal of the originals was interrupted, unless it is still running. Some may be gone; keep both places. " +
		"Run diskmap apply on its plan; it prints the command that goes on with the removal."
	removalBeforeBack = "Removal of the originals was interrupted before the copy back began, and it can't go on now. Some originals may be gone; keep both places."
	driveUnproven     = "The drive has no UUID, and nothing on it shows that it is the recorded one. So diskmap can't tell whether this is the same " +
		"drive, and what is missing may not be lost."
)

func backInterrupted(a apply.Audited) string {
	const interrupted = "Copy back interrupted, unless it is still running. Files can already be at the original place"
	finish := " To see how to finish it, run: diskmap back " + a.Move.ID
	switch {
	case a.Move.State == moves.Returned:
		return "The copy back is finished, but its staging folder is still there."
	case a.BackStaging != "":
		return interrupted + " or in its staging folder, so keep both and the archived copy." + finish
	}
	return interrupted + ", so keep them and the archived copy." + finish
}

func copyInterrupted(m moves.Move) string {
	if m.State == moves.Returned || m.Returning() {
		return "The copy to the archive left its staging folder there. diskmap apply doesn't clean it up after a copy back began."
	}
	if m.Adopted {
		return "Recording interrupted (state " + m.State.String() + "), unless it is still running. diskmap wrote nothing to the destination. " +
			"Run diskmap apply on its plan; it reads and compares both sides again."
	}
	return "Copy interrupted (state " + m.State.String() + "), unless it is still running. Run diskmap apply on its plan; it finishes or cleans up."
}

func are(n int64, noun string) string {
	if n == 1 {
		return text.Count(n, noun) + " is"
	}
	return text.Count(n, noun) + " are"
}

func stillThere(a apply.Audited) string {
	return "Recorded as removed, but " + are(int64(a.Kept), "original") + " still at " + a.Move.Source
}

// originals counts the original files and links, without those of Finder.
func originals(a apply.Audited) int { return a.Kept + len(a.Gone) + len(a.Altered) + len(a.Unseen) }

func notFound(a apply.Audited) string {
	line := fmt.Sprintf("Originals gone: %d of %d.", len(a.Gone), originals(a))
	if len(a.Gone) == originals(a) {
		line = "None of the originals is at its source now. They can be gone, behind a link, or on a drive that isn't connected."
	}
	if a.Away {
		line += " Their copies were not checked, so keep that drive."
	}
	return line
}

// auditList is one kind of finding, with the first topRows of the paths that it is about.
type auditList struct {
	kind, level, title string
	count              int
	rows               []auditRow
}

type auditRow struct {
	path   string
	change string // a key of changeText, or empty
	err    error
}

var changeText = map[string]string{
	changedContents: "same size, other content",
	changedOther:    "other size, time or kind, or its folder was replaced",
}

// failLevel is the level of what is wrong with a copy. Once it was copied back, it isn't the only one anymore.
func failLevel(m moves.Move) string {
	if m.State == moves.Returned {
		return levelWarn
	}
	return levelFail
}

func auditLists(a apply.Audited) []auditList {
	list := func(kind, level, title, dir string, paths []string) auditList {
		l := auditList{kind: kind, level: level, title: title, count: len(paths)}
		for _, path := range paths[:min(len(paths), topRows)] {
			l.rows = append(l.rows, auditRow{path: filepath.Join(dir, path)})
		}
		return l
	}
	unread := func(kind, title, dir string, all []apply.Unreadable) auditList {
		l := auditList{kind: kind, level: failLevel(a.Move), title: title, count: len(all)}
		for _, u := range all[:min(len(all), topRows)] {
			l.rows = append(l.rows, auditRow{path: filepath.Join(dir, u.Path), err: u.Err})
		}
		return l
	}
	from, to, fail := a.Move.Source, a.Move.Destination, failLevel(a.Move)
	changed := list(findChanged, fail, "Changed", to, a.Changed)
	for i := range changed.rows {
		changed.rows[i].change = changedOther
		if a.Rewritten[a.Changed[i]] {
			changed.rows[i].change = changedContents
		}
	}
	return []auditList{
		list(findNeither, fail, "This move has neither the original nor a copy as recorded", from, a.Lost()),
		list(findMissing, fail, "Missing", to, a.Missing),
		changed,
		list(findTime, levelWarn, "Content matches, time differs", to, a.Retimed),
		list(findLinkTarget, fail, "Link points elsewhere", to, a.Elsewhere),
		unread(findUnreadable, "Can't be read", to, a.Unreadable),
		list(findOriginalChanged, levelWarn, "Original changed or replaced since it was copied", from, a.Altered),
		unread(findOriginalUnreadable, "Original can't be looked at", from, a.Unseen),
	}
}
