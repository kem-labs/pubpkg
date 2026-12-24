// Package blob defines storage for opaque byte objects such as package
// archives. Implementations live in subpackages; every implementation must
// pass the suite in blobtest.
package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

var (
	// ErrNotFound is returned when no object exists under a key.
	ErrNotFound = errors.New("blob: not found")
	// ErrInvalidKey is returned when a key does not satisfy ValidateKey.
	ErrInvalidKey = errors.New("blob: invalid key")
)

// Info describes a stored object.
type Info struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// Store holds objects addressed by key.
//
// Implementations must be safe for concurrent use. Put must be atomic: a
// reader sees either the complete previous object, the complete new object,
// or ErrNotFound, and a failed Put leaves no object behind.
type Store interface {
	// Put stores everything read from r under key, replacing any existing
	// object.
	Put(ctx context.Context, key string, r io.Reader) (Info, error)
	// Open returns a reader for the object. The caller must close it.
	Open(ctx context.Context, key string) (io.ReadCloser, Info, error)
	// Stat returns the object's metadata without reading it.
	Stat(ctx context.Context, key string) (Info, error)
	// Delete removes the object. Deleting a missing object is not an error.
	Delete(ctx context.Context, key string) error
	// Ping reports whether the store is usable. It backs the readiness check.
	Ping(ctx context.Context) error
}

// Signer is implemented by stores that can give out a URL from which a
// client downloads an object directly, for a limited time and without
// further credentials. filename, if not empty, is the name the download is
// saved under.
type Signer interface {
	SignedURL(ctx context.Context, key string, ttl time.Duration, filename string) (string, error)
}

// Lister is implemented by stores that can enumerate their objects, in key
// order. Backups use it.
type Lister interface {
	List(ctx context.Context, fn func(Info) error) error
}

// MaxKeyLength is the longest key a Store accepts, in bytes.
const MaxKeyLength = 512

// ValidateKey checks that key is safe to use with any Store.
//
// A key is one or more segments joined by "/". Each segment consists of ASCII
// letters, digits, ".", "_", "+" and "-", and does not start with ".". That
// rules out empty segments, "." and "..", so a key can never escape the
// store's root, and it leaves dot-prefixed names free for a store's own use.
func ValidateKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty", ErrInvalidKey)
	}
	if len(key) > MaxKeyLength {
		return fmt.Errorf("%w: longer than %d bytes", ErrInvalidKey, MaxKeyLength)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" {
			return fmt.Errorf("%w: empty segment in %q", ErrInvalidKey, key)
		}
		if seg[0] == '.' {
			return fmt.Errorf("%w: segment starts with a dot in %q", ErrInvalidKey, key)
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			ok := c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
				c == '.' || c == '_' || c == '+' || c == '-'
			if !ok {
				return fmt.Errorf("%w: character %q not allowed in %q", ErrInvalidKey, c, key)
			}
		}
	}
	return nil
}
