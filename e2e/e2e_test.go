//go:build e2e

// Package e2e drives the real pubpkg binary with the real dart client.
//
// Run it with "make e2e". It needs the dart command on PATH and is skipped
// without it. The client runs with its own home directory and package cache,
// so the tokens and packages of whoever runs the suite are never touched.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	binary   string // the built pubpkg
	dartPath string
)

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	var err error
	if dartPath, err = exec.LookPath("dart"); err != nil {
		fmt.Println("e2e: the dart command was not found; skipping")
		return 0
	}
	dir, err := os.MkdirTemp("", "pubpkg-e2e-")
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer os.RemoveAll(dir)

	binary = filepath.Join(dir, "pubpkg")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, "../cmd/pubpkg")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Printf("e2e: building pubpkg: %v\n%s", err, out)
		return 1
	}
	return m.Run()
}

// ---- the server ----

type server struct {
	t    *testing.T
	url  string // where it listens
	env  []string
	logs *lockedBuffer
	// stop shuts the server down and waits for it. It may be called more
	// than once.
	stop func()
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startServer runs "pubpkg serve" on a free port with its own data directory.
// settings are PUBPKG_* variables without the prefix.
func startServer(t *testing.T, settings map[string]string) *server {
	t.Helper()
	return startServerIn(t, t.TempDir(), settings)
}

// serverEnv is the environment of a pubpkg command that works on the data
// directory given. Unless a test says otherwise the server answers for its
// own packages only, so that no test reaches pub.dev by accident.
func serverEnv(data string, settings map[string]string) []string {
	env := []string{
		"PUBPKG_DATABASE_PATH=" + filepath.Join(data, "pubpkg.db"),
		"PUBPKG_STORAGE_PATH=" + filepath.Join(data, "blobs"),
		"PUBPKG_LOG_FORMAT=json",
		// For the programs the server starts itself, when it generates
		// documentation.
		"PATH=" + os.Getenv("PATH"),
	}
	if _, ok := settings["UPSTREAM_MODE"]; !ok {
		env = append(env, "PUBPKG_UPSTREAM_MODE=off")
	}
	for k, v := range settings {
		env = append(env, "PUBPKG_"+k+"="+v)
	}
	return env
}

// startServerIn is startServer with a data directory of the caller's, which
// lets a test stop a server and start another on what it left.
func startServerIn(t *testing.T, data string, settings map[string]string) *server {
	t.Helper()
	s := &server{t: t, logs: &lockedBuffer{}}
	// Nothing is inherited, so settings in the caller's environment cannot
	// change what is tested.
	s.env = serverEnv(data, settings)

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, binary, "serve", "--addr", "127.0.0.1:0")
	cmd.Env = s.env
	cmd.Stderr = s.logs
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	}
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	addr := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			s.logs.Write(append(sc.Bytes(), '\n'))
			var line struct{ Msg, Addr string }
			if json.Unmarshal(sc.Bytes(), &line) == nil && line.Msg == "pubpkg started" {
				addr <- line.Addr
			}
		}
	}()
	var once sync.Once
	s.stop = func() {
		once.Do(func() {
			cancel()
			<-done
			cmd.Wait()
		})
	}
	t.Cleanup(func() {
		s.stop()
		if t.Failed() {
			t.Logf("server log:\n%s", s.logs.String())
		}
	})

	select {
	case a := <-addr:
		s.url = "http://" + a
	case <-done:
		t.Fatalf("the server exited before it started:\n%s", s.logs.String())
	case <-time.After(20 * time.Second):
		t.Fatalf("the server did not start:\n%s", s.logs.String())
	}
	return s
}

// token creates an access token with the command line, as an operator would.
func (s *server) token(scope string) string {
	s.t.Helper()
	cmd := exec.Command(binary, "token", "create", "--name", "e2e", "--owner", scope+"@example.com", "--scope", scope)
	cmd.Env = s.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		s.t.Fatalf("token create: %v\n%s", err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// pubpkg runs a pubpkg command against the server's data, as an operator
// would on the machine it runs on, and returns its output and exit code.
func pubpkg(t *testing.T, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("pubpkg %v: %v\n%s", args, err, out)
		}
		return string(out), exit.ExitCode()
	}
	return string(out), 0
}

// ---- the dart client ----

// client is one developer's machine: a home directory and a package cache.
type client struct {
	t   *testing.T
	env []string
}

