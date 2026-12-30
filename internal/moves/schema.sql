PRAGMA user_version = 3;
PRAGMA application_id = 0x646d6d76; -- tells a record from any other database
-- Paths are bytes, because names don't have to be valid UTF-8. Times are unix nanoseconds.
CREATE TABLE moves (
	id TEXT PRIMARY KEY,
	plan TEXT NOT NULL CHECK (plan <> ''), -- SHA-256 of the plan file
	entry TEXT NOT NULL CHECK (entry <> ''), -- its ID in the plan
	source BLOB NOT NULL CHECK (source <> x''),
	destination_name TEXT NOT NULL,
	root BLOB NOT NULL CHECK (root <> x''),
	destination BLOB NOT NULL CHECK (destination <> x''),
	volume_uuid TEXT NOT NULL, -- empty if unknown
	kind TEXT NOT NULL CHECK (kind IN ('folder', 'files')),
	files INTEGER NOT NULL CHECK (files > 0), -- regular files only
	bytes INTEGER NOT NULL CHECK (bytes >= 0), -- of files and links
	copying_at INTEGER NOT NULL, -- when each state began, NULL if it never did
	verified_at INTEGER,
	failed_at INTEGER,
	removing_at INTEGER,
	done_at INTEGER,
	manifest BLOB CHECK (IIF(verified_at IS NULL, manifest IS NULL, length(manifest) IS 32)), -- SHA-256 of the move and its files
	adopted INTEGER NOT NULL DEFAULT 0 CHECK (adopted IN (0, 1)), -- since version 2: diskmap didn't make the copy
	-- Since version 3: when a copy back to the source began, which is no state, and when it was finished, which is one.
	returning_at INTEGER CHECK (returning_at IS NULL OR (verified_at IS NOT NULL AND failed_at IS NULL)),
	returned_at INTEGER CHECK (returned_at IS NULL OR returning_at IS NOT NULL),
	CHECK (removing_at IS NULL OR (verified_at IS NOT NULL AND failed_at IS NULL)),
	CHECK (done_at IS NULL OR removing_at IS NOT NULL)
) STRICT, WITHOUT ROWID;
CREATE TABLE files (
	move TEXT NOT NULL,
	path BLOB NOT NULL, -- below the source, or '.' for the source itself
	kind TEXT NOT NULL CHECK (kind IN ('file', 'folder', 'link')),
	size INTEGER NOT NULL CHECK (size >= 0 AND (size = 0 OR kind <> 'folder')),
	sha256 BLOB CHECK (IIF(kind = 'file', length(sha256) IS 32, sha256 IS NULL)),
	mtime INTEGER NOT NULL,
	mode INTEGER NOT NULL, -- permission bits as in st_mode
	uid INTEGER NOT NULL,
	gid INTEGER NOT NULL,
	created INTEGER, -- NULL if unknown
	target BLOB CHECK ((target IS NOT NULL) = (kind = 'link')),
	dev INTEGER NOT NULL, -- dev and ino are the same for all names of a hard link
	ino INTEGER NOT NULL,
	ctime INTEGER NOT NULL,
	lost TEXT, -- what the destination could not keep, NULL if it kept everything
	PRIMARY KEY (move, path)
) STRICT, WITHOUT ROWID;
