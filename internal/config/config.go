// Package config loads and validates pubpkg's configuration.
//
// Values come from, in increasing order of precedence: built-in defaults, a
// YAML file, PUBPKG_* environment variables, and command-line flags.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/logging"
)

// Config is the complete configuration.
type Config struct {
	Server   Server   `yaml:"server"`
	Log      Log      `yaml:"log"`
	Database Database `yaml:"database"`
	Storage  Storage  `yaml:"storage"`
	Auth     Auth     `yaml:"auth"`
	Upstream Upstream `yaml:"upstream"`
	Publish  Publish  `yaml:"publish"`
	UI       UI       `yaml:"ui"`
	Metrics  Metrics  `yaml:"metrics"`
	Docs     Docs     `yaml:"docs"`
	// Webhooks are told about what happens to packages.
	Webhooks []EventWebhook `yaml:"webhooks"`
}

// Server configures the HTTP listener and how the server sees itself from
// outside.
type Server struct {
	// Addr is the address to listen on, as host:port.
	Addr string `yaml:"addr"`
	// PublicURL is the URL clients use to reach the server, including any
	// path prefix, for example "https://pub.example.com/pubpkg". When empty
	// it is derived from each request.
	PublicURL string `yaml:"public_url"`
	// TrustedProxies lists the IP addresses and CIDR ranges of reverse
	// proxies whose forwarding headers are believed.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// ShutdownTimeout is how long in-flight requests get to finish when the
	// server stops.
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
	RateLimit       RateLimit     `yaml:"rate_limit"`
}

// RateLimit bounds how many requests one client address may make. It is
// off when RequestsPerMinute is zero.
type RateLimit struct {
	// RequestsPerMinute is the sustained rate allowed per client address.
	RequestsPerMinute int `yaml:"requests_per_minute"`
	// Burst is how many requests may come at once before the rate applies.
	// Zero means a tenth of RequestsPerMinute, and at least 10.
	Burst int `yaml:"burst"`
}

// Docs configures hosting of API documentation uploaded for versions.
type Docs struct {
	// Enabled turns uploading and serving on.
	Enabled bool `yaml:"enabled"`
	// MaxUploadSize is the largest documentation archive accepted,
	// compressed.
	MaxUploadSize ByteSize `yaml:"max_upload_size"`
	// Generate makes documentation on the server for versions that are
	// published without any.
	Generate DocsGenerate `yaml:"generate"`
}

// DocsGenerate configures running "dart doc" on the server.
type DocsGenerate struct {
	Enabled bool `yaml:"enabled"`
	// Dart is the dart program, and Flutter the flutter program for
	// packages that need the Flutter SDK; empty leaves those out.
	Dart    string `yaml:"dart"`
	Flutter string `yaml:"flutter"`
	// Timeout bounds the work on one version.
	Timeout time.Duration `yaml:"timeout"`
}

// Metrics configures the Prometheus endpoint. It is off when Addr is empty.
type Metrics struct {
	// Addr is the address a second listener serves /metrics on, as
	// host:port. It has no authentication: bind it where only the
	// monitoring system reaches it.
	Addr string `yaml:"addr"`
}

// EventWebhook is an address that is told about events as they happen.
type EventWebhook struct {
	URL string `yaml:"url"`
	// Secret, if set, signs each delivery: the X-Pubpkg-Signature header
	// is "sha256=" followed by the hex HMAC-SHA256 of the body.
	Secret string `yaml:"secret"`
	// Events limits which events are sent. Empty means all of them.
	Events []string `yaml:"events"`
	// Timeout bounds one delivery attempt. Zero means 10s.
	Timeout time.Duration `yaml:"timeout"`
}

// Events lists the event names a webhook can ask for.
var Events = []string{
	"package.published", "version.retracted", "version.restored",
	"package.discontinued", "package.restored", "version.deleted", "package.deleted",
}

// Log configures logging.
type Log struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

// Database configures the metadata store.
type Database struct {
	// Driver is "sqlite" or "postgres".
	Driver string `yaml:"driver"`
	// Path is the SQLite database file.
	Path string `yaml:"path"`
	// URL is the PostgreSQL connection string, for example
	// "postgres://pubpkg:secret@db.internal:5432/pubpkg?sslmode=require".
	URL string `yaml:"url"`
	// MaxOpenConns is the most connections kept to PostgreSQL.
	MaxOpenConns int `yaml:"max_open_conns"`
}

// Storage configures the blob store.
type Storage struct {
	// Driver is "fs" (a local directory) or "s3" (an S3-compatible bucket).
	Driver string `yaml:"driver"`
	// Path is the directory for the "fs" driver.
	Path string `yaml:"path"`
	S3   S3     `yaml:"s3"`
}

// S3 configures the "s3" storage driver.
type S3 struct {
	// Endpoint is the service's address, such as "http://minio:9000".
	// Empty means Amazon S3.
	Endpoint string `yaml:"endpoint"`
	Region   string `yaml:"region"`
	Bucket   string `yaml:"bucket"`
	// Prefix is put before every object's key.
	Prefix string `yaml:"prefix"`
	// AccessKeyID and SecretAccessKey sign requests. When both are empty
	// the credentials come from the environment, as the AWS tools take
	// them: AWS_ACCESS_KEY_ID, the shared credentials file, or the role of
	// the instance or pod.
	AccessKeyID     string `yaml:"access_key_id"`
	SecretAccessKey string `yaml:"secret_access_key"`
	// PathStyle addresses the bucket as a path, which MinIO and most
	// self-hosted stores need.
	PathStyle bool `yaml:"path_style"`
	// SignedURLs sends clients to the bucket for downloads, with a URL
	// that works for SignedURLTTL, instead of passing the bytes through.
	SignedURLs   bool          `yaml:"signed_urls"`
	SignedURLTTL time.Duration `yaml:"signed_url_ttl"`
	// PublicEndpoint is the address clients reach the bucket at, when it
	// differs from Endpoint. Signed URLs point at it.
	PublicEndpoint string `yaml:"public_endpoint"`
}

