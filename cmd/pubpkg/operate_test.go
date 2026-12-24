package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
)

// received is what a test webhook receiver was sent.
type received struct {
	mu     sync.Mutex
	events []map[string]any
	bad    int // deliveries whose signature did not match
}

func (r *received) types() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.events {
		out = append(out, e["event"].(string)+" "+e["package"].(string))
	}
	return out
}

func (r *received) waitFor(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := r.types(); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d webhook deliveries arrived, want %d: %v", len(r.types()), n, r.types())
	return nil
}

// TestOperating runs a server the way an operator would, with metrics, a
// rate limit and a webhook, then manages what was published from the
// command line and takes the data through a backup and a restore.
func TestOperating(t *testing.T) {
	const secret = "webhook-test-secret"
	hooked := &received{}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		hooked.mu.Lock()
		defer hooked.mu.Unlock()
		if r.Header.Get("X-Pubpkg-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			hooked.bad++
		}
		var e map[string]any
		if json.Unmarshal(body, &e) == nil {
			hooked.events = append(hooked.events, e)
		}
	}))
	defer receiver.Close()

	// A free port for the metrics listener.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsAddr := probe.Addr().String()
	probe.Close()

	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "pubpkg.yaml")
	cfg := "webhooks:\n  - url: " + receiver.URL + "\n    secret: " + secret + "\n" +
		"metrics:\n  addr: " + metricsAddr + "\n" +
		"server:\n  rate_limit:\n    requests_per_minute: 6000\n"
	if err := os.WriteFile(cfgFile, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"PUBPKG_CONFIG":        cfgFile,
		"PUBPKG_DATABASE_PATH": filepath.Join(dir, "data", "pubpkg.db"),
		"PUBPKG_STORAGE_PATH":  filepath.Join(dir, "data", "blobs"),
	}
	env := mapEnv(vars)
	pubpkg := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &o, &e, env, nil)
		return code, o.String(), e.String()
	}
	ok := func(args ...string) string {
		t.Helper()
		code, stdout, stderr := pubpkg(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr)
		}
		return stdout + stderr
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	addrc := make(chan net.Addr, 1)
	var logs, serveErr lockedBuffer
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, []string{"serve", "--addr", "127.0.0.1:0"}, nil, &logs, &serveErr, env, func(a net.Addr) { addrc <- a })
	}()
	var base string
	select {
	case a := <-addrc:
		base = "http://" + a.String()
	case code := <-exit:
		t.Fatalf("serve exited with %d: %s %s", code, logs.String(), serveErr.String())
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not start listening")
	}

	code, token, stderr := pubpkg("token", "create", "--name", "ci", "--owner", "dev@example.com", "--scope", "publish")
	if code != 0 {
		t.Fatalf("token create: %s", stderr)
	}
	token = strings.TrimSpace(token)
	call := func(method, url string, body io.Reader, contentType string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, url, body)
		req.Header.Set("Authorization", "Bearer "+token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		res, err := http.DefaultTransport.RoundTrip(req) // no redirects followed
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res, raw
	}
	publish := func(name, version string) (int, string) {
		t.Helper()
		res, raw := call("GET", base+"/api/packages/versions/new", nil, "")
		var start struct{ URL string }
		if err := json.Unmarshal(raw, &start); err != nil || res.StatusCode != 200 {
			t.Fatalf("starting an upload: %d %s", res.StatusCode, raw)
		}
		var form bytes.Buffer
		mw := multipart.NewWriter(&form)
		part, _ := mw.CreateFormFile("file", "package.tar.gz")
		part.Write(archivetest.Package(name, version))
		mw.Close()
		res, raw = call("POST", start.URL, &form, mw.FormDataContentType())
		if res.StatusCode != http.StatusNoContent {
			t.Fatalf("uploading: %d %s", res.StatusCode, raw)
		}
		res, raw = call("GET", res.Header.Get("Location"), nil, "")
		return res.StatusCode, string(raw)
	}
	for _, v := range []string{"1.0.0", "1.1.0", "2.0.0"} {
		if code, body := publish("acme_ui", v); code != 200 {
			t.Fatalf("publishing acme_ui %s: %d %s", v, code, body)
		}
	}
	if code, body := publish("acme_old", "0.1.0"); code != 200 {
		t.Fatalf("publishing acme_old: %d %s", code, body)
	}
	hooked.waitFor(t, 4)

	listing := func(name string) (int, map[string]any) {
		t.Helper()
		res, raw := call("GET", base+"/api/packages/"+name, nil, "")
		var out map[string]any
		json.Unmarshal(raw, &out)
		return res.StatusCode, out
	}
	versionEntry := func(l map[string]any, version string) map[string]any {
		for _, v := range l["versions"].([]any) {
			if m := v.(map[string]any); m["version"] == version {
				return m
			}
		}
		return nil
	}

	// Retract and take it back.
	if out := ok("package", "retract", "acme_ui", "2.0.0"); !strings.Contains(out, "Retracted acme_ui 2.0.0") {
		t.Errorf("retract: %q", out)
	}
	_, l := listing("acme_ui")
	if e := versionEntry(l, "2.0.0"); e == nil || e["retracted"] != true {
		t.Errorf("after retracting, the listing has %v", e)
	}
	if latest := l["latest"].(map[string]any)["version"]; latest != "1.1.0" {
		t.Errorf("latest after retracting 2.0.0 = %v, want 1.1.0", latest)
	}
	ok("package", "retract", "--undo", "acme_ui", "2.0.0")
	_, l = listing("acme_ui")
	if e := versionEntry(l, "2.0.0"); e == nil || e["retracted"] == true {
		t.Errorf("after restoring, the listing has %v", e)
	}
	if code, _, stderr := pubpkg("package", "retract", "acme_ui", "9.9.9"); code == 0 || !strings.Contains(stderr, "9.9.9") {
		t.Errorf("retracting a version that does not exist: %d %q", code, stderr)
	}

	// Discontinue.
	if out := ok("package", "discontinue", "--replaced-by", "acme_ui", "acme_old"); !strings.Contains(out, "replaced by acme_ui") {
		t.Errorf("discontinue: %q", out)
	}
	if _, l := listing("acme_old"); l["isDiscontinued"] != true || l["replacedBy"] != "acme_ui" {
		t.Errorf("a discontinued package is listed as %v", l)
	}

	// A backup made while the server runs.
	backupFile := filepath.Join(dir, "backup.tar")
	if out := ok("backup", backupFile); !strings.Contains(out, "the database and 4 archive(s)") {
		t.Errorf("backup: %q", out)
	}
	if code, _, stderr := pubpkg("backup", backupFile); code == 0 || !strings.Contains(stderr, "exists") {
		t.Errorf("a backup over an existing file: %d %q", code, stderr)
	}
	// Windows has no permission bits to check.
	if st, err := os.Stat(backupFile); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o600) {
		t.Errorf("the backup file: %v, %v", st, err)
	}

	// Delete a version, then a package.
	if code, _, stderr := pubpkg("package", "delete", "acme_ui", "1.0.0"); code != 2 || !strings.Contains(stderr, "--yes") {
		t.Errorf("delete without --yes: %d %q", code, stderr)
	}
	if out := ok("package", "delete", "--yes", "acme_ui", "1.0.0"); !strings.Contains(out, "cannot be published again") {
		t.Errorf("delete version: %q", out)
	}
	if _, l := listing("acme_ui"); versionEntry(l, "1.0.0") != nil {
		t.Error("the deleted version is still listed")
	}
	if res, _ := call("GET", base+"/packages/acme_ui/versions/1.0.0.tar.gz", nil, ""); res.StatusCode != 404 {
		t.Errorf("downloading the deleted version: %d", res.StatusCode)
	}
	if code, body := publish("acme_ui", "1.0.0"); code != 400 || !strings.Contains(body, "deleted") {
		t.Errorf("publishing a deleted version again: %d %s", code, body)
	}
	if out := ok("package", "delete", "--yes", "acme_old"); !strings.Contains(out, "Deleted package acme_old with 1 version(s)") {
		t.Errorf("delete package: %q", out)
	}
	if code, _ := listing("acme_old"); code != 404 {
		t.Errorf("the deleted package is listed: %d", code)
	}

	// Every change was told to the webhook, signed, including those made
	// from the command line.
	got := hooked.waitFor(t, 9)
	want := []string{
		"package.published acme_ui", "package.published acme_ui", "package.published acme_ui", "package.published acme_old",
		"version.retracted acme_ui", "version.restored acme_ui", "package.discontinued acme_old",
		"version.deleted acme_ui", "package.deleted acme_old",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("webhook deliveries:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if hooked.bad != 0 {
		t.Errorf("%d deliveries had a wrong signature", hooked.bad)
	}

	// Metrics, on their own listener and not on the public one.
	res, err := http.Get("http://" + metricsAddr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	for _, want := range []string{
		"pubpkg_versions_published_total 4",
		`pubpkg_webhook_deliveries_total{result="delivered"} 4`, // those the server sent itself
		`pubpkg_http_requests_total{code="200",method="GET",route="GET /api/packages/{package}"}`,
		"pubpkg_packages 1",
		"pubpkg_build_info",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the metrics lack %s", want)
		}
	}
	if strings.Contains(string(raw), "acme_ui") {
		t.Error("the metrics name a package")
	}
	if res, _ := call("GET", base+"/metrics", nil, ""); res.StatusCode != 404 {
		t.Errorf("/metrics on the public listener: %d", res.StatusCode)
	}

	cancel()
	select {
	case <-exit:
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not stop")
	}

	// Restore refuses to write over data.
	if code, _, stderr := pubpkg("restore", backupFile); code == 0 || !strings.Contains(stderr, "does not overwrite") {
		t.Errorf("restore over a database: %d %q", code, stderr)
	}
	// Into an empty place it brings back what the backup held, including
	// what was deleted afterwards.
	vars["PUBPKG_DATABASE_PATH"] = filepath.Join(dir, "restored", "pubpkg.db")
	if code, _, stderr := pubpkg("restore", backupFile); code == 0 || !strings.Contains(stderr, "not empty") {
		t.Errorf("restore into storage that holds data: %d %q", code, stderr)
	}
	if _, err := os.Stat(vars["PUBPKG_DATABASE_PATH"]); err == nil {
		t.Error("a refused restore left a database behind")
	}
	vars["PUBPKG_STORAGE_PATH"] = filepath.Join(dir, "restored", "blobs")
	if out := ok("restore", backupFile); !strings.Contains(out, "Restored the database and 4 archive(s)") || strings.Contains(out, "Warning") {
		t.Errorf("restore: %q", out)
	}
	if out := ok("token", "list"); !strings.Contains(out, "dev@example.com") {
		t.Errorf("tokens after the restore: %q", out)
	}
	// The restored data serves: the package deleted after the backup is back.
	if out := ok("package", "delete", "--yes", "acme_old"); !strings.Contains(out, "1 version(s)") {
		t.Errorf("the restored package: %q", out)
	}

	// Something that is not a backup is refused.
	junk := filepath.Join(dir, "junk.tar")
	os.WriteFile(junk, []byte("not a tar file at all"), 0o600)
	vars["PUBPKG_DATABASE_PATH"], vars["PUBPKG_STORAGE_PATH"] = filepath.Join(dir, "third", "pubpkg.db"), filepath.Join(dir, "third", "blobs")
	if code, _, stderr := pubpkg("restore", junk); code == 0 || !strings.Contains(stderr, "not a file made by") {
		t.Errorf("restoring junk: %d %q", code, stderr)
	}
}
