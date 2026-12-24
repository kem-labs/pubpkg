package pub_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/upstream"
	"github.com/kem-labs/pubpkg/internal/upstream/upstreamtest"
)

// proxied returns a server that serves packages from a stand-in upstream.
func proxied(t *testing.T, o options, configure func(*upstream.Proxy)) (*env, *upstreamtest.Server) {
	t.Helper()
	up := upstreamtest.New()
	t.Cleanup(up.Close)
	o.proxy = &upstream.Proxy{URL: up.URL, TTL: 10 * time.Minute}
	if configure != nil {
		configure(o.proxy)
	}
	return newEnv(t, o), up
}

func TestProxyServesUpstreamPackages(t *testing.T) {
	e, up := proxied(t, options{}, nil)
	up.Add("http", "1.0.0", "1.2.0")
	e.mustPublish("acme_core", "1.0.0")

	// The listing is upstream's, with archives that are downloaded from here.
	res := e.get("/api/packages/http", e.read)
	if res.status != 200 || res.header.Get("Content-Type") != "application/vnd.pub.v2+json" {
		t.Fatalf("listing: %d %s %s", res.status, res.header.Get("Content-Type"), res.raw)
	}
	versions := res.json["versions"].([]any)
	if res.json["name"] != "http" || len(versions) != 2 {
		t.Fatalf("listing: %s", res.raw)
	}
	for _, raw := range append(versions, res.json["latest"]) {
		v := raw.(map[string]any)
		version := v["version"].(string)
		if want := e.url + "/packages/http/versions/" + version + ".tar.gz"; v["archive_url"] != want {
			t.Errorf("archive_url of %s is %v, want %s", version, v["archive_url"], want)
		}
		if v["archive_sha256"] != up.SHA256("http", version) || v["published"] == "" || v["pubspec"].(map[string]any)["name"] != "http" {
			t.Errorf("version %s: %v", version, v)
		}
	}
	if res.json["latest"].(map[string]any)["version"] != "1.2.0" {
		t.Errorf("latest: %v", res.json["latest"])
	}
	if bytes.Contains(res.raw, []byte(up.URL)) {
		t.Errorf("the listing names the upstream address: %s", res.raw)
	}

	// It is cached: a second request, and a conditional one, do not ask again.
	etag := res.header.Get("ETag")
	if etag == "" {
		t.Error("the listing has no ETag")
	}
	if again := e.do("GET", "/api/packages/http", e.read, nil, map[string]string{"If-None-Match": etag}); again.status != http.StatusNotModified {
		t.Errorf("conditional listing: %d", again.status)
	}
	if n := up.Listings.Load(); n != 1 {
		t.Errorf("upstream served the listing %d times, want 1", n)
	}

	// One version.
	one := e.get("/api/packages/http/versions/1.0.0", e.read)
	if one.status != 200 || one.json["version"] != "1.0.0" || one.json["archive_url"] != e.url+"/packages/http/versions/1.0.0.tar.gz" {
		t.Errorf("one version: %d %s", one.status, one.raw)
	}
	if res := e.get("/api/packages/http/versions/9.9.9", e.read); res.status != 404 {
		t.Errorf("a version upstream lacks: %d", res.status)
	}

	// The archive: fetched once, then served from the cache.
	for i := range 2 {
		dl := e.get("/packages/http/versions/1.2.0.tar.gz", e.read)
		sum := sha256.Sum256(dl.raw)
		if dl.status != 200 || hex.EncodeToString(sum[:]) != up.SHA256("http", "1.2.0") {
			t.Fatalf("download %d: %d, %d bytes", i, dl.status, len(dl.raw))
		}
		if dl.header.Get("ETag") != `"`+up.SHA256("http", "1.2.0")+`"` || dl.header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("download %d headers: %v", i, dl.header)
		}
	}
	if n := up.Archives.Load(); n != 1 {
		t.Errorf("upstream served the archive %d times, want 1", n)
	}
	if res := e.do("GET", "/packages/http/versions/1.2.0.tar.gz", e.read, nil, map[string]string{"If-None-Match": `"` + up.SHA256("http", "1.2.0") + `"`}); res.status != http.StatusNotModified {
		t.Errorf("conditional download: %d", res.status)
	}
	if res := e.do("GET", "/packages/http/versions/1.2.0.tar.gz", e.read, nil, map[string]string{"Range": "bytes=0-1"}); res.status != http.StatusPartialContent || !bytes.Equal(res.raw, []byte{0x1f, 0x8b}) {
		t.Errorf("range download: %d %x", res.status, res.raw)
	}
	if res := e.get("/packages/http/versions/9.9.9.tar.gz", e.read); res.status != 404 {
		t.Errorf("an archive upstream lacks: %d", res.status)
	}

	// The older list endpoint, newest first.
	legacy := e.get("/packages/http.json", e.read)
	if got := legacy.json["versions"].([]any); legacy.status != 200 || len(got) != 2 || got[0] != "1.2.0" {
		t.Errorf("older list endpoint: %d %s", legacy.status, legacy.raw)
	}

	// Packages nobody has.
	missing := e.get("/api/packages/no_such_package", e.read)
	if missing.status != 404 || !strings.Contains(missing.errMessage(), "does not exist on this server or on "+up.URL) {
		t.Errorf("unknown package: %d %s", missing.status, missing.raw)
	}
	if res := e.get("/api/packages/Not-A-Name", e.read); res.status != 404 {
		t.Errorf("a name that cannot be a package: %d", res.status)
	}

	// The client's credentials stay here.
	if up.SawCredentials.Load() {
		t.Error("a token or cookie of the client was sent upstream")
	}
}