// Auth configures who may sign in and what they may do.
type Auth struct {
	// Read says who may read packages: "public" lets anyone, "private"
	// anyone with a token, and "restricted" only those given access to the
	// package. Publishing always requires a token.
	Read string `yaml:"read"`
	// CreatePackages says who may publish a package name that does not
	// exist yet: "members" lets every user, who then administers the
	// package; "granted" only those given publish access to that name.
	CreatePackages string `yaml:"create_packages"`
	// LocalLogin lets people sign in to the web pages with a password.
	LocalLogin bool `yaml:"local_login"`
	// SessionLifetime is how long a browser stays signed in.
	SessionLifetime time.Duration `yaml:"session_lifetime"`
	// MaxTokenLifetime is the longest a new token may be valid. Zero means
	// tokens may be created that never expire.
	MaxTokenLifetime time.Duration `yaml:"max_token_lifetime"`
	// AdminEmails are made administrators when they sign in.
	AdminEmails []string `yaml:"admin_emails"`
	OIDC        OIDC     `yaml:"oidc"`
}

// OIDC configures signing in through an identity provider. It is on when
// Issuer is set.
type OIDC struct {
	Issuer       string `yaml:"issuer"`
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret"`
	// Name is what the sign-in button calls the provider.
	Name string `yaml:"name"`
	// Scopes are requested in addition to "openid".
	Scopes []string `yaml:"scopes"`
	// AllowedDomains, if not empty, lists the email domains that may sign in.
	AllowedDomains []string `yaml:"allowed_domains"`
	// GroupsClaim names the claim that lists a user's groups.
	GroupsClaim string `yaml:"groups_claim"`
	// AllowedGroups, if not empty, lists the groups whose members may sign in.
	AllowedGroups []string `yaml:"allowed_groups"`
	// AdminGroups lists the groups whose members are administrators.
	AdminGroups []string `yaml:"admin_groups"`
	// SyncGroups puts users in the pubpkg groups named like their groups
	// at the provider.
	SyncGroups bool `yaml:"sync_groups"`
}

// Enabled reports whether an identity provider is configured.
func (o OIDC) Enabled() bool { return o.Issuer != "" }

// Upstream configures what happens when a client asks for a package that is
// not hosted here.
type Upstream struct {
	// Mode is "proxy" (fetch the package from URL and serve it from here,
	// keeping a copy), "off" (answer 404) or "redirect" (send the client to
	// URL).
	Mode string `yaml:"mode"`
	// URL is the upstream repository.
	URL string `yaml:"url"`
	// CacheTTL is how long a package listing fetched from upstream is
	// served before upstream is asked whether it changed.
	CacheTTL time.Duration `yaml:"cache_ttl"`
	// Offline, in proxy mode, never contacts upstream: only what was
	// fetched before, or copied with "pubpkg mirror", is served.
	Offline bool `yaml:"offline"`
	// Allow and Deny are package name patterns. A package matching Deny is
	// never served from upstream; if Allow is not empty, only packages
	// matching it are.
	Allow []string `yaml:"allow"`
	Deny  []string `yaml:"deny"`
	// ArchiveHosts are hosts, besides that of URL, that upstream archives
	// may be downloaded from.
	ArchiveHosts []string `yaml:"archive_hosts"`
	// MaxArchiveSize is the largest archive fetched from upstream.
	MaxArchiveSize ByteSize `yaml:"max_archive_size"`
}

// UI configures how the web pages look.
type UI struct {
	// Title names the server in the header and in page titles.
	Title string `yaml:"title"`
	// Tagline is the sentence under the search box of the start page.
	Tagline string `yaml:"tagline"`
	// Logo is the path of an image shown in place of the built-in mark and
	// the title: an .svg, .png, .jpg or .webp file.
	Logo   string   `yaml:"logo"`
	Colors UIColors `yaml:"colors"`
	// TemplatesDir is a directory of templates that replace built-in ones
	// of the same name.
	TemplatesDir string `yaml:"templates_dir"`
	// StaticDir is a directory of files served under /static/ in place of,
	// or in addition to, the built-in ones.
	StaticDir string `yaml:"static_dir"`
}

// UIColors replaces colours of the web pages. Each is a hex colour such as
// "#1967d2"; empty keeps the built-in one.
type UIColors struct {
	// Primary is the colour of links and buttons on a light background.
	Primary string `yaml:"primary"`
	// PrimaryDark is the colour of links on a dark background.
	PrimaryDark string `yaml:"primary_dark"`
	// Header is the background of the bar at the top.
	Header string `yaml:"header"`
	// Banner is the background of the band with the search box.
	Banner string `yaml:"banner"`
	// Footer is the background of the footer.
	Footer string `yaml:"footer"`
}

