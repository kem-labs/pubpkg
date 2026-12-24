package admin_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/api/admin"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/baseurl"
	"github.com/kem-labs/pubpkg/internal/manage"
	blobfs "github.com/kem-labs/pubpkg/internal/store/blob/fs"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/metatest"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
	"github.com/kem-labs/pubpkg/internal/upstream"
	"github.com/kem-labs/pubpkg/internal/upstream/upstreamtest"
)

type env struct {
	t        *testing.T
	meta     meta.Store
	manage   *manage.Service
	sessions *auth.Sessions
	srv      *httptest.Server
	admin    string // admin-scope token of an administrator
}

func newEnv(t *testing.T) *env {
	t.Helper()
	store, err := sqlstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	engine := &access.Engine{Store: store, Policy: access.Policy{ReadMode: access.ReadPrivate}}
	e := &env{t: t, meta: store}
	e.manage = &manage.Service{Meta: store, Access: engine, Audit: &audit.Recorder{Store: store, Logger: logger}}
	e.sessions = &auth.Sessions{Store: store, Lifetime: time.Hour}
	base, err := baseurl.New("", nil)
	if err != nil {
		t.Fatal(err)
	}
	api := &admin.API{
		Manage:   e.manage,
		Identify: &auth.Identifier{Tokens: &auth.Authenticator{Store: store}, Sessions: e.sessions},
		Base:     base,
		Logger:   logger,
	}
	mux := http.NewServeMux()
	api.Register(mux)
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)

	if _, err := e.manage.CreateUser(t.Context(), nil, manage.UserInput{Email: "root@example.com", Role: meta.RoleAdmin, Password: "correct horse battery"}); err != nil {
		t.Fatal(err)
	}
	e.admin = e.token("root@example.com", meta.ScopeAdmin, "")
	return e
}

