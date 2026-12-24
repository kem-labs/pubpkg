package web_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/api/pub"
	"github.com/kem-labs/pubpkg/internal/archive"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/baseurl"
	"github.com/kem-labs/pubpkg/internal/catalog"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/registry"
	"github.com/kem-labs/pubpkg/internal/stats"
	blobfs "github.com/kem-labs/pubpkg/internal/store/blob/fs"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
	"github.com/kem-labs/pubpkg/internal/web"
)

const password = "correct horse battery"

type env struct {
	t      *testing.T
	meta   meta.Store
	manage *manage.Service
	web    *web.Web
	reg    *registry.Service
	index  *catalog.Catalog
	stats  *stats.Recorder
	srv    *httptest.Server
	base   string // the address browsers use, with any path prefix
	now    *time.Time
}

type options struct {
	noLocal     bool
	oidc        *web.OIDC
	adminEmails []string
	prefix      string
	maxLifetime time.Duration
	// readMode is who may read packages; empty means private.
	readMode string
	site     web.Site
	upstream string
}

func newEnv(t *testing.T, o options) *env {
	t.Helper()
	store, err := sqlstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	now := time.Now().UTC().Truncate(time.Second)
	e := &env{t: t, meta: store, now: &now}
	clock := func() time.Time { return *e.now }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := &audit.Recorder{Store: store, Logger: logger, Now: clock}
	if o.readMode == "" {
		o.readMode = access.ReadPrivate
	}
	engine := &access.Engine{Store: store, Policy: access.Policy{ReadMode: o.readMode}}
	e.manage = &manage.Service{
		Meta: store, Access: engine, Audit: recorder, Now: clock, MaxTokenLifetime: o.maxLifetime,
	}
	blobs, err := blobfs.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	e.reg = &registry.Service{
		Meta: store, Blobs: blobs, Logger: logger, MaxArchiveBytes: 10 << 20, Limits: archive.DefaultLimits,
		Access: engine, Audit: recorder, Now: clock,
	}
	e.index = &catalog.Catalog{
		Meta: store, Blobs: blobs, Registry: e.reg, Access: engine, Limits: archive.DefaultLimits, Logger: logger, Now: clock,
	}
	e.reg.OnPublish = e.index.Published
	e.manage.Blobs, e.manage.Reindex = blobs, e.index.Index
	e.stats = &stats.Recorder{Store: store, Logger: logger, Now: clock}

	mux := http.NewServeMux()
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { mux.ServeHTTP(w, r) }))
	t.Cleanup(e.srv.Close)
	e.base = e.srv.URL + o.prefix
	base, err := baseurl.New(e.base, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.web = &web.Web{
		Manage: e.manage, Meta: store, Base: base, Audit: recorder, Logger: logger,
		Sessions:   &auth.Sessions{Store: store, Lifetime: time.Hour, Now: clock},
		LocalLogin: !o.noLocal, OIDC: o.oidc, AdminEmails: o.adminEmails, Now: clock,
		Registry: e.reg, Catalog: e.index, Access: engine, Site: o.site, UpstreamURL: o.upstream,
	}
	if err := e.web.Load(); err != nil {
		t.Fatal(err)
	}
	inner := http.NewServeMux()
	// The pub API owns two addresses that package pages also live at.
	(&pub.API{
		Registry: e.reg, Auth: &auth.Authenticator{Store: store, Now: clock}, Access: engine, Uploaders: e.manage,
		Base: base, Logger: logger, UpstreamMode: pub.UpstreamOff, MaxArchiveBytes: 10 << 20,
		Pages: e.web.Pages(), Sessions: e.web.Sessions, Downloads: e.stats,
	}).Register(inner)
	e.web.Register(inner)
	mux.Handle("/", base.StripPrefix(inner))

	if _, err := e.manage.CreateUser(t.Context(), nil, manage.UserInput{Email: "ada@example.com", Name: "Ada", Password: password}); err != nil {
		t.Fatal(err)
	}
	return e
}

// browser is an HTTP client that keeps cookies and does not follow
// redirects, so that each step can be checked.
type browser struct {
	t *testing.T
	e *env
	c *http.Client
	// The Referrer-Policy of the page last shown, which decides what a
	// browser says of where a form comes from.
	policy string
}

