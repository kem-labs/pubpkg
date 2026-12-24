package pub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/kem-labs/pubpkg/internal/access"
	"github.com/kem-labs/pubpkg/internal/audit"
	"github.com/kem-labs/pubpkg/internal/docs"
	"github.com/kem-labs/pubpkg/internal/registry"
)

// Docs is what the API needs to host documentation. docs.Service
// implements it.
type Docs interface {
	Store(ctx context.Context, pkg, version string, archive io.Reader) (docs.Manifest, error)
	Open(ctx context.Context, pkg, version, name string) (io.ReadCloser, int64, error)
	Has(ctx context.Context, pkg, version string) bool
	Delete(ctx context.Context, pkg, version string) error
}

// DocsPrefix is where documentation is served.
const DocsPrefix = "/documentation/"

func (a *API) registerDocs(mux *http.ServeMux) {
	if a.Docs == nil {
		return
	}
	mux.HandleFunc("PUT /api/packages/{package}/versions/{version}/documentation", a.uploadDocs)
	mux.HandleFunc("DELETE /api/packages/{package}/versions/{version}/documentation", a.deleteDocs)
	mux.HandleFunc("GET "+DocsPrefix+"{package}/{version}", a.serveDocs)
	mux.HandleFunc("GET "+DocsPrefix+"{package}/{version}/{path...}", a.serveDocs)
}

// docsPublisher identifies the caller and checks that they may publish to
// the package, and that the version exists. It answers itself otherwise.
func (a *API) docsPublisher(w http.ResponseWriter, r *http.Request) (*access.Actor, string, string, bool) {
	name := r.PathValue("package")
	p, ok := a.authenticate(w, r, true)
	if !ok {
		return nil, "", "", false
	}
	// The right to publish comes first: without it, whether a version
	// exists is not disclosed.
	level, err := a.Access.Level(r.Context(), p, name)
	if err != nil {
		a.fail(w, r, err)
		return nil, "", "", false
	}
	if level < access.Publish {
		a.deny(w, http.StatusForbidden, "insufficient_permissions",
			"You may not publish to package "+quote(name)+", so you may not change its documentation either.")
		return nil, "", "", false
	}
	v, err := a.Registry.Version(r.Context(), name, r.PathValue("version"))
	if errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found",
			"Version "+quote(r.PathValue("version"))+" of package "+quote(name)+" does not exist on this server. Publish it first.")
		return nil, "", "", false
	}
	if err != nil {
		a.fail(w, r, err)
		return nil, "", "", false
	}
	return p, v.Package, v.Version, true
}

// uploadDocs replaces the documentation of a version with the gzipped tar
// archive in the request body.
func (a *API) uploadDocs(w http.ResponseWriter, r *http.Request) {
	p, name, version, ok := a.docsPublisher(w, r)
	if !ok {
		return
	}
	limit := a.MaxDocsBytes
	if limit <= 0 {
		limit = 200 << 20
	}
	if r.ContentLength > limit {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large",
			"The documentation archive is larger than this server accepts ("+strconv.FormatInt(limit>>20, 10)+" MiB).")
		return
	}
	m, err := a.Docs.Store(r.Context(), name, version, http.MaxBytesReader(w, r.Body, limit))
	var inv *docs.InvalidError
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large",
			"The documentation archive is larger than this server accepts ("+strconv.FormatInt(limit>>20, 10)+" MiB).")
		return
	case errors.As(err, &inv):
		writeError(w, http.StatusBadRequest, "invalid_documentation", inv.Message)
		return
	case err != nil:
		a.fail(w, r, err)
		return
	}
	details := map[string]any{"version": version, "files": len(m.Files), "bytes": m.Bytes}
	if p.Workload != "" {
		details["workload"] = p.Workload
	}
	a.Audit.Record(r.Context(), audit.ActorName(p), "docs.upload", name, details)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"package": name, "version": version, "files": len(m.Files), "bytes": m.Bytes,
		"url": a.Base.Base(r) + DocsPrefix + name + "/" + url.PathEscape(version) + "/",
	})
}

