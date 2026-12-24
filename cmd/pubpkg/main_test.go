package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
)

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

func noEnv(string) (string, bool) { return "", false }

func mapEnv(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestCommands(t *testing.T) {
	cases := []struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{[]string{"version"}, 0, "pubpkg ", ""},
		{[]string{"help"}, 0, "Usage:", ""},
		{nil, 2, "", "Usage:"},
		{[]string{"frobnicate"}, 2, "", `unknown command "frobnicate"`},
		{[]string{"serve", "-h"}, 0, "", "PUBPKG_SERVER_ADDR"},
		{[]string{"serve", "--nope"}, 2, "", "flag provided but not defined"},
		{[]string{"serve", "extra"}, 2, "", `unexpected argument "extra"`},
		{[]string{"serve", "--addr", "4000"}, 2, "", "server.addr"},
		{[]string{"serve", "--config", "/no/such/file.yaml"}, 2, "", "config: open /no/such/file.yaml"},
	}
	for _, c := range cases {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), c.args, nil, &stdout, &stderr, noEnv, nil)
		if code != c.code {
			t.Errorf("%v: exit code %d, want %d (stderr: %s)", c.args, code, c.code, stderr.String())
		}
		if !strings.Contains(stdout.String(), c.stdout) {
			t.Errorf("%v: stdout %q does not contain %q", c.args, stdout.String(), c.stdout)
		}
		if !strings.Contains(stderr.String(), c.stderr) {
			t.Errorf("%v: stderr %q does not contain %q", c.args, stderr.String(), c.stderr)
		}
	}
}

func TestServeRejectsBadPublicURL(t *testing.T) {
	// unpub issue #86: an origin without a scheme was accepted at startup and
	// then broke every publish.
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"serve"}, nil, &stdout, &stderr,
		mapEnv(map[string]string{"PUBPKG_SERVER_PUBLIC_URL": "pub.mydomain.com"}), nil)
	if code != 2 || !strings.Contains(stderr.String(), "must start with http:// or https://") {
		t.Errorf("exit code %d, stderr %q", code, stderr.String())
	}
}

func TestServeEndToEnd(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "pubpkg.yaml")
	if err := os.WriteFile(cfgFile, []byte("log:\n  level: debug\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := mapEnv(map[string]string{
		"PUBPKG_CONFIG":        cfgFile,
		"PUBPKG_DATABASE_PATH": filepath.Join(dir, "state", "pubpkg.db"),
		"PUBPKG_STORAGE_PATH":  filepath.Join(dir, "state", "blobs"),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	addrc := make(chan net.Addr, 1)
	var stdout, stderr lockedBuffer
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, []string{"serve", "--addr", "127.0.0.1:0"}, nil, &stdout, &stderr, env, func(a net.Addr) { addrc <- a })
	}()

	var base string
	select {
	case a := <-addrc:
		base = "http://" + a.String()
	case code := <-exit:
		t.Fatalf("serve exited with %d before listening\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not start listening")
	}

	for path, want := range map[string]int{"/healthz": 200, "/readyz": 200, "/api/packages/foo": 401, "/nope": 404} {
		res, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("GET %s = %d, want %d (%s)", path, res.StatusCode, want, raw)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("GET %s body is not JSON: %q", path, raw)
		}
		if path == "/readyz" {
			checks, _ := body["checks"].(map[string]any)
			if checks["database"] != "ok" || checks["storage"] != "ok" {
				t.Errorf("readyz checks = %v", checks)
			}
		}
	}

	for _, p := range []string{"state/pubpkg.db", "state/blobs"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("expected %s to be created: %v", p, err)
		}
	}

	cancel()
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("exit code %d after a clean stop\nstdout: %s", code, stdout.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
	}

	logs := stdout.String()
	for _, want := range []string{`"msg":"pubpkg started"`, `"msg":"pubpkg stopped"`, `"level":"DEBUG"`, "no users exist yet"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs do not contain %s:\n%s", want, logs)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if !json.Valid([]byte(line)) {
			t.Errorf("log line is not JSON: %q", line)
		}
	}
	if stderr.String() != "" {
		t.Errorf("unexpected stderr: %s", stderr.String())
	}
}

func TestServeReportsPortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	dir := t.TempDir()
	env := mapEnv(map[string]string{
		"PUBPKG_DATABASE_PATH": filepath.Join(dir, "pubpkg.db"),
		"PUBPKG_STORAGE_PATH":  filepath.Join(dir, "blobs"),
	})
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"serve", "--addr", ln.Addr().String()}, nil, &stdout, &stderr, env, nil)
	// How the system words it differs: "address already in use", or on
	// Windows "Only one usage of each socket address".
	if code != 1 || !strings.Contains(stdout.String(), `"msg":"listening"`) || !strings.Contains(stdout.String(), "bind: ") {
		t.Errorf("exit code %d, stdout %q", code, stdout.String())
	}
}

func TestTokenCommands(t *testing.T) {
	dir := t.TempDir()
	env := mapEnv(map[string]string{
		"PUBPKG_DATABASE_PATH":     filepath.Join(dir, "pubpkg.db"),
		"PUBPKG_SERVER_PUBLIC_URL": "https://pub.example.com",
	})
	pubpkg := func(args ...string) (code int, stdout, stderr string) {
		var o, e bytes.Buffer
		code = run(t.Context(), args, nil, &o, &e, env, nil)
		return code, o.String(), e.String()
	}

	code, _, stderr := pubpkg("token", "list")
	if code != 0 || !strings.Contains(stderr, "No tokens") {
		t.Errorf("list on an empty database: %d %q", code, stderr)
	}

	code, stdout, stderr := pubpkg("token", "create", "--name", "ci", "--owner", "dev@example.com", "--scope", "publish", "--expires", "90d")
	if code != 0 {
		t.Fatalf("create: %d %s", code, stderr)
	}
	secret := strings.TrimSuffix(stdout, "\n")
	// stdout carries the token and nothing else, so it can be captured.
	if !strings.HasPrefix(secret, "pubpkg_") || strings.ContainsAny(secret, " \n") || len(secret) != 71 {
		t.Errorf("stdout = %q, want just the token", stdout)
	}
	for _, want := range []string{`Created token 1 ("ci") for dev@example.com`, "Scope: publish", "dart pub token add https://pub.example.com", "only this once"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("create stderr does not contain %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, secret) {
		t.Error("the token is also printed to stderr")
	}

	if code, _, stderr := pubpkg("token", "create", "--name", "laptop", "--owner", "me@example.com"); code != 0 {
		t.Fatalf("second create: %d %s", code, stderr)
	}

	code, stdout, _ = pubpkg("token", "list")
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if code != 0 || len(lines) != 3 {
		t.Fatalf("list: %d\n%s", code, stdout)
	}
	if strings.Contains(stdout, secret) || strings.Contains(stdout, secret[len(secret)-16:]) {
		t.Error("list reveals the token")
	}
	for i, want := range [][]string{
		{"ID", "NAME", "OWNER", "SCOPE", "PACKAGES", "STATUS", "EXPIRES"},
		{"1", "ci", "dev@example.com", "publish", "active"},
		{"2", "laptop", "me@example.com", "read", "active", "never"},
	} {
		for _, w := range want {
			if !strings.Contains(lines[i], w) {
				t.Errorf("list line %d %q does not contain %q", i, lines[i], w)
			}
		}
	}

	if code, _, stderr := pubpkg("token", "revoke", "1"); code != 0 || !strings.Contains(stderr, "Revoked token 1") {
		t.Errorf("revoke: %d %q", code, stderr)
	}
	_, stdout, _ = pubpkg("token", "list")
	if !strings.Contains(strings.Split(stdout, "\n")[1], "revoked") {
		t.Errorf("list after revoke:\n%s", stdout)
	}

	bad := []struct {
		args    []string
		code    int
		message string
	}{
		{[]string{"token"}, 2, "Usage:"},
		{[]string{"token", "frobnicate"}, 2, "unknown command"},
		{[]string{"token", "create"}, 2, "--name is required; --owner is required"},
		{[]string{"token", "create", "--name", " ", "--owner", "x"}, 2, "--name is required"},
		{[]string{"token", "create", "--name", "a", "--owner", "b", "--scope", "root"}, 2, "--scope must be"},
		{[]string{"token", "create", "--name", "a", "--owner", "b", "--packages", "Acme-*"}, 1, "pattern"},
		{[]string{"token", "create", "--name", "a", "--owner", "dev@example.com", "--scope", "admin", "--packages", "acme_*"}, 1, "admin"},
		{[]string{"token", "create", "--name", "a", "--owner", "b", "--expires", "soon"}, 2, "not a valid lifetime"},
		{[]string{"token", "create", "--name", "a", "--owner", "b", "--expires", "0d"}, 2, "not a valid lifetime"},
		{[]string{"token", "create", "--name", "a", "--owner", "b", "--expires", "-5h"}, 2, "not a valid lifetime"},
		{[]string{"token", "create", "--name", "a", "--owner", "b", "extra"}, 2, "unexpected argument"},
		{[]string{"token", "revoke"}, 2, "exactly one token ID"},
		{[]string{"token", "revoke", "abc"}, 2, "not a token ID"},
		{[]string{"token", "revoke", "999"}, 1, "no token"},
		{[]string{"token", "list", "extra"}, 2, "unexpected argument"},
	}
	for _, c := range bad {
		code, stdout, stderr := pubpkg(c.args...)
		if code != c.code || !strings.Contains(stderr, c.message) {
			t.Errorf("%v: exit %d, stderr %q; want %d mentioning %q", c.args, code, stderr, c.code, c.message)
		}
		if stdout != "" {
			t.Errorf("%v: unexpected stdout %q", c.args, stdout)
		}
	}
	// None of the failed creates left a token behind.
	_, stdout, _ = pubpkg("token", "list")
	if n := len(strings.Split(strings.TrimSpace(stdout), "\n")); n != 3 {
		t.Errorf("%d lines in the list after failed creates, want 3", n)
	}
}

func TestParseLifetime(t *testing.T) {
	for in, want := range map[string]time.Duration{"90d": 90 * 24 * time.Hour, "1d": 24 * time.Hour, "12h": 12 * time.Hour, "30m": 30 * time.Minute, "1h30m": 90 * time.Minute} {
		if got, err := parseLifetime(in); err != nil || got != want {
			t.Errorf("parseLifetime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if got, err := parseLifetime(""); err != nil || got != 0 {
		t.Errorf(`parseLifetime("") = %v, %v; want 0, which means it does not expire`, got, err)
	}
	for _, in := range []string{"d", "0d", "-1d", "1.5d", "90", "soon", "0s", "-1h", "99999d"} {
		if got, err := parseLifetime(in); err == nil {
			t.Errorf("parseLifetime(%q) = %v, want an error", in, got)
		}
	}
}

func TestUserGroupAndGrantCommands(t *testing.T) {
	dir := t.TempDir()
	env := mapEnv(map[string]string{"PUBPKG_DATABASE_PATH": filepath.Join(dir, "pubpkg.db")})
	pubpkg := func(stdin string, args ...string) (code int, stdout, stderr string) {
		var o, e bytes.Buffer
		code = run(t.Context(), args, strings.NewReader(stdin), &o, &e, env, nil)
		return code, o.String(), e.String()
	}
	ok := func(stdin string, args ...string) string {
		t.Helper()
		code, stdout, stderr := pubpkg(stdin, args...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr)
		}
		return stdout + stderr
	}

	if out := ok("", "user", "list"); !strings.Contains(out, "No users") {
		t.Errorf("list on an empty database: %q", out)
	}
	const password = "correct horse battery"
	if out := ok(password+"\n", "user", "create", "--email", "Root@Example.com", "--role", "admin", "--password-stdin"); !strings.Contains(out, "Created user root@example.com (admin)") || strings.Contains(out, password) {
		t.Errorf("create: %q", out)
	}
	ok("", "user", "create", "--email", "ada@example.com", "--name", "Ada")
	list := ok("", "user", "list")
	lines := strings.Split(strings.TrimSpace(list), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "Ada") || !strings.Contains(lines[1], "tokens only") ||
		!strings.Contains(lines[2], "admin") || !strings.Contains(lines[2], "password") || strings.Contains(list, "pbkdf2") {
		t.Errorf("user list:\n%s", list)
	}

	ok("", "user", "update", "ada@example.com", "--role", "admin", "--disable")
	if list := ok("", "user", "list"); !strings.Contains(strings.Split(list, "\n")[1], "disabled") || strings.Count(list, "admin") != 2 {
		t.Errorf("after update:\n%s", list)
	}
	ok("a new long password\n", "user", "update", "ada@example.com", "--enable", "--role", "member", "--password-stdin")
	if list := ok("", "user", "list"); strings.Contains(list, "disabled") || strings.Contains(list, "tokens only") {
		t.Errorf("after the second update:\n%s", list)
	}
	ok("", "user", "update", "ada@example.com", "--no-password")

	ok("", "group", "create", "mobile")
	ok("", "group", "add", "mobile", "ada@example.com")
	if out := ok("", "group", "list"); !strings.Contains(out, "mobile") || !strings.Contains(out, "ada@example.com") {
		t.Errorf("group list:\n%s", out)
	}
	if out := ok("", "grant", "add", "--packages", "acme_*", "--group", "mobile", "--level", "publish"); !strings.Contains(out, "Grant 1: group mobile has publish access to acme_*") {
		t.Errorf("grant add: %q", out)
	}
	ok("", "grant", "add", "--packages", "billing", "--user", "ada@example.com", "--level", "read")
	if out := ok("", "grant", "list"); len(strings.Split(strings.TrimSpace(out), "\n")) != 3 || !strings.Contains(out, "cli") {
		t.Errorf("grant list:\n%s", out)
	}
	if out := ok("", "grant", "list", "--package", "acme_core"); !strings.Contains(out, "acme_*") || strings.Contains(out, "billing") {
		t.Errorf("grant list for a package:\n%s", out)
	}
	ok("", "grant", "remove", "2")
	ok("", "group", "remove", "mobile", "ada@example.com")
	if out := ok("", "group", "delete", "mobile"); !strings.Contains(out, "Deleted group mobile") {
		t.Errorf("group delete: %q", out)
	}
	if out := ok("", "grant", "list"); !strings.Contains(out, "No grants") {
		t.Errorf("grants after deleting the group:\n%s", out)
	}

	for _, c := range []struct {
		stdin   string
		args    []string
		code    int
		message string
	}{
		{"", []string{"user"}, 2, "Usage:"},
		{"", []string{"user", "frobnicate"}, 2, "unknown command"},
		{"", []string{"user", "create"}, 2, "--email is required"},
		{"", []string{"user", "create", "--email", "x@example.com", "--password-stdin"}, 2, "no password was given"},
		{"short\n", []string{"user", "create", "--email", "x@example.com", "--password-stdin"}, 1, "10"},
		{"", []string{"user", "create", "--email", "x@example.com", "--role", "owner"}, 1, "role"},
		{"", []string{"user", "create", "--email", "ada@example.com"}, 1, "already"},
		{"", []string{"user", "update"}, 2, "email address first"},
		{"", []string{"user", "update", "ada@example.com"}, 2, "nothing to change"},
		{"", []string{"user", "update", "ada@example.com", "--enable", "--disable"}, 2, "cannot be used together"},
		{"", []string{"user", "update", "nobody@example.com", "--disable"}, 1, "nobody@example.com"},
		{"", []string{"group", "create"}, 2, "Usage: pubpkg group create NAME"},
		{"", []string{"group", "add", "mobile"}, 2, "Usage: pubpkg group add NAME EMAIL"},
		{"", []string{"group", "delete", "nope"}, 1, "nope"},
		{"", []string{"grant", "add", "--packages", "acme_*", "--level", "read"}, 2, "either --user or --group"},
		{"", []string{"grant", "add", "--packages", "acme_*", "--level", "read", "--user", "a@example.com", "--group", "g"}, 2, "either --user or --group"},
		{"", []string{"grant", "add", "--packages", "acme_*", "--level", "owner", "--user", "ada@example.com"}, 1, "level"},
		{"", []string{"grant", "remove", "x"}, 2, "not a grant ID"},
		{"", []string{"grant", "remove", "99"}, 1, "99"},
	} {
		code, stdout, stderr := pubpkg(c.stdin, c.args...)
		if code != c.code || !strings.Contains(stderr, c.message) || stdout != "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want %d mentioning %q", c.args, code, stdout, stderr, c.code, c.message)
		}
	}

	// What the commands did is in the audit log, as done from the command line.
	store, err := sqlstore.OpenSQLite(t.Context(), filepath.Join(dir, "pubpkg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events, _ := store.ListAudit(t.Context(), meta.AuditFilter{Limit: 100})
	if len(events) < 10 {
		t.Fatalf("%d audit events", len(events))
	}
	for _, e := range events {
		if e.Actor != "cli" {
			t.Errorf("event %s by %q, want cli", e.Action, e.Actor)
		}
	}
}
