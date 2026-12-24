// Command pubpkg is a self-hosted package repository for Dart and Flutter.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/api/admin"
	"github.com/kem-labs/pubpkg/internal/api/pub"
	"github.com/kem-labs/pubpkg/internal/archive"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/baseurl"
	"github.com/kem-labs/pubpkg/internal/catalog"
	"github.com/kem-labs/pubpkg/internal/config"
	"github.com/kem-labs/pubpkg/internal/docgen"
	"github.com/kem-labs/pubpkg/internal/docs"
	"github.com/kem-labs/pubpkg/internal/events"
	"github.com/kem-labs/pubpkg/internal/logging"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/metrics"
	"github.com/kem-labs/pubpkg/internal/policy"
	"github.com/kem-labs/pubpkg/internal/registry"
	"github.com/kem-labs/pubpkg/internal/server"
	"github.com/kem-labs/pubpkg/internal/stats"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/upstream"
	"github.com/kem-labs/pubpkg/internal/version"
	"github.com/kem-labs/pubpkg/internal/web"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.LookupEnv, nil))
}

const usage = `pubpkg is a self-hosted package repository for Dart and Flutter.

Usage:
  pubpkg serve [flags]       Run the server
  pubpkg user  COMMAND       Manage users: create, list, update
  pubpkg token COMMAND       Manage access tokens: create, list, revoke
  pubpkg group COMMAND       Manage groups: create, list, delete, add, remove
  pubpkg grant COMMAND       Manage access to packages: add, list, remove
  pubpkg package COMMAND     Manage packages: retract, discontinue, delete
  pubpkg login               Set up this machine's Dart client for a server
  pubpkg docs upload         Upload a version's API documentation to a server
  pubpkg mirror [PACKAGE...] Copy packages from the upstream repository
  pubpkg backup FILE         Copy the database and the archives into one file
  pubpkg restore FILE        Restore from a file made by backup
  pubpkg version             Print the version
  pubpkg help                Show this help

Run a command with -h for its flags. To get started:
  pubpkg user create --email you@example.com --role admin --password-stdin
`

// cli carries what every command needs.
type cli struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	lookupEnv      func(string) (string, bool)
}

// run is main without the process-global state, so tests can drive it.
// onListen, when not nil, is told the address the server bound to.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, lookupEnv func(string) (string, bool), onListen func(net.Addr)) int {
	c := &cli{stdin: stdin, stdout: stdout, stderr: stderr, lookupEnv: lookupEnv}
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return c.serve(ctx, args[1:], onListen)
	case "token":
		return c.token(ctx, args[1:])
	case "user":
		return c.user(ctx, args[1:])
	case "group":
		return c.group(ctx, args[1:])
	case "grant":
		return c.grant(ctx, args[1:])
	case "mirror":
		return c.mirror(ctx, args[1:])
	case "package":
		return c.pkg(ctx, args[1:])
	case "docs":
		return c.docs(ctx, args[1:])
	case "login":
		return c.login(ctx, args[1:])
	case "backup":
		return c.backup(ctx, args[1:])
	case "restore":
		return c.restore(ctx, args[1:])
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, version.String())
		return 0
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "pubpkg: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// flagSet returns a flag set with the --config flag every command shares.
func (c *cli) flagSet(name, synopsis string) (*flag.FlagSet, *string) {
	fl := flag.NewFlagSet(name, flag.ContinueOnError)
	fl.SetOutput(c.stderr)
	configFile := fl.String("config", "", "path to a YAML configuration `file` (or set "+config.EnvPrefix+"CONFIG)")
	fl.Usage = func() {
		fmt.Fprintf(c.stderr, "Usage: %s\n\nFlags:\n", synopsis)
		fl.PrintDefaults()
		fmt.Fprintf(c.stderr, "\nEnvironment variables (override the file, overridden by flags):\n  %s\n",
			strings.Join(config.EnvVarNames(), "\n  "))
	}
	return fl, configFile
}

