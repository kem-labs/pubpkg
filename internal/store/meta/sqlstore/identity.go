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

func wrap(err error) error { return fmt.Errorf("meta/sqlstore: %w", err) }

// collect scans every row of a query with scan.
func collect[T any](ctx context.Context, db *conn, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrap(err)
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, wrap(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap(err)
	}
	return out, nil
}

func exists(ctx context.Context, tx *txn, query string, args ...any) (bool, error) {
	var found bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (`+query+`)`, args...).Scan(&found); err != nil {
		return false, wrap(err)
	}
	return found, nil
}

// ---- users ----

const userColumns = `id, email, name, role, source, password_hash, disabled, created_at, last_login_at`

func scanUser(row scanner) (meta.User, error) {
	var (
		u       meta.User
		created int64
		login   sql.NullInt64
	)
	err := row.Scan(&u.ID, &u.Email, &u.Name, &u.Role, &u.Source, &u.PasswordHash, &u.Disabled, &created, &login)
	if err != nil {
		return meta.User{}, err
	}
	u.CreatedAt = fromMicro(created)
	u.LastLoginAt = fromNullMicro(login)
	return u, nil
}

func validateUser(u meta.User) error {
	switch {
	case u.Email == "" || u.Email != meta.NormalizeEmail(u.Email):
		return errors.Join(meta.ErrInvalid, errors.New("user needs a normalized email address"))
	case u.Role != meta.RoleAdmin && u.Role != meta.RoleMember:
		return errors.Join(meta.ErrInvalid, fmt.Errorf("unknown role %q", u.Role))
	case u.Source != meta.SourceLocal && u.Source != meta.SourceOIDC:
		return errors.Join(meta.ErrInvalid, fmt.Errorf("unknown user source %q", u.Source))
	}
	return nil
}

// CreateUser implements meta.Store.
func (s *Store) CreateUser(ctx context.Context, u meta.User) (meta.User, error) {
	if err := validateUser(u); err != nil {
		return meta.User{}, err
	}
	if u.CreatedAt.IsZero() {
		return meta.User{}, errors.Join(meta.ErrInvalid, errors.New("user needs a creation time"))
	}
	var id int64
	err := s.write(ctx, func(tx *txn) error {
		taken, err := exists(ctx, tx, `SELECT 1 FROM users WHERE email = ?`, u.Email)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("%w: user %q", meta.ErrExists, u.Email)
		}
		err = tx.QueryRowContext(ctx,
			`INSERT INTO users (email, name, role, source, password_hash, disabled, created_at, last_login_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			u.Email, u.Name, u.Role, u.Source, u.PasswordHash, u.Disabled, u.CreatedAt.UnixMicro(), toNullMicro(u.LastLoginAt)).Scan(&id)
		if err != nil {
			return wrap(err)
		}
		return nil
	})
	if err != nil {
		return meta.User{}, err
	}
	return s.GetUser(ctx, id)
}

func (s *Store) getUser(ctx context.Context, where string, arg any) (meta.User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.User{}, fmt.Errorf("%w: user", meta.ErrNotFound)
	}
	if err != nil {
		return meta.User{}, wrap(err)
	}
	return u, nil
}

// GetUser implements meta.Store.
func (s *Store) GetUser(ctx context.Context, id int64) (meta.User, error) {
	return s.getUser(ctx, `id = ?`, id)
}

// GetUserByEmail implements meta.Store.
func (s *Store) GetUserByEmail(ctx context.Context, email string) (meta.User, error) {
	return s.getUser(ctx, `email = ?`, email)
}

// ListUsers implements meta.Store.
func (s *Store) ListUsers(ctx context.Context) ([]meta.User, error) {
	return collect(ctx, s.db, scanUser, `SELECT `+userColumns+` FROM users ORDER BY email`)
}

// UpdateUser implements meta.Store.
func (s *Store) UpdateUser(ctx context.Context, u meta.User) error {
	if err := validateUser(u); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET name = ?, role = ?, source = ?, password_hash = ?, disabled = ? WHERE id = ?`,
		u.Name, u.Role, u.Source, u.PasswordHash, u.Disabled, u.ID)
	if err != nil {
		return wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: user %d", meta.ErrNotFound, u.ID)
	}
	return nil
}

// TouchUserLogin implements meta.Store.
func (s *Store) TouchUserLogin(ctx context.Context, id int64, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET last_login_at = ? WHERE id = ?`, at.UnixMicro(), id); err != nil {
		return wrap(err)
	}
	return nil
}