func newClient(t *testing.T) *client {
	t.Helper()
	home := t.TempDir()
	cache := filepath.Join(home, "pub-cache")
	replaced := map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"APPDATA":         filepath.Join(home, "AppData"),
		"LOCALAPPDATA":    filepath.Join(home, "LocalAppData"),
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"PUB_CACHE":       cache,
		"CI":              "true", // no analytics prompt
	}
	dropped := map[string]bool{"PUB_HOSTED_URL": true, "PUB_ENVIRONMENT": true}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if _, ok := replaced[name]; !ok && !dropped[name] {
			env = append(env, kv)
		}
	}
	for k, v := range replaced {
		env = append(env, k+"="+v)
	}
	return &client{t: t, env: env}
}

// dart runs the dart command in dir and returns its output and exit code.
func (c *client) dart(dir, stdin string, args ...string) (string, int) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, dartPath, args...)
	cmd.Dir = dir
	cmd.Env = c.env
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			c.t.Fatalf("dart %v: %v\n%s", args, err, out)
		}
		code = exit.ExitCode()
	}
	return string(out), code
}

func (c *client) addToken(hostedURL, token string) {
	c.t.Helper()
	if out, code := c.dart("", token+"\n", "pub", "token", "add", hostedURL); code != 0 {
		c.t.Fatalf("dart pub token add: exit %d\n%s", code, out)
	}
}

// writePackage creates a publishable package and returns its directory.
func (c *client) writePackage(name, version, hostedURL string, extra map[string]string) string {
	c.t.Helper()
	dir := filepath.Join(c.t.TempDir(), name)
	files := map[string]string{
		"pubspec.yaml": fmt.Sprintf(`name: %s
version: %s
description: A package used to test publishing to a private package repository.
repository: https://example.com/%s
publish_to: %s
environment:
  sdk: ^3.0.0
`, name, version, name, hostedURL),
		"README.md":             "# " + name + "\n\nA test package.\n",
		"CHANGELOG.md":          "## " + version + "\n\n- A release.\n",
		"LICENSE":               "Copyright (c) 2026 Example\n\nPermission is hereby granted, free of charge, to any person obtaining a copy of this software.\n",
		"lib/" + name + ".dart": fmt.Sprintf("/// The version of this package.\nconst String packageVersion = '%s';\n", version),
	}
	for k, v := range extra {
		files[k] = v
	}
	writeFiles(c.t, dir, files)
	return dir
}

func (c *client) publish(dir string) (string, int) {
	c.t.Helper()
	return c.dart(dir, "", "pub", "publish", "--force")
}

func (c *client) mustPublish(name, version, hostedURL string) {
	c.t.Helper()
	out, code := c.publish(c.writePackage(name, version, hostedURL, nil))
	if code != 0 || !strings.Contains(out, "Successfully uploaded "+name+" version "+version) {
		c.t.Fatalf("publishing %s %s: exit %d\n%s", name, version, code, out)
	}
}

// writeApp creates an application that depends on a hosted package and
// prints the version it got.
func (c *client) writeApp(dep, constraint, hostedURL string) string {
	c.t.Helper()
	dir := filepath.Join(c.t.TempDir(), "app")
	writeFiles(c.t, dir, map[string]string{
		"pubspec.yaml": fmt.Sprintf(`name: e2e_app
publish_to: none
environment:
  sdk: ^3.0.0
dependencies:
  %s:
    hosted: %s
    version: "%s"
`, dep, hostedURL, constraint),
		"bin/main.dart": fmt.Sprintf("import 'package:%s/%s.dart';\n\nvoid main() => print('got $packageVersion');\n", dep, dep),
	})
	return dir
}

