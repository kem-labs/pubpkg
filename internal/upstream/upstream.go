// Package upstream serves packages of an upstream repository, normally
// pub.dev, through this server: it fetches package listings and archives on
// the server's side, keeps them, and so lets clients use one address for
// private and public packages, and keep working when upstream is away.
//
// The upstream address is fixed in the configuration. Archives are only
// fetched from that host, or from hosts the configuration names, so that a
// listing cannot make this server fetch from anywhere else. Nothing a client
// sent, its token least of all, is passed on.
package upstream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/pubsemver"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/meta"
)

var (
	// ErrNotFound means upstream has no such package or version, or that
	// it is not in the cache and upstream may not be asked.
	ErrNotFound = errors.New("upstream: not found")
	// ErrBlocked means the configuration does not let the package be
	// served from upstream.
	ErrBlocked = errors.New("upstream: package is not allowed")
	// ErrUnavailable means upstream could not be reached, or answered with
	// something unusable, and the cache does not have what was asked for.
	ErrUnavailable = errors.New("upstream: unavailable")
)

// Limits on what is accepted from upstream.
const (
	maxListingBytes    = 64 << 20
	maxAdvisoriesBytes = 8 << 20
	listingTimeout     = 30 * time.Second
	archiveTimeout     = 15 * time.Minute
	// After upstream failed, it is not asked again for this long, so that
	// an outage costs one timeout and not one for every request.
	backoff = 30 * time.Second
	// How long "there is no such package" is believed at most. A package
	// that was just published upstream should not stay missing for long.
	maxNotFoundTTL = time.Minute
)

// Store is the part of meta.Store the proxy needs.
type Store interface {
	GetUpstreamPackage(ctx context.Context, name string) (meta.UpstreamPackage, error)
	PutUpstreamPackage(ctx context.Context, p meta.UpstreamPackage) error
	TouchUpstreamPackage(ctx context.Context, name string, checkedAt time.Time) error
	PutUpstreamAdvisories(ctx context.Context, name string, advisories []byte, checkedAt time.Time) error
	GetUpstreamArchive(ctx context.Context, pkg, version string) (meta.UpstreamArchive, error)
	PutUpstreamArchive(ctx context.Context, a meta.UpstreamArchive) error
	ListUpstream(ctx context.Context, text string, limit, offset int) ([]meta.UpstreamSummary, int, error)
	DeleteUpstreamPackage(ctx context.Context, name string) ([]string, error)
	UpstreamTotals(ctx context.Context) (meta.UpstreamTotals, error)
}

// Proxy fetches from upstream and keeps what it fetched. Set URL, Meta,
// Blobs and Logger; the rest has defaults.
type Proxy struct {
	// URL is the upstream repository, without a trailing slash.
	URL string
	// Client makes the requests. Nil means NewClient(URL, ArchiveHosts).
	Client *http.Client
	Meta   Store
	Blobs  blob.Store
	Logger *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	// TTL is how long a listing is served without asking upstream whether
	// it changed. Zero means ten minutes.
	TTL time.Duration
	// Offline means upstream is never contacted: only what is cached is
	// served. For sites without a connection, filled with Mirror.
	Offline bool
	// Allow and Deny are name patterns, as for access grants. A package
	// that matches Deny is not served; if Allow is not empty, only packages
	// that match it are.
	Allow, Deny []string
	// ArchiveHosts are hosts, besides that of URL, that archives may be
	// fetched from.
	ArchiveHosts []string
	// MaxArchiveBytes is the largest archive that is fetched. Zero means
	// 256 MiB.
	MaxArchiveBytes int64
	// UserAgent identifies this server to upstream.
	UserAgent string

	once    sync.Once
	client  *http.Client
	flights flights

	mu        sync.Mutex
	downUntil time.Time
}

func (p *Proxy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Proxy) ttl() time.Duration {
	if p.TTL > 0 {
		return p.TTL
	}
	return 10 * time.Minute
}

func (p *Proxy) maxArchive() int64 {
	if p.MaxArchiveBytes > 0 {
		return p.MaxArchiveBytes
	}
	return 256 << 20
}

func (p *Proxy) http() *http.Client {
	p.once.Do(func() {
		p.client = p.Client
		if p.client == nil {
			p.client = NewClient(p.URL, p.ArchiveHosts)
		}
	})
	return p.client
}

