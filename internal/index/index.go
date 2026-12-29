// Package index writes a scan into a new SQLite database and reads finished ones.
package index

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed schema.sql
var schema string

const (
	schemaVersion = 5
	batchRows     = 50_000
	current       = "current.db"
)

// Dir is one folder. The sender assigns IDs, counting up from 1.
type Dir struct {
	ID     int64
	Parent int64  // 0 for a root
	Name   string // full path for a root
	Mtime  int64  // unix seconds, 0 if unknown
}

// File is anything that is not a folder. Nlink 0 means unknown, and then an Ino
// marks the file as a hard link. Links are matched by Dev and Ino, so a sender that
// crosses filesystems must set Dev.
type File struct {
	Dir             int64
	Name            string
	Size, Allocated int64
	Mtime           int64  // unix seconds, 0 if unknown
	Dev             uint64 // 0 if unknown
	Ino, Nlink      uint64
	Mode            uint32 // the file type bits as in S_IFMT, 0 if unknown; only written, not read back
}

// Scan describes where the rows came from.
type Scan struct {
	Source                string // "walk" or "gdu"
	Roots                 []string
	StartedAt, FinishedAt int64  // unix seconds, 0 if unknown
	Scope                 *Scope // nil if the source doesn't say
	// Destination is the name in the config if this is a scan of a destination, which never becomes current.
	Destination string
	VolumeUUID  string // of the destination, empty if it reports none
}

// Result describes a finished index.
type Result struct {
	Path        string
	File        fs.FileInfo // identifies the file at Path for OpenFile
	Dirs, Files int64
	Allocated   int64 // an inode counts once, even if several roots have links to it
}

type record struct {
	isDir bool
	dir   Dir
	file  File
	skip  *skip // if set, there is no row
}

type skip struct {
	dir    int64
	reason Reason
}

// Writer builds one index. Any number of goroutines may call the Add methods;
// one goroutine owns the database. A Writer must end with Finish or Abort.
type Writer struct {
	ch      chan record
	done    chan struct{} // closed when the writing goroutine ends
	err     error         // read only after done is closed
	path    string        // final path; ".partial" is added until Finish renames it
	linked  bool          // the ".link" file is ours
	renamed bool          // the file at path is ours
	file    fs.FileInfo   // the published file
	db      *sql.DB
	conn    *sql.Conn
	totals  totals
}

// CheckDataDir returns an error unless dataDir is a folder that exists.
func CheckDataDir(dataDir string) error {
	if dataDir == "" {
		return errors.New("data_dir is not set in the config")
	}
	// Creating a missing folder would silently fill the internal disk when the drive is unplugged.
	if st, err := os.Stat(dataDir); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("data_dir %s does not exist; drive not mounted?", dataDir)
	} else if err != nil {
		return fmt.Errorf("data_dir: %w", err)
	} else if !st.IsDir() {
		return fmt.Errorf("data_dir %s is not a folder", dataDir)
	}
	return nil
}