func TestProxyNeverMixesWithHostedPackages(t *testing.T) {
	e, up := proxied(t, options{}, nil)
	// The same name exists in both places, with different versions.
	up.Add("acme_core", "1.0.0", "7.0.0")
	e.mustPublish("acme_core", "1.0.0")
	before := up.Requests.Load()

	res := e.get("/api/packages/acme_core", e.read)
	if versions := res.json["versions"].([]any); res.status != 200 || len(versions) != 1 {
		t.Fatalf("hosted listing: %d %s", res.status, res.raw)
	}
	for _, path := range []string{
		"/api/packages/acme_core/versions/7.0.0",
		"/packages/acme_core/versions/7.0.0.tar.gz",
	} {
		if res := e.get(path, e.read); res.status != 404 {
			t.Errorf("GET %s: %d, want 404: a hosted package has only its own versions", path, res.status)
		}
	}
	adv := e.get("/api/packages/acme_core/advisories", e.read)
	if adv.status != 200 || len(adv.json["advisories"].([]any)) != 0 {
		t.Errorf("advisories of a hosted package: %d %s", adv.status, adv.raw)
	}
	if n := up.Requests.Load() - before; n != 0 {
		t.Errorf("upstream was asked %d times about a package hosted here", n)
	}
}

func TestProxyNeedsTheSameCredentials(t *testing.T) {
	e, up := proxied(t, options{}, nil)
	up.Add("http", "1.0.0")
	for _, path := range []string{
		"/api/packages/http", "/api/packages/http/versions/1.0.0",
		"/packages/http/versions/1.0.0.tar.gz", "/api/packages/http/advisories",
	} {
		if res := e.get(path, ""); res.status != 401 {
			t.Errorf("GET %s without a token: %d, want 401", path, res.status)
		}
		if res := e.get(path, "not-a-token"); res.status != 401 {
			t.Errorf("GET %s with a bad token: %d, want 401", path, res.status)
		}
	}
	if n := up.Requests.Load(); n != 0 {
		t.Errorf("upstream was asked %d times for requests that were refused", n)
	}

	// A token limited to some packages may still read public ones.
	limited := e.tokenFor(manage.TokenInput{User: "ci@example.com", Name: "ci", Scope: meta.ScopeRead, Packages: "acme_*"})
	if res := e.get("/api/packages/http", limited); res.status != 200 {
		t.Errorf("a token limited to acme_*: %d %s", res.status, res.raw)
	}
}

func TestProxyInRestrictedAndPublicModes(t *testing.T) {
	// Restricted: packages hosted here need a grant; upstream's are public
	// anyway, so any signed-in user gets them.
	e, up := proxied(t, options{readMode: access.ReadRestricted}, nil)
	up.Add("http", "1.0.0")
	e.mustPublish("acme_core", "1.0.0")
	if res := e.get("/api/packages/acme_core", e.read); res.status != 403 {
		t.Errorf("hosted package without a grant: %d", res.status)
	}
	if res := e.get("/api/packages/http", e.read); res.status != 200 {
		t.Errorf("upstream package: %d %s", res.status, res.raw)
	}
	if res := e.get("/api/packages/http", ""); res.status != 401 {
		t.Errorf("upstream package without a token: %d", res.status)
	}

	// Public: no token at all.
	e, up = proxied(t, options{readMode: access.ReadPublic}, nil)
	up.Add("http", "1.0.0")
	if res := e.get("/packages/http/versions/1.0.0.tar.gz", ""); res.status != 200 {
		t.Errorf("public server, no token: %d", res.status)
	}
}