// NewClient returns an HTTP client that only follows redirects to the host
// of upstreamURL and to the other hosts named.
func NewClient(upstreamURL string, archiveHosts []string) *http.Client {
	allowed := allowedHosts(upstreamURL, archiveHosts)
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if !slices.Contains(allowed, strings.ToLower(req.URL.Host)) {
				return fmt.Errorf("%w to %s, which is not an upstream host", errRedirect, req.URL.Host)
			}
			if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("%w from https to http", errRedirect)
			}
			return nil
		},
	}
}

// errRedirect is a redirect that was not followed. It says something about
// one address, not that upstream is away.
var errRedirect = errors.New("redirect")

// allowedHosts are the hosts (with port, if the address has one) that
// requests may go to.
func allowedHosts(upstreamURL string, more []string) []string {
	var hosts []string
	if u, err := url.Parse(upstreamURL); err == nil && u.Host != "" {
		hosts = append(hosts, strings.ToLower(u.Host))
	}
	for _, h := range more {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

var nameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// ValidName reports whether name can be a package name upstream. It is
// looser than what this server accepts for its own packages: old packages
// of pub.dev have capital letters.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Allowed reports whether the configuration lets the named package be
// served from upstream.
func (p *Proxy) Allowed(name string) bool {
	match := func(patterns []string) bool {
		return slices.ContainsFunc(patterns, func(pattern string) bool { return access.Match(pattern, name) })
	}
	if match(p.Deny) {
		return false
	}
	return len(p.Allow) == 0 || match(p.Allow)
}

// ---- listings ----

// Version is one version of an upstream package.
type Version struct {
	Version   string
	Retracted bool
	// ArchiveURL is where upstream serves the archive.
	ArchiveURL    string
	ArchiveSHA256 string
	Pubspec       json.RawMessage
	// Published is the time as upstream wrote it.
	Published string
}

// Listing is an upstream package and its versions.
type Listing struct {
	Name           string
	IsDiscontinued bool
	ReplacedBy     string
	// AdvisoriesUpdated is when the package's security advisories last
	// changed, as upstream wrote it; empty if it has none.
	AdvisoriesUpdated string
	Latest            Version
	Versions          []Version
	// CheckedAt is when upstream last confirmed the listing, and Stale says
	// that it is older than it should be because upstream could not be
	// asked.
	CheckedAt time.Time
	Stale     bool
}

// Find returns the version with the given number.
func (l *Listing) Find(version string) (Version, bool) {
	for _, v := range l.Versions {
		if v.Version == version {
			return v, true
		}
	}
	// The same version written another way, such as 1.0.0+01 for 1.0.0+1.
	want, err := pubsemver.Parse(version)
	if err != nil {
		return Version{}, false
	}
	for _, v := range l.Versions {
		if got, err := pubsemver.Parse(v.Version); err == nil && got.Canonical() == want.Canonical() {
			return v, true
		}
	}
	return Version{}, false
}

type wireVersion struct {
	Version       string          `json:"version"`
	Retracted     bool            `json:"retracted"`
	ArchiveURL    string          `json:"archive_url"`
	ArchiveSHA256 string          `json:"archive_sha256"`
	Pubspec       json.RawMessage `json:"pubspec"`
	Published     string          `json:"published"`
}

type wireListing struct {
	Name              string        `json:"name"`
	IsDiscontinued    bool          `json:"isDiscontinued"`
	ReplacedBy        string        `json:"replacedBy"`
	AdvisoriesUpdated string        `json:"advisoriesUpdated"`
	Latest            wireVersion   `json:"latest"`
	Versions          []wireVersion `json:"versions"`
}

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// parse reads a listing as upstream sent it, and keeps what is usable: a
// version needs a valid number, a pubspec and an archive address.
func parse(name string, raw []byte) (*Listing, error) {
	var w wireListing
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("the listing is not valid JSON: %w", err)
	}
	if w.Name != name {
		return nil, fmt.Errorf("the listing is for %q", w.Name)
	}
	usable := func(v wireVersion) (Version, bool) {
		if _, err := pubsemver.Parse(v.Version); err != nil {
			return Version{}, false
		}
		pubspec := bytes.TrimSpace(v.Pubspec)
		if len(pubspec) == 0 || pubspec[0] != '{' || v.ArchiveURL == "" {
			return Version{}, false
		}
		sum := strings.ToLower(v.ArchiveSHA256)
		if sum != "" && !sha256RE.MatchString(sum) {
			return Version{}, false
		}
		return Version{
			Version: v.Version, Retracted: v.Retracted, ArchiveURL: v.ArchiveURL,
			ArchiveSHA256: sum, Pubspec: v.Pubspec, Published: v.Published,
		}, true
	}
	l := &Listing{Name: w.Name, IsDiscontinued: w.IsDiscontinued, ReplacedBy: w.ReplacedBy, AdvisoriesUpdated: w.AdvisoriesUpdated}
	for _, v := range w.Versions {
		if version, ok := usable(v); ok {
			l.Versions = append(l.Versions, version)
		}
	}
	if len(l.Versions) == 0 {
		return nil, errors.New("the listing has no usable version")
	}
	latest, ok := l.Find(w.Latest.Version)
	if !ok {
		latest = l.Versions[len(l.Versions)-1]
	}
	l.Latest = latest
	return l, nil
}

// Listing returns the named package as upstream has it.
func (p *Proxy) Listing(ctx context.Context, name string) (*Listing, error) {
	cached, err := p.cached(ctx, name, false)
	if err != nil {
		return nil, err
	}
	if !cached.Found {
		return nil, ErrNotFound
	}
	l, err := parse(name, cached.Listing)
	if err != nil {
		// What is stored was checked when it was stored.
		return nil, fmt.Errorf("upstream: the cached listing of %s: %w", name, err)
	}
	l.CheckedAt = cached.CheckedAt
	l.Stale = p.now().Sub(cached.CheckedAt) >= p.ttl()
	return l, nil
}

// fresh reports whether a cached answer can be used without asking again.
func (p *Proxy) fresh(c meta.UpstreamPackage) bool {
	ttl := p.ttl()
	if !c.Found {
		ttl = min(ttl, maxNotFoundTTL)
	}
	age := p.now().Sub(c.CheckedAt)
	return age >= 0 && age < ttl
}

// cached returns what is known about a name, asking upstream if that is
// due, or in any case if force is set.
func (p *Proxy) cached(ctx context.Context, name string, force bool) (meta.UpstreamPackage, error) {
	if !ValidName(name) {
		return meta.UpstreamPackage{}, ErrNotFound
	}
	if !p.Allowed(name) {
		return meta.UpstreamPackage{}, ErrBlocked
	}
	read := func() (meta.UpstreamPackage, bool, error) {
		c, err := p.Meta.GetUpstreamPackage(ctx, name)
		if errors.Is(err, meta.ErrNotFound) {
			return meta.UpstreamPackage{}, false, nil
		}
		return c, err == nil, err
	}
	c, have, err := read()
	if err != nil {
		return meta.UpstreamPackage{}, err
	}
	if p.Offline {
		if have {
			return c, nil
		}
		return meta.UpstreamPackage{Name: name}, nil
	}
	if have && !force && p.fresh(c) {
		return c, nil
	}

	fetchErr := p.flights.do("listing "+name, func() error {
		// Another request may have fetched it while this one waited.
		if now, ok, err := read(); err == nil && ok && !force && p.fresh(now) {
			return nil
		}
		return p.fetchListing(context.WithoutCancel(ctx), name, c, have)
	})
	if fetchErr == nil {
		c, have, err = read()
		if err != nil {
			return meta.UpstreamPackage{}, err
		}
		if have {
			return c, nil
		}
		fetchErr = errors.New("the listing was not stored")
	}
	if have && c.Found {
		// Better old than nothing: this is what keeps builds working
		// while upstream is away.
		p.Logger.WarnContext(ctx, "upstream could not be asked; serving the cached listing",
			"package", name, "checked_at", c.CheckedAt, "error", fetchErr)
		return c, nil
	}
	p.Logger.WarnContext(ctx, "upstream could not be asked", "package", name, "error", fetchErr)
	return meta.UpstreamPackage{}, fmt.Errorf("%w: %v", ErrUnavailable, fetchErr)
}

// available reports whether upstream should be tried now.
func (p *Proxy) available() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if wait := p.downUntil.Sub(p.now()); wait > 0 {
		return fmt.Errorf("upstream failed a moment ago; not asking again for %s", wait.Round(time.Second))
	}
	return nil
}

