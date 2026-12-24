package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
	"path/filepath"
)

type sessionStore struct {
	fakeStore
	sessions map[string]meta.Session
}

func (s *sessionStore) CreateSession(_ context.Context, sess meta.Session) error {
	s.sessions[sess.ID] = sess
	return nil
}

func (s *sessionStore) GetSession(_ context.Context, id string) (meta.Session, error) {
	if s.err != nil {
		return meta.Session{}, s.err
	}
	sess, ok := s.sessions[id]
	if !ok {
		return meta.Session{}, meta.ErrNotFound
	}
	return sess, nil
}

func (s *sessionStore) DeleteSession(_ context.Context, id string) error {
	delete(s.sessions, id)
	return nil
}

func newSessions() (*Sessions, *sessionStore, *time.Time) {
	clock := now
	store := &sessionStore{sessions: map[string]meta.Session{}}
	store.users = map[int64]meta.User{3: {ID: 3, Email: "dev@example.com", Role: meta.RoleAdmin}}
	return &Sessions{Store: store, Lifetime: time.Hour, Now: func() time.Time { return clock }}, store, &clock
}

func withCookie(value string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: SessionCookie, Value: value})
	return r
}

func TestSessionLifecycle(t *testing.T) {
	s, store, clock := newSessions()
	value, sess, err := s.Start(t.Context(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(value) != 64 || len(sess.CSRF) != 64 || sess.CSRF == value {
		t.Errorf("cookie %q, CSRF %q", value, sess.CSRF)
	}
	// The cookie's value is not what is stored.
	if _, stored := store.sessions[value]; stored || strings.Contains(fmt.Sprint(store.sessions), value) {
		t.Error("the session is stored under the cookie's own value")
	}
	if !sess.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Errorf("expires at %v", sess.ExpiresAt)
	}

	actor, got, err := s.Lookup(withCookie(value))
	if err != nil {
		t.Fatal(err)
	}
	if !actor.Session || actor.User.ID != 3 || !actor.IsAdmin() || got.CSRF != sess.CSRF {
		t.Errorf("actor = %+v, session = %+v", actor, got)
	}

	other, _, _ := s.Start(t.Context(), 3)
	if other == value {
		t.Fatal("two sessions share a cookie value")
	}

	*clock = now.Add(59 * time.Minute)
	if _, _, err := s.Lookup(withCookie(value)); err != nil {
		t.Errorf("one minute before expiry: %v", err)
	}
	*clock = now.Add(time.Hour)
	if _, _, err := s.Lookup(withCookie(value)); !errors.Is(err, ErrNoSession) {
		t.Errorf("at expiry: error = %v, want ErrNoSession", err)
	}

	*clock = now
	if err := s.End(withCookie(value)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Lookup(withCookie(value)); !errors.Is(err, ErrNoSession) {
		t.Errorf("after sign-out: error = %v", err)
	}
	if _, _, err := s.Lookup(withCookie(other)); err != nil {
		t.Errorf("signing out of one session ended another: %v", err)
	}
	if err := s.End(httptest.NewRequest("GET", "/", nil)); err != nil {
		t.Errorf("ending no session: %v", err)
	}
}

func TestSessionRefusals(t *testing.T) {
	s, store, _ := newSessions()
	value, _, _ := s.Start(t.Context(), 3)

	for name, r := range map[string]*http.Request{
		"no cookie":      httptest.NewRequest("GET", "/", nil),
		"empty cookie":   withCookie(""),
		"short cookie":   withCookie("abc"),
		"wrong cookie":   withCookie(strings.Repeat("0", 64)),
		"changed cookie": withCookie(value[:63] + "x"),
	} {
		if _, _, err := s.Lookup(r); !errors.Is(err, ErrNoSession) {
			t.Errorf("%s: error = %v, want ErrNoSession", name, err)
		}
	}

	u := store.users[3]
	u.Disabled = true
	store.users[3] = u
	if _, _, err := s.Lookup(withCookie(value)); !errors.Is(err, ErrNoSession) {
		t.Errorf("disabled user: error = %v", err)
	}
	delete(store.users, 3)
	if _, _, err := s.Lookup(withCookie(value)); !errors.Is(err, ErrNoSession) {
		t.Errorf("deleted user: error = %v", err)
	}

	store.err = errors.New("database is down")
	if _, _, err := s.Lookup(withCookie(value)); err == nil || errors.Is(err, ErrNoSession) {
		t.Errorf("store failure: error = %v; it must not look like a missing session", err)
	}
}

func TestSessionCookieAttributes(t *testing.T) {
	s, _, _ := newSessions()
	cases := []struct {
		base   string
		path   string
		secure bool
	}{
		{"https://pub.example.com", "/", true},
		{"https://example.com/tools/pub", "/tools/pub", true},
		{"http://localhost:4000", "/", false},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		s.SetCookie(w, c.base, "v", now.Add(time.Hour))
		cookies := w.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("%s: %d cookies", c.base, len(cookies))
		}
		got := cookies[0]
		if got.Name != SessionCookie || got.Value != "v" || got.Path != c.path || got.Secure != c.secure ||
			!got.HttpOnly || got.SameSite != http.SameSiteLaxMode || got.Domain != "" {
			t.Errorf("%s: cookie = %+v", c.base, got)
		}

		w = httptest.NewRecorder()
		s.ClearCookie(w, c.base)
		cleared := w.Result().Cookies()[0]
		if cleared.MaxAge >= 0 || cleared.Path != c.path || cleared.Value != "" {
			t.Errorf("%s: clearing cookie = %+v", c.base, cleared)
		}
	}
}

func TestCheckCSRF(t *testing.T) {
	const base = "https://pub.example.com/tools"
	sess := meta.Session{CSRF: strings.Repeat("a", 64)}
	form := func(token string) *http.Request {
		r := httptest.NewRequest("POST", "/x", strings.NewReader(url.Values{CSRFField: {token}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r
	}
	header := func(token string) *http.Request {
		r := httptest.NewRequest("POST", "/x", strings.NewReader(`{}`))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set(CSRFHeader, token)
		}
		return r
	}
	with := func(r *http.Request, origin string) *http.Request {
		r.Header.Set("Origin", origin)
		return r
	}

	ok := map[string]*http.Request{
		"form field":                 form(sess.CSRF),
		"header":                     header(sess.CSRF),
		"header with our origin":     with(header(sess.CSRF), "https://pub.example.com"),
		"origin in a different case": with(header(sess.CSRF), "HTTPS://PUB.EXAMPLE.COM"),
	}
	for name, r := range ok {
		if err := CheckCSRF(r, sess, base); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	bad := map[string]*http.Request{
		"no token":                header(""),
		"wrong token":             header(strings.Repeat("b", 64)),
		"token prefix":            header(sess.CSRF[:63]),
		"empty form field":        form(""),
		"another site":            with(header(sess.CSRF), "https://evil.example.com"),
		"same host over http":     with(header(sess.CSRF), "http://pub.example.com"),
		"same host, another port": with(header(sess.CSRF), "https://pub.example.com:8443"),
		"a lookalike subdomain":   with(header(sess.CSRF), "https://pub.example.com.evil.net"),
		"opaque origin":           with(header(sess.CSRF), "null"),
		// A JSON body is never searched for the token: only the header counts.
		"token in a JSON body only": httptest.NewRequest("POST", "/x", strings.NewReader(`{"csrf":"`+sess.CSRF+`"}`)),
	}
	for name, r := range bad {
		if err := CheckCSRF(r, sess, base); !errors.Is(err, ErrCSRF) {
			t.Errorf("%s: error = %v, want ErrCSRF", name, err)
		}
	}
	// A session without a token (which the store refuses to create) must
	// not be matched by an empty one.
	if err := CheckCSRF(header(""), meta.Session{}, base); !errors.Is(err, ErrCSRF) {
		t.Error("an empty token matched an empty session token")
	}
}

func TestPasswords(t *testing.T) {
	const password = "correct horse battery"
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "pbkdf2-sha256$600000$") || strings.Contains(hash, password) {
		t.Errorf("hash = %q", hash)
	}
	again, _ := HashPassword(password)
	if again == hash {
		t.Error("two hashes of one password are identical: the salt is not random")
	}
	if !VerifyPassword(hash, password) || !VerifyPassword(again, password) {
		t.Error("the right password was refused")
	}

	for name, attempt := range map[string]string{
		"wrong":        "incorrect horse battery",
		"prefix":       password[:len(password)-1],
		"extended":     password + "x",
		"empty":        "",
		"case":         strings.ToUpper(password),
		"far too long": strings.Repeat("a", MaxPasswordLength+1),
	} {
		if VerifyPassword(hash, attempt) {
			t.Errorf("%s password was accepted", name)
		}
	}
	for name, stored := range map[string]string{
		"no password set": "",
		"garbage":         "not a hash",
		"other scheme":    "bcrypt$10$abc$def",
		"zero iterations": "pbkdf2-sha256$0$AAAA$AAAA",
		"huge iterations": "pbkdf2-sha256$99999999999$AAAA$AAAA",
		"bad base64":      "pbkdf2-sha256$1000$!!!$!!!",
		"empty key":       "pbkdf2-sha256$1000$AAAA$",
	} {
		if VerifyPassword(stored, password) || VerifyPassword(stored, "") {
			t.Errorf("%s: a password was accepted", name)
		}
	}

	// A hash made with another cost still verifies, so the cost can be raised.
	old, _ := hashPassword(password, []byte("0123456789abcdef"), 1000)
	if !VerifyPassword(old, password) || VerifyPassword(old, "x") {
		t.Error("a hash with a different iteration count did not verify correctly")
	}

	for _, short := range []string{"", "short", "123456789"} {
		if _, err := HashPassword(short); err == nil {
			t.Errorf("password %q was accepted", short)
		}
	}
	if _, err := HashPassword(strings.Repeat("a", MaxPasswordLength+1)); err == nil {
		t.Error("an overlong password was accepted")
	}
	// Length is counted in characters, not bytes.
	if err := CheckPassword("ééééé"); err == nil {
		t.Error("five two-byte characters passed as ten")
	}
	if err := CheckPassword("éééééééééé"); err != nil {
		t.Errorf("ten characters refused: %v", err)
	}
}

func TestLimiter(t *testing.T) {
	ctx := t.Context()
	store, err := sqlstore.OpenSQLite(ctx, filepath.Join(t.TempDir(), "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for name, backing := range map[string]AttemptStore{"in memory": nil, "in the database": store} {
		t.Run(name, func(t *testing.T) {
			clock := now
			l := &Limiter{Max: 3, Window: 10 * time.Minute, Now: func() time.Time { return clock }, Store: backing}
			if !l.Allowed(ctx, "a") {
				t.Fatal("a fresh key is refused")
			}
			for range 2 {
				l.Fail(ctx, "a")
			}
			if !l.Allowed(ctx, "a") {
				t.Error("refused after 2 of 3 failures")
			}
			l.Fail(ctx, "a")
			if l.Allowed(ctx, "a") {
				t.Error("allowed after 3 failures")
			}
			if !l.Allowed(ctx, "b") {
				t.Error("one key's failures block another")
			}

			clock = now.Add(9 * time.Minute)
			if l.Allowed(ctx, "a") {
				t.Error("allowed again before the window ended")
			}
			clock = now.Add(10*time.Minute + time.Second)
			if !l.Allowed(ctx, "a") {
				t.Error("still refused after the window ended")
			}

			for range 3 {
				l.Fail(ctx, "c")
			}
			l.Reset(ctx, "c")
			if !l.Allowed(ctx, "c") {
				t.Error("refused after a reset")
			}
		})
	}

	t.Run("shared by processes", func(t *testing.T) {
		clock := func() time.Time { return now }
		one := &Limiter{Max: 2, Window: time.Hour, Now: clock, Store: store}
		two := &Limiter{Max: 2, Window: time.Hour, Now: clock, Store: store}
		one.Fail(ctx, "account:eve@example.com")
		two.Fail(ctx, "account:eve@example.com")
		if one.Allowed(ctx, "account:eve@example.com") || two.Allowed(ctx, "account:eve@example.com") {
			t.Error("failures at two processes were not counted together")
		}
		// What is stored does not name the account.
		rows, err := store.Attempts(ctx, "account:eve@example.com", time.Time{})
		if err != nil || rows != 0 {
			t.Errorf("the key is stored as written: %d, %v", rows, err)
		}
	})

	t.Run("falls back to memory", func(t *testing.T) {
		broken, err := sqlstore.OpenSQLite(ctx, filepath.Join(t.TempDir(), "gone.db"))
		if err != nil {
			t.Fatal(err)
		}
		broken.Close()
		l := &Limiter{Max: 2, Window: time.Hour, Now: func() time.Time { return now }, Store: broken}
		l.Fail(ctx, "a")
		if !l.Allowed(ctx, "a") {
			t.Error("refused after one failure")
		}
		l.Fail(ctx, "a")
		if l.Allowed(ctx, "a") {
			t.Error("the limit is not kept while the database is away")
		}
	})

	t.Run("bounded", func(t *testing.T) {
		// A flood of distinct keys does not grow the table without bound.
		l := &Limiter{Max: 3, Window: 10 * time.Minute, Now: func() time.Time { return now }}
		for i := range maxLimiterEntries + 50 {
			l.Fail(ctx, fmt.Sprint("flood-", i))
		}
		if len(l.entries) > maxLimiterEntries {
			t.Errorf("%d entries kept", len(l.entries))
		}
	})
}
