package web_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
	"github.com/kem-labs/pubpkg/internal/manage"
	blobfs "github.com/kem-labs/pubpkg/internal/store/blob/fs"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/upstream"
	"github.com/kem-labs/pubpkg/internal/upstream/upstreamtest"
	"github.com/kem-labs/pubpkg/internal/web"
)

const mitLicense = "MIT License\n\nCopyright (c) 2026 Acme\n\nPermission is hereby granted, free of charge, to any person obtaining a copy\nof this software and associated documentation files (the \"Software\"), to deal\nin the Software without restriction.\n"

// addUser creates a user who can sign in with the test password.
func (e *env) addUser(email, role string) {
	e.t.Helper()
	if _, err := e.manage.CreateUser(e.t.Context(), nil, manage.UserInput{Email: email, Role: role, Password: password}); err != nil {
		e.t.Fatal(err)
	}
}

// publish publishes an archive as the user, the way a signed-in browser
// would be allowed to.
func (e *env) publish(email string, archive []byte) {
	e.t.Helper()
	ctx := e.t.Context()
	u, err := e.meta.GetUserByEmail(ctx, email)
	if err != nil {
		e.t.Fatal(err)
	}
	by := &access.Actor{User: u, Session: true}
	id, err := e.reg.Upload(ctx, by, bytes.NewReader(archive))
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.reg.Finalize(ctx, by, id, e.base); err != nil {
		e.t.Fatal(err)
	}
}

// pkg builds the archive of a package with the usual files.
func pkg(name, version, pubspecExtra string, more ...archivetest.Entry) []byte {
	entries := []archivetest.Entry{
		{Name: "pubspec.yaml", Body: archivetest.Pubspec(name, version) + pubspecExtra},
		{Name: "lib/" + name + ".dart", Body: "int answer() => 42;\n"},
	}
	return archivetest.Build(append(entries, more...)...)
}

func (p page) has(t *testing.T, what string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(p.body, want) {
			t.Errorf("%s lacks %q", what, want)
		}
	}
}

func (p page) lacks(t *testing.T, what string, unwanted ...string) {
	t.Helper()
	for _, s := range unwanted {
		if strings.Contains(p.body, s) {
			t.Errorf("%s has %q", what, s)
		}
	}
}

// ok fetches a page and checks that it is served, and that it keeps to the
// content security policy: no inline script or style.
func (b *browser) ok(path string) page {
	b.t.Helper()
	p := b.get(path)
	if p.status != http.StatusOK {
		b.t.Fatalf("GET %s: %d → %q", path, p.status, p.location)
	}
	if inlineScript.MatchString(p.body) || strings.Contains(p.body, "<style") || regexp.MustCompile(`\sstyle\s*=`).MatchString(p.body) {
		b.t.Errorf("GET %s: the page has inline script or style, which its content security policy forbids", path)
	}
	if csp := p.header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		b.t.Errorf("GET %s: Content-Security-Policy = %q", path, csp)
	}
	return p
}

