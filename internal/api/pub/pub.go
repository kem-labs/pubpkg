// Package pub serves the Hosted Pub Repository Specification, version 2: the
// HTTP API that "dart pub" and "flutter pub" talk to.
//
// https://github.com/dart-lang/pub/blob/master/doc/repository-spec-v2.md
package pub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/auth"
	"github.com/kem-labs/pubpkg/internal/baseurl"
	"github.com/kem-labs/pubpkg/internal/manage"
	"github.com/kem-labs/pubpkg/internal/metrics"
	"github.com/kem-labs/pubpkg/internal/registry"
	"github.com/kem-labs/pubpkg/internal/server"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/meta"
	"github.com/kem-labs/pubpkg/internal/upstream"
)

// contentType is the media type the specification assigns to API responses.
const contentType = "application/vnd.pub.v2+json"

// Upstream modes: what to do when a package is not hosted here.
const (
	UpstreamOff      = "off"      // answer 404
	UpstreamRedirect = "redirect" // redirect the client to the upstream repository
	UpstreamProxy    = "proxy"    // fetch from the upstream repository and serve it from here
)

// API holds what the handlers need.
type API struct {
	Registry *registry.Service
	Auth     *auth.Authenticator
	// Access decides who may read which package.
	Access *access.Engine
	// Uploaders serves the uploader endpoints of older pub clients.
	Uploaders Uploaders
	Base      *baseurl.Resolver
	Logger    *slog.Logger

	UpstreamMode string
	// UpstreamURL is the upstream repository, without a trailing slash.
	UpstreamURL string
	// Upstream serves packages that are not hosted here, in proxy mode.
	Upstream Upstream
	// MaxArchiveBytes mirrors the registry's limit.
	MaxArchiveBytes int64
	// MaxBodyBytes bounds a whole upload request. Zero means ten times
	// MaxArchiveBytes, and at least 64 MiB.
	MaxBodyBytes int64

	// Pages, if set, serves the web pages whose addresses lie among the
	// API's: /packages/<name> and /packages/<name>/versions/<version>.
	Pages http.Handler
	// Sessions, if set, lets someone who is signed in with a browser
	// download archives, so that the download links of the pages work.
	Sessions *auth.Sessions
	// Downloads, if set, is told of every archive that is downloaded.
	Downloads Downloads
	// Signer, if set, makes downloads of hosted archives go straight to
	// blob storage: the client is redirected to a URL that works for
	// SignedURLTTL, and the bytes do not pass through this server.
	Signer       blob.Signer
	SignedURLTTL time.Duration
	// Metrics counts what is served; nil counts nothing.
	Metrics *metrics.Metrics
	// Docs, if set, hosts documentation uploaded for versions.
	Docs Docs
	// MaxDocsBytes is the largest documentation archive accepted.
	MaxDocsBytes int64
	// Audit records changes to documentation; nil records nothing.
	Audit *audit.Recorder
}

// Downloads counts downloads. stats.Recorder implements it.
type Downloads interface {
	Record(pkg, version string)
}

// Upstream is the upstream repository as this server serves it.
// upstream.Proxy implements it.
type Upstream interface {
	Listing(ctx context.Context, name string) (*upstream.Listing, error)
	OpenArchive(ctx context.Context, name, version string) (io.ReadCloser, upstream.Archive, error)
	Advisories(ctx context.Context, name string) ([]byte, error)
}

// Uploaders manages who may publish a package, in the terms of older pub
// clients. manage.Service implements it.
type Uploaders interface {
	AddUploader(ctx context.Context, by *access.Actor, pkg, email string) error
	RemoveUploader(ctx context.Context, by *access.Actor, pkg, email string) error
}

// Register adds the API's routes to mux.
func (a *API) Register(mux *http.ServeMux) {
	a.registerDocs(mux)
	mux.HandleFunc("GET /api/packages/{package}", a.listVersions)
	mux.HandleFunc("GET /api/packages/{package}/versions/{version}", a.getVersion)
	mux.HandleFunc("GET /api/packages/{package}/advisories", a.advisories)
	mux.HandleFunc("GET /packages/{package}/versions/{file}", a.download)
	mux.HandleFunc("GET /packages/{file}", a.legacyVersionList)

	mux.HandleFunc("GET /api/packages/versions/new", a.newUpload)
	mux.HandleFunc("POST /api/packages/versions/newUpload", a.upload)
	mux.HandleFunc("GET /api/packages/versions/newUploadFinish", a.finishUpload)

	mux.HandleFunc("POST /api/packages/{package}/uploaders", a.addUploader)
	mux.HandleFunc("DELETE /api/packages/{package}/uploaders/{email}", a.removeUploader)
}

