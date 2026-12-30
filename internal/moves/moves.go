// Package moves keeps the durable record of moves: what went where, and how far each move got.
// Two SQLite files on different paths hold the same, so that one can be lost.
package moves

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/plan"
)

// State says how far a move got. The larger one of two states is further ahead.
type State int

const (
	Copying State = iota
	Verified
	Failed // given up, which is only possible before Removing
	Removing
	Done
	Returned // copied back to the original place, and final like Failed
)

func (s State) String() string {
	return [...]string{"copying", "verified", "failed", "removing", "done", "returned"}[s]
}

// before has the states that each state can follow.
var before = map[State][]State{Verified: {Copying}, Failed: {Copying, Verified}, Removing: {Verified}, Done: {Removing},
	Returned: {Verified, Removing, Done}}

// Move is one entry of a plan that is or was carried out. Its paths can hold control characters
// or invalid UTF-8.
type Move struct {
	ID              string // only letters and digits
	Plan            string // SHA-256 of the plan file
	Entry           string // its ID in the plan
	Source          string
	DestinationName string
	Root            string
	Destination     string
	VolumeUUID      string // empty if unknown
	Kind            plan.Kind
	Files           int64 // regular files
	Bytes           int64 // of files and links, for each name of a hard link
	Adopted         bool  // the copy was there before and was only read, so nothing at the destination is diskmap's to change
	State           State
	At              [Returned + 1]int64 // when each state began, in unix nanoseconds, 0 if it never did
	// ReturningAt is when a copy back to Source began, or 0. It isn't a state, because one that stopped changes nothing
	// about how far the move itself got.
	ReturningAt int64
	// Manifest is a hash of the fields above State and of all files, zero before Verified.
	Manifest [sha256.Size]byte
}

// Returning says whether a copy back began that isn't recorded as finished. Some of the files can be back at Source.
func (m Move) Returning() bool { return m.ReturningAt != 0 && m.State != Returned }

// Status is the state, and whether a copy back isn't finished.
func (m Move) Status() string {
	if m.Returning() {
		return m.State.String() + ", copy back not finished"
	}
	return m.State.String()
}

// FileKind says what a File is.
type FileKind string

const (
	Regular FileKind = "file"
	Folder  FileKind = "folder"
	Link    FileKind = "link" // a symlink
)

// File is one file, folder or link of a move, as it was at the source.
type File struct {
	Path     string // below the source, or "." for the source itself
	Kind     FileKind
	Size     int64             // 0 for a folder
	SHA256   [sha256.Size]byte // zero unless Kind is Regular
	Mtime    int64             // unix nanoseconds
	Mode     uint32            // permission bits as in st_mode
	UID, GID uint32
	Created  int64  // unix nanoseconds, 0 if unknown
	Target   string // of a link
	Dev, Ino uint64 // the same for all names of a hard link
	Ctime    int64  // unix nanoseconds
	Lost     string // what the destination could not keep, empty if it kept everything
}

// Record is the record opened for writing. When a change returns, it is flushed to both files. One
// that couldn't be written may be in one of them, so no other change is possible until the next Open.
type Record struct {
	locks  []*os.File
	dbs    [2]*database
	broken error
}

// Open opens the record in dataDir and beside the config file for the only run that may change it.
// It creates what is missing and completes a file that is behind the other one.
func Open(dataDir, config string) (r *Record, err error) {
	if err := checkDrive(dataDir); err != nil {
		return nil, err
	}
	paths, err := locate(dataDir, config)
	if err != nil {
		return nil, err
	}
	r = &Record{}
	defer func() {
		if err != nil {
			err = errors.Join(err, r.Close())
			r = nil
		}
	}()

	// Another config can have the same data_dir, so both folders need a lock.
	for _, path := range paths {
		lock, err := lockRun(filepath.Join(filepath.Dir(path), "moves.lock"))
		if err != nil {
			return r, err
		}
		r.locks = append(r.locks, lock)
	}
	for i, path := range paths {
		db, err := open(path, writable)
		if errors.Is(err, fs.ErrNotExist) {
			if err := checkJournal(path); err != nil {
				return r, err
			}
			continue
		} else if err != nil {
			return r, err
		}
		r.dbs[i] = db
		if err := db.check(); err != nil {
			return r, err
		}
	}
	for i, path := range paths {
		if r.dbs[i] != nil {
			continue
		}
		if err := create(path, r.dbs[1-i]); err != nil {
			return r, fmt.Errorf("create %s: %w", path, err)
		}
		if r.dbs[i], err = open(path, writable); err != nil {
			return r, err
		}
	}
	if err := separate(r.dbs[0], r.dbs[1]); err != nil {
		return r, err
	}
	if err := r.repair(); err != nil {
		return r, err
	}
	for _, db := range r.dbs {
		if err := db.flush(); err != nil {
			return r, err
		}
	}
	return r, r.inPlace()
}

