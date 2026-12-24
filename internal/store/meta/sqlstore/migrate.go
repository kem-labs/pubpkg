package sqlstore

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"
)

type migration struct {
	version int
	name    string
	sql     string
}

// loadMigrations reads the embedded files. A file is named
// "<version>_<description>.sql" and versions must be 1, 2, 3, ... with no
// gaps.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	names, err := fs.Glob(fsys, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)

	ms := make([]migration, 0, len(names))
	for i, path := range names {
		base := strings.TrimPrefix(path, "migrations/")
		prefix, _, ok := strings.Cut(base, "_")
		version, err := strconv.Atoi(prefix)
		if !ok || err != nil {
			return nil, fmt.Errorf("migration %q: name must start with a number and an underscore", base)
		}
		if version != i+1 {
			return nil, fmt.Errorf("migration %q: expected version %d", base, i+1)
		}
		body, err := fs.ReadFile(fsys, path)
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: version, name: base, sql: string(body)})
	}
	return ms, nil
}

// migrate brings the schema up to date. Each migration runs in its own
// transaction together with the row that records it.
func migrate(ctx context.Context, db *conn, ms []migration) error {
	if _, err := db.ExecContext(ctx, db.d.migrationsTable); err != nil {
		return fmt.Errorf("creating schema_migrations: %w", err)
	}

	for {
		done, err := migrateOne(ctx, db, ms)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

// migrateOne applies the next pending migration, if any. Reading the current
// version inside the write transaction keeps two processes that start at the
// same moment from applying one migration twice.
func migrateOne(ctx context.Context, db *conn, ms []migration) (done bool, err error) {
	tx, err := db.begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.raw.Rollback()

	var current int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return false, err
	}
	if current > len(ms) {
		return false, fmt.Errorf("database schema is at version %d but this build only knows up to %d; use a newer pubpkg", current, len(ms))
	}
	if current == len(ms) {
		return true, nil
	}

	m := ms[current]
	// The file is run as written: it is in the dialect's own SQL and has no
	// parameters.
	if _, err := tx.raw.ExecContext(ctx, m.sql); err != nil {
		return false, fmt.Errorf("applying migration %s: %w", m.name, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
		m.version, m.name, time.Now().UnixMicro()); err != nil {
		return false, fmt.Errorf("recording migration %s: %w", m.name, err)
	}
	return false, tx.raw.Commit()
}