func (e *env) user(email string) {
	e.t.Helper()
	if _, err := e.manage.CreateUser(e.t.Context(), nil, manage.UserInput{Email: email}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) token(user, scope, packages string) string {
	e.t.Helper()
	secret, _, err := e.manage.CreateToken(e.t.Context(), nil, manage.TokenInput{User: user, Name: "t", Scope: scope, Packages: packages})
	if err != nil {
		e.t.Fatal(err)
	}
	return secret
}

type response struct {
	status int
	header http.Header
	raw    []byte
	json   map[string]any
}

func (r response) code() string {
	e, _ := r.json["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func (e *env) do(method, path, token string, body any, headers map[string]string) response {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		data, _ := json.Marshal(b)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, e.srv.URL+admin.Prefix+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	out := response{status: res.StatusCode, header: res.Header}
	out.raw, _ = io.ReadAll(res.Body)
	json.Unmarshal(out.raw, &out.json)
	return out
}

func (e *env) call(method, path, token string, body any) response {
	e.t.Helper()
	return e.do(method, path, token, body, nil)
}

type m = map[string]any

// The OpenAPI description and the router must name the same operations.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	e := newEnv(t)
	res := e.call("GET", "/openapi.yaml", "", nil)
	if res.status != 200 || res.header.Get("Content-Type") != "application/yaml" {
		t.Fatalf("GET /openapi.yaml: %d %s", res.status, res.header.Get("Content-Type"))
	}
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(res.raw, &doc); err != nil {
		t.Fatalf("the description is not valid YAML: %v", err)
	}
	var described []string
	ids := map[string]bool{}
	for path, item := range doc.Paths {
		for method, op := range item {
			if method == "parameters" {
				continue
			}
			described = append(described, strings.ToUpper(method)+" "+path)
			var fields struct {
				OperationID string               `yaml:"operationId"`
				Summary     string               `yaml:"summary"`
				Responses   map[string]yaml.Node `yaml:"responses"`
			}
			if err := op.Decode(&fields); err != nil {
				t.Fatal(err)
			}
			if fields.OperationID == "" || fields.Summary == "" || len(fields.Responses) == 0 || ids[fields.OperationID] {
				t.Errorf("%s %s: needs a unique operationId, a summary and responses", method, path)
			}
			ids[fields.OperationID] = true
		}
	}
	routes := admin.Routes()
	sort.Strings(described)
	sort.Strings(routes)
	if !reflect.DeepEqual(described, routes) {
		t.Errorf("described operations:\n  %s\nroutes:\n  %s", strings.Join(described, "\n  "), strings.Join(routes, "\n  "))
	}

	// Every $ref points at something that exists.
	var whole map[string]any
	yaml.Unmarshal(res.raw, &whole)
	for _, ref := range regexp.MustCompile(`\$ref: "#/([^"]+)"`).FindAllSubmatch(res.raw, -1) {
		var at any = whole
		for _, part := range strings.Split(string(ref[1]), "/") {
			next, ok := at.(map[string]any)
			if !ok || next[part] == nil {
				t.Errorf("dangling reference #/%s", ref[1])
				break
			}
			at = next[part]
		}
	}
}

func TestAuthentication(t *testing.T) {
	e := newEnv(t)
	e.user("ada@example.com")

	if res := e.call("GET", "/users", "", nil); res.status != 401 || res.code() != "missing_authentication" {
		t.Errorf("no credentials: %d %s", res.status, res.raw)
	}
	if res := e.call("GET", "/users", "pubpkg_nope", nil); res.status != 401 || res.code() != "invalid_token" {
		t.Errorf("bad token: %d %s", res.status, res.raw)
	}
	for _, scope := range []string{meta.ScopeRead, meta.ScopePublish} {
		token := e.token("root@example.com", scope, "")
		if res := e.call("GET", "/users", token, nil); res.status != 403 || res.code() != "insufficient_permissions" {
			t.Errorf("administrator's %s token: %d %s", scope, res.status, res.raw)
		}
		// Who am I is open to any valid token.
		if res := e.call("GET", "/me", token, nil); res.status != 200 {
			t.Errorf("/me with a %s token: %d %s", scope, res.status, res.raw)
		}
	}
	// A member's admin-scope token manages their own things, not the server.
	member := e.token("ada@example.com", meta.ScopeAdmin, "")
	if res := e.call("GET", "/tokens", member, nil); res.status != 200 {
		t.Errorf("member listing own tokens: %d %s", res.status, res.raw)
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/users"}, {"GET", "/groups"}, {"GET", "/audit"}, {"GET", "/grants"}, {"GET", "/tokens?all=true"},
		{"GET", "/users/root@example.com"},
	} {
		if res := e.call(c.method, c.path, member, nil); res.status != 403 {
			t.Errorf("member %s %s: %d %s", c.method, c.path, res.status, res.raw)
		}
	}
	if res := e.call("POST", "/users", member, m{"email": "eve@example.com", "role": "admin"}); res.status != 403 {
		t.Errorf("member creating an administrator: %d %s", res.status, res.raw)
	}
	if res := e.call("PATCH", "/users/ada@example.com", member, m{"role": "admin"}); res.status != 403 {
		t.Errorf("member promoting themselves: %d %s", res.status, res.raw)
	}
	if res := e.call("GET", "/nope", e.admin, nil); res.status != 404 || res.code() != "not_found" {
		t.Errorf("unknown path: %d %s", res.status, res.raw)
	}
	if res := e.call("GET", "/users", e.admin, nil); res.header.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", res.header.Get("Cache-Control"))
	}
}