func (e *env) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: e.t, e: e, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}}
}

type page struct {
	status   int
	header   http.Header
	body     string
	location string
}

func (b *browser) send(req *http.Request) page {
	b.t.Helper()
	// As browsers do: a form is sent with its page's origin, or with
	// "null" if that page asked for no referrer at all.
	if req.Method != "GET" && req.Method != "HEAD" && req.Header.Get("Origin") == "" {
		origin := req.URL.Scheme + "://" + req.URL.Host
		if b.policy == "no-referrer" {
			origin = "null"
		}
		req.Header.Set("Origin", origin)
	}
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		b.policy = res.Header.Get("Referrer-Policy")
	}
	return page{status: res.StatusCode, header: res.Header, body: string(body), location: res.Header.Get("Location")}
}

func (b *browser) get(path string) page {
	b.t.Helper()
	target := path
	if !strings.HasPrefix(path, "http") {
		target = b.e.base + path
	}
	req, _ := http.NewRequest("GET", target, nil)
	return b.send(req)
}

func (b *browser) post(path string, form url.Values) page {
	b.t.Helper()
	req, _ := http.NewRequest("POST", b.e.base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.send(req)
}

func hidden(t *testing.T, body, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("the page has no %q field:\n%s", name, body)
	}
	return m[1]
}

// signIn signs in with a password and returns the account page.
func (b *browser) signIn(email, pw string) page {
	b.t.Helper()
	form := b.get("/login")
	if form.status != 200 {
		b.t.Fatalf("GET /login: %d", form.status)
	}
	res := b.post("/login", url.Values{"email": {email}, "password": {pw}, "login_token": {hidden(b.t, form.body, "login_token")}})
	if res.status != http.StatusSeeOther || res.location != b.e.base+"/account" {
		b.t.Fatalf("sign in: %d → %q\n%s", res.status, res.location, res.body)
	}
	return b.get("/account")
}

