package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

const deviceColumns = `device_hash, user_code, client, status, COALESCE(user_id, 0), scope, created_at, expires_at`

func scanDevice(row interface{ Scan(...any) error }) (meta.DeviceRequest, error) {
	var d meta.DeviceRequest
	var created, expires int64
	if err := row.Scan(&d.DeviceHash, &d.UserCode, &d.Client, &d.Status, &d.UserID, &d.Scope, &created, &expires); err != nil {
		return meta.DeviceRequest{}, err
	}
	d.CreatedAt, d.ExpiresAt = time.UnixMicro(created).UTC(), time.UnixMicro(expires).UTC()
	return d, nil
}

// CreateDeviceRequest implements meta.Store.
func (s *Store) CreateDeviceRequest(ctx context.Context, d meta.DeviceRequest) error {
	if d.DeviceHash == "" || d.UserCode == "" || d.CreatedAt.IsZero() || !d.ExpiresAt.After(d.CreatedAt) {
		return errors.Join(meta.ErrInvalid, errors.New("a device request needs its codes and a lifetime"))
	}
	// Anyone may start a request, so their number is bounded: those that
	// expired make room first, and then there is a limit for one client
	// and one for all.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM device_requests WHERE expires_at <= ?`, d.CreatedAt.UnixMicro()); err != nil {
		return wrap(err)
	}
	var total, fromClient int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN client = ? THEN 1 ELSE 0 END), 0) FROM device_requests`, d.Client).Scan(&total, &fromClient); err != nil {
		return wrap(err)
	}
	if total >= meta.MaxDeviceRequests || fromClient >= meta.MaxDeviceRequestsPerClient {
		return meta.ErrTooMany
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO device_requests (device_hash, user_code, client, status, created_at, expires_at)
		 SELECT ?, ?, ?, 'pending', ?, ?
		 WHERE NOT EXISTS (SELECT 1 FROM device_requests WHERE user_code = ? OR device_hash = ?)`,
		d.DeviceHash, d.UserCode, d.Client, d.CreatedAt.UnixMicro(), d.ExpiresAt.UnixMicro(), d.UserCode, d.DeviceHash)
	if err != nil {
		return wrap(err)
	}
	got, err := s.GetDeviceRequest(ctx, d.UserCode)
	if err != nil || got.DeviceHash != d.DeviceHash {
		return meta.ErrExists
	}
	return nil
}

// GetDeviceRequest implements meta.Store.
func (s *Store) GetDeviceRequest(ctx context.Context, userCode string) (meta.DeviceRequest, error) {
	d, err := scanDevice(s.db.QueryRowContext(ctx, `SELECT `+deviceColumns+` FROM device_requests WHERE user_code = ?`, userCode))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.DeviceRequest{}, meta.ErrNotFound
	}
	return d, orNil(err)
}

// DecideDeviceRequest implements meta.Store.
func (s *Store) DecideDeviceRequest(ctx context.Context, userCode, status string, userID int64, scope string, now time.Time) error {
	if status != meta.DeviceApproved && status != meta.DeviceDenied {
		return errors.Join(meta.ErrInvalid, errors.New("a device request is approved or denied"))
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE device_requests SET status = ?, user_id = ?, scope = ?
		 WHERE user_code = ? AND status = 'pending' AND expires_at > ?`,
		status, userID, scope, userCode, now.UnixMicro())
	if err != nil {
		return wrap(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return meta.ErrNotFound
	}
	return nil
}

// TakeDeviceRequest implements meta.Store.
func (s *Store) TakeDeviceRequest(ctx context.Context, deviceHash string, now time.Time) (meta.DeviceRequest, error) {
	// Whatever is decided or has expired is removed as it is returned, so
	// that an approval yields a token exactly once.
	d, err := scanDevice(s.db.QueryRowContext(ctx,
		`DELETE FROM device_requests WHERE device_hash = ? AND (status <> 'pending' OR expires_at <= ?) RETURNING `+deviceColumns,
		deviceHash, now.UnixMicro()))
	if err == nil {
		return d, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return meta.DeviceRequest{}, wrap(err)
	}
	d, err = scanDevice(s.db.QueryRowContext(ctx, `SELECT `+deviceColumns+` FROM device_requests WHERE device_hash = ?`, deviceHash))
	if errors.Is(err, sql.ErrNoRows) {
		return meta.DeviceRequest{}, meta.ErrNotFound
	}
	return d, orNil(err)
}

// DeleteDeviceRequestsBefore implements meta.Store.
func (s *Store) DeleteDeviceRequestsBefore(ctx context.Context, t time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM device_requests WHERE expires_at < ?`, t.UnixMicro())
	return orNil(err)
}

// orNil is wrap for an error that may be nil.
func orNil(err error) error {
	if err == nil {
		return nil
	}
	return wrap(err)
}