// ---- groups ----

func scanGroup(row scanner) (meta.Group, error) {
	var (
		g       meta.Group
		created int64
	)
	if err := row.Scan(&g.ID, &g.Name, &created); err != nil {
		return meta.Group{}, err
	}
	g.CreatedAt = fromMicro(created)
	return g, nil
}

// CreateGroup implements meta.Store.
func (s *Store) CreateGroup(ctx context.Context, name string, at time.Time) (meta.Group, error) {
	if name == "" || at.IsZero() {
		return meta.Group{}, errors.Join(meta.ErrInvalid, errors.New("group needs a name and a creation time"))
	}
	err := s.write(ctx, func(tx *txn) error {
		taken, err := exists(ctx, tx, `SELECT 1 FROM user_groups WHERE name = ?`, name)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("%w: group %q", meta.ErrExists, name)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_groups (name, created_at) VALUES (?, ?)`, name, at.UnixMicro()); err != nil {
			return wrap(err)
		}
		return nil
	})
	if err != nil {
		return meta.Group{}, err
	}
	return s.GetGroup(ctx, name)
}

// GetGroup implements meta.Store.
func (s *Store) GetGroup(ctx context.Context, name string) (meta.Group, error) {
	g, err := scanGroup(s.db.QueryRowContext(ctx, `SELECT id, name, created_at FROM user_groups WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Group{}, fmt.Errorf("%w: group %q", meta.ErrNotFound, name)
	}
	if err != nil {
		return meta.Group{}, wrap(err)
	}
	return g, nil
}

// ListGroups implements meta.Store.
func (s *Store) ListGroups(ctx context.Context) ([]meta.Group, error) {
	return collect(ctx, s.db, scanGroup, `SELECT id, name, created_at FROM user_groups ORDER BY name`)
}

// DeleteGroup implements meta.Store.
func (s *Store) DeleteGroup(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM user_groups WHERE name = ?`, name)
	if err != nil {
		return wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: group %q", meta.ErrNotFound, name)
	}
	return nil
}

// AddGroupMember implements meta.Store.
func (s *Store) AddGroupMember(ctx context.Context, groupID, userID int64, source string) error {
	if source != meta.MemberManual && source != meta.MemberOIDC {
		return errors.Join(meta.ErrInvalid, fmt.Errorf("unknown membership source %q", source))
	}
	return s.write(ctx, func(tx *txn) error {
		for what, query := range map[string]string{"group": `SELECT 1 FROM user_groups WHERE id = ?`, "user": `SELECT 1 FROM users WHERE id = ?`} {
			id := groupID
			if what == "user" {
				id = userID
			}
			found, err := exists(ctx, tx, query, id)
			if err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("%w: %s %d", meta.ErrNotFound, what, id)
			}
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO user_group_members (group_id, user_id, source) VALUES (?, ?, ?)
			 ON CONFLICT (group_id, user_id) DO UPDATE SET source = excluded.source`, groupID, userID, source)
		if err != nil {
			return wrap(err)
		}
		return nil
	})
}

