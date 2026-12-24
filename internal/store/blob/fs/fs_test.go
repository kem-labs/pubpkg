package fs_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/blob/blobtest"
	"github.com/kem-labs/pubpkg/internal/store/blob/fs"
)

func TestContract(t *testing.T) {
	blobtest.Run(t, func(t *testing.T) blob.Store {
		s, err := fs.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

func TestFailedPutLeavesNoTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	s, err := fs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), "a/b", blobtest.FailingReader("partial")); err == nil {
		t.Fatal("Put with a failing reader succeeded")
	}
	entries, err := os.ReadDir(filepath.Join(dir, ".tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("temporary directory has %d leftover entries", len(entries))
	}
}

func TestObjectsStayInsideRoot(t *testing.T) {
	parent := t.TempDir()
	s, err := fs.New(filepath.Join(parent, "root"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"../escape", "a/../../escape", "/abs", ".tmp/x"} {
		if _, err := s.Put(t.Context(), key, strings.NewReader("x")); err == nil {
			t.Errorf("Put(%q) succeeded", key)
		}
	}
	if _, err := os.Stat(filepath.Join(parent, "escape")); err == nil {
		t.Error("a file was written outside the root")
	}
}
