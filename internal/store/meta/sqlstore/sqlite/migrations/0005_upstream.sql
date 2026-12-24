-- What has been fetched from the upstream repository. All of it can be
-- fetched again, so it is a cache; with upstream.offline it is all there is.

-- One row per package name that upstream was asked about.
CREATE TABLE upstream_packages (
    name       TEXT    PRIMARY KEY,
    found      INTEGER NOT NULL,            -- 0: upstream said there is no such package
    listing    BLOB,                        -- the listing as upstream sent it; NULL when not found
    etag       TEXT    NOT NULL DEFAULT '',
    fetched_at INTEGER NOT NULL,            -- when the listing was last downloaded
    checked_at INTEGER NOT NULL,            -- when upstream last confirmed it
    advisories BLOB,                        -- the advisories as upstream sent them
    advisories_checked_at INTEGER
) STRICT, WITHOUT ROWID;

-- One row per archive kept in the blob store.
CREATE TABLE upstream_archives (
    package    TEXT    NOT NULL,
    version    TEXT    NOT NULL,
    sha256     TEXT    NOT NULL,
    size       INTEGER NOT NULL,
    blob_key   TEXT    NOT NULL,
    fetched_at INTEGER NOT NULL,
    PRIMARY KEY (package, version)
) STRICT, WITHOUT ROWID;
