package moves

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"net/url"
	"os"
	"path/filepath"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/llbbl/diskmap/internal/index"
)

//go:embed schema.sql
var schema string

const (
	schemaVersion = 1
	applicationID = 0x646d6d76 // as in the schema

	readOnly = "mode=ro&_pragma=busy_timeout(5000)&_pragma=temp_store(memory)"
	// A commit ends with emptying the journal. Only in this mode does SQLite flush that with
	// F_FULLFSYNC: it flushes a deleted journal's folder with a plain fsync, so a power failure on
	// macOS could bring the journal back, and that undoes the commit.
	writable = "mode=rw&_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=temp_store(memory)" +
		"&_pragma=journal_mode(truncate)&_pragma=synchronous(full)&_pragma=fullfsync(1)"
)

var errInterrupted = errors.New("a change to it was interrupted, which the next move will undo")

// database is one of the two files.
type database struct {
	*sql.DB
	path string
	info fs.FileInfo // identifies the file that was at path
}

// connect uses a single connection, because pragmas and a database in memory belong to one.
func connect(dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// open returns an error that matches fs.ErrNotExist if there is nothing at path.
func open(path, mode string) (*database, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	// SQLite would wait forever for a pipe.
	if st, err := os.Lstat(path + "-journal"); err == nil && !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s-journal is not a regular file", path)
	}
	if mode == writable {
		// Setting the journal mode can change the file, so first make sure that it is a record.
		if db, err := open(path, readOnly); err == nil {
			_ = db.Close() // it was only read
		} else if !errors.Is(err, errInterrupted) {
			return nil, err
		}
	}
	db, err := connect((&url.URL{Scheme: "file", Path: path, RawQuery: mode}).String())
	if err != nil {
		return nil, err
	}
	var version, application int
	var failed *sqlite.Error
	err = db.QueryRow("SELECT user_version, application_id FROM pragma_user_version, pragma_application_id").Scan(&version, &application)
	switch {
	case errors.As(err, &failed) && failed.Code()&0xff == sqlite3.SQLITE_BUSY:
		err = errors.New("it is being written right now, try again later")
	case errors.As(err, &failed) && failed.Code() == sqlite3.SQLITE_READONLY_ROLLBACK:
		err = errInterrupted
	case err != nil:
	case application != applicationID:
		err = errors.New("it is damaged, or not a record of moves")
	case version > schemaVersion:
		err = fmt.Errorf("it has version %d, from a newer diskmap. This one knows version %d", version, schemaVersion)
	case version != schemaVersion:
		err = errors.New("it is damaged, or not a record of moves")
	}
	if err != nil {
		_ = db.Close() // nothing was written
		return nil, fmt.Errorf("%s can't be used: %w", path, err)
	}
	return &database{db, path, st}, nil
}

