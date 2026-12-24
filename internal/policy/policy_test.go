package policy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func publish(mutate func(*Publish)) Publish {
	p := Publish{
		Package: "acme_core", Version: "1.0.0", Uploader: "dev@example.com",
		Pubspec: json.RawMessage(`{"name":"acme_core","version":"1.0.0"}`), SelfURL: "https://pub.example.com/",
	}
	if mutate != nil {
		mutate(&p)
	}
	return p
}

func deps(t *testing.T, yamlAsJSON string) func(*Publish) {
	t.Helper()
	if !json.Valid([]byte(yamlAsJSON)) {
		t.Fatalf("test data is not JSON: %s", yamlAsJSON)
	}
	return func(p *Publish) {
		p.Pubspec = json.RawMessage(`{"name":"acme_core","version":"1.0.0","dependencies":` + yamlAsJSON + `}`)
	}
}

func TestRules(t *testing.T) {
	cases := []struct {
		name     string
		rules    Rules
		publish  Publish
		wantCode string // "" means allowed
		wantText string
	}{
		{"no rules", Rules{}, publish(nil), "", ""},

		{"name matches", Rules{NamePattern: regexp.MustCompile(`^acme_[a-z0-9_]+$`)}, publish(nil), "", ""},
		{"name does not match", Rules{NamePattern: regexp.MustCompile(`^acme_[a-z0-9_]+$`)},
			publish(func(p *Publish) { p.Package = "other" }), "name_not_allowed", `"other"`},

		{"uploader domain allowed", Rules{UploaderDomains: []string{"example.com", "example.org"}}, publish(nil), "", ""},
		{"uploader domain in another case", Rules{UploaderDomains: []string{"example.com"}},
			publish(func(p *Publish) { p.Uploader = "dev@EXAMPLE.com" }), "", ""},
		{"uploader domain refused", Rules{UploaderDomains: []string{"example.com"}},
			publish(func(p *Publish) { p.Uploader = "dev@contractor.net" }), "uploader_not_allowed", "example.com"},
		{"a lookalike domain is refused", Rules{UploaderDomains: []string{"example.com"}},
			publish(func(p *Publish) { p.Uploader = "dev@notexample.com" }), "uploader_not_allowed", ""},
		{"a subdomain is a different domain", Rules{UploaderDomains: []string{"example.com"}},
			publish(func(p *Publish) { p.Uploader = "dev@mail.example.com" }), "uploader_not_allowed", ""},
		{"an uploader without a domain is refused", Rules{UploaderDomains: []string{"example.com"}},
			publish(func(p *Publish) { p.Uploader = "ci-bot" }), "uploader_not_allowed", ""},

		{"pre-release of a protected package", Rules{NoPreRelease: []string{"acme_*"}},
			publish(func(p *Publish) { p.Version, p.PreRelease = "2.0.0-beta.1", true }), "prerelease_not_allowed", "2.0.0-beta.1"},
		{"stable release of a protected package", Rules{NoPreRelease: []string{"acme_*"}}, publish(nil), "", ""},
		{"pre-release of an unprotected package", Rules{NoPreRelease: []string{"billing_*"}},
			publish(func(p *Publish) { p.Version, p.PreRelease = "2.0.0-beta.1", true }), "", ""},

		{"git dependency refused", Rules{ForbidGitDependencies: true},
			publish(deps(t, `{"http":"^1.0.0","tool":{"git":"https://github.com/x/tool.git"}}`)), "dependency_not_allowed", `"tool"`},
		{"git dependency in map form refused", Rules{ForbidGitDependencies: true},
			publish(deps(t, `{"tool":{"git":{"url":"https://github.com/x/tool.git","ref":"main"}}}`)), "dependency_not_allowed", "git"},
		{"git dependency allowed when not forbidden", Rules{ForbidPathDependencies: true},
			publish(deps(t, `{"tool":{"git":"https://github.com/x/tool.git"}}`)), "", ""},
		{"path dependency refused", Rules{ForbidPathDependencies: true},
			publish(deps(t, `{"local":{"path":"../local"}}`)), "dependency_not_allowed", "local path"},
		{"no dependencies at all", Rules{ForbidGitDependencies: true, ForbidPathDependencies: true}, publish(nil), "", ""},
		{"null dependencies", Rules{ForbidGitDependencies: true}, publish(deps(t, `null`)), "", ""},
		{"a null constraint", Rules{ForbidGitDependencies: true, AllowedDependencyHosts: []string{"https://pub.dev"}},
			publish(deps(t, `{"http":null}`)), "", ""},

		{"pub.dev allowed by the list", Rules{AllowedDependencyHosts: []string{"https://pub.dev"}},
			publish(deps(t, `{"http":"^1.0.0","path":{"version":"^1.9.0"}}`)), "", ""},
		{"pub.dev not on the list", Rules{AllowedDependencyHosts: []string{"https://mirror.example.com"}},
			publish(deps(t, `{"http":"^1.0.0"}`)), "dependency_not_allowed", "https://pub.dev"},
		{"this server is always allowed", Rules{AllowedDependencyHosts: []string{"https://mirror.example.com"}},
			publish(deps(t, `{"acme_ui":{"hosted":"https://pub.example.com","version":"^1.0.0"}}`)), "", ""},
		{"this server, map form and trailing slash", Rules{AllowedDependencyHosts: []string{"https://mirror.example.com"}},
			publish(deps(t, `{"acme_ui":{"hosted":{"name":"acme_ui","url":"HTTPS://Pub.Example.com/"},"version":"^1.0.0"}}`)), "", ""},
		{"another private server", Rules{AllowedDependencyHosts: []string{"https://pub.dev"}},
			publish(deps(t, `{"x":{"hosted":"https://evil.example.net","version":"any"}}`)), "dependency_not_allowed", "https://evil.example.net"},
		{"a host that only starts like an allowed one", Rules{AllowedDependencyHosts: []string{"https://pub.dev"}},
			publish(deps(t, `{"x":{"hosted":"https://pub.dev.evil.net","version":"any"}}`)), "dependency_not_allowed", ""},
		{"sdk dependencies have no host", Rules{AllowedDependencyHosts: []string{"https://mirror.example.com"}},
			publish(deps(t, `{"flutter":{"sdk":"flutter"}}`)), "", ""},
		{"git is not a host question", Rules{AllowedDependencyHosts: []string{"https://pub.dev"}},
			publish(deps(t, `{"tool":{"git":"https://github.com/x/tool.git"}}`)), "", ""},

		// The first offending dependency in name order is reported, so the
		// message does not change between attempts.
		{"reports dependencies in a stable order", Rules{ForbidGitDependencies: true},
			publish(deps(t, `{"zeta":{"git":"z"},"alpha":{"git":"a"},"mid":{"git":"m"}}`)), "dependency_not_allowed", `"alpha"`},

		{"unreadable dependencies do not pass", Rules{ForbidGitDependencies: true},
			publish(func(p *Publish) { p.Pubspec = json.RawMessage(`{"dependencies":[1,2]}`) }), "invalid_pubspec", ""},
	}
	for _, c := range cases {
		err := c.rules.Check(c.publish)
		var v *Violation
		switch {
		case c.wantCode == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.wantCode != "" && !errors.As(err, &v):
			t.Errorf("%s: error = %v, want a violation with code %s", c.name, err, c.wantCode)
		case c.wantCode != "" && (v.Code != c.wantCode || !strings.Contains(v.Message, c.wantText)):
			t.Errorf("%s: got %s %q, want %s mentioning %q", c.name, v.Code, v.Message, c.wantCode, c.wantText)
		}
	}
	if err := (*Rules)(nil).Check(publish(nil)); err != nil {
		t.Errorf("nil rules refused: %v", err)
	}
}

