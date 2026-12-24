-- Requests of "pubpkg login" that wait for someone to approve them in a
-- browser. device_hash is the hash of the secret the waiting command holds;
-- user_code is what the person types or follows a link with.
CREATE TABLE device_requests (
    device_hash TEXT    NOT NULL PRIMARY KEY,
    user_code   TEXT    NOT NULL UNIQUE,
    client      TEXT    NOT NULL DEFAULT '',
    status      TEXT    NOT NULL DEFAULT 'pending', -- pending, approved, denied
    user_id     INTEGER,
    scope       TEXT    NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL
);
