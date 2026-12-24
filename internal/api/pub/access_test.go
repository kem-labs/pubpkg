package pub_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/api/pub"
	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/policy"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

func (e *env) publishAs(token, name, version string) response {
	e.t.Helper()
	return e.publishArchive(token, archivetest.Package(name, version))
}

func (e *env) grant(in manage.GrantInput) {
	e.t.Helper()
	if _, err := e.manage.PutGrant(e.t.Context(), nil, in); err != nil {
		e.t.Fatal(err)
	}
}

// wantDenied checks a 403 that the dart client can show: the message is in
// the WWW-Authenticate header as well as the body.
func wantDenied(t *testing.T, what string, res response, text string) {
	t.Helper()
	if res.status != 403 || res.errCode() != "insufficient_permissions" || !strings.Contains(res.errMessage(), text) {
		t.Errorf("%s: %d %s; want 403 mentioning %q", what, res.status, res.raw, text)
	}
	if h := res.header.Get("WWW-Authenticate"); !strings.HasPrefix(h, `Bearer realm="pub", message="`) || !strings.Contains(h, text) {
		t.Errorf("%s: WWW-Authenticate = %q", what, h)
	}
}

func (e *env) auditActions() []string {
	e.t.Helper()
	events, err := e.meta.ListAudit(e.t.Context(), meta.AuditFilter{Limit: 500})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for i := len(events) - 1; i >= 0; i-- {
		if strings.HasPrefix(events[i].Action, "package.") || strings.HasPrefix(events[i].Action, "publish.") {
			out = append(out, events[i].Actor+" "+events[i].Action+" "+events[i].Target)
		}
	}
	return out
}