func (a *API) deleteDocs(w http.ResponseWriter, r *http.Request) {
	p, name, version, ok := a.docsPublisher(w, r)
	if !ok {
		return
	}
	if !a.Docs.Has(r.Context(), name, version) {
		writeError(w, http.StatusNotFound, "not_found", "Version "+quote(version)+" of package "+quote(name)+" has no documentation.")
		return
	}
	if err := a.Docs.Delete(r.Context(), name, version); err != nil {
		a.fail(w, r, err)
		return
	}
	a.Audit.Record(r.Context(), audit.ActorName(p), "docs.delete", name, map[string]any{"version": version})
	w.WriteHeader(http.StatusNoContent)
}

// docTypes are the content types of what documentation consists of. Files
// of other kinds are served as downloads, never as something a browser
// would run.
var docTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8",
	".json": "application/json", ".map": "application/json", ".txt": "text/plain; charset=utf-8",
	".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".ico": "image/x-icon",
	".woff": "font/woff", ".woff2": "font/woff2", ".ttf": "font/ttf", ".otf": "font/otf",
}

// serveDocs serves one file of a version's documentation.
//
// The files were uploaded by whoever may publish the package and include
// scripts, and they are served from the address of the web interface. So
// that a page of documentation cannot act as the person reading it, every
// response carries a policy that keeps its scripts inside the documentation:
// they may load and fetch only from their own package's documentation, and
// may not open windows, submit forms or embed other pages.
func (a *API) serveDocs(w http.ResponseWriter, r *http.Request) {
	name, version, file := r.PathValue("package"), r.PathValue("version"), r.PathValue("path")

	// A service worker would outlive the page and answer later requests
	// with pages of its own making, free of the policy below. Browsers say
	// when a script is fetched to become one.
	if r.Header.Get("Service-Worker") != "" || r.Header.Get("Sec-Fetch-Dest") == "serviceworker" {
		writeError(w, http.StatusForbidden, "forbidden", "Documentation may not install a service worker.")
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
	} else if r.Header.Get("Authorization") == "" && a.Access.Policy.ReadMode != access.ReadPublic {
		// A person following a link: let them sign in and come back.
		http.Redirect(w, r, a.Base.Base(r)+"/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	} else if !a.authorizeRead(w, r, name) {
		return
	}

	missing := func() {
		writeError(w, http.StatusNotFound, "not_found", "There is no such page in the documentation of "+quote(name)+" "+quote(version)+".")
	}
	if version == "latest" {
		l, err := a.Registry.Package(r.Context(), name)
		if err != nil {
			missing()
			return
		}
		version = l.Latest.Version
	} else if v, err := a.Registry.Version(r.Context(), name, version); err != nil {
		missing()
		return
	} else {
		version = v.Version
	}
	here := a.Base.Base(r) + DocsPrefix + name + "/" + url.PathEscape(r.PathValue("version"))
	// Relative links in the pages need the directory's address to end in a
	// slash.
	if file == "" && !strings.HasSuffix(r.URL.Path, "/") {
		http.Redirect(w, r, here+"/", http.StatusMovedPermanently)
		return
	}
	if file == "" || strings.HasSuffix(file, "/") {
		file += "index.html"
	}
	rc, size, err := a.Docs.Open(r.Context(), name, version, file)
	if errors.Is(err, docs.ErrNotFound) {
		missing()
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	defer rc.Close()

	h := w.Header()
	ctype, known := docTypes[strings.ToLower(path.Ext(file))]
	if !known {
		ctype = "application/octet-stream"
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(file)}))
	}
	// Only this package's documentation: the pages of one package may not
	// read those of another, which the reader may see and its publisher
	// may not.
	scope := a.Base.Base(r) + DocsPrefix + name + "/"
	h.Set("Content-Type", ctype)
	h.Set("Content-Security-Policy", strings.Join([]string{
		"default-src 'none'",
		"script-src " + scope + " 'unsafe-inline'",
		"style-src " + scope + " 'unsafe-inline' https://fonts.googleapis.com",
		"font-src " + scope + " data: https://fonts.gstatic.com",
		"img-src " + scope + " data:",
		"connect-src " + scope,
		"worker-src 'none'",
		"base-uri 'none'",
		"form-action 'none'",
		"frame-ancestors 'none'",
		// Keeps the address it was served from, so that signed-in readers
		// can load its files, but may not open windows or submit forms.
		"sandbox allow-scripts allow-same-origin",
	}, "; "))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cache-Control", "private, max-age=300")
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method != http.MethodHead {
		io.Copy(w, rc)
	}
}
