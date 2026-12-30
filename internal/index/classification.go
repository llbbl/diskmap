package index

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
)

//go:embed classification.sql
var classificationSchema string

const classificationVersion = 3

// ErrUnclassified means that an index has no classification this version can read.
var ErrUnclassified = errors.New("the index is not classified yet")

// Classification says how and when the projects and tags of an index were derived.
type Classification struct {
	EvaluatedAt time.Time
	// AsOf is the end of the scan, or EvaluatedAt if that is earlier or the end is unknown.
	// Ages are measured from here, because nothing is known about what happened after a scan.
	AsOf  time.Time
	Rules config.Rules
}

// Stale reports whether p was idle for longer than the rules allow. It is false if the
// activity is unknown.
func (c Classification) Stale(p Project) bool {
	return p.Unknown == "" && c.Older(p.LastActivity, c.Rules.StaleDays)
}

// Older reports whether t is more than days before AsOf. Exactly that long is not.
func (c Classification) Older(t time.Time, days int64) bool {
	idle := c.AsOf.Unix() - t.Unix()
	return idle > 0 && (idle-1)/(24*60*60) >= days
}

// Unknown says why the last activity of a project is unknown.
type Unknown string

const (
	NotRecorded Unknown = "not-recorded" // the index lacks the end of the scan, or which contents are missing
	Incomplete  Unknown = "incomplete"   // some contents are missing
	Enclosed    Unknown = "enclosed"     // a repository above the scanned folder could own it
	Undated     Unknown = "undated"      // no file has a usable time
)

// Project is a folder with source code. A repository is one project with all its members.
type Project struct {
	Dir          int64
	Kind         string
	LastActivity time.Time // zero if Unknown is set
	Unknown      Unknown

	// Read from the index, and ignored when storing.
	Path      string
	Allocated int64
}

// TagKind says what a tagged folder holds.
type TagKind string

const (
	BuildOutput  TagKind = "build"
	ToolCache    TagKind = "cache"
	UserData     TagKind = "user"
	ManualReview TagKind = "review"

	// Only an inventory shows these two. Unlike other kinds, they can have folders with tags inside.
	Toolchain TagKind = "toolchain" // one installed version
	ToolData  TagKind = "tool-data" // of a developer tool, and not known to be only a cache
)

// OwnFiles is the rule of a user data or cache folder that also has other things below it. The tag
// covers only the files directly inside it; its other folders have tags of their own.
const OwnFiles = "files"

// Tag classifies a folder with everything below it, unless its rule is OwnFiles.
type Tag struct {
	Dir     int64
	Kind    TagKind
	Rule    string
	Project int64 // the folder of the project that owns it, 0 if unknown
	// Incomplete means that contents are missing, or that the index can't tell. The size and
	// time are then no proof of how large or old the folder is.
	Incomplete bool

	// Read from the index, and ignored when storing. They cover what the tag does.
	Path      string
	Allocated int64
	Mtime     time.Time // of the newest file, zero if unknown
}

func (r *Reader) loadClassification() error {
	var version int
	if err := r.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'classification'").Scan(&version); err != nil || version == 0 {
		return err
	}
	if err := r.db.QueryRow("SELECT version FROM classification").Scan(&version); err != nil {
		return err
	}
	if version != classificationVersion {
		return nil
	}
	var c Classification
	var evaluated, asOf int64
	if err := r.db.QueryRow("SELECT evaluated_at, as_of, stale_days, nas_after_days, min_unused_size FROM classification").
		Scan(&evaluated, &asOf, &c.Rules.StaleDays, &c.Rules.NASAfterDays, &c.Rules.MinUnusedSize); err != nil {
		return err
	}
	c.EvaluatedAt, c.AsOf = time.Unix(evaluated, 0), time.Unix(asOf, 0)
	r.classification = &c
	return nil
}

// Classification returns ErrUnclassified if the index has none, which is not the same as one
// that found nothing.
func (r *Reader) Classification() (Classification, error) {
	if r.classification == nil {
		return Classification{}, ErrUnclassified
	}
	return *r.classification, nil
}