func TestSessionsNeedCSRF(t *testing.T) {
	e := newEnv(t)
	root, _ := e.meta.GetUserByEmail(t.Context(), "root@example.com")
	cookie, sess, err := e.sessions.Start(t.Context(), root.ID)
	if err != nil {
		t.Fatal(err)
	}
	withCookie := map[string]string{"Cookie": auth.SessionCookie + "=" + cookie}

	if res := e.do("GET", "/users", "", nil, withCookie); res.status != 200 {
		t.Fatalf("reading with a session: %d %s", res.status, res.raw)
	}
	body := m{"email": "new@example.com"}
	if res := e.do("POST", "/users", "", body, withCookie); res.status != 403 || res.code() != "csrf" {
		t.Errorf("change without the CSRF token: %d %s", res.status, res.raw)
	}
	if res := e.do("POST", "/users", "", body, map[string]string{"Cookie": withCookie["Cookie"], auth.CSRFHeader: "wrong"}); res.status != 403 {
		t.Errorf("change with a wrong CSRF token: %d", res.status)
	}
	ok := map[string]string{"Cookie": withCookie["Cookie"], auth.CSRFHeader: sess.CSRF}
	cross := map[string]string{"Cookie": withCookie["Cookie"], auth.CSRFHeader: sess.CSRF, "Origin": "https://evil.example"}
	if res := e.do("POST", "/users", "", body, cross); res.status != 403 {
		t.Errorf("change from another origin: %d", res.status)
	}
	if _, err := e.meta.GetUserByEmail(t.Context(), "new@example.com"); err == nil {
		t.Fatal("a refused request created the user")
	}
	if res := e.do("POST", "/users", "", body, ok); res.status != 201 {
		t.Errorf("change with the CSRF token: %d %s", res.status, res.raw)
	}
	// An invalid token is not rescued by a valid cookie.
	if res := e.do("GET", "/users", "pubpkg_nope", nil, withCookie); res.status != 401 {
		t.Errorf("bad token with a good cookie: %d", res.status)
	}
}

