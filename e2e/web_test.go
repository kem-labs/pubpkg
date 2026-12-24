//go:build e2e

package e2e

import (
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A package published with the dart tool shows up in the web pages, under
// the address people use; the command its page gives installs it; and what
// the tools download is counted.
func TestBrowsePublishedPackages(t *testing.T) {
	port := freePort(t)
	hosted := fmt.Sprintf("http://127.0.0.1:%d/tools/pub", port)
	s := startServer(t, map[string]string{"SERVER_PUBLIC_URL": hosted, "UI_TITLE": "Acme Packages"})
	startNginx(t, port, fmt.Sprintf(`
        location /tools/pub/ {
            proxy_pass %s;
            proxy_set_header Host $host;
            client_max_body_size 100m;
            proxy_request_buffering off;
        }`, s.url))

	const password = "correct horse battery"
	s.cli(password+"\n", "user", "create", "--email", "ada@example.com", "--password-stdin")

	dev := newClient(t)
	dev.addToken(hosted, s.tokenFor("ada@example.com", "publish"))
	for _, version := range []string{"1.0.0", "1.1.0"} {
		dir := dev.writePackage("e2e_browse", version, hosted, map[string]string{
			"README.md":         "# e2e_browse\n\nFinds the **needle** in a haystack.\n\n```dart\nvoid main() {}\n```\n",
			"example/main.dart": "void main() => print('an example');\n",
		})
		if out, code := dev.publish(dir); code != 0 {
			t.Fatalf("publishing %s: exit %d\n%s", version, code, out)
		}
	}

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	do := func(res *http.Response, err error) (int, string, string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Request.URL.String(), string(body)
	}
	get := func(path string) string {
		t.Helper()
		status, at, body := do(browser.Get(hosted + path))
		if status != 200 {
			t.Fatalf("GET %s: %d at %s", path, status, at)
		}
		return body
	}
	field := func(body, name string) string {
		t.Helper()
		m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("the page has no %s field", name)
		}
		return html.UnescapeString(m[1])
	}

	// Signing in from the page that was asked for leads back to it.
	form := get("/packages/e2e_browse")
	status, at, page := do(browser.PostForm(hosted+"/login", url.Values{
		"email": {"ada@example.com"}, "password": {password},
		"login_token": {field(form, "login_token")}, "next": {field(form, "next")},
	}))
	if status != 200 || at != hosted+"/packages/e2e_browse" {
		t.Fatalf("signing in: %d at %s", status, at)
	}
	wantOutput(t, "the package page", page, "Acme Packages", "e2e_browse 1.1.0", "<strong>needle</strong>",
		`href="`+hosted+`/packages/e2e_browse/versions"`, `href="`+hosted+`/static/pubpkg.css`, "MIT")
	// Every address of this server in the page is under the public one.
	for _, m := range regexp.MustCompile(`(?:href|src|action)="([^"#]*)"`).FindAllStringSubmatch(page, -1) {
		// Other sites are fine; an address on this host must have the path.
		target := m[1]
		if elsewhere := strings.HasPrefix(target, "https://"); !elsewhere && !strings.HasPrefix(target, hosted+"/") {
			t.Errorf("the page links to %q, outside %s", target, hosted)
		}
	}
	for _, asset := range []string{"/static/pubpkg.css", "/static/pubpkg.js", "/static/theme.js", "/static/highlight.css"} {
		get(asset)
	}

	wantOutput(t, "the search", get("/packages?q=needle"), "/packages/e2e_browse", "1.1.0")
	wantOutput(t, "the versions tab", get("/packages/e2e_browse/versions"), "1.0.0", "1.1.0", hosted+"/packages/e2e_browse/versions/1.0.0.tar.gz")
	wantOutput(t, "the example tab", get("/packages/e2e_browse/example"), "an example")
	if body := get("/packages/e2e_browse/versions/1.0.0.tar.gz"); !strings.HasPrefix(body, "\x1f\x8b") {
		t.Error("the browser's download is not a gzip archive")
	}

	// The command on the Installing tab works as shown.
	install := get("/packages/e2e_browse/install")
	command := "dart pub add e2e_browse --hosted-url " + hosted
	wantOutput(t, "the install tab", install, command)
	app := filepath.Join(t.TempDir(), "app")
	writeFiles(t, app, map[string]string{
		"pubspec.yaml":  "name: e2e_app\npublish_to: none\nenvironment:\n  sdk: ^3.0.0\n",
		"bin/main.dart": "import 'package:e2e_browse/e2e_browse.dart';\n\nvoid main() => print('got $packageVersion');\n",
	})
	if out, code := dev.dart(app, "", strings.Fields(command)[1:]...); code != 0 {
		t.Fatalf("%s: exit %d\n%s", command, code, out)
	}
	if out, code := dev.dart(app, "", "run", "bin/main.dart"); code != 0 || !strings.Contains(out, "got 1.1.0") {
		t.Fatalf("running the application: exit %d\n%s", code, out)
	}

	// One download by the browser and one by the dart tool, once the server
	// has written its counts.
	deadline := time.Now().Add(40 * time.Second)
	for {
		badge := get("/badge/d/e2e_browse.svg")
		if strings.Contains(badge, "2/month") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the downloads were not counted:\n%s", badge)
		}
		time.Sleep(time.Second)
	}

	// Without the session the pages are closed again.
	other := &http.Client{}
	if _, at, _ := do(other.Get(hosted + "/packages")); !strings.HasPrefix(at, hosted+"/login") {
		t.Errorf("the list without signing in is at %s", at)
	}
	if status, _, _ := do(other.Get(hosted + "/badge/v/e2e_browse.svg")); status != 404 {
		t.Errorf("the badge of a private package without signing in: %d", status)
	}
}
