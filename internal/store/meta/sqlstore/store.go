// Package sqlstore implements meta.Store on a SQL database: SQLite, embedded
// in the binary, or PostgreSQL. Both run the same statements; see dialect.
package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// Store is a meta.Store backed by a SQL database.
type Store struct {
	db *conn
	d  *dialect
}

var _ meta.Store = (*Store)(nil)

// open checks the connection and applies any pending schema migrations. It
// closes db on failure.
func open(ctx context.Context, db *sql.DB, d *dialect) (*Store, error) {
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	c := &conn{raw: db, d: d}
	ms, err := loadMigrations(d.migrations)
	if err == nil {
		err = migrate(ctx, c, ms)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: c, d: d}, nil
}

// Driver names the database the store runs on: "sqlite" or "postgres".
func (s *Store) Driver() string { return s.d.name }

// Ping checks the database connection.
func (s *Store) Ping(ctx context.Context) error { return s.db.raw.PingContext(ctx) }

// Close closes the database.
func (s *Store) Close() error { return s.db.raw.Close() }

// GetPackage implements meta.Store.
func (s *Store) GetPackage(ctx context.Context, name string) (meta.Package, error) {
	return getPackage(ctx, s.db, name)
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getPackage(ctx context.Context, q queryer, name string) (meta.Package, error) {
	var (
		p                meta.Package
		created, updated int64
	)
	err := q.QueryRowContext(ctx,
		`SELECT name, created_at, updated_at, discontinued, replaced_by FROM packages WHERE name = ?`, name).
		Scan(&p.Name, &created, &updated, &p.Discontinued, &p.ReplacedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Package{}, fmt.Errorf("%w: package %q", meta.ErrNotFound, name)
	}
	if err != nil {
		return meta.Package{}, fmt.Errorf("meta/sqlstore: %w", err)
	}
	p.CreatedAt = fromMicro(created)
	p.UpdatedAt = fromMicro(updated)
	return p, nil
}

const versionColumns = `package, version, canonical, pubspec, pubspec_yaml, readme, changelog,
	example, archive_key, archive_sha256, archive_size, uploader, published_at, retracted,
	example_path, license, imports, analyzed`

// versionListColumns is versionColumns with the long text fields blanked, for
// listings that do not need them.
const versionListColumns = `package, version, canonical, pubspec, '', '', '',
	'', archive_key, archive_sha256, archive_size, uploader, published_at, retracted,
	example_path, '', imports, analyzed`

type scanner interface {
	Scan(dest ...any) error
}

func scanVersion(row scanner) (meta.Version, error) {
	var (
		v         meta.Version
		pubspec   string
		published int64
		imports   string
	)
	err := row.Scan(&v.Package, &v.Version, &v.Canonical, &pubspec, &v.PubspecYAML, &v.Readme,
		&v.Changelog, &v.Example, &v.ArchiveKey, &v.ArchiveSHA256, &v.ArchiveSize, &v.Uploader, &published, &v.Retracted,
		&v.ExamplePath, &v.License, &imports, &v.Analyzed)
	if err != nil {
		return meta.Version{}, err
	}
	if imports != "" {
		v.Imports = strings.Fields(imports)
	}
	v.Pubspec = json.RawMessage(pubspec)
	v.PublishedAt = fromMicro(published)
	return v, nil
}

// ListVersions implements meta.Store.
func (s *Store) ListVersions(ctx context.Context, name string) ([]meta.Version, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+versionListColumns+` FROM versions WHERE package = ? ORDER BY id`, name)
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	defer rows.Close()

	var versions []meta.Version
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	if len(versions) == 0 {
		// A package always has at least one version, so no rows means no
		// package. Confirm it, to give the right error either way.
		if _, err := s.GetPackage(ctx, name); err != nil {
			return nil, err
		}
	}
	return versions, nil
}

// GetVersion implements meta.Store.
func (s *Store) GetVersion(ctx context.Context, name, canonical string) (meta.Version, error) {
	v, err := scanVersion(s.db.QueryRowContext(ctx,
		`SELECT `+versionColumns+` FROM versions WHERE package = ? AND canonical = ?`, name, canonical))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Version{}, fmt.Errorf("%w: %s %s", meta.ErrNotFound, name, canonical)
	}
	if err != nil {
		return meta.Version{}, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return v, nil
}

// CreateVersion implements meta.Store.
func (s *Store) CreateVersion(ctx context.Context, v meta.Version) error {
	if err := v.Validate(); err != nil {
		return err
	}
	return s.write(ctx, func(tx *txn) error { return insertVersion(ctx, tx, v) })
}

// write runs fn in a write transaction: it waits for every other write
// transaction first, so a check followed by a write inside fn cannot race
// with another writer.
func (s *Store) write(ctx context.Context, fn func(tx *txn) error) error {
	tx, err := s.db.begin(ctx)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	defer tx.raw.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.raw.Commit(); err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	return nil
}

func insertVersion(ctx context.Context, tx *txn, v meta.Version) error {
	var exists bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM versions WHERE package = ? AND canonical = ?)`,
		v.Package, v.Canonical).Scan(&exists)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	if exists {
		return fmt.Errorf("%w: %s %s", meta.ErrVersionExists, v.Package, v.Canonical)
	}
	err = tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM deleted_versions WHERE package = ? AND canonical = ?)`,
		v.Package, v.Canonical).Scan(&exists)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	if exists {
		return fmt.Errorf("%w: %s %s", meta.ErrVersionDeleted, v.Package, v.Canonical)
	}

	published := v.PublishedAt.UnixMicro()
	_, err = tx.ExecContext(ctx,
		`INSERT INTO packages (name, created_at, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (name) DO UPDATE SET updated_at = `+tx.d.greatest+`(packages.updated_at, excluded.updated_at)`,
		v.Package, published, published)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO versions (`+versionColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.Package, v.Version, v.Canonical, string(v.Pubspec), v.PubspecYAML, v.Readme, v.Changelog,
		v.Example, v.ArchiveKey, v.ArchiveSHA256, v.ArchiveSize, v.Uploader, published, v.Retracted,
		v.ExamplePath, v.License, strings.Join(v.Imports, " "), v.Analyzed)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	return nil
}

func fromMicro(us int64) time.Time { return time.UnixMicro(us).UTC() }

// toNullMicro maps the zero time to NULL.
func toNullMicro(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UnixMicro(), Valid: true}
}

func fromNullMicro(n sql.NullInt64) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return fromMicro(n.Int64)
}