// RemoveGroupMember implements meta.Store.
func (s *Store) RemoveGroupMember(ctx context.Context, groupID, userID int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM user_group_members WHERE group_id = ? AND user_id = ?`, groupID, userID); err != nil {
		return wrap(err)
	}
	return nil
}

// ListGroupMembers implements meta.Store.
func (s *Store) ListGroupMembers(ctx context.Context, groupID int64) ([]meta.User, error) {
	return collect(ctx, s.db, scanUser,
		`SELECT `+userColumns+` FROM users WHERE id IN (SELECT user_id FROM user_group_members WHERE group_id = ?) ORDER BY email`, groupID)
}

// ListUserGroups implements meta.Store.
func (s *Store) ListUserGroups(ctx context.Context, userID int64) ([]meta.Group, error) {
	return collect(ctx, s.db, scanGroup,
		`SELECT id, name, created_at FROM user_groups
		 WHERE id IN (SELECT group_id FROM user_group_members WHERE user_id = ?) ORDER BY name`, userID)
}

// SyncUserGroups implements meta.Store.
func (s *Store) SyncUserGroups(ctx context.Context, userID int64, names []string) error {
	return s.write(ctx, func(tx *txn) error {
		args := []any{userID}
		keep := `''`
		if len(names) > 0 {
			keep = strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
			for _, n := range names {
				args = append(args, n)
			}
		}
		_, err := tx.ExecContext(ctx,
			`DELETE FROM user_group_members WHERE user_id = ? AND source = 'oidc'
			 AND group_id NOT IN (SELECT id FROM user_groups WHERE name IN (`+keep+`))`, args...)
		if err != nil {
			return wrap(err)
		}
		// Manual memberships win: they are not turned into synced ones.
		_, err = tx.ExecContext(ctx,
			`INSERT INTO user_group_members (group_id, user_id, source)
			 SELECT id, CAST(? AS BIGINT), 'oidc' FROM user_groups WHERE name IN (`+keep+`)
			 ON CONFLICT (group_id, user_id) DO NOTHING`, args...)
		if err != nil {
			return wrap(err)
		}
		return nil
	})
}

// ---- grants ----

const grantSelect = `SELECT g.id, g.pattern, COALESCE(g.user_id, 0), COALESCE(g.group_id, 0), g.level, g.created_at, g.created_by,
	COALESCE(u.email, ''), COALESCE(ug.name, '')
	FROM grants g LEFT JOIN users u ON u.id = g.user_id LEFT JOIN user_groups ug ON ug.id = g.group_id`

func scanGrant(row scanner) (meta.Grant, error) {
	var (
		g       meta.Grant
		created int64
	)
	err := row.Scan(&g.ID, &g.Pattern, &g.UserID, &g.GroupID, &g.Level, &created, &g.CreatedBy, &g.User, &g.Group)
	if err != nil {
		return meta.Grant{}, err
	}
	g.CreatedAt = fromMicro(created)
	return g, nil
}

func nullID(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: id != 0} }

func putGrant(ctx context.Context, tx *txn, g meta.Grant) (int64, error) {
	column, subject := "user_id", g.UserID
	if g.GroupID != 0 {
		column, subject = "group_id", g.GroupID
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM grants WHERE pattern = ? AND `+column+` = ?`, g.Pattern, subject).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		err := tx.QueryRowContext(ctx,
			`INSERT INTO grants (pattern, user_id, group_id, level, created_at, created_by) VALUES (?, ?, ?, ?, ?, ?) RETURNING id`,
			g.Pattern, nullID(g.UserID), nullID(g.GroupID), g.Level, g.CreatedAt.UnixMicro(), g.CreatedBy).Scan(&id)
		if err != nil {
			if tx.d.isForeignKey(err) {
				return 0, fmt.Errorf("%w: the grant's user or group", meta.ErrNotFound)
			}
			return 0, wrap(err)
		}
		return id, nil
	case err != nil:
		return 0, wrap(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE grants SET level = ? WHERE id = ?`, g.Level, id); err != nil {
		return 0, wrap(err)
	}
	return id, nil
}

// PutGrant implements meta.Store.
func (s *Store) PutGrant(ctx context.Context, g meta.Grant) (meta.Grant, error) {
	switch {
	case g.Pattern == "" || g.CreatedAt.IsZero():
		return meta.Grant{}, errors.Join(meta.ErrInvalid, errors.New("grant needs a pattern and a creation time"))
	case (g.UserID == 0) == (g.GroupID == 0):
		return meta.Grant{}, errors.Join(meta.ErrInvalid, errors.New("grant needs either a user or a group"))
	case !meta.ValidLevel(g.Level):
		return meta.Grant{}, errors.Join(meta.ErrInvalid, fmt.Errorf("unknown access level %q", g.Level))
	}
	var id int64
	err := s.write(ctx, func(tx *txn) (err error) {
		id, err = putGrant(ctx, tx, g)
		return err
	})
	if err != nil {
		return meta.Grant{}, err
	}
	return s.GetGrant(ctx, id)
}

// GetGrant implements meta.Store.
func (s *Store) GetGrant(ctx context.Context, id int64) (meta.Grant, error) {
	g, err := scanGrant(s.db.QueryRowContext(ctx, grantSelect+` WHERE g.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Grant{}, fmt.Errorf("%w: grant %d", meta.ErrNotFound, id)
	}
	if err != nil {
		return meta.Grant{}, wrap(err)
	}
	return g, nil
}

