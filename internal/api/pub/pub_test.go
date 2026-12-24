package pub_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/api/pub"
	"github.com/kem-labs/pubpkg/internal/archive"
	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/baseurl"
	"github.com/kem-labs/pubpkg/internal/docs"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/policy"
	"github.com/kem-labs/pubpkg/internal/registry"
	"github.com/kem-labs/pubpkg/internal/server"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	blobfs "github.com/kem-labs/pubpkg/internal/store/blob/fs"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
	"github.com/kem-labs/pubpkg/internal/upstream"
)

// ---- harness ----

type options struct {
	readMode     string
	createMode   string
	upstreamMode string
	publicURL    string
	maxArchive   int64
	rules        *policy.Rules
	upstream     *policy.Upstream
	webhook      *policy.Webhook
	// proxy, if set, is the upstream repository to serve packages from.
	proxy *upstream.Proxy
	// signer, if set, makes downloads redirect to blob storage.
	signer blob.Signer
}

type env struct {
	t        *testing.T
	url      string // where the test server listens
	meta     *sqlstore.Store
	registry *registry.Service
	manage   *manage.Service
	blobDir  string
	now      *time.Time
	logs     *bytes.Buffer

	publish string // a publish token
	read    string // a read token
}

func newEnv(t *testing.T, o options) *env {
	t.Helper()
	if o.readMode == "" {
		o.readMode = access.ReadPrivate
	}
	if o.upstreamMode == "" {
		o.upstreamMode = pub.UpstreamOff
	}
	if o.maxArchive == 0 {
		o.maxArchive = 1 << 20
	}

	dir := t.TempDir()
	store, err := sqlstore.OpenSQLite(t.Context(), filepath.Join(dir, "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	blobDir := filepath.Join(dir, "blobs")
	blobs, err := blobfs.New(blobDir)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e := &env{t: t, meta: store, blobDir: blobDir, now: &now, logs: &bytes.Buffer{}}
	clock := func() time.Time { return *e.now }
	logger := slog.New(slog.NewTextHandler(&lockedWriter{w: e.logs}, nil))

	engine := &access.Engine{Store: store, Policy: access.Policy{ReadMode: o.readMode, CreateMode: o.createMode}}
	recorder := &audit.Recorder{Store: store, Logger: logger, Now: clock}
	e.registry = &registry.Service{
		Meta: store, Blobs: blobs, Logger: logger,
		MaxArchiveBytes: o.maxArchive, Limits: archive.DefaultLimits, Now: clock,
		Access: engine, Audit: recorder, Rules: o.rules, Upstream: o.upstream, Webhook: o.webhook,
	}
	e.manage = &manage.Service{Meta: store, Access: engine, Audit: recorder, Now: clock}
	base, err := baseurl.New(o.publicURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	api := &pub.API{
		Registry:     e.registry,
		Auth:         &auth.Authenticator{Store: store, Now: clock},
		Access:       engine,
		Uploaders:    e.manage,
		Base:         base,
		Logger:       logger,
		UpstreamMode: o.upstreamMode, UpstreamURL: "https://pub.dev",
		MaxArchiveBytes: o.maxArchive, MaxBodyBytes: 1 << 20,
		Signer: o.signer, SignedURLTTL: 5 * time.Minute,
		Docs: &docs.Service{Blobs: blobs}, MaxDocsBytes: 1 << 20, Audit: recorder,
	}
	e.manage.Docs, e.manage.Blobs = api.Docs, blobs
	if o.proxy != nil {
		o.proxy.Meta, o.proxy.Blobs, o.proxy.Logger, o.proxy.Now = store, blobs, logger, clock
		api.Upstream, api.UpstreamMode, api.UpstreamURL = o.proxy, pub.UpstreamProxy, o.proxy.URL
	}
	srv := httptest.NewServer(server.NewHandler(server.Options{
		Logger: logger, Register: api.Register, Rewrite: base.StripPrefix,
	}))
	t.Cleanup(srv.Close)
	e.url = srv.URL

	e.publish = e.token(meta.ScopePublish, "publisher@example.com")
	e.read = e.token(meta.ScopeRead, "reader@example.com")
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

// user returns the user with this email address, creating a member if
// there is none.
func (e *env) user(email string) meta.User {
	e.t.Helper()
	u, err := e.meta.GetUserByEmail(e.t.Context(), email)
	if errors.Is(err, meta.ErrNotFound) {
		u, err = e.manage.CreateUser(e.t.Context(), nil, manage.UserInput{Email: email})
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

// token creates a token for a user, creating the user if needed.
func (e *env) token(scope, owner string) string {
	e.t.Helper()
	return e.tokenFor(manage.TokenInput{User: owner, Name: "test", Scope: scope})
}

func (e *env) tokenFor(in manage.TokenInput) string {
	e.t.Helper()
	e.user(in.User)
	secret, _, err := e.manage.CreateToken(e.t.Context(), nil, in)
	if err != nil {
		e.t.Fatal(err)
	}
	return secret
}

type response struct {
	status int
	header http.Header
	raw    []byte
	json   map[string]any
}

// errCode returns the "code" of a specification-style error body.
func (r response) errCode() string {
	e, _ := r.json["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

func (r response) errMessage() string {
	e, _ := r.json["error"].(map[string]any)
	msg, _ := e["message"].(string)
	return msg
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (e *env) do(method, target, token string, body io.Reader, header map[string]string) response {
	e.t.Helper()
	if !strings.HasPrefix(target, "http") {
		target = e.url + target
	}
	req, err := http.NewRequestWithContext(e.t.Context(), method, target, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := noRedirect.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := response{status: res.StatusCode, header: res.Header, raw: raw}
	if strings.Contains(res.Header.Get("Content-Type"), "json") {
		if err := json.Unmarshal(raw, &out.json); err != nil {
			e.t.Fatalf("%s %s: body is not JSON: %q", method, target, raw)
		}
	}
	return out
}

func (e *env) get(target, token string) response { return e.do("GET", target, token, nil, nil) }

func multipartBody(field string, data []byte) (io.Reader, string) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	// The dart client sends other fields first when the server asks for them.
	mw.WriteField("extra", "ignored")
	fw, _ := mw.CreateFormFile(field, "package.tar.gz")
	fw.Write(data)
	mw.Close()
	return &buf, mw.FormDataContentType()
}

// rewrite maps a URL the server generated onto the test server, so tests
// with a configured public URL can follow it.
func (e *env) rewrite(generated, publicBase string) string {
	if publicBase == "" {
		return generated
	}
	u, _ := url.Parse(publicBase)
	return e.url + strings.TrimPrefix(generated, u.Scheme+"://"+u.Host)
}

// startUpload runs the first two steps of the publish flow and returns the
// response to the upload together with the finalize URL.
func (e *env) startUpload(token string, data []byte) (response, string) {
	e.t.Helper()
	start := e.get("/api/packages/versions/new", token)
	if start.status != 200 {
		e.t.Fatalf("starting an upload: %d %s", start.status, start.raw)
	}
	uploadURL, _ := start.json["url"].(string)
	body, ct := multipartBody("file", data)
	res := e.do("POST", uploadURL, token, body, map[string]string{"Content-Type": ct})
	return res, res.header.Get("Location")
}

// publishArchive runs the whole publish flow as the dart client does.
func (e *env) publishArchive(token string, data []byte) response {
	e.t.Helper()
	res, finalize := e.startUpload(token, data)
	if res.status != http.StatusNoContent {
		return res
	}
	if finalize == "" {
		e.t.Fatal("upload succeeded without a Location header")
	}
	return e.get(finalize, token)
}

func (e *env) mustPublish(name, version string) []byte {
	e.t.Helper()
	data := archivetest.Package(name, version)
	if res := e.publishArchive(e.publish, data); res.status != 200 {
		e.t.Fatalf("publishing %s %s: %d %s", name, version, res.status, res.raw)
	}
	return data
}

// archivesOnDisk counts stored archives, to catch leaked uploads.
func (e *env) archivesOnDisk() int {
	e.t.Helper()
	n := 0
	err := filepath.WalkDir(filepath.Join(e.blobDir, "archives"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func versionsOf(res response) []string {
	var out []string
	list, _ := res.json["versions"].([]any)
	for _, v := range list {
		if m, ok := v.(map[string]any); ok {
			out = append(out, m["version"].(string))
		} else {
			out = append(out, v.(string))
		}
	}
	return out
}

// ---- tests ----

func TestPublishListDownload(t *testing.T) {
	e := newEnv(t, options{})
	data := archivetest.Package("foo", "1.0.0")
	sum := sha256.Sum256(data)

	res := e.publishArchive(e.publish, data)
	if res.status != 200 {
		t.Fatalf("publish: %d %s", res.status, res.raw)
	}
	success, _ := res.json["success"].(map[string]any)
	if success["message"] != "Successfully uploaded foo version 1.0.0." {
		t.Errorf("success message = %v", success["message"])
	}
	if ct := res.header.Get("Content-Type"); ct != "application/vnd.pub.v2+json" {
		t.Errorf("Content-Type = %q", ct)
	}

	list := e.get("/api/packages/foo", e.read)
	if list.status != 200 {
		t.Fatalf("list: %d %s", list.status, list.raw)
	}
	if list.header.Get("Content-Type") != "application/vnd.pub.v2+json" {
		t.Errorf("list Content-Type = %q", list.header.Get("Content-Type"))
	}
	wantURL := e.url + "/packages/foo/versions/1.0.0.tar.gz"
	wantVersion := map[string]any{
		"version":        "1.0.0",
		"archive_url":    wantURL,
		"archive_sha256": hex.EncodeToString(sum[:]),
		"published":      "2026-06-01T12:00:00.000000Z",
		"pubspec": map[string]any{
			"name": "foo", "version": "1.0.0", "description": "Test package foo.",
			"environment": map[string]any{"sdk": "^3.0.0"},
		},
	}
	want := map[string]any{"name": "foo", "latest": wantVersion, "versions": []any{wantVersion}}
	if !reflect.DeepEqual(list.json, want) {
		t.Errorf("listing\n got %v\nwant %v", list.json, want)
	}

	dl := e.get(wantURL, e.read)
	if dl.status != 200 {
		t.Fatalf("download: %d %s", dl.status, dl.raw)
	}
	if !bytes.Equal(dl.raw, data) {
		t.Error("downloaded archive differs from the uploaded one")
	}
	if dl.header.Get("Content-Type") != "application/octet-stream" || dl.header.Get("Content-Length") != itoa(len(data)) {
		t.Errorf("download headers = %v", dl.header)
	}

	// The uploader is the token's owner.
	v, err := e.meta.GetVersion(t.Context(), "foo", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if v.Uploader != "publisher@example.com" || v.Readme != "# foo\n" || !strings.Contains(v.Changelog, "1.0.0") {
		t.Errorf("stored version = %+v", v)
	}
	if !strings.Contains(e.logs.String(), "package published") {
		t.Error("the publish was not logged")
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestVersionOrderAndLatest(t *testing.T) {
	e := newEnv(t, options{})
	// Published out of order, with a pre-release that is newer than the
	// newest stable version, and a build suffix.
	for _, v := range []string{"1.2.0", "1.0.0", "2.0.0-beta.1", "1.10.0", "1.10.0+1", "1.9.0"} {
		e.mustPublish("foo", v)
	}
	list := e.get("/api/packages/foo", e.read)
	want := []string{"1.0.0", "1.2.0", "1.9.0", "1.10.0", "1.10.0+1", "2.0.0-beta.1"}
	if got := versionsOf(list); !reflect.DeepEqual(got, want) {
		t.Errorf("versions = %v, want %v", got, want)
	}
	latest, _ := list.json["latest"].(map[string]any)
	if latest["version"] != "1.10.0+1" {
		t.Errorf("latest = %v, want the newest stable version 1.10.0+1", latest["version"])
	}

	legacy := e.get("/packages/foo.json", e.read)
	wantLegacy := []string{"2.0.0-beta.1", "1.10.0+1", "1.10.0", "1.9.0", "1.2.0", "1.0.0"}
	if legacy.status != 200 || legacy.json["name"] != "foo" || !reflect.DeepEqual(versionsOf(legacy), wantLegacy) {
		t.Errorf("legacy list = %d %v", legacy.status, legacy.json)
	}
}

func TestLatestIsAPreReleaseWhenNothingElseExists(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("foo", "1.0.0-dev.2")
	e.mustPublish("foo", "1.0.0-dev.10")
	latest, _ := e.get("/api/packages/foo", e.read).json["latest"].(map[string]any)
	if latest["version"] != "1.0.0-dev.10" {
		t.Errorf("latest = %v", latest["version"])
	}
}

func TestRetractedVersionsAreNotLatest(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("foo", "1.0.0")
	// Retraction has no API yet; write the state directly.
	v := archivetestVersion(t, e, "foo", "2.0.0")
	v.Retracted = true
	if err := e.meta.CreateVersion(t.Context(), v); err != nil {
		t.Fatal(err)
	}

	list := e.get("/api/packages/foo", e.read)
	latest, _ := list.json["latest"].(map[string]any)
	if latest["version"] != "1.0.0" {
		t.Errorf("latest = %v, want 1.0.0 because 2.0.0 is retracted", latest["version"])
	}
	versions, _ := list.json["versions"].([]any)
	if len(versions) != 2 {
		t.Fatalf("versions = %v", versions)
	}
	if r, _ := versions[1].(map[string]any)["retracted"].(bool); !r {
		t.Error("the retracted version is not marked as retracted")
	}
	if _, present := versions[0].(map[string]any)["retracted"]; present {
		t.Error("a normal version carries a retracted field")
	}
}

func archivetestVersion(t *testing.T, e *env, name, version string) meta.Version {
	t.Helper()
	return meta.Version{
		Package: name, Version: version, Canonical: version,
		Pubspec:    json.RawMessage(`{"name":"` + name + `","version":"` + version + `"}`),
		ArchiveKey: "archives/zz/direct-" + version + ".tar.gz", ArchiveSHA256: "00", PublishedAt: *e.now,
	}
}

func TestAccessControl(t *testing.T) {
	bad := "pubpkg_" + strings.Repeat("0", 64)
	type want struct {
		status int
		code   string
	}
	cases := []struct {
		name         string
		mode         string
		method, path string
		token        func(e *env) string
		want         want
	}{
		{"private: read without a token", access.ReadPrivate, "GET", "/api/packages/foo", nil, want{401, "missing_authentication"}},
		{"private: read with a bad token", access.ReadPrivate, "GET", "/api/packages/foo", func(*env) string { return bad }, want{401, "invalid_token"}},
		{"private: read with a read token", access.ReadPrivate, "GET", "/api/packages/foo", func(e *env) string { return e.read }, want{200, ""}},
		{"private: read with a publish token", access.ReadPrivate, "GET", "/api/packages/foo", func(e *env) string { return e.publish }, want{200, ""}},
		{"private: download without a token", access.ReadPrivate, "GET", "/packages/foo/versions/1.0.0.tar.gz", nil, want{401, "missing_authentication"}},
		{"private: old endpoint without a token", access.ReadPrivate, "GET", "/api/packages/foo/versions/1.0.0", nil, want{401, "missing_authentication"}},
		{"private: legacy list without a token", access.ReadPrivate, "GET", "/packages/foo.json", nil, want{401, "missing_authentication"}},
		{"private: unknown package without a token", access.ReadPrivate, "GET", "/api/packages/nope", nil, want{401, "missing_authentication"}},

		{"public: read without a token", access.ReadPublic, "GET", "/api/packages/foo", nil, want{200, ""}},
		{"public: download without a token", access.ReadPublic, "GET", "/packages/foo/versions/1.0.0.tar.gz", nil, want{200, ""}},
		{"public: read with a bad token", access.ReadPublic, "GET", "/api/packages/foo", func(*env) string { return bad }, want{401, "invalid_token"}},

		{"public: start a publish without a token", access.ReadPublic, "GET", "/api/packages/versions/new", nil, want{401, "missing_authentication"}},
		{"public: upload without a token", access.ReadPublic, "POST", "/api/packages/versions/newUpload", nil, want{401, "missing_authentication"}},
		{"public: finalize without a token", access.ReadPublic, "GET", "/api/packages/versions/newUploadFinish?upload_id=x", nil, want{401, "missing_authentication"}},
		{"start a publish with a read token", access.ReadPrivate, "GET", "/api/packages/versions/new", func(e *env) string { return e.read }, want{403, "insufficient_permissions"}},
		{"upload with a read token", access.ReadPrivate, "POST", "/api/packages/versions/newUpload", func(e *env) string { return e.read }, want{403, "insufficient_permissions"}},
		{"finalize with a read token", access.ReadPrivate, "GET", "/api/packages/versions/newUploadFinish?upload_id=x", func(e *env) string { return e.read }, want{403, "insufficient_permissions"}},
		{"start a publish with a publish token", access.ReadPrivate, "GET", "/api/packages/versions/new", func(e *env) string { return e.publish }, want{200, ""}},
	}

	envs := map[string]*env{}
	for _, mode := range []string{access.ReadPrivate, access.ReadPublic} {
		envs[mode] = newEnv(t, options{readMode: mode})
		envs[mode].mustPublish("foo", "1.0.0")
	}
	for _, c := range cases {
		e := envs[c.mode]
		token := ""
		if c.token != nil {
			token = c.token(e)
		}
		res := e.do(c.method, c.path, token, nil, nil)
		if res.status != c.want.status || res.errCode() != c.want.code {
			t.Errorf("%s: got %d %q, want %d %q (%s)", c.name, res.status, res.errCode(), c.want.status, c.want.code, res.raw)
		}

		// The specification puts the message for the user in this header.
		challenge := res.header.Get("WWW-Authenticate")
		switch res.status {
		case 401, 403:
			if !strings.HasPrefix(challenge, `Bearer realm="pub", message="`) || !strings.HasSuffix(challenge, `"`) {
				t.Errorf("%s: WWW-Authenticate = %q", c.name, challenge)
			}
			if strings.Count(challenge, `"`) != 4 {
				t.Errorf("%s: WWW-Authenticate has stray quotes: %q", c.name, challenge)
			}
			if res.status == 401 && !strings.Contains(challenge, "dart pub token add "+e.url) {
				t.Errorf("%s: the message does not say how to add a token: %q", c.name, challenge)
			}
		default:
			if challenge != "" {
				t.Errorf("%s: unexpected WWW-Authenticate on %d", c.name, res.status)
			}
		}
	}
}

func TestRevokedAndExpiredTokens(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("foo", "1.0.0")

	tokens, err := e.meta.ListTokens(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var readID int64
	for _, tk := range tokens {
		if tk.Scope == meta.ScopeRead {
			readID = tk.ID
		}
	}
	if err := e.meta.RevokeToken(t.Context(), readID, *e.now); err != nil {
		t.Fatal(err)
	}
	if res := e.get("/api/packages/foo", e.read); res.status != 401 || res.errCode() != "invalid_token" {
		t.Errorf("revoked token: %d %s", res.status, res.raw)
	}

	secret := e.tokenFor(manage.TokenInput{User: "x@example.com", Name: "short", Scope: meta.ScopeRead, Lifetime: time.Hour})
	if res := e.get("/api/packages/foo", secret); res.status != 200 {
		t.Errorf("unexpired token: %d %s", res.status, res.raw)
	}
	*e.now = e.now.Add(2 * time.Hour)
	if res := e.get("/api/packages/foo", secret); res.status != 401 {
		t.Errorf("expired token: %d %s", res.status, res.raw)
	}
}

func TestPublishRejections(t *testing.T) {
	entry := func(name, body string) archivetest.Entry { return archivetest.Entry{Name: name, Body: body} }
	cases := map[string]struct {
		data     []byte
		wantCode string
		wantMsg  string
	}{
		"not an archive":      {[]byte("this is not gzip"), "invalid_archive", "not gzip-compressed"},
		"no pubspec":          {archivetest.Build(entry("README.md", "x")), "invalid_archive", "no pubspec.yaml"},
		"path traversal":      {archivetest.Build(entry("pubspec.yaml", archivetest.Pubspec("foo", "9.0.0")), entry("../evil", "x")), "invalid_archive", "leaves the package directory"},
		"bad package name":    {archivetest.Build(entry("pubspec.yaml", "name: Bad-Name\nversion: 1.0.0\n")), "invalid_pubspec", "not valid"},
		"bad version":         {archivetest.Build(entry("pubspec.yaml", "name: foo\nversion: 1.0\n")), "invalid_pubspec", `"version" must be a string`},
		"malformed pubspec":   {archivetest.Build(entry("pubspec.yaml", "name: [\n")), "invalid_pubspec", "not valid YAML"},
		"existing version":    {archivetest.Package("foo", "1.0.0"), "version_exists", "already exists"},
		"same version, zeros": {archivetest.Package("foo", "01.0.0"), "version_exists", "already exists"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, options{})
			original := e.mustPublish("foo", "1.0.0")

			upload, finalize := e.startUpload(e.publish, c.data)
			if upload.status != http.StatusNoContent {
				t.Fatalf("upload: %d %s", upload.status, upload.raw)
			}
			res := e.get(finalize, e.publish)
			if res.status != 400 || res.errCode() != c.wantCode || !strings.Contains(res.errMessage(), c.wantMsg) {
				t.Fatalf("got %d %q %q, want 400 %q mentioning %q", res.status, res.errCode(), res.errMessage(), c.wantCode, c.wantMsg)
			}

			// Nothing is left behind and nothing changed.
			if n := e.archivesOnDisk(); n != 1 {
				t.Errorf("%d archives on disk after a rejected publish, want 1", n)
			}
			if again := e.get(finalize, e.publish); again.status != 400 || again.errCode() != "upload_not_found" {
				t.Errorf("finalizing a rejected upload again: %d %s", again.status, again.raw)
			}
			if got := versionsOf(e.get("/api/packages/foo", e.read)); !reflect.DeepEqual(got, []string{"1.0.0"}) {
				t.Errorf("versions after a rejected publish = %v", got)
			}
			if dl := e.get("/packages/foo/versions/1.0.0.tar.gz", e.read); !bytes.Equal(dl.raw, original) {
				t.Error("the existing archive changed")
			}
		})
	}
}

func TestUploadRejections(t *testing.T) {
	e := newEnv(t, options{maxArchive: 4096})

	post := func(body io.Reader, contentType string) response {
		return e.do("POST", "/api/packages/versions/newUpload", e.publish, body, map[string]string{"Content-Type": contentType})
	}

	t.Run("not multipart", func(t *testing.T) {
		res := post(strings.NewReader("{}"), "application/json")
		if res.status != 400 || res.errCode() != "invalid_upload" {
			t.Errorf("%d %s", res.status, res.raw)
		}
	})
	t.Run("no file field", func(t *testing.T) {
		// unpub issue #24: this used to surface as "fold called on null".
		body, ct := multipartBody("other", []byte("x"))
		res := post(body, ct)
		if res.status != 400 || res.errCode() != "invalid_upload" || !strings.Contains(res.errMessage(), `"file"`) {
			t.Errorf("%d %s", res.status, res.raw)
		}
	})
	t.Run("truncated multipart", func(t *testing.T) {
		// unpub issue #95: "Bad multipart ending".
		body, ct := multipartBody("file", archivetest.Package("foo", "1.0.0"))
		all, _ := io.ReadAll(body)
		res := post(bytes.NewReader(all[:len(all)-30]), ct)
		if res.status != 400 || res.errCode() != "invalid_upload" {
			t.Errorf("%d %s", res.status, res.raw)
		}
	})
	// A refused archive still gets 204, and the reason comes from the
	// finalize step: the dart client shows a server's message only there.
	refused := func(t *testing.T, data []byte, wantCode, wantMsg string) {
		t.Helper()
		body, ct := multipartBody("file", data)
		res := post(body, ct)
		if res.status != http.StatusNoContent {
			t.Fatalf("upload: %d %s", res.status, res.raw)
		}
		for range 2 { // the answer is stable across a retry
			fin := e.get(res.header.Get("Location"), e.publish)
			if fin.status != 400 || fin.errCode() != wantCode || !strings.Contains(fin.errMessage(), wantMsg) {
				t.Errorf("finalize: %d %s", fin.status, fin.raw)
			}
		}
	}
	t.Run("empty file", func(t *testing.T) {
		// unpub issue #25: an empty body crashed the gzip decoder.
		refused(t, nil, "invalid_archive", "empty")
	})
	t.Run("exactly at the size limit", func(t *testing.T) {
		body, ct := multipartBody("file", bytes.Repeat([]byte("a"), 4096))
		if res := post(body, ct); res.status != http.StatusNoContent {
			t.Errorf("%d %s", res.status, res.raw)
		}
	})
	t.Run("one byte over the size limit", func(t *testing.T) {
		refused(t, bytes.Repeat([]byte("a"), 4097), "archive_too_large", "larger than")
	})
	t.Run("far over the size limit", func(t *testing.T) {
		refused(t, bytes.Repeat([]byte("a"), 200<<10), "archive_too_large", "larger than")
	})
	t.Run("beyond what the server will read", func(t *testing.T) {
		body, ct := multipartBody("file", bytes.Repeat([]byte("a"), 2<<20))
		res := post(body, ct)
		if res.status != http.StatusRequestEntityTooLarge || res.errCode() != "archive_too_large" {
			t.Errorf("%d %s", res.status, res.raw)
		}
	})

	// Only the at-the-limit upload was kept, pending.
	if n := e.archivesOnDisk(); n != 1 {
		t.Errorf("%d archives on disk, want 1", n)
	}
}

func TestFinalize(t *testing.T) {
	e := newEnv(t, options{})

	t.Run("unknown upload", func(t *testing.T) {
		for _, q := range []string{"?upload_id=nope", "?upload_id=", ""} {
			res := e.get("/api/packages/versions/newUploadFinish"+q, e.publish)
			if res.status != 400 || res.errCode() != "upload_not_found" {
				t.Errorf("%q: %d %s", q, res.status, res.raw)
			}
		}
	})

	t.Run("someone else's upload", func(t *testing.T) {
		other := e.token(meta.ScopePublish, "other@example.com")
		upload, finalize := e.startUpload(e.publish, archivetest.Package("mine", "1.0.0"))
		if upload.status != http.StatusNoContent {
			t.Fatalf("upload: %d %s", upload.status, upload.raw)
		}
		if res := e.get(finalize, other); res.status != 400 || res.errCode() != "upload_not_found" {
			t.Errorf("another token finalized the upload: %d %s", res.status, res.raw)
		}
		if res := e.get("/api/packages/mine", e.read); res.status != 404 {
			t.Errorf("the package was published: %d", res.status)
		}
		// The rightful owner still can.
		if res := e.get(finalize, e.publish); res.status != 200 {
			t.Errorf("owner finalize: %d %s", res.status, res.raw)
		}
	})

	t.Run("repeated finalize gives the same answer", func(t *testing.T) {
		_, finalize := e.startUpload(e.publish, archivetest.Package("again", "1.0.0"))
		first := e.get(finalize, e.publish)
		second := e.get(finalize, e.publish)
		if first.status != 200 || second.status != 200 || !bytes.Equal(first.raw, second.raw) {
			t.Errorf("first: %d %s\nsecond: %d %s", first.status, first.raw, second.status, second.raw)
		}
		if got := versionsOf(e.get("/api/packages/again", e.read)); len(got) != 1 {
			t.Errorf("versions = %v", got)
		}
	})

	t.Run("concurrent finalizes of one upload", func(t *testing.T) {
		_, finalize := e.startUpload(e.publish, archivetest.Package("race", "1.0.0"))
		var ok atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if res := e.get(finalize, e.publish); res.status == 200 {
					ok.Add(1)
				} else {
					t.Errorf("finalize: %d %s", res.status, res.raw)
				}
			}()
		}
		wg.Wait()
		if ok.Load() != 8 {
			t.Errorf("%d of 8 finalizes succeeded", ok.Load())
		}
		dl := e.get("/packages/race/versions/1.0.0.tar.gz", e.read)
		if dl.status != 200 || len(dl.raw) == 0 {
			t.Errorf("archive after racing finalizes: %d", dl.status)
		}
	})
}

func TestConcurrentPublishesOfOneVersion(t *testing.T) {
	e := newEnv(t, options{})
	const publishers = 12
	// Each publisher uploads different bytes for the same version.
	var wins atomic.Int32
	var winner atomic.Value
	var wg sync.WaitGroup
	for i := range publishers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data := archivetest.Build(
				archivetest.Entry{Name: "pubspec.yaml", Body: archivetest.Pubspec("foo", "1.0.0")},
				archivetest.Entry{Name: "id.txt", Body: strings.Repeat("x", i+1)},
			)
			res := e.publishArchive(e.publish, data)
			switch {
			case res.status == 200:
				wins.Add(1)
				winner.Store(data)
			case res.status == 400 && res.errCode() == "version_exists":
			default:
				t.Errorf("publish: %d %s", res.status, res.raw)
			}
		}()
	}
	wg.Wait()

	if wins.Load() != 1 {
		t.Fatalf("%d publishes of the same version succeeded, want exactly 1", wins.Load())
	}
	if n := e.archivesOnDisk(); n != 1 {
		t.Errorf("%d archives on disk, want 1: the losers must be cleaned up", n)
	}
	// What is served is the winner's archive, and its checksum matches.
	dl := e.get("/packages/foo/versions/1.0.0.tar.gz", e.read)
	if !bytes.Equal(dl.raw, winner.Load().([]byte)) {
		t.Error("the served archive is not the one whose publish succeeded")
	}
	sum := sha256.Sum256(dl.raw)
	latest, _ := e.get("/api/packages/foo", e.read).json["latest"].(map[string]any)
	if latest["archive_sha256"] != hex.EncodeToString(sum[:]) {
		t.Error("archive_sha256 does not match the served archive")
	}
}

func TestNotFound(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("foo", "1.0.0")
	paths := []string{
		"/api/packages/nope",
		"/api/packages/foo/versions/9.9.9",
		"/api/packages/foo/versions/not-a-version",
		"/api/packages/nope/versions/1.0.0",
		"/packages/foo/versions/9.9.9.tar.gz",
		"/packages/foo/versions/1.0.0.zip",
		"/packages/foo/versions/1.0.0",
		"/packages/nope/versions/1.0.0.tar.gz",
		"/packages/nope.json",
		"/packages/foo", // a web page in unpub; never HTML here (unpub issue #81)
		"/api/packages/..%2F..%2Fetc%2Fpasswd",
		"/packages/foo/versions/..%2F..%2F..%2Fpubpkg.db.tar.gz",
		"/api/packages/" + strings.Repeat("a", 5000),
	}
	for _, p := range paths {
		res := e.get(p, e.read)
		if res.status != 404 || res.errCode() != "not_found" {
			t.Errorf("GET %s: %d %q (%s)", p, res.status, res.errCode(), res.header.Get("Content-Type"))
		}
		if len(res.raw) > 600 {
			t.Errorf("GET %s: the error echoes too much of the request (%d bytes)", p, len(res.raw))
		}
	}
}

func TestConditionalRequests(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("foo", "1.0.0")

	first := e.get("/api/packages/foo", e.read)
	etag := first.header.Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, `"`) {
		t.Fatalf("ETag = %q", etag)
	}
	if cc := first.header.Get("Cache-Control"); !strings.Contains(cc, "private") {
		t.Errorf("Cache-Control = %q; a response that may need a token must not be stored by shared caches", cc)
	}

	for _, inm := range []string{etag, "W/" + etag, `"other", ` + etag, "*"} {
		res := e.do("GET", "/api/packages/foo", e.read, nil, map[string]string{"If-None-Match": inm})
		if res.status != http.StatusNotModified || len(res.raw) != 0 {
			t.Errorf("If-None-Match %q: %d with %d bytes", inm, res.status, len(res.raw))
		}
	}
	if res := e.do("GET", "/api/packages/foo", e.read, nil, map[string]string{"If-None-Match": `"stale"`}); res.status != 200 {
		t.Errorf("stale ETag: %d", res.status)
	}
	// A 304 must not bypass authentication.
	if res := e.do("GET", "/api/packages/foo", "", nil, map[string]string{"If-None-Match": etag}); res.status != 401 {
		t.Errorf("conditional request without a token: %d", res.status)
	}

	e.mustPublish("foo", "1.1.0")
	after := e.do("GET", "/api/packages/foo", e.read, nil, map[string]string{"If-None-Match": etag})
	if after.status != 200 || after.header.Get("ETag") == etag {
		t.Errorf("after a new version: %d, ETag %q (was %q)", after.status, after.header.Get("ETag"), etag)
	}
}

func TestDownloadDetails(t *testing.T) {
	e := newEnv(t, options{})
	data := e.mustPublish("foo", "1.0.0+build.5")

	// The "+" may arrive escaped or raw (unpub decoded it by hand).
	for _, p := range []string{"/packages/foo/versions/1.0.0%2Bbuild.5.tar.gz", "/packages/foo/versions/1.0.0+build.5.tar.gz"} {
		if res := e.get(p, e.read); res.status != 200 || !bytes.Equal(res.raw, data) {
			t.Errorf("GET %s: %d", p, res.status)
		}
	}
	latest, _ := e.get("/api/packages/foo", e.read).json["latest"].(map[string]any)
	if want := e.url + "/packages/foo/versions/1.0.0%2Bbuild.5.tar.gz"; latest["archive_url"] != want {
		t.Errorf("archive_url = %v, want %s", latest["archive_url"], want)
	}

	old := e.get("/api/packages/foo/versions/1.0.0%2Bbuild.5", e.read)
	if old.status != 200 || old.json["version"] != "1.0.0+build.5" || old.json["archive_url"] != latest["archive_url"] {
		t.Errorf("deprecated endpoint: %d %v", old.status, old.json)
	}

	ranged := e.do("GET", "/packages/foo/versions/1.0.0%2Bbuild.5.tar.gz", e.read, nil, map[string]string{"Range": "bytes=10-19"})
	if ranged.status != http.StatusPartialContent || !bytes.Equal(ranged.raw, data[10:20]) {
		t.Errorf("range request: %d, %d bytes", ranged.status, len(ranged.raw))
	}

	head := e.do("HEAD", "/packages/foo/versions/1.0.0%2Bbuild.5.tar.gz", e.read, nil, nil)
	if head.status != 200 || len(head.raw) != 0 || head.header.Get("Content-Length") != itoa(len(data)) {
		t.Errorf("HEAD: %d, Content-Length %q", head.status, head.header.Get("Content-Length"))
	}

	etag := head.header.Get("ETag")
	if res := e.do("GET", "/packages/foo/versions/1.0.0%2Bbuild.5.tar.gz", e.read, nil, map[string]string{"If-None-Match": etag}); res.status != http.StatusNotModified {
		t.Errorf("conditional download: %d", res.status)
	}
}

func TestUpstreamRedirect(t *testing.T) {
	e := newEnv(t, options{upstreamMode: pub.UpstreamRedirect})
	e.mustPublish("foo", "1.0.0")

	redirected := map[string]string{
		"/api/packages/http":                   "https://pub.dev/api/packages/http",
		"/api/packages/http/versions/1.2.0":    "https://pub.dev/api/packages/http/versions/1.2.0",
		"/packages/http/versions/1.2.0.tar.gz": "https://pub.dev/packages/http/versions/1.2.0.tar.gz",
		"/packages/http.json":                  "https://pub.dev/packages/http.json",
	}
	for path, want := range redirected {
		res := e.get(path, e.read)
		if res.status != http.StatusFound || res.header.Get("Location") != want {
			t.Errorf("GET %s: %d to %q, want 302 to %q", path, res.status, res.header.Get("Location"), want)
		}
	}

	// A package hosted here is never sent upstream, even for a missing
	// version: its name belongs to this server.
	for _, path := range []string{"/api/packages/foo/versions/9.9.9", "/packages/foo/versions/9.9.9.tar.gz"} {
		if res := e.get(path, e.read); res.status != 404 {
			t.Errorf("GET %s: %d, want 404", path, res.status)
		}
	}
	if res := e.get("/api/packages/foo", e.read); res.status != 200 {
		t.Errorf("hosted package: %d", res.status)
	}
	// Access control comes first: no token, no redirect.
	if res := e.get("/api/packages/http", ""); res.status != 401 {
		t.Errorf("unauthenticated request for an upstream package: %d", res.status)
	}
	// The publish flow never involves upstream (unpub issues #13 and #61).
	if res := e.get("/api/packages/versions/new", e.publish); res.status != 200 {
		t.Errorf("starting a publish: %d", res.status)
	}
}

func TestPublicURLWithPathPrefix(t *testing.T) {
	const public = "https://example.com/prefix/pub"
	e := newEnv(t, options{publicURL: public})

	// Every generated URL is built on the public URL.
	start := e.get("/api/packages/versions/new", e.publish)
	if got := start.json["url"]; got != public+"/api/packages/versions/newUpload" {
		t.Fatalf("upload url = %v", got)
	}
	body, ct := multipartBody("file", archivetest.Package("foo", "1.0.0"))
	upload := e.do("POST", e.rewrite(start.json["url"].(string), public), e.publish, body, map[string]string{"Content-Type": ct})
	location := upload.header.Get("Location")
	if upload.status != http.StatusNoContent || !strings.HasPrefix(location, public+"/api/packages/versions/newUploadFinish?upload_id=") {
		t.Fatalf("upload: %d, Location %q", upload.status, location)
	}
	if res := e.get(e.rewrite(location, public), e.publish); res.status != 200 {
		t.Fatalf("finalize: %d %s", res.status, res.raw)
	}

	// The API answers under the prefix and, for a proxy that strips it,
	// without it.
	for _, path := range []string{"/prefix/pub/api/packages/foo", "/api/packages/foo"} {
		list := e.get(path, e.read)
		latest, _ := list.json["latest"].(map[string]any)
		archive, _ := latest["archive_url"].(string)
		if list.status != 200 || archive != public+"/packages/foo/versions/1.0.0.tar.gz" {
			t.Fatalf("GET %s: %d, archive_url %q", path, list.status, archive)
		}
		if dl := e.get(e.rewrite(archive, public), e.read); dl.status != 200 {
			t.Errorf("download through %s: %d", archive, dl.status)
		}
	}

	missing := e.get("/api/packages/nope", "")
	if !strings.Contains(missing.header.Get("WWW-Authenticate"), "dart pub token add "+public) {
		t.Errorf("WWW-Authenticate = %q", missing.header.Get("WWW-Authenticate"))
	}
}

func TestCleanUploads(t *testing.T) {
	e := newEnv(t, options{})
	e.mustPublish("foo", "1.0.0") // leaves a "done" upload record
	_, abandoned := e.startUpload(e.publish, archivetest.Package("bar", "1.0.0"))
	if n := e.archivesOnDisk(); n != 2 {
		t.Fatalf("%d archives on disk, want 2", n)
	}

	// Too young to clean.
	if n, err := e.registry.CleanUploads(t.Context(), time.Hour); err != nil || n != 0 {
		t.Fatalf("CleanUploads = %d, %v; want 0", n, err)
	}

	*e.now = e.now.Add(2 * time.Hour)
	_, fresh := e.startUpload(e.publish, archivetest.Package("baz", "1.0.0"))
	n, err := e.registry.CleanUploads(t.Context(), time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("CleanUploads = %d, %v; want 2", n, err)
	}

	// The published archive stays, the abandoned one is gone, the fresh
	// upload is untouched.
	if n := e.archivesOnDisk(); n != 2 {
		t.Errorf("%d archives on disk after cleaning, want 2", n)
	}
	if dl := e.get("/packages/foo/versions/1.0.0.tar.gz", e.read); dl.status != 200 {
		t.Errorf("published archive after cleaning: %d", dl.status)
	}
	if res := e.get(abandoned, e.publish); res.status != 400 || res.errCode() != "upload_not_found" {
		t.Errorf("finalizing a cleaned upload: %d %s", res.status, res.raw)
	}
	if res := e.get(fresh, e.publish); res.status != 200 {
		t.Errorf("finalizing a fresh upload after cleaning: %d %s", res.status, res.raw)
	}
}

func TestInternalErrorsDoNotLeak(t *testing.T) {
	e := newEnv(t, options{readMode: access.ReadPublic})
	e.mustPublish("foo", "1.0.0")
	e.meta.Close()

	res := e.get("/api/packages/foo", "")
	if res.status != 500 || res.errCode() != "internal_error" {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	if strings.Contains(string(res.raw), "sql") || strings.Contains(string(res.raw), "closed") {
		t.Errorf("the response exposes the cause: %s", res.raw)
	}
	id := res.header.Get("X-Request-Id")
	if id == "" || !strings.Contains(res.errMessage(), id) {
		t.Errorf("the response does not carry the request ID: %s", res.raw)
	}
	if !strings.Contains(e.logs.String(), "request failed") {
		t.Error("the failure was not logged")
	}
}

func TestClientDisconnectDuringUploadLeavesNothing(t *testing.T) {
	e := newEnv(t, options{maxArchive: 8 << 20})

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	ctx, cancel := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.url+"/api/packages/versions/newUpload", pr)
	req.Header.Set("Authorization", "Bearer "+e.publish)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()

	fw, _ := mw.CreateFormFile("file", "package.tar.gz")
	fw.Write(bytes.Repeat([]byte("a"), 256<<10))
	cancel() // the client goes away mid-upload
	pw.CloseWithError(io.ErrClosedPipe)
	<-done

	deadline := time.Now().Add(5 * time.Second)
	for {
		tmp, _ := filepath.Glob(filepath.Join(e.blobDir, ".tmp", "*"))
		if e.archivesOnDisk() == 0 && len(tmp) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("leftovers after an aborted upload: %d archives, %d temporary files", e.archivesOnDisk(), len(tmp))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
