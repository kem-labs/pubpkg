//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- nginx ----

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// without skips a test that needs a tool this machine lacks. Where every
// tool is meant to be there (PUBPKG_E2E_ALL_TOOLS, set in CI), it fails
// the test instead, so that a missing tool cannot pass for a passing test.
func without(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("PUBPKG_E2E_ALL_TOOLS") != "" {
		t.Fatal(why)
	}
	t.Skip(why)
}

// startNginx runs a real nginx on port with the given server block body.
func startNginx(t *testing.T, port int, serverBlock string) {
	t.Helper()
	nginx, err := exec.LookPath("nginx")
	if err != nil {
		without(t, "the nginx command was not found")
	}
	dir := t.TempDir()
	conf := fmt.Sprintf(`worker_processes 1;
daemon off;
pid nginx.pid;
error_log error.log warn;
events { worker_connections 64; }
http {
    access_log off;
    client_body_temp_path body;
    proxy_temp_path proxy;
    fastcgi_temp_path fastcgi;
    uwsgi_temp_path uwsgi;
    scgi_temp_path scgi;
    server {
        listen 127.0.0.1:%d;
%s
    }
}
`, port, serverBlock)
	confPath := filepath.Join(dir, "nginx.conf")
	if err := os.WriteFile(confPath, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, nginx, "-p", dir, "-c", confPath, "-e", filepath.Join(dir, "error.log"))
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		cmd.Wait()
		if t.Failed() {
			errLog, _ := os.ReadFile(filepath.Join(dir, "error.log"))
			t.Logf("nginx configuration:\n%s\nnginx output:\n%s\nnginx error log:\n%s", conf, out.String(), errLog)
		}
	})

	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nginx did not start: %v\n%s", err, out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// incompressible returns Dart source of about n bytes that gzip cannot
// shrink much, to make an archive of a known rough size.
func incompressible(n int) string {
	var b strings.Builder
	seed := uint64(1)
	for b.Len() < n {
		seed = seed*6364136223846793005 + 1442695040888963407
		fmt.Fprintf(&b, "// %016x\n", seed)
	}
	return b.String()
}

// The configuration of docs/reverse-proxy.md: nginx in front, the public
// address in server.public_url.
func TestNginxWithPublicURL(t *testing.T) {
	port := freePort(t)
	hosted := fmt.Sprintf("http://127.0.0.1:%d", port)
	s := startServer(t, map[string]string{"SERVER_PUBLIC_URL": hosted})
	startNginx(t, port, fmt.Sprintf(`
        client_max_body_size 1m;
        location / {
            proxy_pass %s;
            proxy_set_header Host $host;
            proxy_request_buffering off;
        }`, s.url))

	publishAndInstallThrough(t, hosted, s)

	dev := newClient(t)
	dev.addToken(hosted, s.token("publish"))

	// An archive of a few hundred kilobytes streams through.
	out, code := dev.publish(dev.writePackage("e2e_medium", "1.0.0", hosted, map[string]string{"lib/data.dart": incompressible(600_000)}))
	if code != 0 || !strings.Contains(out, "Successfully uploaded e2e_medium version 1.0.0") {
		t.Errorf("publishing a medium package through nginx: exit %d\n%s", code, out)
	}

	// Past nginx's own limit the request never reaches pubpkg, and the
	// client has nothing to show but its own message. The docs say so.
	out, code = dev.publish(dev.writePackage("e2e_huge", "1.0.0", hosted, map[string]string{"lib/data.dart": incompressible(4_000_000)}))
	if code == 0 {
		t.Errorf("a publish larger than nginx's limit succeeded:\n%s", out)
	}
	wantOutput(t, "publish larger than nginx's limit", out, "Failed to upload the package.")
	if strings.Contains(s.logs.String(), `"path":"/api/packages/versions/newUpload","status":4`) {
		t.Error("the oversized upload reached pubpkg; nginx was expected to refuse it")
	}
}

// nginx serves pubpkg under a path and passes the path through unchanged.
func TestNginxSubpathPassedThrough(t *testing.T) {
	port := freePort(t)
	hosted := fmt.Sprintf("http://127.0.0.1:%d/tools/pub", port)
	s := startServer(t, map[string]string{"SERVER_PUBLIC_URL": hosted})
	startNginx(t, port, fmt.Sprintf(`
        location /tools/pub/ {
            proxy_pass %s;
            proxy_set_header Host $host;
            client_max_body_size 100m;
            proxy_request_buffering off;
        }`, s.url))
	publishAndInstallThrough(t, hosted, s)
}