// pathOf is SQL for the full path of the folder dir_id.
const pathOf = `(WITH RECURSIVE up(parent, path) AS (
		SELECT parent_id, name FROM dirs WHERE id = page.dir_id
		UNION ALL SELECT d.parent_id, rtrim(d.name, '/') || '/' || path FROM up JOIN dirs d ON d.id = parent)
	SELECT path FROM up WHERE parent IS NULL)`

// Projects returns up to limit projects, the longest idle first and unknown activity last,
// after skipping offset of them. A shorter page is the last.
func (r *Reader) Projects(ctx context.Context, offset, limit int) ([]Project, error) {
	return classified(ctx, r, func(rows *sql.Rows) (p Project, err error) {
		var last sql.NullInt64
		err = rows.Scan(&p.Dir, &p.Kind, &last, &p.Unknown, &p.Allocated, &p.Path)
		p.LastActivity = unixTime(last)
		return p, err
	}, `SELECT *, `+pathOf+` FROM (
			SELECT dir_id, kind, last_activity, IFNULL(unknown, ''), allocated
			FROM projects JOIN dir_totals USING (dir_id)
			ORDER BY last_activity IS NULL, last_activity, dir_id LIMIT ? OFFSET ?) page
		ORDER BY last_activity IS NULL, last_activity, dir_id`, offset, limit)
}

// Tags returns up to limit folders of one kind, the largest first, after skipping offset of
// them. A shorter page is the last.
func (r *Reader) Tags(ctx context.Context, kind TagKind, offset, limit int) ([]Tag, error) {
	return classified(ctx, r, func(rows *sql.Rows) (t Tag, err error) {
		var newest sql.NullInt64
		err = rows.Scan(&t.Dir, &t.Kind, &t.Rule, &t.Project, &t.Incomplete, &t.Allocated, &newest, &t.Path)
		t.Mtime = unixTime(newest)
		return t, err
	}, `SELECT *, `+pathOf+` FROM (
			SELECT dir_id, kind, rule, IFNULL(project_dir_id, 0), incomplete, allocated, newest_mtime
			FROM dir_tags WHERE kind = ?
			ORDER BY allocated DESC, dir_id LIMIT ? OFFSET ?) page
		ORDER BY allocated DESC, dir_id`, offset, limit, kind)
}

// Path returns the full path of folder dir.
func (r *Reader) Path(ctx context.Context, dir int64) (string, error) {
	var path sql.NullString
	if err := r.db.QueryRowContext(ctx, "SELECT "+pathOf+" FROM (SELECT ? AS dir_id) page", dir).Scan(&path); err != nil {
		return "", fmt.Errorf("read path: %w", err)
	}
	if !path.Valid {
		return "", fmt.Errorf("folder %d is not in the index", dir)
	}
	return path.String, nil
}

func classified[T any](ctx context.Context, r *Reader, scan func(*sql.Rows) (T, error), query string, offset, limit int, args ...any) ([]T, error) {
	if r.classification == nil {
		return nil, ErrUnclassified
	}
	if offset < 0 || limit < 1 || limit > MaxPage {
		return nil, fmt.Errorf("invalid page: offset %d, limit %d", offset, limit)
	}
	var page []T
	err := r.each(ctx, func(rows *sql.Rows) error {
		row, err := scan(rows)
		page = append(page, row)
		return err
	}, query, append(args, limit, offset)...)
	if err != nil {
		return nil, fmt.Errorf("read classification: %w", err)
	}
	return page, nil
}

