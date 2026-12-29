package rusttargets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
)

const (
	oldSuffix = ".diskmap-old"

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
// stays untouched until finish, so failures here can put it back.
func (r *runner) move(dir, dest string, size totals, resume bool) error {
	target, old := paths(dir)
	src := target
	if resume {
		src = old
	}
	own, err := ownerOf(target, src)
	if err != nil {
		return err
	}
	if err := r.checkContained(dest); err != nil {
		return err
	}
	placed := exists(dest)
	var logged *record
	if resume {
		if logged, err = r.findMove(own.ID, dest); err != nil {
			return err
		}
		// Removal starts only after the move is logged, so a folder logged with another copy, or
		// with one that is gone, can be a leftover.
		rec := logged
		if rec == nil {
			if rec, err = r.findMove(own.ID, ""); err != nil {
				return err
			}
		}
		if rec != nil && (logged == nil || !placed) && (size.files < rec.Files || size.bytes < rec.Bytes) {
			return fmt.Errorf("%s was partly removed after its copy went to %s; that copy can't be used now, so nothing was changed; "+
				"find it before you delete anything", old, rec.Dest)
		}
	}
	if !placed {
		// Discarded before the room check, because a staged copy can be what fills the drive.
		err := r.discardStaging(dest, own)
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
	var verified map[string]entry // the copy as it was checked, if this run made it
	if placed {
		// A logged move can lose its symlink, to cargo clean for example, while the old folder
		// is being removed. What is left of that folder must never become target again.
		if sum, _, err = compare(old, dest, logged); err != nil {
			err = fmt.Errorf("%s already exists and is not a copy of this target: %w", dest, err)
			if logged != nil {
				return fmt.Errorf("%w; the original at %s may be partly removed, so both were kept", err, old)
			}
			return restore(dir, err)
		}
	} else if sum, verified, err = r.copyVerified(old, dest, own); err != nil {
		return restore(dir, err)
	}
	r.step("placed")

	matches := true
	giveUp := func(cause error) error {
		// What goes back to staging gets discarded. A copy from an earlier run may have been
		// linked and built through, and a changed one holds data that is nowhere else.
		if !placed {
			now, _, err := scan(dest)
			if err == nil && maps.Equal(now, verified) {
				return r.unplace(dir, dest, own, cause)
			}
			matches = false
		}
		if !matches {
			return keptError(old, dest, cause)
		}
		return fmt.Errorf("%w; the original at %s and its copy at %s were both kept, run again to finish the move", cause, old, dest)
	}

	// The copy must have its final name on disk before anything refers to it, or a power
	// failure can leave a link and log lines for a folder that is still in staging.
	err = index.SyncPath(filepath.Dir(dest))
	if err == nil {
		// A program that opened a file before the rename can still have written to it.
		_, _, err = compare(old, dest, logged)
		matches = err == nil
	}
	if err != nil {
		return giveUp(err)
	}
	// Symlink fails if anything is at target, so a recreated folder can't be replaced.
	if err := os.Symlink(dest, target); err != nil {
		if exists(target) {
			return fmt.Errorf("%w; the verified copy is at %s", conflictError(dir), dest)
		}
		return giveUp(err)
	}
	r.step("linked")
	return r.finish(dir, dest, &sum)
}

// unplace moves a placed copy back to staging, where the next run may discard it, and
// restores the original. It keeps both if the staging entry doesn't prove whose copy it is;
// the entry is gone before removal starts, so a partly removed original is never restored.
func (r *runner) unplace(dir, dest string, own owner, cause error) error {
	_, old := paths(dir)
	entry := r.stagingEntry(dest)
	err := r.checkContained(entry)
	if err == nil {
		err = checkStaging(entry, own)
	}
	if err == nil {
		err = r.rename(dest, filepath.Join(entry, stagedData))
	}
	if err != nil {
		return fmt.Errorf("%w; the original at %s and the copy at %s were both kept: %w", cause, old, dest, err)
	}
	return restore(dir, cause)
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

// copyVerified returns the totals of old and the entries of the copy.
func (r *runner) copyVerified(old, dest string, own owner) (totals, map[string]entry, error) {
	entry := r.stagingEntry(dest)
	// Before anything is created, or a vanished drive would get its copy on the disk below.
	if err := r.checkContained(entry); err != nil {
		return totals{}, nil, err
	}
	if err := createStaging(entry, own); err != nil {
		return totals{}, nil, fmt.Errorf("prepare staging: %w", err)
	}
	data := filepath.Join(entry, stagedData)
	if err := copyTree(old, data, func() { r.step("file") }); err != nil {
		return totals{}, nil, err
	}
	r.step("copied")
	// Listed before the check, so a write during the check shows up as a change later.
	verified, _, err := scan(data)
	if err != nil {
		return totals{}, nil, err
	}
	sum, _, err := compare(old, data, nil)
	if err != nil {
		return totals{}, nil, err
	}
	if err := r.rename(data, dest); errors.Is(err, unix.ENOTSUP) {
		return totals{}, nil, fmt.Errorf("the file system of %s can't rename a folder without the risk of replacing another: %w", r.dest.RustTargets, err)
	} else if err != nil {
		return totals{}, nil, err
	}
	return sum, verified, nil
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

// finish logs the move and removes the old folder. sum is nil when resuming.
func (r *runner) finish(dir, dest string, sum *totals) error {
	target, old := paths(dir)
	own, err := ownerOf(target, old)
	if err != nil {
		return err
	}
	rec, err := r.findMove(own.ID, dest)
	if err != nil {
		return err
	}
	if sum == nil {
		// A log line proves the copy was complete once, so removal may have started. It says
		// nothing about the copy now.
		s, _, err := compare(old, dest, rec)
		if err != nil {
			return keptError(old, dest, err)
		}
		sum = &s
	}
	if rec == nil {
		rec = &record{own.ID, time.Now().UTC(), "rust-target", target, dest, sum.files, sum.bytes}
	}
	// Here rather than after the symlink call, so a resumed move does it too.
	if err := index.SyncPath(dir); err != nil {
		return fmt.Errorf("flush symlink, %s was kept: %w", old, err)
	}
	for _, log := range r.logs {
		if err := ensureLogged(log, *rec); err != nil {
			return fmt.Errorf("write move log, %s was kept: %w", old, err)
		}
		r.step("logged")
	}
	if err := r.discardStaging(dest, own); err != nil {
		return fmt.Errorf("%w; %s was kept", err, old)
	}

	if link, err := os.Readlink(target); err != nil || link != dest || !isDir(dest) {
		return fmt.Errorf("%s no longer links to %s, so %s was kept", target, dest, old)
	}
	if err := r.checkContained(dest); err != nil {
		return fmt.Errorf("%w; %s was kept", err, old)
	}
	_, saw, err := compare(old, dest, rec)
	if err != nil {
		return keptError(old, dest, err)
	}
	// Last, because comparing takes long enough for something to be mounted meanwhile.
	if err := r.checkMounts(old, dest); err != nil {
		return fmt.Errorf("%w; %s was kept", err, old)
	}
	err = removeTree(old, saw)
	if late := changed(""); errors.As(err, &late) {
		return fmt.Errorf("moved, but %w after the copy was made; the copy at %s and the rest of the original at %s were both kept; "+
			"save what you need of it, delete it from the original and run again", err, dest, old)
	}
	if err != nil {
		return fmt.Errorf("moved, but removing %s failed; run again to finish: %w", old, err)
	}
	return nil
}

func keptError(old, dest string, cause error) error {
	// Deleting it by hand would go through a mount too, so it isn't suggested.
	if refused := refusal(""); errors.As(cause, &refused) {
		return fmt.Errorf("%w; %s and its copy at %s were both kept", cause, old, dest)
	}
	return fmt.Errorf("%s and its copy at %s don't match, so both were kept; "+
		"compare them and delete %s yourself once nothing in it is needed: %w", old, dest, old, cause)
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
		if rec.ID == id && (dest == "" || rec.Dest == dest) {
			return &rec, nil
		}
	}
	return nil, nil
}

// findMove returns the record of a move from either log, or nil if there is none. An empty
// dest matches any.
func (r *runner) findMove(id, dest string) (*record, error) {
	for _, log := range r.logs {
		if rec, err := findRecord(log, id, dest); rec != nil || err != nil {
			return rec, err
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
	defer func() { _ = f.Close() }()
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
	return index.SyncPath(filepath.Dir(log))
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
	if err := index.SyncPath(filepath.Dir(r.dest.RustTargets)); err != nil {
		return nil, err
	}
	if err := r.checkContained(r.dest.RustTargets); err != nil {
		return nil, err
	}
	var infos [2]os.FileInfo
	for i, log := range r.logs {
		f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return nil, err
		}
		infos[i], err = f.Stat()
		if err := errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
	}
	if os.SameFile(infos[0], infos[1]) {
		return nil, fmt.Errorf("move logs %s and %s are the same file; set data_dir to another folder", r.logs[0], r.logs[1])
	}
	// On the shared folder, because runs with different configs can have the same destination.
	lock, err := os.Open(r.dest.RustTargets)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("another diskmap move is running (lock on %s): %w", lock.Name(), err)
	}
	return lock, nil
}
