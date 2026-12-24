package docs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	blobfs "github.com/kem-labs/pubpkg/internal/store/blob/fs"
)

type entry struct {
	name, body string
	typeflag   byte
}

func archive(entries ...entry) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if e.typeflag == 0 {
			e.typeflag = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: e.typeflag, Size: int64(len(e.body))}
		if e.typeflag != tar.TypeReg {
			hdr.Size, hdr.Linkname = 0, "/etc/passwd"
		}
		tw.WriteHeader(hdr)
		if e.typeflag == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func stored(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	filepath.WalkDir(dir, func(_ string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func TestStoreOpenDelete(t *testing.T) {
	dir := t.TempDir()
	blobs, err := blobfs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Blobs: blobs}
	ctx := t.Context()

	if s.Has(ctx, "foo", "1.0.0") {
		t.Fatal("documentation exists before any upload")
	}
	if _, _, err := s.Open(ctx, "foo", "1.0.0", "index.html"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open before upload: %v", err)
	}

	m, err := s.Store(ctx, "foo", "1.0.0+build.1", bytes.NewReader(archive(
		entry{name: "./", typeflag: tar.TypeDir},
		entry{name: "./index.html", body: "<h1>foo</h1>"},
		entry{name: "foo/Foo-class.html", body: "class"},
		entry{name: "foo/$Bar/operator ==.html", body: "odd name"},
		entry{name: "static-assets/docs.dart.js", body: "js"},
	)))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 4 || m.Bytes != int64(len("<h1>foo</h1>classodd namejs")) {
		t.Errorf("manifest = %+v", m)
	}
	read := func(version, name string) string {
		t.Helper()
		rc, _, err := s.Open(ctx, "foo", version, name)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer rc.Close()
		raw, _ := io.ReadAll(rc)
		return string(raw)
	}
	if read("1.0.0+build.1", "index.html") != "<h1>foo</h1>" || read("1.0.0+build.1", "foo/$Bar/operator ==.html") != "odd name" {
		t.Error("files do not read back")
	}
	for _, name := range []string{"missing.html", "../index.html", "/index.html", "foo/../index.html", "", "foo//Foo-class.html"} {
		if _, _, err := s.Open(ctx, "foo", "1.0.0+build.1", name); !errors.Is(err, ErrNotFound) {
			t.Errorf("open %q: %v", name, err)
		}
	}
	// Another version does not see them.
	if s.Has(ctx, "foo", "1.0.0") {
		t.Error("another version has the documentation")
	}

	// A second upload replaces the first: files that are gone are removed.
	if _, err := s.Store(ctx, "foo", "1.0.0+build.1", bytes.NewReader(archive(
		entry{name: "index.html", body: "<h1>new</h1>"},
		entry{name: "other.html", body: "other"},
	))); err != nil {
		t.Fatal(err)
	}
	if read("1.0.0+build.1", "index.html") != "<h1>new</h1>" {
		t.Error("the replacement is not served")
	}
	if _, _, err := s.Open(ctx, "foo", "1.0.0+build.1", "foo/Foo-class.html"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a file of the replaced documentation is still served: %v", err)
	}
	if n := stored(t, dir); n != 3 {
		t.Errorf("%d objects stored after replacing, want 3", n)
	}

	if err := s.Delete(ctx, "foo", "1.0.0+build.1"); err != nil {
		t.Fatal(err)
	}
	if s.Has(ctx, "foo", "1.0.0+build.1") || stored(t, dir) != 0 {
		t.Errorf("after deleting, %d objects are left", stored(t, dir))
	}
	if err := s.Delete(ctx, "foo", "1.0.0+build.1"); err != nil {
		t.Errorf("deleting what is not there: %v", err)
	}
}

func TestRefusedArchives(t *testing.T) {
	dir := t.TempDir()
	blobs, err := blobfs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Blobs: blobs, MaxFiles: 3, MaxBytes: 100}
	index := entry{name: "index.html", body: "x"}
	for name, c := range map[string]struct {
		data []byte
		want string
	}{
		"not an archive":      {[]byte("plain text"), "not a gzipped tar"},
		"no index":            {archive(entry{name: "api/index.html", body: "x"}), "no index.html"},
		"a symlink":           {archive(index, entry{name: "passwd", typeflag: tar.TypeSymlink}), "not a plain file"},
		"a hard link":         {archive(index, entry{name: "passwd", typeflag: tar.TypeLink}), "not a plain file"},
		"leaving the root":    {archive(index, entry{name: "../../etc/cron.d/x", body: "x"}), "unusable name"},
		"an absolute path":    {archive(index, entry{name: "/etc/passwd", body: "x"}), "unusable name"},
		"a backslash":         {archive(index, entry{name: `a\..\b`, body: "x"}), "unusable name"},
		"the same file twice": {archive(index, index), "twice"},
		"too many files":      {archive(index, entry{name: "a", body: "x"}, entry{name: "b", body: "x"}, entry{name: "c", body: "x"}), "more than 3 files"},
		"too large":           {archive(index, entry{name: "big", body: strings.Repeat("x", 200)}), "larger than"},
		"cut short":           {archive(index, entry{name: "a", body: strings.Repeat("y", 50)})[:60], "damaged"},
	} {
		_, err := s.Store(t.Context(), "foo", "1.0.0", bytes.NewReader(c.data))
		var inv *InvalidError
		if !errors.As(err, &inv) || !strings.Contains(inv.Message, c.want) {
			t.Errorf("%s: %v, want a message with %q", name, err, c.want)
		}
		if s.Has(t.Context(), "foo", "1.0.0") {
			t.Errorf("%s: documentation exists after a refused upload", name)
		}
		if n := stored(t, dir); n != 0 {
			t.Errorf("%s: %d objects left behind", name, n)
		}
	}
}
