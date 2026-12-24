package manage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// The device flow: "pubpkg login" asks for a token, a person approves the
// request in a browser where they are signed in, and the waiting command is
// given a token of theirs. The command never sees a password, and the
// person never handles the token.

const (
	// DeviceLifetime is how long a request waits to be approved.
	DeviceLifetime = 10 * time.Minute
	// DeviceInterval is how often the waiting command should ask.
	DeviceInterval = 2 * time.Second
	// deviceTokenLifetime is how long a token given this way lasts, unless
	// the server's limit is shorter.
	deviceTokenLifetime = 90 * 24 * time.Hour
	// Letters that cannot spell words and are not mistaken for one another.
	deviceAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
)

// Outcomes of asking for the token of a request that has none to give.
var (
	ErrDevicePending = &Error{Status: http.StatusBadRequest, Code: "authorization_pending", Message: "The request has not been approved yet."}
	ErrDeviceDenied  = &Error{Status: http.StatusBadRequest, Code: "access_denied", Message: "The request was denied."}
	ErrDeviceExpired = &Error{Status: http.StatusBadRequest, Code: "expired_token", Message: "The request expired before it was approved, or is not known. Start again."}
)

// Device is a request that was just started.
type Device struct {
	// DeviceCode is the secret the waiting command keeps.
	DeviceCode string
	// UserCode is what the person approves.
	UserCode string
}

// NormalizeUserCode puts a code a person typed into the form it is stored
// in.
func NormalizeUserCode(code string) string {
	var b strings.Builder
	for _, c := range strings.ToUpper(code) {
		if strings.ContainsRune(deviceAlphabet, c) {
			b.WriteRune(c)
		}
	}
	s := b.String()
	if len(s) != 8 {
		return ""
	}
	return s[:4] + "-" + s[4:]
}

// StartDevice begins a request. client is the address it came from.
func (s *Service) StartDevice(ctx context.Context, client string) (Device, error) {
	now := s.now()
	for range 5 {
		var raw [40]byte
		rand.Read(raw[:])
		code := make([]byte, 0, 9)
		for i, b := range raw[32:] {
			if i == 4 {
				code = append(code, '-')
			}
			code = append(code, deviceAlphabet[int(b)%len(deviceAlphabet)])
		}
		d := Device{DeviceCode: "pubpkg_device_" + hex.EncodeToString(raw[:32]), UserCode: string(code)}
		err := s.Meta.CreateDeviceRequest(ctx, meta.DeviceRequest{
			DeviceHash: auth.HashToken(d.DeviceCode), UserCode: d.UserCode, Client: client,
			CreatedAt: now, ExpiresAt: now.Add(DeviceLifetime),
		})
		if errors.Is(err, meta.ErrExists) {
			continue // the user code is in use; draw another
		}
		if errors.Is(err, meta.ErrTooMany) {
			return Device{}, &Error{Status: http.StatusTooManyRequests, Code: "too_many_requests",
				Message: "Too many sign-ins are waiting to be approved. Try again in a few minutes."}
		}
		if err != nil {
			return Device{}, err
		}
		return d, nil
	}
	return Device{}, errors.New("manage: could not find a free code for a device request")
}

// DeviceRequest returns the pending request with the code a person gave.
func (s *Service) DeviceRequest(ctx context.Context, userCode string) (meta.DeviceRequest, error) {
	gone := notFound("There is no request with that code waiting. Codes work for ten minutes; run the command again for a new one.")
	code := NormalizeUserCode(userCode)
	if code == "" {
		return meta.DeviceRequest{}, gone
	}
	d, err := s.Meta.GetDeviceRequest(ctx, code)
	if errors.Is(err, meta.ErrNotFound) || (err == nil && (d.Status != meta.DevicePending || !d.ExpiresAt.After(s.now()))) {
		return meta.DeviceRequest{}, gone
	}
	return d, err
}

// DecideDevice approves or denies a request. Only a person signed in with a
// browser may: a token must not be able to make more tokens this way. The
// token the command gets has the scope chosen here, read or publish.
func (s *Service) DecideDevice(ctx context.Context, by *access.Actor, userCode string, approve bool, scope string) error {
	if by == nil || !by.Session {
		return ErrForbidden
	}
	d, err := s.DeviceRequest(ctx, userCode)
	if err != nil {
		return err
	}
	status := meta.DeviceDenied
	if approve {
		status = meta.DeviceApproved
		if scope != meta.ScopeRead && scope != meta.ScopePublish {
			return invalid("Choose what the token may do: read or publish.")
		}
	} else {
		scope = ""
	}
	if err := s.Meta.DecideDeviceRequest(ctx, d.UserCode, status, by.User.ID, scope, s.now()); err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			return notFound("That request is no longer waiting.")
		}
		return err
	}
	action := "device.deny"
	if approve {
		action = "device.approve"
	}
	s.Audit.Record(ctx, by.User.Email, action, d.UserCode, map[string]any{"client": d.Client, "scope": scope})
	return nil
}

// DeviceTokenLifetime says in words how long a token given this way lasts.
func (s *Service) DeviceTokenLifetime() string {
	return formatDuration(s.deviceTokenLifetime())
}

func (s *Service) deviceTokenLifetime() time.Duration {
	if s.MaxTokenLifetime > 0 && s.MaxTokenLifetime < deviceTokenLifetime {
		return s.MaxTokenLifetime
	}
	return deviceTokenLifetime
}

// PollDevice is what the waiting command asks. It returns a new token once
// the request is approved, and exactly once; ErrDevicePending while it
// waits; ErrDeviceDenied or ErrDeviceExpired when it is over.
func (s *Service) PollDevice(ctx context.Context, deviceCode string) (string, error) {
	if !strings.HasPrefix(deviceCode, "pubpkg_device_") || len(deviceCode) > 200 {
		return "", ErrDeviceExpired
	}
	now := s.now()
	d, err := s.Meta.TakeDeviceRequest(ctx, auth.HashToken(deviceCode), now)
	if errors.Is(err, meta.ErrNotFound) {
		return "", ErrDeviceExpired
	}
	if err != nil {
		return "", err
	}
	switch {
	case d.Status == meta.DeviceDenied:
		return "", ErrDeviceDenied
	case d.Status == meta.DevicePending && d.ExpiresAt.After(now):
		return "", ErrDevicePending
	case d.Status != meta.DeviceApproved:
		return "", ErrDeviceExpired
	}
	u, err := s.Meta.GetUser(ctx, d.UserID)
	if err != nil || u.Disabled {
		return "", ErrDeviceDenied
	}
	lifetime := s.deviceTokenLifetime()
	name := "pubpkg login"
	if d.Client != "" {
		name += " from " + d.Client
	}
	secret, _, err := s.CreateToken(ctx, &access.Actor{User: u, Session: true}, TokenInput{Name: name, Scope: d.Scope, Lifetime: lifetime})
	return secret, err
}
