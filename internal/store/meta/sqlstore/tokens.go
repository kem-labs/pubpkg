package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

const tokenColumns = `id, name, owner, hash, scope, created_at, expires_at, last_used_at, revoked_at,
	COALESCE(user_id, 0), packages`

func scanToken(row scanner) (meta.Token, error) {
	var (
		t                          meta.Token
		created                    int64
		expires, lastUsed, revoked sql.NullInt64
	)
	if err := row.Scan(&t.ID, &t.Name, &t.Owner, &t.Hash, &t.Scope, &created, &expires, &lastUsed, &revoked, &t.UserID, &t.Packages); err != nil {
		return meta.Token{}, err
	}
	t.CreatedAt = fromMicro(created)
	t.ExpiresAt = fromNullMicro(expires)
	t.LastUsedAt = fromNullMicro(lastUsed)
	t.RevokedAt = fromNullMicro(revoked)
	return t, nil
}

// CreateToken implements meta.Store.
func (s *Store) CreateToken(ctx context.Context, t meta.Token) (meta.Token, error) {
	switch {
	case t.Name == "", t.Owner == "", t.Hash == "", t.UserID == 0, t.CreatedAt.IsZero():
		return meta.Token{}, errors.Join(meta.ErrInvalid, errors.New("token needs a name, a user, a hash and a creation time"))
	case !meta.ValidScope(t.Scope):
		return meta.Token{}, errors.Join(meta.ErrInvalid, fmt.Errorf("unknown token scope %q", t.Scope))
	}
	var id int64
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO tokens (name, owner, hash, scope, created_at, expires_at, last_used_at, revoked_at, user_id, packages)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		t.Name, t.Owner, t.Hash, t.Scope, t.CreatedAt.UnixMicro(),
		toNullMicro(t.ExpiresAt), toNullMicro(t.LastUsedAt), toNullMicro(t.RevokedAt), t.UserID, t.Packages).Scan(&id)
	if err != nil {
		if s.d.isForeignKey(err) {
			return meta.Token{}, fmt.Errorf("%w: user %d", meta.ErrNotFound, t.UserID)
		}
		return meta.Token{}, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return s.getToken(ctx, `id = ?`, id)
}

func (s *Store) getToken(ctx context.Context, where string, arg any) (meta.Token, error) {
	t, err := scanToken(s.db.QueryRowContext(ctx, `SELECT `+tokenColumns+` FROM tokens WHERE `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Token{}, fmt.Errorf("%w: token", meta.ErrNotFound)
	}
	if err != nil {
		return meta.Token{}, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return t, nil
}

// GetTokenByHash implements meta.Store.
func (s *Store) GetTokenByHash(ctx context.Context, hash string) (meta.Token, error) {
	return s.getToken(ctx, `hash = ?`, hash)
}

// GetToken implements meta.Store.
func (s *Store) GetToken(ctx context.Context, id int64) (meta.Token, error) {
	return s.getToken(ctx, `id = ?`, id)
}

// ListTokens implements meta.Store.
func (s *Store) ListTokens(ctx context.Context) ([]meta.Token, error) {
	return collect(ctx, s.db, scanToken, `SELECT `+tokenColumns+` FROM tokens ORDER BY id`)
}

// ListUserTokens implements meta.Store.
func (s *Store) ListUserTokens(ctx context.Context, userID int64) ([]meta.Token, error) {
	return collect(ctx, s.db, scanToken, `SELECT `+tokenColumns+` FROM tokens WHERE user_id = ? ORDER BY id`, userID)
}

// RevokeToken implements meta.Store.
func (s *Store) RevokeToken(ctx context.Context, id int64, at time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, at.UnixMicro(), id)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: token %d", meta.ErrNotFound, id)
	}
	return nil
}

// TouchToken implements meta.Store.
func (s *Store) TouchToken(ctx context.Context, id int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tokens SET last_used_at = ? WHERE id = ?`, at.UnixMicro(), id)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	return nil
}
