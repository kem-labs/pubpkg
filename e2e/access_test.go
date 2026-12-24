//go:build e2e

package e2e

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// cli runs a pubpkg command against the server's data, as an operator would.
func (s *server) cli(stdin string, args ...string) string {
	s.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = s.env
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		s.t.Fatalf("pubpkg %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

func (s *server) tokenFor(email, scope string, more ...string) string {
	s.t.Helper()
	return s.cli("", append([]string{"token", "create", "--name", "e2e", "--owner", email, "--scope", scope}, more...)...)
}

// api calls the management API and decodes its answer.
func api(t *testing.T, method, target, token string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, target, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{"raw": string(raw)}
	}
	return res.StatusCode, out
}

// Whoever publishes a package first owns it. Nobody else can publish it
// until they are given access, and the client tells them why
// (unpub issues #19, #36, #46, #57, #83).
func TestPackageOwnership(t *testing.T) {
	s := startServer(t, nil)
	ada, bob := newClient(t), newClient(t)
	ada.addToken(s.url, s.tokenFor("ada@example.com", "publish"))
	bob.addToken(s.url, s.tokenFor("bob@example.com", "publish"))

	ada.mustPublish("e2e_owned", "1.0.0", s.url)

	out, code := bob.publish(bob.writePackage("e2e_owned", "1.1.0", s.url, nil))
	if code == 0 {
		t.Fatalf("someone else published a new version of the package:\n%s", out)
	}
	wantOutput(t, "publishing someone else's package", out, "You are not allowed to publish package e2e_owned")
	// Being refused does not cost Bob his token: he can still read, and
	// publish a package of his own.
	if got := bob.resolved(bob.writeApp("e2e_owned", "any", s.url)); got != "1.0.0" {
		t.Errorf("after the refused publish the latest version is %s, want 1.0.0", got)
	}
	bob.mustPublish("e2e_bobs", "1.0.0", s.url)

	// The operator gives Bob access from the command line.
	s.cli("", "grant", "add", "--packages", "e2e_owned", "--user", "bob@example.com", "--level", "publish")
	bob.mustPublish("e2e_owned", "1.1.0", s.url)

	// A token limited to some packages cannot publish others, even for
	// their owner.
	ci := newClient(t)
	ci.addToken(s.url, s.tokenFor("ada@example.com", "publish", "--packages", "e2e_ci_*"))
	out, code = ci.publish(ci.writePackage("e2e_owned", "1.2.0", s.url, nil))
	if code == 0 {
		t.Errorf("a token limited to other packages published:\n%s", out)
	}
	wantOutput(t, "publishing outside a token's limit", out, "This token is limited to packages matching")
	ci.mustPublish("e2e_ci_tools", "1.0.0", s.url)

	// The management API shows who has access and what happened.
	s.cli("", "user", "create", "--email", "root@example.com", "--role", "admin")
	admin := s.tokenFor("root@example.com", "admin")
	status, body := api(t, "GET", s.url+"/api/v1/grants?package=e2e_owned", admin, nil)
	grants, _ := body["grants"].([]any)
	if status != 200 || len(grants) != 2 {
		t.Fatalf("grants: %d %v", status, body)
	}
	who := map[string]string{}
	for _, g := range grants {
		g := g.(map[string]any)
		who[g["user"].(string)] = g["level"].(string)
	}
	if who["ada@example.com"] != "admin" || who["bob@example.com"] != "publish" {
		t.Errorf("grants = %v", who)
	}
	status, body = api(t, "GET", s.url+"/api/v1/audit?action=publish.refuse", admin, nil)
	if events, _ := body["events"].([]any); status != 200 || len(events) != 2 {
		t.Errorf("refused publishes in the audit log: %d %v", status, body)
	}
	// A publish token is not enough for the management API.
	if status, _ := api(t, "GET", s.url+"/api/v1/grants", s.tokenFor("root@example.com", "publish"), nil); status != 403 {
		t.Errorf("management API with a publish token: %d", status)
	}
}

// With auth.read set to restricted, a package is visible only to those given
// access to it; here through a group, set up with the management API.
func TestRestrictedRead(t *testing.T) {
	s := startServer(t, map[string]string{"AUTH_READ": "restricted", "AUTH_CREATE_PACKAGES": "granted"})
	s.cli("", "user", "create", "--email", "root@example.com", "--role", "admin")
	admin := s.tokenFor("root@example.com", "admin")
	call := func(method, path string, body any) {
		t.Helper()
		if status, out := api(t, method, s.url+"/api/v1"+path, admin, body); status >= 300 {
			t.Fatalf("%s %s: %d %v", method, path, status, out)
		}
	}

	ada, bob := newClient(t), newClient(t)
	ada.addToken(s.url, s.tokenFor("ada@example.com", "publish"))
	bob.addToken(s.url, s.tokenFor("bob@example.com", "read"))

	// Nobody may create packages until they are given a name to use.
	out, code := ada.publish(ada.writePackage("e2e_secret", "1.0.0", s.url, nil))
	if code == 0 {
		t.Fatalf("a package was created without access to its name:\n%s", out)
	}
	wantOutput(t, "creating a package without a grant", out, "does not exist yet and you are not allowed to create it")
	call("POST", "/grants", map[string]any{"pattern": "e2e_*", "user": "ada@example.com", "level": "publish"})
	ada.mustPublish("e2e_secret", "1.0.0", s.url)

	app := bob.writeApp("e2e_secret", "any", s.url)
	out, code = bob.dart(app, "", "pub", "get")
	if code == 0 {
		t.Fatalf("a package was installed without access to it:\n%s", out)
	}
	wantOutput(t, "installing without access", out, "You do not have access to package")

	call("POST", "/groups", map[string]any{"name": "mobile"})
	call("PUT", "/groups/mobile/members/bob@example.com", nil)
	call("POST", "/grants", map[string]any{"pattern": "e2e_secret", "group": "mobile", "level": "read"})
	if got := bob.resolved(app); got != "1.0.0" {
		t.Errorf("installed %s, want 1.0.0", got)
	}

	// Disabling a user stops their tokens at once. The client is told the
	// token is not valid and forgets it.
	s.cli("", "user", "update", "bob@example.com", "--disable")
	fresh := bob.writeApp("e2e_secret", "any", s.url)
	if out, code := bob.dart(fresh, "", "pub", "get"); code == 0 {
		t.Errorf("a disabled user installed a package:\n%s", out)
	}
}

// The publish rules refuse a package with a message that says which rule.
func TestPublishRules(t *testing.T) {
	s := startServer(t, map[string]string{
		"PUBLISH_RULES_NAME_PATTERN":            "e2e_acme_[a-z0-9_]+",
		"PUBLISH_RULES_NO_PRERELEASE":           "e2e_acme_core",
		"PUBLISH_RULES_FORBID_GIT_DEPENDENCIES": "true",
	})
	dev := newClient(t)
	dev.addToken(s.url, s.tokenFor("dev@example.com", "publish"))

	out, code := dev.publish(dev.writePackage("e2e_other", "1.0.0", s.url, nil))
	if code == 0 {
		t.Errorf("a package with a forbidden name was published:\n%s", out)
	}
	wantOutput(t, "forbidden name", out, `Package name "e2e_other" is not allowed on this server: names must match e2e_acme_[a-z0-9_]+`)

	// A name that only contains a match is refused too.
	out, code = dev.publish(dev.writePackage("x_e2e_acme_core", "1.0.0", s.url, nil))
	if code == 0 {
		t.Errorf("a name that merely contains the pattern was published:\n%s", out)
	}

	out, code = dev.publish(dev.writePackage("e2e_acme_core", "1.0.0-beta.1", s.url, nil))
	if code == 0 {
		t.Errorf("a pre-release of a protected package was published:\n%s", out)
	}
	wantOutput(t, "pre-release", out, "1.0.0-beta.1")

	dev.mustPublish("e2e_acme_core", "1.0.0", s.url)
	dev.mustPublish("e2e_acme_ui", "1.0.0-beta.1", s.url)
}

// A new package may not take a name that exists on pub.dev, which is how a
// client could otherwise be handed the wrong package.
func TestUpstreamNameCheck(t *testing.T) {
	if os.Getenv("PUBPKG_E2E_OFFLINE") != "" {
		t.Skip("PUBPKG_E2E_OFFLINE is set; this test asks pub.dev whether a package exists")
	}
	s := startServer(t, map[string]string{"PUBLISH_UPSTREAM_NAME_CHECK": "true"})
	dev := newClient(t)
	dev.addToken(s.url, s.tokenFor("dev@example.com", "publish"))

	out, code := dev.publish(dev.writePackage("path", "99.0.0", s.url, nil))
	if code == 0 {
		t.Fatalf("a package named like one on pub.dev was published:\n%s", out)
	}
	wantOutput(t, "name taken upstream", out, "A package named path already exists on https://pub.dev")
	dev.mustPublish("e2e_surely_not_on_pub_dev_7f3a", "1.0.0", s.url)
}

// A service of the operator's is asked about every publish and can refuse it
// with its own message.
func TestValidationWebhook(t *testing.T) {
	const secret = "hook-secret"
	var mu sync.Mutex
	var seen []map[string]any
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		if r.Header.Get("X-Pubpkg-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		var p map[string]any
		json.Unmarshal(body, &p)
		mu.Lock()
		seen = append(seen, p)
		mu.Unlock()
		if name, _ := p["package"].(string); strings.Contains(name, "blocked") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{"message": "Releases are frozen until Monday."})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()

	s := startServer(t, map[string]string{"PUBLISH_WEBHOOK_URL": hook.URL, "PUBLISH_WEBHOOK_SECRET": secret})
	dev := newClient(t)
	dev.addToken(s.url, s.tokenFor("dev@example.com", "publish"))

	dev.mustPublish("e2e_hooked", "1.0.0", s.url)
	out, code := dev.publish(dev.writePackage("e2e_blocked", "1.0.0", s.url, nil))
	if code == 0 {
		t.Errorf("the webhook's refusal was ignored:\n%s", out)
	}
	wantOutput(t, "refused by the webhook", out, "Releases are frozen until Monday.")

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0]["package"] != "e2e_hooked" || seen[0]["version"] != "1.0.0" ||
		seen[0]["uploader"] != "dev@example.com" || seen[0]["new_package"] != true {
		t.Errorf("the webhook saw %v", seen)
	}

	// When the service is down, nothing is published.
	hook.Close()
	out, code = dev.publish(dev.writePackage("e2e_hooked", "1.1.0", s.url, nil))
	if code == 0 {
		t.Errorf("a publish went through while the webhook was down:\n%s", out)
	}
	wantOutput(t, "webhook down", out, "that check could not be made")
}