func TestBrowsePackages(t *testing.T) {
	for _, prefix := range []string{"", "/pub"} {
		t.Run("prefix "+prefix, func(t *testing.T) {
			e := newEnv(t, options{prefix: prefix})
			readme := "# Alpha\n\nAn <script>alert(1)</script>unsafe [guide](doc/guide.md).\n\n```dart\nvoid main() {}\n```\n"
			extra := "repository: https://github.com/acme/alpha\ntopics:\n  - http\n  - network\n"
			files := []archivetest.Entry{
				{Name: "README.md", Body: readme},
				{Name: "CHANGELOG.md", Body: "## 1.1.0\n\n- Faster.\n"},
				{Name: "LICENSE", Body: mitLicense},
				{Name: "example/main.dart", Body: "void main() { print('example here'); }\n"},
			}
			for _, v := range []string{"1.0.0", "1.1.0", "2.0.0-dev.1"} {
				e.publish("ada@example.com", pkg("alpha", v, extra, files...))
			}
			e.publish("ada@example.com", pkg("beta_plugin", "0.1.0",
				"dependencies:\n  flutter:\n    sdk: flutter\nflutter:\n  plugin:\n    platforms:\n      android:\n        pluginClass: X\n      ios:\n        pluginClass: X\n"))

			b := e.browser()
			// Reading needs an account here, and signing in leads back.
			res := b.get("/packages?q=alpha")
			if res.status != http.StatusSeeOther || res.location != e.base+"/login?next="+url.QueryEscape("/packages?q=alpha") {
				t.Fatalf("GET /packages, signed out: %d → %q", res.status, res.location)
			}
			form := b.get(strings.TrimPrefix(res.location, e.base))
			res = b.post("/login", url.Values{
				"email": {"ada@example.com"}, "password": {password},
				"login_token": {hidden(t, form.body, "login_token")}, "next": {hidden(t, form.body, "next")},
			})
			if res.status != http.StatusSeeOther || res.location != e.base+"/packages?q=alpha" {
				t.Fatalf("signing in: %d → %q", res.status, res.location)
			}

			home := b.ok("/")
			home.has(t, "the start page", `href="`+e.base+`/packages/alpha"`, "Recently updated", `action="`+e.base+`/packages"`)

			list := b.ok("/packages")
			list.has(t, "the list", `href="`+e.base+`/packages/alpha"`, `href="`+e.base+`/packages/beta_plugin"`,
				"Test package alpha.", "#http", "MIT", "1.1.0", ">2<")
			list.lacks(t, "the list", "2.0.0-dev.1") // a prerelease is not the latest version

			found := b.ok("/packages?q=alph")
			found.has(t, "a search by the start of a name", "/packages/alpha")
			found.lacks(t, "a search by the start of a name", "/packages/beta_plugin")
			b.ok("/packages?q=unsafe").has(t, "a search by a word of the readme", "/packages/alpha")
			none := b.ok("/packages?q=zebra")
			none.lacks(t, "a search that matches nothing", `/packages/alpha"`)

			plugins := b.ok("/packages?q=" + url.QueryEscape("is:plugin"))
			plugins.has(t, "the plugin filter", "/packages/beta_plugin")
			plugins.lacks(t, "the plugin filter", `/packages/alpha"`)
			web := b.ok("/packages?q=" + url.QueryEscape("platform:web"))
			web.has(t, "the web filter", "/packages/alpha")
			web.lacks(t, "the web filter", "/packages/beta_plugin")
			b.ok("/packages?q="+url.QueryEscape("topic:http")).has(t, "the topic filter", "/packages/alpha")

			p := b.ok("/packages/alpha")
			p.has(t, "the package page", "<title>alpha 1.1.0", "Alpha</h1>", "2.0.0-dev.1",
				`href="https://github.com/acme/alpha/blob/HEAD/doc/guide.md"`, "Repository (GitHub)", "#network",
				`href="`+e.base+`/packages/alpha/versions"`, `class="chroma"`, "site-header-search")
			p.lacks(t, "the package page", "alert(1)</script>", "<script>alert")

			b.ok("/packages/alpha/changelog").has(t, "the changelog", "Faster.")
			b.ok("/packages/alpha/example").has(t, "the example", "example/main.dart", "example here")
			b.ok("/packages/alpha/license").has(t, "the license", "Permission is hereby granted")
			b.ok("/packages/alpha/install").has(t, "the install tab",
				"dart pub add alpha --hosted-url "+e.base, "alpha: ^1.1.0", "dart pub token add "+e.base)
			versions := b.ok("/packages/alpha/versions")
			versions.has(t, "the versions tab", `href="`+e.base+`/packages/alpha/versions/1.0.0"`,
				`href="`+e.base+`/packages/alpha/versions/1.0.0.tar.gz"`, "Prerelease versions", "2.0.0-dev.1")

			old := b.ok("/packages/alpha/versions/1.0.0")
			old.has(t, "the page of an old version", "<title>alpha 1.0.0", `href="`+e.base+`/packages/alpha/versions/1.0.0/changelog"`)
			b.ok("/packages/alpha/versions/1.0.0/install").has(t, "the install tab of an old version", "alpha: ^1.0.0")

			for _, path := range []string{"/packages/nope", "/packages/alpha/versions/9.9.9", "/packages/alpha/nonsense", "/packages/Bad-Name", "/badge/v/nope.svg", "/badge/x/alpha.svg"} {
				if res := b.get(path); res.status != http.StatusNotFound {
					t.Errorf("GET %s: %d, want 404", path, res.status)
				}
			}

			// A signed-in browser can download, and the download is counted.
			for range 3 {
				if res := b.get("/packages/alpha/versions/1.1.0.tar.gz"); res.status != http.StatusOK || res.header.Get("Content-Type") != "application/octet-stream" {
					t.Fatalf("download: %d %q", res.status, res.header.Get("Content-Type"))
				}
			}
			if err := e.stats.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			b.ok("/packages/alpha").has(t, "the package page after downloads", ">3<")
			top := b.ok("/packages?sort=downloads")
			if a, z := strings.Index(top.body, "/packages/alpha\""), strings.Index(top.body, "/packages/beta_plugin\""); a < 0 || z < a {
				t.Errorf("sorted by downloads, alpha (%d) should come before beta_plugin (%d)", a, z)
			}

			badge := b.get("/badge/v/alpha.svg")
			if badge.status != 200 || !strings.HasPrefix(badge.header.Get("Content-Type"), "image/svg+xml") || !strings.Contains(badge.body, "v1.1.0") {
				t.Errorf("version badge: %d %q", badge.status, badge.header.Get("Content-Type"))
			}
			if d := b.get("/badge/d/alpha"); d.status != 200 || !strings.Contains(d.body, "3/month") {
				t.Errorf("downloads badge: %d\n%s", d.status, d.body)
			}

			// The API's own answers at the shared addresses are untouched.
			if res := b.get("/packages/alpha.json"); res.status != http.StatusUnauthorized && res.status != http.StatusOK {
				t.Errorf("GET /packages/alpha.json: %d", res.status)
			}
			b.ok("/help").has(t, "the help page", "dart pub token add")
		})
	}
}

