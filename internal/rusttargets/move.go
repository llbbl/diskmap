package rusttargets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	oldSuffix     = ".diskmap-old"
	partialSuffix = ".diskmap-partial"

	// roomMargin is the free space a move must leave on the destination.
	roomMargin = 1 << 30
)

type state int

const (
	stateNone     state = iota
	stateReady          // a real target folder that can be moved
	stateLinked         // already moved
	stateForeign        // a symlink to somewhere else
	stateRenamed        // interrupted before the symlink: only the old folder is left
	stateCleanup        // interrupted after the symlink: the old folder still has to go
	stateConflict       // an old folder next to a target this tool did not put there
)

func paths(dir string) (target, old string) {
	target = filepath.Join(dir, "target")
	return target, target + oldSuffix
}

// inspect works out from the disk alone how far a project's move got, so a rerun
// needs no saved state. For a symlink it also returns where the link points.
func (r *runner) inspect(dir string) (state, string, error) {
	target, old := paths(dir)
	ti, err := os.Lstat(target)
	if err != nil && !os.IsNotExist(err) {
		return stateNone, "", err
	}
	oi, err := os.Lstat(old)
	if err != nil && !os.IsNotExist(err) {
		return stateNone, "", err
	}
	var link string
	if ti != nil && ti.Mode()&os.ModeSymlink != 0 {
		if link, err = os.Readlink(target); err != nil {
			return stateNone, "", err
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(dir, link)
		}
		link = filepath.Clean(link)
	}
	switch {
	case oi != nil && !oi.IsDir():
		return stateConflict, link, nil
	case oi != nil && ti == nil:
		return stateRenamed, "", nil
	case oi != nil && link != "" && filepath.Dir(link) == r.dest.RustTargets:
		return stateCleanup, link, nil
	case oi != nil:
		return stateConflict, link, nil
	case link != "" && r.inRustTargets(link):
		return stateLinked, link, nil
	case link != "":
		return stateForeign, link, nil
	case ti != nil && ti.IsDir() && exists(filepath.Join(target, "CACHEDIR.TAG")):
		return stateReady, "", nil
	}
	return stateNone, "", nil
}

// move starts or resumes a move whose symlink doesn't exist yet. The old folder
// stays untouched until finish, so every failure here can put it back.
func (r *runner) move(dir, dest string, size totals, resume bool) error {
	target, old := paths(dir)
	if !exists(dest) {
		// Discarded before the room check, because a partial can be what fills the drive.
		err := discardPartial(dest)
		if err == nil {
			err = r.checkRoom(size)
		}
		if err != nil && resume {
			return restore(dir, err)
		}
		if err != nil {
			return err
		}
	}
	if !resume {
		if err := os.Rename(target, old); err != nil {
			return err
		}
	}
	r.step("renamed")

	var sum totals
	var err error
	if exists(dest) {
		// Left by a run that died just before the symlink, but only if it matches the old folder.
		if sum, err = compare(old, dest); err != nil {
			err = fmt.Errorf("%s already exists and is not a copy of this target: %w", dest, err)
		}
	} else {
		sum, err = r.copyVerified(old, dest)
	}
	if err != nil {
		return restore(dir, err)
	}
	r.step("placed")

	// The copy must have its final name on disk before anything refers to it, or a power
	// failure can leave a link and log lines for a folder that is still a partial.
	err = syncDir(filepath.Dir(dest))
	if err == nil {
		// Symlink fails if anything is at target, so a recreated folder can't be replaced.
		err = os.Symlink(dest, target)
	}
	if err != nil {
		if exists(target) {
			return fmt.Errorf("%w; the verified copy is at %s", conflictError(dir), dest)
		}
		// Back to a partial, which the next run may discard; a finished copy would block it.
		if undo := os.Rename(dest, dest+partialSuffix); undo != nil {
			err = errors.Join(err, undo)
		}
		return restore(dir, err)
	}
	r.step("linked")
	return r.finish(dir, dest, &sum)
}

func discardPartial(dest string) error {
	partial := dest + partialSuffix
	if !exists(partial) {
		return nil
	}
	if err := removeTree(partial); err != nil {
		return fmt.Errorf("discard partial copy: %w", err)
	}
	return syncDir(filepath.Dir(dest))
}

func (r *runner) checkRoom(size totals) error {
	free, err := r.free(r.dest.RustTargets)
	if err != nil {
		return fmt.Errorf("check free space: %w", err)
	}
	// Small files take more than their size, sparse and compressed ones less.
	if need := max(size.bytes, size.allocated) + roomMargin; free < need {
		return fmt.Errorf("not enough room in %s: %s needed including a margin, %s free",
			r.dest.RustTargets, human(need), human(free))
	}
	return nil
}

func (r *runner) copyVerified(old, dest string) (totals, error) {
	partial := dest + partialSuffix
	if err := copyTree(old, partial, func() { r.step("file") }); err != nil {
		return totals{}, err
	}
	r.step("copied")
	sum, err := compare(old, partial)
	if err != nil {
		return totals{}, err
	}
	return sum, os.Rename(partial, dest)
}