func (e *env) audited() []string {
	e.t.Helper()
	events, err := e.meta.ListAudit(e.t.Context(), meta.AuditFilter{Limit: 500})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for i := len(events) - 1; i >= 0; i-- {
		out = append(out, events[i].Actor+" "+events[i].Action+" "+events[i].Target)
	}
	return out
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestSignInCreateTokenSignOut(t *testing.T) {
	for _, prefix := range []string{"", "/pub"} {
		t.Run("prefix "+prefix, func(t *testing.T) {
			e := newEnv(t, options{prefix: prefix})
			b := e.browser()

			// Nobody is signed in: the pages lead to the sign-in form.
			if res := b.get("/"); res.status != http.StatusSeeOther || res.location != e.base+"/login?next=%2F" {
				t.Errorf("GET /: %d → %q", res.status, res.location)
			}
			if res := b.get("/account"); res.status != http.StatusSeeOther || res.location != e.base+"/login" {
				t.Errorf("GET /account: %d → %q", res.status, res.location)
			}
			login := b.get("/login")
			for _, want := range []string{`href="` + e.base + `/static/pubpkg.css?v=`, `action="` + e.base + `/login"`} {
				if !strings.Contains(login.body, want) {
					t.Errorf("the sign-in page lacks %s", want)
				}
			}
			if csp := login.header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
				t.Errorf("Content-Security-Policy = %q", csp)
			}
			if login.header.Get("Referrer-Policy") != "same-origin" {
				t.Errorf("Referrer-Policy = %q", login.header.Get("Referrer-Policy"))
			}
			if login.header.Get("Cache-Control") != "no-store" {
				t.Errorf("Cache-Control = %q", login.header.Get("Cache-Control"))
			}
			if inlineScript.MatchString(login.body) || strings.Contains(login.body, "style=") || strings.Contains(login.body, "<style") {
				t.Error("the page has inline script or style, which its content security policy forbids")
			}
			if css := b.get("/static/pubpkg.css"); css.status != 200 || !strings.HasPrefix(css.header.Get("Content-Type"), "text/css") {
				t.Errorf("stylesheet: %d %s", css.status, css.header.Get("Content-Type"))
			}

			account := b.signIn("Ada@Example.com", password)
			if account.status != 200 || !strings.Contains(account.body, "ada@example.com") || !strings.Contains(account.body, "You have no tokens") {
				t.Fatalf("account page: %d\n%s", account.status, account.body)
			}
			if strings.Contains(account.body, "pbkdf2") {
				t.Fatal("the page contains the password hash")
			}
			csrf := hidden(t, account.body, "csrf")
			if res := b.get("/login"); res.status != http.StatusSeeOther {
				t.Errorf("sign-in page while signed in: %d", res.status)
			}

			// Create a token. The secret is shown once and works.
			created := b.post("/account/tokens", url.Values{"csrf": {csrf}, "name": {"laptop <b>"}, "scope": {"publish"}, "packages": {"acme_*"}, "expires_in": {"30d"}})
			secret := regexp.MustCompile(`pubpkg_[A-Za-z0-9_-]+`).FindString(created.body)
			if created.status != 200 || secret == "" || !strings.Contains(created.body, "dart pub token add "+e.base) {
				t.Fatalf("create token: %d\n%s", created.status, created.body)
			}
			if strings.Contains(created.body, "<b>") || !strings.Contains(created.body, "laptop &lt;b&gt;") {
				t.Error("the token's name is not escaped")
			}
			tokens, _ := e.meta.ListTokens(t.Context())
			if len(tokens) != 1 || tokens[0].Owner != "ada@example.com" || tokens[0].Scope != meta.ScopePublish || tokens[0].Packages != "acme_*" ||
				!tokens[0].ExpiresAt.Equal(e.now.Add(30*24*time.Hour)) || tokens[0].Hash != auth.HashToken(secret) {
				t.Fatalf("stored token = %+v", tokens)
			}
			again := b.get("/account")
			if strings.Contains(again.body, secret) || !strings.Contains(again.body, "laptop &lt;b&gt;") {
				t.Error("the account page shows the secret again, or does not list the token")
			}

			// Mistakes are explained on the page.
			bad := b.post("/account/tokens", url.Values{"csrf": {csrf}, "name": {"x"}, "scope": {"admin"}, "packages": {"acme_*"}})
			if bad.status != 400 || !strings.Contains(bad.body, `role="alert"`) {
				t.Errorf("limited admin token: %d\n%s", bad.status, bad.body)
			}

			// Forms from elsewhere are refused.
			if res := b.post("/account/tokens", url.Values{"name": {"x"}}); res.status != 403 {
				t.Errorf("create token without the CSRF token: %d", res.status)
			}
			if res := b.post("/account/tokens/1/revoke", url.Values{"csrf": {"wrong"}}); res.status != 403 {
				t.Errorf("revoke with a wrong CSRF token: %d", res.status)
			}
			if res := b.post("/logout", url.Values{}); res.status != 403 {
				t.Errorf("sign out without the CSRF token: %d", res.status)
			}
			if tokens, _ := e.meta.ListTokens(t.Context()); len(tokens) != 1 || !tokens[0].RevokedAt.IsZero() {
				t.Fatalf("a refused form changed the tokens: %+v", tokens)
			}

			res := b.post("/account/tokens/"+itoa(tokens[0].ID)+"/revoke", url.Values{"csrf": {csrf}})
			if res.status != http.StatusSeeOther || res.location != e.base+"/account?done=revoked" {
				t.Fatalf("revoke: %d → %q", res.status, res.location)
			}
			if after := b.get("/account?done=revoked"); !strings.Contains(after.body, "The token is revoked") || !strings.Contains(after.body, "You have no tokens") {
				t.Errorf("after revoking:\n%s", after.body)
			}

			if res := b.post("/logout", url.Values{"csrf": {csrf}}); res.status != http.StatusSeeOther || res.location != e.base+"/login" {
				t.Errorf("sign out: %d → %q", res.status, res.location)
			}
			if res := b.get("/account"); res.status != http.StatusSeeOther {
				t.Errorf("account page after signing out: %d", res.status)
			}
			for _, want := range []string{"ada@example.com login ada@example.com", "ada@example.com token.create ada@example.com", "ada@example.com logout ada@example.com"} {
				if !contains(e.audited(), want) {
					t.Errorf("audit log lacks %q: %v", want, e.audited())
				}
			}
		})
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestSessionCookie(t *testing.T) {
	e := newEnv(t, options{prefix: "/pub"})
	b := e.browser()
	form := b.get("/login")
	req, _ := http.NewRequest("POST", e.base+"/login", strings.NewReader(url.Values{
		"email": {"ada@example.com"}, "password": {password}, "login_token": {hidden(t, form.body, "login_token")}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	var session *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == auth.SessionCookie {
			session = c
		}
	}
	if session == nil || !session.HttpOnly || session.SameSite != http.SameSiteLaxMode || session.Path != "/pub" || len(session.Value) != 64 {
		t.Fatalf("session cookie = %+v", session)
	}
	// The database does not hold the cookie's value.
	if _, err := e.meta.GetSession(t.Context(), session.Value); err == nil {
		t.Error("the session is stored under the cookie's value")
	}
	// Sessions end.
	*e.now = e.now.Add(2 * time.Hour)
	if res := b.get("/account"); res.status != http.StatusSeeOther {
		t.Errorf("account page with an expired session: %d", res.status)
	}
}

func TestFailedSignIn(t *testing.T) {
	e := newEnv(t, options{})
	if _, err := e.manage.CreateUser(t.Context(), nil, manage.UserInput{Email: "svc@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.manage.CreateUser(t.Context(), nil, manage.UserInput{Email: "gone@example.com", Password: password}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.manage.UpdateUser(t.Context(), nil, "gone@example.com", manage.UserPatch{Disabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	b := e.browser()
	token := hidden(t, b.get("/login").body, "login_token")
	try := func(email, pw, loginToken string) page {
		return b.post("/login", url.Values{"email": {email}, "password": {pw}, "login_token": {loginToken}})
	}

	// Every failure reads the same, whatever its cause.
	var bodies []string
	for _, c := range [][2]string{
		{"ada@example.com", "wrong password"}, {"nobody@example.com", password},
		{"svc@example.com", ""}, {"svc@example.com", password}, {"gone@example.com", password},
	} {
		res := try(c[0], c[1], token)
		if res.status != 401 || !strings.Contains(res.body, "The email address or the password is not correct.") {
			t.Errorf("%s: %d\n%s", c[0], res.status, res.body)
		}
		bodies = append(bodies, strings.ReplaceAll(res.body, c[0], "EMAIL"))
	}
	for _, body := range bodies[1:] {
		if body != bodies[0] {
			t.Error("the page differs between kinds of failure")
		}
	}
	if res := b.get("/account"); res.status != http.StatusSeeOther {
		t.Error("a failed attempt signed someone in")
	}
	// A form that was not asked for by this browser.
	if res := try("ada@example.com", password, "0123456789abcdef0123456789abcdef"); res.status != 403 {
		t.Errorf("foreign form: %d", res.status)
	}
	if res := e.browser().post("/login", url.Values{"email": {"ada@example.com"}, "password": {password}}); res.status != 403 {
		t.Errorf("form without a token or cookie: %d", res.status)
	}
	if !contains(e.audited(), "anonymous login.fail ada@example.com") {
		t.Errorf("audit log: %v", e.audited())
	}

	// After too many failures the account is closed for a while, even to
	// the right password; then it opens again.
	for range 12 {
		try("ada@example.com", "wrong password", token)
	}
	if res := try("ada@example.com", password, token); res.status != http.StatusTooManyRequests {
		t.Errorf("right password after many failures: %d", res.status)
	}
	*e.now = e.now.Add(16 * time.Minute)
	if res := try("ada@example.com", password, token); res.status != http.StatusSeeOther {
		t.Errorf("right password after the wait: %d\n%s", res.status, res.body)
	}
}

func ptr[T any](v T) *T { return &v }

func TestChangePassword(t *testing.T) {
	e := newEnv(t, options{})
	b, other := e.browser(), e.browser()
	account := b.signIn("ada@example.com", password)
	other.signIn("ada@example.com", password)
	csrf := hidden(t, account.body, "csrf")

	res := b.post("/account/password", url.Values{"csrf": {csrf}, "current_password": {"not it at all"}, "new_password": {"a brand new password"}})
	if res.status != 400 || !strings.Contains(res.body, "current password is not correct") {
		t.Errorf("wrong current password: %d\n%s", res.status, res.body)
	}
	if res := b.post("/account/password", url.Values{"csrf": {csrf}, "current_password": {password}, "new_password": {"short"}}); res.status != 400 {
		t.Errorf("weak new password: %d", res.status)
	}
	res = b.post("/account/password", url.Values{"csrf": {csrf}, "current_password": {password}, "new_password": {"a brand new password"}})
	if res.status != http.StatusSeeOther || res.location != e.base+"/account?done=password" {
		t.Fatalf("change password: %d → %q\n%s", res.status, res.location, res.body)
	}
	// This browser stays signed in; the other one does not.
	if res := b.get("/account?done=password"); res.status != 200 || !strings.Contains(res.body, "Your password is changed") {
		t.Errorf("this browser after the change: %d", res.status)
	}
	if res := other.get("/account"); res.status != http.StatusSeeOther {
		t.Errorf("another browser after the change: %d", res.status)
	}
	fresh := e.browser()
	token := hidden(t, fresh.get("/login").body, "login_token")
	if res := fresh.post("/login", url.Values{"email": {"ada@example.com"}, "password": {password}, "login_token": {token}}); res.status != 401 {
		t.Errorf("old password: %d", res.status)
	}
	fresh.signIn("ada@example.com", "a brand new password")
}

func TestTokenLifetimeChoices(t *testing.T) {
	never := newEnv(t, options{})
	page := never.browser().signIn("ada@example.com", password)
	if !strings.Contains(page.body, `<option value="">never</option>`) || !strings.Contains(page.body, `<option value="90d" selected>`) {
		t.Errorf("choices without a maximum:\n%s", page.body)
	}
	limited := newEnv(t, options{maxLifetime: 60 * 24 * time.Hour})
	b := limited.browser()
	page = b.signIn("ada@example.com", password)
	if strings.Contains(page.body, ">never<") || strings.Contains(page.body, `"90d"`) || !strings.Contains(page.body, `value="1440h0m0s" selected`) {
		t.Errorf("choices with a maximum of 60 days:\n%s", page.body)
	}
	res := b.post("/account/tokens", url.Values{"csrf": {hidden(t, page.body, "csrf")}, "name": {"x"}, "expires_in": {"1440h0m0s"}})
	if res.status != 200 || !strings.Contains(res.body, "pubpkg_") {
		t.Errorf("token with the longest lifetime: %d\n%s", res.status, res.body)
	}
}

func TestAdminEmailsAndNoLocalLogin(t *testing.T) {
	e := newEnv(t, options{adminEmails: []string{"Ada@Example.com"}})
	page := e.browser().signIn("ada@example.com", password)
	u, _ := e.meta.GetUserByEmail(t.Context(), "ada@example.com")
	if u.Role != meta.RoleAdmin || !strings.Contains(page.body, "administrator") || u.LastLoginAt.IsZero() {
		t.Errorf("user after signing in = %+v", u)
	}

	off := newEnv(t, options{noLocal: true})
	b := off.browser()
	login := b.get("/login")
	if strings.Contains(login.body, `type="password"`) || !strings.Contains(login.body, "No way of signing in") {
		t.Errorf("sign-in page without any method:\n%s", login.body)
	}
	if res := b.post("/login", url.Values{"email": {"ada@example.com"}, "password": {password}}); res.status != 403 {
		t.Errorf("password sign-in while it is off: %d", res.status)
	}
	if res := b.get("/auth/oidc/login"); res.status != 404 {
		t.Errorf("OIDC sign-in without a provider: %d", res.status)
	}
}

// ---- a pretend identity provider ----

type provider struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	claims map[string]any // of whoever signs in next
	// what the next sign-in was started with
	challenge, nonce, redirect string
	tamper                     func(claims map[string]any)
	userinfo                   map[string]any
}

func newProvider(t *testing.T) *provider {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &provider{t: t, key: key}
	mux := http.NewServeMux()
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize", "token_endpoint": p.srv.URL + "/token",
			"jwks_uri": p.srv.URL + "/keys", "userinfo_endpoint": p.srv.URL + "/userinfo",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != "pubpkg" || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" ||
			!strings.Contains(q.Get("scope"), "openid") || q.Get("state") == "" || q.Get("nonce") == "" {
			t.Errorf("authorization request: %v", q)
		}
		p.challenge, p.nonce, p.redirect = q.Get("code_challenge"), q.Get("nonce"), q.Get("redirect_uri")
		http.Redirect(w, r, p.redirect+"?code=the-code&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		id, secret, _ := r.BasicAuth()
		if id == "" {
			id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		}
		if r.PostForm.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != p.challenge ||
			id != "pubpkg" || secret != "s3cret" || r.PostForm.Get("redirect_uri") != p.redirect {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		claims := map[string]any{
			"iss": p.srv.URL, "aud": "pubpkg", "sub": "subject-1", "nonce": p.nonce,
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		}
		for k, v := range p.claims {
			claims[k] = v
		}
		if p.tamper != nil {
			p.tamper(claims)
		}
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
		if err != nil {
			t.Error(err)
		}
		payload, _ := json.Marshal(claims)
		jws, _ := signer.Sign(payload)
		idToken, _ := jws.CompactSerialize()
		writeJSON(w, map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600, "id_token": idToken})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at" || p.userinfo == nil {
			w.WriteHeader(401)
			return
		}
		writeJSON(w, p.userinfo)
	})
	return p
}

func (p *provider) config() *web.OIDC {
	return &web.OIDC{Name: "Acme SSO", Issuer: p.srv.URL, ClientID: "pubpkg", ClientSecret: "s3cret", Scopes: []string{"email", "profile"}}
}

// signIn goes through the whole redirect dance and returns the last page.
func (b *browser) oidc() page {
	b.t.Helper()
	start := b.get("/auth/oidc/login")
	if start.status != http.StatusFound {
		return start
	}
	back := b.get(start.location) // the provider sends the browser back
	if back.status != http.StatusFound {
		b.t.Fatalf("provider: %d %s", back.status, back.body)
	}
	return b.get(back.location)
}

func TestOIDCSignIn(t *testing.T) {
	for _, prefix := range []string{"", "/pub"} {
		t.Run("prefix "+prefix, func(t *testing.T) {
			p := newProvider(t)
			cfg := p.config()
			cfg.SyncGroups = true
			cfg.AdminGroups = []string{"platform"}
			e := newEnv(t, options{oidc: cfg, prefix: prefix})
			for _, g := range []string{"mobile", "web"} {
				if _, err := e.manage.CreateGroup(t.Context(), nil, g); err != nil {
					t.Fatal(err)
				}
			}
			b := e.browser()
			if login := b.get("/login"); !strings.Contains(login.body, `href="`+e.base+`/auth/oidc/login"`) || !strings.Contains(login.body, "Sign in with Acme SSO") {
				t.Fatalf("sign-in page:\n%s", login.body)
			}

			// A new person: an account is made for them.
			p.claims = map[string]any{"email": "Grace@Example.com", "email_verified": true, "name": "Grace", "groups": []string{"mobile", "unknown"}}
			done := b.oidc()
			if done.status != http.StatusSeeOther || done.location != e.base+"/account" {
				t.Fatalf("callback: %d → %q\n%s", done.status, done.location, done.body)
			}
			if p.redirect != e.base+"/auth/oidc/callback" {
				t.Errorf("redirect_uri = %q", p.redirect)
			}
			if page := b.get("/account"); page.status != 200 || !strings.Contains(page.body, "grace@example.com") || !strings.Contains(page.body, "mobile") {
				t.Errorf("account page: %d\n%s", page.status, page.body)
			}
			u, err := e.meta.GetUserByEmail(t.Context(), "grace@example.com")
			if err != nil || u.Source != meta.SourceOIDC || u.Role != meta.RoleMember || u.Name != "Grace" || u.PasswordHash != "" {
				t.Fatalf("user = %+v, %v", u, err)
			}
			if groups, _ := e.meta.ListUserGroups(t.Context(), u.ID); len(groups) != 1 || groups[0].Name != "mobile" {
				t.Errorf("groups = %+v; the unknown group must not be created", groups)
			}

			// Later their groups at the provider change, and they become an
			// administrator there.
			p.claims["groups"] = []string{"web", "platform"}
			if done := e.browser().oidc(); done.status != http.StatusSeeOther {
				t.Fatalf("second sign-in: %d\n%s", done.status, done.body)
			}
			u, _ = e.meta.GetUserByEmail(t.Context(), "grace@example.com")
			groups, _ := e.meta.ListUserGroups(t.Context(), u.ID)
			if u.Role != meta.RoleAdmin || len(groups) != 1 || groups[0].Name != "web" {
				t.Errorf("after the change: role %s, groups %+v", u.Role, groups)
			}
			// And stop being one.
			p.claims["groups"] = []string{"web"}
			e.browser().oidc()
			if u, _ = e.meta.GetUserByEmail(t.Context(), "grace@example.com"); u.Role != meta.RoleMember {
				t.Errorf("role after leaving the administrators' group = %s", u.Role)
			}

			// An account made on this server is matched by address, and
			// keeps the password it has.
			p.claims = map[string]any{"email": "ada@example.com", "email_verified": true}
			if done := e.browser().oidc(); done.status != http.StatusSeeOther {
				t.Fatalf("existing user: %d\n%s", done.status, done.body)
			}
			if u, _ := e.meta.GetUserByEmail(t.Context(), "ada@example.com"); u.Source != meta.SourceLocal || u.PasswordHash == "" || u.Name != "Ada" {
				t.Errorf("existing user after an OIDC sign-in = %+v", u)
			}
			if !contains(e.audited(), "grace@example.com user.create grace@example.com") || !contains(e.audited(), "grace@example.com login grace@example.com") {
				t.Errorf("audit log: %v", e.audited())
			}
		})
	}
}

func TestOIDCRefusals(t *testing.T) {
	p := newProvider(t)
	cfg := p.config()
	cfg.AllowedDomains = []string{"example.com"}
	cfg.AllowedGroups = []string{"engineering"}
	e := newEnv(t, options{oidc: cfg, adminEmails: []string{"boss@example.com"}})
	if _, err := e.manage.CreateUser(t.Context(), nil, manage.UserInput{Email: "gone@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.manage.UpdateUser(t.Context(), nil, "gone@example.com", manage.UserPatch{Disabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	users := func() int { all, _ := e.meta.ListUsers(t.Context()); return len(all) }
	before := users()

	for what, c := range map[string]struct {
		claims map[string]any
		text   string
	}{
		"no email":         {map[string]any{"groups": []string{"engineering"}}, "did not say what your email address is"},
		"unverified email": {map[string]any{"email": "x@example.com", "email_verified": false, "groups": []string{"engineering"}}, "has not verified your email address"},
		"other domain":     {map[string]any{"email": "x@evil.example", "email_verified": true, "groups": []string{"engineering"}}, "evil.example may not sign in"},
		"lookalike domain": {map[string]any{"email": "x@notexample.com", "email_verified": true, "groups": []string{"engineering"}}, "may not sign in"},
		"no allowed group": {map[string]any{"email": "x@example.com", "email_verified": true, "groups": []string{"sales"}}, "not in a group that may use this server"},
		"disabled account": {map[string]any{"email": "gone@example.com", "email_verified": true, "groups": []string{"engineering"}}, "is disabled"},
	} {
		p.claims = c.claims
		b := e.browser()
		res := b.oidc()
		if res.status != 403 || !strings.Contains(res.body, c.text) {
			t.Errorf("%s: %d\n%s", what, res.status, res.body)
		}
		if after := b.get("/account"); after.status != http.StatusSeeOther {
			t.Errorf("%s: signed in anyway", what)
		}
	}
	if users() != before {
		t.Error("a refused sign-in created an account")
	}

	// The configured administrator gets in without being in the group.
	p.claims = map[string]any{"email": "boss@example.com", "email_verified": true}
	if res := e.browser().oidc(); res.status != http.StatusSeeOther {
		t.Errorf("administrator by address: %d\n%s", res.status, res.body)
	}
	if u, _ := e.meta.GetUserByEmail(t.Context(), "boss@example.com"); u.Role != meta.RoleAdmin {
		t.Errorf("role = %s", u.Role)
	}
}

func TestOIDCForgeries(t *testing.T) {
	p := newProvider(t)
	e := newEnv(t, options{oidc: p.config()})
	p.claims = map[string]any{"email": "grace@example.com", "email_verified": true}
	callback := func(b *browser) string {
		start := b.get("/auth/oidc/login")
		return b.get(start.location).location
	}
	signedIn := func(b *browser) bool { return b.get("/account").status == 200 }

	// A callback in a browser that did not start the sign-in.
	victim, attacker := e.browser(), e.browser()
	link := callback(attacker)
	if res := victim.get(link); res.status != 400 || signedIn(victim) {
		t.Errorf("callback in another browser: %d", res.status)
	}
	// A callback with a changed state.
	b := e.browser()
	link = callback(b)
	if res := b.get(strings.Replace(link, "state=", "state=x", 1)); res.status != 400 || signedIn(b) {
		t.Errorf("changed state: %d", res.status)
	}
	// A callback cannot be used twice.
	b = e.browser()
	link = callback(b)
	if res := b.get(link); res.status != http.StatusSeeOther {
		t.Fatalf("first use: %d", res.status)
	}
	again := e.browser()
	if res := again.get(link); res.status != 400 || signedIn(again) {
		t.Errorf("second use in another browser: %d", res.status)
	}
	// The provider reports an error.
	b = e.browser()
	link = callback(b)
	state := regexp.MustCompile(`state=([^&]+)`).FindStringSubmatch(link)[1]
	if res := b.get("/auth/oidc/callback?error=access_denied&state=" + state); res.status != 403 || signedIn(b) {
		t.Errorf("provider error: %d", res.status)
	}

	// Tokens that are not what they should be.
	for what, tamper := range map[string]func(map[string]any){
		"wrong nonce":    func(c map[string]any) { c["nonce"] = "another" },
		"wrong audience": func(c map[string]any) { c["aud"] = "someone-else" },
		"wrong issuer":   func(c map[string]any) { c["iss"] = "https://evil.example" },
		"expired":        func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() },
	} {
		p.tamper = tamper
		b := e.browser()
		if res := b.oidc(); res.status != http.StatusBadGateway || signedIn(b) {
			t.Errorf("%s: %d\n%s", what, res.status, res.body)
		}
	}
	p.tamper = nil
	if _, err := e.meta.GetUserByEmail(t.Context(), "grace@example.com"); err != nil {
		t.Errorf("the one genuine sign-in did not create the user: %v", err)
	}
}

func TestOIDCEmailFromUserInfoAndProviderDown(t *testing.T) {
	p := newProvider(t)
	e := newEnv(t, options{oidc: p.config()})
	p.claims = map[string]any{}
	p.userinfo = map[string]any{"sub": "subject-1", "email": "grace@example.com", "email_verified": true, "name": "Grace"}
	if res := e.browser().oidc(); res.status != http.StatusSeeOther {
		t.Fatalf("email from userinfo: %d\n%s", res.status, res.body)
	}
	// Userinfo about someone else is not believed.
	p.userinfo = map[string]any{"sub": "another", "email": "ada@example.com", "email_verified": true}
	if res := e.browser().oidc(); res.status != 403 || !strings.Contains(res.body, "did not say what your email address is") {
		t.Errorf("userinfo of another subject: %d\n%s", res.status, res.body)
	}

	// A provider that cannot be reached: the page says so, and the server
	// tries again next time.
	gone := httptest.NewServer(http.NotFoundHandler())
	cfg := &web.OIDC{Name: "SSO", Issuer: gone.URL, ClientID: "pubpkg", ClientSecret: "s3cret"}
	gone.Close()
	down := newEnv(t, options{oidc: cfg})
	b := down.browser()
	if res := b.get("/auth/oidc/login"); res.status != http.StatusBadGateway || !strings.Contains(res.body, "cannot be reached") {
		t.Errorf("provider down: %d\n%s", res.status, res.body)
	}
	// Signing in with a password still works.
	b.signIn("ada@example.com", password)
}

// inlineScript matches a script element that does not load a file, and an
// attribute that handles an event.
var inlineScript = regexp.MustCompile(`(?i)<script(?:\s+defer)?\s*>|<script[^>]*>[^<]+</script>|\son[a-z]+\s*=`)
