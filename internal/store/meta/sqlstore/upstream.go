package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// GetUpstreamPackage implements meta.Store.
func (s *Store) GetUpstreamPackage(ctx context.Context, name string) (meta.UpstreamPackage, error) {
	p := meta.UpstreamPackage{Name: name}
	var fetched, checked int64
	var advisoriesChecked sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT found, listing, etag, fetched_at, checked_at, advisories, advisories_checked_at
		 FROM upstream_packages WHERE name = ?`, name).
		Scan(&p.Found, &p.Listing, &p.ETag, &fetched, &checked, &p.Advisories, &advisoriesChecked)
	if errors.Is(err, sql.ErrNoRows) {
		return meta.UpstreamPackage{}, meta.ErrNotFound
	}
	if err != nil {
		return meta.UpstreamPackage{}, fmt.Errorf("meta/sqlstore: %w", err)
	}
	p.FetchedAt, p.CheckedAt, p.AdvisoriesCheckedAt = fromMicro(fetched), fromMicro(checked), fromNullMicro(advisoriesChecked)
	return p, nil
}

// PutUpstreamPackage implements meta.Store.
func (s *Store) PutUpstreamPackage(ctx context.Context, p meta.UpstreamPackage) error {
	if err := p.Validate(); err != nil {
		return err
	}
	var listing any
	if p.Found {
		listing = p.Listing
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO upstream_packages (name, found, listing, etag, fetched_at, checked_at) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (name) DO UPDATE SET found = excluded.found, listing = excluded.listing, etag = excluded.etag,
		     fetched_at = excluded.fetched_at, checked_at = excluded.checked_at`,
		p.Name, p.Found, listing, p.ETag, p.FetchedAt.UnixMicro(), p.CheckedAt.UnixMicro())
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	return nil
}

// changed runs a statement that must change a row of upstream_packages.
func (s *Store) changed(ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	} else if n == 0 {
		return meta.ErrNotFound
	}
	return nil
}

// TouchUpstreamPackage implements meta.Store.
func (s *Store) TouchUpstreamPackage(ctx context.Context, name string, checkedAt time.Time) error {
	return s.changed(ctx, `UPDATE upstream_packages SET checked_at = ? WHERE name = ?`, checkedAt.UnixMicro(), name)
}

// PutUpstreamAdvisories implements meta.Store.
func (s *Store) PutUpstreamAdvisories(ctx context.Context, name string, advisories []byte, checkedAt time.Time) error {
	return s.changed(ctx, `UPDATE upstream_packages SET advisories = ?, advisories_checked_at = ? WHERE name = ?`,
		advisories, checkedAt.UnixMicro(), name)
}

// GetUpstreamArchive implements meta.Store.
func (s *Store) GetUpstreamArchive(ctx context.Context, pkg, version string) (meta.UpstreamArchive, error) {
	a := meta.UpstreamArchive{Package: pkg, Version: version}
	var fetched int64
	err := s.db.QueryRowContext(ctx,
		`SELECT sha256, size, blob_key, fetched_at FROM upstream_archives WHERE package = ? AND version = ?`, pkg, version).
		Scan(&a.SHA256, &a.Size, &a.BlobKey, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return meta.UpstreamArchive{}, meta.ErrNotFound
	}
	if err != nil {
		return meta.UpstreamArchive{}, fmt.Errorf("meta/sqlstore: %w", err)
	}
	a.FetchedAt = fromMicro(fetched)
	return a, nil
}

// PutUpstreamArchive implements meta.Store.
func (s *Store) PutUpstreamArchive(ctx context.Context, a meta.UpstreamArchive) error {
	if err := a.Validate(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO upstream_archives (package, version, sha256, size, blob_key, fetched_at) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (package, version) DO UPDATE SET sha256 = excluded.sha256, size = excluded.size,
		     blob_key = excluded.blob_key, fetched_at = excluded.fetched_at`,
		a.Package, a.Version, a.SHA256, a.Size, a.BlobKey, a.FetchedAt.UnixMicro())
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	return nil
}

// likeContains is a LIKE pattern that matches values containing text.
func likeContains(text string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text) + "%"
}

// ListUpstream implements meta.Store.
func (s *Store) ListUpstream(ctx context.Context, text string, limit, offset int) ([]meta.UpstreamSummary, int, error) {
	pattern := likeContains(text)
	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM upstream_packages WHERE found AND name `+s.d.like+` ? ESCAPE '\'`, pattern).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("meta/sqlstore: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT p.name, p.checked_at, count(a.version), CAST(coalesce(sum(a.size), 0) AS BIGINT)
		 FROM upstream_packages p LEFT JOIN upstream_archives a ON a.package = p.name
		 WHERE p.found AND p.name `+s.d.like+` ? ESCAPE '\'
		 GROUP BY p.name, p.checked_at ORDER BY p.name LIMIT ? OFFSET ?`, pattern, limit, max(offset, 0))
	if err != nil {
		return nil, 0, fmt.Errorf("meta/sqlstore: %w", err)
	}
	defer rows.Close()
	var out []meta.UpstreamSummary
	for rows.Next() {
		var u meta.UpstreamSummary
		var checked int64
		if err := rows.Scan(&u.Name, &checked, &u.Archives, &u.Bytes); err != nil {
			return nil, 0, fmt.Errorf("meta/sqlstore: %w", err)
		}
		u.CheckedAt = fromMicro(checked)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return out, total, nil
}

// DeleteUpstreamPackage implements meta.Store.
func (s *Store) DeleteUpstreamPackage(ctx context.Context, name string) ([]string, error) {
	var keys []string
	err := s.write(ctx, func(tx *txn) error {
		keys = keys[:0]
		rows, err := tx.QueryContext(ctx, `SELECT blob_key FROM upstream_archives WHERE package = ? ORDER BY version`, name)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return err
			}
			keys = append(keys, k)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM upstream_archives WHERE package = ?`, name); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM upstream_packages WHERE name = ?`, name)
		return err
	})
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// UpstreamTotals implements meta.Store.
func (s *Store) UpstreamTotals(ctx context.Context) (meta.UpstreamTotals, error) {
	var t meta.UpstreamTotals
	err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT count(*) FROM upstream_packages WHERE found),
		        (SELECT count(*) FROM upstream_archives), (SELECT CAST(coalesce(sum(size), 0) AS BIGINT) FROM upstream_archives)`).
		Scan(&t.Packages, &t.Archives, &t.Bytes)
	if err != nil {
		return meta.UpstreamTotals{}, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return t, nil
}
