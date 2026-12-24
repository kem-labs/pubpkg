//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useServer makes a server the default one for the client, the way a team
// sets PUB_HOSTED_URL so that every package comes from its own server.
func (c *client) useServer(url string) {
	c.env = append(c.env, "PUB_HOSTED_URL="+url)
}

// fetch requests a path of a server with a token and returns the status and
// the body.
func fetch(t *testing.T, method, url, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

// mixedApp is an application that depends on a private package and a public
// one without saying where either comes from.
func mixedApp(t *testing.T, private, public string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "app")
	writeFiles(t, dir, map[string]string{
		"pubspec.yaml": fmt.Sprintf(`name: e2e_app
publish_to: none
environment:
  sdk: ^3.0.0
dependencies:
  %s: ^1.0.0
  %s: ^1.0.0
`, private, public),
		"bin/main.dart": fmt.Sprintf(`import 'package:%[1]s/%[1]s.dart' as private;
import 'package:%[2]s/%[2]s.dart' as public;

void main() => print('got ${private.packageVersion} and ${public.packageVersion}');
`, private, public),
	})
	return dir
}

func runApp(t *testing.T, c *client, app, want string) {
	t.Helper()
	if out, code := c.dart(app, "", "pub", "get"); code != 0 {
		t.Fatalf("dart pub get: exit %d\n%s", code, out)
	}
	if out, code := c.dart(app, "", "run", "bin/main.dart"); code != 0 || !strings.Contains(out, want) {
		t.Fatalf("dart run: exit %d, want %q in\n%s", code, want, out)
	}
}

