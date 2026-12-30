package transfer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/walk"
)

// Without an exclusive rename, Publish makes an empty folder at the target, the holder, and renames the copy
// over it. The marker gets its identity before the rename, so that a later run can tell it from other folders.
var (
	errUnknownFolder = errors.New("an empty folder is at the target, and nothing shows that diskmap made it. You can remove it if you didn't make it")
	errFolderInUse   = errors.New("diskmap made the folder at the target to put the copy in its place, but something else is in it now, so diskmap leaves it alone")
	errNoBirth       = errors.New("the destination doesn't say when a folder was made, so diskmap couldn't tell its own empty folder from another one later")
)

func holderLine(id identity) string { return fmt.Sprintf("holder %d %d\n", id.ino, id.born) }

// holderID is like identify, but has the birth time on every system, because a share can use the number of a deleted
// folder again. born is 0 if the time is unknown, and then nothing may count as the holder.
func holderID(dir *os.File, name string, st *unix.Stat_t) (identity, error) {
	at, _, err := birth(fd(dir), name, st)
	return identity{st.Ino, max(0, at.Nano())}, err
}

func openHolderID(f *os.File) (identity, error) {
	st, err := fstat(f)
	if err != nil {
		return identity{}, err
	}
	return holderID(f, "", &st)
}

// holds reports whether id is that of the last holder in the marker.
func (s *staged) holds(id identity) bool { return id == s.held && id.born != 0 }

// holder opens the holder that an earlier Publish left as name in to. It returns nil if there is nothing, or
// something that can't be a holder.
func (s *staged) holder(to *os.File, name string) (*os.File, error) {
	st, err := lstatAt(to, name)
	if errors.Is(err, fs.ErrNotExist) || err == nil && (kindOf(&st) != unix.S_IFDIR || uint64(st.Dev) != s.dev) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	f, err := openFolder(to, name, s.dev)
	if errors.Is(err, fs.ErrPermission) {
		if id, err := holderID(to, name, &st); err != nil {
			return nil, err
		} else if !s.holds(id) {
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	id, err := openHolderID(f)
	if err != nil {
		shut(f)
		return nil, err
	}
	err = vacant(to, name, f)
	if err == nil && s.holds(id) {
		return f, nil
	}
	shut(f)
	if err == nil {
		err = errUnknownFolder
	} else if !s.holds(id) && (errors.Is(err, errFolderInUse) || errors.Is(err, fs.ErrPermission)) {
		err = nil // someone else's folder, as on any other destination
	}
	return nil, err
}

// vacant returns an error unless f is empty and still has the name. A ._ file counts too, because macOS
// deletes it together with its folder.
func vacant(to *os.File, name string, f *os.File) error {
	if found, err := names(f); err != nil {
		return err
	} else if len(found) > 0 {
		return fmt.Errorf("%w: it has %q", errFolderInUse, found[0])
	}
	if err := leadsTo(to, name, f); err != nil {
		return err
	}
	// A folder that was made since can have the same number.
	st, err := lstatAt(to, name)
	if err != nil {
		return err
	}
	if now, err := holderID(to, name, &st); err != nil {
		return err
	} else if was, err := openHolderID(f); err != nil {
		return err
	} else if now != was {
		return fmt.Errorf("%q was replaced", name)
	}
	return nil
}

// AtTarget looks at the target of a folder that is still staged, and changes nothing. empty reports whether an empty
// folder is there, and ours whether it is the one that Publish made for this copy, by the comparison of Publish itself.
func AtTarget(j Job) (empty, ours bool, err error) {
	way, err := j.way()
	if err != nil || len(way) == 0 || j.Kind != plan.Folder {
		return false, false, err
	}
	root, err := j.open()
	if err != nil {
		return false, false, err
	}
	defer shut(root)
	s, err := j.staged(root)
	if err != nil {
		return false, false, err
	}
	defer s.close()
	last := len(way) - 1
	to, err := j.reach(way[:last])
	if err == nil {
		defer shut(to)
		var holder *os.File
		if holder, err = s.holder(to, way[last]); holder != nil {
			shut(holder)
			return true, true, nil
		}
	}
	switch {
	case errors.Is(err, errUnknownFolder):
		return true, false, nil
	// Without a line for a holder there is none, so the check of the plan can say what is wrong at the target.
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errFolderInUse), s.held == identity{}:
		return false, false, nil
	}
	return false, false, err
}

// hold makes the holder and writes it to the marker.
func (j Job) hold(s *staged, to *os.File, name string) (_ *os.File, err error) {
	if err := unix.Mkdirat(fd(to), name, 0o700); err != nil {
		return nil, fmt.Errorf("create a folder at the target: %w", err)
	}
	j.hook("holding", name)
	f, err := openFolder(to, name, s.dev)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			shut(f)
		}
	}()
	id, err := openHolderID(f)
	if err != nil {
		return nil, err
	} else if id.born == 0 {
		return nil, errNoBirth
	}
	if err := vacant(to, name, f); err != nil {
		return nil, err
	}
	if err := s.record(id); err != nil {
		return nil, fmt.Errorf("write to the marker: %w", err)
	}
	j.hook("held", name)
	return f, nil
}