// failed notes that upstream could not be used.
func (p *Proxy) failed() {
	p.mu.Lock()
	p.downUntil = p.now().Add(backoff)
	p.mu.Unlock()
}

func (p *Proxy) get(ctx context.Context, target string, header http.Header) (*http.Response, error) {
	if err := p.available(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if p.UserAgent != "" {
		req.Header.Set("User-Agent", p.UserAgent)
	}
	res, err := p.http().Do(req)
	if err != nil {
		if !errors.Is(err, errRedirect) {
			p.failed()
		}
		return nil, err
	}
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
		res.Body.Close()
		p.failed()
		return nil, fmt.Errorf("upstream answered %s", res.Status)
	}
	return res, nil
}

// readAll reads a body that may be at most limit bytes long.
func readAll(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("the answer is larger than %d bytes", limit)
	}
	return body, nil
}

func (p *Proxy) fetchListing(ctx context.Context, name string, old meta.UpstreamPackage, have bool) error {
	ctx, cancel := context.WithTimeout(ctx, listingTimeout)
	defer cancel()
	header := http.Header{"Accept": {"application/vnd.pub.v2+json"}}
	if have && old.Found && old.ETag != "" {
		header.Set("If-None-Match", old.ETag)
	}
	res, err := p.get(ctx, p.URL+"/api/packages/"+url.PathEscape(name), header)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	now := p.now()
	switch res.StatusCode {
	case http.StatusNotModified:
		if !have || !old.Found {
			return errors.New("upstream answered 304 to an unconditional request")
		}
		return p.Meta.TouchUpstreamPackage(ctx, name, now)
	case http.StatusNotFound:
		return p.Meta.PutUpstreamPackage(ctx, meta.UpstreamPackage{Name: name, FetchedAt: now, CheckedAt: now})
	case http.StatusOK:
		body, err := readAll(res.Body, maxListingBytes)
		if err != nil {
			return err
		}
		if _, err := parse(name, body); err != nil {
			return err
		}
		return p.Meta.PutUpstreamPackage(ctx, meta.UpstreamPackage{
			Name: name, Found: true, Listing: body, ETag: res.Header.Get("ETag"), FetchedAt: now, CheckedAt: now,
		})
	}
	return fmt.Errorf("upstream answered %s", res.Status)
}