// One address for everything: with upstream.mode set to proxy, a client
// whose PUB_HOSTED_URL names this server gets private packages and public
// ones from it, and keeps getting the public ones it has served before when
// the upstream repository is away.
//
// The upstream repository here is a second pubpkg that anyone may read,
// which keeps the test off the network.
func TestProxyServesPrivateAndUpstreamPackages(t *testing.T) {
	upstream := startServer(t, map[string]string{"AUTH_READ": "public"})
	author := newClient(t)
	author.addToken(upstream.url, upstream.token("publish"))
	author.mustPublish("e2e_public", "1.0.0", upstream.url)
	author.mustPublish("e2e_public", "1.1.0", upstream.url)
	author.mustPublish("e2e_public", "2.0.0", upstream.url)
	author.mustPublish("e2e_unvisited", "1.0.0", upstream.url)

	s := startServer(t, map[string]string{"UPSTREAM_MODE": "proxy", "UPSTREAM_URL": upstream.url, "UPSTREAM_CACHE_TTL": "1s"})
	publisher := s.token("publish")
	admin := s.token("admin")
	if out, code := pubpkg(t, s.env, "user", "update", "admin@example.com", "--role", "admin"); code != 0 {
		t.Fatalf("making an administrator: %d\n%s", code, out)
	}

	// A private package that itself depends on a public one.
	dev := newClient(t)
	dev.useServer(s.url)
	dev.addToken(s.url, publisher)
	pkg := dev.writePackage("e2e_private", "1.0.0", s.url, map[string]string{
		"pubspec.yaml": fmt.Sprintf(`name: e2e_private
version: 1.0.0
description: A package used to test publishing to a private package repository.
repository: https://example.com/e2e_private
publish_to: %s
environment:
  sdk: ^3.0.0
dependencies:
  e2e_public: ^1.0.0
`, s.url),
	})
	if out, code := dev.publish(pkg); code != 0 || !strings.Contains(out, "Successfully uploaded e2e_private version 1.0.0") {
		t.Fatalf("publishing a package with a public dependency: exit %d\n%s", code, out)
	}

	// Another machine installs both knowing only this server.
	user := newClient(t)
	user.useServer(s.url)
	user.addToken(s.url, s.token("read"))
	app := mixedApp(t, "e2e_private", "e2e_public")
	runApp(t, user, app, "got 1.0.0 and 1.1.0")

	lock, err := os.ReadFile(filepath.Join(app, "pubspec.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lock), s.url) || strings.Contains(string(lock), upstream.url) {
		t.Errorf("pubspec.lock should name this server only:\n%s", lock)
	}

	// Without a token the client is told to add one, also for a public package.
	stranger := newClient(t)
	stranger.useServer(s.url)
	out, code := stranger.dart(mixedApp(t, "e2e_private", "e2e_public"), "", "pub", "get")
	if code == 0 || !strings.Contains(out, "pub token add") {
		t.Errorf("dart pub get without a token: exit %d\n%s", code, out)
	}

	// The administrator sees what was kept.
	status, body := fetch(t, "GET", s.url+"/api/v1/upstream/packages", admin)
	var cache struct {
		Packages []struct {
			Name     string
			Archives int
		}
		Cache struct{ Packages, Archives int }
	}
	if err := json.Unmarshal([]byte(body), &cache); err != nil || status != 200 {
		t.Fatalf("GET /api/v1/upstream/packages: %d %s", status, body)
	}
	if len(cache.Packages) != 1 || cache.Packages[0].Name != "e2e_public" || cache.Packages[0].Archives != 1 {
		t.Errorf("the cache holds %+v, want e2e_public with the one archive that was installed", cache.Packages)
	}

	// The upstream repository goes away.
	upstream.stop()

	// A machine that has nothing yet still installs everything.
	later := newClient(t)
	later.useServer(s.url)
	later.addToken(s.url, s.token("read"))
	runApp(t, later, mixedApp(t, "e2e_private", "e2e_public"), "got 1.0.0 and 1.1.0")

	// What was never served cannot be, and the answer says why. It is a
	// 502, which the dart client retries for a while, so it is asked for
	// directly here.
	status, body = fetch(t, "GET", s.url+"/api/packages/e2e_unvisited", publisher)
	if status != http.StatusBadGateway || !strings.Contains(body, "could not be reached") {
		t.Errorf("a package that is not cached, with upstream away: %d %s", status, body)
	}
	status, body = fetch(t, "GET", s.url+"/packages/e2e_public/versions/2.0.0.tar.gz", publisher)
	if status != http.StatusBadGateway {
		t.Errorf("an archive that is not cached, with upstream away: %d %s", status, body)
	}
}

// A server on a network without access to the upstream repository serves
// what "pubpkg mirror" copied into it from a lock file.
func TestMirrorFillsAnOfflineServer(t *testing.T) {
	upstream := startServer(t, map[string]string{"AUTH_READ": "public"})
	author := newClient(t)
	author.addToken(upstream.url, upstream.token("publish"))
	author.mustPublish("e2e_public", "1.0.0", upstream.url)
	author.mustPublish("e2e_public", "1.1.0", upstream.url)
	author.mustPublish("e2e_other", "1.0.0", upstream.url)
	author.mustPublish("e2e_other", "1.5.0", upstream.url)
	author.mustPublish("e2e_unlisted", "1.0.0", upstream.url)

	// A developer with access to upstream resolves the application once.
	connected := newClient(t)
	connected.useServer(upstream.url)
	app := mixedApp(t, "e2e_other", "e2e_public")
	runApp(t, connected, app, "got 1.5.0 and 1.1.0")

	// The operator copies what the lock file pins into the server's data.
	data := t.TempDir()
	settings := map[string]string{"UPSTREAM_MODE": "proxy", "UPSTREAM_URL": upstream.url, "UPSTREAM_OFFLINE": "true"}
	out, code := pubpkg(t, serverEnv(data, settings), "mirror", "--lockfile", filepath.Join(app, "pubspec.lock"))
	if code != 0 {
		t.Fatalf("pubpkg mirror: exit %d\n%s", code, out)
	}
	wantOutput(t, "pubpkg mirror", out, "e2e_other 1.5.0", "e2e_public 1.1.0", "2 archives of 2 packages in the cache")

	// From here on there is no upstream.
	upstream.stop()
	s := startServerIn(t, data, settings)

	offline := newClient(t)
	offline.useServer(s.url)
	offline.addToken(s.url, s.token("read"))
	fresh := mixedApp(t, "e2e_other", "e2e_public")
	// The lock file travels with the application, as it does in a repository.
	lock, err := os.ReadFile(filepath.Join(app, "pubspec.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fresh, "pubspec.lock"), lock, 0o644); err != nil {
		t.Fatal(err)
	}
	runApp(t, offline, fresh, "got 1.5.0 and 1.1.0")

	// What was not copied does not exist as far as this server knows.
	status, body := fetch(t, "GET", s.url+"/api/packages/e2e_unlisted", s.token("read"))
	if status != http.StatusNotFound {
		t.Errorf("a package that was not copied: %d %s", status, body)
	}
	if logs := s.logs.String(); strings.Contains(logs, "upstream could not") || strings.Contains(logs, "from upstream") {
		t.Errorf("an offline server contacted upstream:\n%s", s.logs.String())
	}
}

// The same against the real pub.dev: a private package and "path" from one
// address.
func TestProxyPubDev(t *testing.T) {
	if os.Getenv("PUBPKG_E2E_OFFLINE") != "" {
		t.Skip("PUBPKG_E2E_OFFLINE is set; this test downloads a package from pub.dev")
	}
	// The default configuration: proxy, pub.dev.
	s := startServer(t, map[string]string{"UPSTREAM_MODE": "proxy"})
	dev := newClient(t)
	dev.useServer(s.url)
	dev.addToken(s.url, s.token("publish"))
	dev.mustPublish("e2e_mixed", "1.0.0", s.url)

	dir := filepath.Join(t.TempDir(), "app")
	writeFiles(t, dir, map[string]string{
		"pubspec.yaml": `name: e2e_app
publish_to: none
environment:
  sdk: ^3.0.0
dependencies:
  e2e_mixed: ^1.0.0
  path: ^1.9.0
`,
		"bin/main.dart": "import 'package:e2e_mixed/e2e_mixed.dart';\nimport 'package:path/path.dart' as p;\n\nvoid main() => print('got $packageVersion ${p.join('a', 'b')}');\n",
	})
	out, code := dev.dart(dir, "", "pub", "get")
	if code != 0 {
		t.Fatalf("dart pub get: exit %d\n%s", code, out)
	}
	out, code = dev.dart(dir, "", "run", "bin/main.dart")
	if code != 0 || !strings.Contains(out, "got 1.0.0 a") {
		t.Errorf("dart run: exit %d\n%s", code, out)
	}
	lock, _ := os.ReadFile(filepath.Join(dir, "pubspec.lock"))
	if strings.Contains(string(lock), "pub.dev") || !strings.Contains(string(lock), s.url) {
		t.Errorf("pubspec.lock should name this server only:\n%s", lock)
	}

	// "dart pub outdated" and friends read every version and the advisories.
	if out, code := dev.dart(dir, "", "pub", "outdated"); code != 0 {
		t.Errorf("dart pub outdated: exit %d\n%s", code, out)
	}

	// The lock file names both packages at this server's address. Copying
	// from it into another server takes the public one from pub.dev and,
	// told that e2e_* names are private, asks pub.dev nothing about the other.
	data := t.TempDir()
	out, code = pubpkg(t, serverEnv(data, map[string]string{"UPSTREAM_MODE": "proxy", "SERVER_PUBLIC_URL": s.url, "UPSTREAM_DENY": "e2e_*"}),
		"mirror", "--lockfile", filepath.Join(dir, "pubspec.lock"))
	if code != 0 || !strings.Contains(out, "path 1.") || !strings.Contains(out, "1 was not asked for because of upstream.allow and upstream.deny") {
		t.Errorf("pubpkg mirror from pub.dev: exit %d\n%s", code, out)
	}
}
