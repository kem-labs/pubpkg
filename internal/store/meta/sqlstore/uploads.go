package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

const uploadColumns = `id, archive_key, owner, token_id, size, sha256, created_at, done, package, version,
	error_code, error_message`

func scanUpload(row scanner) (meta.Upload, error) {
	var (
		u       meta.Upload
		created int64
	)
	err := row.Scan(&u.ID, &u.ArchiveKey, &u.Owner, &u.TokenID, &u.Size, &u.SHA256, &created, &u.Done, &u.Package, &u.Version,
		&u.ErrorCode, &u.ErrorMessage)
	if err != nil {
		return meta.Upload{}, err
	}
	u.CreatedAt = fromMicro(created)
	return u, nil
}

// CreateUpload implements meta.Store.
func (s *Store) CreateUpload(ctx context.Context, u meta.Upload) error {
	switch {
	case u.ID == "" || u.CreatedAt.IsZero():
		return errors.Join(meta.ErrInvalid, errors.New("upload needs an ID and a creation time"))
	case !u.Failed() && (u.ArchiveKey == "" || u.SHA256 == ""):
		return errors.Join(meta.ErrInvalid, errors.New("upload needs an archive key and a checksum"))
	case u.Failed() && (u.ArchiveKey != "" || u.Done):
		return errors.Join(meta.ErrInvalid, errors.New("a refused upload has no archive and is never done"))
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO uploads (`+uploadColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.ArchiveKey, u.Owner, u.TokenID, u.Size, u.SHA256, u.CreatedAt.UnixMicro(), u.Done, u.Package, u.Version,
		u.ErrorCode, u.ErrorMessage)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	return nil
}

// GetUpload implements meta.Store.
func (s *Store) GetUpload(ctx context.Context, id string) (meta.Upload, error) {
	return getUpload(ctx, s.db, id)
}

func getUpload(ctx context.Context, q queryer, id string) (meta.Upload, error) {
	u, err := scanUpload(q.QueryRowContext(ctx, `SELECT `+uploadColumns+` FROM uploads WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Upload{}, fmt.Errorf("%w: upload %q", meta.ErrNotFound, id)
	}
	if err != nil {
		return meta.Upload{}, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return u, nil
}

// PublishUpload implements meta.Store.
func (s *Store) PublishUpload(ctx context.Context, uploadID string, v meta.Version, opts meta.PublishOptions) (already bool, err error) {
	if err := v.Validate(); err != nil {
		return false, err
	}
	err = s.write(ctx, func(tx *txn) error {
		already = false
		u, err := getUpload(ctx, tx, uploadID)
		if err != nil {
			return err
		}
		if u.Done {
			already = true
			return nil
		}
		if u.Failed() {
			return errors.Join(meta.ErrInvalid, errors.New("the upload was refused and cannot be published"))
		}
		known, err := exists(ctx, tx, `SELECT 1 FROM packages WHERE name = ?`, v.Package)
		if err != nil {
			return err
		}
		if opts.RequireNew && known {
			return fmt.Errorf("%w: %s", meta.ErrPackageExists, v.Package)
		}
		if err := insertVersion(ctx, tx, v); err != nil {
			return err
		}
		if !known && opts.OwnerUserID != 0 {
			_, err := putGrant(ctx, tx, meta.Grant{
				Pattern: v.Package, UserID: opts.OwnerUserID, Level: meta.LevelAdmin,
				CreatedAt: v.PublishedAt, CreatedBy: v.Uploader,
			})
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE uploads SET done = ?, package = ?, version = ? WHERE id = ?`, true, v.Package, v.Version, uploadID)
		if err != nil {
			return fmt.Errorf("meta/sqlstore: %w", err)
		}
		return nil
	})
	return already, err
}

// DeleteUpload implements meta.Store.
func (s *Store) DeleteUpload(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, id); err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	return nil
}

// ListUploadsBefore implements meta.Store.
func (s *Store) ListUploadsBefore(ctx context.Context, t time.Time) ([]meta.Upload, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+uploadColumns+` FROM uploads WHERE created_at < ? ORDER BY created_at, id`, t.UnixMicro())
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	defer rows.Close()
	var uploads []meta.Upload
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
		uploads = append(uploads, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return uploads, nil
}