// ---- archives ----

// Archive describes a cached archive.
type Archive struct {
	Package string
	Version string
	SHA256  string
	Size    int64
}

func blobKey(name, version string) string {
	return "upstream/" + name + "/" + version + ".tar.gz"
}

// OpenArchive returns the archive of a version, fetching it from upstream
// if it is not cached. The caller closes the reader.
func (p *Proxy) OpenArchive(ctx context.Context, name, version string) (io.ReadCloser, Archive, error) {
	if !ValidName(name) {
		return nil, Archive{}, ErrNotFound
	}
	if !p.Allowed(name) {
		return nil, Archive{}, ErrBlocked
	}
	if _, err := pubsemver.Parse(version); err != nil {
		return nil, Archive{}, ErrNotFound
	}
	open := func() (io.ReadCloser, Archive, bool, error) {
		rec, err := p.Meta.GetUpstreamArchive(ctx, name, version)
		if errors.Is(err, meta.ErrNotFound) {
			return nil, Archive{}, false, nil
		}
		if err != nil {
			return nil, Archive{}, false, err
		}
		rc, _, err := p.Blobs.Open(ctx, rec.BlobKey)
		if errors.Is(err, blob.ErrNotFound) {
			// The record outlived the file; fetch it again.
			return nil, Archive{}, false, nil
		}
		if err != nil {
			return nil, Archive{}, false, err
		}
		return rc, Archive{Package: name, Version: version, SHA256: rec.SHA256, Size: rec.Size}, true, nil
	}
	if rc, a, ok, err := open(); err != nil || ok {
		return rc, a, err
	}
	if p.Offline {
		return nil, Archive{}, ErrNotFound
	}

	listing, err := p.Listing(ctx, name)
	if err != nil {
		return nil, Archive{}, err
	}
	v, ok := listing.Find(version)
	if !ok {
		return nil, Archive{}, ErrNotFound
	}
	if v.Version != version {
		// Stored under the number upstream uses.
		return p.OpenArchive(ctx, name, v.Version)
	}
	err = p.flights.do("archive "+name+" "+version, func() error {
		if _, err := p.Meta.GetUpstreamArchive(ctx, name, version); err == nil {
			if _, err := p.Blobs.Stat(ctx, blobKey(name, version)); err == nil {
				return nil
			}
		}
		return p.fetchArchive(context.WithoutCancel(ctx), name, v)
	})
	if err != nil {
		p.Logger.WarnContext(ctx, "could not fetch an archive from upstream", "package", name, "version", version, "error", err)
		return nil, Archive{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	rc, a, ok, err := open()
	if err == nil && !ok {
		err = fmt.Errorf("%w: the archive was not stored", ErrUnavailable)
	}
	return rc, a, err
}

// archiveURL checks where a listing says an archive is, and returns the
// address to fetch.
func (p *Proxy) archiveURL(raw string) (string, error) {
	base, err := url.Parse(p.URL + "/")
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("the archive address %q is not a URL", raw)
	}
	u := base.ResolveReference(ref)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("the archive address %q is not an http address", raw)
	}
	if base.Scheme == "https" && u.Scheme != "https" {
		return "", fmt.Errorf("the archive address %q is not an https address", raw)
	}
	if !slices.Contains(allowedHosts(p.URL, p.ArchiveHosts), strings.ToLower(u.Host)) {
		return "", fmt.Errorf("the archive is on %s, which is not the upstream host; add it to upstream.archive_hosts to allow it", u.Host)
	}
	u.User, u.Fragment = nil, ""
	return u.String(), nil
}