func restore(dir string, cause error) error {
	target, old := paths(dir)
	// os.Rename refuses to replace an existing folder, which covers a recreated target.
	if err := os.Rename(old, target); err != nil {
		return fmt.Errorf("%w; could not restore target, the original is still at %s: %w", cause, old, err)
	}
	return fmt.Errorf("%w; the original target was restored", cause)
}

func conflictError(dir string) error {
	target, old := paths(dir)
	return fmt.Errorf("%s exists next to the original at %s; both were kept, remove the one you don't need and run again", target, old)
}

// record is one line of the move log.
type record struct {
	// ID identifies the moved folder itself, so a resumed move is not logged twice
	// while a later target of the same project is.
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Kind   string    `json:"kind"`
	Source string    `json:"source"`
	Dest   string    `json:"dest"`
	Files  int64     `json:"files"`
	Bytes  int64     `json:"bytes"`
}

// finish logs the move and removes the old folder. sum is nil when resuming; the
// copy is then checked again unless a log line proves it was verified.
func (r *runner) finish(dir, dest string, sum *totals) error {
	target, old := paths(dir)
	info, err := os.Lstat(old)
	if err != nil {
		return err
	}
	// Renaming a folder or deleting files in it changes neither its inode nor its birth time.
	st := stat(info)
	id := fmt.Sprintf("%x-%x", st.Ino, st.Birthtimespec.Nano())

	var rec *record
	for _, log := range r.logs {
		if rec == nil {
			if rec, err = findRecord(log, id, dest); err != nil {
				return err
			}
		}
	}
	if rec == nil {
		if sum == nil {
			s, err := compare(old, dest)
			if err != nil {
				return fmt.Errorf("can't confirm that %s is a full copy, so %s was kept: %w", dest, old, err)
			}
			sum = &s
		}
		rec = &record{id, time.Now().UTC(), "rust-target", target, dest, sum.files, sum.bytes}
	}
	// Here rather than after the symlink call, so a resumed move does it too.
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("flush symlink, %s was kept: %w", old, err)
	}
	for _, log := range r.logs {
		if err := ensureLogged(log, *rec); err != nil {
			return fmt.Errorf("write move log, %s was kept: %w", old, err)
		}
		r.step("logged")
	}

	if link, err := os.Readlink(target); err != nil || link != dest || !isDir(dest) {
		return fmt.Errorf("%s no longer links to %s, so %s was kept", target, dest, old)
	}
	if err := removeTree(old); err != nil {
		return fmt.Errorf("moved, but removing %s failed; run again to finish: %w", old, err)
	}
	return nil
}

// readLog returns the records in a move log. Lines that don't parse are ignored: a
// crash can leave a half-written one.
func readLog(log string) ([]record, error) {
	data, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var recs []record
	for line := range bytes.Lines(data) {
		var rec record
		if json.Unmarshal(line, &rec) == nil {
			recs = append(recs, rec)
		}
	}
	return recs, nil
}

func findRecord(log, id, dest string) (*record, error) {
	recs, err := readLog(log)
	if err != nil {
		return nil, err
	}
	for _, rec := range recs {
		if rec.ID == id && rec.Dest == dest {
			return &rec, nil
		}
	}
	return nil, nil
}

// loggedSource returns the target folder last moved to dest, or "" if neither log has one.
func (r *runner) loggedSource(dest string) (string, error) {
	var last record
	for _, log := range r.logs {
		recs, err := readLog(log)
		if err != nil {
			return "", err
		}
		for _, rec := range recs {
			if strings.EqualFold(rec.Dest, dest) && !rec.Time.Before(last.Time) {
				last = rec
			}
		}
	}
	return last.Source, nil
}

func ensureLogged(log string, rec record) error {
	found, err := findRecord(log, rec.ID, rec.Dest)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(log, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if found == nil {
		out, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		out = append(out, '\n')
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if size := info.Size(); size > 0 {
			last := make([]byte, 1)
			if _, err := f.ReadAt(last, size-1); err != nil {
				return err
			}
			// Keeps a half-written last line from swallowing this one.
			if last[0] != '\n' {
				out = append([]byte{'\n'}, out...)
			}
		}
		if _, err := f.Write(out); err != nil {
			return err
		}
	}
	// Also when the line was already there: a crash may have come before its sync.
	if err := f.Sync(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(log))
}

// prepare checks everything a move needs before the first folder is touched. The
// returned file holds a lock that the kernel drops if the process dies.
func (r *runner) prepare() (*os.File, error) {
	for _, log := range r.logs {
		if !isDir(filepath.Dir(log)) {
			return nil, fmt.Errorf("move log folder %s does not exist; is the drive mounted?", filepath.Dir(log))
		}
	}
	if err := os.MkdirAll(r.dest.RustTargets, 0o755); err != nil {
		return nil, err
	}
	if err := syncDir(filepath.Dir(r.dest.RustTargets)); err != nil {
		return nil, err
	}
	for _, log := range r.logs {
		f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return nil, err
		}
		f.Close()
	}
	// On the shared folder, because runs with different configs can have the same destination.
	lock, err := os.Open(r.dest.RustTargets)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("another diskmap move is running (lock on %s): %w", lock.Name(), err)
	}
	return lock, nil
}
