CREATE TABLE packages (
    name         TEXT    NOT NULL PRIMARY KEY,
    created_at   INTEGER NOT NULL, -- microseconds since the Unix epoch
    updated_at   INTEGER NOT NULL,
    discontinued INTEGER NOT NULL DEFAULT 0,
    replaced_by  TEXT    NOT NULL DEFAULT ''
) STRICT;

CREATE TABLE versions (
    id             INTEGER PRIMARY KEY, -- publish order
    package        TEXT    NOT NULL REFERENCES packages (name) ON DELETE CASCADE,
    version        TEXT    NOT NULL,
    canonical      TEXT    NOT NULL,
    pubspec        TEXT    NOT NULL, -- JSON object
    pubspec_yaml   TEXT    NOT NULL DEFAULT '',
    readme         TEXT    NOT NULL DEFAULT '',
    changelog      TEXT    NOT NULL DEFAULT '',
    example        TEXT    NOT NULL DEFAULT '',
    archive_sha256 TEXT    NOT NULL,
    archive_size   INTEGER NOT NULL,
    uploader       TEXT    NOT NULL DEFAULT '',
    published_at   INTEGER NOT NULL,
    retracted      INTEGER NOT NULL DEFAULT 0,
    UNIQUE (package, canonical)
) STRICT;