// record adds the line for the holder to the marker and flushes it.
func (s *staged) record(id identity) error {
	f, err := openAt(fd(s.dir), marker, unix.O_WRONLY|unix.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer shut(f)
	if at, err := identityOf(f); err != nil {
		return err
	} else if at != s.known[marker].id {
		return errors.New("it was replaced")
	}
	if st, err := fstat(f); err != nil {
		return err
	} else if st.Size != s.size {
		return errChanged
	}
	if s.whole != s.size { // a line that was cut off would run into the new one
		if err := walk.Retry(func() error { return unix.Ftruncate(fd(f), s.whole) }); err != nil {
			return err
		}
	}
	if _, err := writeLine(f, holderLine(id)); err != nil {
		return err
	}
	return flush(f)
}

// replaceHolder renames the staged copy over the holder, which it makes first if it is nil.
func (j Job) replaceHolder(s *staged, to *os.File, way []string, name string, holder *os.File) error {
	if holder == nil {
		var err error
		if holder, err = j.hold(s, to, name); err != nil {
			return err
		}
		defer shut(holder)
	}
	if err := j.reaches(way, to); err != nil {
		return err
	}
	if err := s.still(s.dir, data, data); err != nil {
		return err
	}
	if err := vacant(to, name, holder); err != nil {
		return err
	}
	// An empty folder that someone swaps in for the holder is replaced if it gets there right before this
	// rename, or before hold opens what it made.
	if err := walk.Retry(func() error { return renameOver(fd(s.dir), data, fd(to), name) }); err != nil {
		return fmt.Errorf("rename to %q: %w", name, err)
	}
	return nil
}

// dropHolder removes the holder of a copy that is still staged. Without remove, it only looks whether it can.
// left says why a folder at the target stays.
func (j Job) dropHolder(s *staged, remove bool) (left, err error) {
	if j.Kind != plan.Folder || !j.Limits.NoExclusiveRename && s.held == (identity{}) {
		return nil, nil
	}
	way, err := j.way()
	if err != nil {
		return nil, err
	}
	last := len(way) - 1
	err = j.dropAt(s, way[:last], way[last], remove)
	// Without a line for a holder there is none to remove, so nothing at the target is in the way.
	if err != nil && (s.held == identity{} || errors.Is(err, errUnknownFolder) || errors.Is(err, errFolderInUse)) {
		return fmt.Errorf("%q: %w", j.Target, err), nil
	}
	return nil, err
}

func (j Job) dropAt(s *staged, way []string, name string, remove bool) error {
	to, err := j.reach(way)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer shut(to)
	holder, err := s.holder(to, name)
	if err != nil || holder == nil {
		return err
	}
	defer shut(holder)
	if !remove {
		return nil
	}
	if err := j.reaches(way, to); err != nil {
		return err
	}
	if err := vacant(to, name, holder); err != nil {
		return err
	}
	// An empty folder that someone swaps in right here is lost, and on macOS also one with only ._ files, or
	// such files that are put into the holder.
	if err := unix.Unlinkat(fd(to), name, unix.AT_REMOVEDIR); err != nil {
		return fmt.Errorf("remove the empty folder at the target: %w", err)
	}
	j.hook("dropped", name)
	return flush(to) // while the marker can still show whose folder a power loss brings back
}
