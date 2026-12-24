-- Where the archive lives in the blob store.
ALTER TABLE versions ADD COLUMN archive_key TEXT NOT NULL DEFAULT '';

CREATE TABLE tokens (
    id           INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused after deletion
    name         TEXT    NOT NULL,
    owner        TEXT    NOT NULL,
    hash         TEXT    NOT NULL UNIQUE, -- hex SHA-256 of the secret
    scope        TEXT    NOT NULL,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER, -- NULL: never
    last_used_at INTEGER,
    revoked_at   INTEGER
) STRICT;

-- Archives received but not yet published.
CREATE TABLE uploads (
    id          TEXT    NOT NULL PRIMARY KEY,
    archive_key TEXT    NOT NULL, -- '' for a refused upload
    owner       TEXT    NOT NULL,
    token_id    INTEGER NOT NULL,
    size        INTEGER NOT NULL,
    sha256      TEXT    NOT NULL,
    created_at  INTEGER NOT NULL,
    done        INTEGER NOT NULL DEFAULT 0,
    package     TEXT    NOT NULL DEFAULT '',
    version     TEXT    NOT NULL DEFAULT '',
    -- Set when the upload was refused on arrival; archive_key is then empty.
    error_code    TEXT  NOT NULL DEFAULT '',
    error_message TEXT  NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX uploads_created_at ON uploads (created_at);
