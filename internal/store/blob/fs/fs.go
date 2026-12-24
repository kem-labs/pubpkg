// Package fs implements blob.Store on a local directory.
package fs

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/blob"
)

// tmpDir holds uploads in progress. It sits inside the root so that the final
// rename stays on one filesystem, and its dot prefix keeps it out of the key
// space (see blob.ValidateKey).
const tmpDir = ".tmp"

// Store is a blob.Store backed by a directory tree.
type Store struct {
	root string
}

var _ blob.Store = (*Store)(nil)

// New returns a Store rooted at dir, creating the directory if needed.
func New(dir string) (*Store, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("blob/fs: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(root, tmpDir), 0o750); err != nil {
		return nil, fmt.Errorf("blob/fs: %w", err)
	}
	return &Store{root: root}, nil
}

func (s *Store) path(key string) (string, error) {
	if err := blob.ValidateKey(key); err != nil {
		return "", err
	}
	return filepath.Join(s.root, filepath.FromSlash(key)), nil
}

// Put writes to a temporary file, syncs it, and renames it into place.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (_ blob.Info, err error) {
	dst, err := s.path(key)
	if err != nil {
		return blob.Info{}, err
	}

	tmp, err := os.CreateTemp(filepath.Join(s.root, tmpDir), "put-*")
	if err != nil {
		return blob.Info{}, fmt.Errorf("blob/fs: %w", err)
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()

	if _, err = io.Copy(tmp, &ctxReader{ctx: ctx, r: r}); err != nil {
		return blob.Info{}, fmt.Errorf("blob/fs: writing %q: %w", key, err)
	}
	if err = tmp.Sync(); err != nil {
		return blob.Info{}, fmt.Errorf("blob/fs: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return blob.Info{}, fmt.Errorf("blob/fs: %w", err)
	}
	if err = os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return blob.Info{}, fmt.Errorf("blob/fs: %w", err)
	}
	if err = replace(tmp.Name(), dst); err != nil {
		return blob.Info{}, fmt.Errorf("blob/fs: %w", err)
	}
	return s.Stat(ctx, key)
}

// replace renames a finished file into place. On Windows a rename is
// refused while another one onto the same name is under way or the file
// there is open, which passes in a moment, so it is tried again for a
// while; elsewhere a rename replaces the file whatever else goes on.
func replace(from, to string) error {
	err := os.Rename(from, to)
	if runtime.GOOS != "windows" {
		return err
	}
	for wait := time.Millisecond; err != nil && errors.Is(err, iofs.ErrPermission) && wait < time.Second; wait *= 2 {
		time.Sleep(wait)
		err = os.Rename(from, to)
	}
	return err
}

// Open returns the file for key.
func (s *Store) Open(_ context.Context, key string) (io.ReadCloser, blob.Info, error) {
	p, err := s.path(key)
	if err != nil {
		return nil, blob.Info{}, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, blob.Info{}, mapErr(key, err)
	}
	st, err := f.Stat()
	if err == nil && st.IsDir() {
		err = iofs.ErrNotExist
	}
	if err != nil {
		f.Close()
		return nil, blob.Info{}, mapErr(key, err)
	}
	return f, info(key, st), nil
}

// Stat returns metadata for key.
func (s *Store) Stat(_ context.Context, key string) (blob.Info, error) {
	p, err := s.path(key)
	if err != nil {
		return blob.Info{}, err
	}
	st, err := os.Stat(p)
	if err == nil && st.IsDir() {
		err = iofs.ErrNotExist
	}
	if err != nil {
		return blob.Info{}, mapErr(key, err)
	}
	return info(key, st), nil
}

// Delete removes the file for key.
func (s *Store) Delete(ctx context.Context, key string) error {
	p, err := s.path(key)
	if err != nil {
		return err
	}
	// Refuse to remove a directory that happens to share a key prefix.
	if _, err := s.Stat(ctx, key); err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return nil
		}
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return fmt.Errorf("blob/fs: %w", err)
	}
	return nil
}

// Ping checks that the root directory can be written to.
func (s *Store) Ping(context.Context) error {
	f, err := os.CreateTemp(filepath.Join(s.root, tmpDir), "ping-*")
	if err != nil {
		return fmt.Errorf("blob/fs: %w", err)
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

func info(key string, st iofs.FileInfo) blob.Info {
	return blob.Info{Key: key, Size: st.Size(), ModTime: st.ModTime()}
}

func mapErr(key string, err error) error {
	// ENOTDIR means a path component is a file, which for a key lookup is
	// simply "no such object".
	if errors.Is(err, iofs.ErrNotExist) || isNotDir(err) {
		return fmt.Errorf("%w: %q", blob.ErrNotFound, key)
	}
	return fmt.Errorf("blob/fs: %w", err)
}

// ctxReader stops a copy once the context is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

var _ blob.Lister = (*Store)(nil)

// List implements blob.Lister.
func (s *Store) List(ctx context.Context, fn func(blob.Info) error) error {
	return filepath.WalkDir(s.root, func(path string, d iofs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("blob/fs: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(s.root, path)
		if err != nil {
			return fmt.Errorf("blob/fs: %w", err)
		}
		if d.IsDir() {
			if rel != "." && d.Name()[0] == '.' {
				return filepath.SkipDir // uploads in progress
			}
			return nil
		}
		key := filepath.ToSlash(rel)
		if blob.ValidateKey(key) != nil || !d.Type().IsRegular() {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return nil // deleted while listing
			}
			return fmt.Errorf("blob/fs: %w", err)
		}
		return fn(info(key, st))
	})
}
