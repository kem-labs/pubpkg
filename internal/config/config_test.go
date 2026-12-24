package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func env(vars map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pubpkg.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaultsAreValid(t *testing.T) {
	cfg, err := Load("", env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Errorf("Load with no input = %+v, want the defaults", cfg)
	}
}

func TestPrecedence(t *testing.T) {
	file := writeFile(t, `
server:
  addr: "127.0.0.1:1111"
  public_url: https://from-file.example.com
  shutdown_timeout: 5s
log:
  level: debug
database:
  path: /file/db
`)
	cfg, err := Load(file,
		env(map[string]string{
			"PUBPKG_SERVER_ADDR":   "127.0.0.1:2222",
			"PUBPKG_DATABASE_PATH": "/env/db",
		}),
		func(c *Config) { c.Server.Addr = "127.0.0.1:3333" },
	)
	if err != nil {
		t.Fatal(err)
	}

	checks := []struct{ name, got, want string }{
		{"flag beats env and file", cfg.Server.Addr, "127.0.0.1:3333"},
		{"env beats file", cfg.Database.Path, "/env/db"},
		{"file beats default", cfg.Log.Level, "debug"},
		{"file value", cfg.Server.PublicURL, "https://from-file.example.com"},
		{"default kept", cfg.Storage.Path, Default().Storage.Path},
		{"default kept when the file sets a sibling key", cfg.Log.Format, Default().Log.Format},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, c.got, c.want)
		}
	}
	if cfg.Server.ShutdownTimeout != 5*time.Second {
		t.Errorf("shutdown_timeout = %v, want 5s", cfg.Server.ShutdownTimeout)
	}
}

