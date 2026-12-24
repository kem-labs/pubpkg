-- Versions that were deleted. Their numbers are never given to another
-- archive, so a lock file can never be made to point at different contents.
CREATE TABLE deleted_versions (
    package    TEXT    NOT NULL,
    canonical  TEXT    NOT NULL,
    deleted_at INTEGER NOT NULL,
    PRIMARY KEY (package, canonical)
) STRICT, WITHOUT ROWID;

-- Counts of failed sign-ins, shared by every server process.
CREATE TABLE attempts (
    key      TEXT    NOT NULL PRIMARY KEY,
    count    INTEGER NOT NULL,
    first_at INTEGER NOT NULL -- when the first attempt counted was made
) STRICT, WITHOUT ROWID;