// Close releases the record for the next run.
func (r *Record) Close() error {
	var errs []error
	for _, db := range r.dbs {
		if db != nil {
			errs = append(errs, db.Close())
		}
	}
	for _, lock := range r.locks {
		errs = append(errs, lock.Close())
	}
	return errors.Join(errs...)
}

// checkDrive also returns an error if dataDir is empty, like a mount folder without its drive. A plan
// needs an index, so there is something in it before the first move.
func checkDrive(dataDir string) error {
	if err := index.CheckDataDir(dataDir); err != nil {
		return err
	}
	f, err := os.Open(dataDir)
	if err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Readdirnames(1); errors.Is(err, io.EOF) {
		return fmt.Errorf("data_dir %s is empty; drive not mounted?", dataDir)
	} else if err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	return nil
}

// locate returns the paths of both files.
func locate(dataDir, config string) ([2]string, error) {
	beside := filepath.Dir(config)
	a, errA := os.Stat(dataDir)
	b, errB := os.Stat(beside)
	if errA == nil && errB == nil && os.SameFile(a, b) {
		return [2]string{}, fmt.Errorf("data_dir %s is also the folder of the config, but the record of moves needs two; set data_dir to another folder", dataDir)
	}
	const name = "moves.db"
	return [2]string{filepath.Join(dataDir, name), filepath.Join(beside, name)}, nil
}

func separate(a, b *database) error {
	if os.SameFile(a.info, b.info) {
		return fmt.Errorf("%s and %s are the same file, but the record of moves needs two", a.path, b.path)
	}
	return nil
}

// lockRun returns a file with a lock that the kernel drops if the process dies.
func lockRun(path string) (*os.File, error) {
	// Without O_NONBLOCK, opening a pipe would wait.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock the record of moves: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("another run of diskmap is moving files (lock on %s)", path)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return f, nil
}

// leads reports whether a move that is like a can have become like b, or is.
func leads(b, a Move) bool {
	if a.State == Failed { // which is final, whether the move was verified before or not
		return a == b
	}
	for s, at := range a.At {
		if at != 0 && at != b.At[s] {
			return false
		}
	}
	if a.ReturningAt != 0 { // then only Returned can follow, and all else stays
		if a.At[Returned] == 0 && b.State == Returned {
			a.State, a.At[Returned] = Returned, b.At[Returned]
		}
		return a == b
	}
	if a.At[Verified] == 0 {
		a.Manifest = b.Manifest
	}
	a.State, a.At, a.ReturningAt = b.State, b.At, b.ReturningAt
	return a == b
}

