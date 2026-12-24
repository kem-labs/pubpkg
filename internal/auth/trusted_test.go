package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// issuer is a stand-in for a CI platform's token issuer.
type issuer struct {
	url string
	key *rsa.PrivateKey
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i := &issuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": i.url, "jwks_uri": i.url + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
			"authorization_endpoint": i.url + "/auth", "token_endpoint": i.url + "/token",
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	i.url = srv.URL
	return i
}

func sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(claims)
	sig, err := signer.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	out, err := sig.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type users map[string]meta.User

func (u users) GetUserByEmail(_ context.Context, email string) (meta.User, error) {
	if user, ok := u[email]; ok {
		return user, nil
	}
	return meta.User{}, meta.ErrNotFound
}

func TestTrustedPublishing(t *testing.T) {
	ci := newIssuer(t)
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const audience = "https://pub.example.com"
	trusted := &Trusted{
		Users: users{
			"ci@example.com":   {ID: 7, Email: "ci@example.com", Role: meta.RoleMember},
			"gone@example.com": {ID: 8, Email: "gone@example.com", Disabled: true},
		},
		Now: func() time.Time { return clock },
		Rules: []TrustedRule{
			{Issuer: ci.url, Audience: audience, User: "ci@example.com", Packages: "acme_ui",
				Claims: map[string]string{"repository": "acme/acme_ui", "ref": "refs/tags/v*"}},
			{Issuer: ci.url, Audience: audience, User: "gone@example.com", Packages: "acme_*",
				Claims: map[string]string{"repository": "acme/disabled"}},
			{Issuer: ci.url, Audience: audience, User: "nobody@example.com", Packages: "acme_*",
				Claims: map[string]string{"repository": "acme/nobody"}},
		},
	}
	token := func(change func(c map[string]any)) string {
		c := map[string]any{
			"iss": ci.url, "aud": audience, "sub": "repo:acme/acme_ui:ref:refs/tags/v1.2.0",
			"iat": clock.Unix(), "exp": clock.Add(5 * time.Minute).Unix(),
			"repository": "acme/acme_ui", "ref": "refs/tags/v1.2.0",
		}
		if change != nil {
			change(c)
		}
		return sign(t, ci.key, c)
	}

	a, err := trusted.Authenticate(t.Context(), token(nil))
	if err != nil {
		t.Fatalf("a matching token: %v", err)
	}
	if a.User.ID != 7 || a.Scope != meta.ScopePublish || a.Packages != "acme_ui" || a.Session || a.CanManage() {
		t.Errorf("actor = %+v", a)
	}
	if want := ci.url + " ref=refs/tags/v1.2.0 repository=acme/acme_ui"; a.Workload != want {
		t.Errorf("workload = %q, want %q", a.Workload, want)
	}

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"another repository":                     token(func(c map[string]any) { c["repository"] = "mallory/acme_ui" }),
		"a repository that only starts the same": token(func(c map[string]any) { c["repository"] = "acme/acme_ui_fork" }),
		"a branch, not a tag":                    token(func(c map[string]any) { c["ref"] = "refs/heads/main" }),
		"a claim left out":                       token(func(c map[string]any) { delete(c, "ref") }),
		"a claim that is a list":                 token(func(c map[string]any) { c["ref"] = []string{"refs/tags/v1"} }),
		"issued for another service":             token(func(c map[string]any) { c["aud"] = "https://other.example.com" }),
		"expired":                                token(func(c map[string]any) { c["exp"] = clock.Add(-time.Minute).Unix() }),
		"another issuer":                         token(func(c map[string]any) { c["iss"] = "https://evil.example.com" }),
		"signed by someone else":                 sign(t, other, map[string]any{"iss": ci.url, "aud": audience, "exp": clock.Add(time.Minute).Unix(), "repository": "acme/acme_ui", "ref": "refs/tags/v1"}),
		"a disabled user":                        token(func(c map[string]any) { c["repository"] = "acme/disabled" }),
		"a user that does not exist":             token(func(c map[string]any) { c["repository"] = "acme/nobody" }),
		"not a token":                            "a.b.c",
	} {
		if a, err := trusted.Authenticate(t.Context(), bad); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: accepted, or the wrong error: %+v, %v", name, a, err)
		}
	}

	// The signature is checked, not just the claims: a token whose payload
	// was changed after signing is refused.
	parts := strings.Split(token(func(c map[string]any) { c["repository"] = "mallory/x" }), ".")
	good := strings.Split(token(nil), ".")
	if _, err := trusted.Authenticate(t.Context(), parts[0]+"."+good[1]+"."+parts[2]); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("a token with a swapped payload: %v", err)
	}
}

func TestAuthenticatorWithIdentityTokens(t *testing.T) {
	ci := newIssuer(t)
	now := time.Now()
	jwt := sign(t, ci.key, map[string]any{"iss": ci.url, "aud": "pub", "exp": now.Add(time.Minute).Unix(), "repository": "acme/x"})
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+jwt)

	// Without rules an identity token is just an invalid token, and the
	// issuer it names is never contacted.
	plain := &Authenticator{}
	if _, err := plain.Authenticate(req); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("without trusted publishing: %v", err)
	}

	with := &Authenticator{Trusted: &Trusted{
		Users: users{"ci@example.com": {ID: 7, Email: "ci@example.com"}},
		Rules: []TrustedRule{{Issuer: ci.url, Audience: "pub", User: "ci@example.com", Packages: "x", Claims: map[string]string{"repository": "acme/x"}}},
	}}
	a, err := with.Authenticate(req)
	if err != nil || a.User.ID != 7 || a.Workload == "" {
		t.Errorf("with trusted publishing: %+v, %v", a, err)
	}

	// An issuer that cannot be reached is a failure to check, not a verdict.
	down := &Authenticator{Trusted: &Trusted{
		Users: users{},
		Rules: []TrustedRule{{Issuer: "http://127.0.0.1:1", Audience: "pub", User: "ci@example.com", Packages: "x", Claims: map[string]string{"repository": "acme/x"}}},
	}}
	jwt = sign(t, ci.key, map[string]any{"iss": "http://127.0.0.1:1", "aud": "pub", "exp": now.Add(time.Minute).Unix()})
	req.Header.Set("Authorization", "Bearer "+jwt)
	if _, err := down.Authenticate(req); err == nil || errors.Is(err, ErrInvalidToken) {
		t.Errorf("with the issuer down: %v", err)
	}
}