// each calls row for every row. row must not use the Reader, which has only one connection.
func (r *Reader) each(ctx context.Context, row func(*sql.Rows) error, query string, args ...any) error {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// EachDir calls fn for every folder, parents first. The parent of a root is 0. As in the other
// Each methods, fn must not use the Reader.
func (r *Reader) EachDir(ctx context.Context, fn func(id, parent int64, name string) error) error {
	var id, parent int64
	var name string
	return r.each(ctx, func(rows *sql.Rows) error {
		if err := rows.Scan(&id, &parent, &name); err != nil {
			return err
		}
		return fn(id, parent, name)
	}, "SELECT id, IFNULL(parent_id, 0), name FROM dirs ORDER BY id")
}

// EachFile calls fn for every file. The time is 0 if unknown. The name is empty unless it is
// one of names, because creating a string for each of millions of files is slow.
func (r *Reader) EachFile(ctx context.Context, names []string, anyCase bool, fn func(dir, mtime int64, name string) error) error {
	args := make([]any, len(names))
	for i, name := range names {
		args[i] = name
	}
	collate := ""
	if anyCase {
		collate = "COLLATE NOCASE"
	}
	var dir, mtime int64
	var name string
	return r.each(ctx, func(rows *sql.Rows) error {
		if err := rows.Scan(&dir, &mtime, &name); err != nil {
			return err
		}
		return fn(dir, mtime, name)
	}, fmt.Sprintf("SELECT dir_id, IFNULL(mtime, 0), CASE WHEN name %s IN (?%s) THEN name ELSE '' END FROM files",
		collate, strings.Repeat(", ?", len(names)-1)), args...)
}

// EachTotal calls fn for every folder, parents first, with what is allocated below it and the
// time of its newest file. The parent of a root is 0, and so is an unknown time.
func (r *Reader) EachTotal(ctx context.Context, fn func(id, parent int64, name string, allocated, newest int64) error) error {
	var id, parent, allocated, newest int64
	var name string
	return r.each(ctx, func(rows *sql.Rows) error {
		if err := rows.Scan(&id, &parent, &name, &allocated, &newest); err != nil {
			return err
		}
		return fn(id, parent, name, allocated, newest)
	}, "SELECT id, IFNULL(parent_id, 0), name, allocated, IFNULL(newest_mtime, 0) FROM dirs JOIN dir_totals ON dir_id = id ORDER BY id")
}

// EachOwn calls fn with what the files directly in a folder allocate. Folders without files are
// left out. fn can be called again for a folder with a correction to add, which makes several
// hard links in it count once. conflict means that the scan found different sizes for these links,
// so the folder's stored total can contain another one of them.
func (r *Reader) EachOwn(ctx context.Context, fn func(dir, allocated int64, conflict bool) error) error {
	var dir, allocated int64
	var conflict bool
	return r.each(ctx, func(rows *sql.Rows) error {
		if err := rows.Scan(&dir, &allocated, &conflict); err != nil {
			return err
		}
		return fn(dir, allocated, conflict)
	}, `SELECT dir_id, sum(allocated), 0 FROM files GROUP BY dir_id
		UNION ALL
		SELECT dir_id, max(allocated) - sum(allocated), min(allocated) <> max(allocated) FROM files
		WHERE ino IS NOT NULL AND nlink IS NOT 1 GROUP BY dir_id, dev, ino HAVING count(*) > 1`)
}

// EachName calls fn with the name of every file. fn must not keep the name.
func (r *Reader) EachName(ctx context.Context, fn func(dir int64, name []byte) error) error {
	var dir int64
	var name sql.RawBytes
	return r.each(ctx, func(rows *sql.Rows) error {
		if err := rows.Scan(&dir, &name); err != nil {
			return err
		}
		return fn(dir, name)
	}, "SELECT dir_id, name FROM files")
}

// EachIn calls fn for every folder and file directly in folder dir, in no fixed order. Folder 0 holds the
// roots, whose names are full paths. A folder only has its ID, its name and Missing, without totals.
func (r *Reader) EachIn(ctx context.Context, dir int64, fn func(Entry) error) error {
	return r.each(ctx, func(rows *sql.Rows) error {
		var e Entry
		var mtime sql.NullInt64
		if err := rows.Scan(&e.Dir, &e.Name, &e.Size, &mtime, &e.Mode, &e.Missing); err != nil {
			return err
		}
		e.Mtime = unixTime(mtime)
		return fn(e)
	}, fmt.Sprintf(`SELECT id, name, 0, NULL, 0, %s FROM dirs WHERE parent_id IS NULLIF(?, 0)
		UNION ALL
		SELECT 0, name, size, mtime, %s, '' FROM files WHERE dir_id = ?`, r.reason, r.mode), dir, dir)
}

// Sized is a regular file whose size at least one other regular file has too.
type Sized struct {
	Dir, Size int64
	Name      string
	Dev, Ino  uint64 // Ino is 0 if unknown
	Mtime     int64  // in seconds
}

// EachSameSize calls fn for every regular file with a recorded time and at least that many bytes whose size occurs
// more than once, the largest first. Hard links are separate files here, and come one after the other.
// It covers what is below folders, or everything if there are none.
func (r *Reader) EachSameSize(ctx context.Context, folders []int64, least int64, fn func(Sized) error) error {
	from, args, err := below(folders, "size >= ? AND mtime IS NOT NULL", least)
	if err != nil {
		return err
	}
	return r.each(ctx, func(rows *sql.Rows) error {
		var f Sized
		var dev, ino int64 // SQLite has no unsigned integers
		if err := rows.Scan(&f.Dir, &f.Name, &f.Size, &dev, &ino, &f.Mtime); err != nil {
			return err
		}
		f.Dev, f.Ino = uint64(dev), uint64(ino)
		return fn(f)
	}, "SELECT dir_id, name, size, IFNULL(dev, 0), IFNULL(ino, 0), mtime "+from+
		" AND size IN (SELECT size "+from+" GROUP BY size HAVING count(*) > 1) ORDER BY size DESC, dev, ino, dir_id, name", append(args, args...)...)
}

// EmptyFiles counts the regular files without contents below folders, or all if there are none. An inode
// counts once.
func (r *Reader) EmptyFiles(ctx context.Context, folders []int64) (n int64, err error) {
	from, args, err := below(folders, "size = 0")
	if err != nil {
		return 0, err
	}
	err = r.each(ctx, func(rows *sql.Rows) error { return rows.Scan(&n) },
		"SELECT count(*) FROM (SELECT 1 "+from+" GROUP BY dev, ino, IIF(ino IS NULL, rowid, 0))", args...)
	return n, err
}

// below is SQL for the regular files below folders that match a condition.
func below(folders []int64, where string, args ...any) (string, []any, error) {
	from := fmt.Sprintf("FROM files WHERE mode = %d AND %s", unix.S_IFREG, where)
	if len(folders) == 0 {
		return from, args, nil
	}
	ids, err := json.Marshal(folders)
	if err != nil {
		return "", nil, err
	}
	return from + ` AND dir_id IN (WITH RECURSIVE sel(id) AS (SELECT value FROM json_each(?)
		UNION SELECT d.id FROM sel JOIN dirs d ON d.parent_id = sel.id) SELECT id FROM sel)`, append(args, string(ids)), nil
}

// EachUnusual calls fn for every file without a time, with several hard links, larger than
// large bytes or called .git. Only the last two have their name, and only a linked one an Ino.
func (r *Reader) EachUnusual(ctx context.Context, large int64, fn func(File) error) error {
	return r.each(ctx, func(rows *sql.Rows) error {
		var f File
		var dev, ino int64 // SQLite has no unsigned integers
		if err := rows.Scan(&f.Dir, &f.Name, &f.Size, &f.Allocated, &f.Mtime, &dev, &ino); err != nil {
			return err
		}
		f.Dev, f.Ino = uint64(dev), uint64(ino)
		return fn(f)
	}, `SELECT dir_id, IIF(size > ?1 OR name = '.git' COLLATE NOCASE, name, ''), size, allocated, IFNULL(mtime, 0), IFNULL(dev, 0), IIF(nlink IS NOT 1, IFNULL(ino, 0), 0)
		FROM files WHERE size > ?1 OR mtime IS NULL OR (ino IS NOT NULL AND nlink IS NOT 1) OR name = '.git' COLLATE NOCASE`, large)
}

// EachMissing calls fn for every folder whose contents are missing or incomplete. If only files
// directly in it are missing, they have one of names. Otherwise names is nil, and anything can
// be. Without Summary.Missing there are no such folders, which says nothing.
func (r *Reader) EachMissing(ctx context.Context, fn func(dir int64, reason Reason, names []string) error) error {
	if r.summary.Missing == nil {
		return nil
	}
	var dir int64
	var reason Reason
	var path string
	return r.each(ctx, func(rows *sql.Rows) error {
		if err := rows.Scan(&dir, &reason, &path); err != nil {
			return err
		}
		if reason != ExcludedFiles {
			return fn(dir, reason, nil)
		}
		return fn(dir, reason, r.excludedIn(path))
	}, "SELECT dir_id, reason, IIF(reason = ?, "+pathOf+", '') FROM skipped page", string(ExcludedFiles))
}

// excludedIn returns the names of the excluded paths directly in a folder, or of all if none
// seems to be, because a folder can have a second path. The result is nil without any.
func (r *Reader) excludedIn(folder string) (names []string) {
	if r.summary.Scope == nil {
		return nil
	}
	short := func(path string) string {
		if rest, ok := strings.CutPrefix(path, DataVolume+"/"); ok {
			return "/" + rest
		}
		return path
	}
	var all []string
	for _, path := range r.summary.Scope.Exclude {
		all = append(all, filepath.Base(path))
		if short(filepath.Dir(path)) == short(folder) {
			names = append(names, filepath.Base(path))
		}
	}
	if names == nil {
		return all
	}
	return names
}

// DataVolume is where macOS has a second path for most folders.
const DataVolume = "/System/Volumes/Data"

// Classify stores a classification in the index and replaces an earlier one. It changes a copy
// and renames it over the index, because open readers, this one too, rely on a file that never
// changes. On error or if ctx is cancelled, the index stays as it was.
func (r *Reader) Classify(ctx context.Context, c Classification, projects []Project, tags []Tag) (err error) {
	// The folder keeps the copy and all that SQLite may put next to it private and in one place.
	dir, err := os.MkdirTemp(filepath.Dir(r.path), filepath.Base(r.path)+".partial-")
	if err != nil {
		return fmt.Errorf("copy index: %w", err)
	}
	defer func() {
		// After the rename an error here would hide that the classification is stored.
		if removed := os.RemoveAll(dir); err != nil {
			err = errors.Join(err, removed)
		}
	}()
	path := filepath.Join(dir, "index.db")
	if err := r.copyTo(ctx, path); err != nil {
		return fmt.Errorf("copy index: %w", err)
	}
	scan, err := scanRow(ctx, r.db)
	if err != nil {
		return fmt.Errorf("read index: %w", err)
	}
	if err := writeClassification(ctx, path, scan, c, projects, tags); err != nil {
		return fmt.Errorf("write classification: %w", err)
	}
	return r.replace(ctx, path)
}

func (r *Reader) copyTo(ctx context.Context, path string) (err error) {
	from, err := os.Open(r.path)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	// Another file can be at the path for a moment, and replace only sees what is there later.
	if st, err := from.Stat(); err != nil {
		return err
	} else if !SameFile(st, r.file) {
		return ErrReplaced
	}
	to, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, to.Close()) }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.CopyN(to, from, 64<<20); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// tagTotals fills in what each tag covers. Several hard links to a file in one folder count once.