// Map returns the colours that are set, by the names web.Site.Colors uses.
func (c UIColors) Map() map[string]string {
	out := map[string]string{}
	for name, value := range map[string]string{
		"primary": c.Primary, "primary_dark": c.PrimaryDark, "header": c.Header, "banner": c.Banner, "footer": c.Footer,
	} {
		if value != "" {
			out[name] = value
		}
	}
	return out
}

// Publish configures package uploads.
type Publish struct {
	// MaxArchiveSize is the largest archive accepted, compressed.
	MaxArchiveSize ByteSize `yaml:"max_archive_size"`
	// UpstreamNameCheck refuses a new package whose name exists in the
	// upstream repository.
	UpstreamNameCheck bool    `yaml:"upstream_name_check"`
	Rules             Rules   `yaml:"rules"`
	Webhook           Webhook `yaml:"webhook"`
	// Trusted lists the CI jobs that may publish with the identity token
	// their platform issues, instead of a stored pubpkg token.
	Trusted []TrustedPublisher `yaml:"trusted"`
}

// TrustedPublisher is one rule for publishing from CI without a secret.
type TrustedPublisher struct {
	// Issuer is the platform's token issuer.
	Issuer string `yaml:"issuer"`
	// Audience is what the token must be issued for. Empty means
	// server.public_url.
	Audience string `yaml:"audience"`
	// Claims must all be matched by the token; "*" matches any run of
	// characters.
	Claims map[string]string `yaml:"claims"`
	// User is the pubpkg user the job publishes as.
	User string `yaml:"user"`
	// Packages is the package name or pattern the job may publish.
	Packages string `yaml:"packages"`
}

// Rules are checks every publish must pass.
type Rules struct {
	// NamePattern is a regular expression that package names must match in
	// full.
	NamePattern string `yaml:"name_pattern"`
	// UploaderDomains, if not empty, lists the email domains that may publish.
	UploaderDomains []string `yaml:"uploader_domains"`
	// ForbidGitDependencies and ForbidPathDependencies refuse packages that
	// depend on a git repository or a local path.
	ForbidGitDependencies  bool `yaml:"forbid_git_dependencies"`
	ForbidPathDependencies bool `yaml:"forbid_path_dependencies"`
	// AllowedDependencyHosts, if not empty, lists the repositories that
	// hosted dependencies may come from, besides this server.
	AllowedDependencyHosts []string `yaml:"allowed_dependency_hosts"`
	// NoPrerelease lists package names and patterns that may not publish
	// pre-release versions.
	NoPrerelease []string `yaml:"no_prerelease"`
}

// Webhook configures a service that is asked about every publish.
type Webhook struct {
	URL string `yaml:"url"`
	// Secret signs the request, so that the service can tell it is genuine.
	Secret  string        `yaml:"secret"`
	Timeout time.Duration `yaml:"timeout"`
}

// ByteSize is a number of bytes. In YAML and in environment variables it is
// written as a plain number of bytes or with a unit: "100MiB", "512KiB",
// "1GiB" (powers of 1024) or "100MB", "1GB" (powers of 1000).
type ByteSize int64

var byteUnits = []struct {
	suffix string
	factor int64
}{
	{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30},
	{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9},
	{"B", 1},
}