func TestFirstPublisherOwnsThePackage(t *testing.T) {
	e := newEnv(t, options{})
	ada := e.token(meta.ScopePublish, "ada@example.com")
	bob := e.token(meta.ScopePublish, "bob@example.com")
	root := e.token(meta.ScopePublish, "root@example.com")
	if _, err := e.manage.UpdateUser(t.Context(), nil, "root@example.com", manage.UserPatch{Role: ptr(meta.RoleAdmin)}); err != nil {
		t.Fatal(err)
	}

	if res := e.publishAs(ada, "acme_core", "1.0.0"); res.status != 200 {
		t.Fatalf("first publish: %d %s", res.status, res.raw)
	}
	grants, _ := e.meta.ListGrants(t.Context())
	if len(grants) != 1 || grants[0].Pattern != "acme_core" || grants[0].User != "ada@example.com" || grants[0].Level != meta.LevelAdmin {
		t.Fatalf("grants after the first publish = %+v", grants)
	}

	// Bob has a publish token, but not for this package.
	res := e.publishAs(bob, "acme_core", "1.1.0")
	wantDenied(t, "publishing someone else's package", res, "not allowed to publish package acme_core")
	if got := versionsOf(e.get("/api/packages/acme_core", e.read)); !reflect.DeepEqual(got, []string{"1.0.0"}) {
		t.Errorf("versions = %v", got)
	}
	if n := e.archivesOnDisk(); n != 1 {
		t.Errorf("%d archives on disk; the refused one must be removed", n)
	}

	// The owner and an administrator can; and so can Bob once he is given access.
	if res := e.publishAs(ada, "acme_core", "1.1.0"); res.status != 200 {
		t.Errorf("owner publishing: %d %s", res.status, res.raw)
	}
	if res := e.publishAs(root, "acme_core", "1.2.0"); res.status != 200 {
		t.Errorf("administrator publishing: %d %s", res.status, res.raw)
	}
	e.grant(manage.GrantInput{Pattern: "acme_core", User: "bob@example.com", Level: meta.LevelRead})
	wantDenied(t, "publishing with read access", e.publishAs(bob, "acme_core", "1.3.0"), "not allowed to publish")
	e.grant(manage.GrantInput{Pattern: "acme_core", User: "bob@example.com", Level: meta.LevelPublish})
	if res := e.publishAs(bob, "acme_core", "1.3.0"); res.status != 200 {
		t.Errorf("publishing after being given access: %d %s", res.status, res.raw)
	}
	// Later versions do not change who owns the package.
	if grants, _ := e.meta.ListGrants(t.Context()); len(grants) != 2 {
		t.Errorf("grants = %+v", grants)
	}
	v, _ := e.meta.GetVersion(t.Context(), "acme_core", "1.3.0")
	if v.Uploader != "bob@example.com" {
		t.Errorf("uploader = %q", v.Uploader)
	}

	want := []string{
		"ada@example.com package.publish acme_core",
		"bob@example.com publish.refuse acme_core",
		"ada@example.com package.publish acme_core",
		"root@example.com package.publish acme_core",
		"bob@example.com publish.refuse acme_core",
		"bob@example.com package.publish acme_core",
	}
	if got := e.auditActions(); !reflect.DeepEqual(got, want) {
		t.Errorf("audit trail:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func ptr[T any](v T) *T { return &v }

func TestGroupAndPatternGrants(t *testing.T) {
	e := newEnv(t, options{})
	ada := e.token(meta.ScopePublish, "ada@example.com")
	bob := e.token(meta.ScopePublish, "bob@example.com")
	e.mustPublish("acme_core", "1.0.0") // owned by publisher@example.com
	e.mustPublish("billing", "1.0.0")

	if _, err := e.manage.CreateGroup(t.Context(), nil, "mobile"); err != nil {
		t.Fatal(err)
	}
	if err := e.manage.SetGroupMember(t.Context(), nil, "mobile", "ada@example.com", true); err != nil {
		t.Fatal(err)
	}
	e.grant(manage.GrantInput{Pattern: "acme_*", Group: "mobile", Level: meta.LevelPublish})

	if res := e.publishAs(ada, "acme_core", "1.1.0"); res.status != 200 {
		t.Errorf("group member publishing a matching package: %d %s", res.status, res.raw)
	}
	wantDenied(t, "group member publishing another package", e.publishAs(ada, "billing", "1.1.0"), "billing")
	wantDenied(t, "non-member publishing", e.publishAs(bob, "acme_core", "1.2.0"), "acme_core")

	// Leaving the group ends the access at once.
	if err := e.manage.SetGroupMember(t.Context(), nil, "mobile", "ada@example.com", false); err != nil {
		t.Fatal(err)
	}
	wantDenied(t, "former group member publishing", e.publishAs(ada, "acme_core", "1.3.0"), "acme_core")
}

func TestCreateModeGranted(t *testing.T) {
	e := newEnv(t, options{createMode: access.CreateGranted})
	ada := e.token(meta.ScopePublish, "ada@example.com")

	res := e.publishAs(ada, "acme_new", "1.0.0")
	wantDenied(t, "creating a package without a grant", res, "does not exist yet and you are not allowed to create it")
	if res := e.get("/api/packages/acme_new", e.read); res.status != 404 {
		t.Errorf("the refused package exists: %d", res.status)
	}

	e.grant(manage.GrantInput{Pattern: "acme_*", User: "ada@example.com", Level: meta.LevelPublish})
	if res := e.publishAs(ada, "acme_new", "1.0.0"); res.status != 200 {
		t.Fatalf("creating a package the grant covers: %d %s", res.status, res.raw)
	}
	wantDenied(t, "creating a package the grant does not cover", e.publishAs(ada, "other_new", "1.0.0"), "other_new")
}

func TestTokenLimitedToPackages(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("acme_core", "1.0.0")
	e.mustPublish("billing", "1.0.0")
	limited := e.tokenFor(manage.TokenInput{User: "publisher@example.com", Name: "ci", Scope: meta.ScopePublish, Packages: "acme_*"})

	if res := e.get("/api/packages/acme_core", limited); res.status != 200 {
		t.Errorf("reading a matching package: %d %s", res.status, res.raw)
	}
	for _, path := range []string{
		"/api/packages/billing", "/api/packages/billing/versions/1.0.0",
		"/packages/billing/versions/1.0.0.tar.gz", "/packages/billing.json",
	} {
		wantDenied(t, "GET "+path, e.get(path, limited), "limited to packages matching")
	}

	// The user owns both packages; the token still only publishes one.
	if res := e.publishAs(limited, "acme_core", "1.1.0"); res.status != 200 {
		t.Errorf("publishing a matching package: %d %s", res.status, res.raw)
	}
	wantDenied(t, "publishing another package", e.publishAs(limited, "billing", "1.1.0"), "limited to packages matching")
	wantDenied(t, "creating a package outside the limit", e.publishAs(limited, "other", "1.0.0"), "limited to packages matching")
	if res := e.publishAs(limited, "acme_new", "1.0.0"); res.status != 200 {
		t.Errorf("creating a package inside the limit: %d %s", res.status, res.raw)
	}
}

func TestRestrictedRead(t *testing.T) {
	e := newEnv(t, options{readMode: access.ReadRestricted, upstreamMode: pub.UpstreamRedirect})
	e.mustPublish("acme_core", "1.0.0")
	e.mustPublish("billing", "1.0.0")
	ada := e.token(meta.ScopeRead, "ada@example.com")
	e.grant(manage.GrantInput{Pattern: "acme_*", User: "ada@example.com", Level: meta.LevelRead})

	if res := e.get("/api/packages/acme_core", ada); res.status != 200 {
		t.Errorf("reading with a grant: %d %s", res.status, res.raw)
	}
	if res := e.get("/packages/acme_core/versions/1.0.0.tar.gz", ada); res.status != 200 {
		t.Errorf("downloading with a grant: %d", res.status)
	}
	for _, path := range []string{
		"/api/packages/billing", "/api/packages/billing/versions/1.0.0",
		"/packages/billing/versions/1.0.0.tar.gz", "/packages/billing.json",
		// A version that does not exist is refused the same way.
		"/api/packages/billing/versions/9.9.9", "/packages/billing/versions/9.9.9.tar.gz",
	} {
		res := e.get(path, ada)
		wantDenied(t, "GET "+path, res, "do not have access to package")
		if bytes.Contains(res.raw, []byte("archive_url")) || len(res.raw) > 400 {
			t.Errorf("GET %s leaked content: %s", path, res.raw)
		}
	}
	// A conditional request does not get around it.
	etag := e.get("/api/packages/billing", e.publish).header.Get("ETag")
	if res := e.do("GET", "/api/packages/billing", ada, nil, map[string]string{"If-None-Match": etag}); res.status != 403 {
		t.Errorf("conditional request without access: %d", res.status)
	}

	// The owner reads their own; no token is still 401.
	if res := e.get("/api/packages/billing", e.publish); res.status != 200 {
		t.Errorf("owner reading: %d", res.status)
	}
	if res := e.get("/api/packages/billing", ""); res.status != 401 {
		t.Errorf("anonymous: %d", res.status)
	}
	// Packages that are not hosted here are still sent upstream.
	if res := e.get("/api/packages/http", ada); res.status != http.StatusFound {
		t.Errorf("upstream package in restricted mode: %d %s", res.status, res.raw)
	}
}

func TestDisabledUsersTokensStopWorking(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("foo", "1.0.0")
	if res := e.get("/api/packages/foo", e.read); res.status != 200 {
		t.Fatal(res.status)
	}
	if _, err := e.manage.UpdateUser(t.Context(), nil, "reader@example.com", manage.UserPatch{Disabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if res := e.get("/api/packages/foo", e.read); res.status != 401 || res.errCode() != "invalid_token" {
		t.Errorf("token of a disabled user: %d %s", res.status, res.raw)
	}
	if _, err := e.manage.UpdateUser(t.Context(), nil, "reader@example.com", manage.UserPatch{Disabled: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if res := e.get("/api/packages/foo", e.read); res.status != 200 {
		t.Errorf("token after the user was enabled again: %d", res.status)
	}
}

func TestPublishRules(t *testing.T) {
	e := newEnv(t, options{rules: &policy.Rules{
		NamePattern:           regexp.MustCompile(`^acme_[a-z0-9_]+$`),
		ForbidGitDependencies: true,
		NoPreRelease:          []string{"acme_core"},
	}})

	refused := func(what string, data []byte, code, text string) {
		t.Helper()
		res := e.publishArchive(e.publish, data)
		if res.status != 400 || res.errCode() != code || !strings.Contains(res.errMessage(), text) {
			t.Errorf("%s: %d %s; want 400 %s mentioning %q", what, res.status, res.raw, code, text)
		}
	}
	refused("name outside the pattern", archivetest.Package("other", "1.0.0"), "name_not_allowed", `"other"`)
	refused("pre-release of a protected package", archivetest.Package("acme_core", "1.0.0-beta.1"), "prerelease_not_allowed", "1.0.0-beta.1")
	refused("git dependency", archivetest.Build(archivetest.Entry{Name: "pubspec.yaml",
		Body: "name: acme_ui\nversion: 1.0.0\ndependencies:\n  tool:\n    git: https://github.com/x/tool.git\n"}), "dependency_not_allowed", `"tool"`)

	if n := e.archivesOnDisk(); n != 0 {
		t.Errorf("%d archives on disk after refused publishes", n)
	}
	if grants, _ := e.meta.ListGrants(t.Context()); len(grants) != 0 {
		t.Errorf("a refused publish made someone an owner: %+v", grants)
	}
	if res := e.publishAs(e.publish, "acme_core", "1.0.0"); res.status != 200 {
		t.Errorf("allowed publish: %d %s", res.status, res.raw)
	}
	if res := e.publishAs(e.publish, "acme_ui", "1.0.0-beta.1"); res.status != 200 {
		t.Errorf("pre-release of an unprotected package: %d %s", res.status, res.raw)
	}
}

func TestUpstreamNameGuard(t *testing.T) {
	var asked []string
	var mu sync.Mutex
	down := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		switch {
		case down:
			w.WriteHeader(503)
		case r.URL.Path == "/api/packages/http":
			w.WriteHeader(200)
		default:
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	e := newEnv(t, options{upstream: &policy.Upstream{URL: upstream.URL, Client: upstream.Client()}})

	res := e.publishAs(e.publish, "http", "9.9.9")
	if res.status != 400 || res.errCode() != "name_taken_upstream" || !strings.Contains(res.errMessage(), "already exists on "+upstream.URL) {
		t.Errorf("publishing a name that exists upstream: %d %s", res.status, res.raw)
	}
	if res := e.get("/api/packages/http", e.read); res.status != 404 {
		t.Errorf("the refused package exists: %d", res.status)
	}

	if res := e.publishAs(e.publish, "acme_core", "1.0.0"); res.status != 200 {
		t.Fatalf("publishing a free name: %d %s", res.status, res.raw)
	}
	// Only new names are checked: a package that is already here stays
	// publishable whatever happens upstream later.
	mu.Lock()
	asked = nil
	mu.Unlock()
	if res := e.publishAs(e.publish, "acme_core", "1.1.0"); res.status != 200 {
		t.Errorf("new version of an existing package: %d %s", res.status, res.raw)
	}
	if len(asked) != 0 {
		t.Errorf("upstream was asked about an existing package: %v", asked)
	}

	// When the check cannot be made, the name is not let through.
	down = true
	res = e.publishAs(e.publish, "acme_ui", "1.0.0")
	if res.status != 400 || res.errCode() != "upstream_unavailable" {
		t.Errorf("publishing while upstream is down: %d %s", res.status, res.raw)
	}
	if res := e.get("/api/packages/acme_ui", e.read); res.status != 404 {
		t.Errorf("the unchecked package was published: %d", res.status)
	}
}

func TestValidationWebhook(t *testing.T) {
	var got map[string]any
	answer, status := `{"allow":true}`, 200
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get(policy.SignatureHeader) != policy.Sign("s3cret", body) {
			w.WriteHeader(401)
			return
		}
		json.Unmarshal(body, &got)
		w.WriteHeader(status)
		io.WriteString(w, answer)
	}))
	defer hook.Close()
	e := newEnv(t, options{webhook: &policy.Webhook{URL: hook.URL, Secret: "s3cret", Client: hook.Client()}})

	if res := e.publishAs(e.publish, "acme_core", "1.0.0"); res.status != 200 {
		t.Fatalf("allowed publish: %d %s", res.status, res.raw)
	}
	if got["package"] != "acme_core" || got["version"] != "1.0.0" || got["uploader"] != "publisher@example.com" || got["new_package"] != true {
		t.Errorf("webhook payload = %v", got)
	}

	answer = `{"allow":false,"message":"The changelog needs a ticket number."}`
	res := e.publishAs(e.publish, "acme_core", "1.1.0")
	if res.status != 400 || res.errCode() != "rejected_by_webhook" || res.errMessage() != "The changelog needs a ticket number." {
		t.Errorf("refused publish: %d %s", res.status, res.raw)
	}
	if got["new_package"] != false {
		t.Errorf("payload for an existing package = %v", got)
	}

	answer, status = "", 500
	res = e.publishAs(e.publish, "acme_core", "1.1.0")
	if res.status != 400 || res.errCode() != "webhook_unavailable" {
		t.Errorf("publish while the webhook fails: %d %s", res.status, res.raw)
	}
	if got := versionsOf(e.get("/api/packages/acme_core", e.read)); !reflect.DeepEqual(got, []string{"1.0.0"}) {
		t.Errorf("versions = %v", got)
	}

	// The webhook is not asked about a publish that is refused anyway.
	got = nil
	other := e.token(meta.ScopePublish, "bob@example.com")
	wantDenied(t, "publish without access", e.publishAs(other, "acme_core", "1.2.0"), "acme_core")
	if got != nil {
		t.Error("the webhook was called for a publish the uploader has no right to make")
	}
}

// Several people publish the first version of the same new package at once.
// Exactly one becomes its owner; the others, who have no right to a package
// that now exists, are refused, whatever version they sent.
func TestRacingCreatorsOfOnePackage(t *testing.T) {
	e := newEnv(t, options{})
	const racers = 8
	tokens := make([]string, racers)
	for i := range tokens {
		tokens[i] = e.token(meta.ScopePublish, "racer"+string(rune('a'+i))+"@example.com")
	}
	var wins, refusals atomic.Int32
	var wg sync.WaitGroup
	for i, token := range tokens {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := e.publishAs(token, "contested", "1."+string(rune('0'+i))+".0")
			switch {
			case res.status == 200:
				wins.Add(1)
			case res.status == 403:
				refusals.Add(1)
			default:
				t.Errorf("publish: %d %s", res.status, res.raw)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || refusals.Load() != racers-1 {
		t.Fatalf("%d publishes succeeded and %d were refused; want 1 and %d", wins.Load(), refusals.Load(), racers-1)
	}
	grants, _ := e.meta.ListGrants(t.Context())
	if len(grants) != 1 || grants[0].Level != meta.LevelAdmin {
		t.Errorf("grants = %+v", grants)
	}
	versions := versionsOf(e.get("/api/packages/contested", e.read))
	v, _ := e.meta.GetVersion(t.Context(), "contested", versions[0])
	if len(versions) != 1 || v.Uploader != grants[0].User {
		t.Errorf("versions = %v, uploaded by %q, owned by %q", versions, v.Uploader, grants[0].User)
	}
	if n := e.archivesOnDisk(); n != 1 {
		t.Errorf("%d archives on disk, want 1", n)
	}
}

func TestUploaderEndpoints(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("acme_core", "1.0.0")
	owner := e.tokenFor(manage.TokenInput{User: "publisher@example.com", Name: "admin", Scope: meta.ScopeAdmin})
	e.user("bob@example.com")
	bob := e.token(meta.ScopePublish, "bob@example.com")

	add := func(token, pkg, email string) response {
		return e.do("POST", "/api/packages/"+pkg+"/uploaders", token, strings.NewReader(url.Values{"email": {email}}.Encode()),
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	}
	remove := func(token, pkg, email string) response {
		return e.do("DELETE", "/api/packages/"+pkg+"/uploaders/"+url.PathEscape(email), token, nil, nil)
	}

	if res := add("", "acme_core", "bob@example.com"); res.status != 401 {
		t.Errorf("without a token: %d", res.status)
	}
	// A publish token may publish; managing access takes the admin scope.
	wantDenied(t, "adding an uploader with a publish token", add(e.publish, "acme_core", "bob@example.com"), "")
	wantDenied(t, "adding yourself", add(bob, "acme_core", "bob@example.com"), "")
	wantDenied(t, "publishing before being added", e.publishAs(bob, "acme_core", "1.1.0"), "acme_core")

	res := add(owner, "acme_core", "bob@example.com")
	success, _ := res.json["success"].(map[string]any)
	if res.status != 200 || !strings.Contains(success["message"].(string), "bob@example.com") {
		t.Fatalf("adding an uploader: %d %s", res.status, res.raw)
	}
	if res := e.publishAs(bob, "acme_core", "1.1.0"); res.status != 200 {
		t.Errorf("publishing as a new uploader: %d %s", res.status, res.raw)
	}

	if res := add(owner, "acme_core", ""); res.status != 400 {
		t.Errorf("no email: %d %s", res.status, res.raw)
	}
	if res := add(owner, "acme_core", "nobody@example.com"); res.status != 404 {
		t.Errorf("unknown user: %d %s", res.status, res.raw)
	}
	if res := add(owner, "nope", "bob@example.com"); res.status != 404 {
		t.Errorf("unknown package: %d %s", res.status, res.raw)
	}

	if res := remove(owner, "acme_core", "bob@example.com"); res.status != 200 {
		t.Errorf("removing an uploader: %d %s", res.status, res.raw)
	}
	wantDenied(t, "publishing after being removed", e.publishAs(bob, "acme_core", "1.2.0"), "acme_core")
	if res := remove(owner, "acme_core", "bob@example.com"); res.status != 404 {
		t.Errorf("removing twice: %d %s", res.status, res.raw)
	}
	// The publish flow's own routes are not mistaken for a package.
	if res := e.get("/api/packages/versions/new", e.publish); res.status != 200 {
		t.Errorf("starting a publish: %d", res.status)
	}
}