// ---- responses ----

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// fail answers a request that could not be served. A registry.Error or a
// manage.Error is the requester's problem and is shown to them; anything
// else is logged and reported without detail.
func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message := 0, "", ""
	var re *registry.Error
	var me *manage.Error
	switch {
	case errors.As(err, &re):
		status, code, message = re.Status, re.Code, re.Message
	case errors.As(err, &me):
		status, code, message = me.Status, me.Code, me.Message
	}
	switch status {
	case 0:
	case http.StatusUnauthorized, http.StatusForbidden:
		// The dart client shows the message of these from the header.
		a.deny(w, status, code, message)
		return
	default:
		writeError(w, status, code, message)
		return
	}
	id := server.RequestID(r.Context())
	a.Logger.ErrorContext(r.Context(), "request failed", "error", err, "path", r.URL.Path, "request_id", id)
	writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error. Request ID: "+id)
}

// ---- authentication ----

// authenticate identifies the caller and enforces access. With publish set
// the caller must hold a publish token; otherwise read access is enough,
// which in public read mode needs no token at all. It writes the response
// itself when access is refused and reports whether the handler may proceed.
func (a *API) authenticate(w http.ResponseWriter, r *http.Request, publish bool) (*access.Actor, bool) {
	p, err := a.Auth.Authenticate(r)
	switch {
	case err == nil:
		if publish && access.ParseLevel(p.Scope) < access.Publish {
			a.deny(w, http.StatusForbidden, "insufficient_permissions",
				"This token is not allowed to publish packages. Use a token created with the publish scope.")
			return nil, false
		}
		return p, true

	case errors.Is(err, auth.ErrNoCredentials):
		if !publish && a.Access.Policy.ReadMode == access.ReadPublic {
			return nil, true
		}
		a.deny(w, http.StatusUnauthorized, "missing_authentication",
			"Authentication is required. Ask your administrator for a token, then run: dart pub token add "+a.Base.Base(r))
		return nil, false

	case errors.Is(err, auth.ErrInvalidToken):
		// Also in public read mode: a client that presents a bad token should
		// learn that it is bad, and the 401 makes the dart client drop it.
		a.deny(w, http.StatusUnauthorized, "invalid_token",
			"This token is not valid; it may have expired or been revoked. Ask your administrator for a new one, then run: dart pub token add "+a.Base.Base(r))
		return nil, false
	}
	a.fail(w, r, err)
	return nil, false
}

// authorizeRead identifies the caller and checks that they may read the
// named package. It writes the response itself when they may not.
//
// A package that is not hosted here passes: there is nothing to protect, and
// the handler goes on to answer "not found" or to redirect upstream.
func (a *API) authorizeRead(w http.ResponseWriter, r *http.Request, name string) bool {
	p, ok := a.authenticate(w, r, false)
	if !ok {
		return false
	}
	return a.authorizeReader(w, r, p, name)
}

// authorizeReader is authorizeRead for a request whose sender is known.
func (a *API) authorizeReader(w http.ResponseWriter, r *http.Request, p *access.Actor, name string) bool {
	// Outside restricted mode everyone who got this far may read, unless
	// their token is limited to some packages.
	if a.Access.Policy.ReadMode != access.ReadRestricted && (p == nil || p.Packages == "") {
		return true
	}
	hosted, err := a.Registry.Exists(r.Context(), name)
	if err != nil {
		a.fail(w, r, err)
		return false
	}
	if !hosted {
		return true
	}
	level, err := a.Access.Level(r.Context(), p, name)
	if err != nil {
		a.fail(w, r, err)
		return false
	}
	if level >= access.Read {
		return true
	}
	if p.Packages != "" && !access.Match(p.Packages, name) {
		a.deny(w, http.StatusForbidden, "insufficient_permissions",
			"This token is limited to packages matching "+quote(p.Packages)+", which "+quote(name)+" does not. Use another token.")
		return false
	}
	a.deny(w, http.StatusForbidden, "insufficient_permissions",
		"You do not have access to package "+quote(name)+". Ask one of its administrators, or an administrator of this server.")
	return false
}