// ParseByteSize parses a size such as "100MiB".
func ParseByteSize(text string) (ByteSize, error) {
	t := strings.TrimSpace(text)
	factor := int64(1)
	for _, u := range byteUnits {
		if strings.HasSuffix(t, u.suffix) {
			factor = u.factor
			t = strings.TrimSpace(strings.TrimSuffix(t, u.suffix))
			break
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 || (factor > 1 && n > math.MaxInt64/factor) {
		return 0, fmt.Errorf("invalid size %q (examples: 104857600, 100MiB, 1GiB)", text)
	}
	return ByteSize(n * factor), nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (b *ByteSize) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: a size must be a number or a string such as 100MiB", node.Line)
	}
	v, err := ParseByteSize(node.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
	}
	*b = v
	return nil
}

// String formats the size with the largest unit that divides it exactly.
func (b ByteSize) String() string {
	switch n := int64(b); {
	case n >= 1<<30 && n%(1<<30) == 0:
		return strconv.FormatInt(n>>30, 10) + "GiB"
	case n >= 1<<20 && n%(1<<20) == 0:
		return strconv.FormatInt(n>>20, 10) + "MiB"
	case n >= 1<<10 && n%(1<<10) == 0:
		return strconv.FormatInt(n>>10, 10) + "KiB"
	default:
		return strconv.FormatInt(n, 10)
	}
}

var hexColor = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// Values accepted for Auth.Read, Auth.CreatePackages and Upstream.Mode.
var (
	DatabaseDrivers = []string{"sqlite", "postgres"}
	StorageDrivers  = []string{"fs", "s3"}

	ReadModes     = []string{"private", "public", "restricted"}
	CreateModes   = []string{"members", "granted"}
	UpstreamModes = []string{"proxy", "off", "redirect"}
)

// Default returns the configuration used when nothing is set.
func Default() Config {
	return Config{
		Server: Server{
			Addr:            ":4000",
			ShutdownTimeout: 30 * time.Second,
		},
		Log:      Log{Level: "info", Format: "json"},
		Docs:     Docs{Enabled: true, MaxUploadSize: 200 << 20, Generate: DocsGenerate{Dart: "dart", Timeout: 10 * time.Minute}},
		Database: Database{Driver: "sqlite", Path: "data/pubpkg.db", MaxOpenConns: 20},
		Storage: Storage{Driver: "fs", Path: "data/blobs",
			S3: S3{Region: "us-east-1", SignedURLTTL: 15 * time.Minute}},
		Auth: Auth{
			Read:            "private",
			CreatePackages:  "members",
			LocalLogin:      true,
			SessionLifetime: 7 * 24 * time.Hour,
			OIDC:            OIDC{Name: "single sign-on", Scopes: []string{"email", "profile"}, GroupsClaim: "groups"},
		},
		Upstream: Upstream{Mode: "proxy", URL: "https://pub.dev", CacheTTL: 10 * time.Minute, MaxArchiveSize: 256 << 20},
		UI:       UI{Title: "pubpkg"},
		Publish:  Publish{MaxArchiveSize: 100 << 20, Webhook: Webhook{Timeout: 10 * time.Second}},
	}
}

// EnvPrefix starts the name of every environment variable pubpkg reads.
const EnvPrefix = "PUBPKG_"

// envVars maps environment variables to the settings they override.
//
// Unknown PUBPKG_* variables are ignored on purpose: Kubernetes injects
// variables such as PUBPKG_PORT and PUBPKG_SERVICE_HOST into every pod when a
// Service is named "pubpkg", and those must not stop the server.
var envVars = []struct {
	name string
	set  func(c *Config, value string) error
}{
	{"SERVER_ADDR", func(c *Config, v string) error { c.Server.Addr = v; return nil }},
	{"SERVER_PUBLIC_URL", func(c *Config, v string) error { c.Server.PublicURL = v; return nil }},
	{"SERVER_TRUSTED_PROXIES", list(func(c *Config) *[]string { return &c.Server.TrustedProxies })},
	{"SERVER_SHUTDOWN_TIMEOUT", duration(func(c *Config) *time.Duration { return &c.Server.ShutdownTimeout })},
	{"SERVER_RATE_LIMIT_REQUESTS_PER_MINUTE", integer(func(c *Config) *int { return &c.Server.RateLimit.RequestsPerMinute })},
	{"SERVER_RATE_LIMIT_BURST", integer(func(c *Config) *int { return &c.Server.RateLimit.Burst })},
	{"LOG_LEVEL", func(c *Config, v string) error { c.Log.Level = v; return nil }},
	{"LOG_FORMAT", func(c *Config, v string) error { c.Log.Format = v; return nil }},
	{"DATABASE_DRIVER", func(c *Config, v string) error { c.Database.Driver = v; return nil }},
	{"DATABASE_PATH", func(c *Config, v string) error { c.Database.Path = v; return nil }},
	{"STORAGE_DRIVER", func(c *Config, v string) error { c.Storage.Driver = v; return nil }},
	{"DATABASE_URL", func(c *Config, v string) error { c.Database.URL = v; return nil }},
	{"DATABASE_MAX_OPEN_CONNS", integer(func(c *Config) *int { return &c.Database.MaxOpenConns })},
	{"STORAGE_PATH", func(c *Config, v string) error { c.Storage.Path = v; return nil }},
	{"STORAGE_S3_ENDPOINT", func(c *Config, v string) error { c.Storage.S3.Endpoint = v; return nil }},
	{"STORAGE_S3_REGION", func(c *Config, v string) error { c.Storage.S3.Region = v; return nil }},
	{"STORAGE_S3_BUCKET", func(c *Config, v string) error { c.Storage.S3.Bucket = v; return nil }},
	{"STORAGE_S3_PREFIX", func(c *Config, v string) error { c.Storage.S3.Prefix = v; return nil }},
	{"STORAGE_S3_ACCESS_KEY_ID", func(c *Config, v string) error { c.Storage.S3.AccessKeyID = v; return nil }},
	{"STORAGE_S3_SECRET_ACCESS_KEY", func(c *Config, v string) error { c.Storage.S3.SecretAccessKey = v; return nil }},
	{"STORAGE_S3_PATH_STYLE", boolean(func(c *Config) *bool { return &c.Storage.S3.PathStyle })},
	{"STORAGE_S3_SIGNED_URLS", boolean(func(c *Config) *bool { return &c.Storage.S3.SignedURLs })},
	{"STORAGE_S3_SIGNED_URL_TTL", duration(func(c *Config) *time.Duration { return &c.Storage.S3.SignedURLTTL })},
	{"STORAGE_S3_PUBLIC_ENDPOINT", func(c *Config, v string) error { c.Storage.S3.PublicEndpoint = v; return nil }},
	{"METRICS_ADDR", func(c *Config, v string) error { c.Metrics.Addr = v; return nil }},
	{"DOCS_ENABLED", boolean(func(c *Config) *bool { return &c.Docs.Enabled })},
	{"DOCS_GENERATE_ENABLED", boolean(func(c *Config) *bool { return &c.Docs.Generate.Enabled })},
	{"DOCS_GENERATE_DART", func(c *Config, v string) error { c.Docs.Generate.Dart = v; return nil }},
	{"DOCS_GENERATE_FLUTTER", func(c *Config, v string) error { c.Docs.Generate.Flutter = v; return nil }},
	{"DOCS_GENERATE_TIMEOUT", duration(func(c *Config) *time.Duration { return &c.Docs.Generate.Timeout })},
	{"DOCS_MAX_UPLOAD_SIZE", func(c *Config, v string) error {
		size, err := ParseByteSize(v)
		if err != nil {
			return err
		}
		c.Docs.MaxUploadSize = size
		return nil
	}},
	{"AUTH_READ", func(c *Config, v string) error { c.Auth.Read = v; return nil }},
	{"AUTH_CREATE_PACKAGES", func(c *Config, v string) error { c.Auth.CreatePackages = v; return nil }},
	{"AUTH_LOCAL_LOGIN", boolean(func(c *Config) *bool { return &c.Auth.LocalLogin })},
	{"AUTH_SESSION_LIFETIME", duration(func(c *Config) *time.Duration { return &c.Auth.SessionLifetime })},
	{"AUTH_MAX_TOKEN_LIFETIME", duration(func(c *Config) *time.Duration { return &c.Auth.MaxTokenLifetime })},
	{"AUTH_ADMIN_EMAILS", list(func(c *Config) *[]string { return &c.Auth.AdminEmails })},
	{"AUTH_OIDC_ISSUER", func(c *Config, v string) error { c.Auth.OIDC.Issuer = v; return nil }},
	{"AUTH_OIDC_CLIENT_ID", func(c *Config, v string) error { c.Auth.OIDC.ClientID = v; return nil }},
	{"AUTH_OIDC_CLIENT_SECRET", func(c *Config, v string) error { c.Auth.OIDC.ClientSecret = v; return nil }},
	{"AUTH_OIDC_NAME", func(c *Config, v string) error { c.Auth.OIDC.Name = v; return nil }},
	{"AUTH_OIDC_SCOPES", list(func(c *Config) *[]string { return &c.Auth.OIDC.Scopes })},
	{"AUTH_OIDC_ALLOWED_DOMAINS", list(func(c *Config) *[]string { return &c.Auth.OIDC.AllowedDomains })},
	{"AUTH_OIDC_GROUPS_CLAIM", func(c *Config, v string) error { c.Auth.OIDC.GroupsClaim = v; return nil }},
	{"AUTH_OIDC_ALLOWED_GROUPS", list(func(c *Config) *[]string { return &c.Auth.OIDC.AllowedGroups })},
	{"AUTH_OIDC_ADMIN_GROUPS", list(func(c *Config) *[]string { return &c.Auth.OIDC.AdminGroups })},
	{"AUTH_OIDC_SYNC_GROUPS", boolean(func(c *Config) *bool { return &c.Auth.OIDC.SyncGroups })},
	{"UPSTREAM_MODE", func(c *Config, v string) error { c.Upstream.Mode = v; return nil }},
	{"UPSTREAM_URL", func(c *Config, v string) error { c.Upstream.URL = v; return nil }},
	{"UPSTREAM_CACHE_TTL", duration(func(c *Config) *time.Duration { return &c.Upstream.CacheTTL })},
	{"UPSTREAM_OFFLINE", boolean(func(c *Config) *bool { return &c.Upstream.Offline })},
	{"UPSTREAM_ALLOW", list(func(c *Config) *[]string { return &c.Upstream.Allow })},
	{"UPSTREAM_DENY", list(func(c *Config) *[]string { return &c.Upstream.Deny })},
	{"UPSTREAM_ARCHIVE_HOSTS", list(func(c *Config) *[]string { return &c.Upstream.ArchiveHosts })},
	{"UPSTREAM_MAX_ARCHIVE_SIZE", func(c *Config, v string) error {
		size, err := ParseByteSize(v)
		if err != nil {
			return err
		}
		c.Upstream.MaxArchiveSize = size
		return nil
	}},
	{"PUBLISH_MAX_ARCHIVE_SIZE", func(c *Config, v string) error {
		size, err := ParseByteSize(v)
		if err != nil {
			return err
		}
		c.Publish.MaxArchiveSize = size
		return nil
	}},
	{"PUBLISH_UPSTREAM_NAME_CHECK", boolean(func(c *Config) *bool { return &c.Publish.UpstreamNameCheck })},
	{"PUBLISH_RULES_NAME_PATTERN", func(c *Config, v string) error { c.Publish.Rules.NamePattern = v; return nil }},
	{"PUBLISH_RULES_UPLOADER_DOMAINS", list(func(c *Config) *[]string { return &c.Publish.Rules.UploaderDomains })},
	{"PUBLISH_RULES_FORBID_GIT_DEPENDENCIES", boolean(func(c *Config) *bool { return &c.Publish.Rules.ForbidGitDependencies })},
	{"PUBLISH_RULES_FORBID_PATH_DEPENDENCIES", boolean(func(c *Config) *bool { return &c.Publish.Rules.ForbidPathDependencies })},
	{"PUBLISH_RULES_ALLOWED_DEPENDENCY_HOSTS", list(func(c *Config) *[]string { return &c.Publish.Rules.AllowedDependencyHosts })},
	{"PUBLISH_RULES_NO_PRERELEASE", list(func(c *Config) *[]string { return &c.Publish.Rules.NoPrerelease })},
	{"PUBLISH_WEBHOOK_URL", func(c *Config, v string) error { c.Publish.Webhook.URL = v; return nil }},
	{"PUBLISH_WEBHOOK_SECRET", func(c *Config, v string) error { c.Publish.Webhook.Secret = v; return nil }},
	{"PUBLISH_WEBHOOK_TIMEOUT", duration(func(c *Config) *time.Duration { return &c.Publish.Webhook.Timeout })},
	{"UI_TITLE", func(c *Config, v string) error { c.UI.Title = v; return nil }},
	{"UI_TAGLINE", func(c *Config, v string) error { c.UI.Tagline = v; return nil }},
	{"UI_LOGO", func(c *Config, v string) error { c.UI.Logo = v; return nil }},
	{"UI_COLORS_PRIMARY", func(c *Config, v string) error { c.UI.Colors.Primary = v; return nil }},
	{"UI_COLORS_PRIMARY_DARK", func(c *Config, v string) error { c.UI.Colors.PrimaryDark = v; return nil }},
	{"UI_COLORS_HEADER", func(c *Config, v string) error { c.UI.Colors.Header = v; return nil }},
	{"UI_COLORS_BANNER", func(c *Config, v string) error { c.UI.Colors.Banner = v; return nil }},
	{"UI_COLORS_FOOTER", func(c *Config, v string) error { c.UI.Colors.Footer = v; return nil }},
	{"UI_TEMPLATES_DIR", func(c *Config, v string) error { c.UI.TemplatesDir = v; return nil }},
	{"UI_STATIC_DIR", func(c *Config, v string) error { c.UI.StaticDir = v; return nil }},
}

// list, boolean and duration make setters for settings of those kinds. A
// list is written with commas between its items.
func list(field func(*Config) *[]string) func(*Config, string) error {
	return func(c *Config, v string) error {
		var items []string
		for _, item := range strings.Split(v, ",") {
			if item = strings.TrimSpace(item); item != "" {
				items = append(items, item)
			}
		}
		*field(c) = items
		return nil
	}
}

func boolean(field func(*Config) *bool) func(*Config, string) error {
	return func(c *Config, v string) error {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("%q is not true or false", v)
		}
		*field(c) = b
		return nil
	}
}

