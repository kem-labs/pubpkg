-- People and service accounts.
CREATE TABLE users (
    id            INTEGER PRIMARY KEY AUTOINCREMENT, -- never reused
    email         TEXT    NOT NULL UNIQUE,           -- lowercase
    name          TEXT    NOT NULL DEFAULT '',
    role          TEXT    NOT NULL DEFAULT 'member', -- 'admin' or 'member'
    source        TEXT    NOT NULL DEFAULT 'local',  -- 'local' or 'oidc'
    password_hash TEXT    NOT NULL DEFAULT '',       -- '': cannot sign in with a password
    disabled      INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    last_login_at INTEGER
) STRICT;

-- Tokens now belong to a user. Every owner of an existing token becomes one.
INSERT INTO users (email, created_at)
SELECT lower(owner), MIN(created_at) FROM tokens GROUP BY lower(owner);

ALTER TABLE tokens ADD COLUMN user_id INTEGER REFERENCES users (id) ON DELETE CASCADE;
-- A package name or pattern the token is limited to; '' means no limit.
ALTER TABLE tokens ADD COLUMN packages TEXT NOT NULL DEFAULT '';
UPDATE tokens SET user_id = (SELECT id FROM users WHERE email = lower(tokens.owner));
CREATE INDEX tokens_user_id ON tokens (user_id);

CREATE TABLE user_groups (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT    NOT NULL UNIQUE,
    created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE user_group_members (
    group_id INTEGER NOT NULL REFERENCES user_groups (id) ON DELETE CASCADE,
    user_id  INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- 'manual': added by an administrator. 'oidc': from the identity
    -- provider's group claim, and replaced at each sign-in.
    source   TEXT    NOT NULL DEFAULT 'manual',
    PRIMARY KEY (group_id, user_id)
) STRICT;
CREATE INDEX user_group_members_user ON user_group_members (user_id);

-- What a user or a group may do with the packages a pattern names.
CREATE TABLE grants (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    pattern    TEXT    NOT NULL, -- a package name, or a pattern with '*'
    user_id    INTEGER REFERENCES users (id) ON DELETE CASCADE,
    group_id   INTEGER REFERENCES user_groups (id) ON DELETE CASCADE,
    level      TEXT    NOT NULL, -- 'read', 'publish' or 'admin'
    created_at INTEGER NOT NULL,
    created_by TEXT    NOT NULL DEFAULT '',
    CHECK ((user_id IS NULL) <> (group_id IS NULL))
) STRICT;
CREATE UNIQUE INDEX grants_user ON grants (pattern, user_id) WHERE user_id IS NOT NULL;
CREATE UNIQUE INDEX grants_group ON grants (pattern, group_id) WHERE group_id IS NOT NULL;

-- Whoever published the first version of an existing package administers it.
INSERT INTO grants (pattern, user_id, level, created_at, created_by)
SELECT p.name, u.id, 'admin', p.created_at, 'migration'
FROM packages p
JOIN versions v ON v.id = (SELECT MIN(id) FROM versions WHERE package = p.name)
JOIN users u ON u.email = lower(v.uploader);

-- Browser sessions. Only a hash of the cookie value is stored.
CREATE TABLE sessions (
    id         TEXT    NOT NULL PRIMARY KEY, -- hex SHA-256 of the cookie value
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    csrf       TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX sessions_expires_at ON sessions (expires_at);

CREATE TABLE audit_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    time        INTEGER NOT NULL,
    actor       TEXT    NOT NULL, -- an email address, 'cli' or 'anonymous'
    action      TEXT    NOT NULL, -- such as 'token.create'
    target      TEXT    NOT NULL DEFAULT '',
    details     TEXT    NOT NULL DEFAULT '{}', -- JSON object
    request_id  TEXT    NOT NULL DEFAULT '',
    remote_addr TEXT    NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX audit_log_time ON audit_log (time);