// Create starts a new index in dataDir, which must exist.
func Create(dataDir string) (*Writer, error) {
	if err := CheckDataDir(dataDir); err != nil {
		return nil, err
	}
	if err := checkCurrent(filepath.Join(dataDir, current)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	w := &Writer{
		ch:   make(chan record, 4096),
		done: make(chan struct{}),
		path: filepath.Join(dataDir, time.Now().Format(nameLayout)),
	}
	// The index lists every file name on the disk, so only the owner may read it.
	f, err := os.OpenFile(w.partial(), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create index: %w", err)
	}
	if err := errors.Join(f.Close(), w.open()); err != nil {
		return nil, errors.Join(fmt.Errorf("create index: %w", err), w.remove())
	}
	go func() {
		defer close(w.done)
		w.err = w.load()
	}()
	return w, nil
}

// AddDir queues a folder. Its parent must be queued first and have a smaller ID.
func (w *Writer) AddDir(d Dir) error { return w.send(record{isDir: true, dir: d}) }

// AddFile queues a file. Its folder must be queued first.
func (w *Writer) AddFile(f File) error { return w.send(record{file: f}) }

// AddSkip queues the reason why the contents of a folder are missing or incomplete. The
// folder must be queued first and can have one reason.
func (w *Writer) AddSkip(dir int64, reason Reason) error {
	return w.send(record{skip: &skip{dir, reason}})
}

// Owns reports whether name is one of the files in dataDir that this Writer is still writing.
func (w *Writer) Owns(name string) bool {
	return strings.HasPrefix(name, filepath.Base(w.path)+".")
}

func (w *Writer) send(r record) error {
	select {
	case w.ch <- r:
		return nil
	case <-w.done:
		return w.err
	}
}

// Finish computes totals, builds the indexes and, except for a scan of a destination, points
// current.db at the result. All senders must have returned. On error nothing is left behind.
func (w *Writer) Finish(s Scan) (Result, error) {
	close(w.ch)
	<-w.done
	err := w.err
	if err == nil {
		err = w.finish(s)
	}
	if err != nil {
		return Result{}, errors.Join(fmt.Errorf("write index: %w", err), w.remove())
	}
	return Result{Path: w.path, File: w.file, Dirs: w.totals.nDirs, Files: w.totals.nFil, Allocated: w.totals.grand().allocated}, nil
}

// Abort drops the unfinished index. All senders must have returned.
func (w *Writer) Abort() error {
	close(w.ch)
	<-w.done
	return w.remove()
}

func (w *Writer) partial() string { return w.path + ".partial" }

func (w *Writer) open() error {
	var err error
	w.db, err = sql.Open("sqlite", (&url.URL{Scheme: "file", Path: w.partial()}).String())
	if err != nil {
		return err
	}
	if w.conn, err = w.db.Conn(context.Background()); err != nil {
		return err
	}
	return w.exec("PRAGMA journal_mode=WAL; PRAGMA synchronous=OFF; " + schema)
}

func (w *Writer) exec(query string, args ...any) error {
	_, err := w.conn.ExecContext(context.Background(), query, args...)
	return err
}

func (w *Writer) prepare(query string) (*sql.Stmt, error) {
	return w.conn.PrepareContext(context.Background(), query)
}

func (w *Writer) load() error {
	addDir, err := w.prepare("INSERT INTO dirs VALUES (?, NULLIF(?,0), ?, NULLIF(?,0))")
	if err != nil {
		return err
	}
	defer func() { _ = addDir.Close() }()
	addFile, err := w.prepare("INSERT INTO files VALUES (?, ?, ?, ?, NULLIF(?,0), NULLIF(?,0), NULLIF(?,0), NULLIF(?,0), NULLIF(?,0))")
	if err != nil {
		return err
	}
	defer func() { _ = addFile.Close() }()

	addSkip, err := w.prepare("INSERT INTO skipped VALUES (?, ?)")
	if err != nil {
		return err
	}
	defer func() { _ = addSkip.Close() }()

	if err := w.exec("BEGIN"); err != nil {
		return err
	}
	rows := 0
	for r := range w.ch {
		if s := r.skip; s != nil {
			if !w.totals.has(s.dir) {
				return fmt.Errorf("skipped folder %d was not sent before", s.dir)
			}
			if _, err := addSkip.Exec(s.dir, string(s.reason)); err != nil {
				return fmt.Errorf("skipped folder %d: %w", s.dir, err)
			}
		} else if r.isDir {
			d := r.dir
			if err := w.totals.addDir(d); err != nil {
				return err
			}
			if _, err := addDir.Exec(d.ID, d.Parent, d.Name, d.Mtime); err != nil {
				return fmt.Errorf("folder %q: %w", d.Name, err)
			}
		} else {
			f := r.file
			if err := w.totals.addFile(f); err != nil {
				return err
			}
			if _, err := addFile.Exec(f.Dir, f.Name, f.Size, f.Allocated, f.Mtime, int64(f.Dev), int64(f.Ino), int64(f.Nlink), f.Mode); err != nil {
				return fmt.Errorf("file %q: %w", f.Name, err)
			}
		}
		if rows++; rows%batchRows == 0 {
			if err := w.exec("COMMIT; BEGIN"); err != nil {
				return err
			}
		}
	}
	return w.exec("COMMIT")
}

func (w *Writer) finish(s Scan) error {
	if err := w.exec("BEGIN"); err != nil {
		return err
	}
	if err := w.writeTotals(); err != nil {
		return fmt.Errorf("totals: %w", err)
	}
	roots, err := json.Marshal(s.Roots)
	if err != nil {
		return err
	}
	var exclude, oneFilesystem any
	if s.Scope != nil {
		list, err := json.Marshal(append([]string{}, s.Scope.Exclude...)) // never null
		if err != nil {
			return err
		}
		exclude, oneFilesystem = string(list), s.Scope.OneFilesystem
	}
	var destination, volume any
	if s.Destination != "" {
		destination, volume = s.Destination, s.VolumeUUID
	}
	if err := w.exec("INSERT INTO scans VALUES (1, NULLIF(?,0), NULLIF(?,0), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		s.StartedAt, s.FinishedAt, string(roots), s.Source, w.totals.nDirs, w.totals.nFil, exclude, oneFilesystem, w.totals.grand().allocated, rand.Text(),
		destination, volume); err != nil {
		return err
	}
	if err := w.exec(fmt.Sprintf("PRAGMA user_version=%d; COMMIT", schemaVersion)); err != nil {
		return err
	}
	if err := w.exec(`
		CREATE INDEX files_dir ON files(dir_id);
		CREATE INDEX dirs_parent ON dirs(parent_id);
		CREATE INDEX dir_totals_allocated ON dir_totals(allocated)`); err != nil {
		return fmt.Errorf("create indexes: %w", err)
	}
	// Leaving WAL mode checkpoints everything into the one file, and lets readers open
	// the finished index without creating files next to it.
	if err := w.exec("PRAGMA journal_mode=DELETE"); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	if err := w.close(); err != nil {
		return err
	}
	return w.publish(s.Destination == "")
}

func (w *Writer) writeTotals() error {
	w.totals.rollUp()
	stmt, err := w.prepare("INSERT INTO dir_totals VALUES (?, ?, ?, ?, NULLIF(?,0))")
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for id, d := range w.totals.dirs {
		if !d.known {
			continue
		}
		if _, err := stmt.Exec(id, d.bytes, d.allocated, d.files, d.newest); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) publish(makeCurrent bool) error {
	// SQLite ran without syncing, so flush the whole file before anyone can open it.
	f, err := os.OpenFile(w.partial(), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // everything is on disk after Sync
	if err := f.Sync(); err != nil {
		return err
	}
	unlock, err := LockDir(filepath.Dir(w.path))
	if err != nil {
		return err
	}
	defer unlock()
	link := w.path + ".link"
	if makeCurrent {
		// The link is relative, so it still works if the drive mounts somewhere else.
		if err := os.Symlink(filepath.Base(w.path), link); err != nil {
			return err
		}
		w.linked = true
	}
	if err := PlaceNew(w.partial(), w.path); err != nil {
		return err
	}
	w.renamed = true
	// Asking the open file, not the path, is what tells it from a later one at the same path. It
	// comes after the rename because that can change a file's number on some filesystems.
	if w.file, err = f.Stat(); err != nil {
		return err
	}
	if !makeCurrent {
		return nil
	}
	return w.switchCurrent(link)
}

// renamex is replaced in tests.
var renamex = sysRename

// RenameNew renames a file and fails if something is already at to. It returns ENOTSUP on
// filesystems that can't do both in one step, such as exFAT.
func RenameNew(from, to string) error {
	if err := renamex(from, to, renameExcl); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// SyncPath flushes a file or a folder's entries. On macOS it also flushes the drive's own
// cache, which a plain fsync does not.
func SyncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

// PlaceNew also works where RenameNew doesn't, but then only checks just before the rename.
func PlaceNew(from, to string) error {
	err := RenameNew(from, to)
	if !errors.Is(err, unix.ENOTSUP) {
		return err
	}
	if _, err = os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
		return os.Rename(from, to)
	} else if err == nil {
		err = fs.ErrExist
	}
	return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
}

// switchCurrent puts link at current.db without overwriting anything but a link to an index.
func (w *Writer) switchCurrent(link string) error {
	path := filepath.Join(filepath.Dir(w.path), current)
	err := PlaceNew(link, path)
	if err == nil {
		w.linked = false
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := checkCurrent(path); err != nil {
		return err
	}
	err = renamex(link, path, renameSwap)
	if errors.Is(err, unix.ENOTSUP) { // such as HFS+, exFAT and FAT32
		if err := os.Rename(link, path); err != nil {
			return err
		}
		w.linked = false
		return nil
	}
	if err != nil {
		return &os.LinkError{Op: "swap", Old: link, New: path, Err: err}
	}
	// The swap moved the old entry to link. Another program can have replaced it since the
	// check, and then it goes back.
	if err := checkCurrent(link); err != nil {
		if back := renamex(link, path, renameSwap); back != nil {
			w.linked, w.renamed = false, false
			return fmt.Errorf("%w; it is now at %s: %w", err, link, back)
		}
		// Swapping back returns whatever is at current.db by now, which may not be our link.
		to, _ := os.Readlink(link)
		w.linked = to == filepath.Base(w.path)
		return err
	}
	w.linked = false
	// An error here would delete the index that is now current; a leftover link is harmless.
	_ = os.Remove(link)
	return nil
}

// checkCurrent returns an error unless path is a symlink to an index next to it. The index
// itself may be gone.
func checkCurrent(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s in data_dir is not a symlink; move it away first", current)
	}
	to, err := os.Readlink(path)
	if err != nil {
		return err
	}
	if ok, _ := filepath.Match("index-*.db", to); !ok {
		return fmt.Errorf("%s in data_dir links to %s, which is not an index; move it away first", current, to)
	}
	return nil
}

func (w *Writer) close() error {
	var errs []error
	if w.conn != nil {
		errs = append(errs, w.conn.Close())
	}
	if w.db != nil {
		errs = append(errs, w.db.Close())
	}
	w.conn, w.db = nil, nil
	return errors.Join(errs...)
}

// remove deletes only files this Writer created.
func (w *Writer) remove() error {
	errs := []error{w.close()}
	p := w.partial()
	paths := []string{p, p + "-wal", p + "-shm"}
	if w.linked {
		paths = append(paths, w.path+".link")
	}
	if w.renamed {
		paths = append(paths, w.path)
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
