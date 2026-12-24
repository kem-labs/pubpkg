// Package blobtest is the contract every blob.Store implementation must pass.
package blobtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/kem-labs/pubpkg/internal/store/blob"
)

// FailingReader returns a reader that yields prefix and then fails.
func FailingReader(prefix string) io.Reader {
	return io.MultiReader(strings.NewReader(prefix), errReader{})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("blobtest: injected read failure") }

// Run executes the contract against stores made by newStore, which must
// return an empty store each time it is called.
func Run(t *testing.T, newStore func(t *testing.T) blob.Store) {
	t.Helper()

	read := func(t *testing.T, s blob.Store, key string) []byte {
		t.Helper()
		rc, _, err := s.Open(t.Context(), key)
		if err != nil {
			t.Fatalf("Open(%q): %v", key, err)
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("reading %q: %v", key, err)
		}
		return data
	}

	t.Run("ping", func(t *testing.T) {
		if err := newStore(t).Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("put then open and stat", func(t *testing.T) {
		s := newStore(t)
		data := make([]byte, 300_000)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		const key = "packages/foo/1.0.0+1.tar.gz"

		info, err := s.Put(t.Context(), key, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if info.Key != key || info.Size != int64(len(data)) {
			t.Errorf("Put info = %+v", info)
		}

		st, err := s.Stat(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		if st.Key != key || st.Size != int64(len(data)) || st.ModTime.IsZero() {
			t.Errorf("Stat info = %+v", st)
		}

		rc, oi, err := s.Open(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		rc.Close()
		if oi.Size != int64(len(data)) {
			t.Errorf("Open info = %+v", oi)
		}
		if !bytes.Equal(read(t, s, key), data) {
			t.Error("content read back differs from content written")
		}
	})

	t.Run("empty object", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.Put(t.Context(), "empty", strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
		if got := read(t, s, "empty"); len(got) != 0 {
			t.Errorf("read %d bytes from an empty object", len(got))
		}
	})

	t.Run("put replaces", func(t *testing.T) {
		s := newStore(t)
		for _, content := range []string{"first version", "second"} {
			if _, err := s.Put(t.Context(), "k", strings.NewReader(content)); err != nil {
				t.Fatal(err)
			}
			if got := string(read(t, s, "k")); got != content {
				t.Errorf("content = %q, want %q", got, content)
			}
		}
	})

	t.Run("missing object", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.Put(t.Context(), "dir/file", strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		// "dir" is a prefix of a key, not an object; "dir/file/x" would need
		// "dir/file" to be a prefix.
		for _, key := range []string{"nope", "dir", "dir/file/x", "dir/other"} {
			if _, _, err := s.Open(t.Context(), key); !errors.Is(err, blob.ErrNotFound) {
				t.Errorf("Open(%q) error = %v, want ErrNotFound", key, err)
			}
			if _, err := s.Stat(t.Context(), key); !errors.Is(err, blob.ErrNotFound) {
				t.Errorf("Stat(%q) error = %v, want ErrNotFound", key, err)
			}
			if err := s.Delete(t.Context(), key); err != nil {
				t.Errorf("Delete(%q) of a missing object: %v", key, err)
			}
		}
		if got := string(read(t, s, "dir/file")); got != "x" {
			t.Errorf("deleting a prefix damaged the object: %q", got)
		}
	})

	t.Run("delete", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.Put(t.Context(), "a/b", strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(t.Context(), "a/b"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Stat(t.Context(), "a/b"); !errors.Is(err, blob.ErrNotFound) {
			t.Errorf("Stat after Delete error = %v, want ErrNotFound", err)
		}
	})

	t.Run("invalid keys", func(t *testing.T) {
		s := newStore(t)
		keys := []string{
			"", "/", "/a", "a/", "a//b", ".", "..", "../a", "a/../b", "a/./b",
			".hidden", "a/.hidden", `a\b`, "a b", "a\x00b", "é", "a?b", "a:b",
			strings.Repeat("a", blob.MaxKeyLength+1),
		}
		for _, key := range keys {
			if _, err := s.Put(t.Context(), key, strings.NewReader("x")); !errors.Is(err, blob.ErrInvalidKey) {
				t.Errorf("Put(%q) error = %v, want ErrInvalidKey", key, err)
			}
			if _, _, err := s.Open(t.Context(), key); !errors.Is(err, blob.ErrInvalidKey) {
				t.Errorf("Open(%q) error = %v, want ErrInvalidKey", key, err)
			}
			if _, err := s.Stat(t.Context(), key); !errors.Is(err, blob.ErrInvalidKey) {
				t.Errorf("Stat(%q) error = %v, want ErrInvalidKey", key, err)
			}
			if err := s.Delete(t.Context(), key); !errors.Is(err, blob.ErrInvalidKey) {
				t.Errorf("Delete(%q) error = %v, want ErrInvalidKey", key, err)
			}
		}
	})

	t.Run("failed put stores nothing", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.Put(t.Context(), "k", FailingReader("partial")); err == nil {
			t.Fatal("Put with a failing reader succeeded")
		}
		if _, err := s.Stat(t.Context(), "k"); !errors.Is(err, blob.ErrNotFound) {
			t.Errorf("Stat after a failed Put error = %v, want ErrNotFound", err)
		}
	})

	t.Run("failed put keeps the previous object", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.Put(t.Context(), "k", strings.NewReader("original")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Put(t.Context(), "k", FailingReader("partial")); err == nil {
			t.Fatal("Put with a failing reader succeeded")
		}
		if got := string(read(t, s, "k")); got != "original" {
			t.Errorf("content = %q, want the original", got)
		}
	})

	t.Run("cancelled put stores nothing", func(t *testing.T) {
		s := newStore(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := s.Put(ctx, "k", strings.NewReader("x")); err == nil {
			t.Fatal("Put with a cancelled context succeeded")
		}
		if _, err := s.Stat(t.Context(), "k"); !errors.Is(err, blob.ErrNotFound) {
			t.Errorf("Stat error = %v, want ErrNotFound", err)
		}
	})

	t.Run("concurrent puts to one key", func(t *testing.T) {
		s := newStore(t)
		const writers = 16
		contents := make([]string, writers)
		var wg sync.WaitGroup
		for i := range writers {
			// Different lengths, so a torn write cannot pass for a valid one.
			contents[i] = strings.Repeat(fmt.Sprintf("writer-%02d;", i), 1000+i)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := s.Put(t.Context(), "shared", strings.NewReader(contents[i])); err != nil {
					t.Errorf("Put: %v", err)
				}
			}()
		}
		wg.Wait()

		got := string(read(t, s, "shared"))
		for _, c := range contents {
			if got == c {
				return
			}
		}
		t.Error("stored content does not match any single writer")
	})
}
