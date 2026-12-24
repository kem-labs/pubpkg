package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

type fakeStore struct {
	tokens  map[string]meta.Token
	users   map[int64]meta.User
	touched map[int64]time.Time
	err     error
}

func (f *fakeStore) GetUser(_ context.Context, id int64) (meta.User, error) {
	if f.err != nil {
		return meta.User{}, f.err
	}
	u, ok := f.users[id]
	if !ok {
		return meta.User{}, meta.ErrNotFound
	}
	return u, nil
}

func (f *fakeStore) GetTokenByHash(_ context.Context, hash string) (meta.Token, error) {
	if f.err != nil {
		return meta.Token{}, f.err
	}
	t, ok := f.tokens[hash]
	if !ok {
		return meta.Token{}, meta.ErrNotFound
	}
	return t, nil
}

func (f *fakeStore) TouchToken(_ context.Context, id int64, at time.Time) error {
	if f.touched == nil {
		f.touched = map[int64]time.Time{}
	}
	f.touched[id] = at
	return errors.New("touch failures must be ignored")
}

func request(header string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	if header != "" {
		r.Header.Set("Authorization", header)
	}
	return r
}

var now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func setup(mutate func(*meta.Token)) (*Authenticator, *fakeStore, string) {
	secret, hash := NewToken()
	t := meta.Token{ID: 7, UserID: 3, Name: "ci", Owner: "dev@example.com", Hash: hash, Scope: meta.ScopePublish, Packages: "acme_*", CreatedAt: now.Add(-time.Hour)}
	if mutate != nil {
		mutate(&t)
	}
	store := &fakeStore{
		tokens: map[string]meta.Token{hash: t},
		users:  map[int64]meta.User{3: {ID: 3, Email: "dev@example.com", Role: meta.RoleMember}},
	}
	return &Authenticator{Store: store, Now: func() time.Time { return now }}, store, secret
}

func TestNewToken(t *testing.T) {
	secret, hash := NewToken()
	// The specification requires tokens to match this expression.
	if !regexp.MustCompile(`^[a-zA-Z0-9._~+/=-]+$`).MatchString(secret) {
		t.Errorf("token %q uses characters the specification does not allow", secret)
	}
	if !strings.HasPrefix(secret, TokenPrefix) || len(secret) != len(TokenPrefix)+64 {
		t.Errorf("token %q has an unexpected shape", secret)
	}
	if hash != HashToken(secret) || len(hash) != 64 || strings.Contains(secret, hash) {
		t.Errorf("hash %q is wrong", hash)
	}
	other, _ := NewToken()
	if other == secret {
		t.Error("two tokens are identical")
	}
}

func TestAuthenticateValidToken(t *testing.T) {
	a, store, secret := setup(nil)
	for _, header := range []string{"Bearer " + secret, "bearer " + secret, "BEARER   " + secret + " "} {
		p, err := a.Authenticate(request(header))
		if err != nil {
			t.Fatalf("%q: %v", header, err)
		}
		if p.TokenID != 7 || p.User.ID != 3 || p.User.Email != "dev@example.com" || p.Scope != meta.ScopePublish || p.Packages != "acme_*" || p.Session {
			t.Errorf("actor = %+v", p)
		}
	}
	if !store.touched[7].Equal(now) {
		t.Error("last-used time was not recorded")
	}
}

func TestNoCredentials(t *testing.T) {
	a, _, secret := setup(nil)
	for _, header := range []string{"", "Bearer", "Bearer ", "Basic dXNlcjpwYXNz", secret, "Token " + secret} {
		if _, err := a.Authenticate(request(header)); !errors.Is(err, ErrNoCredentials) {
			t.Errorf("%q: error = %v, want ErrNoCredentials", header, err)
		}
	}
}

func TestInvalidTokens(t *testing.T) {
	a, _, secret := setup(nil)
	bad := []string{
		"Bearer wrong",
		"Bearer " + secret + "x",
		"Bearer " + secret[:len(secret)-1],
		"Bearer " + strings.ToUpper(secret),
		"Bearer has space",
		"Bearer semi;colon",
		"Bearer " + strings.Repeat("a", 513),
	}
	for _, header := range bad {
		if _, err := a.Authenticate(request(header)); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%q: error = %v, want ErrInvalidToken", header, err)
		}
	}
}

func TestRevokedAndExpired(t *testing.T) {
	cases := map[string]struct {
		mutate func(*meta.Token)
		valid  bool
	}{
		"revoked":             {func(t *meta.Token) { t.RevokedAt = now.Add(-time.Minute) }, false},
		"expired":             {func(t *meta.Token) { t.ExpiresAt = now.Add(-time.Second) }, false},
		"expires exactly now": {func(t *meta.Token) { t.ExpiresAt = now }, false},
		"expires later":       {func(t *meta.Token) { t.ExpiresAt = now.Add(time.Second) }, true},
	}
	for name, c := range cases {
		a, _, secret := setup(c.mutate)
		_, err := a.Authenticate(request("Bearer " + secret))
		if c.valid && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !c.valid && !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: error = %v, want ErrInvalidToken", name, err)
		}
	}
}

func TestTokenOfDisabledOrMissingUser(t *testing.T) {
	a, store, secret := setup(nil)
	u := store.users[3]
	u.Disabled = true
	store.users[3] = u
	if _, err := a.Authenticate(request("Bearer " + secret)); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("disabled user: error = %v, want ErrInvalidToken", err)
	}
	if len(store.touched) != 0 {
		t.Error("a refused token had its last-used time updated")
	}
	delete(store.users, 3)
	if _, err := a.Authenticate(request("Bearer " + secret)); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("missing user: error = %v, want ErrInvalidToken", err)
	}
}

func TestRecentlyUsedTokenIsNotTouched(t *testing.T) {
	a, store, secret := setup(func(t *meta.Token) { t.LastUsedAt = now.Add(-30 * time.Second) })
	if _, err := a.Authenticate(request("Bearer " + secret)); err != nil {
		t.Fatal(err)
	}
	if len(store.touched) != 0 {
		t.Error("a token used 30 seconds ago was written to again")
	}
}

func TestStoreFailureIsNotAnAuthFailure(t *testing.T) {
	a, store, secret := setup(nil)
	store.err = errors.New("database is down")
	_, err := a.Authenticate(request("Bearer " + secret))
	if err == nil || errors.Is(err, ErrInvalidToken) || errors.Is(err, ErrNoCredentials) {
		t.Errorf("error = %v; a store failure must not look like a bad token", err)
	}
}

func TestSystemTokens(t *testing.T) {
	var none *SystemTokens
	if none.lookup("pubpkg_x") != nil {
		t.Error("no system tokens, yet one was found")
	}
	st := &SystemTokens{}
	actor := &access.Actor{User: meta.User{ID: 7, Email: "ada@example.com"}, Scope: meta.ScopeRead}
	secret, revoke := st.Issue(actor)
	other, _ := st.Issue(&access.Actor{})
	if secret == other || !wellFormed(secret) {
		t.Fatalf("issued %q and %q", secret, other)
	}
	a := &Authenticator{System: st}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	if got, err := a.Authenticate(req); err != nil || got != actor {
		t.Errorf("with the token: %+v, %v", got, err)
	}
	revoke()
	revoke() // harmless twice
	if st.lookup(secret) != nil || st.lookup(other) == nil {
		t.Error("revoking one token must end that one only")
	}
}