// counter counts the bytes read through it and fails past a limit.
type counter struct {
	r     io.Reader
	n     int64
	limit int64
}

var errTooLarge = errors.New("the archive is larger than upstream.max_archive_size")

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	if c.n > c.limit {
		return n, errTooLarge
	}
	return n, err
}

func (p *Proxy) fetchArchive(ctx context.Context, name string, v Version) error {
	target, err := p.archiveURL(v.ArchiveURL)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, archiveTimeout)
	defer cancel()
	res, err := p.get(ctx, target, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("upstream answered %s for the archive", res.Status)
	}
	if res.ContentLength > p.maxArchive() {
		return errTooLarge
	}

	body := bufio.NewReader(res.Body)
	if magic, err := body.Peek(2); err != nil || magic[0] != 0x1f || magic[1] != 0x8b {
		return errors.New("what upstream sent is not a gzip archive")
	}
	hash := sha256.New()
	count := &counter{r: io.TeeReader(body, hash), limit: p.maxArchive()}
	key := blobKey(name, v.Version)
	info, err := p.Blobs.Put(ctx, key, count)
	if err != nil {
		return err
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	if v.ArchiveSHA256 != "" && sum != v.ArchiveSHA256 {
		if err := p.Blobs.Delete(ctx, key); err != nil {
			p.Logger.ErrorContext(ctx, "could not delete an archive that failed its check", "key", key, "error", err)
		}
		return fmt.Errorf("the archive's SHA-256 is %s, and the listing says %s", sum, v.ArchiveSHA256)
	}
	err = p.Meta.PutUpstreamArchive(ctx, meta.UpstreamArchive{
		Package: name, Version: v.Version, SHA256: sum, Size: info.Size, BlobKey: key, FetchedAt: p.now(),
	})
	if err != nil {
		return err
	}
	p.Logger.InfoContext(ctx, "cached an archive from upstream", "package", name, "version", v.Version, "bytes", info.Size)
	return nil
}

// ---- advisories ----

// NoAdvisories is the advisories document of a package that has none.
const NoAdvisories = `{"advisories":[],"advisoriesUpdated":null}`

