package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// SessionCookie is the name of the cookie that carries a browser session.
const SessionCookie = "pubpkg_session"

// CSRFHeader and CSRFField carry a session's CSRF token in a request.
const (
	CSRFHeader = "X-CSRF-Token"
	CSRFField  = "csrf"
)

var (
	// ErrNoSession means the request carries no usable session: none, an
	// unknown or expired one, or one whose user is disabled.
	ErrNoSession = errors.New("auth: no session")
	// ErrCSRF means a request that changes something did not prove that it
	// comes from this site's own pages.
	ErrCSRF = errors.New("auth: missing or wrong CSRF token")
)

// SessionStore is the part of meta.Store that sessions need.
type SessionStore interface {
	CreateSession(ctx context.Context, s meta.Session) error
	GetSession(ctx context.Context, id string) (meta.Session, error)
	DeleteSession(ctx context.Context, id string) error
	GetUser(ctx context.Context, id int64) (meta.User, error)
}

// Sessions manages browser sessions.
type Sessions struct {
	Store SessionStore
	// Lifetime is how long a session lasts from sign-in.
	Lifetime time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (s *Sessions) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b) // never fails; see crypto/rand
	return hex.EncodeToString(b)
}

func sessionID(cookieValue string) string {
	sum := sha256.Sum256([]byte(cookieValue))
	return hex.EncodeToString(sum[:])
}

// Start creates a session for a user and returns the value to put in the
// cookie. Only its hash is stored, so a copy of the database does not let
// anyone take over a session.
func (s *Sessions) Start(ctx context.Context, userID int64) (cookieValue string, sess meta.Session, err error) {
	cookieValue = randomHex(32)
	now := s.now()
	sess = meta.Session{
		ID:        sessionID(cookieValue),
		UserID:    userID,
		CSRF:      randomHex(32),
		CreatedAt: now,
		ExpiresAt: now.Add(s.Lifetime),
	}
	if err := s.Store.CreateSession(ctx, sess); err != nil {
		return "", meta.Session{}, err
	}
	return cookieValue, sess, nil
}

// Lookup returns the actor and session of a request, or ErrNoSession.
func (s *Sessions) Lookup(r *http.Request) (*access.Actor, meta.Session, error) {
	c, err := r.Cookie(SessionCookie)
	if err != nil || len(c.Value) != 64 {
		return nil, meta.Session{}, ErrNoSession
	}
	sess, err := s.Store.GetSession(r.Context(), sessionID(c.Value))
	if errors.Is(err, meta.ErrNotFound) {
		return nil, meta.Session{}, ErrNoSession
	}
	if err != nil {
		return nil, meta.Session{}, err
	}
	if !s.now().Before(sess.ExpiresAt) {
		return nil, meta.Session{}, ErrNoSession
	}
	u, err := s.Store.GetUser(r.Context(), sess.UserID)
	if errors.Is(err, meta.ErrNotFound) {
		return nil, meta.Session{}, ErrNoSession
	}
	if err != nil {
		return nil, meta.Session{}, err
	}
	if u.Disabled {
		return nil, meta.Session{}, ErrNoSession
	}
	return &access.Actor{User: u, Session: true}, sess, nil
}

// End deletes the request's session, if it has one.
func (s *Sessions) End(r *http.Request) error {
	c, err := r.Cookie(SessionCookie)
	if err != nil {
		return nil
	}
	return s.Store.DeleteSession(r.Context(), sessionID(c.Value))
}

// cookiePath is the path part of the server's public address, so that the
// cookie is not sent to other applications on the same host.
func cookiePath(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && u.Path != "" {
		return u.Path
	}
	return "/"
}

// CookiePath is the path to give a cookie of the server at baseURL, so that
// it is not sent to other applications on the same host.
func CookiePath(baseURL string) string { return cookiePath(baseURL) }

// SecureCookies reports whether cookies of the server at baseURL should be
// limited to HTTPS.
func SecureCookies(baseURL string) bool { return strings.HasPrefix(baseURL, "https://") }

// RandomToken returns a random value of n bytes, in hex.
func RandomToken(n int) string { return randomHex(n) }

// SetCookie sends the session cookie. baseURL is the server's public
// address, which decides the cookie's path and whether it is HTTPS-only.
func (s *Sessions) SetCookie(w http.ResponseWriter, baseURL, value string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    value,
		Path:     cookiePath(baseURL),
		Expires:  expires,
		HttpOnly: true,
		Secure:   strings.HasPrefix(baseURL, "https://"),
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearCookie removes the session cookie.
func (s *Sessions) ClearCookie(w http.ResponseWriter, baseURL string) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Path:     cookiePath(baseURL),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   strings.HasPrefix(baseURL, "https://"),
		SameSite: http.SameSiteLaxMode,
	})
}

// CheckCSRF verifies that a request which changes something, made with a
// session, comes from this site's own pages: it must carry the session's
// CSRF token, in the CSRFHeader header or the CSRFField form field, and if
// the browser says where the request comes from, that must be this site.
func CheckCSRF(r *http.Request, sess meta.Session, baseURL string) error {
	if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, baseURL) {
		return ErrCSRF
	}
	token := r.Header.Get(CSRFHeader)
	if token == "" {
		ct := r.Header.Get("Content-Type")
		if strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
			token = r.PostFormValue(CSRFField)
		}
	}
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(sess.CSRF)) != 1 {
		return ErrCSRF
	}
	return nil
}

func sameOrigin(origin, baseURL string) bool {
	o, err1 := url.Parse(origin)
	b, err2 := url.Parse(baseURL)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(o.Scheme, b.Scheme) && strings.EqualFold(o.Host, b.Host)
}