func integer(field func(*Config) *int) func(*Config, string) error {
	return func(c *Config, v string) error {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("%q is not a whole number", v)
		}
		*field(c) = n
		return nil
	}
}

func duration(field func(*Config) *time.Duration) func(*Config, string) error {
	return func(c *Config, v string) error {
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("%q is not a duration (examples: 30s, 12h, 720h)", v)
		}
		*field(c) = d
		return nil
	}
}

// EnvVarNames returns the environment variables Load reads, for help text.
func EnvVarNames() []string {
	names := make([]string, len(envVars))
	for i, e := range envVars {
		names[i] = EnvPrefix + e.name
	}
	return names
}

// Load builds the configuration. file may be empty, in which case no file is
// read. lookupEnv is normally os.LookupEnv. Each override is applied last,
// which is how command-line flags take precedence. The result is validated.
func Load(file string, lookupEnv func(string) (string, bool), overrides ...func(*Config)) (Config, error) {
	cfg := Default()

	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return Config{}, fmt.Errorf("config: %w", err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(data))
		// A misspelled key is an error, not a silently ignored setting.
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("config: %s: %w", file, err)
		}
	}

	for _, e := range envVars {
		name := EnvPrefix + e.name
		if v, ok := lookupEnv(name); ok {
			if err := e.set(&cfg, v); err != nil {
				return Config{}, fmt.Errorf("config: %s: %w", name, err)
			}
		}
	}

	for _, o := range overrides {
		o(&cfg)
	}

	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}

