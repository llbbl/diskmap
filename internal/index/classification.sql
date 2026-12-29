DROP TABLE IF EXISTS classification;
DROP TABLE IF EXISTS projects;
DROP TABLE IF EXISTS dir_tags;
-- One row. Without this table, the index was never classified.
CREATE TABLE classification (
	version INTEGER NOT NULL, -- of the rules in the code and of these tables
	evaluated_at INTEGER NOT NULL,
	as_of INTEGER NOT NULL, -- ages are measured from here
	stale_days INTEGER NOT NULL,
	nas_after_days INTEGER NOT NULL,
	min_unused_size INTEGER NOT NULL
);
CREATE TABLE projects (
	dir_id INTEGER PRIMARY KEY,
	kind TEXT NOT NULL,
	last_activity INTEGER, -- unix seconds
	unknown TEXT, -- one of the Unknown constants: why there is no last_activity
	CHECK ((last_activity IS NULL) = (unknown IS NOT NULL))
);
-- No tagged folder is inside another one, except below one with the rule 'files' or the kind 'toolchain' or 'tool-data'.
CREATE TABLE dir_tags (
	dir_id INTEGER PRIMARY KEY,
	kind TEXT NOT NULL, -- one of the TagKind constants
	rule TEXT NOT NULL,
	project_dir_id INTEGER, -- NULL if no project is known to own it
	incomplete INTEGER NOT NULL, -- 1 if contents are missing, or if the index can't tell
	allocated INTEGER NOT NULL DEFAULT 0, -- of what the tag covers, like newest_mtime
	newest_mtime INTEGER
);