func TestProxyWhenUpstreamIsAway(t *testing.T) {
	e, up := proxied(t, options{}, nil)
	up.Add("http", "1.0.0", "1.2.0")
	up.Add("path", "1.9.0")
	if res := e.get("/api/packages/http", e.read); res.status != 200 {
		t.Fatal(res.status)
	}
	if res := e.get("/packages/http/versions/1.0.0.tar.gz", e.read); res.status != 200 {
		t.Fatal(res.status)
	}

	up.SetDown(true)
	*e.now = e.now.Add(time.Hour) // the cached listing is old now

	// What was fetched before still works.
	if res := e.get("/api/packages/http", e.read); res.status != 200 || len(res.json["versions"].([]any)) != 2 {
		t.Errorf("cached listing: %d %s", res.status, res.raw)
	}
	if res := e.get("/packages/http/versions/1.0.0.tar.gz", e.read); res.status != 200 {
		t.Errorf("cached archive: %d", res.status)
	}
	// What was not is a failure the client retries, and says why.
	for _, path := range []string{"/api/packages/path", "/packages/http/versions/1.2.0.tar.gz"} {
		res := e.get(path, e.read)
		if res.status != http.StatusBadGateway || res.errCode() != "upstream_unavailable" || !strings.Contains(res.errMessage(), "could not be reached") {
			t.Errorf("GET %s: %d %s", path, res.status, res.raw)
		}
	}

	up.SetDown(false)
	*e.now = e.now.Add(time.Minute) // past the pause after a failure
	if res := e.get("/api/packages/path", e.read); res.status != 200 {
		t.Errorf("after upstream came back: %d %s", res.status, res.raw)
	}
}

func TestProxyOfflineAndFiltered(t *testing.T) {
	e, up := proxied(t, options{}, func(p *upstream.Proxy) { p.Deny = []string{"acme_*"}; p.Allow = []string{"http", "acme_*"} })
	up.Add("http", "1.0.0")
	up.Add("path", "1.9.0")
	up.Add("acme_secret", "1.0.0")
	if res := e.get("/api/packages/http", e.read); res.status != 200 {
		t.Errorf("allowed: %d", res.status)
	}
	for _, name := range []string{"path", "acme_secret"} {
		res := e.get("/api/packages/"+name, e.read)
		if res.status != 404 || !strings.Contains(res.errMessage(), "settings do not let it be fetched") {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
	}
	if n := up.Listings.Load(); n != 1 {
		t.Errorf("upstream served %d listings, want 1: filtered names are not asked for", n)
	}

	e, up = proxied(t, options{}, func(p *upstream.Proxy) { p.Offline = true })
	up.Add("http", "1.0.0")
	if res := e.get("/api/packages/http", e.read); res.status != 404 {
		t.Errorf("offline, not cached: %d %s", res.status, res.raw)
	}
	if n := up.Requests.Load(); n != 0 {
		t.Errorf("an offline server asked upstream %d times", n)
	}
}

func TestProxyAdvisories(t *testing.T) {
	e, up := proxied(t, options{}, nil)
	up.Add("http", "1.0.0")
	up.SetAdvisories("http", `{"advisories":[{"id":"GHSA-xxxx","summary":"bad","affected":[]}],"advisoriesUpdated":"2026-03-01T00:00:00.000Z"}`)
	res := e.get("/api/packages/http/advisories", e.read)
	if res.status != 200 || res.header.Get("Content-Type") != "application/vnd.pub.v2+json" || len(res.json["advisories"].([]any)) != 1 {
		t.Errorf("advisories: %d %s", res.status, res.raw)
	}
	if res := e.get("/api/packages/nothing_here/advisories", e.read); res.status != 404 {
		t.Errorf("advisories of an unknown package: %d", res.status)
	}

	// Without a proxy the endpoint exists for hosted packages only.
	plain := newEnv(t, options{})
	plain.mustPublish("foo", "1.0.0")
	if res := plain.get("/api/packages/foo/advisories", plain.read); res.status != 200 || len(res.json["advisories"].([]any)) != 0 {
		t.Errorf("hosted, no proxy: %d %s", res.status, res.raw)
	}
	if res := plain.get("/api/packages/http/advisories", plain.read); res.status != 404 {
		t.Errorf("unknown, no proxy: %d", res.status)
	}
}