const tagTotals = `
	UPDATE dir_tags SET allocated = t.allocated, newest_mtime = t.newest_mtime
	FROM dir_totals t WHERE t.dir_id = dir_tags.dir_id;
	UPDATE dir_tags SET allocated = own.allocated, newest_mtime = own.newest_mtime
	FROM (SELECT dir_id, sum(allocated) AS allocated, max(mtime) AS newest_mtime
		FROM (SELECT dir_id, max(f.allocated) AS allocated, max(mtime) AS mtime,
				ino IS NOT NULL AND nlink IS NOT 1 AS linked
			FROM dir_tags JOIN files f USING (dir_id) WHERE rule = ?
			GROUP BY dir_id, linked, IIF(linked, dev, 0), IIF(linked, ino, f.rowid))
		GROUP BY dir_id) own
	WHERE own.dir_id = dir_tags.dir_id`

// scanRow returns all details of the scan as text, to tell the scans of two files apart.
func scanRow(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (string, error) {
	rows, err := db.QueryContext(ctx, "SELECT * FROM scans")
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return "", err
	}
	values, into := make([]sql.NullString, len(columns)), make([]any, len(columns))
	for i := range values {
		into[i] = &values[i]
	}
	if !rows.Next() {
		return "", errors.Join(errors.New("the index has no scan"), rows.Err())
	}
	err = rows.Scan(into...)
	return fmt.Sprint(values), err
}