// nginx strips the path prefix (which also makes it decode the path) and
// describes the original request in headers; nothing about the public
// address is configured in pubpkg.
func TestNginxSubpathStrippedWithForwardedHeaders(t *testing.T) {
	port := freePort(t)
	hosted := fmt.Sprintf("http://127.0.0.1:%d/tools/pub", port)
	s := startServer(t, map[string]string{"SERVER_TRUSTED_PROXIES": "127.0.0.1"})
	startNginx(t, port, fmt.Sprintf(`
        location /tools/pub/ {
            proxy_pass %s/;
            proxy_set_header X-Forwarded-Proto $scheme;
            proxy_set_header X-Forwarded-Host $http_host;
            proxy_set_header X-Forwarded-Prefix /tools/pub;
            client_max_body_size 100m;
        }`, s.url))
	publishAndInstallThrough(t, hosted, s)
}

// ---- Melos ----

// writeWorkspace creates a Melos workspace of packages that publish to
// hostedURL, and installs Melos into it.
func (c *client) writeWorkspace(hostedURL string, versions map[string]string) string {
	c.t.Helper()
	dir := filepath.Join(c.t.TempDir(), "workspace")
	var members strings.Builder
	files := map[string]string{}
	for name, version := range versions {
		fmt.Fprintf(&members, "  - packages/%s\n", name)
		base := "packages/" + name + "/"
		files[base+"pubspec.yaml"] = fmt.Sprintf(`name: %s
version: %s
description: A package used to test publishing to a private package repository.
repository: https://example.com/%s
publish_to: %s
resolution: workspace
environment:
  sdk: ^3.9.0
`, name, version, name, hostedURL)
		files[base+"README.md"] = "# " + name + "\n\nA test package.\n"
		files[base+"CHANGELOG.md"] = "## " + version + "\n\n- A release.\n"
		files[base+"LICENSE"] = "Copyright (c) 2026 Example\n\nPermission is hereby granted, free of charge, to any person obtaining a copy of this software.\n"
		files[base+"lib/"+name+".dart"] = fmt.Sprintf("/// The version of this package.\nconst String packageVersion = '%s';\n", version)
	}
	files["pubspec.yaml"] = "name: e2e_workspace\npublish_to: none\nenvironment:\n  sdk: ^3.9.0\nworkspace:\n" + members.String() +
		"dev_dependencies:\n  melos: ^8.0.0\nmelos:\n"
	writeFiles(c.t, dir, files)
	if out, code := c.dart(dir, "", "pub", "get"); code != 0 {
		c.t.Fatalf("dart pub get in the workspace: exit %d\n%s", code, out)
	}
	return dir
}

func (c *client) melos(dir string, args ...string) (string, int) {
	c.t.Helper()
	return c.dart(dir, "", append([]string{"run", "melos"}, args...)...)
}

// Melos asks the server which versions exist and publishes the rest.
func testMelos(t *testing.T, hosted string, s *server) {
	t.Helper()
	dev := newClient(t)
	dev.addToken(hosted, s.token("publish"))
	dev.mustPublish("ws_released", "1.0.0", hosted)
	dev.mustPublish("ws_bumped", "1.0.0", hosted)

	ws := dev.writeWorkspace(hosted, map[string]string{
		"ws_released": "1.0.0", // already on the server
		"ws_bumped":   "1.1.0", // a new version of an existing package
		"ws_new":      "0.1.0", // not on the server at all
	})

	out, code := dev.melos(ws, "list", "--no-published")
	if code != 0 {
		t.Fatalf("melos list --no-published: exit %d\n%s", code, out)
	}
	wantOutput(t, "melos list --no-published", out, "ws_bumped", "ws_new")
	if strings.Contains(out, "ws_released") {
		t.Errorf("melos lists an already published package as unpublished:\n%s", out)
	}

	out, code = dev.melos(ws, "publish", "--no-dry-run", "--yes")
	if code != 0 {
		t.Fatalf("melos publish: exit %d\n%s", code, out)
	}
	wantOutput(t, "melos publish", out,
		"Successfully uploaded ws_bumped version 1.1.0", "Successfully uploaded ws_new version 0.1.0",
		"All packages have successfully been published")

	out, code = dev.melos(ws, "publish", "--no-dry-run", "--yes")
	if code != 0 {
		t.Fatalf("second melos publish: exit %d\n%s", code, out)
	}
	wantOutput(t, "second melos publish", out, "No unpublished packages found")

	// What Melos published installs like anything else.
	reader := newClient(t)
	reader.addToken(hosted, s.token("read"))
	if got := reader.resolved(reader.writeApp("ws_bumped", "^1.0.0", hosted)); got != "1.1.0" {
		t.Errorf("installed ws_bumped %s, want 1.1.0", got)
	}
}