// A person signs in to the web pages with a password, creates a token there
// and uses it with the dart client. The server sits under a path behind a
// proxy, which is where cookies and links go wrong.
func TestWebSignInAndToken(t *testing.T) {
	var backend *url.URL
	p := proxy(t, func(pr *httputil.ProxyRequest) {
		pr.SetURL(backend)
		pr.Out.URL.Path, pr.Out.URL.RawPath = pr.In.URL.Path, pr.In.URL.RawPath
	})
	p.Start()
	hosted := p.URL + "/tools/pub"
	s := startServer(t, map[string]string{"SERVER_PUBLIC_URL": hosted})
	backend, _ = url.Parse(s.url)

	const password = "correct horse battery"
	s.cli(password+"\n", "user", "create", "--email", "ada@example.com", "--password-stdin")

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	get := func(target string) (int, string, string) {
		t.Helper()
		res, err := browser.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Request.URL.String(), string(body)
	}
	post := func(target string, form url.Values) (int, string, string) {
		t.Helper()
		res, err := browser.PostForm(target, form)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Request.URL.String(), string(body)
	}
	field := func(body, name string) string {
		t.Helper()
		m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("the page has no %s field:\n%s", name, body)
		}
		return m[1]
	}

	// The front page leads to the sign-in form, under the public address.
	status, at, body := get(hosted + "/")
	if status != 200 || at != hosted+"/login?next=%2F" {
		t.Fatalf("GET /: %d at %s", status, at)
	}
	if css, _, _ := get(hosted + "/static/pubpkg.css"); css != 200 {
		t.Errorf("stylesheet: %d", css)
	}
	if _, _, wrong := post(hosted+"/login", url.Values{"email": {"ada@example.com"}, "password": {"not the password"}, "login_token": {field(body, "login_token")}}); !strings.Contains(wrong, "not correct") {
		t.Errorf("wrong password:\n%s", wrong)
	}
	status, at, body = post(hosted+"/login", url.Values{"email": {"ada@example.com"}, "password": {password}, "login_token": {field(body, "login_token")}})
	if status != 200 || at != hosted+"/account" || !strings.Contains(body, "ada@example.com") {
		t.Fatalf("sign in: %d at %s\n%s", status, at, body)
	}
	for _, c := range jar.Cookies(mustParse(t, hosted+"/account")) {
		if c.Name == "pubpkg_session" {
			// The cookie must not be sent to other applications on the host.
			if len(jar.Cookies(mustParse(t, p.URL+"/other"))) != 0 {
				t.Error("the session cookie is sent outside the server's path")
			}
		}
	}

	status, _, body = post(hosted+"/account/tokens", url.Values{"csrf": {field(body, "csrf")}, "name": {"laptop"}, "scope": {"publish"}, "expires_in": {"30d"}})
	token := regexp.MustCompile(`pubpkg_[0-9a-f]{64}`).FindString(body)
	if status != 200 || token == "" || !strings.Contains(body, "dart pub token add "+hosted) {
		t.Fatalf("create token: %d\n%s", status, body)
	}

	dev := newClient(t)
	dev.addToken(hosted, token)
	dev.mustPublish("e2e_from_web", "1.0.0", hosted)
	if got := dev.resolved(dev.writeApp("e2e_from_web", "any", hosted)); got != "1.0.0" {
		t.Errorf("installed %s", got)
	}

	// Signing out ends it.
	_, _, body = get(hosted + "/account")
	if status, at, _ := post(hosted+"/logout", url.Values{"csrf": {field(body, "csrf")}}); status != 200 || at != hosted+"/login" {
		t.Errorf("sign out: %d at %s", status, at)
	}
	if _, at, _ := get(hosted + "/account"); at != hosted+"/login" {
		t.Errorf("the account page is still open after signing out (at %s)", at)
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
