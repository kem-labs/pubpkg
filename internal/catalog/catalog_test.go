package catalog_test

import (
	"bytes"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/archive"
	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/catalog"
	"github.com/kem-labs/pubpkg/internal/registry"
	blobfs "github.com/kem-labs/pubpkg/internal/store/blob/fs"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
)

type env struct {
	t      *testing.T
	dbPath string
	store  meta.Store
	reg    *registry.Service
	index  *catalog.Catalog
	now    time.Time
	users  map[string]meta.User
}

func newEnv(t *testing.T, readMode string) *env {
	t.Helper()
	e := &env{t: t, dbPath: filepath.Join(t.TempDir(), "pubpkg.db"), now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), users: map[string]meta.User{}}
	store, err := sqlstore.OpenSQLite(t.Context(), e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	blobs, err := blobfs.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := func() time.Time { return e.now }
	engine := &access.Engine{Store: store, Policy: access.Policy{ReadMode: readMode}}
	e.store = store
	e.reg = &registry.Service{
		Meta: store, Blobs: blobs, Logger: logger, MaxArchiveBytes: 10 << 20, Limits: archive.DefaultLimits,
		Access: engine, Audit: &audit.Recorder{Store: store, Logger: logger, Now: clock}, Now: clock,
	}
	e.index = &catalog.Catalog{Meta: store, Blobs: blobs, Registry: e.reg, Access: engine, Limits: archive.DefaultLimits, Logger: logger, Now: clock}
	return e
}

func (e *env) user(email string) *access.Actor {
	e.t.Helper()
	u, ok := e.users[email]
	if !ok {
		var err error
		if u, err = e.store.CreateUser(e.t.Context(), meta.User{Email: email, Role: meta.RoleMember, Source: meta.SourceLocal, CreatedAt: e.now}); err != nil {
			e.t.Fatal(err)
		}
		e.users[email] = u
	}
	return &access.Actor{User: u, Session: true}
}

