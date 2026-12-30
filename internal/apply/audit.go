package apply

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/transfer"
	"github.com/llbbl/diskmap/internal/walk"
)

// AuditRequest says which moves to audit, and where their record is.
type AuditRequest struct {
	DataDir string
	Config  string                                  // the path of the config file, which has the second record beside it
	Volume  func(root string) (mount.Volume, error) // nil for mount.Lookup
	Move    string                                  // the ID of the only move to audit, empty for all
	Full    bool                                    // also read every file at the destination and compare its contents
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
	Left  bool  // during the audit, so what was found at the destination of one move was dropped
	Moves int   // whose files would have been compared, so 0 if only unfinished copies went there
	Files int64 // regular files of these moves, as the record counts them
	Alone int   // how many of these moves have originals that are gone or altered, so their only copy may be on this drive
}

// Audited is one move and what is at its destination now. Files are only compared for moves that are verified, removing,
// done or returned. Paths are below Move.Destination, or "." for itself.
type Audited struct {
	Move moves.Move
	Away bool // its drive isn't there, so nothing at the destination was looked at
	// Unproven is set if files are missing on a drive without a UUID and nothing shows that it is the recorded one. Then
	// it can be another drive, and nothing may be lost.
	Unproven bool
	// Staging is the staging folder if it is known to be there. With one, a verified move can have files in it that
	// Missing lists, because the run stopped before they got to their place. A file that is in neither looks the same.
	Staging string
	// BackStaging is the staging folder of a copy back, beside the original place, if it is there.
	BackStaging string
	NoList      error    // why there is no list of files to compare with, if that is known to be so
	Intact      int64    // regular files with the recorded size and time, or in a full audit with the recorded contents
	Missing     []string // of any kind, but without the files of Finder, which it removes as it likes
	Changed     []string // another kind, size, time or contents, or below a folder that something else replaced
	// Rewritten has those of Changed that a full audit read: they have the recorded size, but other contents.
	Rewritten  map[string]bool
	Retimed    []string // files and links that only have another time, which a full audit doesn't count as changed
	Elsewhere  []string // links with another target
	Unreadable []Unreadable

	// The rest is about the original files and links, without those of Finder, and with paths below Move.Source. Their
	// contents are never read, and it doesn't matter whether the drive of the copy is there. It is empty for a returned
	// move, because other files are in their place then.
	Kept    int          // still as they were copied
	Gone    []string     // or all of them are on a drive that isn't mounted
	Altered []string     // changed or replaced since they were copied
	Unseen  []Unreadable // may or may not be there
}

// Unreadable is a path that may or may not be there as it was recorded.
type Unreadable struct {
	Path string
	Err  error
}

// Wrong says whether anything is wrong with the move. If its drive isn't there, originals that are gone only count if
// diskmap didn't remove them, or else no finished move would pass without its drive.
func (a Audited) Wrong() bool {
	unusable := a.NoList != nil && !errors.Is(a.NoList, ErrNoList)
	if a.Move.State == moves.Returned { // its files are back, so what is wrong with the archive is only worth a warning
		return unusable
	}
	return a.Move.State == moves.Copying || a.Move.State == moves.Removing || a.Move.Returning() || a.Staging != "" || unusable ||
		len(a.Missing)+len(a.Changed)+len(a.Elsewhere)+len(a.Unreadable)+len(a.Unseen) > 0 ||
		a.Move.State == moves.Done && a.Kept > 0 ||
		a.Move.State == moves.Verified && a.Away && len(a.Gone) > 0
}

// Lost returns the originals that are gone or altered and whose copy at the destination isn't as it was recorded either.
func (a Audited) Lost() []string {
	bad := slices.Concat(a.Missing, a.Changed, a.Elsewhere)
	for _, u := range a.Unreadable {
		bad = append(bad, u.Path)
	}
	slices.Sort(bad)
	return slices.DeleteFunc(slices.Concat(a.Gone, a.Altered), func(path string) bool {
		_, found := slices.BinarySearch(bad, path)
		return !found
	})
}

// ErrNoList is the Audited.NoList of a move that was never verified, which is no problem with the record.
var ErrNoList = errors.New("no list of files was recorded, because the copy was never finished")

// Audit compares the recorded moves with what is at their destinations and sources. It changes nothing, and only opens
// files in a full audit, those at the destinations. If ctx is cancelled, the result only has the moves that were finished before.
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
		a, away, left := Audited{Move: m}, d.err, false
		var files []moves.File
		if compared(m) {
			files, a.NoList = moves.ReadFiles(req.DataDir, req.Config, m)
			if m.State != moves.Returned {
				if err := a.originals(ctx, files); err != nil {
					return res, err
				}
			}
		}
		if m.ReturningAt != 0 {
			staging := backStaging(m)
			if _, err := os.Lstat(staging); err == nil {
				a.BackStaging = staging
			}
		}
		here := a
		if away == nil && d.uuid != m.VolumeUUID {
			away = fmt.Errorf("another drive is mounted at %q", m.Root)
		}
		if away == nil {
			dev, ino, err := steady(m.Root, func() error { return a.compare(ctx, req.Full, files) })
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
				a, away, left = here, err, true
				drives[m.Root] = drive{err: err}
			}
		}
		if m.At[moves.Verified] == 0 && a.NoList == nil {
			a.NoList = ErrNoList
		}
		if away != nil {
			a.Away = true
			res.away(a, away, left)
		}
		res.Moves = append(res.Moves, a)
	}
	return res, nil
}