func TestEveryEnvVar(t *testing.T) {
	cfg, err := Load("", env(map[string]string{
		"PUBPKG_SERVER_ADDR":             "0.0.0.0:8080",
		"PUBPKG_SERVER_PUBLIC_URL":       "https://pub.example.com",
		"PUBPKG_SERVER_TRUSTED_PROXIES":  "10.0.0.0/8, 192.168.1.1 ,,::1",
		"PUBPKG_SERVER_SHUTDOWN_TIMEOUT": "1m30s",
		"PUBPKG_LOG_LEVEL":               "WARN",
		"PUBPKG_LOG_FORMAT":              "text",
		"PUBPKG_DATABASE_DRIVER":         "postgres",
		"PUBPKG_DATABASE_PATH":           "/data/db",
		"PUBPKG_DATABASE_URL":            "postgres://pubpkg@db/pubpkg",
		"PUBPKG_DATABASE_MAX_OPEN_CONNS": "7",
		"PUBPKG_STORAGE_DRIVER":          "s3",

		"PUBPKG_STORAGE_S3_ENDPOINT":          "http://minio:9000",
		"PUBPKG_STORAGE_S3_REGION":            "eu-central-1",
		"PUBPKG_STORAGE_S3_BUCKET":            "packages",
		"PUBPKG_STORAGE_S3_PREFIX":            "pub",
		"PUBPKG_STORAGE_S3_ACCESS_KEY_ID":     "key",
		"PUBPKG_STORAGE_S3_SECRET_ACCESS_KEY": "secret",
		"PUBPKG_STORAGE_S3_PATH_STYLE":        "true",
		"PUBPKG_STORAGE_S3_SIGNED_URLS":       "true",
		"PUBPKG_STORAGE_S3_SIGNED_URL_TTL":    "5m",
		"PUBPKG_STORAGE_S3_PUBLIC_ENDPOINT":   "https://files.example.com",
		"PUBPKG_METRICS_ADDR":                 "127.0.0.1:9100",
		"PUBPKG_DOCS_ENABLED":                 "false",
		"PUBPKG_DOCS_MAX_UPLOAD_SIZE":         "10MiB",
		"PUBPKG_DOCS_GENERATE_ENABLED":        "false", // on needs docs.enabled: see TestDocsGenerate
		"PUBPKG_DOCS_GENERATE_DART":           "/opt/dart/bin/dart",
		"PUBPKG_DOCS_GENERATE_FLUTTER":        "/opt/flutter/bin/flutter",
		"PUBPKG_DOCS_GENERATE_TIMEOUT":        "3m",

		"PUBPKG_SERVER_RATE_LIMIT_REQUESTS_PER_MINUTE": "600",
		"PUBPKG_SERVER_RATE_LIMIT_BURST":               "50",

		"PUBPKG_STORAGE_PATH":              "/data/blobs",
		"PUBPKG_AUTH_READ":                 "public",
		"PUBPKG_UPSTREAM_MODE":             "redirect",
		"PUBPKG_UPSTREAM_URL":              "https://mirror.example.com/pub/",
		"PUBPKG_UPSTREAM_CACHE_TTL":        "1h",
		"PUBPKG_UPSTREAM_OFFLINE":          "false",
		"PUBPKG_UPSTREAM_ALLOW":            "http, flutter_*",
		"PUBPKG_UPSTREAM_DENY":             "acme_*",
		"PUBPKG_UPSTREAM_ARCHIVE_HOSTS":    "Storage.Example.com, cdn.example.com:8443",
		"PUBPKG_UPSTREAM_MAX_ARCHIVE_SIZE": "64MiB",
		"PUBPKG_PUBLISH_MAX_ARCHIVE_SIZE":  "25MiB",

		"PUBPKG_AUTH_CREATE_PACKAGES":        "granted",
		"PUBPKG_AUTH_LOCAL_LOGIN":            "false",
		"PUBPKG_AUTH_SESSION_LIFETIME":       "12h",
		"PUBPKG_AUTH_MAX_TOKEN_LIFETIME":     "2160h",
		"PUBPKG_AUTH_ADMIN_EMAILS":           "root@example.com, ops@example.com",
		"PUBPKG_AUTH_OIDC_ISSUER":            "https://id.example.com/realms/acme",
		"PUBPKG_AUTH_OIDC_CLIENT_ID":         "pubpkg",
		"PUBPKG_AUTH_OIDC_CLIENT_SECRET":     "s3cret",
		"PUBPKG_AUTH_OIDC_NAME":              "Acme SSO",
		"PUBPKG_AUTH_OIDC_SCOPES":            "email,profile,groups",
		"PUBPKG_AUTH_OIDC_ALLOWED_DOMAINS":   "example.com",
		"PUBPKG_AUTH_OIDC_GROUPS_CLAIM":      "roles",
		"PUBPKG_AUTH_OIDC_ALLOWED_GROUPS":    "engineering",
		"PUBPKG_AUTH_OIDC_ADMIN_GROUPS":      "platform",
		"PUBPKG_AUTH_OIDC_SYNC_GROUPS":       "true",
		"PUBPKG_PUBLISH_UPSTREAM_NAME_CHECK": "1",

		"PUBPKG_PUBLISH_RULES_NAME_PATTERN":             "^acme_",
		"PUBPKG_PUBLISH_RULES_UPLOADER_DOMAINS":         "example.com",
		"PUBPKG_PUBLISH_RULES_FORBID_GIT_DEPENDENCIES":  "true",
		"PUBPKG_PUBLISH_RULES_FORBID_PATH_DEPENDENCIES": "true",
		"PUBPKG_PUBLISH_RULES_ALLOWED_DEPENDENCY_HOSTS": "https://pub.dev",
		"PUBPKG_PUBLISH_RULES_NO_PRERELEASE":            "acme_core,acme_ui_*",
		"PUBPKG_PUBLISH_WEBHOOK_URL":                    "https://hooks.example.com/pubpkg",
		"PUBPKG_PUBLISH_WEBHOOK_SECRET":                 "hook-secret",
		"PUBPKG_PUBLISH_WEBHOOK_TIMEOUT":                "3s",

		"PUBPKG_UI_TITLE":               " Acme packages ",
		"PUBPKG_UI_TAGLINE":             "Everything Acme ships.",
		"PUBPKG_UI_LOGO":                "/etc/pubpkg/logo.svg",
		"PUBPKG_UI_COLORS_PRIMARY":      "#0a7d33",
		"PUBPKG_UI_COLORS_PRIMARY_DARK": "#6fdc8c",
		"PUBPKG_UI_COLORS_HEADER":       "#111",
		"PUBPKG_UI_COLORS_BANNER":       "#222222",
		"PUBPKG_UI_COLORS_FOOTER":       "#333333",
		"PUBPKG_UI_TEMPLATES_DIR":       "/etc/pubpkg/templates",
		"PUBPKG_UI_STATIC_DIR":          "/etc/pubpkg/static",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Server: Server{
			Addr:            "0.0.0.0:8080",
			PublicURL:       "https://pub.example.com",
			TrustedProxies:  []string{"10.0.0.0/8", "192.168.1.1", "::1"},
			ShutdownTimeout: 90 * time.Second,
			RateLimit:       RateLimit{RequestsPerMinute: 600, Burst: 50},
		},
		Log:      Log{Level: "WARN", Format: "text"},
		Database: Database{Driver: "postgres", Path: "/data/db", URL: "postgres://pubpkg@db/pubpkg", MaxOpenConns: 7},
		Storage: Storage{Driver: "s3", Path: "/data/blobs", S3: S3{
			Endpoint: "http://minio:9000", Region: "eu-central-1", Bucket: "packages", Prefix: "pub",
			AccessKeyID: "key", SecretAccessKey: "secret", PathStyle: true, SignedURLs: true, SignedURLTTL: 5 * time.Minute,
			PublicEndpoint: "https://files.example.com",
		}},
		Metrics: Metrics{Addr: "127.0.0.1:9100"},
		Docs: Docs{Enabled: false, MaxUploadSize: 10 << 20, Generate: DocsGenerate{
			Dart: "/opt/dart/bin/dart", Flutter: "/opt/flutter/bin/flutter", Timeout: 3 * time.Minute,
		}},
		Auth: Auth{
			Read: "public", CreatePackages: "granted", LocalLogin: false,
			SessionLifetime: 12 * time.Hour, MaxTokenLifetime: 90 * 24 * time.Hour,
			AdminEmails: []string{"root@example.com", "ops@example.com"},
			OIDC: OIDC{
				Issuer: "https://id.example.com/realms/acme", ClientID: "pubpkg", ClientSecret: "s3cret", Name: "Acme SSO",
				Scopes: []string{"email", "profile", "groups"}, AllowedDomains: []string{"example.com"}, GroupsClaim: "roles",
				AllowedGroups: []string{"engineering"}, AdminGroups: []string{"platform"}, SyncGroups: true,
			},
		},
		Upstream: Upstream{
			Mode: "redirect", URL: "https://mirror.example.com/pub", CacheTTL: time.Hour, MaxArchiveSize: 64 << 20,
			Allow: []string{"http", "flutter_*"}, Deny: []string{"acme_*"},
			ArchiveHosts: []string{"storage.example.com", "cdn.example.com:8443"},
		},
		Publish: Publish{
			MaxArchiveSize: 25 << 20, UpstreamNameCheck: true,
			Rules: Rules{
				NamePattern: "^acme_", UploaderDomains: []string{"example.com"},
				ForbidGitDependencies: true, ForbidPathDependencies: true,
				AllowedDependencyHosts: []string{"https://pub.dev"}, NoPrerelease: []string{"acme_core", "acme_ui_*"},
			},
			Webhook: Webhook{URL: "https://hooks.example.com/pubpkg", Secret: "hook-secret", Timeout: 3 * time.Second},
		},
		UI: UI{
			Title: "Acme packages", Tagline: "Everything Acme ships.", Logo: "/etc/pubpkg/logo.svg",
			Colors: UIColors{
				Primary: "#0a7d33", PrimaryDark: "#6fdc8c", Header: "#111", Banner: "#222222", Footer: "#333333",
			},
			TemplatesDir: "/etc/pubpkg/templates", StaticDir: "/etc/pubpkg/static",
		},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got  %+v\nwant %+v", cfg, want)
	}
	if got := len(EnvVarNames()); got != 76 {
		t.Errorf("%d environment variables are defined but this test sets 76; cover the new one", got)
	}
}

func TestUnknownEnvVarsAreIgnored(t *testing.T) {
	// Kubernetes injects these for a Service named "pubpkg".
	_, err := Load("", env(map[string]string{
		"PUBPKG_PORT":         "tcp://10.0.0.1:4000",
		"PUBPKG_SERVICE_HOST": "10.0.0.1",
	}))
	if err != nil {
		t.Errorf("Load failed on service-link variables: %v", err)
	}
}

func TestPublicURL(t *testing.T) {
	valid := map[string]string{
		"https://pub.example.com":            "https://pub.example.com",
		"https://pub.example.com/":           "https://pub.example.com",
		"https://example.com/prefix/pub/":    "https://example.com/prefix/pub",
		"https://example.com/prefix/pub":     "https://example.com/prefix/pub",
		"http://localhost:8080":              "http://localhost:8080",
		"https://[::1]:8443/x":               "https://[::1]:8443/x",
		"HTTPS://Pub.Example.com/Mixed/Case": "https://Pub.Example.com/Mixed/Case",
	}
	for in, want := range valid {
		cfg, err := Load("", env(map[string]string{"PUBPKG_SERVER_PUBLIC_URL": in}))
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if cfg.Server.PublicURL != want {
			t.Errorf("%q normalised to %q, want %q", in, cfg.Server.PublicURL, want)
		}
	}

	invalid := []string{
		"pub.example.com",           // unpub issue #86: no scheme
		"pub.example.com:4000",      // parses as scheme "pub.example.com"
		"/unpub/",                   // path only
		"//pub.example.com",         // scheme-relative
		"ftp://pub.example.com",     // wrong scheme
		"https://",                  // no host
		"https://user:pw@host.com",  // user info
		"https://user@host.com",     // user info
		"https://host.com/?key=v",   // query
		"https://host.com/?",        // empty query
		"https://host.com/#frag",    // fragment
		"https://host.com/#",        // empty fragment
		"https://host.com/a b\x7f",  // control character
		"https://host.com:notaport", // bad port
	}
	for _, in := range invalid {
		if cfg, err := Load("", env(map[string]string{"PUBPKG_SERVER_PUBLIC_URL": in})); err == nil {
			t.Errorf("%q was accepted as %q", in, cfg.Server.PublicURL)
		}
	}
}

func TestValidationReportsEveryProblem(t *testing.T) {
	_, err := Load("", env(nil), func(c *Config) {
		c.Server.Addr = "4000"
		c.Server.PublicURL = "example.com"
		c.Server.TrustedProxies = []string{"10.0.0.0/8", "not-an-ip", "10.0.0.0/99"}
		c.Server.ShutdownTimeout = 0
		c.Log.Level = "loud"
		c.Log.Format = "xml"
		c.Database.Driver = "mongodb"
		c.Database.Path = ""
		c.Storage.Driver = "tape"
		c.Metrics.Addr = "9100"
		c.Server.RateLimit.Burst = -1
		c.Webhooks = []EventWebhook{{URL: "hooks.example.com", Events: []string{"package.exploded"}, Timeout: time.Hour}}
		c.Auth.Read = "everyone"
		c.Upstream.Mode = "mirror"
		c.Upstream.URL = "pub.dev"
		c.Upstream.CacheTTL = 0
		c.Upstream.MaxArchiveSize = -1
		c.Upstream.Allow = []string{"Bad Pattern"}
		c.Upstream.Deny = []string{"also bad!"}
		c.Upstream.ArchiveHosts = []string{"https://storage.example.com/path"}
		c.Upstream.Offline = true
		c.Publish.MaxArchiveSize = 0
		c.Auth.CreatePackages = "anyone"
		c.Auth.SessionLifetime = time.Second
		c.Auth.MaxTokenLifetime = -time.Hour
		c.Auth.AdminEmails = []string{"root"}
		c.Auth.OIDC.Issuer = "id.example.com"
		c.Auth.OIDC.GroupsClaim = ""
		c.Publish.Rules.NamePattern = "^(acme"
		c.Publish.Rules.NoPrerelease = []string{"Acme-*"}
		c.Publish.Rules.AllowedDependencyHosts = []string{"pub.dev"}
		c.Publish.Webhook.URL = "hooks.example.com"
	})
	if err == nil {
		t.Fatal("invalid configuration was accepted")
	}
	for _, want := range []string{
		"server.addr", "server.public_url", `"not-an-ip"`, `"10.0.0.0/99"`, "server.shutdown_timeout",
		"log.level", "log.format", "database.driver", "storage.driver", "metrics.addr", "server.rate_limit",
		"webhooks[0].url", "webhooks[0].events", "webhooks[0].timeout",
		"auth.read", "upstream.mode", "upstream.url", "publish.max_archive_size",
		"upstream.cache_ttl", "upstream.max_archive_size", "upstream.allow", "upstream.deny", "upstream.archive_hosts", "upstream.offline",
		"auth.create_packages", "auth.session_lifetime", "auth.max_token_lifetime", "auth.admin_emails",
		"auth.oidc.issuer", "auth.oidc.client_id", "auth.oidc.groups_claim", "publish.rules.name_pattern",
		"publish.rules.no_prerelease", "publish.rules.allowed_dependency_hosts", "publish.webhook.url",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), `"10.0.0.0/8"`) {
		t.Errorf("error complains about a valid proxy range:\n%v", err)
	}
}

func TestFileErrors(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml"), env(nil)); err == nil {
		t.Error("a missing file was accepted")
	}

	cases := map[string]string{
		"misspelled key":  "server:\n  adr: \":4000\"\n",
		"unknown section": "serverr:\n  addr: \":4000\"\n",
		"wrong type":      "server:\n  trusted_proxies: 10.0.0.1\n",
		"bad duration":    "server:\n  shutdown_timeout: soon\n",
		"not a mapping":   "- a\n- b\n",
		"malformed YAML":  "server: [unclosed\n",
		"invalid setting": "log:\n  level: loud\n",
		"duplicate key":   "log:\n  level: info\n  level: debug\n",
		"bad size":        "publish:\n  max_archive_size: huge\n",
		"negative size":   "publish:\n  max_archive_size: -1\n",
		"size as a list":  "publish:\n  max_archive_size: [1]\n",
		"secret, no hook": "publish:\n  webhook:\n    secret: x\n",
		"client, no OIDC": "auth:\n  oidc:\n    client_id: pubpkg\n",
		"bad boolean":     "auth:\n  local_login: sometimes\n",
	}
	for name, content := range cases {
		if _, err := Load(writeFile(t, content), env(nil)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	for name, content := range map[string]string{
		"empty file":    "",
		"comments only": "# nothing here\n",
		"empty section": "server:\n",
	} {
		cfg, err := Load(writeFile(t, content), env(nil))
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if !reflect.DeepEqual(cfg, Default()) {
			t.Errorf("%s: got %+v, want the defaults", name, cfg)
		}
	}
}

// The example file documents the defaults; keep the two from drifting apart.
func TestExampleFileMatchesDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "pubpkg.example.yaml"), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if want := Default(); !reflect.DeepEqual(cfg, want) {
		t.Errorf("pubpkg.example.yaml gives\n     %+v\nwant %+v", cfg, want)
	}
}