// validate checks the configuration and normalises PublicURL. It reports
// every problem it finds, not only the first.
func (c *Config) validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if g := c.Docs.Generate; g.Enabled {
		switch {
		case !c.Docs.Enabled:
			add("docs.generate.enabled needs docs.enabled")
		case g.Dart == "":
			add("docs.generate.dart must name the dart program")
		case g.Timeout < 30*time.Second || g.Timeout > 2*time.Hour:
			add("docs.generate.timeout must be between 30s and 2h")
		}
	}
	if c.Docs.Enabled && c.Docs.MaxUploadSize <= 0 {
		add("docs.max_upload_size must be more than zero")
	}

	if len(c.Publish.Trusted) == 0 {
		c.Publish.Trusted = nil // "[]" is the same as left out
	}
	for i := range c.Publish.Trusted {
		t := &c.Publish.Trusted[i]
		where := fmt.Sprintf("publish.trusted[%d]", i)
		t.Issuer = strings.TrimRight(strings.TrimSpace(t.Issuer), "/")
		t.User = strings.ToLower(strings.TrimSpace(t.User))
		if t.Audience == "" {
			t.Audience = c.Server.PublicURL
		}
		if u, err := url.Parse(t.Issuer); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			add("%s.issuer %q must be an http(s) URL, such as https://token.actions.githubusercontent.com", where, t.Issuer)
		}
		if t.Audience == "" {
			add("%s.audience is empty: set it, or server.public_url, so that tokens issued for other services are not accepted", where)
		}
		if len(t.Claims) == 0 {
			add("%s.claims is empty: without a claim such as repository, every job on that platform could publish", where)
		}
		for name, pattern := range t.Claims {
			if name == "" || strings.Trim(pattern, "*") == "" {
				add("%s.claims: %q: %q matches everything; name what the job must be", where, name, pattern)
			}
		}
		if !strings.Contains(t.User, "@") {
			add("%s.user %q must be the email address of a pubpkg user", where, t.User)
		}
		if t.Packages == "" {
			add("%s.packages is empty: name the package, or a pattern such as acme_*, that the job may publish", where)
		} else if err := access.ValidatePattern(t.Packages); err != nil {
			add("%s.packages %q: %v", where, t.Packages, err)
		}
	}

	// A list written as "[]" is the same as one left out.
	for _, l := range []*[]string{
		&c.Server.TrustedProxies, &c.Auth.AdminEmails, &c.Auth.OIDC.Scopes, &c.Auth.OIDC.AllowedDomains,
		&c.Auth.OIDC.AllowedGroups, &c.Auth.OIDC.AdminGroups, &c.Publish.Rules.UploaderDomains,
		&c.Publish.Rules.AllowedDependencyHosts, &c.Publish.Rules.NoPrerelease,
		&c.Upstream.Allow, &c.Upstream.Deny, &c.Upstream.ArchiveHosts,
	} {
		if len(*l) == 0 {
			*l = nil
		}
	}

	if _, _, err := net.SplitHostPort(c.Server.Addr); err != nil {
		add("server.addr %q must be host:port, for example \":4000\"", c.Server.Addr)
	}

	if c.Server.PublicURL != "" {
		u, err := normalizePublicURL(c.Server.PublicURL)
		if err != nil {
			add("server.public_url %q %v", c.Server.PublicURL, err)
		} else {
			c.Server.PublicURL = u
		}
	}

	for _, p := range c.Server.TrustedProxies {
		if _, err := netip.ParseAddr(p); err == nil {
			continue
		}
		if _, err := netip.ParsePrefix(p); err == nil {
			continue
		}
		add("server.trusted_proxies entry %q must be an IP address or a CIDR range", p)
	}

	if c.Server.ShutdownTimeout <= 0 {
		add("server.shutdown_timeout must be positive")
	}

	if !slices.Contains(logging.Levels, strings.ToLower(c.Log.Level)) {
		add("log.level %q must be one of %s", c.Log.Level, strings.Join(logging.Levels, ", "))
	}
	if !slices.Contains(logging.Formats, strings.ToLower(c.Log.Format)) {
		add("log.format %q must be one of %s", c.Log.Format, strings.Join(logging.Formats, ", "))
	}

	switch c.Database.Driver {
	case "sqlite":
		if c.Database.Path == "" {
			add("database.path must not be empty")
		}
	case "postgres":
		if strings.TrimSpace(c.Database.URL) == "" {
			add("database.url must be set when database.driver is postgres, for example postgres://user:password@host:5432/pubpkg")
		}
		if c.Database.MaxOpenConns < 1 {
			add("database.max_open_conns must be at least 1")
		}
	default:
		add("database.driver %q must be one of %s", c.Database.Driver, strings.Join(DatabaseDrivers, ", "))
	}

	switch s3 := &c.Storage.S3; c.Storage.Driver {
	case "fs":
		if c.Storage.Path == "" {
			add("storage.path must not be empty")
		}
		if s3.SignedURLs {
			add("storage.s3.signed_urls needs storage.driver s3")
		}
	case "s3":
		if s3.Bucket == "" {
			add("storage.s3.bucket must be set when storage.driver is s3")
		}
		if (s3.AccessKeyID == "") != (s3.SecretAccessKey == "") {
			add("storage.s3.access_key_id and storage.s3.secret_access_key must be set together, or both left empty to use the environment's credentials")
		}
		for name, e := range map[string]string{"endpoint": s3.Endpoint, "public_endpoint": s3.PublicEndpoint} {
			if e == "" {
				continue
			}
			full := e
			if !strings.Contains(full, "://") {
				full = "https://" + full
			}
			if u, err := url.Parse(full); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
				strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
				add("storage.s3.%s %q must be an address such as https://s3.eu-central-1.amazonaws.com or http://minio:9000, without a path", name, e)
			}
		}
		if s3.SignedURLTTL < time.Minute || s3.SignedURLTTL > 24*time.Hour {
			add("storage.s3.signed_url_ttl must be between 1m and 24h")
		}
		if s3.PublicEndpoint != "" && !s3.SignedURLs {
			add("storage.s3.public_endpoint is only used with storage.s3.signed_urls")
		}
	default:
		add("storage.driver %q must be one of %s", c.Storage.Driver, strings.Join(StorageDrivers, ", "))
	}

	if c.Metrics.Addr != "" {
		if _, _, err := net.SplitHostPort(c.Metrics.Addr); err != nil {
			add("metrics.addr %q must be host:port, for example \":9100\"", c.Metrics.Addr)
		} else if c.Metrics.Addr == c.Server.Addr {
			add("metrics.addr must differ from server.addr: metrics are served by a listener of their own")
		}
	}
	if rl := c.Server.RateLimit; rl.RequestsPerMinute < 0 || rl.Burst < 0 {
		add("server.rate_limit.requests_per_minute and server.rate_limit.burst must not be negative; 0 turns the limit off")
	}
	if len(c.Webhooks) == 0 {
		c.Webhooks = nil
	}
	for i := range c.Webhooks {
		h := &c.Webhooks[i]
		if u, err := url.Parse(h.URL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			add("webhooks[%d].url %q must be an http or https URL", i, h.URL)
		}
		if len(h.Events) == 0 {
			h.Events = nil
		}
		for _, e := range h.Events {
			if !slices.Contains(Events, e) {
				add("webhooks[%d].events entry %q must be one of %s", i, e, strings.Join(Events, ", "))
			}
		}
		if h.Timeout == 0 {
			h.Timeout = 10 * time.Second
		}
		if h.Timeout < 0 || h.Timeout > 2*time.Minute {
			add("webhooks[%d].timeout must be between 1ms and 2m", i)
		}
	}

	if !slices.Contains(ReadModes, c.Auth.Read) {
		add("auth.read %q must be one of %s", c.Auth.Read, strings.Join(ReadModes, ", "))
	}

	if !slices.Contains(CreateModes, c.Auth.CreatePackages) {
		add("auth.create_packages %q must be one of %s", c.Auth.CreatePackages, strings.Join(CreateModes, ", "))
	}
	if c.Auth.SessionLifetime < time.Minute {
		add("auth.session_lifetime must be at least 1m")
	}
	if c.Auth.MaxTokenLifetime < 0 {
		add("auth.max_token_lifetime must not be negative; 0 means no limit")
	}
	for _, e := range c.Auth.AdminEmails {
		if !strings.Contains(e, "@") {
			add("auth.admin_emails entry %q must be an email address", e)
		}
	}
	if o := c.Auth.OIDC; o.Enabled() {
		if u, err := normalizePublicURL(o.Issuer); err != nil {
			add("auth.oidc.issuer %q %v", o.Issuer, err)
		} else if u != o.Issuer && u+"/" != o.Issuer {
			add("auth.oidc.issuer %q is not in the form the provider publishes it; did you mean %q?", o.Issuer, u)
		}
		if o.ClientID == "" {
			add("auth.oidc.client_id must be set when auth.oidc.issuer is")
		}
		if o.GroupsClaim == "" {
			add("auth.oidc.groups_claim must not be empty")
		}
		if strings.TrimSpace(o.Name) == "" {
			add("auth.oidc.name must not be empty")
		}
	} else if o.ClientID != "" || o.ClientSecret != "" {
		add("auth.oidc.issuer must be set when auth.oidc.client_id or auth.oidc.client_secret is")
	}

	c.UI.Title, c.UI.Tagline = strings.TrimSpace(c.UI.Title), strings.TrimSpace(c.UI.Tagline)
	if len(c.UI.Title) > 60 {
		add("ui.title must be at most 60 characters")
	}
	if len(c.UI.Tagline) > 200 {
		add("ui.tagline must be at most 200 characters")
	}
	for name, value := range c.UI.Colors.Map() {
		if !hexColor.MatchString(value) {
			add("ui.colors.%s %q must be a hex colour such as #1967d2", name, value)
		}
	}
	if !slices.Contains(UpstreamModes, c.Upstream.Mode) {
		add("upstream.mode %q must be one of %s", c.Upstream.Mode, strings.Join(UpstreamModes, ", "))
	}
	if u, err := normalizePublicURL(c.Upstream.URL); err != nil {
		add("upstream.url %q %v", c.Upstream.URL, err)
	} else {
		c.Upstream.URL = u
	}
	if c.Upstream.CacheTTL < time.Second || c.Upstream.CacheTTL > 30*24*time.Hour {
		add("upstream.cache_ttl must be between 1s and 720h")
	}
	if c.Upstream.MaxArchiveSize <= 0 {
		add("upstream.max_archive_size must be positive")
	}
	for _, p := range c.Upstream.Allow {
		if err := access.ValidatePattern(p); err != nil {
			add("upstream.allow entry %q: %v", p, err)
		}
	}
	for _, p := range c.Upstream.Deny {
		if err := access.ValidatePattern(p); err != nil {
			add("upstream.deny entry %q: %v", p, err)
		}
	}
	for i, h := range c.Upstream.ArchiveHosts {
		// A host, with a port if it has one; not an address with a path.
		h = strings.ToLower(strings.TrimSpace(h))
		if u, err := url.Parse("//" + h); err != nil || h == "" || u.Host != h || u.Hostname() == "" {
			add("upstream.archive_hosts entry %q must be a host name such as storage.example.com", c.Upstream.ArchiveHosts[i])
		}
		c.Upstream.ArchiveHosts[i] = h
	}
	if c.Upstream.Offline && c.Upstream.Mode != "proxy" {
		add("upstream.offline needs upstream.mode to be proxy")
	}

	if c.Publish.MaxArchiveSize <= 0 {
		add("publish.max_archive_size must be positive")
	}
	if p := c.Publish.Rules.NamePattern; p != "" {
		if _, err := regexp.Compile(p); err != nil {
			add("publish.rules.name_pattern %q is not a valid regular expression: %v", p, err)
		}
	}
	for _, p := range c.Publish.Rules.NoPrerelease {
		if err := access.ValidatePattern(p); err != nil {
			add("publish.rules.no_prerelease entry %q: %v", p, err)
		}
	}
	for _, h := range c.Publish.Rules.AllowedDependencyHosts {
		if _, err := normalizePublicURL(h); err != nil {
			add("publish.rules.allowed_dependency_hosts entry %q %v", h, err)
		}
	}
	if w := c.Publish.Webhook; w.URL != "" {
		if _, err := normalizePublicURL(w.URL); err != nil {
			add("publish.webhook.url %q %v", w.URL, err)
		}
		if w.Timeout <= 0 {
			add("publish.webhook.timeout must be positive")
		}
	} else if w.Secret != "" {
		add("publish.webhook.url must be set when publish.webhook.secret is")
	}

	return errors.Join(errs...)
}

// normalizePublicURL enforces the rules the pub repository specification
// places on a hosted URL and returns it without a trailing slash.
func normalizePublicURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("is not a valid URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", errors.New("must start with http:// or https://")
	case u.Host == "":
		return "", errors.New("must include a host")
	case u.User != nil:
		return "", errors.New("must not include a username or password")
	case u.RawQuery != "" || u.ForceQuery:
		return "", errors.New("must not include a query string")
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return "", errors.New("must not include a fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}