// parse parses args and reports the exit code to use when it returns false.
func parse(fl *flag.FlagSet, args []string) (ok bool, code int) {
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return false, 0
		}
		return false, 2
	}
	return true, 0
}

func (c *cli) loadConfig(file string, overrides ...func(*config.Config)) (config.Config, bool) {
	if file == "" {
		file, _ = c.lookupEnv(config.EnvPrefix + "CONFIG")
	}
	cfg, err := config.Load(file, c.lookupEnv, overrides...)
	if err != nil {
		fmt.Fprintf(c.stderr, "pubpkg: %v\n", err)
		return config.Config{}, false
	}
	return cfg, true
}

// uploadMaxAge is how long an upload may wait to be finalized. The client
// finalizes straight after uploading, so anything older was abandoned.
const (
	uploadMaxAge = time.Hour
	cleanupEvery = 10 * time.Minute
)

func (c *cli) serve(ctx context.Context, args []string, onListen func(net.Addr)) int {
	fl, configFile := c.flagSet("pubpkg serve", "pubpkg serve [flags]")
	addr := fl.String("addr", "", "`address` to listen on, as host:port (default \":4000\")")
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() > 0 {
		fmt.Fprintf(c.stderr, "pubpkg serve: unexpected argument %q\n", fl.Arg(0))
		return 2
	}

	cfg, ok := c.loadConfig(*configFile, func(cfg *config.Config) {
		if *addr != "" {
			cfg.Server.Addr = *addr
		}
	})
	if !ok {
		return 2
	}

	logger, err := logging.New(c.stdout, cfg.Log.Level, cfg.Log.Format)
	if err != nil {
		fmt.Fprintf(c.stderr, "pubpkg: %v\n", err)
		return 2
	}
	fail := func(msg string, err error) int {
		logger.Error(msg, "error", err)
		return 1
	}

	metaStore, err := openMeta(ctx, cfg)
	if err != nil {
		return fail("opening the database", err)
	}
	defer metaStore.Close()

	blobStore, err := openBlobs(cfg)
	if err != nil {
		return fail("opening blob storage", err)
	}

	base, err := baseurl.New(cfg.Server.PublicURL, cfg.Server.TrustedProxies)
	if err != nil {
		return fail("configuring the public URL", err)
	}

	engine := &access.Engine{
		Store:  metaStore,
		Policy: access.Policy{ReadMode: cfg.Auth.Read, CreateMode: cfg.Auth.CreatePackages},
	}
	recorder := &audit.Recorder{Store: metaStore, Logger: logger}
	management := &manage.Service{
		Meta: metaStore, Access: engine, Audit: recorder, MaxTokenLifetime: cfg.Auth.MaxTokenLifetime,
		Blobs: blobStore, Logger: logger,
	}

	// Metrics are collected only when something is there to read them.
	var mx *metrics.Metrics
	if cfg.Metrics.Addr != "" {
		mx = metrics.New(version.String(), func(ctx context.Context) (metrics.Counts, error) {
			names, err := metaStore.ListPackageNames(ctx)
			if err != nil {
				return metrics.Counts{}, err
			}
			cache, err := metaStore.UpstreamTotals(ctx)
			if err != nil {
				return metrics.Counts{}, err
			}
			return metrics.Counts{Packages: len(names), UpstreamBytes: cache.Bytes, UpstreamArchive: cache.Archives}, nil
		})
	}
	hooks := newDispatcher(cfg, logger)
	hooks.OnResult = mx.Webhook
	hooks.Start()
	management.Events = hooks

	maxArchive := int64(cfg.Publish.MaxArchiveSize)
	reg := &registry.Service{
		Meta:            metaStore,
		Blobs:           blobStore,
		Logger:          logger,
		MaxArchiveBytes: maxArchive,
		Limits:          archive.DefaultLimits,
		Access:          engine,
		Audit:           recorder,
		Rules:           publishRules(cfg.Publish.Rules),
	}
	if cfg.Publish.UpstreamNameCheck {
		reg.Upstream = &policy.Upstream{URL: cfg.Upstream.URL, Client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: noRedirects}}
	}
	if w := cfg.Publish.Webhook; w.URL != "" {
		reg.Webhook = &policy.Webhook{URL: w.URL, Secret: w.Secret, Client: &http.Client{Timeout: w.Timeout, CheckRedirect: noRedirects}}
	}

	index := &catalog.Catalog{
		Meta: metaStore, Blobs: blobStore, Registry: reg, Access: engine, Limits: archive.DefaultLimits, Logger: logger,
	}
	reg.OnPublish = index.Published
	reg.Notify = func(ctx context.Context, v meta.Version, newPackage bool) {
		mx.Published()
		hooks.Emit(ctx, events.Event{
			Type: events.PackagePublished, Actor: v.Uploader, Package: v.Package, Version: v.Version,
			Details: map[string]any{"new_package": newPackage, "archive_sha256": v.ArchiveSHA256, "archive_size": v.ArchiveSize},
		})
	}
	management.Reindex = index.Index
	downloads := &stats.Recorder{Store: metaStore, Logger: logger}

	tokens := &auth.Authenticator{Store: metaStore}
	if len(cfg.Publish.Trusted) > 0 {
		trusted := &auth.Trusted{Users: metaStore, Logger: logger}
		for _, t := range cfg.Publish.Trusted {
			trusted.Rules = append(trusted.Rules, auth.TrustedRule{
				Issuer: t.Issuer, Audience: t.Audience, Claims: t.Claims, User: t.User, Packages: t.Packages,
			})
		}
		tokens.Trusted = trusted
	}
	sessions := &auth.Sessions{Store: metaStore, Lifetime: cfg.Auth.SessionLifetime}
	api := &pub.API{
		Registry:        reg,
		Auth:            tokens,
		Access:          engine,
		Uploaders:       management,
		Base:            base,
		Logger:          logger,
		UpstreamMode:    cfg.Upstream.Mode,
		UpstreamURL:     cfg.Upstream.URL,
		MaxArchiveBytes: maxArchive,
		Sessions:        sessions,
		Downloads:       downloads,
		Metrics:         mx,
	}
	var generator *docgen.Generator
	if cfg.Docs.Enabled {
		documentation := &docs.Service{Blobs: blobStore}
		api.Docs, api.MaxDocsBytes, api.Audit = documentation, int64(cfg.Docs.MaxUploadSize), recorder
		management.Docs = documentation
		if cfg.Docs.Generate.Enabled {
			if generator, err = newGenerator(cfg, documentation, tokens, metaStore, logger); err != nil {
				return fail("starting documentation generation", err)
			}
			defer os.RemoveAll(generator.WorkDir)
			notify := reg.Notify
			reg.Notify = func(ctx context.Context, v meta.Version, newPackage bool) {
				notify(ctx, v, newPackage)
				generator.Enqueue(docgen.Job{Package: v.Package, Version: v.Canonical, Uploader: v.Uploader, Open: func(ctx context.Context) (io.ReadCloser, error) {
					rc, _, err := blobStore.Open(ctx, v.ArchiveKey)
					return rc, err
				}})
			}
		}
	}
	if cfg.Storage.Driver == "s3" && cfg.Storage.S3.SignedURLs {
		api.Signer, _ = blobStore.(blob.Signer)
		api.SignedURLTTL = cfg.Storage.S3.SignedURLTTL
	}
	if cfg.Upstream.Mode == pub.UpstreamProxy {
		proxy := newUpstream(cfg, metaStore, blobStore, logger)
		api.Upstream, management.Upstream = proxy, proxy
	}
	adminAPI := &admin.API{
		Manage:   management,
		Identify: &auth.Identifier{Tokens: tokens, Sessions: sessions},
		Base:     base,
		Logger:   logger,
	}
	pages := &web.Web{
		Manage: management, Meta: metaStore, Sessions: sessions, Base: base, Audit: recorder, Logger: logger,
		LocalLogin: cfg.Auth.LocalLogin, AdminEmails: cfg.Auth.AdminEmails,
		Registry: reg, Catalog: index, Access: engine, UpstreamURL: cfg.Upstream.URL,
		Site: web.Site{
			Title: cfg.UI.Title, Tagline: cfg.UI.Tagline, LogoFile: cfg.UI.Logo, Colors: cfg.UI.Colors.Map(),
			TemplatesDir: cfg.UI.TemplatesDir, StaticDir: cfg.UI.StaticDir, Version: version.String(),
		},
	}
	if api.Docs != nil {
		pages.Docs = api.Docs
	}
	if err := pages.Load(); err != nil {
		return fail("loading the web pages (see the ui section of the configuration)", err)
	}
	api.Pages = pages.Pages()
	if o := cfg.Auth.OIDC; o.Enabled() {
		pages.OIDC = &web.OIDC{
			Name: o.Name, Issuer: o.Issuer, ClientID: o.ClientID, ClientSecret: o.ClientSecret, Scopes: o.Scopes,
			AllowedDomains: o.AllowedDomains, GroupsClaim: o.GroupsClaim, AllowedGroups: o.AllowedGroups,
			AdminGroups: o.AdminGroups, SyncGroups: o.SyncGroups,
		}
	}
	serverOptions := server.Options{
		Logger: logger,
		Checks: map[string]server.Checker{"database": metaStore, "storage": blobStore},
		Register: func(mux *http.ServeMux) {
			api.Register(mux)
			adminAPI.Register(mux)
			pages.Register(mux)
		},
		Rewrite:    base.StripPrefix,
		ClientAddr: base.ClientIP,
	}
	if rl := cfg.Server.RateLimit; rl.RequestsPerMinute > 0 {
		serverOptions.RateLimit = &server.RateLimit{PerMinute: rl.RequestsPerMinute, Burst: rl.Burst}
	}
	if mx != nil {
		serverOptions.Observer = mx
	}
	handler := server.NewHandler(serverOptions)

	// Storage that cannot be reached is worth knowing about before the
	// first publish fails on it. The server starts regardless: /readyz
	// reports it, and it may come back.
	pingCtx, cancelPing := context.WithTimeout(ctx, 10*time.Second)
	if err := blobStore.Ping(pingCtx); err != nil {
		logger.Error("blob storage is not usable (see the storage section of the configuration)", "error", err)
	}
	cancelPing()

	ln, err := net.Listen("tcp", cfg.Server.Addr)
	if err != nil {
		return fail("listening", err)
	}
	var metricsLn net.Listener
	if mx != nil {
		if metricsLn, err = net.Listen("tcp", cfg.Metrics.Addr); err != nil {
			ln.Close()
			return fail("listening for metrics", err)
		}
	}
	logger.Info("pubpkg started",
		"version", version.String(),
		"addr", ln.Addr().String(),
		"public_url", cfg.Server.PublicURL,
		"read", cfg.Auth.Read,
		"create_packages", cfg.Auth.CreatePackages,
		"local_login", cfg.Auth.LocalLogin,
		"oidc", cfg.Auth.OIDC.Issuer,
		"upstream", cfg.Upstream.Mode,
		"upstream_url", cfg.Upstream.URL,
		"upstream_offline", cfg.Upstream.Offline,
		"max_archive_size", cfg.Publish.MaxArchiveSize.String(),
		"database", cfg.Database.Path,
		"database", cfg.Database.Driver,
		"storage", cfg.Storage.Driver,
		"signed_urls", api.Signer != nil,
		"metrics_addr", cfg.Metrics.Addr,
		"rate_limit_per_minute", cfg.Server.RateLimit.RequestsPerMinute,
		"webhooks", len(cfg.Webhooks),
	)
	if users, err := metaStore.ListUsers(ctx); err == nil {
		switch {
		case len(users) == 0 && len(cfg.Auth.AdminEmails) > 0 && cfg.Auth.OIDC.Enabled():
			logger.Info("no users exist yet; the people in auth.admin_emails become administrators when they sign in")
		case len(users) == 0:
			logger.Warn(`no users exist yet, so nobody can sign in or publish; create an administrator with "pubpkg user create --email you@example.com --role admin --password-stdin"`)
		case !slices.ContainsFunc(users, func(u meta.User) bool { return u.Role == meta.RoleAdmin && !u.Disabled }) && len(cfg.Auth.AdminEmails) == 0:
			logger.Warn(`no user is an administrator; make one with "pubpkg user update EMAIL --role admin"`)
		}
	}
	if cfg.Server.PublicURL == "" && cfg.Auth.OIDC.Enabled() {
		logger.Warn("auth.oidc is on but server.public_url is not set; the redirect address sent to the identity provider is then taken from each request")
	}
	if onListen != nil {
		onListen(ln.Addr())
	}

	// Work beside the server. It stops when the server does, however that
	// comes about, and all of it is waited for: it uses the database and
	// the storage, which are closed after it, and nothing may still be
	// writing to them once the command has returned.
	beside, stop := context.WithCancel(ctx)
	var work sync.WaitGroup
	work.Go(func() { cleanUp(beside, reg, metaStore, logger) })
	if generator != nil {
		generator.ServerURL = loopbackURL(ln.Addr())
		work.Go(func() { generator.Run(beside) })
	}
	// Download counts are written every few seconds, and once more when the
	// server stops.
	work.Go(func() { downloads.Run(beside, 10*time.Second) })
	defer func() {
		stop()
		work.Wait()
		// The server has stopped, so no more events will come; give those
		// that are waiting a moment to be delivered.
		hooks.Close(10 * time.Second)
	}()
	if metricsLn != nil {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", mx.Handler())
		metricsServer := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second,
			ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn)}
		go func() {
			if err := metricsServer.Serve(metricsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("the metrics listener stopped", "error", err)
			}
		}()
		go func() {
			<-beside.Done()
			metricsServer.Close()
		}()
		logger.Info("serving metrics", "addr", metricsLn.Addr().String())
	}
	// Versions published before this server read examples and licenses out
	// of archives are read again, and the search index is brought up to
	// date. The server answers meanwhile.
	work.Go(func() {
		if err := index.Rebuild(beside); err != nil && beside.Err() == nil {
			logger.Error("rebuilding the search index", "error", err)
		}
	})

	if err := server.Serve(ctx, ln, handler, cfg.Server.ShutdownTimeout, logger); err != nil {
		return fail("server stopped", err)
	}
	logger.Info("pubpkg stopped")
	return 0
}

