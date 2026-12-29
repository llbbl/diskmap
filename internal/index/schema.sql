CREATE TABLE scans (
	id INTEGER PRIMARY KEY,
	started_at INTEGER, -- unix seconds; NULL when the source doesn't record it
	finished_at INTEGER,
	roots TEXT NOT NULL, -- JSON array of paths
	source TEXT NOT NULL, -- 'walk' or 'gdu'
	dirs INTEGER NOT NULL,
	files INTEGER NOT NULL,
	exclude TEXT, -- JSON array of paths the scan left out; NULL when the source doesn't say
	one_filesystem INTEGER, -- 1 if the scan stayed on the filesystem of each root; NULL like exclude
	allocated INTEGER NOT NULL, -- can be less than the sum over the roots, if they share hard links
	scan_id TEXT NOT NULL, -- random, and the same after the index is classified again
	destination TEXT, -- the name in the config of the scanned destination; NULL for any other scan
	volume_uuid TEXT -- of that destination, empty if it reports none; NULL like destination
);
CREATE TABLE dirs (
	id INTEGER PRIMARY KEY,
	parent_id INTEGER, -- NULL for a root, whose name is its full path
	name TEXT NOT NULL,
	mtime INTEGER -- unix seconds; a gdu export has the newest time in the subtree here
);
CREATE TABLE files (
	dir_id INTEGER NOT NULL,
	name TEXT NOT NULL,
	size INTEGER NOT NULL,
	allocated INTEGER NOT NULL,
	mtime INTEGER,
	dev INTEGER, -- a gdu import has this for hard links below another mount only
	ino INTEGER, -- a gdu export has this for hard links only
	nlink INTEGER, -- a gdu export never has this
	mode INTEGER -- only the file type bits (S_IFMT); a gdu export never has this
);
-- Whole subtree. An inode's size counts once per folder; files counts every link.
CREATE TABLE dir_totals (
	dir_id INTEGER PRIMARY KEY,
	bytes INTEGER NOT NULL,
	allocated INTEGER NOT NULL,
	files INTEGER NOT NULL,
	newest_mtime INTEGER -- files only: adding or deleting a file updates its folder's own mtime
);
-- Folders whose contents are missing or incomplete. Nothing below them counts as deleted.
CREATE TABLE skipped (
	dir_id INTEGER PRIMARY KEY,
	reason TEXT NOT NULL -- one of the Reason constants
);
