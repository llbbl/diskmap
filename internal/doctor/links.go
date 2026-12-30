package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"
	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/walk"
)

// Links says where the symlinks listed in the current index lead now.
type Links struct {
	Index      string
	FinishedAt time.Time // the end of the scan, zero if unknown
	Fine       int64
	Broken     LinkSection // following them ends at nothing
	Away       LinkSection // so do these, but their target is on a drive or share that is not connected or gives no answer
	Changed    int64       // gone since the scan, or no longer a symlink
	Unreadable int64
}

// LinkSection has the number of all links, and the first rows.
type LinkSection struct {
	Total int64
	Rows  []Link
}

// Link is a symlink with its text, which can be a relative path.
type Link struct{ Path, Target string }

// Total is the number of symlinks in the index.
func (l *Links) Total() int64 {
	return l.Fine + l.Broken.Total + l.Away.Total + l.Changed + l.Unreadable
}

// maxSilent is how many lookups may go unanswered. Each one takes the whole time limit and leaves a thread behind.
const maxSilent = 5

// CheckLinks is Check with a look at every symlink in the current index. A limit of 0 returns all rows.
// The links are nil if they could not be checked, and a finding says why. The only error is a cancelled ctx.
func CheckLinks(ctx context.Context, limit int) ([]Finding, *Links, error) {
	return checkLinks(ctx, limit, system())
}

func checkLinks(ctx context.Context, limit int, p Probes) ([]Finding, *Links, error) {
	cfg, err := ask(p.Timeout, config.Load)
	if err != nil {
		return []Finding{configProblem(err, p)}, nil, nil
	}
	c := &checker{Probes: p, findings: check(cfg, p)}
	links := c.links(ctx, cfg, limit)
	if ctx.Err() != nil {
		return nil, nil, fmt.Errorf("the check of the symlinks stopped: %w", ctx.Err())
	}
	return c.findings, links, nil
}

func (c *checker) links(ctx context.Context, cfg *config.Config, limit int) *Links {
	const subject, rescan = "links", `Make a new index with "diskmap scan", then run doctor again.`
	snapshots, err := ask(c.Timeout, func() ([]index.Snapshot, error) { return index.Snapshots(cfg.DataDir) })
	if err != nil {
		c.add(Unknown, subject, fmt.Sprintf("not checked, because data_dir could not be read (%v)", err), "Correct what doctor says about data_dir, then run it again.")
		return nil
	}
	current := slices.IndexFunc(snapshots, func(s index.Snapshot) bool { return s.Current })
	if current < 0 {
		c.add(Unknown, subject, "not checked, because there is no current index", rescan)
		return nil
	}
	l := &linkChecker{checker: c, destinations: cfg.Destinations, limit: limit, drives: map[string]state{}}
	if err := l.run(ctx, snapshots[current].Path); err != nil {
		c.add(Unknown, subject, "not checked: "+err.Error(), rescan)
		return nil
	}
	found := &l.found
	message := fmt.Sprintf("broken symlinks: %s of the %s in the current index. On a drive that is not connected: %s. Could not be checked: %s",
		humanize.Comma(found.Broken.Total), humanize.Comma(found.Total()), humanize.Comma(found.Away.Total), humanize.Comma(found.Unreadable))
	switch {
	case found.Broken.Total > 0:
		c.add(Warn, subject, message, "Correct those you still need. What they lead to can also be missing only for now, such as until a program makes it again.")
	case found.Unreadable > 0:
		c.add(Unknown, subject, message, "Check that you can open the folders that hold these symlinks and those they lead to, then run doctor again.")
	default:
		c.add(OK, subject, message, "")
	}
	if l.skipped > 0 {
		c.add(Unknown, subject, fmt.Sprintf("%d lookups got no answer within %v, so the rest was not looked at: %s", l.silent, c.Timeout, text.Count(l.skipped, "symlink")),
			c.text("If they lead to a network share, check that it opens in Finder. Then run doctor again.",
				"If they lead to a network share, check that the share still answers. Then run doctor again."))
	}
	return found
}

type linkChecker struct {
	*checker
	destinations map[string]config.Destination
	limit        int
	drives       map[string]state // by folder
	found        Links
	silent       int
	skipped      int64 // also counted as unreadable
}

// state says what is at a place where a drive or share belongs. Only here means that nothing is known to be away.
type state int

const (
	here    state = iota // a connected drive, or no place for one
	plain                // an ordinary folder, so a drive can only be in one below it
	missing              // nothing
	away                 // another volume, or something that can't be looked up
	silent               // no answer
)

// anyDepth makes driveOf go down as far as there are folders.
const anyDepth = 1 << 30

func (l *linkChecker) run(ctx context.Context, path string) error {
	r, err := index.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }() // it was only read
	if err := r.Summary().CheckInternal(); err != nil {
		return err
	}
	if !r.HasModes() {
		return errors.New("the current index doesn't say which entries are symlinks, because an import or an earlier diskmap made it")
	}
	l.found.Index, l.found.FinishedAt = path, r.Summary().FinishedAt
	return l.folder(ctx, r, 0, "")
}