func TestBadEnvValue(t *testing.T) {
	_, err := Load("", env(map[string]string{"PUBPKG_SERVER_SHUTDOWN_TIMEOUT": "soon"}))
	if err == nil || !strings.Contains(err.Error(), "PUBPKG_SERVER_SHUTDOWN_TIMEOUT") {
		t.Errorf("error = %v, want one naming the variable", err)
	}
}

func TestByteSize(t *testing.T) {
	valid := map[string]int64{
		"0":       0,
		"1048576": 1 << 20,
		"1B":      1,
		"512KiB":  512 << 10,
		"100MiB":  100 << 20,
		"100 MiB": 100 << 20,
		" 2GiB ":  2 << 30,
		"100MB":   100_000_000,
		"1GB":     1_000_000_000,
		"3KB":     3000,
	}
	for in, want := range valid {
		got, err := ParseByteSize(in)
		if err != nil || int64(got) != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "MiB", "-1", "-1MiB", "1.5MiB", "ten", "10TiB", "10 M", "9223372036854775807GiB", "1e3"} {
		if got, err := ParseByteSize(in); err == nil {
			t.Errorf("ParseByteSize(%q) = %d, want an error", in, got)
		}
	}

	for size, want := range map[ByteSize]string{100 << 20: "100MiB", 1 << 30: "1GiB", 1536: "1536", 2048: "2KiB", 0: "0"} {
		if got := size.String(); got != want {
			t.Errorf("ByteSize(%d).String() = %q, want %q", size, got, want)
		}
		if back, err := ParseByteSize(size.String()); err != nil || back != size {
			t.Errorf("%q does not parse back to %d", size.String(), size)
		}
	}

	// In a file, both a number and a string with a unit work.
	for content, want := range map[string]ByteSize{
		"publish:\n  max_archive_size: 2048\n":     2048,
		"publish:\n  max_archive_size: 50MiB\n":    50 << 20,
		"publish:\n  max_archive_size: \"1GiB\"\n": 1 << 30,
	} {
		cfg, err := Load(writeFile(t, content), env(nil))
		if err != nil || cfg.Publish.MaxArchiveSize != want {
			t.Errorf("%q: got %d, %v; want %d", content, cfg.Publish.MaxArchiveSize, err, want)
		}
	}
}