func TestMelos(t *testing.T) {
	if os.Getenv("PUBPKG_E2E_OFFLINE") != "" {
		t.Skip("PUBPKG_E2E_OFFLINE is set; this test downloads Melos from pub.dev")
	}
	t.Run("at the root", func(t *testing.T) {
		s := startServer(t, nil)
		testMelos(t, s.url, s)
	})
	t.Run("under a path", func(t *testing.T) {
		var backend *url.URL
		p := proxy(t, func(pr *httputil.ProxyRequest) {
			pr.SetURL(backend)
			pr.Out.URL.Path, pr.Out.URL.RawPath = pr.In.URL.Path, pr.In.URL.RawPath
		})
		p.Start()
		hosted := p.URL + "/tools/pub"
		s := startServer(t, map[string]string{"SERVER_PUBLIC_URL": hosted})
		backend, _ = url.Parse(s.url)
		testMelos(t, hosted, s)
	})
	t.Run("without a token", func(t *testing.T) {
		s := startServer(t, nil)
		dev := newClient(t)
		ws := dev.writeWorkspace(s.url, map[string]string{"ws_new": "0.1.0"})
		out, code := dev.melos(ws, "list", "--no-published")
		if code == 0 {
			t.Errorf("melos read a private server without a token:\n%s", out)
		}
		wantOutput(t, "melos without a token", out, "401", "dart pub token add "+s.url)
	})
}

// startCaddy runs a real Caddy on port with the given site body.
func startCaddy(t *testing.T, port int, site string) {
	t.Helper()
	caddy, err := exec.LookPath("caddy")
	if err != nil {
		without(t, "the caddy command was not found")
	}
	dir := t.TempDir()
	// The guide's site address is a host name, for which Caddy obtains a
	// certificate; here it is a plain address on this machine.
	conf := fmt.Sprintf("{\n    admin off\n    auto_https off\n}\n\nhttp://127.0.0.1:%d {\n%s\n}\n", port, site)
	confPath := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(confPath, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, caddy, "run", "--config", confPath, "--adapter", "caddyfile")
	cmd.Dir = dir
	// Caddy keeps its state under these; not in the home of whoever runs the tests.
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+filepath.Join(dir, "data"), "XDG_CONFIG_HOME="+filepath.Join(dir, "config"), "HOME="+dir)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		cmd.Wait()
		if t.Failed() {
			t.Logf("Caddy configuration:\n%s\nCaddy output:\n%s", conf, out.String())
		}
	})

	deadline := time.Now().Add(15 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Caddy did not start: %v\n%s", err, out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The configuration of docs/reverse-proxy.md: Caddy in front, the public
// address in server.public_url.
func TestCaddyWithPublicURL(t *testing.T) {
	port := freePort(t)
	hosted := fmt.Sprintf("http://127.0.0.1:%d", port)
	s := startServer(t, map[string]string{"SERVER_PUBLIC_URL": hosted})
	startCaddy(t, port, "    reverse_proxy "+strings.TrimPrefix(s.url, "http://"))

	publishAndInstallThrough(t, hosted, s)

	dev := newClient(t)
	dev.addToken(hosted, s.token("publish"))
	out, code := dev.publish(dev.writePackage("e2e_medium", "1.0.0", hosted, map[string]string{"lib/data.dart": incompressible(600_000)}))
	if code != 0 || !strings.Contains(out, "Successfully uploaded e2e_medium version 1.0.0") {
		t.Errorf("publishing a medium package through Caddy: exit %d\n%s", code, out)
	}
}
