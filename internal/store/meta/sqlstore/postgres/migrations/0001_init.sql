-- The schema for PostgreSQL. It holds the same tables as the SQLite schema
-- at its migration 6; later changes are added to both as new migrations.
--
-- Times are microseconds since the Unix epoch, as in SQLite. Names that
-- listings are ordered by use the "C" collation, so that both databases put
-- them in the same order whatever the locale of the server.

CREATE TABLE packages (
    name         TEXT    COLLATE "C" NOT NULL PRIMARY KEY,
    created_at   BIGINT  NOT NULL,
    updated_at   BIGINT  NOT NULL,
    discontinued BOOLEAN NOT NULL DEFAULT FALSE,
    replaced_by  TEXT    NOT NULL DEFAULT ''
);

CREATE TABLE versions (
    id             BIGINT  GENERATED ALWAYS AS IDENTITY PRIMARY KEY, -- publish order
    package        TEXT    COLLATE "C" NOT NULL REFERENCES packages (name) ON DELETE CASCADE,
    version        TEXT    NOT NULL,
    canonical      TEXT    NOT NULL,
    pubspec        TEXT    NOT NULL, -- JSON object
    pubspec_yaml   TEXT    NOT NULL DEFAULT '',
    readme         TEXT    NOT NULL DEFAULT '',
    changelog      TEXT    NOT NULL DEFAULT '',
    example        TEXT    NOT NULL DEFAULT '',
    archive_key    TEXT    NOT NULL DEFAULT '',
    archive_sha256 TEXT    NOT NULL,
    archive_size   BIGINT  NOT NULL,
    uploader       TEXT    NOT NULL DEFAULT '',
    published_at   BIGINT  NOT NULL,
    retracted      BOOLEAN NOT NULL DEFAULT FALSE,
    example_path   TEXT    NOT NULL DEFAULT '',
    license        TEXT    NOT NULL DEFAULT '',
    imports        TEXT    NOT NULL DEFAULT '', -- dart: libraries, space separated
    analyzed       BOOLEAN NOT NULL DEFAULT FALSE,
    UNIQUE (package, canonical)
);
CREATE INDEX versions_unanalyzed ON versions (id) WHERE NOT analyzed;

CREATE TABLE deleted_versions (
    package    TEXT   COLLATE "C" NOT NULL,
    canonical  TEXT   NOT NULL,
    deleted_at BIGINT NOT NULL,
    PRIMARY KEY (package, canonical)
);

CREATE TABLE users (
    id            BIGINT  GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    email         TEXT    COLLATE "C" NOT NULL UNIQUE, -- lowercase
    name          TEXT    NOT NULL DEFAULT '',
    role          TEXT    NOT NULL DEFAULT 'member',
    source        TEXT    NOT NULL DEFAULT 'local',
    password_hash TEXT    NOT NULL DEFAULT '',
    disabled      BOOLEAN NOT NULL DEFAULT FALSE,
    created_at    BIGINT  NOT NULL,
    last_login_at BIGINT
);

CREATE TABLE tokens (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name         TEXT   NOT NULL,
    owner        TEXT   NOT NULL,
    hash         TEXT   NOT NULL UNIQUE, -- hex SHA-256 of the secret
    scope        TEXT   NOT NULL,
    created_at   BIGINT NOT NULL,
    expires_at   BIGINT, -- NULL: never
    last_used_at BIGINT,
    revoked_at   BIGINT,
    user_id      BIGINT REFERENCES users (id) ON DELETE CASCADE,
    packages     TEXT   NOT NULL DEFAULT ''
);
CREATE INDEX tokens_user_id ON tokens (user_id);