// publishRules turns the configured rules into the form the registry
// checks. The configuration was validated when it was loaded.
func publishRules(c config.Rules) *policy.Rules {
	r := &policy.Rules{
		ForbidGitDependencies:  c.ForbidGitDependencies,
		ForbidPathDependencies: c.ForbidPathDependencies,
		NoPreRelease:           c.NoPrerelease,
	}
	if c.NamePattern != "" {
		r.NamePattern, _ = policy.CompileNamePattern(c.NamePattern)
	}
	for _, d := range c.UploaderDomains {
		r.UploaderDomains = append(r.UploaderDomains, strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "@")))
	}
	for _, h := range c.AllowedDependencyHosts {
		r.AllowedDependencyHosts = append(r.AllowedDependencyHosts, policy.NormalizeHost(h))
	}
	return r
}

// cleanUp removes abandoned uploads and expired sessions now and then until
// ctx is done.
func cleanUp(ctx context.Context, reg *registry.Service, store meta.Store, logger *slog.Logger) {
	ticker := time.NewTicker(cleanupEvery)
	defer ticker.Stop()
	for {
		n, err := reg.CleanUploads(ctx, uploadMaxAge)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			logger.Warn("cleaning up abandoned uploads", "error", err)
		case n > 0:
			logger.Info("removed old uploads", "count", n)
		}
		if _, err := store.DeleteExpiredSessions(ctx, time.Now()); err != nil && ctx.Err() == nil {
			logger.Warn("cleaning up expired sessions", "error", err)
		}
		// Counts of failed sign-ins matter for minutes; a day is plenty.
		if err := store.DeleteAttemptsBefore(ctx, time.Now().Add(-24*time.Hour)); err != nil && ctx.Err() == nil {
			logger.Warn("cleaning up sign-in attempts", "error", err)
		}
		if err := store.DeleteDeviceRequestsBefore(ctx, time.Now().Add(-time.Hour)); err != nil && ctx.Err() == nil {
			logger.Warn("cleaning up sign-in requests", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// newUpstream returns the proxy for the upstream repository the
// configuration names.
func newUpstream(cfg config.Config, metaStore meta.Store, blobStore blob.Store, logger *slog.Logger) *upstream.Proxy {
	return &upstream.Proxy{
		URL: cfg.Upstream.URL, Meta: metaStore, Blobs: blobStore, Logger: logger,
		TTL: cfg.Upstream.CacheTTL, Offline: cfg.Upstream.Offline,
		Allow: cfg.Upstream.Allow, Deny: cfg.Upstream.Deny, ArchiveHosts: cfg.Upstream.ArchiveHosts,
		MaxArchiveBytes: int64(cfg.Upstream.MaxArchiveSize),
		// The name of the software and nothing about who runs it.
		UserAgent: "pubpkg/" + version.Version,
	}
}

// newGenerator returns what documents published versions on the server. For
// each version it gives the Dart tools a credential that exists only in
// this process and only while that version is worked on, and that reads
// what the version's uploader may read and nothing more.
func newGenerator(cfg config.Config, documentation *docs.Service, tokens *auth.Authenticator, users meta.Store, logger *slog.Logger) (*docgen.Generator, error) {
	g := cfg.Docs.Generate
	dart, err := exec.LookPath(g.Dart)
	if err != nil {
		return nil, fmt.Errorf("docs.generate is on but the dart program %q was not found: %v", g.Dart, err)
	}
	flutter := ""
	if g.Flutter != "" {
		if flutter, err = exec.LookPath(g.Flutter); err != nil {
			return nil, fmt.Errorf("docs.generate.flutter: the flutter program %q was not found: %v", g.Flutter, err)
		}
	}
	work, err := os.MkdirTemp("", "pubpkg-docgen-")
	if err != nil {
		return nil, err
	}
	if tokens.System == nil {
		tokens.System = &auth.SystemTokens{}
	}
	gen := &docgen.Generator{
		Docs: documentation, Dart: dart, Flutter: flutter, PublicURL: cfg.Server.PublicURL,
		Timeout: g.Timeout, WorkDir: work, Logger: logger,
		Credential: func(ctx context.Context, job docgen.Job) (string, func(), error) {
			u, err := users.GetUserByEmail(ctx, meta.NormalizeEmail(job.Uploader))
			if err != nil {
				return "", nil, err
			}
			if u.Disabled {
				return "", nil, errors.New("the user is disabled")
			}
			secret, revoke := tokens.System.Issue(&access.Actor{User: u, Scope: meta.ScopeRead})
			return secret, revoke, nil
		},
	}
	if cfg.Upstream.Mode != pub.UpstreamOff {
		gen.Hosts = []string{cfg.Upstream.URL}
	}
	gen.Init()
	logger.Info("documentation is generated on this server for versions published without any", "dart", dart, "flutter", flutter)
	return gen, nil
}

// noRedirects keeps a request with the address it was configured for: the
// other end must not be able to send it, and what it carries, elsewhere.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// loopbackURL is where a program on this machine reaches a listener.
func loopbackURL(addr net.Addr) string {
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return "http://" + addr.String()
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// newDispatcher returns what tells the configured webhooks about events. It
// still has to be started.
func newDispatcher(cfg config.Config, logger *slog.Logger) *events.Dispatcher {
	d := &events.Dispatcher{Logger: logger, PublicURL: cfg.Server.PublicURL, UserAgent: "pubpkg/" + version.Version}
	for _, h := range cfg.Webhooks {
		d.Hooks = append(d.Hooks, events.Hook{URL: h.URL, Secret: h.Secret, Events: h.Events, Timeout: h.Timeout})
	}
	return d
}
