package upstream_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	blobfs "github.com/kem-labs/pubpkg/internal/store/blob/fs"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
	"github.com/kem-labs/pubpkg/internal/upstream"
)

// fake is an upstream repository.
type fake struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	archives   map[string][]byte            // "name version" → archive
	override   map[string]map[string]string // "name version" → listing fields to replace
	extra      map[string]string            // name → raw listing to serve as is
	advisories map[string]string
	down       bool
	slow       chan struct{} // if set, requests wait for it

	hits, listings, downloads, advisoryHits, conditional atomic.Int64
	sawAuthorization                                     atomic.Bool
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, archives: map[string][]byte{}, override: map[string]map[string]string{}, extra: map[string]string{}, advisories: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) add(name string, versions ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, v := range versions {
		f.archives[name+" "+v] = archivetest.Package(name, v)
	}
}

func (f *fake) set(name, version, field, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := name + " " + version
	if f.override[key] == nil {
		f.override[key] = map[string]string{}
	}
	f.override[key][field] = value
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (f *fake) listing(name string) (string, bool) {
	if raw, ok := f.extra[name]; ok {
		return raw, true
	}
	var versions []map[string]any
	for key, data := range f.archives {
		pkg, version, _ := strings.Cut(key, " ")
		if pkg != name {
			continue
		}
		v := map[string]any{
			"version": version, "archive_url": f.srv.URL + "/api/archives/" + name + "-" + version + ".tar.gz",
			"archive_sha256": sum(data), "published": "2026-01-02T03:04:05.000000Z",
			"pubspec": map[string]any{"name": name, "version": version},
		}
		for field, value := range f.override[key] {
			if value == "" {
				delete(v, field)
			} else {
				v[field] = value
			}
		}
		versions = append(versions, v)
	}
	if len(versions) == 0 {
		return "", false
	}
	// In version order, which for these tests is the order of the text.
	for i := range versions {
		for j := i + 1; j < len(versions); j++ {
			if versions[j]["version"].(string) < versions[i]["version"].(string) {
				versions[i], versions[j] = versions[j], versions[i]
			}
		}
	}
	doc := map[string]any{"name": name, "latest": versions[len(versions)-1], "versions": versions}
	if _, ok := f.advisories[name]; ok {
		doc["advisoriesUpdated"] = "2026-03-01T00:00:00.000Z"
	}
	raw, _ := json.Marshal(doc)
	return string(raw), true
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		f.sawAuthorization.Store(true)
	}
	f.mu.Lock()
	down, slow := f.down, f.slow
	f.mu.Unlock()
	if slow != nil {
		<-slow
	}
	f.hits.Add(1)
	if down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/packages/") && strings.HasSuffix(path, "/advisories"):
		f.advisoryHits.Add(1)
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/api/packages/"), "/advisories")
		if body, ok := f.advisories[name]; ok {
			io.WriteString(w, body)
			return
		}
		http.NotFound(w, r)
	case strings.HasPrefix(path, "/api/packages/"):
		f.listings.Add(1)
		body, ok := f.listing(strings.TrimPrefix(path, "/api/packages/"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		etag := `W/"` + sum([]byte(body))[:16] + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			f.conditional.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		io.WriteString(w, body)
	case strings.HasPrefix(path, "/api/archives/"):
		f.downloads.Add(1)
		file := strings.TrimSuffix(strings.TrimPrefix(path, "/api/archives/"), ".tar.gz")
		// Package names have no hyphen, so the first one ends the name.
		name, version, _ := strings.Cut(file, "-")
		data, ok := f.archives[name+" "+version]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
	case path == "/redirect-away":
		http.Redirect(w, r, "http://203.0.113.9/elsewhere.tar.gz", http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

type env struct {
	t     *testing.T
	fake  *fake
	proxy *upstream.Proxy
	store meta.Store
	blobs blob.Store
	now   time.Time
	logs  *bytes.Buffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, fake: newFake(t), now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), logs: &bytes.Buffer{}}
	store, err := sqlstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	blobs, err := blobfs.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	e.store, e.blobs = store, blobs
	e.proxy = &upstream.Proxy{
		URL: e.fake.srv.URL, Meta: store, Blobs: blobs, Now: func() time.Time { return e.now },
		Logger: slog.New(slog.NewTextHandler(&lockedWriter{w: e.logs}, nil)), UserAgent: "pubpkg-test",
	}
	return e
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (e *env) versions(name string) ([]string, error) {
	l, err := e.proxy.Listing(e.t.Context(), name)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, v := range l.Versions {
		out = append(out, v.Version)
	}
	return out, nil
}

func (e *env) archive(name, version string) ([]byte, upstream.Archive, error) {
	rc, a, err := e.proxy.OpenArchive(e.t.Context(), name, version)
	if err != nil {
		return nil, a, err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	return data, a, err
}

func TestListingIsCachedAndRevalidated(t *testing.T) {
	e := newEnv(t)
	e.fake.add("http", "1.0.0", "1.1.0")

	for range 3 {
		if got, err := e.versions("http"); err != nil || fmt.Sprint(got) != "[1.0.0 1.1.0]" {
			t.Fatalf("versions: %v, %v", got, err)
		}
	}
	if n := e.fake.listings.Load(); n != 1 {
		t.Errorf("upstream was asked %d times within the TTL, want 1", n)
	}
	l, _ := e.proxy.Listing(t.Context(), "http")
	if l.Latest.Version != "1.1.0" || l.Stale || !l.CheckedAt.Equal(e.now) || len(l.Latest.ArchiveSHA256) != 64 || !json.Valid(l.Latest.Pubspec) {
		t.Errorf("the listing: %+v", l)
	}

	// After the TTL upstream is asked whether it changed, and says no.
	e.now = e.now.Add(11 * time.Minute)
	if _, err := e.versions("http"); err != nil {
		t.Fatal(err)
	}
	if e.fake.listings.Load() != 2 || e.fake.conditional.Load() != 1 {
		t.Errorf("after the TTL: %d requests, %d answered 304", e.fake.listings.Load(), e.fake.conditional.Load())
	}
	if l, _ := e.proxy.Listing(t.Context(), "http"); !l.CheckedAt.Equal(e.now) || l.Stale {
		t.Errorf("after a 304 the listing was checked at %v", l.CheckedAt)
	}

	// A new version upstream shows up after the TTL, not before.
	e.fake.add("http", "1.2.0")
	if got, _ := e.versions("http"); len(got) != 2 {
		t.Errorf("a new version showed up within the TTL: %v", got)
	}
	e.now = e.now.Add(11 * time.Minute)
	if got, _ := e.versions("http"); fmt.Sprint(got) != "[1.0.0 1.1.0 1.2.0]" {
		t.Errorf("after the TTL: %v", got)
	}
	// Refresh does not wait for the TTL.
	e.fake.add("http", "1.3.0")
	if l, err := e.proxy.Refresh(t.Context(), "http"); err != nil || l.Latest.Version != "1.3.0" {
		t.Errorf("Refresh: %+v, %v", l, err)
	}
	if e.fake.sawAuthorization.Load() {
		t.Error("credentials were sent upstream")
	}
}

func TestPackagesUpstreamDoesNotHave(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if _, err := e.versions("nope"); !errors.Is(err, upstream.ErrNotFound) {
			t.Fatalf("a missing package: %v", err)
		}
	}
	if n := e.fake.listings.Load(); n != 1 {
		t.Errorf("upstream was asked %d times about a missing package, want 1", n)
	}
	// "Not there" is believed for a minute, however long the TTL is.
	e.fake.add("nope", "1.0.0")
	e.now = e.now.Add(61 * time.Second)
	if got, err := e.versions("nope"); err != nil || len(got) != 1 {
		t.Errorf("a package that appeared: %v, %v", got, err)
	}
	// Names that cannot be packages are not asked about at all.
	before := e.fake.listings.Load()
	for _, name := range []string{"", "a-b", "../x", "a/b", "a b", strings.Repeat("a", 65), "1abc", "é"} {
		if _, err := e.versions(name); !errors.Is(err, upstream.ErrNotFound) {
			t.Errorf("name %q: %v", name, err)
		}
		if _, _, err := e.archive(name, "1.0.0"); !errors.Is(err, upstream.ErrNotFound) {
			t.Errorf("archive of %q: %v", name, err)
		}
	}
	if e.fake.listings.Load() != before {
		t.Error("upstream was asked about names that cannot be packages")
	}
}

func TestUpstreamAway(t *testing.T) {
	e := newEnv(t)
	e.fake.add("http", "1.0.0")
	e.fake.add("retry", "3.0.0")
	if _, err := e.versions("http"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.archive("http", "1.0.0"); err != nil {
		t.Fatal(err)
	}

	e.fake.mu.Lock()
	e.fake.down = true
	e.fake.mu.Unlock()
	e.now = e.now.Add(time.Hour)
	before := e.fake.hits.Load()

	// What is cached keeps being served, marked as old.
	l, err := e.proxy.Listing(t.Context(), "http")
	if err != nil || !l.Stale || len(l.Versions) != 1 {
		t.Fatalf("a cached listing while upstream is away: %+v, %v", l, err)
	}
	if data, _, err := e.archive("http", "1.0.0"); err != nil || len(data) == 0 {
		t.Errorf("a cached archive while upstream is away: %v", err)
	}
	// What is not cached cannot be had.
	if _, err := e.versions("retry"); !errors.Is(err, upstream.ErrUnavailable) {
		t.Errorf("an uncached listing while upstream is away: %v", err)
	}
	if _, _, err := e.archive("retry", "3.0.0"); !errors.Is(err, upstream.ErrUnavailable) {
		t.Errorf("an uncached archive while upstream is away: %v", err)
	}
	if !strings.Contains(e.logs.String(), "serving the cached listing") {
		t.Error("serving an old listing was not logged")
	}
	// An outage costs one failed request, not one per request.
	for range 10 {
		e.proxy.Listing(t.Context(), "http")
		e.versions("retry")
	}
	if n := e.fake.hits.Load() - before; n != 1 {
		t.Errorf("upstream was tried %d times during the outage, want 1", n)
	}

	// It is tried again after half a minute, and found back.
	e.fake.mu.Lock()
	e.fake.down = false
	e.fake.mu.Unlock()
	e.now = e.now.Add(31 * time.Second)
	if got, err := e.versions("retry"); err != nil || len(got) != 1 {
		t.Errorf("after upstream came back: %v, %v", got, err)
	}
	if l, _ := e.proxy.Listing(t.Context(), "http"); l.Stale {
		t.Error("the listing is still marked old after upstream came back")
	}
}

func TestOffline(t *testing.T) {
	e := newEnv(t)
	e.fake.add("http", "1.0.0", "1.1.0")
	e.fake.advisories["http"] = `{"advisories":[{"id":"GHSA-1"}],"advisoriesUpdated":"2026-03-01T00:00:00.000Z"}`
	var copied []string
	err := e.proxy.Mirror(t.Context(), upstream.Want{Name: "http"}, func(c upstream.Copied) {
		copied = append(copied, fmt.Sprint(c.Version, " ", c.Err))
	})
	if err != nil || fmt.Sprint(copied) != "[1.1.0 <nil>]" {
		t.Fatalf("Mirror: %v, %v", copied, err)
	}

	e.proxy.Offline = true
	e.now = e.now.Add(1000 * time.Hour)
	before := e.fake.listings.Load() + e.fake.downloads.Load() + e.fake.advisoryHits.Load()
	if got, err := e.versions("http"); err != nil || len(got) != 2 {
		t.Errorf("a mirrored listing: %v, %v", got, err)
	}
	if _, _, err := e.archive("http", "1.1.0"); err != nil {
		t.Errorf("a mirrored archive: %v", err)
	}
	if _, _, err := e.archive("http", "1.0.0"); !errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("an archive that was not mirrored: %v", err)
	}
	if _, err := e.versions("retry"); !errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("a package that was not mirrored: %v", err)
	}
	if body, err := e.proxy.Advisories(t.Context(), "http"); err != nil || !strings.Contains(string(body), "GHSA-1") {
		t.Errorf("mirrored advisories: %s, %v", body, err)
	}
	if _, err := e.proxy.Refresh(t.Context(), "http"); !errors.Is(err, upstream.ErrUnavailable) {
		t.Errorf("Refresh while offline: %v", err)
	}
	if n := e.fake.listings.Load() + e.fake.downloads.Load() + e.fake.advisoryHits.Load(); n != before {
		t.Errorf("upstream was contacted %d times while offline", n-before)
	}
}

func TestAllowAndDeny(t *testing.T) {
	e := newEnv(t)
	e.fake.add("http", "1.0.0")
	e.fake.add("acme_internal", "1.0.0")
	e.fake.add("flutter_lints", "1.0.0")
	e.proxy.Deny = []string{"acme_*"}
	if _, err := e.versions("acme_internal"); !errors.Is(err, upstream.ErrBlocked) {
		t.Errorf("a denied package: %v", err)
	}
	if _, _, err := e.archive("acme_internal", "1.0.0"); !errors.Is(err, upstream.ErrBlocked) {
		t.Errorf("the archive of a denied package: %v", err)
	}
	if _, err := e.versions("http"); err != nil {
		t.Errorf("a package that is not denied: %v", err)
	}
	e.proxy.Allow = []string{"http", "flutter_*", "acme_*"}
	for name, want := range map[string]bool{"http": true, "flutter_lints": true, "retry": false, "acme_internal": false} {
		if got := e.proxy.Allowed(name); got != want {
			t.Errorf("Allowed(%q) = %v, want %v", name, got, want)
		}
	}
	if e.fake.listings.Load() != 1 {
		t.Errorf("upstream was asked about packages that are not allowed (%d requests)", e.fake.listings.Load())
	}
}

func TestArchives(t *testing.T) {
	e := newEnv(t)
	e.fake.add("http", "1.0.0", "1.0.0+1", "2.0.0-dev.1")
	want := archivetest.Package("http", "1.0.0")

	data, a, err := e.archive("http", "1.0.0")
	if err != nil || !bytes.Equal(data, want) || a.SHA256 != sum(want) || a.Size != int64(len(want)) {
		t.Fatalf("the archive: %d bytes, %+v, %v", len(data), a, err)
	}
	for range 3 {
		if again, _, err := e.archive("http", "1.0.0"); err != nil || !bytes.Equal(again, want) {
			t.Fatalf("the archive again: %v", err)
		}
	}
	if n := e.fake.downloads.Load(); n != 1 {
		t.Errorf("the archive was downloaded %d times, want 1", n)
	}
	for _, v := range []string{"1.0.0+1", "2.0.0-dev.1"} {
		if _, a, err := e.archive("http", v); err != nil || a.Version != v {
			t.Errorf("version %s: %+v, %v", v, a, err)
		}
	}
	// The same version written another way is the same archive.
	if _, a, err := e.archive("http", "1.0.0+01"); err != nil || a.Version != "1.0.0+1" {
		t.Errorf("1.0.0+01: %+v, %v", a, err)
	}
	for _, v := range []string{"9.9.9", "not a version", "", "../1.0.0"} {
		if _, _, err := e.archive("http", v); !errors.Is(err, upstream.ErrNotFound) {
			t.Errorf("version %q: %v", v, err)
		}
	}

	// A file that went missing from the blob store is fetched again.
	if err := e.blobs.Delete(t.Context(), "upstream/http/1.0.0.tar.gz"); err != nil {
		t.Fatal(err)
	}
	if data, _, err := e.archive("http", "1.0.0"); err != nil || !bytes.Equal(data, want) {
		t.Errorf("after the file went missing: %v", err)
	}

	totals, _ := e.proxy.Totals(t.Context())
	if totals.Packages != 1 || totals.Archives != 3 {
		t.Errorf("totals: %+v", totals)
	}
	if err := e.proxy.Evict(t.Context(), "http"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.blobs.Stat(t.Context(), "upstream/http/1.0.0.tar.gz"); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("the file after evicting: %v", err)
	}
	if totals, _ := e.proxy.Totals(t.Context()); totals != (meta.UpstreamTotals{}) {
		t.Errorf("totals after evicting: %+v", totals)
	}
	if _, _, err := e.archive("http", "1.0.0"); err != nil {
		t.Errorf("fetching again after evicting: %v", err)
	}
}

func TestArchivesThatAreRefused(t *testing.T) {
	e := newEnv(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(archivetest.Package("elsewhere", "1.0.0"))
	}))
	defer other.Close()

	e.fake.add("tampered", "1.0.0")
	e.fake.set("tampered", "1.0.0", "archive_sha256", strings.Repeat("0", 64))
	e.fake.add("elsewhere", "1.0.0")
	e.fake.set("elsewhere", "1.0.0", "archive_url", other.URL+"/elsewhere-1.0.0.tar.gz")
	e.fake.add("redirected", "1.0.0")
	e.fake.set("redirected", "1.0.0", "archive_url", e.fake.srv.URL+"/redirect-away")
	e.fake.add("local_file", "1.0.0")
	e.fake.set("local_file", "1.0.0", "archive_url", "file:///etc/passwd")
	e.fake.add("big", "1.0.0")
	e.fake.add("gone", "1.0.0")
	e.fake.set("gone", "1.0.0", "archive_url", e.fake.srv.URL+"/api/archives/gone-9.9.9.tar.gz")
	e.fake.mu.Lock()
	e.fake.archives["not_gzip 1.0.0"] = []byte("<html>Sign in to the proxy</html>")
	e.fake.mu.Unlock()

	e.proxy.MaxArchiveBytes = 4096
	e.fake.mu.Lock()
	e.fake.archives["big 1.0.0"] = append([]byte{0x1f, 0x8b}, bytes.Repeat([]byte{7}, 5000)...)
	e.fake.mu.Unlock()

	for name, reason := range map[string]string{
		"tampered": "SHA-256", "elsewhere": "not the upstream host", "redirected": "not an upstream host",
		"local_file": "not an http address", "big": "max_archive_size", "not_gzip": "not a gzip archive", "gone": "404",
	} {
		_, _, err := e.archive(name, "1.0.0")
		if !errors.Is(err, upstream.ErrUnavailable) || !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: %v, want an error about %q", name, err, reason)
		}
		if _, err := e.blobs.Stat(t.Context(), "upstream/"+name+"/1.0.0.tar.gz"); !errors.Is(err, blob.ErrNotFound) {
			t.Errorf("%s: something was kept in the blob store (%v)", name, err)
		}
		if _, err := e.store.GetUpstreamArchive(t.Context(), name, "1.0.0"); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("%s: a record was kept (%v)", name, err)
		}
	}

	// A host the configuration names is fine.
	p := &upstream.Proxy{
		URL: e.proxy.URL, Meta: e.store, Blobs: e.blobs, Logger: e.proxy.Logger, Now: e.proxy.Now,
		ArchiveHosts: []string{strings.TrimPrefix(other.URL, "http://")},
	}
	rc, _, err := p.OpenArchive(t.Context(), "elsewhere", "1.0.0")
	if err != nil {
		t.Fatalf("an archive on a host that is allowed: %v", err)
	}
	rc.Close()
}

