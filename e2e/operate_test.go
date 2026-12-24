//go:build e2e

package e2e

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// Retracting, discontinuing and deleting, as the dart client sees them.
func TestRetractDiscontinueDelete(t *testing.T) {
	s := startServer(t, nil)
	dev := newClient(t)
	dev.addToken(s.url, s.token("publish"))
	for _, v := range []string{"1.0.0", "1.1.0"} {
		dev.mustPublish("e2e_life", v, s.url)
	}
	fresh := func() *client {
		c := newClient(t)
		c.addToken(s.url, s.token("read"))
		return c
	}

	// Someone who already depends on the version that will be retracted.
	pinned := fresh()
	pinnedApp := pinned.writeApp("e2e_life", "^1.0.0", s.url)
	if got := pinned.resolved(pinnedApp); got != "1.1.0" {
		t.Fatalf("before retracting, installed %s", got)
	}

	s.cli("", "package", "retract", "e2e_life", "1.1.0")
	// A new resolution avoids the retracted version.
	c := fresh()
	if got := c.resolved(c.writeApp("e2e_life", "^1.0.0", s.url)); got != "1.0.0" {
		t.Errorf("after retracting 1.1.0, a new resolution installed %s, want 1.0.0", got)
	}
	// Whoever has it locked keeps it, and is told. This is another machine
	// with the same lock file: the first one remembers the version listing
	// for a while, so it would hear of the retraction later.
	lock, err := os.ReadFile(filepath.Join(pinnedApp, "pubspec.lock"))
	if err != nil {
		t.Fatal(err)
	}
	other := fresh()
	otherApp := other.writeApp("e2e_life", "^1.0.0", s.url)
	writeFiles(t, otherApp, map[string]string{"pubspec.lock": string(lock)})
	out, code := other.dart(otherApp, "", "pub", "get")
	if code != 0 {
		t.Fatalf("dart pub get with a retracted version locked: exit %d\n%s", code, out)
	}
	wantOutput(t, "pub get with a retracted version locked", out, "retracted")
	if got := other.resolved(otherApp); got != "1.1.0" {
		t.Errorf("the locked, retracted version changed to %s", got)
	}

	s.cli("", "package", "retract", "--undo", "e2e_life", "1.1.0")
	c = fresh()
	if got := c.resolved(c.writeApp("e2e_life", "^1.0.0", s.url)); got != "1.1.0" {
		t.Errorf("after restoring 1.1.0, installed %s", got)
	}

	s.cli("", "package", "discontinue", "--replaced-by", "e2e_next", "e2e_life")
	c = fresh()
	out, code = c.dart(c.writeApp("e2e_life", "^1.0.0", s.url), "", "pub", "get")
	if code != 0 {
		t.Fatalf("dart pub get of a discontinued package: exit %d\n%s", code, out)
	}
	wantOutput(t, "pub get of a discontinued package", out, "discontinued", "e2e_next")

	// A deleted version is gone for new machines, and its number is spent.
	s.cli("", "package", "delete", "--yes", "e2e_life", "1.1.0")
	c = fresh()
	if got := c.resolved(c.writeApp("e2e_life", "^1.0.0", s.url)); got != "1.0.0" {
		t.Errorf("after deleting 1.1.0, installed %s, want 1.0.0", got)
	}
	out, code = dev.publish(dev.writePackage("e2e_life", "1.1.0", s.url, nil))
	if code == 0 {
		t.Fatalf("a deleted version was published again:\n%s", out)
	}
	wantOutput(t, "publishing a deleted version again", out, "deleted", "increase")

	s.cli("", "package", "delete", "--yes", "e2e_life")
	c = fresh()
	out, code = c.dart(c.writeApp("e2e_life", "any", s.url), "", "pub", "get")
	if code == 0 {
		t.Fatalf("a deleted package was installed:\n%s", out)
	}
	// The name is free again.
	dev.mustPublish("e2e_life", "3.0.0", s.url)
}

// s3Requests records what reached the stand-in for S3.
type s3Requests struct {
	mu      sync.Mutex
	signed  int  // downloads through a signed URL
	withKey int  // requests signed with the server's own key
	leaked  bool // whether a pubpkg token ever arrived
}