// repair brings each file up to date from the other, and to the current version. If they contradict each other, it
// changes nothing.
func (r *Record) repair() error {
	type step struct {
		from, to  *database
		old, next Move
	}
	var steps []step
	a, b := r.dbs[0], r.dbs[1]
	inA, err := a.moves()
	if err != nil {
		return err
	}
	inB, err := b.moves()
	if err != nil {
		return err
	}
	others := byID(inB)
	for _, m := range inA {
		o, ok := others[m.ID]
		delete(others, m.ID)
		switch {
		case !ok:
			steps = append(steps, step{a, b, Move{}, m})
			continue
		case m == o:
		case leads(m, o):
			steps = append(steps, step{a, b, o, m})
		case leads(o, m):
			steps = append(steps, step{b, a, m, o})
		default:
			return contradiction(a, b, m.ID)
		}
	}
	for _, m := range others {
		steps = append(steps, step{b, a, Move{}, m})
	}
	for _, db := range r.dbs {
		if err := db.upgrade(); err != nil {
			return fmt.Errorf("bring %s to version %d: %w", db.path, schemaVersion, err)
		}
	}
	for _, s := range steps {
		var files iter.Seq2[File, error]
		if s.old.At[Verified] == 0 && s.next.At[Verified] != 0 {
			files = s.from.files(s.next.ID)
		}
		if err := s.to.put(s.old, s.next, files); err != nil {
			return fmt.Errorf("bring %s up to date from %s: %w", s.to.path, s.from.path, err)
		}
	}
	return nil
}

func byID(moves []Move) map[string]Move {
	found := make(map[string]Move, len(moves))
	for _, m := range moves {
		found[m.ID] = m
	}
	return found
}

func contradiction(a, b *database, id string) error {
	return fmt.Errorf("%s and %s contradict each other about move %s. Neither was changed, and nothing can be moved until one of them is corrected or moved away", a.path, b.path, id)
}

