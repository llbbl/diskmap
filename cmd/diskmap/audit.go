package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/text"
)

// auditMoves returns an error if the audit found anything wrong, so that the exit code shows it.
func auditMoves(ctx context.Context, args []string, volume volumeLookup, out io.Writer) error {
	flags := newFlags("audit", usageAudit)
	full := flags.Bool("full", false, "also read every copied file and compare its contents")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return errors.New("usage: " + usageAudit)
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
	p := printer{home: home}
	p.lines(apply.Warnings(res.Notes))
	wrong := len(res.Notes) > 0
	for _, a := range res.Away {
		wrong = wrong || a.Left
		p.away(a)
	}
	for _, a := range res.Moves {
		wrong = wrong || a.Wrong()
		if !a.Away || a.Wrong() || len(a.Altered) > 0 {
			p.audited(a, *full)
		}
	}
	switch {
	case err != nil:
		err = apply.Explain(ctx, "the audit was stopped, and only the moves listed here were checked", err)
	case len(res.Moves) == 0:
		p.noMoves(res.Notes)
	default:
		p.line(0, "This audit changed nothing.")
	}
	if err == nil && wrong {
		err = errors.New("the audit found problems")
	}
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

func (p *printer) away(a apply.Away) {
	what, unchecked := "isn't connected, or another one is there.", "Not checked"
	if a.Left {
		what, unchecked = "left during the audit, or another one came there.", "Not fully checked"
	}
	p.WriteString("The drive for " + text.Clean(a.Root) + " " + what + "\n")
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
		p.line(indent, "Copy interrupted (state %s), unless it is still running. Run diskmap apply on its plan; it finishes or cleans up.", m.State)
	}
	if a.Staging != "" {
		whole("Leftover: " + a.Staging)
		if len(a.Missing) > 0 {
			p.line(indent, "What is missing below can still be in there, so keep it.")
		}
	}
	switch {
	case m.State == moves.Removing:
		p.line(indent, "Removal of the originals was interrupted, unless it is still running. Some may be gone; keep both places. "+
			"Run diskmap apply on its plan; it prints the command that goes on with the removal.")
	case m.State == moves.Verified && a.Staging == "":
		p.line(indent, "diskmap hasn't removed the originals yet.")
	case m.State == moves.Failed:
		p.line(indent, "The copy was given up, so none of it is expected there.")
	}
	are := func(n int64, noun string) string {
		if n == 1 {
			return text.Count(n, noun) + " is"
		}
		return text.Count(n, noun) + " are"
	}
	switch seen := a.Kept + len(a.Altered) + len(a.Unseen); {
	case m.State == moves.Done:
		if a.Kept > 0 {
			whole("Recorded as removed, but " + are(int64(a.Kept), "original") + " still at " + m.Source)
		}
	case len(a.Gone) > 0:
		line := fmt.Sprintf("Originals gone: %d of %d.", len(a.Gone), seen+len(a.Gone))
		if seen == 0 {
			line = "None of the originals is at its source now. They can be gone, behind a link, or on a drive that isn't connected."
		}
		if a.Away {
			line += " Their copies were not checked, so keep that drive."
		}
		p.line(indent, "%s", line)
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
		p.line(indent, "The drive has no UUID, and nothing on it shows that it is the recorded one. So diskmap can't tell whether this is the same "+
			"drive, and what is missing may not be lost.")
	}
	list := func(n int, line func(i int) string) {
		for i := range min(n, topRows) {
			whole(line(i))
		}
		if n > topRows {
			p.line(indent, "and %d more", n-topRows)
		}
	}
	at := func(path string) string { return filepath.Join(m.Destination, path) }
	from := func(path string) string { return filepath.Join(m.Source, path) }
	lost := a.Lost()
	list(len(lost), func(i int) string {
		return "This move has neither the original nor a copy as recorded: " + from(lost[i])
	})
	if len(lost) > 0 && !full {
		p.line(indent, "With --full, contents are compared. Without it, a copy that only has another time is listed here too.")
	}
	list(len(a.Missing), func(i int) string { return "Missing: " + at(a.Missing[i]) })
	list(len(a.Changed), func(i int) string {
		if a.Rewritten[a.Changed[i]] {
			return "Changed (same size, other content): " + at(a.Changed[i])
		}
		return "Changed (other size, time or kind, or its folder was replaced): " + at(a.Changed[i])
	})
	list(len(a.Retimed), func(i int) string { return "Content matches, time differs: " + at(a.Retimed[i]) })
	list(len(a.Elsewhere), func(i int) string { return "Link points elsewhere: " + at(a.Elsewhere[i]) })
	list(len(a.Unreadable), func(i int) string {
		return "Can't be read: " + at(a.Unreadable[i].Path) + ": " + a.Unreadable[i].Err.Error()
	})
	list(len(a.Altered), func(i int) string { return "Original changed or replaced since it was copied: " + from(a.Altered[i]) })
	list(len(a.Unseen), func(i int) string {
		return "Original can't be looked at: " + from(a.Unseen[i].Path) + ": " + a.Unseen[i].Err.Error()
	})
	p.WriteString("\n")
}