// resolved runs "dart pub get" and the application, and returns the version
// of the dependency that was installed.
func (c *client) resolved(app string) string {
	c.t.Helper()
	if out, code := c.dart(app, "", "pub", "get"); code != 0 {
		c.t.Fatalf("dart pub get: exit %d\n%s", code, out)
	}
	out, code := c.dart(app, "", "run", "bin/main.dart")
	if code != 0 {
		c.t.Fatalf("dart run: exit %d\n%s", code, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "got "); ok {
			return v
		}
	}
	c.t.Fatalf("the application did not print a version:\n%s", out)
	return ""
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func wantOutput(t *testing.T, what, out string, substrings ...string) {
	t.Helper()
	for _, s := range substrings {
		if !strings.Contains(out, s) {
			t.Errorf("%s: the output does not contain %q:\n%s", what, s, out)
		}
	}
}

// ---- scenarios ----

// The whole life of a package on a private server: every step a team takes,
// and every mistake the client can report.
func TestPrivateRepository(t *testing.T) {
	s := startServer(t, nil)
	publishToken, readToken := s.token("publish"), s.token("read")
	dev := newClient(t)
	pkg := dev.writePackage("e2e_hello", "1.0.0", s.url, nil)

	// Without a token the client is told exactly what to do
	// (unpub issues #48, #49, #55, #74, #77, #84).
	out, code := dev.publish(pkg)
	if code == 0 {
		t.Fatalf("publishing without a token succeeded:\n%s", out)
	}
	wantOutput(t, "publish without a token", out, "dart pub token add "+s.url, "Ask your administrator for a token")

	dev.addToken(s.url, publishToken)
	out, code = dev.publish(pkg)
	if code != 0 {
		t.Fatalf("publish: exit %d\n%s", code, out)
	}
	wantOutput(t, "publish", out, "Successfully uploaded e2e_hello version 1.0.0.")

	// A version can never be replaced (unpub issue #16).
	out, code = dev.publish(pkg)
	if code == 0 {
		t.Errorf("publishing the same version twice succeeded:\n%s", out)
	}
	wantOutput(t, "second publish", out, "Version 1.0.0 of package e2e_hello already exists")

	// A different machine with a read token installs it.
	reader := newClient(t)
	app := reader.writeApp("e2e_hello", "^1.0.0", s.url)
	out, code = reader.dart(app, "", "pub", "get")
	if code == 0 {
		t.Fatalf("pub get without a token succeeded:\n%s", out)
	}
	wantOutput(t, "pub get without a token", out, "dart pub token add "+s.url)

	reader.addToken(s.url, readToken)
	if got := reader.resolved(app); got != "1.0.0" {
		t.Errorf("installed version %s, want 1.0.0", got)
	}
	// The lock file records the checksum the server reported.
	lock, _ := os.ReadFile(filepath.Join(app, "pubspec.lock"))
	wantOutput(t, "pubspec.lock", string(lock), "sha256:", `url: "`+s.url+`"`)

	// A read token cannot publish, and the client keeps the token.
	out, code = reader.publish(reader.writePackage("e2e_other", "1.0.0", s.url, nil))
	if code == 0 {
		t.Errorf("publishing with a read token succeeded:\n%s", out)
	}
	wantOutput(t, "publish with a read token", out, "This token is not allowed to publish packages")
	if got := reader.resolved(app); got != "1.0.0" {
		t.Errorf("after a refused publish the read token no longer works")
	}

	// A wrong token is reported as such.
	stranger := newClient(t)
	stranger.addToken(s.url, "pubpkg_"+strings.Repeat("0", 64))
	out, code = stranger.dart(stranger.writeApp("e2e_hello", "^1.0.0", s.url), "", "pub", "get")
	if code == 0 {
		t.Errorf("pub get with a wrong token succeeded:\n%s", out)
	}
	wantOutput(t, "pub get with a wrong token", out, "not valid")
}

// Versions resolve the way pub.dev's would: the newest stable version that
// satisfies the constraint, pre-releases only on request.
func TestVersionResolution(t *testing.T) {
	s := startServer(t, nil)
	dev := newClient(t)
	dev.addToken(s.url, s.token("publish"))
	for _, v := range []string{"1.0.0", "1.10.0", "1.2.0", "2.0.0-dev.1", "1.10.1+build.7"} {
		dev.mustPublish("e2e_versions", v, s.url)
	}

	for constraint, want := range map[string]string{
		"^1.0.0":         "1.10.1+build.7",
		">=1.0.0 <1.5.0": "1.2.0",
		"1.10.0":         "1.10.0",
		"^2.0.0-dev.0":   "2.0.0-dev.1",
		"any":            "1.10.1+build.7",
	} {
		// A fresh machine each time, so every archive is downloaded.
		c := newClient(t)
		c.addToken(s.url, s.token("read"))
		if got := c.resolved(c.writeApp("e2e_versions", constraint, s.url)); got != want {
			t.Errorf("constraint %q installed %s, want %s", constraint, got, want)
		}
	}
}

// Uploads the server refuses are explained in the client's output
// (unpub issues #24, #25, #95 ended in a stack trace or nothing at all).
func TestRefusedUploads(t *testing.T) {
	s := startServer(t, map[string]string{"PUBLISH_MAX_ARCHIVE_SIZE": "20KiB"})
	dev := newClient(t)
	dev.addToken(s.url, s.token("publish"))

	// Incompressible content, so the archive is larger than the limit.
	var big strings.Builder
	seed := uint64(1)
	for big.Len() < 120_000 {
		seed = seed*6364136223846793005 + 1442695040888963407
		fmt.Fprintf(&big, "// %016x\n", seed)
	}
	out, code := dev.publish(dev.writePackage("e2e_big", "1.0.0", s.url, map[string]string{"lib/big.dart": big.String()}))
	if code == 0 {
		t.Errorf("an oversized publish succeeded:\n%s", out)
	}
	wantOutput(t, "oversized publish", out, "larger than the 20 KiB this server accepts")

	// The server still works, and a package under the limit is accepted.
	dev.mustPublish("e2e_small", "1.0.0", s.url)
}

func TestPublicRead(t *testing.T) {
	s := startServer(t, map[string]string{"AUTH_READ": "public"})
	dev := newClient(t)
	dev.addToken(s.url, s.token("publish"))
	dev.mustPublish("e2e_open", "1.0.0", s.url)

	anyone := newClient(t)
	if got := anyone.resolved(anyone.writeApp("e2e_open", "^1.0.0", s.url)); got != "1.0.0" {
		t.Errorf("installed version %s, want 1.0.0", got)
	}
	out, code := anyone.publish(anyone.writePackage("e2e_open", "1.1.0", s.url, nil))
	if code == 0 {
		t.Errorf("publishing without a token succeeded on a public-read server:\n%s", out)
	}
	wantOutput(t, "publish without a token", out, "dart pub token add "+s.url)
}

// proxy stands in for nginx, Caddy or a cloud load balancer.
func proxy(t *testing.T, rewrite func(pr *httputil.ProxyRequest)) *httptest.Server {
	t.Helper()
	p := httptest.NewUnstartedServer(&httputil.ReverseProxy{Rewrite: rewrite})
	t.Cleanup(p.Close)
	return p
}

func publishAndInstallThrough(t *testing.T, hostedURL string, s *server) {
	t.Helper()
	dev := newClient(t)
	dev.addToken(hostedURL, s.token("publish"))
	dev.mustPublish("e2e_proxied", "1.0.0", hostedURL)
	dev.mustPublish("e2e_proxied", "1.1.0+hotfix.1", hostedURL)

	reader := newClient(t)
	reader.addToken(hostedURL, s.token("read"))
	app := reader.writeApp("e2e_proxied", "^1.0.0", hostedURL)
	if got := reader.resolved(app); got != "1.1.0+hotfix.1" {
		t.Errorf("installed version %s, want 1.1.0+hotfix.1", got)
	}

	// Every URL the server hands out is the public one, never its own
	// address (unpub issues #33, #47, #64, #82).
	req, _ := http.NewRequest("GET", hostedURL+"/api/packages/e2e_proxied", nil)
	req.Header.Set("Authorization", "Bearer "+s.token("read"))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		t.Fatalf("listing through the proxy: %d %s", res.StatusCode, body)
	}
	if strings.Contains(string(body), s.url) {
		t.Errorf("the listing exposes the server's own address %s:\n%s", s.url, body)
	}
	var listing struct {
		Latest struct {
			ArchiveURL string `json:"archive_url"`
		} `json:"latest"`
	}
	json.Unmarshal(body, &listing)
	if want := hostedURL + "/packages/e2e_proxied/versions/1.1.0%2Bhotfix.1.tar.gz"; listing.Latest.ArchiveURL != want {
		t.Errorf("archive_url = %q, want %q", listing.Latest.ArchiveURL, want)
	}
}