// check looks for damage in the whole file, and for verified moves without all of their files.
func (d *database) check() error {
	var found string
	err := d.QueryRow("PRAGMA quick_check(1)").Scan(&found)
	if err == nil && found != "ok" {
		err = errors.New(found)
	}
	if err == nil {
		var id string
		err = d.QueryRow(`SELECT id FROM moves LEFT JOIN
			(SELECT move, count(*) FILTER (WHERE kind = 'file') AS n, sum(size) AS total FROM files GROUP BY move) ON move = id
			WHERE verified_at IS NOT NULL AND (n IS NOT files OR total IS NOT bytes) LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		} else if err == nil {
			err = fmt.Errorf("the list of files of move %s is incomplete", id)
		}
	}
	if err != nil {
		return fmt.Errorf("%s is damaged: %w", d.path, err)
	}
	return nil
}

// checkJournal returns an error if the journal of a missing file has contents. SQLite would take them
// for an unfinished change to a new file at path, and undo that.
func checkJournal(path string) error {
	journal := path + "-journal"
	st, err := os.Lstat(journal)
	if err == nil && !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", journal)
	} else if err == nil && st.Size() > 0 {
		return fmt.Errorf("%s is missing, but %s still has a change to it; move that away first", path, journal)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// create puts a copy of from at path, or an empty record if from is nil. Nothing may be at path.
func create(path string, from *database) error {
	var source *sql.DB
	if from != nil {
		source = from.DB
	} else {
		empty, err := connect(":memory:")
		if err != nil {
			return err
		}
		defer func() { _ = empty.Close() }() // it was only in memory
		if _, err := empty.Exec(schema); err != nil {
			return err
		}
		source = empty
	}

	// Under another name until it is complete, so that an empty file at path always means damage.
	f, err := os.CreateTemp(filepath.Dir(path), ".moves-*.partial")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // it is gone after the rename
	_, err = source.Exec("VACUUM INTO ?", f.Name())
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return index.PlaceNew(f.Name(), path)
}

// flush repeats what a process that was killed may not have got to.
func (d *database) flush() error {
	for _, path := range []string{d.path, d.path + "-journal", filepath.Dir(d.path)} {
		if err := index.SyncPath(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

const selectMoves = `SELECT id, plan, entry, source, destination_name, root, destination, volume_uuid, kind, files, bytes,
	copying_at, IFNULL(verified_at, 0), IFNULL(failed_at, 0), IFNULL(removing_at, 0), IFNULL(done_at, 0) FROM moves`

func scanMove(row interface{ Scan(...any) error }) (m Move, err error) {
	err = row.Scan(&m.ID, &m.Plan, &m.Entry, &m.Source, &m.DestinationName, &m.Root, &m.Destination, &m.VolumeUUID, &m.Kind, &m.Files, &m.Bytes,
		&m.At[Copying], &m.At[Verified], &m.At[Failed], &m.At[Removing], &m.At[Done])
	for s, at := range m.At {
		if at != 0 {
			m.State = State(s)
		}
	}
	return m, err
}

// moves returns all moves, the newest first.
func (d *database) moves() (all []Move, err error) {
	defer func() {
		if err != nil {
			all, err = nil, fmt.Errorf("%s can't be read: %w", d.path, err)
		}
	}()
	rows, err := d.Query(selectMoves + " ORDER BY copying_at DESC, id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		m, err := scanMove(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, m)
	}
	return all, rows.Err()
}

func (d *database) files(move string) iter.Seq2[File, error] {
	return func(yield func(File, error) bool) {
		rows, err := d.Query(`SELECT path, kind, size, sha256, mtime, mode, uid, gid, IFNULL(created, 0), IFNULL(target, x''), dev, ino, ctime, IFNULL(lost, '')
			FROM files WHERE move = ? ORDER BY path`, move)
		if err != nil {
			yield(File{}, err)
			return
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var f File
			var sum sql.RawBytes
			var dev, ino int64
			err := rows.Scan(&f.Path, &f.Kind, &f.Size, &sum, &f.Mtime, &f.Mode, &f.UID, &f.GID, &f.Created, &f.Target, &dev, &ino, &f.Ctime, &f.Lost)
			f.Dev, f.Ino = uint64(dev), uint64(ino)
			copy(f.SHA256[:], sum)
			if !yield(f, err) || err != nil {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(File{}, err)
		}
	}
}

// put replaces old with next and adds files, unless nil, in one transaction. old is the zero Move
// if there is none so far.
func (d *database) put(old, next Move, files iter.Seq2[File, error]) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // does nothing after Commit
	now, err := scanMove(tx.QueryRow(selectMoves+" WHERE id = ?", next.ID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if now != old {
		return errors.New("something else changed this move meanwhile")
	}
	if _, err := tx.Exec(`INSERT INTO moves (id, plan, entry, source, destination_name, root, destination, volume_uuid, kind, files, bytes,
			copying_at, verified_at, failed_at, removing_at, done_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?,0), NULLIF(?,0), NULLIF(?,0), NULLIF(?,0))
		ON CONFLICT (id) DO UPDATE SET verified_at = excluded.verified_at, failed_at = excluded.failed_at,
			removing_at = excluded.removing_at, done_at = excluded.done_at`,
		next.ID, next.Plan, next.Entry, []byte(next.Source), next.DestinationName, []byte(next.Root), []byte(next.Destination), next.VolumeUUID, next.Kind, next.Files, next.Bytes,
		next.At[Copying], next.At[Verified], next.At[Failed], next.At[Removing], next.At[Done]); err != nil {
		return err
	}
	if files != nil {
		add, err := tx.Prepare("INSERT INTO files VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?,0), NULLIF(?,x''), ?, ?, ?, NULLIF(?,''))")
		if err != nil {
			return err
		}
		defer func() { _ = add.Close() }()
		for f, err := range files {
			if err != nil {
				return err
			}
			var sum []byte
			if f.SHA256 != [len(f.SHA256)]byte{} {
				sum = f.SHA256[:]
			}
			if _, err := add.Exec(next.ID, []byte(f.Path), f.Kind, f.Size, sum, f.Mtime, f.Mode, f.UID, f.GID, f.Created, []byte(f.Target), int64(f.Dev), int64(f.Ino), f.Ctime, f.Lost); err != nil {
				return fmt.Errorf("%q: %w", f.Path, err)
			}
		}
	}
	return tx.Commit()
}
