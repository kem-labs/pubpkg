// Package docs stores and serves the API documentation of package versions:
// the output of "dart doc", uploaded as an archive.
package docs

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/blob"
)

// ErrNotFound means there is no documentation, or no such file in it.
var ErrNotFound = errors.New("docs: not found")

// InvalidError says what is wrong with an uploaded archive, in words meant
// for whoever uploaded it.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &InvalidError{Message: fmt.Sprintf(format, args...)}
}

// Defaults for a Service's limits.
const (
	DefaultMaxFiles = 50_000
	DefaultMaxBytes = 512 << 20
	maxPathLength   = 400
)

// Service keeps documentation in blob storage. Every file is an object of
// its own, so one can be served without reading the others, and a manifest
// lists them.
type Service struct {
	Blobs blob.Store
	// MaxFiles and MaxBytes bound one version's documentation, unpacked.
	// Zero means the defaults.
	MaxFiles int
	MaxBytes int64
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Manifest describes the documentation of one version.
type Manifest struct {
	Package  string    `json:"package"`
	Version  string    `json:"version"`
	Uploaded time.Time `json:"uploaded"`
	Bytes    int64     `json:"bytes"`
	// Files maps each file's path to its size.
	Files map[string]int64 `json:"files"`
}

func prefix(pkg, version string) string { return "docs/" + pkg + "/" + version + "/" }

// fileKey is where a file is kept. Paths in documentation contain
// characters that keys may not, so the key is derived from the path.
func fileKey(pkg, version, name string) string {
	sum := sha256.Sum256([]byte(name))
	return prefix(pkg, version) + "f-" + hex.EncodeToString(sum[:16])
}

func manifestKey(pkg, version string) string { return prefix(pkg, version) + "manifest.json" }

// cleanName checks the name of an archive entry and returns the path the
// file is served at.
func cleanName(name string) (string, error) {
	if strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") {
		return "", invalid("the archive holds a file with an unusable name: %q", name)
	}
	name = strings.TrimPrefix(name, "./")
	if name == "" || len(name) > maxPathLength || path.Clean(name) != name {
		return "", invalid("the archive holds a file with an unusable name: %q", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "", invalid("the archive holds a file with an unusable name: %q", name)
		}
	}
	return name, nil
}

// Manifest returns the manifest of a version's documentation, or
// ErrNotFound.
func (s *Service) Manifest(ctx context.Context, pkg, version string) (Manifest, error) {
	rc, _, err := s.Blobs.Open(ctx, manifestKey(pkg, version))
	if errors.Is(err, blob.ErrNotFound) || errors.Is(err, blob.ErrInvalidKey) {
		return Manifest{}, ErrNotFound
	}
	if err != nil {
		return Manifest{}, err
	}
	defer rc.Close()
	var m Manifest
	if err := json.NewDecoder(io.LimitReader(rc, 64<<20)).Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("docs: reading the manifest of %s %s: %w", pkg, version, err)
	}
	return m, nil
}

// Has reports whether a version has documentation.
func (s *Service) Has(ctx context.Context, pkg, version string) bool {
	_, err := s.Blobs.Stat(ctx, manifestKey(pkg, version))
	return err == nil
}

// Store replaces a version's documentation with the contents of a gzipped
// tar archive, which must hold index.html at its top. It returns an
// *InvalidError when the archive is not acceptable.
func (s *Service) Store(ctx context.Context, pkg, version string, archive io.Reader) (Manifest, error) {
	maxFiles, maxBytes := s.MaxFiles, s.MaxBytes
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFiles
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	old, err := s.Manifest(ctx, pkg, version)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Manifest{}, err
	}

	gz, err := gzip.NewReader(archive)
	if err != nil {
		return Manifest{}, invalid("the upload is not a gzipped tar archive")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	m := Manifest{Package: pkg, Version: version, Uploaded: now.UTC().Truncate(time.Second), Files: map[string]int64{}}

	// Whatever goes wrong, what was written for this upload is removed
	// again, unless it replaced a file of the documentation that was there.
	written := []string{}
	ok := false
	defer func() {
		if ok {
			return
		}
		for _, name := range written {
			if _, kept := old.Files[name]; !kept {
				s.Blobs.Delete(context.WithoutCancel(ctx), fileKey(pkg, version, name))
			}
		}
	}()

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return Manifest{}, ctx.Err()
			}
			return Manifest{}, invalid("the archive is damaged or cut short")
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeXGlobalHeader, tar.TypeXHeader:
			continue
		case tar.TypeReg:
		default:
			return Manifest{}, invalid("the archive holds %q, which is not a plain file; links and devices are not accepted", hdr.Name)
		}
		name, err := cleanName(hdr.Name)
		if err != nil {
			return Manifest{}, err
		}
		if _, dup := m.Files[name]; dup {
			return Manifest{}, invalid("the archive holds %q twice", name)
		}
		if len(m.Files) >= maxFiles {
			return Manifest{}, invalid("the documentation has more than %d files", maxFiles)
		}
		if hdr.Size < 0 || m.Bytes+hdr.Size > maxBytes {
			return Manifest{}, invalid("the documentation is larger than %d MiB unpacked", maxBytes>>20)
		}
		// The header's size is what tar hands out, so this cannot read more.
		info, err := s.Blobs.Put(ctx, fileKey(pkg, version, name), tr)
		if err != nil {
			if ctx.Err() != nil {
				return Manifest{}, ctx.Err()
			}
			return Manifest{}, fmt.Errorf("docs: storing %s: %w", name, err)
		}
		written = append(written, name)
		m.Files[name] = info.Size
		m.Bytes += info.Size
	}
	if _, has := m.Files["index.html"]; !has {
		return Manifest{}, invalid(`the archive has no index.html at its top. Make it from inside the directory "dart doc" wrote, usually doc/api`)
	}

	raw, err := json.Marshal(m)
	if err != nil {
		return Manifest{}, err
	}
	if _, err := s.Blobs.Put(ctx, manifestKey(pkg, version), strings.NewReader(string(raw))); err != nil {
		return Manifest{}, fmt.Errorf("docs: storing the manifest: %w", err)
	}
	ok = true
	// Files of the documentation this replaced that are no longer part of it.
	for name := range old.Files {
		if _, kept := m.Files[name]; !kept {
			s.Blobs.Delete(context.WithoutCancel(ctx), fileKey(pkg, version, name))
		}
	}
	return m, nil
}

// Open returns one file of a version's documentation. name is its path
// inside the documentation, without a leading slash.
func (s *Service) Open(ctx context.Context, pkg, version, name string) (io.ReadCloser, int64, error) {
	if _, err := cleanName(name); err != nil {
		return nil, 0, ErrNotFound
	}
	rc, info, err := s.Blobs.Open(ctx, fileKey(pkg, version, name))
	if errors.Is(err, blob.ErrNotFound) || errors.Is(err, blob.ErrInvalidKey) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	return rc, info.Size, nil
}

// Delete removes a version's documentation. It is not an error if there is
// none.
func (s *Service) Delete(ctx context.Context, pkg, version string) error {
	m, err := s.Manifest(ctx, pkg, version)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// The manifest goes first: from then on there is no documentation, and
	// what is left are files nothing refers to.
	if err := s.Blobs.Delete(ctx, manifestKey(pkg, version)); err != nil && !errors.Is(err, blob.ErrNotFound) {
		return err
	}
	var first error
	for name := range m.Files {
		if err := s.Blobs.Delete(ctx, fileKey(pkg, version, name)); err != nil && !errors.Is(err, blob.ErrNotFound) && first == nil {
			first = err
		}
	}
	return first
}
