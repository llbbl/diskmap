package apply

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/transfer"
)

// AuditRequest says which moves to audit, and where their record is.
type AuditRequest struct {
	DataDir string
	Config  string                                  // the path of the config file, which has the second record beside it
	Volume  func(root string) (mount.Volume, error) // nil for mount.Lookup
	Move    string                                  // the ID of the only move to audit, empty for all
}

// AuditResult is what an audit found. Its paths, notes and errors can hold text that isn't safe to print yet.
type AuditResult struct {
	Moves []Audited // the newest first
	Away  []Away    // one for each destination root where a recorded drive can't be used
	Notes []string  // what is wrong with the record of moves
}

// Away is a destination root whose recorded drive isn't there, or left during the audit.
type Away struct {
	Root  string
	Err   error
	Moves int   // whose files would have been compared, so 0 if only unfinished copies went there
	Files int64 // regular files of these moves, as the record counts them
}

// Audited is one move and what is at its destination now. Files are only compared for moves that are verified, removing
// or done. Paths are below Move.Destination, or "." for itself.
type Audited struct {
	Move moves.Move
	Away bool // its drive isn't there, so nothing at the destination was looked at
	// Unproven is set if files are missing on a drive without a UUID and nothing shows that it is the recorded one. Then
	// it can be another drive, and nothing may be lost.
	Unproven bool
	// Staging is the staging folder if it is known to be there. With one, a verified move can have files in it that
	// Missing lists, because the run stopped before they got to their place. A file that is in neither looks the same.
	Staging    string
	NoList     error    // why there is no list of files to compare with, if that is known to be so
	Intact     int64    // regular files, as in Move.Files, that have the recorded size and time. Their contents weren't read
	Missing    []string // of any kind, but without the files of Finder, which it removes as it likes
	Changed    []string // another kind, size or time, or below a folder that something else replaced
	Elsewhere  []string // links with another target
	Unreadable []Unreadable
}

// Unreadable is a path that may or may not be there as it was recorded.
type Unreadable struct {
	Path string
	Err  error
}

var errNoList = errors.New("no list of files was recorded, because the copy was never finished")

// Audit compares the recorded moves with what is at their destinations, by everything but the contents. It opens none of
// the files there and changes nothing. If ctx is cancelled, the result only has the moves that were finished before.
func Audit(ctx context.Context, req AuditRequest) (res AuditResult, err error) {
	list, err := moves.Read(req.DataDir, req.Config)
	if err != nil {
		return res, err
	}
	res.Notes = list.Notes
	if req.Move != "" {
		list.Moves = slices.DeleteFunc(list.Moves, func(m moves.Move) bool { return m.ID != req.Move })
		if len(list.Moves) == 0 {
			return res, fmt.Errorf("the record has no move %q", req.Move)
		}
	}
	if req.Volume == nil {
		req.Volume = mount.Lookup
	}
	r := run{Request: Request{Volume: req.Volume}}
	type drive struct {
		*volume
		err error
	}
	drives := map[string]drive{} // by root, because a drive that is gone can take long to answer
	for _, m := range list.Moves {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		d, known := drives[m.Root]
		if !known {
			d.volume, d.err = r.mounted(m.Root)
			drives[m.Root] = d
		}
		a, away := Audited{Move: m}, d.err
		if away == nil && d.uuid != m.VolumeUUID {
			away = fmt.Errorf("another drive is mounted at %q", m.Root)
		}
		if away == nil {
			dev, ino, err := steady(m.Root, func() error { return a.compare(ctx, req) })
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			now := d.volume
			if err == nil && len(a.Missing)+len(a.Changed)+len(a.Elsewhere)+len(a.Unreadable) > 0 {
				now, err = r.mounted(m.Root) // the next drive at a root can have the same device and inode
			}
			if err == nil && (dev != d.dev || ino != d.ino || now.uuid != d.uuid) {
				err = fmt.Errorf("another folder or drive came to %q during the audit", m.Root)
			}
			if err != nil { // everything on a drive that was pulled out seems to be missing
				a, away = Audited{Move: m}, err
				drives[m.Root] = drive{err: err}
			}
		}
		if m.At[moves.Verified] == 0 && a.NoList == nil {
			a.NoList = errNoList
		}
		if away != nil {
			a.Away = true
			res.away(m, away)
		}
		res.Moves = append(res.Moves, a)
	}
	return res, nil
}

func (r *AuditResult) away(m moves.Move, why error) {
	i := slices.IndexFunc(r.Away, func(a Away) bool { return a.Root == m.Root })
	if i < 0 {
		i = len(r.Away)
		r.Away = append(r.Away, Away{Root: m.Root, Err: why})
	}
	if compared(m) {
		r.Away[i].Moves++
		r.Away[i].Files += m.Files
	}
}

// compared says whether the files of m belong at its destination.
func compared(m moves.Move) bool { return m.State == moves.Verified || removing(m) }

// compare fills in what is at the destination. It only returns the error of ctx.
func (a *Audited) compare(ctx context.Context, req AuditRequest) error {
	m := a.Move
	if m.ID == "" || strings.ContainsFunc(m.ID, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) }) {
		a.NoList = fmt.Errorf("the record was changed: %q can't be the ID of a move", m.ID) // its staging folder could be anywhere
		return nil
	}
	p, err := open(m)
	there := none
	if err == nil {
		defer func() { _ = p.root.Close() }() // it was only read
		staging := transfer.Job{ID: m.ID, Root: "."}.Staging()
		if at, err := p.way(staging); err == nil && at == all {
			a.Staging = filepath.Join(m.Root, staging)
		}
		// Up to the target itself, because some names sort before the "." that stands for it in the list.
		there, err = p.way(p.target)
	}
	if !compared(m) {
		return nil
	}
	files, failed := moves.ReadFiles(req.DataDir, req.Config, m)
	if failed != nil {
		a.NoList = failed
		return nil
	}
	same := m.VolumeUUID != "" || a.Staging != ""
	replaced := map[string]bool{} // folders, which come before what is in them
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		path, at, err := filepath.Join(p.target, f.Path), there, err
		if replaced[filepath.Dir(f.Path)] {
			at = some // a link in place of the folder could lead to other files that match
		} else if err == nil && at == all {
			at, err = p.has(path, f)
			if err == nil && at == some && f.Kind == moves.Link {
				if to, err := p.root.Readlink(path); err == nil && to != f.Target {
					a.Elsewhere = append(a.Elsewhere, f.Path)
					continue
				}
			}
		}
		switch {
		case err != nil:
			a.Unreadable = append(a.Unreadable, Unreadable{f.Path, err})
		case at == all:
			if f.Kind == moves.Regular {
				a.Intact++
			}
			same = same || f.Kind != moves.Folder && !finder(f) // any drive can have those two
		case at == some:
			a.Changed = append(a.Changed, f.Path)
			replaced[f.Path] = f.Kind == moves.Folder
		case !finder(f):
			a.Missing = append(a.Missing, f.Path)
		}
	}
	a.Unproven = !same && len(a.Missing) > 0
	return nil
}
