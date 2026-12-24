package manage_test

import (
	"strings"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

func TestDeviceFlow(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	start := func() manage.Device {
		t.Helper()
		d, err := e.svc.StartDevice(ctx, "203.0.113.9")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(d.DeviceCode, "pubpkg_device_") || manage.NormalizeUserCode(d.UserCode) != d.UserCode {
			t.Fatalf("started %+v", d)
		}
		return d
	}

	// Approved: the command gets a token of the approver's, once.
	d := start()
	if _, err := e.svc.PollDevice(ctx, d.DeviceCode); err != manage.ErrDevicePending {
		t.Errorf("poll before approval: %v", err)
	}
	// People type codes their own way.
	typed := strings.ToLower(strings.ReplaceAll(d.UserCode, "-", " "))
	if got, err := e.svc.DeviceRequest(ctx, typed); err != nil || got.UserCode != d.UserCode || got.Client != "203.0.113.9" {
		t.Errorf("looking up %q: %+v, %v", typed, got, err)
	}
	// A token cannot approve, whatever its scope: only a person in a browser.
	byToken := &access.Actor{User: e.root.User, Scope: meta.ScopeAdmin}
	if err := e.svc.DecideDevice(ctx, byToken, d.UserCode, true, meta.ScopeRead); err != manage.ErrForbidden {
		t.Errorf("approval by a token: %v", err)
	}
	if err := e.svc.DecideDevice(ctx, nil, d.UserCode, true, meta.ScopeRead); err != manage.ErrForbidden {
		t.Errorf("approval by nobody: %v", err)
	}
	// Not the admin scope, and not something made up.
	for _, scope := range []string{meta.ScopeAdmin, "", "everything"} {
		wantError(t, "approving with scope "+scope, e.svc.DecideDevice(ctx, e.ada, d.UserCode, true, scope), 400, "read or publish")
	}
	if err := e.svc.DecideDevice(ctx, e.ada, typed, true, meta.ScopePublish); err != nil {
		t.Fatal(err)
	}
	wantError(t, "deciding twice", e.svc.DecideDevice(ctx, e.bob, d.UserCode, false, ""), 404, "")
	secret, err := e.svc.PollDevice(ctx, d.DeviceCode)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := e.store.GetTokenByHash(ctx, auth.HashToken(secret))
	if err != nil || tok.Owner != "ada@example.com" || tok.Scope != meta.ScopePublish || tok.Packages != "" ||
		!tok.ExpiresAt.Equal(now.Add(90*24*time.Hour)) || !strings.Contains(tok.Name, "203.0.113.9") {
		t.Errorf("the token: %+v, %v", tok, err)
	}
	if _, err := e.svc.PollDevice(ctx, d.DeviceCode); err != manage.ErrDeviceExpired {
		t.Errorf("a second poll after the token was given: %v", err)
	}
	if got := strings.Join(e.audited(), "\n"); !strings.Contains(got, "device.approve") || !strings.Contains(got, "token.create") {
		t.Errorf("audit log:\n%s", got)
	}

	// Denied.
	d = start()
	if err := e.svc.DecideDevice(ctx, e.bob, d.UserCode, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.PollDevice(ctx, d.DeviceCode); err != manage.ErrDeviceDenied {
		t.Errorf("poll after denial: %v", err)
	}

	// The approver was disabled before the command asked.
	d = start()
	if err := e.svc.DecideDevice(ctx, e.bob, d.UserCode, true, meta.ScopeRead); err != nil {
		t.Fatal(err)
	}
	disabled := true
	if _, err := e.svc.UpdateUser(ctx, e.root, "bob@example.com", manage.UserPatch{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.PollDevice(ctx, d.DeviceCode); err != manage.ErrDeviceDenied {
		t.Errorf("poll for a disabled user's approval: %v", err)
	}

	// Things that are not requests.
	for _, code := range []string{"", "pubpkg_device_" + strings.Repeat("0", 64), d.UserCode, strings.Repeat("x", 5000)} {
		if _, err := e.svc.PollDevice(ctx, code); err != manage.ErrDeviceExpired {
			t.Errorf("poll with %.20q: %v", code, err)
		}
	}
	for _, code := range []string{"", "BCDF", "AAAA-AAAA", "BCDF-GHJK"} {
		if _, err := e.svc.DeviceRequest(ctx, code); err == nil {
			t.Errorf("found a request for %q", code)
		}
	}

	// Expired: it can be neither approved nor collected.
	d = start()
	defer func(was time.Time) { now = was }(now)
	now = now.Add(manage.DeviceLifetime + time.Second)
	wantError(t, "approving an expired request", e.svc.DecideDevice(ctx, e.ada, d.UserCode, true, meta.ScopeRead), 404, "")
	if _, err := e.svc.PollDevice(ctx, d.DeviceCode); err != manage.ErrDeviceExpired {
		t.Errorf("poll after expiry: %v", err)
	}
}

func TestDeviceTokenLifetimeFollowsTheServersLimit(t *testing.T) {
	e := newEnv(t)
	e.svc.MaxTokenLifetime = 7 * 24 * time.Hour
	d, err := e.svc.StartDevice(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DecideDevice(t.Context(), e.ada, d.UserCode, true, meta.ScopeRead); err != nil {
		t.Fatal(err)
	}
	secret, err := e.svc.PollDevice(t.Context(), d.DeviceCode)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.store.GetTokenByHash(t.Context(), auth.HashToken(secret))
	if !tok.ExpiresAt.Equal(now.Add(7*24*time.Hour)) || e.svc.DeviceTokenLifetime() != "7 days" {
		t.Errorf("expires %s, described as %s", tok.ExpiresAt, e.svc.DeviceTokenLifetime())
	}
}

func TestDeviceRequestsAreBounded(t *testing.T) {
	e := newEnv(t)
	for i := range meta.MaxDeviceRequestsPerClient {
		if _, err := e.svc.StartDevice(t.Context(), "198.51.100.7"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	_, err := e.svc.StartDevice(t.Context(), "198.51.100.7")
	wantError(t, "one more from the same client", err, 429, "Too many sign-ins")
	if _, err := e.svc.StartDevice(t.Context(), "198.51.100.8"); err != nil {
		t.Errorf("another client: %v", err)
	}
}
