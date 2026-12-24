package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// touchPackage moves a package's time of last change forward.
func touchPackage(ctx context.Context, tx *txn, name string, at time.Time) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE packages SET updated_at = `+tx.d.greatest+`(updated_at, ?) WHERE name = ?`, at.UnixMicro(), name)
	return err
}

// SetRetracted implements meta.Store.
func (s *Store) SetRetracted(ctx context.Context, pkg, canonical string, retracted bool, at time.Time) error {
	return s.write(ctx, func(tx *txn) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE versions SET retracted = ? WHERE package = ? AND canonical = ?`, retracted, pkg, canonical)
		if err != nil {
			return wrap(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: %s %s", meta.ErrNotFound, pkg, canonical)
		}
		if err := touchPackage(ctx, tx, pkg, at); err != nil {
			return wrap(err)
		}
		return nil
	})
}

// SetDiscontinued implements meta.Store.
func (s *Store) SetDiscontinued(ctx context.Context, pkg string, discontinued bool, replacedBy string, at time.Time) error {
	if !discontinued {
		replacedBy = ""
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE packages SET discontinued = ?, replaced_by = ?, updated_at = `+s.d.greatest+`(updated_at, ?) WHERE name = ?`,
		discontinued, replacedBy, at.UnixMicro(), pkg)
	if err != nil {
		return wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: package %q", meta.ErrNotFound, pkg)
	}
	return nil
}

// DeleteVersion implements meta.Store.
func (s *Store) DeleteVersion(ctx context.Context, pkg, canonical string, at time.Time) (removed meta.Version, gone bool, err error) {
	err = s.write(ctx, func(tx *txn) error {
		gone = false
		v, err := scanVersion(tx.QueryRowContext(ctx,
			`SELECT `+versionListColumns+` FROM versions WHERE package = ? AND canonical = ?`, pkg, canonical))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s %s", meta.ErrNotFound, pkg, canonical)
		}
		if err != nil {
			return wrap(err)
		}
		removed = v

		var left int
		if err := tx.QueryRowContext(ctx,
			`SELECT count(*) FROM versions WHERE package = ? AND canonical <> ?`, pkg, canonical).Scan(&left); err != nil {
			return wrap(err)
		}
		if left == 0 {
			gone = true
			return deletePackage(ctx, tx, pkg)
		}
		for _, stmt := range []string{
			`DELETE FROM versions WHERE package = ? AND canonical = ?`,
			`DELETE FROM downloads WHERE package = ? AND version = ?`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, pkg, canonical); err != nil {
				return wrap(err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO deleted_versions (package, canonical, deleted_at) VALUES (?, ?, ?)
			 ON CONFLICT (package, canonical) DO NOTHING`, pkg, canonical, at.UnixMicro()); err != nil {
			return wrap(err)
		}
		if err := touchPackage(ctx, tx, pkg, at); err != nil {
			return wrap(err)
		}
		return nil
	})
	if err != nil {
		return meta.Version{}, false, err
	}
	return removed, gone, nil
}

// deletePackage removes everything kept under a package's name. The
// statements run from the rows that refer to the package to the package
// itself, so they do not depend on the database cascading the deletion.
func deletePackage(ctx context.Context, tx *txn, name string) error {
	if tx.d.fullText == "fts5" {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM package_fts WHERE rowid IN (SELECT id FROM package_index WHERE package = ?)`, name); err != nil {
			return wrap(err)
		}
	}
	for _, stmt := range []string{
		`DELETE FROM package_tags WHERE package = ?`,
		`DELETE FROM package_index WHERE package = ?`,
		`DELETE FROM downloads WHERE package = ?`,
		`DELETE FROM deleted_versions WHERE package = ?`,
		`DELETE FROM grants WHERE pattern = ?`,
		`DELETE FROM versions WHERE package = ?`,
		`DELETE FROM packages WHERE name = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, name); err != nil {
			return wrap(err)
		}
	}
	return nil
}

// DeletePackage implements meta.Store.
func (s *Store) DeletePackage(ctx context.Context, name string) ([]meta.Version, error) {
	var removed []meta.Version
	err := s.write(ctx, func(tx *txn) error {
		removed = removed[:0]
		if _, err := getPackage(ctx, tx, name); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+versionListColumns+` FROM versions WHERE package = ? ORDER BY id`, name)
		if err != nil {
			return wrap(err)
		}
		for rows.Next() {
			v, err := scanVersion(rows)
			if err != nil {
				rows.Close()
				return wrap(err)
			}
			removed = append(removed, v)
		}
		if err := rows.Close(); err != nil {
			return wrap(err)
		}
		return deletePackage(ctx, tx, name)
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// AddAttempt implements meta.Store.
func (s *Store) AddAttempt(ctx context.Context, key string, at, windowStart time.Time) (int, error) {
	if key == "" || at.IsZero() {
		return 0, errors.Join(meta.ErrInvalid, errors.New("an attempt needs a key and a time"))
	}
	var count int
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO attempts (key, count, first_at) VALUES (?, 1, ?)
		 ON CONFLICT (key) DO UPDATE SET
		   count = CASE WHEN attempts.first_at < ? THEN 1 ELSE attempts.count + 1 END,
		   first_at = CASE WHEN attempts.first_at < ? THEN excluded.first_at ELSE attempts.first_at END
		 RETURNING count`,
		key, at.UnixMicro(), windowStart.UnixMicro(), windowStart.UnixMicro()).Scan(&count)
	if err != nil {
		return 0, wrap(err)
	}
	return count, nil
}

// Attempts implements meta.Store.
func (s *Store) Attempts(ctx context.Context, key string, windowStart time.Time) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT count FROM attempts WHERE key = ? AND first_at >= ?`, key, windowStart.UnixMicro()).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, wrap(err)
	}
	return count, nil
}

// ClearAttempts implements meta.Store.
func (s *Store) ClearAttempts(ctx context.Context, key string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM attempts WHERE key = ?`, key); err != nil {
		return wrap(err)
	}
	return nil
}

// DeleteAttemptsBefore implements meta.Store.
func (s *Store) DeleteAttemptsBefore(ctx context.Context, t time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM attempts WHERE first_at < ?`, t.UnixMicro()); err != nil {
		return wrap(err)
	}
	return nil
}
