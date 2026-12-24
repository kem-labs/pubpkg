// Package auth authenticates requests with access tokens, as the pub
// repository specification describes: the client sends an opaque token in an
// "Authorization: Bearer" header.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

var (
	// ErrNoCredentials means the request carries no bearer token.
	ErrNoCredentials = errors.New("auth: no credentials")
	// ErrInvalidToken means the token is unknown, expired or revoked, or its
	// user is disabled. The cases are deliberately not distinguished to
	// callers.
	ErrInvalidToken = errors.New("auth: invalid token")
)

// TokenPrefix starts every token pubpkg issues, which makes a leaked token
// recognisable to people and to secret scanners.
const TokenPrefix = "pubpkg_"

// NewToken returns a new random secret and the hash to store for it. The
// secret has 256 bits of entropy, so a plain SHA-256 is a safe way to store
// it: there is nothing to brute-force.
func NewToken() (secret, hash string) {
	var b [32]byte
	rand.Read(b[:]) // never fails; see crypto/rand
	secret = TokenPrefix + hex.EncodeToString(b[:])
	return secret, HashToken(secret)
}

// HashToken returns the stored form of a secret.
func HashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// TokenStore is the part of meta.Store that token authentication needs.
type TokenStore interface {
	GetTokenByHash(ctx context.Context, hash string) (meta.Token, error)
	TouchToken(ctx context.Context, id int64, at time.Time) error
	GetUser(ctx context.Context, id int64) (meta.User, error)
}

// Authenticator turns a request's bearer token into an Actor.
type Authenticator struct {
	Store TokenStore
	// Trusted, if set, also accepts identity tokens of CI jobs.
	Trusted *Trusted
	// System, if set, holds credentials that exist only in this process,
	// which the server gives to its own helpers.
	System *SystemTokens
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// touchInterval limits how often a token's last-used time is written, so
// that a busy client does not cause a database write per request.
const touchInterval = time.Minute

// Authenticate identifies the caller of r. It returns ErrNoCredentials when
// there is no bearer token and ErrInvalidToken when the token is not
// acceptable; any other error is a failure to check.
func (a *Authenticator) Authenticate(r *http.Request) (*access.Actor, error) {
	secret, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		return nil, ErrNoCredentials
	}
	if !wellFormed(secret) {
		return nil, ErrInvalidToken
	}
	if actor := a.System.lookup(secret); actor != nil {
		return actor, nil
	}
	if looksLikeJWT(secret) {
		if a.Trusted == nil {
			return nil, ErrInvalidToken
		}
		return a.Trusted.Authenticate(r.Context(), secret)
	}

	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}

	t, err := a.Store.GetTokenByHash(r.Context(), HashToken(secret))
	if errors.Is(err, meta.ErrNotFound) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	if !t.RevokedAt.IsZero() || (!t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt)) {
		return nil, ErrInvalidToken
	}

	// A token is only as good as its user: disabling a user stops their
	// tokens at once, and a token left without a user is not usable.
	u, err := a.Store.GetUser(r.Context(), t.UserID)
	if errors.Is(err, meta.ErrNotFound) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, ErrInvalidToken
	}

	if now.Sub(t.LastUsedAt) >= touchInterval {
		// Best effort: failing to record the time must not fail the request,
		// and the write should finish even if the client disconnects.
		_ = a.Store.TouchToken(context.WithoutCancel(r.Context()), t.ID, now)
	}
	return &access.Actor{User: u, TokenID: t.ID, Scope: t.Scope, Packages: t.Packages}, nil
}

// bearerToken extracts the token from an Authorization header value.
func bearerToken(header string) (string, bool) {
	scheme, rest, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(rest)
	return token, token != ""
}

// wellFormed applies the character set the specification allows for tokens,
// and a length bound, before the value is hashed and looked up.
func wellFormed(token string) bool {
	// Identity tokens of CI platforms run to a few thousand characters.
	if len(token) > 8192 {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		ok := c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
			strings.IndexByte("._~+/=-", c) >= 0
		if !ok {
			return false
		}
	}
	return true
}

// Identifier finds out who makes a request, from a bearer token or from a
// browser session.
type Identifier struct {
	Tokens   *Authenticator
	Sessions *Sessions
}

// Identify returns the actor of r. A request with a bearer token is judged
// by the token alone, valid or not. Without one, a session cookie is used,
// and then the session is returned too, for the CSRF check. It returns
// ErrNoCredentials when the request has neither.
func (i *Identifier) Identify(r *http.Request) (*access.Actor, *meta.Session, error) {
	actor, err := i.Tokens.Authenticate(r)
	if !errors.Is(err, ErrNoCredentials) {
		return actor, nil, err
	}
	actor, sess, err := i.Sessions.Lookup(r)
	if errors.Is(err, ErrNoSession) {
		return nil, nil, ErrNoCredentials
	}
	if err != nil {
		return nil, nil, err
	}
	return actor, &sess, nil
}

// SystemTokens are credentials that are never stored: each stands for an
// actor for as long as the server's own work on that actor's behalf takes.
type SystemTokens struct {
	mu     sync.RWMutex
	actors map[string]*access.Actor // by the token's hash
}

// Issue returns a new token that authenticates as actor until revoke is
// called.
func (s *SystemTokens) Issue(actor *access.Actor) (secret string, revoke func()) {
	secret, hash := NewToken()
	s.mu.Lock()
	if s.actors == nil {
		s.actors = map[string]*access.Actor{}
	}
	s.actors[hash] = actor
	s.mu.Unlock()
	return secret, func() {
		s.mu.Lock()
		delete(s.actors, hash)
		s.mu.Unlock()
	}
}

func (s *SystemTokens) lookup(secret string) *access.Actor {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.actors[HashToken(secret)]
}