func writeClassification(ctx context.Context, path, scan string, c Classification, projects []Project, tags []Tag) (err error) {
	// Nobody else opens the copy, so it needs neither a journal on disk nor syncing before replace.
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path,
		RawQuery: "mode=rw&_pragma=journal_mode(memory)&_pragma=synchronous(off)"}).String())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // does nothing after a commit
	// SQLite opened the index by its path, a moment after r.file was read from there.
	if copied, err := scanRow(ctx, tx); err != nil {
		return err
	} else if copied != scan {
		return ErrReplaced
	}
	if _, err := tx.ExecContext(ctx, classificationSchema); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO classification VALUES (?, ?, ?, ?, ?, ?)", classificationVersion,
		c.EvaluatedAt.Unix(), c.AsOf.Unix(), c.Rules.StaleDays, c.Rules.NASAfterDays, int64(c.Rules.MinUnusedSize)); err != nil {
		return err
	}
	add, err := tx.PrepareContext(ctx, "INSERT INTO projects VALUES (?, ?, ?, NULLIF(?, ''))")
	if err != nil {
		return err
	}
	for _, p := range projects {
		last := sql.NullInt64{Int64: p.LastActivity.Unix(), Valid: p.Unknown == ""}
		if _, err := add.ExecContext(ctx, p.Dir, p.Kind, last, string(p.Unknown)); err != nil {
			return err
		}
	}
	if add, err = tx.PrepareContext(ctx, "INSERT INTO dir_tags (dir_id, kind, rule, project_dir_id, incomplete) VALUES (?, ?, ?, NULLIF(?, 0), ?)"); err != nil {
		return err
	}
	for _, t := range tags {
		if _, err := add.ExecContext(ctx, t.Dir, string(t.Kind), t.Rule, t.Project, t.Incomplete); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, tagTotals, OwnFiles); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrReplaced means that the path of an index leads to another file now, or to none.
var ErrReplaced = errors.New("the index was deleted or replaced in the meantime, such as by another classification")

// replace renames the finished copy over the index.
func (r *Reader) replace(ctx context.Context, path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	// Some filesystems have no owners or permissions to change, and there both files look the same.
	st, err := f.Stat()
	if err == nil {
		was, is := r.file.Sys().(*syscall.Stat_t), st.Sys().(*syscall.Stat_t)
		if was.Uid != is.Uid || was.Gid != is.Gid {
			err = f.Chown(int(was.Uid), int(was.Gid))
		}
	}
	if mode := r.file.Mode().Perm(); err == nil && st.Mode().Perm() != mode {
		err = f.Chmod(mode)
	}
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	unlock, err := LockDir(filepath.Dir(r.path))
	if err != nil {
		return err
	}
	defer unlock()
	if st, err := os.Lstat(r.path); err != nil && !os.IsNotExist(err) {
		return err
	} else if err != nil || !SameFile(st, r.file) {
		return ErrReplaced
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(path, r.path)
}

// LockDir keeps other diskmap processes from publishing in dir until unlock is called.
func LockDir(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return nil, errors.Join(fmt.Errorf("lock data_dir: %w", err), f.Close())
	}
	return func() { _ = f.Close() }, nil
}