func TestListPagination(t *testing.T) {
	e := newEnv(t, options{})
	for i := range 23 {
		*e.now = e.now.Add(time.Minute)
		e.publish("ada@example.com", pkg("pkg_"+string(rune('a'+i)), "1.0.0", ""))
	}
	b := e.browser()
	b.signIn("ada@example.com", password)

	count := func(p page) int {
		return len(regexp.MustCompile(`class="packages-item"`).FindAllString(p.body, -1))
	}
	first := b.ok("/packages?sort=updated")
	first.has(t, "page 1", ">23<", "/packages/pkg_w\"", `/packages?page=2&amp;sort=updated`)
	if n := count(first); n != 10 {
		t.Errorf("page 1 lists %d packages, want 10", n)
	}
	last := b.ok("/packages?sort=updated&page=3")
	last.has(t, "page 3", "/packages/pkg_a\"")
	if n := count(last); n != 3 {
		t.Errorf("page 3 lists %d packages, want 3", n)
	}
	// A page past the end shows the last one, and nonsense the first.
	if n := count(b.ok("/packages?page=99")); n != 3 {
		t.Errorf("page 99 lists %d packages, want 3", n)
	}
	if n := count(b.ok("/packages?page=-4&sort=nonsense")); n != 10 {
		t.Errorf("page -4 lists %d packages, want 10", n)
	}
	// A very long query is cut, not refused.
	b.ok("/packages?q=" + strings.Repeat("x", 5000))
}