func startS3(t *testing.T) (endpoint string, seen *s3Requests) {
	t.Helper()
	backend := s3mem.New()
	if err := backend.CreateBucket("packages"); err != nil {
		t.Fatal(err)
	}
	fake := gofakes3.New(backend).Server()
	seen = &s3Requests{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.mu.Lock()
		auth := r.Header.Get("Authorization")
		switch {
		case strings.Contains(auth, "pubpkg_") || strings.HasPrefix(auth, "Bearer"):
			seen.leaked = true
		case r.URL.Query().Get("X-Amz-Signature") != "":
			if r.Method == http.MethodGet {
				seen.signed++
			}
		case strings.HasPrefix(auth, "AWS4-HMAC-SHA256"):
			seen.withKey++
		}
		seen.mu.Unlock()
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, seen
}

// Archives kept in S3-compatible storage, served through the server and
// straight from storage with signed URLs.
func TestS3Storage(t *testing.T) {
	for name, signedURLs := range map[string]string{"through the server": "false", "signed URLs": "true"} {
		t.Run(name, func(t *testing.T) {
			endpoint, seen := startS3(t)
			s := startServer(t, map[string]string{
				"STORAGE_DRIVER":               "s3",
				"STORAGE_S3_ENDPOINT":          endpoint,
				"STORAGE_S3_BUCKET":            "packages",
				"STORAGE_S3_PREFIX":            "pubpkg",
				"STORAGE_S3_ACCESS_KEY_ID":     "e2e-key",
				"STORAGE_S3_SECRET_ACCESS_KEY": "e2e-secret",
				"STORAGE_S3_PATH_STYLE":        "true",
				"STORAGE_S3_SIGNED_URLS":       signedURLs,
			})
			dev := newClient(t)
			dev.addToken(s.url, s.token("publish"))
			dev.mustPublish("e2e_s3", "1.0.0", s.url)
			dev.mustPublish("e2e_s3", "1.2.0", s.url)

			c := newClient(t)
			c.addToken(s.url, s.token("read"))
			if got := c.resolved(c.writeApp("e2e_s3", "^1.0.0", s.url)); got != "1.2.0" {
				t.Errorf("installed %s from S3 storage, want 1.2.0", got)
			}

			seen.mu.Lock()
			leaked, withKey, signed := seen.leaked, seen.withKey, seen.signed
			seen.mu.Unlock()
			if leaked {
				t.Error("the client's pubpkg token was sent to the storage service")
			}
			if withKey == 0 {
				t.Error("the server never wrote to the storage service")
			}
			if signedURLs == "true" && signed == 0 {
				t.Error("with signed URLs on, the client did not download from storage")
			}
			if signedURLs == "false" && signed != 0 {
				t.Error("with signed URLs off, the client was sent to storage")
			}

			// The data can be copied out of the bucket and deleted from it.
			if out := s.cli("", "package", "delete", "--yes", "e2e_s3", "1.0.0"); out != "" {
				t.Logf("delete: %s", out)
			}
			if code, body := fetch(t, "GET", s.url+"/readyz", ""); code != 200 || !strings.Contains(body, `"storage":"ok"`) {
				t.Errorf("readyz with S3 storage: %d %s", code, body)
			}
		})
	}
}

// Two pubpkg processes on one PostgreSQL database and one bucket, as behind
// a load balancer. Needs real services, so it runs only when told where
// they are; the database must be empty.
func TestTwoProcessesOnPostgresAndS3(t *testing.T) {
	dsn, endpoint := os.Getenv("PUBPKG_E2E_POSTGRES_URL"), os.Getenv("PUBPKG_TEST_S3_ENDPOINT")
	if dsn == "" || endpoint == "" {
		t.Skip("PUBPKG_E2E_POSTGRES_URL and PUBPKG_TEST_S3_* are not set")
	}
	settings := map[string]string{
		"DATABASE_DRIVER":              "postgres",
		"DATABASE_URL":                 dsn,
		"STORAGE_DRIVER":               "s3",
		"STORAGE_S3_ENDPOINT":          endpoint,
		"STORAGE_S3_BUCKET":            os.Getenv("PUBPKG_TEST_S3_BUCKET"),
		"STORAGE_S3_REGION":            os.Getenv("PUBPKG_TEST_S3_REGION"),
		"STORAGE_S3_PREFIX":            "e2e-" + filepath.Base(t.TempDir()),
		"STORAGE_S3_ACCESS_KEY_ID":     os.Getenv("PUBPKG_TEST_S3_ACCESS_KEY_ID"),
		"STORAGE_S3_SECRET_ACCESS_KEY": os.Getenv("PUBPKG_TEST_S3_SECRET_ACCESS_KEY"),
		"STORAGE_S3_PATH_STYLE":        "true",
		"STORAGE_S3_SIGNED_URLS":       "true",
		// So that the listing page can be read without signing in.
		"AUTH_READ": "public",
	}
	one := startServer(t, settings)
	two := startServer(t, settings)

	// Published through one process, with a token made on its machine.
	dev := newClient(t)
	dev.addToken(one.url, one.token("publish"))
	for _, v := range []string{"1.0.0", "1.1.0"} {
		dev.mustPublish("e2e_shared", v, one.url)
	}

	// Installed through the other, which signs a URL to the real bucket.
	read := one.token("read")
	c := newClient(t)
	c.addToken(two.url, read)
	if got := c.resolved(c.writeApp("e2e_shared", "^1.0.0", two.url)); got != "1.1.0" {
		t.Errorf("installed %s through the second process, want 1.1.0", got)
	}

	// A change made at one is seen at the other, and search works.
	one.cli("", "package", "retract", "e2e_shared", "1.1.0")
	c = newClient(t)
	c.addToken(two.url, read)
	if got := c.resolved(c.writeApp("e2e_shared", "^1.0.0", two.url)); got != "1.0.0" {
		t.Errorf("after retracting at one process, the other served %s, want 1.0.0", got)
	}
	if code, body := fetch(t, "GET", two.url+"/packages?q=shared", ""); code != 200 || !strings.Contains(body, "/packages/e2e_shared") {
		t.Errorf("searching on PostgreSQL does not find the package: %d", code)
	}
	if code, body := fetch(t, "GET", two.url+"/packages?q=nosuchword", ""); code != 200 || strings.Contains(body, "/packages/e2e_shared") {
		t.Errorf("searching on PostgreSQL for another word finds the package: %d", code)
	}
	for _, s := range []*server{one, two} {
		if code, body := fetch(t, "GET", s.url+"/readyz", ""); code != 200 {
			t.Errorf("readyz: %d %s", code, body)
		}
	}

	// A backup of the bucket's archives, and cleaning up after the test.
	out, code := pubpkg(t, one.env, "backup", "--storage-only", filepath.Join(t.TempDir(), "archives.tar"))
	if code != 0 || !strings.Contains(out, "2 archive(s)") {
		t.Errorf("backup --storage-only from the bucket: %d %s", code, out)
	}
	one.cli("", "package", "delete", "--yes", "e2e_shared")
}
