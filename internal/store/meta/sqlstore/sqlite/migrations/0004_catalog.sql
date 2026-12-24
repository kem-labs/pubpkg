-- What is read out of an archive for the web pages. Versions published
-- before this migration have analyzed = 0 and are read again at startup.
ALTER TABLE versions ADD COLUMN example_path TEXT NOT NULL DEFAULT '';
ALTER TABLE versions ADD COLUMN license TEXT NOT NULL DEFAULT '';
ALTER TABLE versions ADD COLUMN imports TEXT NOT NULL DEFAULT ''; -- dart: libraries, space separated
ALTER TABLE versions ADD COLUMN analyzed INTEGER NOT NULL DEFAULT 0;

-- One row per package: what listings and search show, derived from the
-- package's latest version. It can be rebuilt from packages and versions.
CREATE TABLE package_index (
    id            INTEGER PRIMARY KEY, -- also the rowid in package_fts
    package       TEXT    NOT NULL UNIQUE REFERENCES packages (name) ON DELETE CASCADE,
    latest        TEXT    NOT NULL,
    description   TEXT    NOT NULL DEFAULT '',
    license       TEXT    NOT NULL DEFAULT '',
    published_at  INTEGER NOT NULL, -- when the latest version was published
    version_count INTEGER NOT NULL,
    tags          TEXT    NOT NULL DEFAULT '' -- space separated, as in package_tags
) STRICT;

CREATE TABLE package_tags (
    tag     TEXT NOT NULL,
    package TEXT NOT NULL REFERENCES package_index (package) ON DELETE CASCADE,
    PRIMARY KEY (tag, package)
) STRICT, WITHOUT ROWID;

CREATE VIRTUAL TABLE package_fts USING fts5 (package, description, readme, tokenize = 'unicode61');

-- Downloads of archives, one row per version and day.
CREATE TABLE downloads (
    package TEXT    NOT NULL,
    day     INTEGER NOT NULL, -- days since the Unix epoch, UTC
    version TEXT    NOT NULL,
    count   INTEGER NOT NULL,
    PRIMARY KEY (package, day, version)
) STRICT, WITHOUT ROWID;