func TestUsersGroupsGrantsAndAudit(t *testing.T) {
	e := newEnv(t)

	res := e.call("POST", "/users", e.admin, m{"email": "Ada@Example.com", "name": "Ada", "password": "a long enough password"})
	if res.status != 201 || res.json["email"] != "ada@example.com" || res.json["role"] != "member" || res.json["has_password"] != true {
		t.Fatalf("create user: %d %s", res.status, res.raw)
	}
	if bytes.Contains(res.raw, []byte("pbkdf2")) || bytes.Contains(res.raw, []byte("password_hash")) {
		t.Fatalf("the answer contains the password hash: %s", res.raw)
	}
	if res := e.call("POST", "/users", e.admin, m{"email": "ada@example.com"}); res.status != 409 {
		t.Errorf("duplicate user: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/users", e.admin, m{"email": "x@example.com", "password": "short"}); res.status != 400 {
		t.Errorf("weak password: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/users", e.admin, m{"email": "x@example.com", "rol": "admin"}); res.status != 400 || res.code() != "invalid_request" {
		t.Errorf("misspelled field: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/users", e.admin, `{"email":"x@example.com"} {"role":"admin"}`); res.status != 400 {
		t.Errorf("two JSON values: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/users", e.admin, `{"email":"`+strings.Repeat("x", 80<<10)+`"}`); res.status != 413 {
		t.Errorf("huge body: %d %s", res.status, res.raw)
	}
	if res := e.call("GET", "/users", e.admin, nil); res.status != 200 || len(res.json["users"].([]any)) != 2 {
		t.Errorf("list users: %d %s", res.status, res.raw)
	}
	if res := e.call("PATCH", "/users/ada@example.com", e.admin, m{"disabled": true}); res.status != 200 || res.json["disabled"] != true || res.json["name"] != "Ada" {
		t.Errorf("disable: %d %s", res.status, res.raw)
	}
	if res := e.call("PATCH", "/users/ada@example.com", e.admin, m{"disabled": false}); res.status != 200 {
		t.Errorf("enable: %d %s", res.status, res.raw)
	}
	if res := e.call("PATCH", "/users/root@example.com", e.admin, m{"role": "member"}); res.status != 400 && res.status != 403 {
		t.Errorf("administrator demoting themselves: %d %s", res.status, res.raw)
	}
	if res := e.call("GET", "/users/nobody@example.com", e.admin, nil); res.status != 404 {
		t.Errorf("unknown user: %d", res.status)
	}

	if res := e.call("POST", "/groups", e.admin, m{"name": "mobile"}); res.status != 201 {
		t.Fatalf("create group: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/groups", e.admin, m{"name": "mobile"}); res.status != 409 {
		t.Errorf("duplicate group: %d", res.status)
	}
	if res := e.call("PUT", "/groups/mobile/members/ada@example.com", e.admin, nil); res.status != 204 {
		t.Errorf("add member: %d %s", res.status, res.raw)
	}
	if res := e.call("PUT", "/groups/mobile/members/nobody@example.com", e.admin, nil); res.status != 404 {
		t.Errorf("add unknown member: %d", res.status)
	}
	res = e.call("GET", "/groups", e.admin, nil)
	groups, _ := res.json["groups"].([]any)
	if len(groups) != 1 || !reflect.DeepEqual(groups[0].(map[string]any)["members"], []any{"ada@example.com"}) {
		t.Errorf("groups: %s", res.raw)
	}

	res = e.call("POST", "/grants", e.admin, m{"pattern": "acme_*", "group": "mobile", "level": "publish"})
	if res.status != 200 || res.json["group"] != "mobile" || res.json["created_by"] != "root@example.com" {
		t.Fatalf("grant: %d %s", res.status, res.raw)
	}
	grantID := res.json["id"].(float64)
	for _, bad := range []m{
		{"pattern": "acme_*", "level": "publish"},
		{"pattern": "acme_*", "user": "ada@example.com", "group": "mobile", "level": "publish"},
		{"pattern": "Acme-*", "user": "ada@example.com", "level": "publish"},
		{"pattern": "acme_*", "user": "ada@example.com", "level": "owner"},
	} {
		if res := e.call("POST", "/grants", e.admin, bad); res.status != 400 {
			t.Errorf("grant %v: %d %s", bad, res.status, res.raw)
		}
	}
	if res := e.call("GET", "/grants?package=acme_core", e.admin, nil); len(res.json["grants"].([]any)) != 1 {
		t.Errorf("grants for a matching package: %s", res.raw)
	}
	if res := e.call("GET", "/grants?package=billing", e.admin, nil); len(res.json["grants"].([]any)) != 0 {
		t.Errorf("grants for another package: %s", res.raw)
	}
	// What the member sees of themselves.
	ada := e.token("ada@example.com", meta.ScopeRead, "")
	res = e.call("GET", "/me", ada, nil)
	if !reflect.DeepEqual(res.json["groups"], []any{"mobile"}) || len(res.json["grants"].([]any)) != 1 {
		t.Errorf("me: %s", res.raw)
	}

	if res := e.call("DELETE", "/grants/"+jsonNumber(grantID), e.admin, nil); res.status != 204 {
		t.Errorf("delete grant: %d %s", res.status, res.raw)
	}
	if res := e.call("DELETE", "/grants/"+jsonNumber(grantID), e.admin, nil); res.status != 404 {
		t.Errorf("delete grant twice: %d", res.status)
	}
	if res := e.call("DELETE", "/grants/abc", e.admin, nil); res.status != 404 {
		t.Errorf("delete grant with a bad id: %d", res.status)
	}
	if res := e.call("DELETE", "/groups/mobile/members/ada@example.com", e.admin, nil); res.status != 204 {
		t.Errorf("remove member: %d", res.status)
	}
	if res := e.call("DELETE", "/groups/mobile", e.admin, nil); res.status != 204 {
		t.Errorf("delete group: %d", res.status)
	}

	// Everything above is in the audit log, newest first, and pages.
	res = e.call("GET", "/audit?limit=3", e.admin, nil)
	events, _ := res.json["events"].([]any)
	if res.status != 200 || len(events) != 3 || events[0].(map[string]any)["action"] != "group.delete" || res.json["next_before"] == nil {
		t.Fatalf("audit: %d %s", res.status, res.raw)
	}
	next := e.call("GET", "/audit?limit=3&before="+jsonNumber(res.json["next_before"].(float64)), e.admin, nil)
	older, _ := next.json["events"].([]any)
	if len(older) != 3 || older[0].(map[string]any)["id"].(float64) >= events[2].(map[string]any)["id"].(float64) {
		t.Errorf("second page: %s", next.raw)
	}
	res = e.call("GET", "/audit?action=grant.put", e.admin, nil)
	if events := res.json["events"].([]any); len(events) != 1 || events[0].(map[string]any)["actor"] != "root@example.com" || res.json["next_before"] != nil {
		t.Errorf("filtered audit: %s", res.raw)
	}
	for _, q := range []string{"limit=0", "limit=9999", "limit=x", "before=x"} {
		if res := e.call("GET", "/audit?"+q, e.admin, nil); res.status != 400 {
			t.Errorf("audit?%s: %d", q, res.status)
		}
	}
	if bytes.Contains(e.call("GET", "/audit?limit=500", e.admin, nil).raw, []byte("a long enough password")) {
		t.Error("the audit log contains a password")
	}
}

func jsonNumber(f float64) string {
	return strings.TrimSuffix(strings.TrimRight(jsonString(f), "0"), ".")
}

func jsonString(f float64) string {
	b, _ := json.Marshal(int64(f))
	return string(b) + ".0"
}

func TestTokens(t *testing.T) {
	e := newEnv(t)
	e.user("ada@example.com")
	ada := e.token("ada@example.com", meta.ScopeAdmin, "")

	res := e.call("POST", "/tokens", ada, m{"name": "ci", "scope": "publish", "packages": "acme_*", "expires_in": "90d"})
	secret, _ := res.json["token"].(string)
	if res.status != 201 || !strings.HasPrefix(secret, "pubpkg_") || res.json["user"] != "ada@example.com" ||
		res.json["packages"] != "acme_*" || res.json["expires_at"] == nil {
		t.Fatalf("create token: %d %s", res.status, res.raw)
	}
	id := jsonNumber(res.json["id"].(float64))
	if res := e.call("GET", "/me", secret, nil); res.status != 200 {
		t.Errorf("the new token does not work: %d", res.status)
	}
	// The secret is shown once.
	res = e.call("GET", "/tokens", ada, nil)
	if res.status != 200 || len(res.json["tokens"].([]any)) != 2 || bytes.Contains(res.raw, []byte(secret)) || bytes.Contains(res.raw, []byte(`"token"`)) {
		t.Errorf("list tokens: %d %s", res.status, res.raw)
	}
	if res := e.call("GET", "/tokens?all=true", e.admin, nil); len(res.json["tokens"].([]any)) != 3 {
		t.Errorf("all tokens: %s", res.raw)
	}

	for what, body := range map[string]m{
		"no name":             {"scope": "read"},
		"unknown scope":       {"name": "x", "scope": "root"},
		"bad lifetime":        {"name": "x", "expires_in": "soon"},
		"negative lifetime":   {"name": "x", "expires_in": "-1h"},
		"bad pattern":         {"name": "x", "packages": "Acme"},
		"limited admin token": {"name": "x", "scope": "admin", "packages": "acme_*"},
	} {
		if res := e.call("POST", "/tokens", ada, body); res.status != 400 {
			t.Errorf("%s: %d %s", what, res.status, res.raw)
		}
	}
	if res := e.call("POST", "/tokens", ada, m{"name": "x", "user": "root@example.com"}); res.status != 403 {
		t.Errorf("member creating a token for someone else: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/tokens", e.admin, m{"name": "svc", "user": "ada@example.com"}); res.status != 201 || res.json["scope"] != "read" {
		t.Errorf("administrator creating a token for someone: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/tokens", e.admin, m{"name": "svc", "user": "nobody@example.com"}); res.status != 404 {
		t.Errorf("token for an unknown user: %d %s", res.status, res.raw)
	}

	// Members revoke their own tokens only.
	rootToken := e.call("POST", "/tokens", e.admin, m{"name": "mine"})
	if res := e.call("DELETE", "/tokens/"+jsonNumber(rootToken.json["id"].(float64)), ada, nil); res.status != 403 && res.status != 404 {
		t.Errorf("member revoking someone else's token: %d %s", res.status, res.raw)
	}
	if res := e.call("GET", "/me", rootToken.json["token"].(string), nil); res.status != 200 {
		t.Error("the token a member could not revoke stopped working")
	}
	if res := e.call("DELETE", "/tokens/"+id, ada, nil); res.status != 204 {
		t.Errorf("revoke: %d %s", res.status, res.raw)
	}
	if res := e.call("GET", "/me", secret, nil); res.status != 401 {
		t.Errorf("revoked token: %d", res.status)
	}
	if res := e.call("DELETE", "/tokens/999999", ada, nil); res.status != 404 {
		t.Errorf("revoke unknown token: %d", res.status)
	}
}

func TestChangeOwnPassword(t *testing.T) {
	e := newEnv(t)
	res := e.call("POST", "/me/password", e.admin, m{"current_password": "wrong password!", "new_password": "another long password"})
	if res.status != 400 && res.status != 403 {
		t.Errorf("wrong current password: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/me/password", e.admin, m{"current_password": "correct horse battery", "new_password": "short"}); res.status != 400 {
		t.Errorf("weak new password: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/me/password", e.admin, m{"current_password": "correct horse battery", "new_password": "another long password"}); res.status != 204 {
		t.Fatalf("change password: %d %s", res.status, res.raw)
	}
	u, _ := e.meta.GetUserByEmail(t.Context(), "root@example.com")
	if !auth.VerifyPassword(u.PasswordHash, "another long password") || auth.VerifyPassword(u.PasswordHash, "correct horse battery") {
		t.Error("the password was not changed")
	}
}

func TestUpstreamCache(t *testing.T) {
	e := newEnv(t)

	// A server that does not proxy has no cache to manage.
	if res := e.call("GET", "/upstream/packages", e.admin, nil); res.status != 404 || !strings.Contains(string(res.raw), "upstream.mode is not proxy") {
		t.Errorf("without a proxy: %d %s", res.status, res.raw)
	}

	up := upstreamtest.New()
	t.Cleanup(up.Close)
	up.Add("http", "1.0.0", "1.2.0")
	up.Add("path", "1.9.0")
	blobs, err := blobfs.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	proxy := &upstream.Proxy{URL: up.URL, Meta: e.meta, Blobs: blobs, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	e.manage.Upstream = proxy

	res := e.call("GET", "/upstream/packages", e.admin, nil)
	if res.status != 200 || len(res.json["packages"].([]any)) != 0 || res.json["total"] != float64(0) {
		t.Fatalf("empty cache: %d %s", res.status, res.raw)
	}

	res = e.call("POST", "/upstream/packages/http/refresh", e.admin, nil)
	if res.status != 200 || res.json["versions"] != float64(2) || res.json["name"] != "http" {
		t.Fatalf("refresh: %d %s", res.status, res.raw)
	}
	if res := e.call("POST", "/upstream/packages/path/refresh", e.admin, nil); res.status != 200 {
		t.Fatalf("refresh: %d %s", res.status, res.raw)
	}
	rc, _, err := proxy.OpenArchive(t.Context(), "http", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()

	res = e.call("GET", "/upstream/packages", e.admin, nil)
	packages := res.json["packages"].([]any)
	cache := res.json["cache"].(map[string]any)
	if len(packages) != 2 || res.json["total"] != float64(2) || cache["packages"] != float64(2) || cache["archives"] != float64(1) || cache["bytes"].(float64) <= 0 {
		t.Fatalf("cache: %s", res.raw)
	}
	first := packages[0].(map[string]any)
	if first["name"] != "http" || first["archives"] != float64(1) || first["bytes"] != cache["bytes"] || first["checked_at"] == "" {
		t.Errorf("first package: %v", first)
	}
	if res := e.call("GET", "/upstream/packages?q=pat&limit=1", e.admin, nil); len(res.json["packages"].([]any)) != 1 || res.json["total"] != float64(1) {
		t.Errorf("filtered: %s", res.raw)
	}
	if res := e.call("GET", "/upstream/packages?limit=1&offset=1", e.admin, nil); res.json["packages"].([]any)[0].(map[string]any)["name"] != "path" {
		t.Errorf("second page: %s", res.raw)
	}
	for _, q := range []string{"limit=0", "limit=501", "limit=x", "offset=-1"} {
		if res := e.call("GET", "/upstream/packages?"+q, e.admin, nil); res.status != 400 {
			t.Errorf("?%s: %d", q, res.status)
		}
	}

	if res := e.call("POST", "/upstream/packages/nothing_here/refresh", e.admin, nil); res.status != 404 {
		t.Errorf("refreshing what upstream lacks: %d %s", res.status, res.raw)
	}
	up.SetDown(true)
	if res := e.call("POST", "/upstream/packages/args/refresh", e.admin, nil); res.status != 502 || res.code() != "upstream_unavailable" {
		t.Errorf("refreshing with upstream away: %d %s", res.status, res.raw)
	}
	up.SetDown(false)

	if res := e.call("DELETE", "/upstream/packages/http", e.admin, nil); res.status != 204 {
		t.Fatalf("evict: %d %s", res.status, res.raw)
	}
	if res := e.call("DELETE", "/upstream/packages/http", e.admin, nil); res.status != 404 {
		t.Errorf("evicting twice: %d", res.status)
	}
	res = e.call("GET", "/upstream/packages", e.admin, nil)
	if cache := res.json["cache"].(map[string]any); cache["packages"] != float64(1) || cache["archives"] != float64(0) || cache["bytes"] != float64(0) {
		t.Errorf("after evicting: %s", res.raw)
	}
	if res := e.call("POST", "/upstream/packages/path/refresh", e.admin, nil); res.status != 200 {
		t.Errorf("refreshing straight after upstream came back: %d %s", res.status, res.raw)
	}
	if again, _, err := proxy.OpenArchive(t.Context(), "http", "1.0.0"); err != nil {
		t.Errorf("an evicted package is fetched again when asked for: %v", err)
	} else {
		again.Close()
	}

	// Only administrators.
	e.user("dev@example.com")
	for _, token := range []string{e.token("dev@example.com", meta.ScopeAdmin, ""), e.token("root@example.com", meta.ScopePublish, "")} {
		for _, c := range [][2]string{{"GET", "/upstream/packages"}, {"DELETE", "/upstream/packages/path"}, {"POST", "/upstream/packages/path/refresh"}} {
			if res := e.call(c[0], c[1], token, nil); res.status != 403 {
				t.Errorf("%s %s without the right: %d", c[0], c[1], res.status)
			}
		}
	}
	if res := e.call("GET", "/audit?action=upstream.evict", e.admin, nil); len(res.json["events"].([]any)) != 1 {
		t.Errorf("audit: %s", res.raw)
	}
}

func TestPackageLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	e.user("ada@example.com")
	ada, _ := e.meta.GetUserByEmail(ctx, "ada@example.com")
	for i, version := range []string{"1.0.0", "1.1.0"} {
		id := fmt.Sprintf("u%d", i)
		if err := e.meta.CreateUpload(ctx, meta.Upload{ID: id, ArchiveKey: "archives/" + id, Owner: "ada@example.com", Size: 1, SHA256: "aa", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.meta.PublishUpload(ctx, id, metatest.NewVersion("foo", version, time.Now()), meta.PublishOptions{OwnerUserID: ada.ID}); err != nil {
			t.Fatal(err)
		}
	}
	owner := e.token("ada@example.com", meta.ScopeAdmin, "")
	publish := e.token("ada@example.com", meta.ScopePublish, "")

	// A token that may only publish cannot manage the package.
	if res := e.call("PUT", "/packages/foo/versions/1.1.0/retraction", publish, nil); res.status != 403 {
		t.Errorf("retracting with a publish token: %d %s", res.status, res.raw)
	}
	if res := e.call("PUT", "/packages/foo/versions/1.1.0/retraction", owner, nil); res.status != 204 {
		t.Fatalf("retract: %d %s", res.status, res.raw)
	}
	if v, _ := e.meta.GetVersion(ctx, "foo", "1.1.0"); !v.Retracted {
		t.Error("the version is not retracted")
	}
	if res := e.call("DELETE", "/packages/foo/versions/1.1.0/retraction", owner, nil); res.status != 204 {
		t.Errorf("restore: %d %s", res.status, res.raw)
	}
	if res := e.call("PUT", "/packages/foo/versions/7.0.0/retraction", owner, nil); res.status != 404 {
		t.Errorf("retracting an unknown version: %d %s", res.status, res.raw)
	}

	if res := e.call("PUT", "/packages/foo/discontinuation", owner, map[string]any{"replaced_by": "Not A Name"}); res.status != 400 {
		t.Errorf("a bad replacement: %d %s", res.status, res.raw)
	}
	if res := e.call("PUT", "/packages/foo/discontinuation", owner, map[string]any{"replaced_by": "foo_next"}); res.status != 204 {
		t.Fatalf("discontinue: %d %s", res.status, res.raw)
	}
	if p, _ := e.meta.GetPackage(ctx, "foo"); !p.Discontinued || p.ReplacedBy != "foo_next" {
		t.Errorf("package = %+v", p)
	}
	// Without a body there is no replacement.
	if res := e.call("PUT", "/packages/foo/discontinuation", owner, nil); res.status != 204 {
		t.Errorf("discontinue without a body: %d %s", res.status, res.raw)
	}
	if p, _ := e.meta.GetPackage(ctx, "foo"); !p.Discontinued || p.ReplacedBy != "" {
		t.Errorf("package = %+v", p)
	}
	if res := e.call("DELETE", "/packages/foo/discontinuation", owner, nil); res.status != 204 {
		t.Errorf("restore: %d %s", res.status, res.raw)
	}

	// Deleting is for server administrators.
	if res := e.call("DELETE", "/packages/foo/versions/1.1.0", owner, nil); res.status != 403 {
		t.Errorf("the owner deleting a version: %d %s", res.status, res.raw)
	}
	if res := e.call("DELETE", "/packages/foo", owner, nil); res.status != 403 {
		t.Errorf("the owner deleting the package: %d %s", res.status, res.raw)
	}
	if res := e.call("DELETE", "/packages/foo/versions/1.1.0", e.admin, nil); res.status != 200 || res.json["package_deleted"] != false {
		t.Fatalf("delete a version: %d %s", res.status, res.raw)
	}
	if res := e.call("DELETE", "/packages/foo/versions/1.1.0", e.admin, nil); res.status != 404 {
		t.Errorf("deleting it again: %d %s", res.status, res.raw)
	}
	if res := e.call("DELETE", "/packages/foo", e.admin, nil); res.status != 200 || res.json["versions_deleted"] != float64(1) {
		t.Fatalf("delete the package: %d %s", res.status, res.raw)
	}
	if res := e.call("DELETE", "/packages/foo", e.admin, nil); res.status != 404 {
		t.Errorf("deleting it again: %d %s", res.status, res.raw)
	}
}
