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
	schemaVersion = 3
	applicationID = 0x646d6d76 // as in the schema

	readOnly = "mode=ro&_pragma=busy_timeout(5000)&_pragma=temp_store(memory)"
	// A commit ends with emptying the journal. Only in this mode does SQLite flush that with
	// F_FULLFSYNC: it flushes a deleted journal's folder with a plain fsync, so a power failure on
	// macOS could bring the journal back, and that undoes the commit.
	writable = "mode=rw&_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=temp_store(memory)" +
		"&_pragma=journal_mode(truncate)&_pragma=synchronous(full)&_pragma=fullfsync(1)"
)

// upgrades has the step from each version to the next one, the first from version 1.
var upgrades = [schemaVersion - 1]string{
	"ALTER TABLE moves ADD COLUMN adopted INTEGER NOT NULL DEFAULT 0 CHECK (adopted IN (0, 1)); PRAGMA user_version = 2",
	`ALTER TABLE moves ADD COLUMN returning_at INTEGER CHECK (returning_at IS NULL OR (verified_at IS NOT NULL AND failed_at IS NULL));
	ALTER TABLE moves ADD COLUMN returned_at INTEGER CHECK (returned_at IS NULL OR returning_at IS NOT NULL); PRAGMA user_version = 3`,
}

var errInterrupted = errors.New("a change to it was interrupted, which the next move will undo")

var errBusy = errors.New("it is being written right now, try again later")

// busy says whether err only means that something else has the file locked.
func busy(err error) bool {
	failed, ok := errors.AsType[*sqlite.Error](err)
	return errors.Is(err, errBusy) || ok && failed.Code()&0xff == sqlite3.SQLITE_BUSY
}

var errNoRecord = errors.New("it is damaged, or not a record of moves")

// database is one of the two files.
type database struct {
	*sql.DB
	path    string
	info    fs.FileInfo // identifies the file that was at path
	version int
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
	if err := probe(path); err != nil {
		return nil, fmt.Errorf("%s can't be used: %w", path, err)
	}
	db, err := connect((&url.URL{Scheme: "file", Path: path, RawQuery: mode}).String())
	if err != nil {
		return nil, err
	}
	var version, application int
	var failed *sqlite.Error
	err = db.QueryRow("SELECT user_version, application_id FROM pragma_user_version, pragma_application_id").Scan(&version, &application)
	switch {
	case busy(err):
		err = errBusy
	case errors.As(err, &failed) && failed.Code() == sqlite3.SQLITE_READONLY_ROLLBACK:
		err = errInterrupted
	case err != nil:
	case application != applicationID:
		err = errNoRecord
	case version > schemaVersion:
		err = fmt.Errorf("it has version %d, from a newer diskmap. This one only knows version %d, so use the newer one", version, schemaVersion)
	case version < 1:
		err = errNoRecord
	}
	if err != nil {
		_ = db.Close() // nothing was written
		return nil, fmt.Errorf("%s can't be used: %w", path, err)
	}
	return &database{db, path, st, version}, nil
}

// upgrade brings a file from an earlier diskmap to schemaVersion, all or nothing.
func (d *database) upgrade() error {
	if d.version == schemaVersion {
		return nil
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // does nothing after Commit
	for _, step := range upgrades[d.version-1:] {
		if _, err := tx.Exec(step); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.version = schemaVersion
	return nil
}

// probe refuses another program's database, and one in WAL mode. Opening either one normally could change
// it or put files next to it.
func probe(path string) error {
	db, err := connect((&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}).String())
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }() // it was only read
	var application int
	var wal bool
	err = db.QueryRow("SELECT application_id, substr(data, 19, 1) <> x'01' FROM pragma_application_id, sqlite_dbpage WHERE pgno = 1").Scan(&application, &wal)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && application != applicationID:
		return errNoRecord
	case err != nil:
		// This ignores the journal, so an unfinished change can look like damage.
		if st, errJournal := os.Lstat(path + "-journal"); errJournal == nil && st.Size() > 0 {
			return nil
		}
	case wal:
		return errors.New("something has switched it to WAL mode, which diskmap doesn't use")
	}
	return err
}