// The server lives under a path of a shared host, the operator sets
// server.public_url, and the proxy passes paths through unchanged.
func TestBehindProxyWithPublicURL(t *testing.T) {
	var backend *url.URL
	p := proxy(t, func(pr *httputil.ProxyRequest) {
		pr.SetURL(backend)
		pr.Out.URL.Path, pr.Out.URL.RawPath = pr.In.URL.Path, pr.In.URL.RawPath
	})
	p.Start()
	hosted := p.URL + "/tools/pub"

	s := startServer(t, map[string]string{"SERVER_PUBLIC_URL": hosted})
	backend, _ = url.Parse(s.url)
	publishAndInstallThrough(t, hosted, s)
}

// The proxy strips the path prefix and describes the original request in
// forwarding headers; the server trusts them because the proxy is listed in
// server.trusted_proxies. Nothing about the public address is configured.
func TestBehindProxyWithForwardedHeaders(t *testing.T) {
	const prefix = "/tools/pub"
	var backend *url.URL
	p := proxy(t, func(pr *httputil.ProxyRequest) {
		pr.SetURL(backend)
		pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, prefix)
		pr.Out.URL.RawPath = strings.TrimPrefix(pr.In.URL.EscapedPath(), prefix)
		pr.SetXForwarded()
		pr.Out.Header.Set("X-Forwarded-Prefix", prefix)
	})
	p.Start()

	s := startServer(t, map[string]string{"SERVER_TRUSTED_PROXIES": "127.0.0.1,::1"})
	backend, _ = url.Parse(s.url)
	publishAndInstallThrough(t, p.URL+prefix, s)
}