func TestListingsThatAreRefused(t *testing.T) {
	e := newEnv(t)
	e.fake.extra["other_name"] = `{"name":"http","latest":{"version":"1.0.0"},"versions":[{"version":"1.0.0","archive_url":"x","pubspec":{}}]}`
	e.fake.extra["not_json"] = `<html>Sign in to the proxy</html>`
	e.fake.extra["no_versions"] = `{"name":"no_versions","versions":[]}`
	e.fake.extra["only_bad"] = `{"name":"only_bad","versions":[{"version":"one","archive_url":"x","pubspec":{}},{"version":"1.0.0","pubspec":{}},{"version":"1.0.1","archive_url":"x"},{"version":"1.0.2","archive_url":"x","pubspec":{},"archive_sha256":"zz"}]}`
	for name := range e.fake.extra {
		if _, err := e.versions(name); !errors.Is(err, upstream.ErrUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := e.store.GetUpstreamPackage(t.Context(), name); !errors.Is(err, meta.ErrNotFound) {
			t.Errorf("%s: the listing was stored (%v)", name, err)
		}
	}
	// Unusable versions are left out, the rest is served; a latest that is
	// not among them is replaced by the last one.
	e.fake.extra["mixed"] = `{"name":"mixed","latest":{"version":"3.0.0"},"versions":[
		{"version":"1.0.0","archive_url":"/a.tar.gz","pubspec":{"name":"mixed"},"retracted":true},
		{"version":"bad","archive_url":"/b.tar.gz","pubspec":{}},
		{"version":"2.0.0","archive_url":"/c.tar.gz","pubspec":{"name":"mixed"},"archive_sha256":"` + strings.Repeat("AB", 32) + `"}],
		"isDiscontinued":true,"replacedBy":"better","advisoriesUpdated":"2026-01-01T00:00:00Z","unknown":[1,2]}`
	l, err := e.proxy.Listing(t.Context(), "mixed")
	if err != nil || len(l.Versions) != 2 || l.Latest.Version != "2.0.0" || !l.Versions[0].Retracted ||
		!l.IsDiscontinued || l.ReplacedBy != "better" || l.AdvisoriesUpdated == "" || l.Latest.ArchiveSHA256 != strings.Repeat("ab", 32) {
		t.Errorf("a listing with unusable versions: %+v, %v", l, err)
	}
}

func TestConcurrentRequestsShareOneFetch(t *testing.T) {
	e := newEnv(t)
	e.fake.add("http", "1.0.0")
	gate := make(chan struct{})
	e.fake.mu.Lock()
	e.fake.slow = gate
	e.fake.mu.Unlock()

	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for range 20 {
		wg.Go(func() {
			_, _, err := e.archive("http", "1.0.0")
			errs <- err
		})
	}
	time.Sleep(100 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if l, d := e.fake.listings.Load(), e.fake.downloads.Load(); l != 1 || d != 1 {
		t.Errorf("20 requests at once made %d listing requests and %d downloads, want 1 and 1", l, d)
	}
}

func TestAdvisories(t *testing.T) {
	e := newEnv(t)
	e.fake.add("http", "1.0.0")
	e.fake.add("retry", "1.0.0")
	e.fake.advisories["http"] = `{"advisories":[{"id":"GHSA-1","affected":[]}],"advisoriesUpdated":"2026-03-01T00:00:00.000Z"}`

	for range 3 {
		body, err := e.proxy.Advisories(t.Context(), "http")
		if err != nil || !strings.Contains(string(body), "GHSA-1") {
			t.Fatalf("advisories: %s, %v", body, err)
		}
	}
	if n := e.fake.advisoryHits.Load(); n != 1 {
		t.Errorf("advisories were fetched %d times within the TTL", n)
	}
	// An upstream without advisories for the package.
	if body, err := e.proxy.Advisories(t.Context(), "retry"); err != nil || string(body) != upstream.NoAdvisories {
		t.Errorf("a package without advisories: %s, %v", body, err)
	}
	if _, err := e.proxy.Advisories(t.Context(), "nope"); !errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("advisories of a missing package: %v", err)
	}
	// Refreshed after the TTL; the old ones are served if that fails.
	e.fake.mu.Lock()
	e.fake.advisories["http"] = `{"advisories":[{"id":"GHSA-2"}],"advisoriesUpdated":"2026-04-01T00:00:00.000Z"}`
	e.fake.mu.Unlock()
	e.now = e.now.Add(11 * time.Minute)
	if body, _ := e.proxy.Advisories(t.Context(), "http"); !strings.Contains(string(body), "GHSA-2") {
		t.Errorf("advisories after the TTL: %s", body)
	}
	e.fake.mu.Lock()
	e.fake.down = true
	e.fake.mu.Unlock()
	e.now = e.now.Add(11 * time.Minute)
	if body, err := e.proxy.Advisories(t.Context(), "http"); err != nil || !strings.Contains(string(body), "GHSA-2") {
		t.Errorf("advisories while upstream is away: %s, %v", body, err)
	}
	e.fake.mu.Lock()
	e.fake.advisories["http"] = `not json`
	e.fake.down = false
	e.fake.mu.Unlock()
	e.now = e.now.Add(time.Minute)
	if body, _ := e.proxy.Advisories(t.Context(), "http"); !strings.Contains(string(body), "GHSA-2") {
		t.Errorf("advisories that are not JSON replaced the good ones: %s", body)
	}
}

func TestMirror(t *testing.T) {
	e := newEnv(t)
	e.fake.add("http", "1.0.0", "1.1.0", "2.0.0-dev.1")
	run := func(w upstream.Want) (string, error) {
		var out []string
		err := e.proxy.Mirror(t.Context(), w, func(c upstream.Copied) {
			line := c.Version
			if c.Err != nil {
				line += " failed"
			}
			out = append(out, line)
		})
		return strings.Join(out, ", "), err
	}
	if got, err := run(upstream.Want{Name: "http", Versions: []string{"1.0.0", "9.9.9"}}); err != nil || got != "1.0.0, 9.9.9 failed" {
		t.Errorf("named versions: %q, %v", got, err)
	}
	if got, err := run(upstream.Want{Name: "http", All: true}); err != nil || got != "1.0.0, 1.1.0, 2.0.0-dev.1" {
		t.Errorf("all versions: %q, %v", got, err)
	}
	good := sum(archivetest.Package("http", "1.1.0"))
	if got, _ := run(upstream.Want{Name: "http", Versions: []string{"1.1.0"}, SHA256: good}); got != "1.1.0" {
		t.Errorf("with the right checksum: %q", got)
	}
	if got, _ := run(upstream.Want{Name: "http", Versions: []string{"1.1.0"}, SHA256: strings.Repeat("0", 64)}); got != "1.1.0 failed" {
		t.Errorf("with the wrong checksum: %q", got)
	}
	if _, err := run(upstream.Want{Name: "nope"}); !errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("a missing package: %v", err)
	}
	list, total, err := e.proxy.List(t.Context(), "", 10, 0)
	if err != nil || total != 1 || list[0].Name != "http" || list[0].Archives != 3 {
		t.Errorf("the cache after mirroring: %+v, %d, %v", list, total, err)
	}
}