// Advisories returns the security advisories of an upstream package, as the
// JSON document upstream serves.
func (p *Proxy) Advisories(ctx context.Context, name string) ([]byte, error) {
	c, err := p.cached(ctx, name, false)
	if err != nil {
		return nil, err
	}
	if !c.Found {
		return nil, ErrNotFound
	}
	have := len(c.Advisories) > 0
	if age := p.now().Sub(c.AdvisoriesCheckedAt); p.Offline || (have && age >= 0 && age < p.ttl()) {
		if have {
			return c.Advisories, nil
		}
		return []byte(NoAdvisories), nil
	}
	var fetched []byte
	err = p.flights.do("advisories "+name, func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listingTimeout)
		defer cancel()
		res, err := p.get(ctx, p.URL+"/api/packages/"+url.PathEscape(name)+"/advisories", http.Header{"Accept": {"application/vnd.pub.v2+json"}})
		if err != nil {
			return err
		}
		defer res.Body.Close()
		switch res.StatusCode {
		case http.StatusOK:
			body, err := readAll(res.Body, maxAdvisoriesBytes)
			if err != nil {
				return err
			}
			var doc struct {
				Advisories []json.RawMessage `json:"advisories"`
			}
			if err := json.Unmarshal(body, &doc); err != nil {
				return fmt.Errorf("the advisories are not valid JSON: %w", err)
			}
			fetched = body
		case http.StatusNotFound:
			// An upstream that does not have the endpoint.
			fetched = []byte(NoAdvisories)
		default:
			return fmt.Errorf("upstream answered %s", res.Status)
		}
		return p.Meta.PutUpstreamAdvisories(ctx, name, fetched, p.now())
	})
	switch {
	case err == nil && fetched != nil:
		return fetched, nil
	case err == nil:
		// Another request fetched them.
		if c, err := p.Meta.GetUpstreamPackage(ctx, name); err == nil && len(c.Advisories) > 0 {
			return c.Advisories, nil
		}
		return []byte(NoAdvisories), nil
	case have:
		p.Logger.WarnContext(ctx, "upstream could not be asked; serving the cached advisories", "package", name, "error", err)
		return c.Advisories, nil
	}
	p.Logger.WarnContext(ctx, "could not fetch advisories from upstream", "package", name, "error", err)
	return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
}

// ---- the cache ----

// List returns cached packages whose name contains text, and their number.
func (p *Proxy) List(ctx context.Context, text string, limit, offset int) ([]meta.UpstreamSummary, int, error) {
	return p.Meta.ListUpstream(ctx, text, limit, offset)
}

// Totals returns the size of the cache.
func (p *Proxy) Totals(ctx context.Context) (meta.UpstreamTotals, error) {
	return p.Meta.UpstreamTotals(ctx)
}

// Evict forgets everything cached about a package and deletes its archives.
// It will be fetched again when it is next asked for.
func (p *Proxy) Evict(ctx context.Context, name string) error {
	keys, err := p.Meta.DeleteUpstreamPackage(ctx, name)
	if err != nil {
		return err
	}
	var failed []error
	for _, key := range keys {
		if err := p.Blobs.Delete(ctx, key); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// Refresh asks upstream for a package's listing now, whatever the age of
// the cached one. Someone asked for this by name, so it is tried even if
// upstream failed a moment ago.
func (p *Proxy) Refresh(ctx context.Context, name string) (*Listing, error) {
	if p.Offline {
		return nil, fmt.Errorf("%w: upstream.offline is set", ErrUnavailable)
	}
	p.mu.Lock()
	p.downUntil = time.Time{}
	p.mu.Unlock()
	c, err := p.cached(ctx, name, true)
	if err != nil {
		return nil, err
	}
	if !c.Found {
		return nil, ErrNotFound
	}
	l, err := parse(name, c.Listing)
	if err != nil {
		return nil, err
	}
	l.CheckedAt = c.CheckedAt
	return l, nil
}

// ---- one fetch at a time ----

// flights makes concurrent requests for the same thing share one fetch.
type flights struct {
	mu sync.Mutex
	m  map[string]*flight
}

type flight struct {
	done chan struct{}
	err  error
}

func (f *flights) do(key string, fn func() error) (err error) {
	f.mu.Lock()
	if running, ok := f.m[key]; ok {
		f.mu.Unlock()
		<-running.done
		return running.err
	}
	if f.m == nil {
		f.m = map[string]*flight{}
	}
	mine := &flight{done: make(chan struct{})}
	f.m[key] = mine
	f.mu.Unlock()

	defer func() {
		// Those waiting must be let go whatever happened here.
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
		mine.err = err
		f.mu.Lock()
		delete(f.m, key)
		f.mu.Unlock()
		close(mine.done)
	}()
	return fn()
}