// check looks for damage in the whole file, and for moves whose files aren't those that were verified.
func (d *database) check() error {
	var found string
	err := d.QueryRow("PRAGMA quick_check(1)").Scan(&found)
	if err == nil && found != "ok" {
		err = errors.New(found)
	}
	if err == nil {
		err = d.checkFiles()
	}
	if err != nil {
		return fmt.Errorf("%s is damaged: %w", d.path, err)
	}
	return nil
}

func (d *database) checkFiles() error {
	var id string
	if err := d.QueryRow("SELECT move FROM files WHERE move NOT IN (SELECT id FROM moves WHERE verified_at IS NOT NULL) LIMIT 1").Scan(&id); err == nil {
		return fmt.Errorf("it has files of move %s, which isn't verified", id)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	all, err := d.moves()
	if err != nil {
		return err
	}
	for _, m := range all {
		if m.At[Verified] == 0 {
			continue
		}
		if sum, err := manifest(m, d.files(m.ID)); err != nil {
			return err
		} else if sum != m.Manifest {
			return fmt.Errorf("move %s or its list of files was changed", m.ID)
		}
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

// selectMoves is for scanMove. A record that is only read can still have an earlier version.
func (d *database) selectMoves() string {
	adopted, returned := "adopted", "IFNULL(returning_at, 0), IFNULL(returned_at, 0)"
	if d.version < 2 {
		adopted = "0"
	}
	if d.version < 3 {
		returned = "0, 0"
	}
	return `SELECT id, plan, entry, source, destination_name, root, destination, volume_uuid, kind, files, bytes, ` + adopted + `,
	copying_at, IFNULL(verified_at, 0), IFNULL(failed_at, 0), IFNULL(removing_at, 0), IFNULL(done_at, 0), ` + returned + `, manifest FROM moves`
}

func scanMove(row interface{ Scan(...any) error }) (m Move, err error) {
	var sum []byte
	err = row.Scan(&m.ID, &m.Plan, &m.Entry, &m.Source, &m.DestinationName, &m.Root, &m.Destination, &m.VolumeUUID, &m.Kind, &m.Files, &m.Bytes, &m.Adopted,
		&m.At[Copying], &m.At[Verified], &m.At[Failed], &m.At[Removing], &m.At[Done], &m.ReturningAt, &m.At[Returned], &sum)
	copy(m.Manifest[:], sum)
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
	rows, err := d.Query(d.selectMoves() + " ORDER BY copying_at DESC, id")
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
	now, err := scanMove(tx.QueryRow(d.selectMoves()+" WHERE id = ?", next.ID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if now != old {
		return errors.New("something else changed this move meanwhile")
	}
	if _, err := tx.Exec(`INSERT INTO moves (id, plan, entry, source, destination_name, root, destination, volume_uuid, kind, files, bytes, adopted,
			copying_at, verified_at, failed_at, removing_at, done_at, returning_at, returned_at, manifest)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?,0), NULLIF(?,0), NULLIF(?,0), NULLIF(?,0), NULLIF(?,0), NULLIF(?,0), NULLIF(?,zeroblob(32)))
		ON CONFLICT (id) DO UPDATE SET verified_at = excluded.verified_at, failed_at = excluded.failed_at,
			removing_at = excluded.removing_at, done_at = excluded.done_at,
			returning_at = excluded.returning_at, returned_at = excluded.returned_at, manifest = excluded.manifest`,
		next.ID, next.Plan, next.Entry, []byte(next.Source), next.DestinationName, []byte(next.Root), []byte(next.Destination), next.VolumeUUID, next.Kind, next.Files, next.Bytes, next.Adopted,
		next.At[Copying], next.At[Verified], next.At[Failed], next.At[Removing], next.At[Done], next.ReturningAt, next.At[Returned], next.Manifest[:]); err != nil {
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