// deny writes a 401 or 403 the way the specification requires, with the
// message in a WWW-Authenticate header, which is where the dart client reads
// it from.
func (a *API) deny(w http.ResponseWriter, status int, code, message string) {
	// The message goes into a quoted string.
	quoted := strings.NewReplacer(`"`, "'", `\`, "", "\r", " ", "\n", " ").Replace(message)
	w.Header().Set("WWW-Authenticate", `Bearer realm="pub", message="`+quoted+`"`)
	writeError(w, status, code, message)
}

// ---- reading ----

type versionJSON struct {
	Version       string          `json:"version"`
	Retracted     bool            `json:"retracted,omitempty"`
	ArchiveURL    string          `json:"archive_url"`
	ArchiveSHA256 string          `json:"archive_sha256"`
	Pubspec       json.RawMessage `json:"pubspec"`
	Published     string          `json:"published"`
}

type listingJSON struct {
	Name           string `json:"name"`
	IsDiscontinued bool   `json:"isDiscontinued,omitempty"`
	ReplacedBy     string `json:"replacedBy,omitempty"`
	// AdvisoriesUpdated is passed on from upstream; packages hosted here
	// have no advisories.
	AdvisoriesUpdated string        `json:"advisoriesUpdated,omitempty"`
	Latest            versionJSON   `json:"latest"`
	Versions          []versionJSON `json:"versions"`
}

func (a *API) versionJSON(base string, v meta.Version) versionJSON {
	return versionJSON{
		Version:       v.Version,
		Retracted:     v.Retracted,
		ArchiveURL:    archiveURL(base, v.Package, v.Version),
		ArchiveSHA256: v.ArchiveSHA256,
		Pubspec:       v.Pubspec,
		Published:     v.PublishedAt.UTC().Format("2006-01-02T15:04:05.000000Z"),
	}
}

// archiveURL is where a version's archive is downloaded from. It lies under
// the base URL, which is what makes the dart client send its token along.
func archiveURL(base, name, version string) string {
	// "+" is legal in a path but some proxies rewrite it; escape it, as
	// pub.dev does.
	escaped := strings.ReplaceAll(url.PathEscape(version), "+", "%2B")
	return base + "/packages/" + url.PathEscape(name) + "/versions/" + escaped + ".tar.gz"
}

// notFound answers a request for a package that is not hosted here.
func (a *API) notFound(w http.ResponseWriter, r *http.Request, what string) {
	if a.UpstreamMode == UpstreamRedirect {
		target := a.UpstreamURL + r.URL.EscapedPath()
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	writeError(w, http.StatusNotFound, "not_found", what+" does not exist on this server.")
}

func (a *API) listVersions(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("package")
	if !a.authorizeRead(w, r, name) {
		return
	}
	listing, err := a.Registry.Package(r.Context(), name)
	if errors.Is(err, registry.ErrNotFound) {
		if up, ok := a.fromUpstream(w, r, name); ok {
			a.writeListing(w, r, a.upstreamListing(a.Base.Base(r), up))
		}
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}

	base := a.Base.Base(r)
	out := listingJSON{
		Name:           listing.Package.Name,
		IsDiscontinued: listing.Package.Discontinued,
		Latest:         a.versionJSON(base, listing.Latest),
		Versions:       make([]versionJSON, len(listing.Versions)),
	}
	if listing.Package.Discontinued {
		out.ReplacedBy = listing.Package.ReplacedBy
	}
	for i, v := range listing.Versions {
		out.Versions[i] = a.versionJSON(base, v)
	}
	a.writeListing(w, r, out)
}

// writeListing sends a package listing, or says that the client's copy of
// it is current.
func (a *API) writeListing(w http.ResponseWriter, r *http.Request, out listingJSON) {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		a.fail(w, r, err)
		return
	}

	// The listing is the request the client repeats most, so let it
	// revalidate cheaply. "private" keeps shared caches from storing a
	// response that may have needed a token.
	sum := sha256.Sum256(body.Bytes())
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Write(body.Bytes())
}

// etagMatches implements If-None-Match with the weak comparison it calls for.
func etagMatches(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == etag || candidate == "*" {
			return true
		}
	}
	return false
}

// getVersion serves the deprecated single-version endpoint, which clients
// older than Dart 2.8 use.
func (a *API) getVersion(w http.ResponseWriter, r *http.Request) {
	name, version := r.PathValue("package"), r.PathValue("version")
	if !a.authorizeRead(w, r, name) {
		return
	}
	v, err := a.Registry.Version(r.Context(), name, version)
	if errors.Is(err, registry.ErrNotFound) {
		if up, ok := a.upstreamFor(w, r, name, version); ok {
			if found, ok := up.Find(version); ok {
				w.Header().Set("Cache-Control", "private, no-cache")
				writeJSON(w, http.StatusOK, upstreamVersion(a.Base.Base(r), name, found))
				return
			}
			a.upstreamFailed(w, name, upstream.ErrNotFound)
		}
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	writeJSON(w, http.StatusOK, a.versionJSON(a.Base.Base(r), v))
}

// versionNotFound distinguishes a package that is not hosted here, which may
// be redirected upstream, from a missing version of a package that is.
func (a *API) versionNotFound(w http.ResponseWriter, r *http.Request, name, version string) {
	if _, err := a.Registry.Package(r.Context(), name); errors.Is(err, registry.ErrNotFound) {
		a.notFound(w, r, "Package "+quote(name))
		return
	}
	writeError(w, http.StatusNotFound, "not_found",
		"Version "+quote(version)+" of package "+quote(name)+" does not exist on this server.")
}

func (a *API) download(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("package")
	version, isArchive := strings.CutSuffix(r.PathValue("file"), ".tar.gz")
	if !isArchive {
		a.page(w, r)
		return
	}
	// A browser has no token; it may have a session.
	var reader *access.Actor
	if a.Sessions != nil && r.Header.Get("Authorization") == "" {
		if p, _, err := a.Sessions.Lookup(r); err == nil {
			reader = p
		}
	}
	if reader != nil {
		if !a.authorizeReader(w, r, reader, name) {
			return
		}
	} else if !a.authorizeRead(w, r, name) {
		return
	}

	if a.Signer != nil && r.Method == http.MethodGet && a.redirectToStorage(w, r, name, version) {
		return
	}

	rc, v, err := a.Registry.OpenArchive(r.Context(), name, version)
	if errors.Is(err, registry.ErrNotFound) {
		if a.hostedElsewhere(w, r, name, version) {
			a.downloadUpstream(w, r, name, version)
		}
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+v.Package+"-"+v.Canonical+`.tar.gz"`)
	w.Header().Set("ETag", `"`+v.ArchiveSHA256+`"`)
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// A download is counted when the archive is asked for in full: not for
	// a check that the client's copy is current, and not for a part.
	if a.Downloads != nil && r.Method == http.MethodGet && r.Header.Get("Range") == "" &&
		!etagMatches(r.Header.Get("If-None-Match"), `"`+v.ArchiveSHA256+`"`) {
		a.Downloads.Record(v.Package, v.Version)
		a.Metrics.Download(metrics.SourceHosted)
	}

	if rs, ok := rc.(io.ReadSeeker); ok {
		// Handles ranges and conditional requests, and sets Content-Length.
		http.ServeContent(w, r, "", time.Time{}, rs)
		return
	}
	if etagMatches(r.Header.Get("If-None-Match"), `"`+v.ArchiveSHA256+`"`) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", itoa(v.ArchiveSize))
	if r.Method != http.MethodHead {
		io.Copy(w, rc)
	}
}

// ---- packages of the upstream repository ----

// fromUpstream answers a request for a package that is not hosted here: it
// returns the upstream listing in proxy mode, and otherwise writes "not
// found" or a redirect itself.
func (a *API) fromUpstream(w http.ResponseWriter, r *http.Request, name string) (*upstream.Listing, bool) {
	if a.Upstream == nil {
		a.notFound(w, r, "Package "+quote(name))
		return nil, false
	}
	listing, err := a.Upstream.Listing(r.Context(), name)
	if err != nil {
		a.upstreamFailed(w, name, err)
		return nil, false
	}
	return listing, true
}

// hostedElsewhere reports whether a version that is not here should be
// looked for upstream. If not, it has written the answer: the package is
// hosted here and lacks the version, or there is no proxy.
func (a *API) hostedElsewhere(w http.ResponseWriter, r *http.Request, name, version string) bool {
	if a.Upstream == nil {
		a.versionNotFound(w, r, name, version)
		return false
	}
	// A package hosted here is never mixed with one of the same name
	// upstream: its missing versions are simply missing.
	hosted, err := a.Registry.Exists(r.Context(), name)
	if err != nil {
		a.fail(w, r, err)
		return false
	}
	if hosted {
		a.versionNotFound(w, r, name, version)
		return false
	}
	return true
}

// upstreamFor is fromUpstream for a request about one version.
func (a *API) upstreamFor(w http.ResponseWriter, r *http.Request, name, version string) (*upstream.Listing, bool) {
	if !a.hostedElsewhere(w, r, name, version) {
		return nil, false
	}
	return a.fromUpstream(w, r, name)
}

// upstreamFailed explains why a package could not be served from upstream.
func (a *API) upstreamFailed(w http.ResponseWriter, name string, err error) {
	switch {
	case errors.Is(err, upstream.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found",
			"Package "+quote(name)+" or the version asked for does not exist on this server or on "+a.UpstreamURL+".")
	case errors.Is(err, upstream.ErrBlocked):
		writeError(w, http.StatusNotFound, "not_found",
			"Package "+quote(name)+" is not hosted on this server, and its settings do not let it be fetched from "+a.UpstreamURL+".")
	case errors.Is(err, upstream.ErrUnavailable):
		// A 5xx: the dart client tries again, which is right for an
		// upstream that is away for a moment.
		writeError(w, http.StatusBadGateway, "upstream_unavailable",
			"Package "+quote(name)+" is not hosted on this server, and "+a.UpstreamURL+" could not be reached to fetch it. Try again later.")
	default:
		a.Logger.Error("upstream request failed", "package", name, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error.")
	}
}

func upstreamVersion(base, name string, v upstream.Version) versionJSON {
	return versionJSON{
		Version:       v.Version,
		Retracted:     v.Retracted,
		ArchiveURL:    archiveURL(base, name, v.Version),
		ArchiveSHA256: v.ArchiveSHA256,
		Pubspec:       v.Pubspec,
		Published:     v.Published,
	}
}

// upstreamListing is an upstream listing as this server serves it: the
// same, except that archives are downloaded from here.
func (a *API) upstreamListing(base string, l *upstream.Listing) listingJSON {
	out := listingJSON{
		Name:              l.Name,
		IsDiscontinued:    l.IsDiscontinued,
		AdvisoriesUpdated: l.AdvisoriesUpdated,
		Latest:            upstreamVersion(base, l.Name, l.Latest),
		Versions:          make([]versionJSON, len(l.Versions)),
	}
	if l.IsDiscontinued {
		out.ReplacedBy = l.ReplacedBy
	}
	for i, v := range l.Versions {
		out.Versions[i] = upstreamVersion(base, l.Name, v)
	}
	return out
}

func (a *API) downloadUpstream(w http.ResponseWriter, r *http.Request, name, version string) {
	rc, archive, err := a.Upstream.OpenArchive(r.Context(), name, version)
	if err != nil {
		a.upstreamFailed(w, name, err)
		return
	}
	defer rc.Close()
	etag := `"` + archive.SHA256 + `"`
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+archive.Package+"-"+archive.Version+`.tar.gz"`)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodGet && r.Header.Get("Range") == "" && !etagMatches(r.Header.Get("If-None-Match"), etag) {
		a.Metrics.Download(metrics.SourceUpstream)
	}
	if rs, ok := rc.(io.ReadSeeker); ok {
		http.ServeContent(w, r, "", time.Time{}, rs)
		return
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", itoa(archive.Size))
	if r.Method != http.MethodHead {
		io.Copy(w, rc)
	}
}

// redirectToStorage answers a download of a hosted archive by sending the
// client to blob storage, and reports whether it answered. The caller has
// checked that the client may read the package. Anything it cannot do this
// way (a version that is not hosted here, a storage service that will not
// sign) is left to the caller, which serves the bytes itself.
func (a *API) redirectToStorage(w http.ResponseWriter, r *http.Request, name, version string) bool {
	v, err := a.Registry.Version(r.Context(), name, version)
	if err != nil {
		return false
	}
	etag := `"` + v.ArchiveSHA256 + `"`
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, no-cache")
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	ttl := a.SignedURLTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	target, err := a.Signer.SignedURL(r.Context(), v.ArchiveKey, ttl, v.Package+"-"+v.Canonical+".tar.gz")
	if err != nil {
		a.Logger.WarnContext(r.Context(), "could not sign a download URL; serving the archive directly",
			"package", v.Package, "version", v.Version, "error", err)
		return false
	}
	if a.Downloads != nil && r.Header.Get("Range") == "" {
		a.Downloads.Record(v.Package, v.Version)
		a.Metrics.Download(metrics.SourceHosted)
	}
	// The URL is a credential for one archive: nothing may store the answer.
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
	return true
}

// advisories serves the security advisories of a package. Packages hosted
// here have none; those of upstream packages are passed on.
func (a *API) advisories(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("package")
	if !a.authorizeRead(w, r, name) {
		return
	}
	hosted, err := a.Registry.Exists(r.Context(), name)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	body := []byte(upstream.NoAdvisories)
	if !hosted {
		if a.Upstream == nil {
			a.notFound(w, r, "Package "+quote(name))
			return
		}
		if body, err = a.Upstream.Advisories(r.Context(), name); err != nil {
			a.upstreamFailed(w, name, err)
			return
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Write(body)
}

// page hands a request that is not for the API to the web pages.
func (a *API) page(w http.ResponseWriter, r *http.Request) {
	if a.Pages != nil {
		a.Pages.ServeHTTP(w, r)
		return
	}
	writeError(w, http.StatusNotFound, "not_found", "No such resource.")
}

// legacyVersionList serves GET /packages/<name>.json, an endpoint of the old
// pub site that tools such as Melos have used to find published versions.
func (a *API) legacyVersionList(w http.ResponseWriter, r *http.Request) {
	name, isJSON := strings.CutSuffix(r.PathValue("file"), ".json")
	if !isJSON {
		a.page(w, r)
		return
	}
	if !a.authorizeRead(w, r, name) {
		return
	}
	listing, err := a.Registry.Package(r.Context(), name)
	if errors.Is(err, registry.ErrNotFound) {
		if up, ok := a.fromUpstream(w, r, name); ok {
			versions := make([]string, len(up.Versions))
			for i, v := range up.Versions {
				versions[len(versions)-1-i] = v.Version
			}
			w.Header().Set("Cache-Control", "private, no-cache")
			writeJSON(w, http.StatusOK, map[string]any{"name": up.Name, "versions": versions})
		}
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	// Newest first, as the original endpoint returned them.
	versions := make([]string, len(listing.Versions))
	for i, v := range listing.Versions {
		versions[len(versions)-1-i] = v.Version
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	writeJSON(w, http.StatusOK, map[string]any{"name": listing.Package.Name, "versions": versions})
}

// ---- publishing ----

// newUpload starts a publish: it tells the client where to send the archive.
func (a *API) newUpload(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.authenticate(w, r, true); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"url":    a.Base.Base(r) + "/api/packages/versions/newUpload",
		"fields": map[string]string{},
	})
}

// upload receives the archive as the "file" field of a multipart form and
// points the client at the finalize URL.
func (a *API) upload(w http.ResponseWriter, r *http.Request) {
	p, ok := a.authenticate(w, r, true)
	if !ok {
		return
	}

	// The body may be larger than the archive limit: an oversized upload is
	// read to its end and discarded, so that the client gets to the finalize
	// step and is told why it was refused. Past this bound it is cut off.
	r.Body = http.MaxBytesReader(w, r.Body, a.maxBodyBytes())
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_upload", "The upload must be a multipart form with the archive in a field named \"file\".")
		return
	}

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			writeError(w, http.StatusBadRequest, "invalid_upload", "The upload has no field named \"file\".")
			return
		}
		if err != nil {
			a.uploadReadError(w, err)
			return
		}
		if part.FormName() != "file" {
			continue
		}

		// Remember a failure to read the request, to tell a broken upload
		// (the client's problem) from a failure to store it (ours).
		src := &bodyReader{r: part}
		id, err := a.Registry.Upload(r.Context(), p, src)
		if err != nil {
			var ue *registry.Error
			switch {
			case r.Context().Err() != nil:
				// The client went away; there is nobody to answer.
				return
			case src.err != nil:
				a.uploadReadError(w, src.err)
				return
			case !errors.As(err, &ue):
				a.fail(w, r, err)
				return
			}
			// Refused. Read the rest of the request so the client finishes
			// sending, then hand the reason to the finalize step.
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				a.uploadReadError(w, err)
				return
			}
			if id, err = a.Registry.RecordFailure(r.Context(), p, ue); err != nil {
				a.fail(w, r, err)
				return
			}
		}

		q := url.Values{"upload_id": {id}}
		w.Header().Set("Location", a.Base.Base(r)+"/api/packages/versions/newUploadFinish?"+q.Encode())
		w.WriteHeader(http.StatusNoContent)
		return
	}
}

