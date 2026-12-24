package sqlstore

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

//go:embed sqlite/migrations/*.sql
var sqliteFiles embed.FS

// migrationFiles holds the SQLite migrations.
var migrationFiles = mustSub(sqliteFiles, "sqlite")

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

var sqliteDialect = dialect{
	name:       "sqlite",
	greatest:   "MAX",
	like:       "LIKE", // SQLite's LIKE ignores the case of ASCII letters
	fullText:   "fts5",
	migrations: migrationFiles,
	migrationsTable: `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER NOT NULL PRIMARY KEY,
		name       TEXT    NOT NULL,
		applied_at INTEGER NOT NULL
	) STRICT`,
	isForeignKey: func(err error) bool { return strings.Contains(err.Error(), "FOREIGN KEY") },
}

// OpenSQLite opens the SQLite database at path, creating it and its parent
// directory if needed, and applies any pending schema migrations. The driver
// is pure Go, so the binary needs no C toolchain or shared library.
func OpenSQLite(ctx context.Context, path string) (*Store, error) {
	if strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("meta/sqlstore: database path %q must not contain '?' or '#'", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}

	q := url.Values{}
	// Wait for a competing writer instead of failing straight away.
	q.Add("_pragma", "busy_timeout(10000)")
	// WAL lets readers proceed while a write is in progress.
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(1)")
	// Take the write lock when a transaction begins. A transaction that reads
	// and then writes would otherwise fail with SQLITE_BUSY whenever another
	// writer got in between, and the busy timeout does not cover that case.
	q.Set("_txlock", "immediate")

	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	s, err := open(ctx, db, &sqliteDialect)
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: opening %s: %w", path, err)
	}
	return s, nil
}

// ErrNoSnapshot is returned by Snapshot on a database that pubpkg does not
// keep in a file of its own.
var ErrNoSnapshot = errors.New("meta/sqlstore: only a SQLite database can be copied to a file; back up PostgreSQL with pg_dump")

// Snapshot writes a consistent copy of a SQLite database to path, which
// must not exist. The server may be running: readers and writers carry on.
func (s *Store) Snapshot(ctx context.Context, path string) error {
	if s.d.name != "sqlite" {
		return ErrNoSnapshot
	}
	if _, err := s.db.raw.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return fmt.Errorf("meta/sqlstore: copying the database: %w", err)
	}
	return nil
}
