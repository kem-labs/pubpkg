package pub_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

func docsArchive(files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestDocumentation(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("foo", "1.0.0")
	e.mustPublish("foo", "1.1.0+build.2")
	const upload = "/api/packages/foo/versions/1.0.0/documentation"
	site := docsArchive(map[string]string{
		"index.html":                 "<h1>foo</h1><script src=static-assets/docs.dart.js></script>",
		"foo/Foo-class.html":         "<h1>Foo</h1>",
		"static-assets/docs.dart.js": "console.log('docs')",
		"static-assets/styles.css":   "body{}",
		"index.json":                 "{}",
		"notes.exe":                  "MZ",
	})
	put := func(target, token string, data []byte) response {
		return e.do("PUT", target, token, bytes.NewReader(data), nil)
	}

	// Who may upload: only those who may publish the package.
	if res := put(upload, "", site); res.status != 401 {
		t.Errorf("upload without a token: %d", res.status)
	}
	if res := put(upload, e.read, site); res.status != 403 {
		t.Errorf("upload with a read token: %d", res.status)
	}
	stranger := e.token(meta.ScopePublish, "stranger@example.com")
	if res := put(upload, stranger, site); res.status != 403 {
		t.Errorf("upload by someone who may not publish foo: %d %s", res.status, res.raw)
	}
	if res := put("/api/packages/foo/versions/9.9.9/documentation", e.publish, site); res.status != 404 {
		t.Errorf("upload for a version that does not exist: %d", res.status)
	}
	if res := e.get("/documentation/foo/1.0.0/", e.read); res.status != 404 {
		t.Errorf("documentation before any upload: %d", res.status)
	}

	// Refused archives say why.
	if res := put(upload, e.publish, []byte("not an archive")); res.status != 400 || !strings.Contains(string(res.raw), "gzipped tar") {
		t.Errorf("uploading junk: %d %s", res.status, res.raw)
	}
	if res := put(upload, e.publish, docsArchive(map[string]string{"../../x": "x", "index.html": "x"})); res.status != 400 {
		t.Errorf("uploading a path that leaves the root: %d", res.status)
	}
	if res := put(upload, e.publish, docsArchive(map[string]string{"index.html": randomText(3 << 20)})); res.status != 413 {
		t.Errorf("uploading more than the limit: %d", res.status)
	}

	res := put(upload, e.publish, site)
	if res.status != 200 || res.json["files"] != float64(6) || !strings.HasSuffix(res.json["url"].(string), "/documentation/foo/1.0.0/") {
		t.Fatalf("upload: %d %s", res.status, res.raw)
	}

	// Serving.
	res = e.get("/documentation/foo/1.0.0/", e.read)
	if res.status != 200 || !strings.HasPrefix(string(res.raw), "<h1>foo</h1>") || res.header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("the index: %d %s %s", res.status, res.header.Get("Content-Type"), res.raw)
	}
	csp := res.header.Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'none'", "connect-src " + e.url + "/documentation/foo/;", "script-src " + e.url + "/documentation/foo/ ",
		"form-action 'none'", "frame-ancestors 'none'", "base-uri 'none'", "sandbox allow-scripts allow-same-origin",
		"worker-src 'none'",
	} {
		if !strings.Contains(csp+";", want) {
			t.Errorf("the policy lacks %q:\n%s", want, csp)
		}
	}
	// A page may not install a service worker: it would answer later
	// requests with pages free of this policy, as the signed-in reader.
	for _, header := range []map[string]string{{"Service-Worker": "script"}, {"Sec-Fetch-Dest": "serviceworker"}} {
		if res := e.do("GET", "/documentation/foo/1.0.0/", e.read, nil, header); res.status != 403 || res.header.Get("Service-Worker-Allowed") != "" {
			t.Errorf("a fetch for a service worker with %v: %d", header, res.status)
		}
	}
	// Without the right to publish, whether a version exists is not told.
	for _, version := range []string{"1.0.0", "9.9.9"} {
		if res := e.do("DELETE", "/api/packages/foo/versions/"+version+"/documentation", e.read, nil, nil); res.status != 403 {
			t.Errorf("deleting documentation of %s with a read token: %d", version, res.status)
		}
	}
	for _, forbidden := range []string{"allow-popups", "allow-forms", "allow-top-navigation", "'self'", "*"} {
		if strings.Contains(csp, forbidden) {
			t.Errorf("the policy contains %q:\n%s", forbidden, csp)
		}
	}
	if res.header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("no nosniff header")
	}
	for path, ctype := range map[string]string{
		"foo/Foo-class.html": "text/html; charset=utf-8", "static-assets/docs.dart.js": "text/javascript; charset=utf-8",
		"static-assets/styles.css": "text/css; charset=utf-8", "index.json": "application/json",
	} {
		res := e.get("/documentation/foo/1.0.0/"+path, e.read)
		if res.status != 200 || res.header.Get("Content-Type") != ctype || res.header.Get("Content-Security-Policy") == "" {
			t.Errorf("%s: %d %q", path, res.status, res.header.Get("Content-Type"))
		}
	}
	// A file of an unknown kind is a download, not something to run.
	if res := e.get("/documentation/foo/1.0.0/notes.exe", e.read); res.header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(res.header.Get("Content-Disposition"), "attachment") {
		t.Errorf("an unknown kind of file: %q %q", res.header.Get("Content-Type"), res.header.Get("Content-Disposition"))
	}
	if res := e.get("/documentation/foo/1.0.0", e.read); res.status != 301 || !strings.HasSuffix(res.header.Get("Location"), "/documentation/foo/1.0.0/") {
		t.Errorf("without the trailing slash: %d %q", res.status, res.header.Get("Location"))
	}
	for _, path := range []string{"missing.html", "..%2f..%2fpubpkg.db", "foo/", "%2e%2e/1.1.0/index.html"} {
		if res := e.get("/documentation/foo/1.0.0/"+path, e.read); res.status != 404 {
			t.Errorf("%s: %d", path, res.status)
		}
	}
	// "latest" is the latest version, which has none yet.
	if res := e.get("/documentation/foo/latest/", e.read); res.status != 404 {
		t.Errorf("latest before it has documentation: %d", res.status)
	}
	if res := put("/api/packages/foo/versions/1.1.0+build.2/documentation", e.publish, docsArchive(map[string]string{"index.html": "newer"})); res.status != 200 {
		t.Fatalf("upload for a version with build metadata: %d %s", res.status, res.raw)
	}
	if res := e.get("/documentation/foo/latest/", e.read); res.status != 200 || string(res.raw) != "newer" {
		t.Errorf("latest: %d %s", res.status, res.raw)
	}

	// Reading follows the package's access rules. A person without a
	// session is sent to sign in; a client with a bad token is told so.
	if res := e.get("/documentation/foo/1.0.0/", ""); res.status != 302 || !strings.Contains(res.header.Get("Location"), "/login?next=") {
		t.Errorf("without credentials: %d %q", res.status, res.header.Get("Location"))
	}
	if res := e.get("/documentation/foo/1.0.0/", "pubpkg_"+strings.Repeat("0", 64)); res.status != 401 {
		t.Errorf("with a bad token: %d", res.status)
	}
	limited := e.tokenFor(manage.TokenInput{Name: "limited", User: "reader@example.com", Scope: meta.ScopeRead, Packages: "bar"})
	if res := e.get("/documentation/foo/1.0.0/", limited); res.status != 403 {
		t.Errorf("with a token limited to another package: %d", res.status)
	}

	// Deleting the documentation, and deleting a version takes its
	// documentation with it.
	if res := e.do("DELETE", upload, e.read, nil, nil); res.status != 403 {
		t.Errorf("deleting with a read token: %d", res.status)
	}
	if res := e.do("DELETE", upload, e.publish, nil, nil); res.status != 204 {
		t.Errorf("deleting: %d %s", res.status, res.raw)
	}
	if res := e.get("/documentation/foo/1.0.0/", e.read); res.status != 404 {
		t.Errorf("after deleting: %d", res.status)
	}
	if res := e.do("DELETE", upload, e.publish, nil, nil); res.status != 404 {
		t.Errorf("deleting twice: %d", res.status)
	}
	admin := e.user("root@example.com")
	admin.Role = meta.RoleAdmin
	if _, err := e.manage.DeleteVersion(t.Context(), &access.Actor{User: admin, Session: true}, "foo", "1.1.0+build.2"); err != nil {
		t.Fatal(err)
	}
	left := 0
	filepath.WalkDir(filepath.Join(e.blobDir, "docs"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			left++
		}
		return nil
	})
	if left != 0 {
		t.Errorf("%d documentation files left in storage after their version was deleted", left)
	}
}

// randomText is n bytes that do not compress.
func randomText(n int) string {
	raw := make([]byte, n/2)
	rand.Read(raw)
	return hex.EncodeToString(raw)
}

func TestDocumentationPublicRead(t *testing.T) {
	e := newEnv(t, options{readMode: access.ReadPublic})
	e.mustPublish("foo", "1.0.0")
	if res := e.do("PUT", "/api/packages/foo/versions/1.0.0/documentation", e.publish, bytes.NewReader(docsArchive(map[string]string{"index.html": "open"})), nil); res.status != 200 {
		t.Fatalf("upload: %d %s", res.status, res.raw)
	}
	if res := e.get("/documentation/foo/1.0.0/", ""); res.status != 200 || string(res.raw) != "open" {
		t.Errorf("on a public server, without credentials: %d", res.status)
	}
}