CREATE TABLE uploads (
    id            TEXT    NOT NULL PRIMARY KEY,
    archive_key   TEXT    NOT NULL,
    owner         TEXT    NOT NULL,
    token_id      BIGINT  NOT NULL,
    size          BIGINT  NOT NULL,
    sha256        TEXT    NOT NULL,
    created_at    BIGINT  NOT NULL,
    done          BOOLEAN NOT NULL DEFAULT FALSE,
    package       TEXT    NOT NULL DEFAULT '',
    version       TEXT    NOT NULL DEFAULT '',
    error_code    TEXT    NOT NULL DEFAULT '',
    error_message TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX uploads_created_at ON uploads (created_at);

CREATE TABLE user_groups (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       TEXT   COLLATE "C" NOT NULL UNIQUE,
    created_at BIGINT NOT NULL
);

CREATE TABLE user_group_members (
    group_id BIGINT NOT NULL REFERENCES user_groups (id) ON DELETE CASCADE,
    user_id  BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    source   TEXT   NOT NULL DEFAULT 'manual',
    PRIMARY KEY (group_id, user_id)
);
CREATE INDEX user_group_members_user ON user_group_members (user_id);

CREATE TABLE grants (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    pattern    TEXT   COLLATE "C" NOT NULL,
    user_id    BIGINT REFERENCES users (id) ON DELETE CASCADE,
    group_id   BIGINT REFERENCES user_groups (id) ON DELETE CASCADE,
    level      TEXT   NOT NULL,
    created_at BIGINT NOT NULL,
    created_by TEXT   NOT NULL DEFAULT '',
    CHECK ((user_id IS NULL) <> (group_id IS NULL))
);
CREATE UNIQUE INDEX grants_user ON grants (pattern, user_id) WHERE user_id IS NOT NULL;
CREATE UNIQUE INDEX grants_group ON grants (pattern, group_id) WHERE group_id IS NOT NULL;

CREATE TABLE sessions (
    id         TEXT   NOT NULL PRIMARY KEY, -- hex SHA-256 of the cookie value
    user_id    BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    csrf       TEXT   NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL
);
CREATE INDEX sessions_expires_at ON sessions (expires_at);

CREATE TABLE audit_log (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    time        BIGINT NOT NULL,
    actor       TEXT   NOT NULL,
    action      TEXT   NOT NULL,
    target      TEXT   NOT NULL DEFAULT '',
    details     TEXT   NOT NULL DEFAULT '{}', -- JSON object
    request_id  TEXT   NOT NULL DEFAULT '',
    remote_addr TEXT   NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_time ON audit_log (time);

-- One row per package: what listings and search show. It can be rebuilt
-- from packages and versions.
CREATE TABLE package_index (
    id            BIGINT   GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    package       TEXT     COLLATE "C" NOT NULL UNIQUE REFERENCES packages (name) ON DELETE CASCADE,
    latest        TEXT     NOT NULL,
    description   TEXT     NOT NULL DEFAULT '',
    license       TEXT     NOT NULL DEFAULT '',
    published_at  BIGINT   NOT NULL,
    version_count INTEGER  NOT NULL,
    tags          TEXT     NOT NULL DEFAULT '',
    -- The words of the name (weight A), the description (B) and the README (C).
    search        TSVECTOR NOT NULL DEFAULT ''
);
CREATE INDEX package_index_search ON package_index USING GIN (search);

CREATE TABLE package_tags (
    tag     TEXT NOT NULL,
    package TEXT COLLATE "C" NOT NULL REFERENCES package_index (package) ON DELETE CASCADE,
    PRIMARY KEY (tag, package)
);

CREATE TABLE downloads (
    package TEXT    COLLATE "C" NOT NULL,
    day     INTEGER NOT NULL, -- days since the Unix epoch, UTC
    version TEXT    NOT NULL,
    count   BIGINT  NOT NULL,
    PRIMARY KEY (package, day, version)
);

CREATE TABLE upstream_packages (
    name       TEXT    COLLATE "C" PRIMARY KEY,
    found      BOOLEAN NOT NULL,
    listing    BYTEA,
    etag       TEXT    NOT NULL DEFAULT '',
    fetched_at BIGINT  NOT NULL,
    checked_at BIGINT  NOT NULL,
    advisories BYTEA,
    advisories_checked_at BIGINT
);

CREATE TABLE upstream_archives (
    package    TEXT   COLLATE "C" NOT NULL,
    version    TEXT   COLLATE "C" NOT NULL,
    sha256     TEXT   NOT NULL,
    size       BIGINT NOT NULL,
    blob_key   TEXT   NOT NULL,
    fetched_at BIGINT NOT NULL,
    PRIMARY KEY (package, version)
);

CREATE TABLE attempts (
    key      TEXT    NOT NULL PRIMARY KEY,
    count    INTEGER NOT NULL,
    first_at BIGINT  NOT NULL
);