// maxBodyBytes bounds an upload request, including what is read only to be
// discarded.
func (a *API) maxBodyBytes() int64 {
	if a.MaxBodyBytes > 0 {
		return a.MaxBodyBytes
	}
	return max(10*a.MaxArchiveBytes, 64<<20)
}

func (a *API) uploadReadError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "archive_too_large",
			"The package archive is larger than the "+itoa(a.MaxArchiveBytes>>20)+" MiB this server accepts.")
		return
	}
	writeError(w, http.StatusBadRequest, "invalid_upload", "The upload could not be read; it is not a well-formed multipart form.")
}

// bodyReader records the first error from reading the request body.
type bodyReader struct {
	r   io.Reader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF && b.err == nil {
		b.err = err
	}
	return n, err
}

// finishUpload validates and publishes what upload stored.
func (a *API) finishUpload(w http.ResponseWriter, r *http.Request) {
	p, ok := a.authenticate(w, r, true)
	if !ok {
		return
	}
	done, err := a.Registry.Finalize(r.Context(), p, r.URL.Query().Get("upload_id"), a.Base.Base(r))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": map[string]string{
			"message": "Successfully uploaded " + done.Package + " version " + done.Version + ".",
		},
	})
}

// ---- uploaders ----

// addUploader and removeUploader serve the endpoints behind the
// "pub uploader" command of older Dart SDKs, which unpub also offered. An
// uploader is someone who administers the package.
func (a *API) addUploader(w http.ResponseWriter, r *http.Request) {
	p, ok := a.authenticate(w, r, false)
	if !ok {
		return
	}
	if p == nil {
		a.deny(w, http.StatusUnauthorized, "missing_authentication",
			"Authentication is required. Run: dart pub token add "+a.Base.Base(r))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	name, email := r.PathValue("package"), r.PostFormValue("email")
	if email == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Give the uploader's email address in a form field named \"email\".")
		return
	}
	if err := a.Uploaders.AddUploader(r.Context(), p, name, email); err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": map[string]string{"message": quote(email) + " may now publish and administer " + name + "."},
	})
}

func (a *API) removeUploader(w http.ResponseWriter, r *http.Request) {
	p, ok := a.authenticate(w, r, false)
	if !ok {
		return
	}
	if p == nil {
		a.deny(w, http.StatusUnauthorized, "missing_authentication",
			"Authentication is required. Run: dart pub token add "+a.Base.Base(r))
		return
	}
	name, email := r.PathValue("package"), r.PathValue("email")
	if err := a.Uploaders.RemoveUploader(r.Context(), p, name, email); err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": map[string]string{"message": quote(email) + " no longer has their own access to " + name + "."},
	})
}

// ---- helpers ----

// quote makes a client-supplied name safe to echo in a message.
func quote(s string) string {
	if len(s) > 100 {
		s = s[:100] + "…"
	}
	return `"` + strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' {
			return -1
		}
		return r
	}, s) + `"`
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