func TestUIColorsAreChecked(t *testing.T) {
	for _, bad := range []string{"red", "#12", "#12345", "1967d2", "#1967d2; background: url(x)", "rgb(1,2,3)", "#gggggg"} {
		_, err := Load("", env(map[string]string{"PUBPKG_UI_COLORS_PRIMARY": bad}))
		if err == nil || !strings.Contains(err.Error(), "ui.colors.primary") {
			t.Errorf("colour %q: %v", bad, err)
		}
	}
	if _, err := Load("", env(map[string]string{"PUBPKG_UI_TITLE": strings.Repeat("x", 61)})); err == nil {
		t.Error("a long title was accepted")
	}
}

func TestDatabaseAndStorageDrivers(t *testing.T) {
	bad := map[string]func(*Config){
		"database.path": func(c *Config) { c.Database.Path = "" },
		"database.url":  func(c *Config) { c.Database.Driver = "postgres" },
		"database.max_open_conns": func(c *Config) {
			c.Database.Driver, c.Database.URL, c.Database.MaxOpenConns = "postgres", "postgres://db/x", 0
		},
		"storage.path":             func(c *Config) { c.Storage.Path = "" },
		"storage.s3.bucket":        func(c *Config) { c.Storage.Driver = "s3" },
		"storage.s3.access_key_id": func(c *Config) { c.Storage.Driver, c.Storage.S3.Bucket, c.Storage.S3.AccessKeyID = "s3", "b", "key" },
		"storage.s3.endpoint": func(c *Config) {
			c.Storage.Driver, c.Storage.S3.Bucket, c.Storage.S3.Endpoint = "s3", "b", "http://minio:9000/b"
		},
		"storage.s3.signed_url_ttl": func(c *Config) {
			c.Storage.Driver, c.Storage.S3.Bucket, c.Storage.S3.SignedURLTTL = "s3", "b", time.Second
		},
		"storage.s3.signed_urls": func(c *Config) { c.Storage.S3.SignedURLs = true },
		"storage.s3.public_endpoint": func(c *Config) {
			c.Storage.Driver, c.Storage.S3.Bucket, c.Storage.S3.PublicEndpoint = "s3", "b", "https://files.example.com"
		},
		"metrics.addr must differ": func(c *Config) { c.Metrics.Addr = c.Server.Addr },
	}
	for want, change := range bad {
		if _, err := Load("", env(nil), change); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want one about %s", err, want)
		}
	}

	// PostgreSQL and S3 need neither a database file nor a directory.
	cfg, err := Load("", env(nil), func(c *Config) {
		c.Database = Database{Driver: "postgres", URL: "postgres://db/pubpkg", MaxOpenConns: 5}
		c.Storage = Storage{Driver: "s3", S3: S3{Bucket: "packages", SignedURLTTL: time.Hour}}
		c.Webhooks = []EventWebhook{{URL: "https://hooks.example.com/pub", Events: []string{}}}
	})
	if err != nil {
		t.Fatal(err)
	}
	if h := cfg.Webhooks[0]; h.Timeout != 10*time.Second || h.Events != nil {
		t.Errorf("webhook defaults: %+v", h)
	}
}