// Forwarding headers from an address that is not a trusted proxy are
// ignored, so a client cannot make the server hand out URLs of its choosing.
func TestUntrustedForwardedHeadersAreIgnored(t *testing.T) {
	s := startServer(t, map[string]string{"AUTH_READ": "public"})
	dev := newClient(t)
	dev.addToken(s.url, s.token("publish"))
	dev.mustPublish("e2e_plain", "1.0.0", s.url)

	req, _ := http.NewRequest("GET", s.url+"/api/packages/e2e_plain", nil)
	req.Header.Set("X-Forwarded-Host", "evil.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Forwarded", "host=evil.example.com;proto=https")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || strings.Contains(string(body), "evil.example.com") || !strings.Contains(string(body), s.url+"/packages/") {
		t.Errorf("%d %s", res.StatusCode, body)
	}
}

// With upstream.mode set to redirect, one server URL serves private packages
// and sends the client to pub.dev for everything else.
func TestUpstreamRedirect(t *testing.T) {
	if os.Getenv("PUBPKG_E2E_OFFLINE") != "" {
		t.Skip("PUBPKG_E2E_OFFLINE is set; this test downloads a package from pub.dev")
	}
	s := startServer(t, map[string]string{"UPSTREAM_MODE": "redirect"})
	dev := newClient(t)
	dev.addToken(s.url, s.token("publish"))
	dev.mustPublish("e2e_mixed", "1.0.0", s.url)

	dir := filepath.Join(t.TempDir(), "app")
	writeFiles(t, dir, map[string]string{
		"pubspec.yaml": fmt.Sprintf(`name: e2e_app
publish_to: none
environment:
  sdk: ^3.0.0
dependencies:
  e2e_mixed:
    hosted: %[1]s
    version: ^1.0.0
  # A public package, asked of this server and redirected to pub.dev.
  path:
    hosted: %[1]s
    version: ^1.9.0
`, s.url),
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
}

// A Flutter project installs a private package with "flutter pub get".
func TestFlutterPubGet(t *testing.T) {
	flutter, err := exec.LookPath("flutter")
	if err != nil {
		t.Skip("the flutter command was not found")
	}
	if os.Getenv("PUBPKG_E2E_OFFLINE") != "" {
		t.Skip("PUBPKG_E2E_OFFLINE is set; this test downloads Flutter's own dependencies from pub.dev")
	}
	s := startServer(t, nil)
	dev := newClient(t)
	dev.addToken(s.url, s.token("publish"))
	dev.mustPublish("e2e_widgets", "1.0.0", s.url)

	dir := filepath.Join(t.TempDir(), "flutter_app")
	writeFiles(t, dir, map[string]string{
		"pubspec.yaml": fmt.Sprintf(`name: flutter_app
publish_to: none
environment:
  sdk: ^3.0.0
dependencies:
  flutter:
    sdk: flutter
  e2e_widgets:
    hosted: %s
    version: ^1.0.0
`, s.url),
		"lib/main.dart": "import 'package:e2e_widgets/e2e_widgets.dart';\n\nconst String v = packageVersion;\n",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, flutter, "pub", "get", "--suppress-analytics")
	cmd.Dir = dir
	cmd.Env = dev.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("flutter pub get: %v\n%s", err, out)
	}
	config, err := os.ReadFile(filepath.Join(dir, ".dart_tool", "package_config.json"))
	if err != nil {
		t.Fatalf("flutter pub get wrote no package configuration: %v\n%s", err, out)
	}
	wantOutput(t, "package_config.json", string(config), `"name": "e2e_widgets"`, "e2e_widgets-1.0.0")
}