func TestUpstreamExists(t *testing.T) {
	var gotPath, gotAccept string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAccept = r.URL.Path, r.Header.Get("Accept")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	u := &Upstream{URL: srv.URL, Client: srv.Client()}

	if ok, err := u.Exists(t.Context(), "http"); err != nil || !ok {
		t.Errorf("Exists = %v, %v", ok, err)
	}
	if gotPath != "/api/packages/http" || gotAccept != "application/vnd.pub.v2+json" {
		t.Errorf("request: %s, Accept %q", gotPath, gotAccept)
	}
	status = http.StatusNotFound
	if ok, err := u.Exists(t.Context(), "acme_core"); err != nil || ok {
		t.Errorf("Exists = %v, %v", ok, err)
	}
	// Anything else is "unknown", never "does not exist".
	for _, s := range []int{500, 502, 429, 403, 301} {
		status = s
		if ok, err := u.Exists(t.Context(), "x"); err == nil || ok {
			t.Errorf("status %d: Exists = %v, %v; want an error", s, ok, err)
		}
	}
	srv.Close()
	if ok, err := u.Exists(t.Context(), "x"); err == nil || ok {
		t.Errorf("unreachable upstream: Exists = %v, %v; want an error", ok, err)
	}
}

func TestWebhook(t *testing.T) {
	// The service's side of the conversation. A request that timed out is
	// still being handled when the test moves on, hence the lock.
	var (
		mu       sync.Mutex
		lastBody []byte
		lastSig  string
		status   = http.StatusOK
		answer   = ""
		delay    time.Duration
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastBody, lastSig = body, r.Header.Get(SignatureHeader)
		wait, code, text := delay, status, answer
		mu.Unlock()
		time.Sleep(wait)
		w.WriteHeader(code)
		io.WriteString(w, text)
	}))
	defer srv.Close()
	respond := func(code int, text string, wait time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		status, answer, delay = code, text, wait
	}
	received := func() ([]byte, string) {
		mu.Lock()
		defer mu.Unlock()
		return lastBody, lastSig
	}
	w := &Webhook{URL: srv.URL, Secret: "s3cret", Client: &http.Client{Timeout: 200 * time.Millisecond}}
	p := publish(func(p *Publish) { p.NewPackage, p.ArchiveSHA256, p.ArchiveSize = true, "abc", 42 })

	if err := w.Check(t.Context(), p); err != nil {
		t.Fatalf("allowed publish: %v", err)
	}
	gotBody, gotSig := received()
	var sent map[string]any
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{
		"event": "publish", "package": "acme_core", "version": "1.0.0", "uploader": "dev@example.com",
		"new_package": true, "archive_sha256": "abc", "archive_size": float64(42),
	} {
		if sent[key] != want {
			t.Errorf("payload %s = %v, want %v", key, sent[key], want)
		}
	}
	if spec, _ := sent["pubspec"].(map[string]any); spec["name"] != "acme_core" {
		t.Errorf("payload pubspec = %v", sent["pubspec"])
	}
	// The receiver can verify the signature with the shared secret.
	if gotSig != Sign("s3cret", gotBody) || !strings.HasPrefix(gotSig, "sha256=") || len(gotSig) != 7+64 {
		t.Errorf("signature = %q", gotSig)
	}
	if gotSig == Sign("other", gotBody) {
		t.Error("the signature does not depend on the secret")
	}

	refusals := []struct {
		status  int
		answer  string
		wantMsg string
	}{
		{200, `{"allow":false,"message":"Needs a ticket number in the changelog."}`, "Needs a ticket number"},
		{200, `{"allow":false}`, "refused the package"},
		{403, `{"message":"Frozen for the release."}`, "Frozen for the release."},
		{422, `not json`, "refused the package"},
		{400, `{"message":"` + strings.Repeat("x", 5000) + `"}`, strings.Repeat("x", 1000)},
	}
	for _, c := range refusals {
		respond(c.status, c.answer, 0)
		err := w.Check(t.Context(), p)
		var v *Violation
		if !errors.As(err, &v) || v.Code != "rejected_by_webhook" || !strings.Contains(v.Message, c.wantMsg) || len(v.Message) > 1000 {
			t.Errorf("%d %.40s: error = %v", c.status, c.answer, err)
		}
	}

	allowed := []struct {
		status int
		answer string
	}{{200, ""}, {204, ""}, {200, `{"allow":true}`}, {200, `{}`}, {200, `ok`}, {200, `{"message":"fine"}`}}
	for _, c := range allowed {
		respond(c.status, c.answer, 0)
		if err := w.Check(t.Context(), p); err != nil {
			t.Errorf("%d %q: %v", c.status, c.answer, err)
		}
	}

	// When the service cannot answer, that is an error and not a refusal
	// by the service, and never an approval.
	failures := map[string]func(){
		"server error": func() { respond(500, `{"allow":true}`, 0) },
		"bad gateway":  func() { respond(502, "", 0) },
		"timeout":      func() { respond(200, "", time.Second) },
	}
	for name, set := range failures {
		set()
		err := w.Check(t.Context(), p)
		var v *Violation
		if err == nil || errors.As(err, &v) {
			t.Errorf("%s: error = %v; want a failure that is not a violation", name, err)
		}
	}

	// Without a secret there is no signature header.
	respond(200, "", 0)
	w.Secret = ""
	err := w.Check(t.Context(), p)
	if _, sig := received(); err != nil || sig != "" {
		t.Errorf("unsigned call: %v, signature %q", err, sig)
	}
}

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://pub.dev":              "https://pub.dev",
		"https://pub.dev/":             "https://pub.dev",
		"HTTPS://Pub.Dev":              "https://pub.dev",
		" https://example.com/pub/ ":   "https://example.com/pub",
		"https://example.com:8443/pub": "https://example.com:8443/pub",
		"not a url":                    "not a url",
	} {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}