func TestTrustedPublishers(t *testing.T) {
	load := func(yaml string) (Config, error) {
		t.Helper()
		file := filepath.Join(t.TempDir(), "pubpkg.yaml")
		if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(file, func(string) (string, bool) { return "", false })
	}
	cfg, err := load(`server:
  public_url: https://pub.example.com
publish:
  trusted:
    - issuer: https://token.actions.githubusercontent.com/
      claims: {repository: acme/acme_ui, ref: "refs/tags/v*"}
      user: " CI@Example.com "
      packages: acme_ui
`)
	if err != nil {
		t.Fatal(err)
	}
	want := TrustedPublisher{
		Issuer: "https://token.actions.githubusercontent.com", Audience: "https://pub.example.com",
		Claims: map[string]string{"repository": "acme/acme_ui", "ref": "refs/tags/v*"}, User: "ci@example.com", Packages: "acme_ui",
	}
	if len(cfg.Publish.Trusted) != 1 || !reflect.DeepEqual(cfg.Publish.Trusted[0], want) {
		t.Errorf("got %+v", cfg.Publish.Trusted)
	}

	for name, c := range map[string]struct{ rule, want string }{
		"no claims":                   {"issuer: https://ci.example.com\n      audience: pub\n      user: ci@example.com\n      packages: a", "claims is empty"},
		"a claim of only *":           {"issuer: https://ci.example.com\n      audience: pub\n      claims: {repository: \"*\"}\n      user: ci@example.com\n      packages: a", "matches everything"},
		"no audience":                 {"issuer: https://ci.example.com\n      claims: {repository: a/b}\n      user: ci@example.com\n      packages: a", "audience is empty"},
		"no user":                     {"issuer: https://ci.example.com\n      audience: pub\n      claims: {repository: a/b}\n      packages: a", "email address"},
		"no packages":                 {"issuer: https://ci.example.com\n      audience: pub\n      claims: {repository: a/b}\n      user: ci@example.com", "packages is empty"},
		"a bad pattern":               {"issuer: https://ci.example.com\n      audience: pub\n      claims: {repository: a/b}\n      user: ci@example.com\n      packages: Acme-UI", "packages"},
		"an issuer that is not a URL": {"issuer: github\n      audience: pub\n      claims: {repository: a/b}\n      user: ci@example.com\n      packages: a", "http(s) URL"},
	} {
		_, err := load("publish:\n  trusted:\n    - " + c.rule + "\n")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error with %q", name, err, c.want)
		}
	}
}