// manifest returns the hash of a move and its files, which come sorted by path. It refuses a list that
// isn't complete, or has a path outside of the source.
func manifest(m Move, files iter.Seq2[File, error]) (sum [sha256.Size]byte, err error) {
	h := sha256.New()
	// Quoted text is never ambiguous, and %+q doesn't depend on the Unicode version of Go.
	_, _ = fmt.Fprintf(h, "%+q %+q %+q %+q %+q %+q %+q %+q %+q %d %d\n",
		m.ID, m.Plan, m.Entry, m.Source, m.DestinationName, m.Root, m.Destination, m.VolumeUUID, m.Kind, m.Files, m.Bytes)
	if m.Adopted { // others have the hash that they always had
		_, _ = fmt.Fprintln(h, "adopted")
	}
	var count, size int64
	for f, err := range files {
		if err != nil {
			return sum, err
		}
		// Files will be removed by these names.
		if !filepath.IsLocal(f.Path) || filepath.Clean(f.Path) != f.Path {
			return sum, fmt.Errorf("%q of move %s is not a path below the source", f.Path, m.ID)
		}
		if f.Kind == Regular {
			count++
		}
		if f.Size < 0 || f.Size > m.Bytes-size { // the sum could overflow
			return sum, fmt.Errorf("the files of move %s have more than its %d bytes", m.ID, m.Bytes)
		}
		size += f.Size
		_, _ = fmt.Fprintf(h, "%+q %+q %d %x %d %d %d %d %d %+q %d %d %d %+q\n",
			f.Path, f.Kind, f.Size, f.SHA256, f.Mtime, f.Mode, f.UID, f.GID, f.Created, f.Target, f.Dev, f.Ino, f.Ctime, f.Lost)
	}
	if count != m.Files || size != m.Bytes {
		return sum, fmt.Errorf("move %s has %d files with %d bytes, but its list has %d with %d", m.ID, m.Files, m.Bytes, count, size)
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// ready returns an error if no change is possible.
func (r *Record) ready() error {
	if r.broken != nil {
		return fmt.Errorf("the record of moves has to be opened again after a change that failed: %w", r.broken)
	}
	return r.inPlace()
}

// inPlace returns an error if one of the files or locks has lost its name.
func (r *Record) inPlace() error {
	// SQLite would go on writing to a file that has lost its name.
	for _, db := range r.dbs {
		if st, err := os.Lstat(db.path); err != nil {
			return err
		} else if !os.SameFile(st, db.info) {
			return fmt.Errorf("%s was replaced", db.path)
		}
	}
	// Without its name, a lock doesn't keep another run out.
	for _, lock := range r.locks {
		held, err := lock.Stat()
		if err != nil {
			return err
		}
		if st, err := os.Lstat(lock.Name()); err != nil {
			return err
		} else if !os.SameFile(st, held) {
			return fmt.Errorf("%s was replaced", lock.Name())
		}
	}
	return nil
}

func (r *Record) write(old, next Move, files iter.Seq2[File, error]) error {
	for _, db := range r.dbs {
		if err := db.put(old, next, files); err != nil {
			r.broken = fmt.Errorf("write to %s that move %s is %s: %w", db.path, next.ID, next.Status(), err)
			return r.broken
		}
	}
	// A file that lost its name meanwhile has taken the change with it.
	if err := r.inPlace(); err != nil {
		r.broken = fmt.Errorf("move %s is %s, but not in both files: %w", next.ID, next.Status(), err)
	}
	return r.broken
}

// Begin adds a move that is about to be copied, or an adopted one that is about to be verified, and returns its new ID.
// It sets State, At and ReturningAt itself.
func (r *Record) Begin(m Move) (string, error) {
	if err := r.ready(); err != nil {
		return "", err
	}
	m.ID, m.State, m.At, m.ReturningAt, m.Manifest = rand.Text(), Copying, [Returned + 1]int64{Copying: time.Now().UnixNano()}, 0, [sha256.Size]byte{}
	return m.ID, r.write(Move{}, m, nil)
}

// Verify stores the files of a move whose copy was checked, and makes it Verified. They must be as
// many and as large as the move says.
func (r *Record) Verify(id string, files []File) error {
	return r.advance(id, Verified, files)
}

// BeginReturn records that a copy back to the source begins, which has to be known before anything is written there.
// Change to Returned records its end, and nothing else can follow. It does nothing if one began before.
func (r *Record) BeginReturn(id string) error {
	if err := r.ready(); err != nil {
		return err
	}
	old, err := r.find(id)
	if err != nil {
		return err
	}
	if !slices.Contains(before[Returned], old.State) {
		return fmt.Errorf("move %s is %s, so it can't be copied back", id, old.State)
	}
	if old.Returning() {
		return nil
	}
	next := old
	next.ReturningAt = time.Now().UnixNano()
	return r.write(old, next, nil)
}

func (r *Record) find(id string) (Move, error) {
	m, err := scanMove(r.dbs[0].QueryRow(r.dbs[0].selectMoves()+" WHERE id = ?", id))
	if err != nil {
		return m, fmt.Errorf("find move %q: %w", id, err)
	}
	return m, nil
}

// Change makes a move Removing, Done, Failed or Returned.
func (r *Record) Change(id string, to State) error {
	if to == Verified {
		return errors.New("a move can't become verified without its files")
	}
	return r.advance(id, to, nil)
}

func (r *Record) advance(id string, to State, files []File) error {
	if err := r.ready(); err != nil {
		return err
	}
	old, err := r.find(id)
	if err != nil {
		return err
	}
	if !slices.Contains(before[to], old.State) || old.Returning() != (to == Returned) {
		return fmt.Errorf("move %s is %s, so it can't become %s", id, old.Status(), to)
	}
	next := old
	next.State, next.At[to] = to, time.Now().UnixNano()
	if to != Verified {
		return r.write(old, next, nil)
	}

	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b File) int { return cmp.Compare(a.Path, b.Path) }) // like the database
	if next.Manifest, err = manifest(old, Each(files)); err != nil {
		return err
	}
	return r.write(old, next, Each(files))
}

// Each iterates over files like Record.Files.
func Each(files []File) iter.Seq2[File, error] {
	return func(yield func(File, error) bool) {
		for _, f := range files {
			if !yield(f, nil) {
				return
			}
		}
	}
}

// All returns the moves, the oldest first.
func (r *Record) All() ([]Move, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	all, err := r.dbs[0].moves()
	slices.Reverse(all)
	return all, err
}

// Files iterates over the files of a move, sorted by the bytes of their paths. It has none before
// it is verified. The loop must not use the Record, which has only one connection to each file.
func (r *Record) Files(id string) iter.Seq2[File, error] { return r.dbs[0].files(id) }
