package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// TrustedRule lets a workload publish without a stored secret: a CI job
// presents the identity token its platform issued for it (GitHub Actions,
// GitLab CI, any OpenID Connect issuer), and if the token matches the rule,
// the job acts as User with a publish credential limited to Packages.
type TrustedRule struct {
	// Issuer is the token's issuer, such as
	// https://token.actions.githubusercontent.com.
	Issuer string
	// Audience is what the token must have been issued for: this server.
	Audience string
	// Claims must all be matched by the token; "*" in a value stands for
	// any run of characters. At least one is required: without any, every
	// job on the platform would match.
	Claims map[string]string
	// User is the email address of the pubpkg user the job acts as.
	User string
	// Packages is the name or pattern the job may publish.
	Packages string
}

// Trusted checks workload identity tokens against rules.
type Trusted struct {
	Rules []TrustedRule
	Users interface {
		GetUserByEmail(ctx context.Context, email string) (meta.User, error)
	}
	// Client fetches the issuers' keys; nil means a client with a timeout.
	Client *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Logger, if set, is told why a token was refused. The client is told
	// only that it was, so this is where to look when a CI job cannot
	// publish.
	Logger *slog.Logger

	mu        sync.Mutex
	verifiers map[string]*oidc.IDTokenVerifier
}

// looksLikeJWT reports whether a bearer token is a signed JWT and not a
// token of pubpkg's own.
func looksLikeJWT(token string) bool {
	return !strings.HasPrefix(token, TokenPrefix) && strings.Count(token, ".") == 2
}

// issuerOf reads the issuer from a token without trusting it: only to find
// whose keys to check the signature with.
func issuerOf(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var c struct {
		Issuer string `json:"iss"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return ""
	}
	return c.Issuer
}

func (t *Trusted) verifier(ctx context.Context, issuer string) (*oidc.IDTokenVerifier, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v := t.verifiers[issuer]; v != nil {
		return v, nil
	}
	client := t.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	// The provider keeps this context to fetch keys later, so it must not
	// be the request's.
	provider, err := oidc.NewProvider(oidc.ClientContext(context.WithoutCancel(ctx), client), issuer)
	if err != nil {
		return nil, fmt.Errorf("auth: reading the configuration of issuer %s: %w", issuer, err)
	}
	// The audience is checked per rule, below.
	v := provider.Verifier(&oidc.Config{SkipClientIDCheck: true, Now: t.Now})
	if t.verifiers == nil {
		t.verifiers = map[string]*oidc.IDTokenVerifier{}
	}
	t.verifiers[issuer] = v
	return v, nil
}

// Identity describes the workload a trusted token named, for the audit log.
type Identity struct {
	Issuer  string
	Subject string
	// Claims are the claims the matching rule asked for, as the token had
	// them.
	Claims map[string]string
}

func (i Identity) String() string {
	keys := make([]string, 0, len(i.Claims))
	for k := range i.Claims {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := []string{i.Issuer}
	for _, k := range keys {
		parts = append(parts, k+"="+i.Claims[k])
	}
	return strings.Join(parts, " ")
}

// Authenticate checks an identity token. It returns ErrInvalidToken when the
// token is not acceptable or matches no rule; other errors are failures to
// check, such as an issuer that cannot be reached.
func (t *Trusted) Authenticate(ctx context.Context, token string) (*access.Actor, error) {
	issuer := issuerOf(token)
	var rules []TrustedRule
	for _, r := range t.Rules {
		if r.Issuer == issuer {
			rules = append(rules, r)
		}
	}
	if issuer == "" || len(rules) == 0 {
		return nil, ErrInvalidToken
	}
	v, err := t.verifier(ctx, issuer)
	if err != nil {
		return nil, err
	}
	// Signature, issuer and expiry.
	idToken, err := v.Verify(ctx, token)
	if err != nil {
		t.refused(ctx, "the token did not verify", "issuer", issuer, "error", err)
		return nil, ErrInvalidToken
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, ErrInvalidToken
	}

	for _, r := range rules {
		matched, ok := r.match(idToken.Audience, claims)
		if !ok {
			continue
		}
		u, err := t.Users.GetUserByEmail(ctx, r.User)
		if err != nil || u.Disabled {
			// The rule names a user that is not there, or was disabled to
			// stop exactly this.
			t.refused(ctx, "the matching rule's user does not exist or is disabled", "issuer", issuer, "user", r.User)
			continue
		}
		return &access.Actor{
			User: u, Scope: meta.ScopePublish, Packages: r.Packages,
			Workload: Identity{Issuer: issuer, Subject: idToken.Subject, Claims: matched}.String(),
		}, nil
	}
	t.refused(ctx, "the token matches no trusted publishing rule",
		"issuer", issuer, "subject", idToken.Subject, "audience", idToken.Audience)
	return nil, ErrInvalidToken
}

func (t *Trusted) refused(ctx context.Context, why string, args ...any) {
	if t.Logger != nil {
		t.Logger.WarnContext(ctx, "identity token refused: "+why, args...)
	}
}

// match reports whether a verified token satisfies the rule, and the values
// of the claims it asked for.
func (r TrustedRule) match(audience []string, claims map[string]any) (map[string]string, bool) {
	found := false
	for _, a := range audience {
		if a == r.Audience {
			found = true
		}
	}
	if !found || len(r.Claims) == 0 {
		return nil, false
	}
	matched := map[string]string{}
	for name, pattern := range r.Claims {
		var value string
		switch v := claims[name].(type) {
		case string:
			value = v
		case bool:
			value = strconv.FormatBool(v)
		case float64:
			value = strconv.FormatFloat(v, 'f', -1, 64)
		default:
			return nil, false // absent, or not a plain value
		}
		if !access.Match(pattern, value) {
			return nil, false
		}
		matched[name] = value
	}
	return matched, true
}