func TestDocsGenerate(t *testing.T) {
	load := func(env map[string]string) (Config, error) {
		return Load("", func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	}
	cfg, err := load(nil)
	if err != nil || cfg.Docs.Generate != (DocsGenerate{Dart: "dart", Timeout: 10 * time.Minute}) {
		t.Errorf("defaults: %+v, %v", cfg.Docs.Generate, err)
	}
	cfg, err = load(map[string]string{"PUBPKG_DOCS_GENERATE_ENABLED": "true", "PUBPKG_DOCS_GENERATE_FLUTTER": "flutter"})
	if err != nil || !cfg.Docs.Generate.Enabled || cfg.Docs.Generate.Flutter != "flutter" {
		t.Errorf("turned on: %+v, %v", cfg.Docs.Generate, err)
	}
	for want, env := range map[string]map[string]string{
		"docs.generate.enabled needs docs.enabled": {"PUBPKG_DOCS_GENERATE_ENABLED": "true", "PUBPKG_DOCS_ENABLED": "false"},
		"docs.generate.dart must name":             {"PUBPKG_DOCS_GENERATE_ENABLED": "true", "PUBPKG_DOCS_GENERATE_DART": ""},
		"docs.generate.timeout must be between":    {"PUBPKG_DOCS_GENERATE_ENABLED": "true", "PUBPKG_DOCS_GENERATE_TIMEOUT": "1s"},
	} {
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("with %v: %v, want %q", env, err, want)
		}
	}
	// Off, the other settings are not checked.
	if _, err := load(map[string]string{"PUBPKG_DOCS_GENERATE_TIMEOUT": "1s"}); err != nil {
		t.Errorf("a short timeout with generation off: %v", err)
	}
}
