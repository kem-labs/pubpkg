package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// OIDC describes the identity provider people may sign in through. Any
// provider that implements OpenID Connect discovery works.
type OIDC struct {
	// Name is how the provider is called on the sign-in button.
	Name string
	// Issuer is the provider's issuer URL, under which its discovery
	// document is found.
	Issuer       string
	ClientID     string
	ClientSecret string
	// Scopes are requested in addition to "openid".
	Scopes []string

	// AllowedDomains, if not empty, limits who may sign in to email
	// addresses of these domains.
	AllowedDomains []string
	// GroupsClaim names the claim that lists a user's groups.
	GroupsClaim string
	// AllowedGroups, if not empty, limits who may sign in to members of
	// one of these groups.
	AllowedGroups []string
	// AdminGroups, if not empty, decides who is an administrator among the
	// users the provider created: members of one of these groups are, and
	// the others are not.
	AdminGroups []string
	// SyncGroups makes a user a member of each pubpkg group that has the
	// name of one of their groups at the provider, and of no other group
	// they were put in this way.
	SyncGroups bool

	// Client is used to talk to the provider; nil means a client with a
	// 15 second timeout.
	Client *http.Client

	mu       sync.Mutex
	provider *oidc.Provider
}

func (o *OIDC) client() *http.Client {
	if o.Client != nil {
		return o.Client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// discover loads the provider's configuration. It is done when first
// needed, and again after a failure, so that the server starts and serves
// packages while the provider is unreachable.
func (o *OIDC) discover(ctx context.Context) (*oidc.Provider, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider != nil {
		return o.provider, nil
	}
	// The provider keeps this context for fetching its keys later, so it
	// must outlive the request.
	p, err := oidc.NewProvider(oidc.ClientContext(context.Background(), o.client()), o.Issuer)
	if err != nil {
		return nil, err
	}
	o.provider = p
	return p, nil
}

func (o *OIDC) config(p *oidc.Provider, base string) *oauth2.Config {
	scopes := []string{oidc.ScopeOpenID}
	for _, s := range o.Scopes {
		if s != oidc.ScopeOpenID {
			scopes = append(scopes, s)
		}
	}
	return &oauth2.Config{
		ClientID: o.ClientID, ClientSecret: o.ClientSecret, Endpoint: p.Endpoint(),
		RedirectURL: base + "/auth/oidc/callback", Scopes: scopes,
	}
}

// identity is what the provider says about who signed in.
type identity struct {
	Email    string
	Verified *bool
	Name     string
	Groups   []string
}

// refusal is a reason not to sign someone in that they may be told.
type refusal struct{ text string }

func (e *refusal) Error() string { return e.text }

func refuse(format string, args ...any) error { return &refusal{fmt.Sprintf(format, args...)} }

func (w *Web) oidcLogin(rw http.ResponseWriter, r *http.Request) {
	if w.OIDC == nil {
		http.NotFound(rw, r)
		return
	}
	p, err := w.OIDC.discover(r.Context())
	if err != nil {
		w.Logger.ErrorContext(r.Context(), "identity provider discovery failed", "issuer", w.OIDC.Issuer, "error", err)
		w.loginError(rw, r, http.StatusBadGateway, "", "The identity provider cannot be reached right now. Try again later.")
		return
	}
	// These three tie the provider's answer to this browser and to this
	// attempt; they travel in a cookie that only this server reads.
	state, nonce, verifier := auth.RandomToken(16), auth.RandomToken(16), oauth2.GenerateVerifier()
	w.setCookie(rw, r, oidcCookie, state+"."+nonce+"."+verifier, 600)
	target := w.OIDC.config(p, w.Base.Base(r)).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
	http.Redirect(rw, r, target, http.StatusFound)
}

func (w *Web) oidcCallback(rw http.ResponseWriter, r *http.Request) {
	if w.OIDC == nil {
		http.NotFound(rw, r)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	c, err := r.Cookie(oidcCookie)
	w.setCookie(rw, r, oidcCookie, "", -1)
	parts := []string{}
	if err == nil {
		parts = strings.Split(c.Value, ".")
	}
	if len(parts) != 3 || q.Get("state") == "" || subtle.ConstantTimeCompare([]byte(parts[0]), []byte(q.Get("state"))) != 1 {
		w.loginError(rw, r, http.StatusBadRequest, "", "That sign-in attempt had expired or was started in another browser. Try again.")
		return
	}
	if code := q.Get("error"); code != "" {
		w.Logger.WarnContext(ctx, "identity provider refused the sign-in", "error", code, "description", q.Get("error_description"))
		w.loginError(rw, r, http.StatusForbidden, "", "The identity provider did not sign you in.")
		return
	}

	id, err := w.OIDC.exchange(ctx, w.Base.Base(r), q.Get("code"), parts[1], parts[2])
	if err != nil {
		w.Logger.ErrorContext(ctx, "OIDC sign-in failed", "error", err)
		w.loginError(rw, r, http.StatusBadGateway, "", "Signing in through the identity provider failed. Try again; if it keeps failing, tell this server's administrator.")
		return
	}
	u, err := w.oidcUser(ctx, id)
	var refused *refusal
	if errors.As(err, &refused) {
		w.Audit.Record(ctx, audit.ActorAnonymous, "login.fail", meta.NormalizeEmail(id.Email), map[string]any{"method": "oidc", "reason": refused.text})
		w.loginError(rw, r, http.StatusForbidden, "", refused.text)
		return
	}
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	w.signIn(rw, r, u, "oidc", "")
}

// exchange trades the code the provider sent for the user's identity,
// checking everything that proves it is genuine and meant for this attempt.
func (o *OIDC) exchange(ctx context.Context, base, code, nonce, verifier string) (identity, error) {
	p, err := o.discover(ctx)
	if err != nil {
		return identity{}, fmt.Errorf("discovery: %w", err)
	}
	ctx = oidc.ClientContext(ctx, o.client())
	token, err := o.config(p, base).Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return identity{}, fmt.Errorf("exchanging the code: %w", err)
	}
	raw, _ := token.Extra("id_token").(string)
	if raw == "" {
		return identity{}, errors.New("the provider sent no ID token")
	}
	idToken, err := p.Verifier(&oidc.Config{ClientID: o.ClientID}).Verify(ctx, raw)
	if err != nil {
		return identity{}, fmt.Errorf("verifying the ID token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(nonce)) != 1 {
		return identity{}, errors.New("the ID token is not for this sign-in attempt")
	}
	claims := map[string]any{}
	if err := idToken.Claims(&claims); err != nil {
		return identity{}, fmt.Errorf("reading the ID token: %w", err)
	}
	// Some providers put the profile in the userinfo answer only.
	if s, _ := claims["email"].(string); s == "" {
		if info, err := p.UserInfo(ctx, oauth2.StaticTokenSource(token)); err == nil && info.Subject == idToken.Subject {
			more := map[string]any{}
			if info.Claims(&more) == nil {
				for k, v := range more {
					if _, has := claims[k]; !has {
						claims[k] = v
					}
				}
			}
		}
	}

	id := identity{}
	id.Email, _ = claims["email"].(string)
	id.Name, _ = claims["name"].(string)
	if v, ok := claims["email_verified"].(bool); ok {
		id.Verified = &v
	}
	claim := o.GroupsClaim
	if claim == "" {
		claim = "groups"
	}
	switch g := claims[claim].(type) {
	case string:
		id.Groups = []string{g}
	case []any:
		for _, v := range g {
			if s, ok := v.(string); ok {
				id.Groups = append(id.Groups, s)
			}
		}
	}
	return id, nil
}

func intersects(a, b []string) bool {
	return slices.ContainsFunc(a, func(s string) bool { return slices.Contains(b, s) })
}

// oidcUser finds or creates the pubpkg user for an identity and brings
// their role and groups up to date. People are matched by email address.
func (w *Web) oidcUser(ctx context.Context, id identity) (meta.User, error) {
	o := w.OIDC
	email := meta.NormalizeEmail(id.Email)
	if email == "" || !strings.Contains(email, "@") {
		return meta.User{}, refuse("The identity provider did not say what your email address is, which this server needs. Its administrator has to make the provider send the email claim.")
	}
	// Accounts are matched by address, so an address that the provider
	// says it has not checked could be someone else's.
	if id.Verified != nil && !*id.Verified {
		return meta.User{}, refuse("The identity provider has not verified your email address %s. Verify it there and sign in again.", email)
	}
	if len(o.AllowedDomains) > 0 {
		domain := email[strings.LastIndex(email, "@")+1:]
		if !slices.ContainsFunc(o.AllowedDomains, func(d string) bool { return strings.EqualFold(strings.TrimPrefix(d, "@"), domain) }) {
			return meta.User{}, refuse("Accounts of %s may not sign in to this server.", domain)
		}
	}
	admin := w.isAdminEmail(email) || intersects(id.Groups, o.AdminGroups)
	if len(o.AllowedGroups) > 0 && !admin && !intersects(id.Groups, o.AllowedGroups) {
		return meta.User{}, refuse("You are not in a group that may use this server. Ask its administrator for access.")
	}

	u, err := w.Meta.GetUserByEmail(ctx, email)
	switch {
	case errors.Is(err, meta.ErrNotFound):
		role := meta.RoleMember
		if admin {
			role = meta.RoleAdmin
		}
		u, err = w.Meta.CreateUser(ctx, meta.User{Email: email, Name: id.Name, Role: role, Source: meta.SourceOIDC, CreatedAt: w.now()})
		if errors.Is(err, meta.ErrExists) {
			// Two sign-ins of a new user at once.
			u, err = w.Meta.GetUserByEmail(ctx, email)
		}
		if err != nil {
			return meta.User{}, err
		}
		w.Audit.Record(ctx, email, "user.create", email, map[string]any{"role": u.Role, "source": meta.SourceOIDC})
	case err != nil:
		return meta.User{}, err
	}
	if u.Disabled {
		return meta.User{}, refuse("Your account on this server is disabled. Ask its administrator.")
	}

	before := u
	if u.Name == "" {
		u.Name = id.Name
	}
	switch {
	case admin:
		u.Role = meta.RoleAdmin
	case len(o.AdminGroups) > 0 && u.Source == meta.SourceOIDC:
		// The provider decides. Accounts made on this server keep the role
		// they were given here.
		u.Role = meta.RoleMember
	}
	if u != before {
		if err := w.Meta.UpdateUser(ctx, u); err != nil {
			return meta.User{}, err
		}
		if u.Role != before.Role {
			w.Audit.Record(ctx, email, "user.update", email, map[string]any{"role": u.Role, "reason": "identity provider"})
		}
	}
	if o.SyncGroups {
		if err := w.Meta.SyncUserGroups(ctx, u.ID, id.Groups); err != nil {
			return meta.User{}, err
		}
	}
	return u, nil
}