func (l *linkChecker) folder(ctx context.Context, r *index.Reader, dir int64, path string) error {
	var in []index.Entry
	if err := r.EachIn(ctx, dir, func(e index.Entry) error {
		if e.Dir != 0 || e.Mode&unix.S_IFMT == unix.S_IFLNK {
			in = append(in, e)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("read folder: %w", err)
	}
	slices.SortFunc(in, func(a, b index.Entry) int { // links before folders
		return cmp.Or(cmp.Compare(min(a.Dir, 1), min(b.Dir, 1)), cmp.Compare(a.Name, b.Name))
	})
	for _, e := range in {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		at := filepath.Join(path, e.Name)
		if e.Dir == 0 {
			l.look(at)
		} else if err := l.folder(ctx, r, e.Dir, at); err != nil {
			return err
		}
	}
	return nil
}

func (l *linkChecker) look(path string) {
	if l.silent >= maxSilent {
		l.skipped++
		l.found.Unreadable++
		return
	}
	// This also tells whether path is still a link, so it needs no lstat.
	target, err := ask(l.Timeout, func() (string, error) { return l.Readlink(path) })
	if walk.Gone(err) || errors.Is(err, syscall.EINVAL) {
		l.found.Changed++
		return
	}
	if err != nil {
		l.unreadable(err)
		return
	}
	full := absolute(path, target)
	// Following a link to a drive without an answer would hang too. Two folders are enough for the usual
	// mount points, and keep the number of remembered folders small.
	if l.driveOf(path, full, 2) == silent {
		l.row(&l.found.Away, path, target)
		return
	}
	err = l.try(func() error { return l.Follow(path) })
	switch {
	case err == nil:
		l.found.Fine++
		return
	case errors.Is(err, errTimeout), errors.Is(err, fs.ErrPermission):
		l.unreadable(err)
		return
	}
	gone := l.driveOf(path, full, anyDepth) != here
	if !gone && walk.Gone(err) {
		on, err := l.throughLink(path, full)
		if err != nil {
			l.unreadable(err)
			return
		}
		gone = on != here
	} else if !gone && !errors.Is(err, syscall.ELOOP) {
		l.unreadable(err)
		return
	}
	if gone {
		l.row(&l.found.Away, path, target)
	} else {
		l.row(&l.found.Broken, path, target)
	}
}

// absolute returns the full path that the text of the symlink at path stands for.
func absolute(path, target string) string {
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	return filepath.Join(filepath.Dir(path), target)
}

// throughLink returns the state of the drive that the last symlink on the way to target leads to.
// It doesn't look for a further one behind that.
func (l *linkChecker) throughLink(link, target string) (state, error) {
	for at := target; at != "/"; at = filepath.Dir(at) {
		to, err := ask(l.Timeout, func() (string, error) { return l.Readlink(at) })
		if errors.Is(err, errTimeout) {
			return silent, err
		}
		if err == nil {
			return l.driveOf(link, filepath.Join(absolute(at, to), strings.TrimPrefix(target, at)), anyDepth), nil
		}
	}
	return here, nil
}

func (l *linkChecker) unreadable(err error) {
	l.found.Unreadable++
	if errors.Is(err, errTimeout) {
		l.silent++
	}
}

func (l *linkChecker) row(s *LinkSection, path, target string) {
	s.Total++
	if l.limit == 0 || len(s.Rows) < l.limit {
		s.Rows = append(s.Rows, Link{path, target})
	}
}

// driveOf looks up the destination that target is in. Otherwise, if target is where drives are mounted, it
// goes down to the first drive or the last folder that exists, but no more than depth folders.
func (l *linkChecker) driveOf(link, target string, depth int) state {
	var closest config.Destination
	for _, d := range l.destinations {
		if d.Root != "" && len(d.Root) > len(closest.Root) && config.Within(d.Root, target) {
			closest = d
		}
	}
	if closest.Root != "" {
		return l.lookUp(closest.Root, func() (state, error) {
			vol, err := ask(l.Timeout, func() (Volume, error) { return l.Volume(closest.Root) })
			other := closest.VolumeUUID != "" && vol.UUID != "" && !strings.EqualFold(closest.VolumeUUID, vol.UUID)
			if other || !vol.Mounted && !l.onDrive(vol) {
				return away, err
			}
			return here, err
		})
	}
	for _, folder := range l.driveFolders() {
		rest, ok := strings.CutPrefix(target, folder)
		if !ok {
			continue
		}
		at := filepath.Clean(folder)
		on := l.lookUp(at, func() (state, error) {
			vol, err := ask(l.Timeout, func() (Volume, error) { return l.Volume(at) })
			if l.onDrive(vol) {
				return here, err
			}
			return plain, err
		})
		for ; on == plain && rest != "" && depth > 0; depth-- {
			var name string
			name, rest, _ = strings.Cut(rest, "/")
			next := filepath.Join(at, name)
			on = l.lookUp(next, func() (state, error) {
				_, left, err := l.leftover(next)
				if left {
					return plain, err
				}
				return here, err
			})
			// A folder that holds the link itself is in use, so it isn't waiting for a drive.
			if on == missing && at != filepath.Clean(folder) && config.Within(at, link) {
				return here
			}
			at = next
		}
		return on
	}
	return here
}

// lookUp calls look once for each folder. An error replaces the state.
func (l *linkChecker) lookUp(folder string, look func() (state, error)) state {
	on, known := l.drives[folder]
	if known {
		return on
	}
	on, err := look()
	switch {
	case errors.Is(err, errTimeout):
		on = silent
		l.silent++
	case walk.Gone(err):
		on = missing
	case err != nil:
		on = away
	}
	l.drives[folder] = on
	return on
}