func (e *env) publish(email, name, version, pubspecExtra string, more ...archivetest.Entry) {
	e.t.Helper()
	e.now = e.now.Add(time.Minute)
	entries := append([]archivetest.Entry{{Name: "pubspec.yaml", Body: archivetest.Pubspec(name, version) + pubspecExtra}}, more...)
	by := e.user(email)
	id, err := e.reg.Upload(e.t.Context(), by, bytes.NewReader(archivetest.Build(entries...)))
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.reg.Finalize(e.t.Context(), by, id, "http://localhost"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) search(by *access.Actor, q catalog.Query) []string {
	e.t.Helper()
	res, err := e.index.Search(e.t.Context(), by, q)
	if err != nil {
		e.t.Fatal(err)
	}
	names := []string{}
	for _, item := range res.Items {
		names = append(names, item.Package)
	}
	if res.Total < len(names) {
		e.t.Errorf("Total = %d with %d items", res.Total, len(names))
	}
	return names
}

func same(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

func TestIndexAndSearch(t *testing.T) {
	e := newEnv(t, access.ReadPrivate)
	e.reg.OnPublish = e.index.Published
	mit := archivetest.Entry{Name: "LICENSE", Body: "Permission is hereby granted, free of charge, to any person obtaining a copy of this software"}

	e.publish("ada@example.com", "http", "1.0.0", "topics: [network]\n", mit,
		archivetest.Entry{Name: "README.md", Body: "# http\n\nA composable client for requests.\n"},
		archivetest.Entry{Name: "lib/http.dart", Body: "import 'dart:io';\nimport 'dart:convert';\n"})
	e.publish("ada@example.com", "http_parser", "2.0.0", "")
	e.publish("bob@example.com", "retry", "3.0.0", "dependencies:\n  http: ^1.0.0\n",
		archivetest.Entry{Name: "README.md", Body: "Retries a failed http call.\n"})
	e.publish("bob@example.com", "camera", "0.1.0", "dependencies:\n  flutter:\n    sdk: flutter\nflutter:\n  plugin:\n    platforms:\n      android: {}\n")

	ada := e.user("ada@example.com")
	items, err := e.index.Items(t.Context(), []string{"http", "absent", "camera"})
	if err != nil || len(items) != 2 {
		t.Fatalf("Items: %d, %v", len(items), err)
	}
	h := items[0]
	if h.Latest != "1.0.0" || h.License != "MIT" || h.VersionCount != 1 || h.Description != "Test package http." {
		t.Errorf("the entry of http: %+v", h.IndexEntry)
	}
	same(t, "platforms of http", h.Platforms(), "android", "ios", "linux", "macos", "windows")
	same(t, "SDKs of http", h.SDKs(), "dart", "flutter")
	same(t, "topics of http", h.Topics(), "network")
	same(t, "platforms of camera", items[1].Platforms(), "android")
	same(t, "SDKs of camera", items[1].SDKs(), "flutter")

	// The name first: exact, then by its start, then the rest.
	same(t, "search http", e.search(ada, catalog.Query{Q: "http"}), "http", "http_parser", "retry")
	same(t, "search by part of a name", e.search(ada, catalog.Query{Q: "pars"}), "http_parser")
	same(t, "search by a word of the readme", e.search(ada, catalog.Query{Q: "composable"}), "http")
	same(t, "search by the start of a word", e.search(ada, catalog.Query{Q: "retr"}), "retry")
	same(t, "search for nothing known", e.search(ada, catalog.Query{Q: "zebra"}))
	same(t, "tags", e.search(ada, catalog.Query{Q: "is:plugin"}), "camera")
	same(t, "tag and text", e.search(ada, catalog.Query{Q: "sdk:dart http", Sort: meta.SortCreated}), "retry", "http_parser", "http")
	same(t, "dependency", e.search(ada, catalog.Query{Q: "dependency:http"}), "retry")
	same(t, "uploader", e.search(ada, catalog.Query{Q: "uploader:bob@example.com", Sort: meta.SortUpdated}), "camera", "retry")
	same(t, "license and topic", e.search(ada, catalog.Query{Q: "license:mit topic:network"}), "http")
	same(t, "newest first", e.search(ada, catalog.Query{Sort: meta.SortUpdated}), "camera", "retry", "http_parser", "http")
	// What people type must not break the search.
	for _, q := range []string{`"`, `a"b`, `*`, `NEAR(`, `a AND`, `-x`, `col:x`, `^a`, `(`, `'; DROP TABLE packages; --`, "\x00", "%", "_"} {
		if _, err := e.index.Search(t.Context(), ada, catalog.Query{Q: q}); err != nil {
			t.Errorf("search %q: %v", q, err)
		}
	}

	// A new version updates the entry, and a prerelease does not become
	// the latest.
	e.publish("ada@example.com", "http", "1.1.0", "", archivetest.Entry{Name: "README.md", Body: "Now with streams.\n"})
	e.publish("ada@example.com", "http", "2.0.0-dev.1", "")
	items, _ = e.index.Items(t.Context(), []string{"http"})
	if items[0].Latest != "1.1.0" || items[0].VersionCount != 3 {
		t.Errorf("after two more versions: latest %s of %d", items[0].Latest, items[0].VersionCount)
	}
	same(t, "the readme of an old version is no longer searched", e.search(ada, catalog.Query{Q: "composable"}))
	same(t, "the readme of the new version is searched", e.search(ada, catalog.Query{Q: "streams"}), "http")
	same(t, "most recently updated", e.search(ada, catalog.Query{Sort: meta.SortUpdated})[:1], "http")

	// Downloads in the window count; older ones do not.
	day := e.now.Truncate(24 * time.Hour)
	if err := e.store.AddDownloads(t.Context(), []meta.Download{
		{Package: "retry", Version: "3.0.0", Day: day, Count: 5},
		{Package: "camera", Version: "0.1.0", Day: day.AddDate(0, 0, -3), Count: 9},
		{Package: "http", Version: "1.0.0", Day: day.AddDate(0, 0, -90), Count: 1000},
	}); err != nil {
		t.Fatal(err)
	}
	same(t, "most downloaded", e.search(ada, catalog.Query{Sort: meta.SortDownloads})[:2], "camera", "retry")
	items, _ = e.index.Items(t.Context(), []string{"camera", "http"})
	if items[0].Downloads != 9 || items[1].Downloads != 0 {
		t.Errorf("downloads: camera %d, http %d", items[0].Downloads, items[1].Downloads)
	}

	// Pages.
	res, err := e.index.Search(t.Context(), ada, catalog.Query{Sort: meta.SortCreated, PerPage: 3, Page: 2})
	if err != nil || res.Total != 4 || res.Pages != 2 || res.Page != 2 || len(res.Items) != 1 || res.Items[0].Package != "http" {
		t.Errorf("page 2 of 3 per page: %+v, %v", res, err)
	}
	if res, _ := e.index.Search(t.Context(), ada, catalog.Query{PerPage: 3, Page: 50}); res.Page != 2 || len(res.Items) != 1 {
		t.Errorf("a page past the end: page %d with %d items", res.Page, len(res.Items))
	}
	if res, _ := e.index.Search(t.Context(), ada, catalog.Query{Q: "zebra", Page: -1}); res.Page != 1 || res.Pages != 1 || res.Total != 0 {
		t.Errorf("no results: %+v", res)
	}
	// Nobody is signed in and reading needs an account.
	same(t, "anonymous, private", e.search(nil, catalog.Query{}))
}

func TestSearchShowsOnlyWhatMayBeRead(t *testing.T) {
	e := newEnv(t, access.ReadRestricted)
	e.reg.OnPublish = e.index.Published
	e.publish("ada@example.com", "ada_one", "1.0.0", "")
	e.publish("ada@example.com", "ada_two", "1.0.0", "")
	e.publish("bob@example.com", "bob_one", "1.0.0", "")
	ada, bob := e.user("ada@example.com"), e.user("bob@example.com")

	same(t, "what Ada sees", e.search(ada, catalog.Query{Sort: meta.SortCreated}), "ada_two", "ada_one")
	same(t, "what Bob sees", e.search(bob, catalog.Query{Q: "one"}), "bob_one")
	if res, _ := e.index.Search(t.Context(), bob, catalog.Query{}); res.Total != 1 || res.Pages != 1 {
		t.Errorf("the count gives away hidden packages: %+v", res)
	}
	if _, err := e.store.PutGrant(t.Context(), meta.Grant{Pattern: "ada_*", UserID: bob.User.ID, Level: meta.LevelRead, CreatedAt: e.now}); err != nil {
		t.Fatal(err)
	}
	same(t, "what Bob sees with a grant", e.search(bob, catalog.Query{Sort: meta.SortCreated}), "bob_one", "ada_two", "ada_one")
	token := &access.Actor{User: bob.User, TokenID: 1, Scope: "read", Packages: "bob_*"}
	same(t, "what Bob's limited token sees", e.search(token, catalog.Query{}), "bob_one")
	same(t, "anonymous", e.search(nil, catalog.Query{}))

	// On a public server visitors see everything, except who uploaded what.
	open := newEnv(t, access.ReadPublic)
	open.reg.OnPublish = open.index.Published
	open.publish("ada@example.com", "ada_one", "1.0.0", "")
	same(t, "a visitor", open.search(nil, catalog.Query{}), "ada_one")
	same(t, "a visitor asking who uploaded", open.search(nil, catalog.Query{Q: "uploader:ada@example.com"}))
	same(t, "a user asking who uploaded", open.search(open.user("bob@example.com"), catalog.Query{Q: "uploader:ada@example.com"}), "ada_one")
}

// A database from before the index existed has versions that were never
// analyzed and no index entries. Rebuild reads the archives again.
func TestRebuild(t *testing.T) {
	e := newEnv(t, access.ReadPrivate)
	e.publish("ada@example.com", "old_pkg", "1.0.0", "",
		archivetest.Entry{Name: "LICENSE", Body: "Apache License\nVersion 2.0, January 2004\n"},
		archivetest.Entry{Name: "example/main.dart", Body: "void main() {}\n"},
		archivetest.Entry{Name: "lib/old_pkg.dart", Body: "import 'dart:html';\n"})
	e.publish("ada@example.com", "gone_pkg", "1.0.0", "")
	ada := e.user("ada@example.com")
	same(t, "before the rebuild", e.search(ada, catalog.Query{}))

	// Put the rows back to how an earlier release left them, and lose one
	// archive.
	db, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE versions SET analyzed = 0, example = '', example_path = '', license = '', imports = ''`); err != nil {
		t.Fatal(err)
	}
	gone, err := e.store.GetVersion(t.Context(), "gone_pkg", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.index.Blobs.Delete(t.Context(), gone.ArchiveKey); err != nil {
		t.Fatal(err)
	}

	if err := e.index.Rebuild(t.Context()); err != nil {
		t.Fatal(err)
	}
	same(t, "after the rebuild", e.search(ada, catalog.Query{Sort: meta.SortCreated}), "gone_pkg", "old_pkg")
	v, err := e.store.GetVersion(t.Context(), "old_pkg", "1.0.0")
	if err != nil || !v.Analyzed || v.ExamplePath != "example/main.dart" || v.Example == "" || !reflect.DeepEqual(v.Imports, []string{"html"}) {
		t.Errorf("old_pkg after the rebuild: analyzed %v, example %q, imports %v, %v", v.Analyzed, v.ExamplePath, v.Imports, err)
	}
	items, _ := e.index.Items(t.Context(), []string{"old_pkg"})
	if items[0].License != "Apache-2.0" {
		t.Errorf("license = %q", items[0].License)
	}
	same(t, "platforms from the imports", items[0].Platforms(), "web")
	// The version whose archive is gone is not tried again every start.
	if left, err := e.store.ListUnanalyzed(t.Context(), 10); err != nil || len(left) != 0 {
		t.Errorf("still unanalyzed: %d, %v", len(left), err)
	}
	if err := e.index.Rebuild(t.Context()); err != nil {
		t.Errorf("a second rebuild: %v", err)
	}
}