func TestRestrictedPackagesStayHidden(t *testing.T) {
	e := newEnv(t, options{readMode: access.ReadRestricted})
	e.addUser("bob@example.com", "")
	e.publish("ada@example.com", pkg("secret_pkg", "1.0.0", ""))

	ada, bob := e.browser(), e.browser()
	ada.signIn("ada@example.com", password)
	bob.signIn("bob@example.com", password)

	bob.ok("/packages").lacks(t, "the list for someone without access", "secret_pkg")
	bob.ok("/").lacks(t, "the start page for someone without access", "secret_pkg")
	bob.ok("/packages?q=secret").lacks(t, "a search by someone without access", "/packages/secret_pkg")
	hidden, absent := bob.get("/packages/secret_pkg"), bob.get("/packages/absent_pkg")
	if hidden.status != http.StatusNotFound || absent.status != http.StatusNotFound {
		t.Fatalf("hidden: %d, absent: %d; want 404 for both", hidden.status, absent.status)
	}
	if a, b := strings.ReplaceAll(hidden.body, "secret_pkg", "X"), strings.ReplaceAll(absent.body, "absent_pkg", "X"); a != b {
		t.Error("the page for a package one may not read differs from that for a package that does not exist")
	}
	for _, path := range []string{"/badge/v/secret_pkg.svg", "/packages/secret_pkg/versions", "/packages/secret_pkg/versions/1.0.0.tar.gz"} {
		if res := bob.get(path); res.status != http.StatusNotFound && res.status != http.StatusForbidden {
			t.Errorf("GET %s without access: %d", path, res.status)
		}
	}

	// The owner sees an Admin tab and gives Bob read access there.
	admin := ada.ok("/packages/secret_pkg/admin")
	admin.has(t, "the admin tab", "ada@example.com", `action="`+e.base+`/packages/secret_pkg/admin/grants"`)
	csrf := hiddenValue(t, admin.body, "csrf")
	if res := ada.post("/packages/secret_pkg/admin/grants", url.Values{"who": {"bob@example.com"}, "level": {"read"}}); res.status != http.StatusForbidden {
		t.Errorf("a grant without the CSRF token: %d", res.status)
	}
	if res := ada.post("/packages/secret_pkg/admin/grants", url.Values{"who": {"nobody@example.com"}, "level": {"read"}, "csrf": {csrf}}); res.status < 400 {
		t.Errorf("a grant to an unknown user: %d", res.status)
	}
	res := ada.post("/packages/secret_pkg/admin/grants", url.Values{"who": {"bob@example.com"}, "level": {"read"}, "csrf": {csrf}})
	if res.status != http.StatusSeeOther {
		t.Fatalf("grant: %d\n%s", res.status, res.body)
	}

	bob.ok("/packages").has(t, "the list after the grant", "/packages/secret_pkg")
	seen := bob.ok("/packages/secret_pkg")
	seen.lacks(t, "the page for a reader", "/packages/secret_pkg/admin")
	if res := bob.get("/packages/secret_pkg/admin"); res.status != http.StatusNotFound {
		t.Errorf("the admin tab for a reader: %d", res.status)
	}
	if res := bob.post("/packages/secret_pkg/admin/grants", url.Values{"who": {"bob@example.com"}, "level": {"admin"}, "csrf": {hiddenValue(t, seen.body, "csrf")}}); res.status != http.StatusForbidden && res.status != http.StatusNotFound {
		t.Errorf("a reader raising their own access: %d", res.status)
	}

	// Ada takes the access away again.
	admin = ada.ok("/packages/secret_pkg/admin")
	m := regexp.MustCompile(`/packages/secret_pkg/admin/grants/(\d+)/delete`).FindAllStringSubmatch(admin.body, -1)
	if len(m) != 2 {
		t.Fatalf("the admin tab lists %d grants, want 2", len(m))
	}
	grants, err := e.meta.ListGrants(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var bobs int64
	for _, g := range grants {
		if g.Level == "read" {
			bobs = g.ID
		}
	}
	if res := ada.post("/packages/secret_pkg/admin/grants/"+strconv.FormatInt(bobs, 10)+"/delete", url.Values{"csrf": {csrf}}); res.status != http.StatusSeeOther {
		t.Fatalf("removing the grant: %d", res.status)
	}
	if res := bob.get("/packages/secret_pkg"); res.status != http.StatusNotFound {
		t.Errorf("after the grant is removed: %d", res.status)
	}
	for _, want := range []string{"ada@example.com grant.put secret_pkg", "ada@example.com grant.delete secret_pkg"} {
		if !contains(e.audited(), want) {
			t.Errorf("the audit log lacks %q: %v", want, e.audited())
		}
	}
}

// hiddenValue is hidden for a page that may have the field more than once.
func hiddenValue(t *testing.T, body, name string) string { t.Helper(); return hidden(t, body, name) }

func TestPublicServerNeedsNoAccount(t *testing.T) {
	e := newEnv(t, options{readMode: access.ReadPublic, upstream: "https://pub.dev"})
	e.publish("ada@example.com", pkg("open_pkg", "1.0.0", ""))
	b := e.browser()

	b.ok("/").has(t, "the start page", "/packages/open_pkg", `href="`+e.base+`/login"`)
	b.ok("/packages").has(t, "the list", "/packages/open_pkg")
	p := b.ok("/packages/open_pkg")
	p.lacks(t, "the page for a visitor", "ada@example.com", "/packages/open_pkg/admin", "dart pub token add")
	b.ok("/packages/open_pkg/install").lacks(t, "the install tab of a public server", "dart pub token add")
	if res := b.get("/packages/open_pkg/versions/1.0.0.tar.gz"); res.status != http.StatusOK {
		t.Errorf("download without an account: %d", res.status)
	}
	if res := b.get("/badge/v/open_pkg.svg"); res.status != http.StatusOK {
		t.Errorf("badge without an account: %d", res.status)
	}
	// Nothing here by that name: the pages point upstream.
	b.ok("/packages?q=provider").has(t, "an empty search", "https://pub.dev/packages?q=provider")
	if res := b.get("/packages/provider"); res.status != http.StatusNotFound || !strings.Contains(res.body, "https://pub.dev/packages/provider") {
		t.Errorf("a package that is not here: %d", res.status)
	}
	if res := b.get("/admin/users"); res.status != http.StatusSeeOther {
		t.Errorf("the admin pages for a visitor: %d", res.status)
	}
}

func TestSignInNextIsNotAnOpenRedirect(t *testing.T) {
	e := newEnv(t, options{})
	for _, next := range []string{"https://evil.example", "//evil.example", `/\evil.example`, "javascript:alert(1)", "evil"} {
		b := e.browser()
		form := b.get("/login?next=" + url.QueryEscape(next))
		res := b.post("/login", url.Values{
			"email": {"ada@example.com"}, "password": {password},
			"login_token": {hidden(t, form.body, "login_token")}, "next": {next},
		})
		if res.status != http.StatusSeeOther || res.location != e.base+"/account" {
			t.Errorf("next=%q: %d → %q, want the account page", next, res.status, res.location)
		}
	}
}

func TestAdminPages(t *testing.T) {
	e := newEnv(t, options{})
	e.addUser("root@example.com", meta.RoleAdmin)
	e.publish("ada@example.com", pkg("alpha", "1.0.0", ""))

	member := e.browser()
	member.signIn("ada@example.com", password)
	member.ok("/").lacks(t, "the header for a member", "/admin/users")
	for _, path := range []string{"/admin", "/admin/users", "/admin/audit"} {
		if res := member.get(path); res.status != http.StatusNotFound && res.status != http.StatusForbidden {
			t.Errorf("GET %s as a member: %d", path, res.status)
		}
	}

	b := e.browser()
	b.signIn("root@example.com", password)
	if res := b.get("/admin"); res.status != http.StatusSeeOther || res.location != e.base+"/admin/users" {
		t.Errorf("GET /admin: %d → %q", res.status, res.location)
	}
	users := b.ok("/admin/users")
	users.has(t, "the users page", "ada@example.com", "root@example.com")
	csrf := hidden(t, users.body, "csrf")
	if res := member.post("/admin/users", url.Values{"email": {"eve@example.com"}, "csrf": {hidden(t, member.ok("/account").body, "csrf")}}); res.status < 400 {
		t.Errorf("a member creating a user: %d", res.status)
	}

	post := func(path string, form url.Values) {
		t.Helper()
		form.Set("csrf", csrf)
		if res := b.post(path, form); res.status != http.StatusSeeOther {
			t.Fatalf("POST %s: %d\n%s", path, res.status, res.body)
		}
	}
	post("/admin/users", url.Values{"email": {"cy@example.com"}, "name": {"Cy"}, "role": {"member"}, "password": {"a long enough password"}})
	post("/admin/users/update", url.Values{"email": {"cy@example.com"}, "disabled": {"true"}})
	post("/admin/groups", url.Values{"name": {"mobile"}})
	post("/admin/groups/members", url.Values{"group": {"mobile"}, "email": {"ada@example.com"}})
	post("/admin/access", url.Values{"pattern": {"acme_*"}, "who": {"group:mobile"}, "level": {"publish"}})

	b.ok("/admin/users").has(t, "the users page", "cy@example.com", "disabled")
	b.ok("/admin/groups").has(t, "the groups page", "mobile", "ada@example.com")
	b.ok("/admin/access").has(t, "the access page", "acme_*", "mobile", "publish")
	b.ok("/admin/audit").has(t, "the audit page", "user.create", "group.create", "grant.put", "root@example.com")

	// A mistake is shown on the page, not as a bare error.
	if res := b.post("/admin/users", url.Values{"email": {"not an address"}, "csrf": {csrf}}); res.status != http.StatusBadRequest && res.status != http.StatusUnprocessableEntity {
		t.Errorf("a bad address: %d", res.status)
	} else if !strings.Contains(res.body, "<form") {
		t.Error("a bad address does not show the page again")
	}

	post("/admin/groups/members/remove", url.Values{"group": {"mobile"}, "email": {"ada@example.com"}})
	post("/admin/groups/delete", url.Values{"group": {"mobile"}})
	b.ok("/admin/groups").lacks(t, "the groups page after deleting", ">mobile<")
	if res := b.get("/admin/nonsense"); res.status != http.StatusNotFound {
		t.Errorf("GET /admin/nonsense: %d", res.status)
	}
}

func TestBrandingAndOverrides(t *testing.T) {
	dir := t.TempDir()
	templates, static := filepath.Join(dir, "templates"), filepath.Join(dir, "static")
	for _, d := range []string{templates, static} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(templates, "help.html"), `{{define "main"}}<p>Ask the platform team in #packages.</p>{{end}}`)
	write(filepath.Join(static, "extra.css"), "body { margin: 0 }\n")
	logo := filepath.Join(dir, "logo.svg")
	write(logo, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><rect width="1" height="1"/></svg>`)

	e := newEnv(t, options{readMode: access.ReadPublic, site: web.Site{
		Title: "Acme Packages", Tagline: "Everything Acme ships.", LogoFile: logo,
		Colors: map[string]string{"primary": "#aa0044", "header": "#101010"}, TemplatesDir: templates, StaticDir: static, Version: "1.2.3",
	}})
	b := e.browser()
	home := b.ok("/")
	home.has(t, "the start page", "Acme Packages", "Everything Acme ships.", "/static/brand/logo?v=", "/static/brand.css", "1.2.3")
	b.ok("/help").has(t, "the replaced help page", "Ask the platform team in #packages.", "Acme Packages")

	brand := b.get("/static/brand.css")
	if brand.status != 200 || !strings.Contains(brand.body, "--link-light: #aa0044") || !strings.Contains(brand.body, "--header-bg: #101010") {
		t.Errorf("brand.css: %d\n%s", brand.status, brand.body)
	}
	if res := b.get("/static/brand/logo"); res.status != 200 || res.header.Get("Content-Type") != "image/svg+xml" {
		t.Errorf("the logo: %d %q", res.status, res.header.Get("Content-Type"))
	}
	if res := b.get("/static/extra.css"); res.status != 200 || !strings.Contains(res.body, "margin: 0") {
		t.Errorf("a file of the static directory: %d", res.status)
	}
	for _, path := range []string{"/static/pubpkg.css", "/static/pubpkg.js", "/static/theme.js", "/static/highlight.css", "/static/search.svg"} {
		if res := b.get(path); res.status != 200 || res.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s: %d, nosniff %q", path, res.status, res.header.Get("X-Content-Type-Options"))
		}
	}
	for _, path := range []string{"/static/../web.go", "/static/%2e%2e/logo.svg", "/static/templates/layout.html", "/static/"} {
		if res := b.get(path); res.status == 200 {
			t.Errorf("GET %s: %d", path, res.status)
		}
	}
}

func TestBrokenOverridesAreRefusedAtStart(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "home.html"), []byte(`{{define "main"}}{{.Nope.Nope}{{end}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, site := range map[string]web.Site{
		"a template that does not parse": {TemplatesDir: dir},
		"a colour that is not one":       {Colors: map[string]string{"primary": "red; } body { display: none"}},
		"an unknown colour name":         {Colors: map[string]string{"sidebar": "#000000"}},
		"a logo that is not there":       {LogoFile: filepath.Join(dir, "missing.svg")},
		"a logo of an unknown kind":      {LogoFile: filepath.Join(dir, "home.html")},
	} {
		w := &web.Web{Site: site}
		if err := w.Load(); err == nil {
			t.Errorf("%s: Load succeeded", name)
		}
	}
}

func TestAdminUpstreamCache(t *testing.T) {
	up := upstreamtest.New()
	t.Cleanup(up.Close)
	up.Add("http", "1.0.0", "1.2.0")
	up.Add("path", "1.9.0")

	e := newEnv(t, options{})
	e.addUser("root@example.com", meta.RoleAdmin)
	b := e.browser()
	b.signIn("root@example.com", password)

	// A server without a proxy has no such page.
	b.ok("/admin/users").lacks(t, "the admin menu without a proxy", "/admin/upstream")
	if res := b.get("/admin/upstream"); res.status != http.StatusNotFound {
		t.Errorf("GET /admin/upstream without a proxy: %d", res.status)
	}

	blobs, err := blobfs.New(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	proxy := &upstream.Proxy{URL: up.URL, Meta: e.meta, Blobs: blobs, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	e.manage.Upstream = proxy
	e.web.UpstreamURL = up.URL

	cache := b.ok("/admin/upstream")
	cache.has(t, "an empty cache", "Upstream cache", "Nothing has been fetched from upstream yet.", up.URL)
	csrf := hidden(t, cache.body, "csrf")
	post := func(path, pkg string) page {
		t.Helper()
		return b.post(path, url.Values{"package": {pkg}, "csrf": {csrf}})
	}

	// Fetch one by name, and let a download cache an archive.
	if res := post("/admin/upstream/refresh", "http"); res.status != http.StatusSeeOther || !strings.HasSuffix(res.location, "/admin/upstream?done=cache-fetched") {
		t.Fatalf("fetching http: %d → %q\n%s", res.status, res.location, res.body)
	}
	rc, _, err := proxy.OpenArchive(t.Context(), "http", "1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if _, err := proxy.Listing(t.Context(), "path"); err != nil {
		t.Fatal(err)
	}
	cache = b.ok("/admin/upstream")
	cache.has(t, "the cache", "<td>http</td>", "<td>path</td>", "<strong>2</strong> upstream packages", "<strong>1</strong> archive,")
	filtered := b.ok("/admin/upstream?q=htt")
	filtered.has(t, "the filtered cache", "<td>http</td>")
	filtered.lacks(t, "the filtered cache", "<td>path</td>")
	b.ok("/admin/upstream?q=zzz").has(t, "a filter that matches nothing", "Nothing matches.")

	// Mistakes are explained on the page.
	if res := post("/admin/upstream/refresh", "no_such_package"); res.status != http.StatusNotFound || !strings.Contains(res.body, "has no package") {
		t.Errorf("fetching a package upstream lacks: %d\n%s", res.status, res.body)
	}
	if res := post("/admin/upstream/evict", "never_cached"); res.status != http.StatusNotFound {
		t.Errorf("removing what is not cached: %d", res.status)
	}

	if res := post("/admin/upstream/evict", "http"); res.status != http.StatusSeeOther {
		t.Fatalf("removing http: %d\n%s", res.status, res.body)
	}
	after := b.ok("/admin/upstream")
	after.lacks(t, "the cache after removing http", "<td>http</td>")
	after.has(t, "the cache after removing http", "<td>path</td>", "<strong>0</strong> archives")
	b.ok("/admin/audit").has(t, "the audit log", "upstream.refresh", "upstream.evict")

	// Members cannot see or change it; a forged form is refused.
	e.addUser("mel@example.com", meta.RoleMember)
	member := e.browser()
	member.signIn("mel@example.com", password)
	if res := member.get("/admin/upstream"); res.status != http.StatusNotFound {
		t.Errorf("a member reading the cache: %d", res.status)
	}
	if res := member.post("/admin/upstream/evict", url.Values{"package": {"path"}, "csrf": {hidden(t, member.ok("/account").body, "csrf")}}); res.status < 400 {
		t.Errorf("a member removing from the cache: %d", res.status)
	}
	if res := b.post("/admin/upstream/evict", url.Values{"package": {"path"}, "csrf": {"forged"}}); res.status < 400 {
		t.Errorf("a forged form: %d", res.status)
	}
	b.ok("/admin/upstream").has(t, "the cache after refused changes", "<td>path</td>")
}

func TestPackageLifecyclePages(t *testing.T) {
	e := newEnv(t, options{})
	e.addUser("root@example.com", meta.RoleAdmin)
	e.addUser("bob@example.com", meta.RoleMember)
	e.publish("ada@example.com", pkg("acme_kit", "1.0.0", ""))
	e.publish("ada@example.com", pkg("acme_kit", "1.1.0", ""))
	ctx := t.Context()

	ada := e.browser()
	ada.signIn("ada@example.com", password)
	tab := ada.ok("/packages/acme_kit/admin")
	tab.has(t, "the owner's admin tab", `action="`+e.base+`/packages/acme_kit/admin/retract"`, "Mark as discontinued")
	// Deleting is not offered to the owner, and is refused if tried anyway.
	tab.lacks(t, "the owner's admin tab", "/admin/delete-version", `/packages/acme_kit/admin/delete"`)
	csrf := hidden(t, tab.body, "csrf")
	if res := ada.post("/packages/acme_kit/admin/delete", url.Values{"confirm": {"acme_kit"}, "csrf": {csrf}}); res.status != http.StatusForbidden {
		t.Errorf("the owner deleting the package: %d", res.status)
	}

	// Without the CSRF token nothing changes.
	if res := ada.post("/packages/acme_kit/admin/retract", url.Values{"version": {"1.1.0"}, "retracted": {"1"}}); res.status != http.StatusForbidden {
		t.Errorf("retract without a CSRF token: %d", res.status)
	}
	if res := ada.post("/packages/acme_kit/admin/retract", url.Values{"version": {"1.1.0"}, "retracted": {"1"}, "csrf": {csrf}}); res.status != http.StatusSeeOther {
		t.Fatalf("retract: %d %s", res.status, res.body)
	}
	ada.ok("/packages/acme_kit/admin").has(t, "after retracting", "retracted", `aria-label="Restore version 1.1.0"`)
	// The package page now shows the version that is not retracted.
	ada.ok("/packages/acme_kit").has(t, "the package page after retracting", "acme_kit 1.0.0")
	if items, _ := e.index.Items(ctx, []string{"acme_kit"}); len(items) != 1 || items[0].Latest != "1.0.0" {
		t.Errorf("the listing shows %+v as latest, want 1.0.0", items)
	}
	if res := ada.post("/packages/acme_kit/admin/retract", url.Values{"version": {"1.1.0"}, "retracted": {"0"}, "csrf": {csrf}}); res.status != http.StatusSeeOther {
		t.Fatalf("restore: %d", res.status)
	}

	if res := ada.post("/packages/acme_kit/admin/discontinue", url.Values{"discontinued": {"1"}, "replaced_by": {"Bad Name"}, "csrf": {csrf}}); res.status != http.StatusBadRequest {
		t.Errorf("a bad replacement: %d", res.status)
	}
	if res := ada.post("/packages/acme_kit/admin/discontinue", url.Values{"discontinued": {"1"}, "replaced_by": {"acme_kit2"}, "csrf": {csrf}}); res.status != http.StatusSeeOther {
		t.Fatalf("discontinue: %d %s", res.status, res.body)
	}
	ada.ok("/packages/acme_kit").has(t, "the page of a discontinued package", "This package is discontinued", "acme_kit2")
	ada.ok("/packages/acme_kit/admin").has(t, "the admin tab of a discontinued package", "Mark as maintained again")
	if res := ada.post("/packages/acme_kit/admin/discontinue", url.Values{"discontinued": {"0"}, "csrf": {csrf}}); res.status != http.StatusSeeOther {
		t.Fatalf("restore: %d", res.status)
	}

	// Someone who is not the package's administrator can do none of it.
	bob := e.browser()
	bob.signIn("bob@example.com", password)
	bobCSRF := hidden(t, bob.ok("/account").body, "csrf")
	for _, path := range []string{"retract", "discontinue", "delete-version", "delete"} {
		res := bob.post("/packages/acme_kit/admin/"+path, url.Values{"version": {"1.0.0"}, "retracted": {"1"}, "discontinued": {"1"}, "confirm": {"acme_kit"}, "csrf": {bobCSRF}})
		if res.status != http.StatusForbidden && res.status != http.StatusNotFound {
			t.Errorf("a stranger posting %s: %d", path, res.status)
		}
	}

	root := e.browser()
	root.signIn("root@example.com", password)
	tab = root.ok("/packages/acme_kit/admin")
	tab.has(t, "an administrator's admin tab", "/packages/acme_kit/admin/delete-version", `/packages/acme_kit/admin/delete"`)
	csrf = hidden(t, tab.body, "csrf")
	// The confirmation must match.
	if res := root.post("/packages/acme_kit/admin/delete-version", url.Values{"version": {"1.1.0"}, "confirm": {"1.0.0"}, "csrf": {csrf}}); res.status != http.StatusBadRequest {
		t.Errorf("deleting a version with the wrong confirmation: %d", res.status)
	}
	if res := root.post("/packages/acme_kit/admin/delete", url.Values{"confirm": {"acme"}, "csrf": {csrf}}); res.status != http.StatusBadRequest {
		t.Errorf("deleting the package with the wrong confirmation: %d", res.status)
	}
	if _, err := e.meta.GetVersion(ctx, "acme_kit", "1.1.0"); err != nil {
		t.Fatalf("a refused deletion removed the version: %v", err)
	}
	res := root.post("/packages/acme_kit/admin/delete-version", url.Values{"version": {"1.1.0"}, "confirm": {"1.1.0"}, "csrf": {csrf}})
	if res.status != http.StatusSeeOther || res.location != e.base+"/packages/acme_kit/admin" {
		t.Fatalf("delete a version: %d → %q %s", res.status, res.location, res.body)
	}
	if res := root.get("/packages/acme_kit/versions/1.1.0"); res.status != http.StatusNotFound {
		t.Errorf("the page of the deleted version: %d", res.status)
	}
	if res := root.get("/packages/acme_kit/versions/1.1.0.tar.gz"); res.status != http.StatusNotFound {
		t.Errorf("the archive of the deleted version: %d", res.status)
	}
	res = root.post("/packages/acme_kit/admin/delete", url.Values{"confirm": {"acme_kit"}, "csrf": {csrf}})
	if res.status != http.StatusSeeOther || res.location != e.base+"/packages" {
		t.Fatalf("delete the package: %d → %q", res.status, res.location)
	}
	if res := root.get("/packages/acme_kit"); res.status != http.StatusNotFound {
		t.Errorf("the page of the deleted package: %d", res.status)
	}
	root.ok("/packages").lacks(t, "the listing after deleting", "acme_kit")

	want := []string{"version.retract", "version.restore", "package.discontinue", "package.restore", "version.delete", "package.delete"}
	var got []string
	for _, a := range e.audited() {
		for _, w := range want {
			if strings.Contains(a, " "+w+" ") {
				got = append(got, w)
			}
		}
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("audited %v, want %v", got, want)
	}
}