func (r *AuditResult) away(move Audited, why error, left bool) {
	m := move.Move
	i := slices.IndexFunc(r.Away, func(a Away) bool { return a.Root == m.Root })
	if i < 0 {
		i = len(r.Away)
		r.Away = append(r.Away, Away{Root: m.Root, Err: why})
	}
	if left {
		r.Away[i].Err, r.Away[i].Left = why, true
	}
	if compared(m) {
		r.Away[i].Moves++
		r.Away[i].Files += m.Files
	}
	if len(move.Gone)+len(move.Altered) > 0 {
		r.Away[i].Alone++
	}
}

// backStaging is where a copy back of m is first made.
func backStaging(m moves.Move) string {
	return transfer.Job{ID: m.ID, Root: filepath.Dir(m.Source)}.Staging()
}

// compared says whether the files of m belong at its destination.
func compared(m moves.Move) bool { return m.State == moves.Verified || removing(m) }

// originals fills in what is at the source. It only returns the error of ctx.
func (a *Audited) originals(ctx context.Context, files []moves.File) error {
	for f, err := range transfer.Originals(a.Move.Source, files) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var number unix.Errno
		switch {
		case finder(f):
		case err == nil:
			a.Kept++
		case walk.Gone(err), errors.Is(err, unix.ELOOP): // the last one is for a link in place of a folder
			a.Gone = append(a.Gone, f.Path)
		case errors.As(err, &number):
			a.Unseen = append(a.Unseen, Unreadable{f.Path, err})
		default:
			a.Altered = append(a.Altered, f.Path)
		}
	}
	return nil
}

// compare fills in what is at the destination. It only returns the error of ctx.
func (a *Audited) compare(ctx context.Context, full bool, files []moves.File) error {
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
		if at, err := p.way(staging); !m.Adopted && err == nil && at == all {
			a.Staging = filepath.Join(m.Root, staging)
		}
		// Up to the target itself, because some names sort before the "." that stands for it in the list.
		there, err = p.way(p.target)
	}
	if !compared(m) || a.NoList != nil {
		return nil
	}
	same := m.VolumeUUID != "" || a.Staging != ""
	replaced := map[string]bool{} // folders, which come before what is in them
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		path, at, err := filepath.Join(p.target, f.Path), there, err
		late := false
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
			if full && err == nil && at == some && f.Kind != moves.Folder {
				at, err = p.hasLate(path, f)
				late = at == all
			}
		}
		switch {
		case err != nil:
			a.Unreadable = append(a.Unreadable, Unreadable{f.Path, err})
		case at == all:
			same = same || !late && f.Kind != moves.Folder && !finder(f) // any drive can have those two
			switch {
			case f.Kind != moves.Regular:
				if late {
					a.Retimed = append(a.Retimed, f.Path)
				}
			case full:
				if err := a.read(ctx, p.root, path, f, late); err != nil {
					return err
				}
			case !finder(f) || p.untouched(path, f):
				a.Intact++
			}
		case at == some:
			a.Changed = append(a.Changed, f.Path)
			replaced[f.Path] = f.Kind == moves.Folder
		case !finder(f):
			a.Missing = append(a.Missing, f.Path)
		}
	}
	a.Unproven = !same && len(a.Retimed) == 0 && len(a.Missing) > 0
	return nil
}

// hasLate is like has, but accepts any time.
func (p place) hasLate(path string, f moves.File) (extent, error) {
	st, err := p.root.Lstat(path)
	if err != nil {
		return some, err
	}
	f.Mtime = st.ModTime().UnixNano()
	return p.has(path, f)
}

// untouched says whether a file of Finder has the recorded size and time, which has doesn't look at.
func (p place) untouched(path string, f moves.File) bool {
	f.Path = "." // so that it isn't taken for one of Finder
	at, err := p.has(path, f)
	return err == nil && at == all
}

// read sorts a file in by its contents. late says that its time isn't the recorded one. It only returns the error of ctx.
func (a *Audited) read(ctx context.Context, root *os.Root, path string, f moves.File, late bool) error {
	switch sum, err := digest(ctx, root, path); {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		a.Unreadable = append(a.Unreadable, Unreadable{f.Path, err})
	case sum == f.SHA256:
		a.Intact++
		if late {
			a.Retimed = append(a.Retimed, f.Path)
		}
	case !finder(f): // Finder changes its files as it likes
		if a.Rewritten == nil {
			a.Rewritten = map[string]bool{}
		}
		a.Rewritten[f.Path] = true
		a.Changed = append(a.Changed, f.Path)
	}
	return nil
}
