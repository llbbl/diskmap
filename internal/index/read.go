package index

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// Open returns one of these, or an error that matches fs.ErrNotExist if the file is gone.
var (
	ErrIncompatible = errors.New("made by another version of diskmap, or not an index")
	ErrUnreadable   = errors.New("index can't be read")
)

// MaxPage is the largest number of entries Children returns at once.
const MaxPage = 1000

// Snapshot is a finished index in data_dir. Its path identifies it, because every index
// calls its own scan number 1.
type Snapshot struct {
	Path    string
	Current bool // the latest one published
}

const nameLayout = "index-20060102-150405.000.db"

// NameTime returns when the index at path was started, going by its name, or zero if that doesn't say.
func NameTime(path string) time.Time {
	t, err := time.ParseInLocation(nameLayout, filepath.Base(path), time.Local)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Snapshots lists the finished indexes in dataDir, newest first. None is current if
// current.db is missing or doesn't lead to one of them.
func Snapshots(dataDir string) ([]Snapshot, error) {
	if err := CheckDataDir(dataDir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	}
	latest, err := os.Readlink(filepath.Join(dataDir, current))
	if err != nil {
		latest = ""
	}
	var found []Snapshot
	for _, e := range entries {
		// The pattern leaves out ".partial", ".link", "-wal", "-shm" and "-journal" files.
		if ok, _ := filepath.Match("index-*.db", e.Name()); ok && e.Type().IsRegular() {
			found = append(found, Snapshot{Path: filepath.Join(dataDir, e.Name()), Current: e.Name() == latest})
		}
	}
	slices.Reverse(found) // the names contain the time, and ReadDir sorts by name
	return found, nil
}

// Summary describes the scan in an index. Times are zero if unknown. Its JSON is kept in files when scans are pruned.
type Summary struct {
	ID         string    `json:"id"`     // different for every scan, and "" in an index made before version 4
	Source     string    `json:"source"` // "walk" or "gdu"
	Roots      []string  `json:"roots"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Dirs       int64     `json:"dirs"`
	Files      int64     `json:"files"`
	Allocated  int64     `json:"allocated"` // an inode counts once, even if several roots have links to it
	Scope      *Scope    `json:"scope"`     // nil if the index doesn't say
	// Missing counts the folders whose contents are missing or incomplete, by reason. It is nil
	// if the index doesn't record them, as in those made before version 2, or not all of them, as
	// in those of version 2 if a file could have been excluded.
	Missing map[Reason]int64 `json:"missing"`
	// Destination is the name in the config if this is a scan of a destination, and VolumeUUID the
	// UUID that it reported, if any.
	Destination string `json:"destination,omitempty"`
	VolumeUUID  string `json:"volume_uuid,omitempty"`
}

// CheckInternal returns an error for a scan of a destination, which has nothing to classify or to
// move away.
func (s Summary) CheckInternal() error {
	if s.Destination == "" {
		return nil
	}
	return fmt.Errorf("this index is a scan of the destination %q and holds no internal files, so classify, report, files and plan can't use it", s.Destination)
}

// Reader reads one finished index. It is safe for concurrent use.
type Reader struct {
	db             *sql.DB
	summary        Summary
	reason         string // SQL for a folder's Entry.Missing
	mode           string // SQL for Entry.Mode
	path           string
	file           fs.FileInfo     // identifies the file that was at path
	classification *Classification // nil if there is none
}

// OpenFile is like Open, but returns ErrReplaced unless file is at path. Any will do if it is nil.
func OpenFile(path string, file fs.FileInfo) (*Reader, error) {
	r, err := Open(path)
	// This comes after opening, because SQLite opens the path itself. An error can be about what
	// replaced the file, such as a link.
	if replaced := CheckFile(path, file); replaced != nil && err != nil {
		return nil, replaced
	} else if err == nil && (replaced != nil || file != nil && !SameFile(file, r.file)) {
		return nil, errors.Join(ErrReplaced, r.Close())
	}
	return r, err
}

// SameFile reports whether both describe the same index. A finished one is never written to, so if its
// size or time changed, something else has put other contents in the file.
func SameFile(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// CheckFile returns ErrReplaced unless file is at path, or is nil. It doesn't follow a link.
func CheckFile(path string, file fs.FileInfo) error {
	if file == nil {
		return nil
	}
	if st, err := os.Lstat(path); err != nil || !SameFile(st, file) {
		return ErrReplaced
	}
	return nil
}

// Open opens the index at path, which must be the index itself: a link such as current.db
// could lead to another index later.
func Open(path string) (*Reader, error) {
	r, err := open(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrIncompatible) {
		return r, err
	}
	return nil, fmt.Errorf("%w: %w", ErrUnreadable, err)
}

func open(path string) (*Reader, error) {
	// A URL takes the first folder of a relative path for a host.
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	// SQLite's own error doesn't say why a file can't be opened.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	_ = f.Close()

	// A finished file never changes, it only gets replaced, so "immutable" is safe. It keeps
	// SQLite from locking the file or creating others next to it, and memory-only sorting
	// avoids temporary files.
	connector, err := sqlite.NewConnector((&url.URL{Scheme: "file", Path: path,
		RawQuery: "mode=ro&immutable=1&_pragma=temp_store(memory)"}).String())
	if err != nil {
		return nil, err
	}
	// Another connection would open whatever file has replaced this one by then.
	db := sql.OpenDB(lasting{connector})
	db.SetMaxOpenConns(1)
	r := &Reader{db: db, path: path, file: st}
	if err = r.load(); err == nil {
		err = r.loadClassification()
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%s: %w", path, err), db.Close())
	}
	return r, nil
}

// lasting opens connections that stay in use after a cancelled query. The driver's own ones
// report that they are no longer valid, and then database/sql opens the path again.
type lasting struct{ driver.Connector }

func (l lasting) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := l.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	q, ok := c.(driver.QueryerContext)
	if !ok {
		return nil, errors.Join(errors.New("the SQLite driver can't cancel queries"), c.Close())
	}
	return struct {
		driver.Conn
		driver.QueryerContext
	}{c, q}, nil
}

func (r *Reader) load() error {
	var version int
	if err := r.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 1 || version > schemaVersion {
		return fmt.Errorf("schema version %d instead of 1 to %d: %w", version, schemaVersion, ErrIncompatible)
	}
	s := &r.summary
	var started, finished sql.NullInt64
	var roots string
	err := r.db.QueryRow(`SELECT source, roots, started_at, finished_at, dirs, files,
		(SELECT IFNULL(sum(allocated), 0) FROM dirs JOIN dir_totals ON dir_id = id WHERE parent_id IS NULL)
		FROM scans`).Scan(&s.Source, &roots, &started, &finished, &s.Dirs, &s.Files, &s.Allocated)
	if err != nil {
		return err
	}
	s.StartedAt, s.FinishedAt = unixTime(started), unixTime(finished)
	if err := json.Unmarshal([]byte(roots), &s.Roots); err != nil {
		return err
	}
	if version >= 4 {
		if err := r.db.QueryRow("SELECT scan_id FROM scans").Scan(&s.ID); err != nil {
			return err
		}
	}
	r.mode = "0"
	if version >= 5 {
		r.mode = "IFNULL(mode, 0)"
		if err := r.db.QueryRow("SELECT IFNULL(destination, ''), IFNULL(volume_uuid, '') FROM scans").Scan(&s.Destination, &s.VolumeUUID); err != nil {
			return err
		}
	}
	r.reason = "''"
	if version == 1 {
		return nil
	}
	r.reason = "IFNULL((SELECT reason FROM skipped WHERE dir_id = id), '')"
	return r.loadCoverage(version)
}

func (r *Reader) loadCoverage(version int) error {
	s := &r.summary
	var exclude sql.NullString
	var oneFilesystem sql.NullBool
	if err := r.db.QueryRow("SELECT exclude, one_filesystem, allocated FROM scans").Scan(&exclude, &oneFilesystem, &s.Allocated); err != nil {
		return err
	}
	if exclude.Valid {
		s.Scope = &Scope{OneFilesystem: oneFilesystem.Bool}
		if err := json.Unmarshal([]byte(exclude.String), &s.Scope.Exclude); err != nil {
			return err
		}
	}
	rows, err := r.db.Query("SELECT reason, count(*) FROM skipped GROUP BY reason")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	s.Missing = map[Reason]int64{}
	for rows.Next() {
		var reason Reason
		var n int64
		if err := rows.Scan(&reason, &n); err != nil {
			return err
		}
		s.Missing[reason] = n
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Version 2 has a row for every excluded folder. Any other path can be a file or nothing.
	if version == 2 && s.Scope != nil && int64(len(s.Scope.Exclude)) > s.Missing[Excluded] {
		s.Missing = nil
	}
	return nil
}

func unixTime(sec sql.NullInt64) time.Time {
	if !sec.Valid {
		return time.Time{}
	}
	return time.Unix(sec.Int64, 0)
}

// Close releases the index.
func (r *Reader) Close() error { return r.db.Close() }

// Summary returns the details of the scan.
func (r *Reader) Summary() Summary { return r.summary }

// Order is how Children sorts.
type Order int

const (
	BySize Order = iota // most allocated bytes first
	ByDate              // oldest Mtime first, unknown ones last
	ByName              // by the bytes of the name, so upper case comes first
)

// Entry is a folder or a file. A folder's numbers cover everything below it.
type Entry struct {
	Dir             int64  // the folder's ID, 0 for a file
	Name            string // as stored, so it can hold control characters or invalid UTF-8
	Size, Allocated int64
	Files           int64     // files below a folder, 0 for a file
	Mtime           time.Time // for a folder, of its newest file; zero if unknown
	// Missing says why a folder's contents are missing or incomplete. If it is empty, nothing
	// is known to be missing, which means little without Summary.Missing.
	Missing Reason
	Mode    uint32 // of a file, the type bits as in S_IFMT; 0 if unknown, and only set by EachIn
}

// Children returns up to limit entries directly inside folder dir, after skipping offset of
// them; a shorter page is the last. Folder 0 holds the roots, whose names are full paths.
// The order is total, so pages never overlap or miss an entry.
func (r *Reader) Children(ctx context.Context, dir int64, by Order, offset, limit int) ([]Entry, error) {
	if offset < 0 || limit < 1 || limit > MaxPage {
		return nil, fmt.Errorf("invalid page: offset %d, limit %d", offset, limit)
	}
	order := "allocated DESC, name, id, row"
	switch by {
	case ByDate:
		order = "newest_mtime NULLS LAST, " + order
	case ByName:
		order = "name, id, row"
	}
	rows, err := r.db.QueryContext(ctx, fmt.Sprintf(childrenQuery, r.reason)+order+" LIMIT ? OFFSET ?", dir, dir, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("read folder: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var page []Entry
	for rows.Next() {
		var e Entry
		var row int64
		var mtime sql.NullInt64
		if err := rows.Scan(&e.Dir, &row, &e.Name, &e.Size, &e.Allocated, &e.Files, &mtime, &e.Missing); err != nil {
			return nil, fmt.Errorf("read folder: %w", err)
		}
		e.Mtime = unixTime(mtime)
		page = append(page, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read folder: %w", err)
	}
	return page, nil
}

const childrenQuery = `
	SELECT id, 0 AS row, name, bytes, allocated, files, newest_mtime, %s
	FROM dirs JOIN dir_totals ON dir_id = id WHERE parent_id IS NULLIF(?, 0)
	UNION ALL
	SELECT 0, rowid, name, size, allocated, 0, mtime, '' FROM files WHERE dir_id = ?
	ORDER BY `

// HasModes reports whether the index says which entries are regular files. An import and an index made
// before version 5 don't.
func (r *Reader) HasModes() bool { return r.mode != "0" && r.summary.Source != "gdu" }

// CheckModes returns an error that says what to do, unless HasModes.
func (r *Reader) CheckModes() error {
	if r.HasModes() {
		return nil
	}
	return errors.New("the current index doesn't say which entries are regular files, because an import or an earlier diskmap made it. Make a new one with \"diskmap scan\"")
}

// Replaced reports whether another file is at the path now, such as a classified copy. It is
// false if that can't be told.
func (r *Reader) Replaced() bool {
	st, err := os.Lstat(r.path)
	return err == nil && !SameFile(st, r.file)
}

// File identifies the open file for OpenFile.
func (r *Reader) File() fs.FileInfo { return r.file }

// SameScan reports whether both have the same scan, as an index and its classified copy do.
// Then folders have the same IDs. It goes by all recorded details of the scan.
func (r *Reader) SameScan(ctx context.Context, other *Reader) bool {
	a, err := scanRow(ctx, r.db)
	b, errB := scanRow(ctx, other.db)
	return err == nil && errB == nil && a == b
}

// Chain returns the IDs of the folders that lead to dir, from a root to dir itself.
func (r *Reader) Chain(ctx context.Context, dir int64) ([]int64, error) {
	var chain []int64
	if err := r.each(ctx, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		chain = append(chain, id)
		return err
	}, `WITH RECURSIVE up(id, parent) AS (
			SELECT id, parent_id FROM dirs WHERE id = ?
			UNION SELECT d.id, d.parent_id FROM up JOIN dirs d ON d.id = parent)
		SELECT id FROM up ORDER BY id`, dir); err != nil {
		return nil, fmt.Errorf("read path: %w", err)
	}
	if len(chain) == 0 {
		return nil, fmt.Errorf("folder %d is not in the index", dir)
	}
	return chain, nil
}

// Label is what a classification says about one folder. Fields are empty if they don't apply.
type Label struct {
	Tag          TagKind
	Rule         string
	Project      string    // the kind, if the folder is a project
	LastActivity time.Time // of the project, zero if Unknown is set
	Unknown      Unknown
}

// Labels returns the labels of those of the folders that have one, and none if the index is
// not classified. Toolchain and ToolData are no labels.
func (r *Reader) Labels(ctx context.Context, dirs []int64) (map[int64]Label, error) {
	labels := map[int64]Label{}
	if r.classification == nil || len(dirs) == 0 {
		return labels, nil
	}
	ids, err := json.Marshal(dirs)
	if err != nil {
		return nil, err
	}
	if err := r.each(ctx, func(rows *sql.Rows) error {
		var dir int64
		var l Label
		var last sql.NullInt64
		err := rows.Scan(&dir, &l.Tag, &l.Rule, &l.Project, &last, &l.Unknown)
		l.LastActivity = unixTime(last)
		labels[dir] = l
		return err
	}, `SELECT value, IFNULL(t.kind, ''), IFNULL(rule, ''), IFNULL(p.kind, ''), last_activity, IFNULL(unknown, '')
		FROM json_each(?) LEFT JOIN dir_tags t ON t.dir_id = value AND t.kind NOT IN (?, ?) LEFT JOIN projects p ON p.dir_id = value
		WHERE t.dir_id IS NOT NULL OR p.dir_id IS NOT NULL`, string(ids), string(Toolchain), string(ToolData)); err != nil {
		return nil, fmt.Errorf("read classification: %w", err)
	}
	return labels, nil
}

// Reclaim estimates the space that removing a selection of folders would free. Clones, snapshots
// and changes since the scan can make the real figure lower, and the index can't show them.
type Reclaim struct {
	Files       int64   // names, so every hard link counts
	Apparent    int64   // the sizes, with an inode counted once
	Allocated   int64   // the same for the space in use
	Reclaimable int64   // Allocated without the inodes that keep a link outside the selection
	Causes      []Cause // why Reclaimable is unsure, as far as the index can tell
}

// Cause is one reason for an unsure Reclaim, in the words that Unsure uses.
type Cause string

const (
	CauseNoLinkCounts Cause = "the scan doesn't say how many hard links each file has"
	CauseIncomplete   Cause = "some contents are missing from the scan" // they can add space, or a link that keeps it
	CauseNotRecorded  Cause = "the index doesn't say which contents are missing"
	CauseThin         Cause = "some files take up less space than their size, as sparse, compressed and cloud files do"
)

// Unsure says why the estimate is unsure, or returns "" if nothing is known to make it so.
func (e Reclaim) Unsure() string {
	if len(e.Causes) == 0 {
		return ""
	}
	causes := make([]string, len(e.Causes))
	for i, c := range e.Causes {
		causes[i] = string(c)
	}
	return "Unsure: " + strings.Join(causes, "; ") + "."
}

// selection is SQL for the selected folders and the inodes in them, even those with a single link
// there. The scan can store different values for links of one inode that it read at different times.
const selection = `WITH RECURSIVE sel(id) AS (
		SELECT value FROM json_each(?1)
		UNION SELECT d.id FROM sel JOIN dirs d ON d.parent_id = sel.id),
	own(id) AS (SELECT id FROM sel UNION SELECT value FROM json_each(?2)),
	links AS (SELECT dev, ino, count(*) AS n, max(nlink) AS nlink, max(size) AS size, max(allocated) AS allocated
		FROM files WHERE dir_id IN own GROUP BY dev, ino, IIF(ino IS NULL, rowid, 0))
	`

// Reclaim estimates what removing folders, with everything below them, and the files directly in
// filesOnly would free. Both are folder IDs and may overlap.
func (r *Reader) Reclaim(ctx context.Context, folders, filesOnly []int64) (Reclaim, error) {
	below, err := json.Marshal(folders)
	if err != nil {
		return Reclaim{}, err
	}
	direct, err := json.Marshal(filesOnly)
	if err != nil {
		return Reclaim{}, err
	}
	each := func(row func(*sql.Rows) error, query string) error {
		if err := r.each(ctx, row, selection+query, string(below), string(direct)); err != nil {
			return fmt.Errorf("estimate reclaimable space: %w", err)
		}
		return nil
	}
	var e Reclaim
	var uncounted, thin int64
	// An import has an inode number for hard links only, so a file without one is a single file.
	// Symlinks and tiny files can take up no blocks at all, which says nothing.
	if err := each(func(rows *sql.Rows) error {
		return rows.Scan(&e.Files, &e.Apparent, &e.Allocated, &e.Reclaimable, &uncounted, &thin)
	}, `SELECT sum(n), sum(size), sum(allocated), sum(IIF(ino IS NULL OR n >= nlink, allocated, 0)),
			sum(ino IS NOT NULL AND nlink IS NULL), sum(size > 4096 AND allocated < size)
		FROM links HAVING count(*) > 0`); err != nil {
		return Reclaim{}, err
	}
	// Without link counts, an inode is free if the selection has every link that the index knows.
	// This reads all files, so it only runs if there is such an inode.
	if uncounted > 0 {
		e.Causes = append(e.Causes, CauseNoLinkCounts)
		if err := each(func(rows *sql.Rows) error {
			var free int64
			err := rows.Scan(&free)
			e.Reclaimable += free
			return err
		}, `SELECT IFNULL(sum(l.allocated), 0) FROM links l
			JOIN (SELECT dev, ino, count(*) AS n FROM files WHERE ino IS NOT NULL AND nlink IS NULL GROUP BY dev, ino) known
			ON known.ino = l.ino AND known.dev IS l.dev AND known.n = l.n
			WHERE l.nlink IS NULL`); err != nil {
			return Reclaim{}, err
		}
	}
	if r.summary.Missing == nil {
		e.Causes = append(e.Causes, CauseNotRecorded)
	} else if err := each(func(*sql.Rows) error {
		e.Causes = append(e.Causes, CauseIncomplete)
		return nil
	}, "SELECT 1 FROM skipped WHERE dir_id IN own LIMIT 1"); err != nil {
		return Reclaim{}, err
	}
	if thin > 0 {
		e.Causes = append(e.Causes, CauseThin)
	}
	return e, nil
}