// DeleteGrant implements meta.Store.
func (s *Store) DeleteGrant(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM grants WHERE id = ?`, id)
	if err != nil {
		return wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: grant %d", meta.ErrNotFound, id)
	}
	return nil
}

// ListGrants implements meta.Store.
func (s *Store) ListGrants(ctx context.Context) ([]meta.Grant, error) {
	return collect(ctx, s.db, scanGrant, grantSelect+` ORDER BY g.pattern, g.id`)
}

// ListUserGrants implements meta.Store.
func (s *Store) ListUserGrants(ctx context.Context, userID int64) ([]meta.Grant, error) {
	return collect(ctx, s.db, scanGrant, grantSelect+`
		WHERE g.user_id = ?
		   OR g.group_id IN (SELECT group_id FROM user_group_members WHERE user_id = ?)
		ORDER BY g.pattern, g.id`, userID, userID)
}

// ---- sessions ----

// CreateSession implements meta.Store.
func (s *Store) CreateSession(ctx context.Context, sess meta.Session) error {
	if sess.ID == "" || sess.UserID == 0 || sess.CSRF == "" || sess.CreatedAt.IsZero() || sess.ExpiresAt.IsZero() {
		return errors.Join(meta.ErrInvalid, errors.New("session needs an ID, a user, a CSRF token and its times"))
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, user_id, csrf, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		sess.ID, sess.UserID, sess.CSRF, sess.CreatedAt.UnixMicro(), sess.ExpiresAt.UnixMicro())
	if err != nil {
		if s.d.isForeignKey(err) {
			return fmt.Errorf("%w: user %d", meta.ErrNotFound, sess.UserID)
		}
		return wrap(err)
	}
	return nil
}

// GetSession implements meta.Store.
func (s *Store) GetSession(ctx context.Context, id string) (meta.Session, error) {
	var (
		sess             meta.Session
		created, expires int64
	)
	err := s.db.QueryRowContext(ctx, `SELECT id, user_id, csrf, created_at, expires_at FROM sessions WHERE id = ?`, id).
		Scan(&sess.ID, &sess.UserID, &sess.CSRF, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return meta.Session{}, fmt.Errorf("%w: session", meta.ErrNotFound)
	}
	if err != nil {
		return meta.Session{}, wrap(err)
	}
	sess.CreatedAt, sess.ExpiresAt = fromMicro(created), fromMicro(expires)
	return sess, nil
}

// DeleteSession implements meta.Store.
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id); err != nil {
		return wrap(err)
	}
	return nil
}

// DeleteUserSessions implements meta.Store.
func (s *Store) DeleteUserSessions(ctx context.Context, userID int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return wrap(err)
	}
	return nil
}

// DeleteExpiredSessions implements meta.Store.
func (s *Store) DeleteExpiredSessions(ctx context.Context, t time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, t.UnixMicro())
	if err != nil {
		return 0, wrap(err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ---- audit log ----

// AppendAudit implements meta.Store.
func (s *Store) AppendAudit(ctx context.Context, e meta.AuditEvent) error {
	if e.Time.IsZero() || e.Actor == "" || e.Action == "" {
		return errors.Join(meta.ErrInvalid, errors.New("audit event needs a time, an actor and an action"))
	}
	details := string(e.Details)
	if details == "" {
		details = "{}"
	}
	if !json.Valid([]byte(details)) {
		return errors.Join(meta.ErrInvalid, errors.New("audit details are not valid JSON"))
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log (time, actor, action, target, details, request_id, remote_addr) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.Time.UnixMicro(), e.Actor, e.Action, e.Target, details, e.RequestID, e.RemoteAddr)
	if err != nil {
		return wrap(err)
	}
	return nil
}

// ListAudit implements meta.Store.
func (s *Store) ListAudit(ctx context.Context, f meta.AuditFilter) ([]meta.AuditEvent, error) {
	where, args := []string{"1 = 1"}, []any{}
	add := func(cond string, arg any) {
		where = append(where, cond)
		args = append(args, arg)
	}
	if f.Before > 0 {
		add("id < ?", f.Before)
	}
	if f.Actor != "" {
		add("actor = ?", f.Actor)
	}
	if f.Action != "" {
		add("action = ?", f.Action)
	}
	if f.Target != "" {
		add("target = ?", f.Target)
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	args = append(args, limit)
	return collect(ctx, s.db, func(row scanner) (meta.AuditEvent, error) {
		var (
			e       meta.AuditEvent
			at      int64
			details string
		)
		if err := row.Scan(&e.ID, &at, &e.Actor, &e.Action, &e.Target, &details, &e.RequestID, &e.RemoteAddr); err != nil {
			return meta.AuditEvent{}, err
		}
		e.Time = fromMicro(at)
		e.Details = json.RawMessage(details)
		return e, nil
	}, `SELECT id, time, actor, action, target, details, request_id, remote_addr FROM audit_log
	    WHERE `+strings.Join(where, " AND ")+` ORDER BY id DESC LIMIT ?`, args...)
}
