// Package upstreamtest provides a stand-in for an upstream package
// repository such as pub.dev, for tests.
package upstreamtest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
)

// Server is a repository that serves the packages added to it.
type Server struct {
	// URL is where it listens.
	URL string

	srv *httptest.Server

	mu         sync.Mutex
	archives   map[string]map[string][]byte // name → version → archive
	advisories map[string]string
	down       bool

	// Requests counts every request; Listings and Archives count those
	// that were answered with a listing or an archive.
	Requests, Listings, Archives atomic.Int64
	// SawCredentials is set if any request carried a token or a cookie.
	SawCredentials atomic.Bool
}

// New starts a repository. Close it when done.
func New() *Server {
	s := &Server{archives: map[string]map[string][]byte{}, advisories: map[string]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	return s
}

// Close stops the repository.
func (s *Server) Close() { s.srv.Close() }

// Add publishes versions of a package, each with a generated archive.
func (s *Server) Add(name string, versions ...string) {
	for _, v := range versions {
		s.AddArchive(name, v, archivetest.Package(name, v))
	}
}

// AddArchive publishes a version with the archive given.
func (s *Server) AddArchive(name, version string, archive []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.archives[name] == nil {
		s.archives[name] = map[string][]byte{}
	}
	s.archives[name][version] = archive
}

// SHA256 returns the checksum of a published archive.
func (s *Server) SHA256(name, version string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := sha256.Sum256(s.archives[name][version])
	return hex.EncodeToString(sum[:])
}

// SetAdvisories sets the advisories document of a package.
func (s *Server) SetAdvisories(name, doc string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.advisories[name] = doc
}

// SetDown makes every request fail, as when the repository is away.
func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.Requests.Add(1)
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		s.SawCredentials.Store(true)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/archives/"):
		// Package names have no hyphen, so the first one ends the name.
		name, version, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(path, "/api/archives/"), ".tar.gz"), "-")
		data, ok := s.archives[name][version]
		if !ok {
			http.NotFound(w, r)
			return
		}
		s.Archives.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(data)
	case strings.HasPrefix(path, "/api/packages/") && strings.HasSuffix(path, "/advisories"):
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/api/packages/"), "/advisories")
		if _, ok := s.archives[name]; !ok {
			http.NotFound(w, r)
			return
		}
		doc := s.advisories[name]
		if doc == "" {
			doc = `{"advisories":[],"advisoriesUpdated":null}`
		}
		w.Header().Set("Content-Type", "application/vnd.pub.v2+json")
		w.Write([]byte(doc))
	case strings.HasPrefix(path, "/api/packages/"):
		name := strings.TrimPrefix(path, "/api/packages/")
		versions := s.archives[name]
		if len(versions) == 0 || strings.Contains(name, "/") {
			w.Header().Set("Content-Type", "application/vnd.pub.v2+json")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":"NotFound","message":"Could not find package."}}`))
			return
		}
		// In the order of the text, which is version order for the plain
		// versions tests use.
		var order []string
		for v := range versions {
			order = append(order, v)
		}
		sort.Strings(order)
		var list []map[string]any
		for _, v := range order {
			sum := sha256.Sum256(versions[v])
			list = append(list, map[string]any{
				"version":        v,
				"archive_url":    s.URL + "/api/archives/" + name + "-" + v + ".tar.gz",
				"archive_sha256": hex.EncodeToString(sum[:]),
				"published":      "2026-01-02T03:04:05.000000Z",
				"pubspec":        map[string]any{"name": name, "version": v, "environment": map[string]any{"sdk": "^3.0.0"}},
			})
		}
		// As on pub.dev, "latest" is the newest version that is not a
		// pre-release, if there is one.
		latest := list[len(list)-1]
		for _, v := range list {
			if !strings.Contains(v["version"].(string), "-") {
				latest = v
			}
		}
		body, _ := json.Marshal(map[string]any{"name": name, "latest": latest, "versions": list})
		sum := sha256.Sum256(body)
		etag := `W/"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		s.Listings.Add(1)
		w.Header().Set("Content-Type", "application/vnd.pub.v2+json")
		w.Write(body)
	default:
		http.NotFound(w, r)
	}
}
