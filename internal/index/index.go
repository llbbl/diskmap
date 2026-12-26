// Package index writes a scan into a new SQLite database.
package index

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed schema.sql
var schema string

const (
	schemaVersion = 1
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
// marks the file as a hard link.
type File struct {
	Dir             int64
	Name            string
	Size, Allocated int64
	Mtime           int64 // unix seconds, 0 if unknown
	Ino, Nlink      uint64
}

// Scan describes where the rows came from.
type Scan struct {
	Source                string // "walk" or "gdu"
	Roots                 []string
	StartedAt, FinishedAt int64 // unix seconds, 0 if unknown
}

// Result describes a finished index.
type Result struct {
	Path        string
	Dirs, Files int64
	Allocated   int64 // sum over the roots
}

type record struct {
	isDir bool
	dir   Dir
	file  File
}

// Writer builds one index. Any number of goroutines may call AddDir and AddFile;
// one goroutine owns the database. A Writer must end with Finish or Abort.
type Writer struct {
	ch      chan record
	done    chan struct{} // closed when the writing goroutine ends
	err     error         // read only after done is closed
	path    string        // final path; ".partial" is added until Finish renames it
	renamed bool
	db      *sql.DB
	conn    *sql.Conn
	totals  totals
}

// Create starts a new index in dataDir, which must exist.
func Create(dataDir string) (*Writer, error) {
	if dataDir == "" {
		return nil, errors.New("data_dir is not set in the config")
	}
	// Creating a missing folder would silently fill the internal disk when the drive is unplugged.
	if st, err := os.Stat(dataDir); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("data_dir %s does not exist; drive not mounted?", dataDir)
	} else if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	} else if !st.IsDir() {
		return nil, fmt.Errorf("data_dir %s is not a folder", dataDir)
	}
	if st, err := os.Lstat(filepath.Join(dataDir, current)); err == nil && st.Mode()&fs.ModeSymlink == 0 {
		return nil, fmt.Errorf("%s in data_dir is not a symlink; move it away first", current)
	}

	w := &Writer{
		ch:   make(chan record, 4096),
		done: make(chan struct{}),
		path: filepath.Join(dataDir, "index-"+time.Now().Format("20060102-150405.000")+".db"),
	}
	// The index lists every file name on the disk, so only the owner may read it.
	f, err := os.OpenFile(w.partial(), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create index: %w", err)
	}
	f.Close()
	if err := w.open(); err != nil {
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

func (w *Writer) send(r record) error {
	select {
	case w.ch <- r:
		return nil
	case <-w.done:
		return w.err
	}
}

// Finish computes totals, builds the indexes and points current.db at the result.
// All senders must have returned. On error nothing is left behind.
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
	res := Result{Path: w.path, Dirs: w.totals.nDirs, Files: w.totals.nFil}
	for _, d := range w.totals.dirs {
		if d.known && d.parent == 0 {
			res.Allocated += d.allocated
		}
	}
	return res, nil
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
	defer addDir.Close()
	addFile, err := w.prepare("INSERT INTO files VALUES (?, ?, ?, ?, NULLIF(?,0), NULLIF(?,0), NULLIF(?,0))")
	if err != nil {
		return err
	}
	defer addFile.Close()

	if err := w.exec("BEGIN"); err != nil {
		return err
	}
	rows := 0
	for r := range w.ch {
		if r.isDir {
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
			if _, err := addFile.Exec(f.Dir, f.Name, f.Size, f.Allocated, f.Mtime, int64(f.Ino), int64(f.Nlink)); err != nil {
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
	if err := w.exec("INSERT INTO scans VALUES (1, NULLIF(?,0), NULLIF(?,0), ?, ?, ?, ?)",
		s.StartedAt, s.FinishedAt, string(roots), s.Source, w.totals.nDirs, w.totals.nFil); err != nil {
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
	return w.publish()
}

func (w *Writer) writeTotals() error {
	w.totals.rollUp()
	stmt, err := w.prepare("INSERT INTO dir_totals VALUES (?, ?, ?, ?, NULLIF(?,0))")
	if err != nil {
		return err
	}
	defer stmt.Close()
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

func (w *Writer) publish() error {
	// SQLite ran without syncing, so flush the whole file before it becomes current.
	f, err := os.OpenFile(w.partial(), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	// The link is relative, so it still works if the drive mounts somewhere else.
	link := w.path + ".link"
	if err := os.Symlink(filepath.Base(w.path), link); err != nil {
		return err
	}
	if err := os.Rename(w.partial(), w.path); err != nil {
		return err
	}
	w.renamed = true
	return os.Rename(link, filepath.Join(filepath.Dir(w.path), current))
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
	paths := []string{p, p + "-wal", p + "-shm", w.path + ".link"}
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
