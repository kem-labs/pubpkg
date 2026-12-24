package archive_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/kem-labs/pubpkg/internal/archive"
	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
)

type entry = archivetest.Entry

var build = archivetest.Build

const pubspec = "name: pkg\nversion: 1.0.0\n"

func read(data []byte) (*archive.Contents, error) {
	return archive.Read(bytes.NewReader(data), archive.DefaultLimits)
}

func TestReadsPackage(t *testing.T) {
	c, err := read(build(
		entry{Name: "lib/", Typeflag: tar.TypeDir},
		entry{Name: "lib/pkg.dart", Body: "void f() {}"},
		entry{Name: "README.md", Body: "# pkg"},
		entry{Name: "CHANGELOG.md", Body: "## 1.0.0"},
		entry{Name: "pubspec.yaml", Body: pubspec},
		// Same names deeper in the tree are not the package's own.
		entry{Name: "example/README.md", Body: "example readme"},
		entry{Name: "example/pubspec.yaml", Body: "name: example\n"},
	))
	if err != nil {
		t.Fatal(err)
	}
	if string(c.Pubspec) != pubspec || c.Readme != "# pkg" || c.Changelog != "## 1.0.0" {
		t.Errorf("contents = %+v", c)
	}
	if c.Entries != 7 {
		t.Errorf("Entries = %d, want 7", c.Entries)
	}
	if want := int64(len("void f() {}# pkg## 1.0.0"+pubspec) + len("example readme") + len("name: example\n")); c.UnpackedBytes != want {
		t.Errorf("UnpackedBytes = %d, want %d", c.UnpackedBytes, want)
	}
}

func TestDotSlashPrefixedNames(t *testing.T) {
	c, err := read(build(
		entry{Name: "./pubspec.yaml", Body: pubspec},
		entry{Name: "./README.md", Body: "readme"},
	))
	if err != nil {
		t.Fatal(err)
	}
	if string(c.Pubspec) != pubspec || c.Readme != "readme" {
		t.Errorf("contents = %+v", c)
	}
}

func TestReadmeAndChangelogVariants(t *testing.T) {
	// Case does not matter, and Markdown wins over plain text whatever the
	// order in the archive.
	c, err := read(build(
		entry{Name: "pubspec.yaml", Body: pubspec},
		entry{Name: "README", Body: "plain"},
		entry{Name: "Readme.MD", Body: "markdown"},
		entry{Name: "readme.txt", Body: "txt"},
		entry{Name: "ChangeLog", Body: "plain changelog"},
	))
	if err != nil {
		t.Fatal(err)
	}
	if c.Readme != "markdown" || c.Changelog != "plain changelog" {
		t.Errorf("Readme = %q, Changelog = %q", c.Readme, c.Changelog)
	}

	c, err = read(build(entry{Name: "pubspec.yaml", Body: pubspec}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Readme != "" || c.Changelog != "" {
		t.Errorf("a package without README/CHANGELOG gave %+v", c)
	}
}

func TestTextIsCutAndSanitised(t *testing.T) {
	lim := archive.DefaultLimits
	lim.MaxTextBytes = 10
	c, err := archive.Read(bytes.NewReader(build(
		entry{Name: "pubspec.yaml", Body: pubspec},
		entry{Name: "README.md", Body: strings.Repeat("a", 100)},
		entry{Name: "CHANGELOG.md", Body: "ok\xff\xfeok"},
	)), lim)
	if err != nil {
		t.Fatal(err)
	}
	if c.Readme != strings.Repeat("a", 10) {
		t.Errorf("Readme = %q", c.Readme)
	}
	if c.Changelog != "ok\uFFFDok" {
		t.Errorf("Changelog = %q", c.Changelog)
	}
}

func TestRejects(t *testing.T) {
	ok := entry{Name: "pubspec.yaml", Body: pubspec}
	cases := map[string]struct {
		data    []byte
		wantErr string
	}{
		"empty input":         {nil, "not gzip-compressed"},
		"not gzip":            {[]byte("PK\x03\x04 this is a zip"), "not gzip-compressed"},
		"gzip of non-tar":     {gzipOf([]byte(strings.Repeat("not a tar file ", 100))), "not a valid gzipped tar"},
		"truncated":           {build(ok, entry{Name: "big", Body: strings.Repeat("x", 5000)})[:60], "not a valid gzipped tar"},
		"no pubspec":          {build(entry{Name: "README.md", Body: "x"}), "no pubspec.yaml"},
		"empty tar":           {build(), "no pubspec.yaml"},
		"nested pubspec only": {build(entry{Name: "pkg/pubspec.yaml", Body: pubspec}), "no pubspec.yaml"},
		"wrong case pubspec":  {build(entry{Name: "Pubspec.yaml", Body: pubspec}), "no pubspec.yaml"},
		"duplicate pubspec":   {build(ok, ok), "more than once"},
		"duplicate via ./":    {build(ok, entry{Name: "./pubspec.yaml", Body: pubspec}), "more than once"},
		"parent path":         {build(ok, entry{Name: "../evil", Body: "x"}), "leaves the package directory"},
		"inner parent path":   {build(ok, entry{Name: "lib/../../evil", Body: "x"}), "leaves the package directory"},
		"absolute path":       {build(ok, entry{Name: "/etc/passwd", Body: "x"}), "absolute path"},
		"backslash":           {build(ok, entry{Name: `lib\evil`, Body: "x"}), "unusable name"},
		"symlink":             {build(ok, entry{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}), "links are not allowed"},
		"hard link":           {build(ok, entry{Name: "link", Typeflag: tar.TypeLink, Linkname: "pubspec.yaml"}), "links are not allowed"},
		"device":              {build(ok, entry{Name: "dev", Typeflag: tar.TypeChar}), "neither a file nor a directory"},
		"fifo":                {build(ok, entry{Name: "pipe", Typeflag: tar.TypeFifo}), "neither a file nor a directory"},
	}
	for name, c := range cases {
		got, err := read(c.data)
		if err == nil {
			t.Errorf("%s: accepted: %+v", name, got)
			continue
		}
		var inv *archive.InvalidError
		if !errors.As(err, &inv) {
			t.Errorf("%s: error %v is not an InvalidError", name, err)
		}
		if !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: error %q does not mention %q", name, err, c.wantErr)
		}
	}
}

func TestLimits(t *testing.T) {
	ok := entry{Name: "pubspec.yaml", Body: pubspec}

	lim := archive.DefaultLimits
	lim.MaxEntries = 3
	if _, err := archive.Read(bytes.NewReader(build(ok, entry{Name: "a"}, entry{Name: "b"})), lim); err != nil {
		t.Errorf("3 entries with a limit of 3: %v", err)
	}
	if _, err := archive.Read(bytes.NewReader(build(ok, entry{Name: "a"}, entry{Name: "b"}, entry{Name: "c"})), lim); err == nil || !strings.Contains(err.Error(), "more than 3 entries") {
		t.Errorf("4 entries with a limit of 3: %v", err)
	}

	lim = archive.DefaultLimits
	lim.MaxUnpackedBytes = int64(len(pubspec)) + 100
	if _, err := archive.Read(bytes.NewReader(build(ok, entry{Name: "a", Body: strings.Repeat("x", 100)})), lim); err != nil {
		t.Errorf("exactly at the size limit: %v", err)
	}
	if _, err := archive.Read(bytes.NewReader(build(ok, entry{Name: "a", Body: strings.Repeat("x", 101)})), lim); err == nil || !strings.Contains(err.Error(), "unpacks to more than") {
		t.Errorf("one byte over the size limit: %v", err)
	}

	lim = archive.DefaultLimits
	lim.MaxPubspecBytes = 10
	if _, err := archive.Read(bytes.NewReader(build(ok)), lim); err == nil || !strings.Contains(err.Error(), "pubspec.yaml is larger") {
		t.Errorf("oversized pubspec: %v", err)
	}
}

// A highly compressible archive must be refused by the unpacked-size limit
// long before it is fully decompressed.
func TestCompressionBombIsRefused(t *testing.T) {
	bomb := build(
		entry{Name: "pubspec.yaml", Body: pubspec},
		entry{Name: "zeros", Body: strings.Repeat("\x00", 20<<20)},
	)
	if len(bomb) > 100<<10 {
		t.Fatalf("test archive is %d bytes; expected it to compress far better", len(bomb))
	}
	lim := archive.DefaultLimits
	lim.MaxUnpackedBytes = 1 << 20

	src := &countingReader{r: bytes.NewReader(bomb)}
	_, err := archive.Read(src, lim)
	if err == nil || !strings.Contains(err.Error(), "unpacks to more than") {
		t.Fatalf("error = %v", err)
	}
	if src.n == int64(len(bomb)) {
		t.Error("the whole archive was read although the limit was exceeded by its header")
	}
}

func TestSourceFailureIsNotBlamedOnTheArchive(t *testing.T) {
	data := build(entry{Name: "pubspec.yaml", Body: pubspec}, entry{Name: "big", Body: strings.Repeat("x", 100_000)})
	boom := errors.New("disk on fire")
	_, err := archive.Read(io.MultiReader(bytes.NewReader(data[:40]), errReader{boom}), archive.DefaultLimits)
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want it to wrap the source error", err)
	}
	var inv *archive.InvalidError
	if errors.As(err, &inv) {
		t.Error("a source failure was reported as an invalid archive")
	}
}

func FuzzRead(f *testing.F) {
	f.Add(build(entry{Name: "pubspec.yaml", Body: pubspec}))
	f.Add(build(entry{Name: "../x", Body: "y"}))
	f.Add([]byte("\x1f\x8b\x08\x00"))
	lim := archive.Limits{MaxEntries: 100, MaxUnpackedBytes: 1 << 20, MaxPubspecBytes: 1 << 16, MaxTextBytes: 1 << 16}
	f.Fuzz(func(t *testing.T, data []byte) {
		c, err := archive.Read(bytes.NewReader(data), lim)
		if err != nil {
			var inv *archive.InvalidError
			if !errors.As(err, &inv) {
				t.Fatalf("in-memory input gave a non-InvalidError: %v", err)
			}
			return
		}
		if c.Entries > lim.MaxEntries || c.UnpackedBytes > lim.MaxUnpackedBytes ||
			int64(len(c.Pubspec)) > lim.MaxPubspecBytes || int64(len(c.Readme)) > lim.MaxTextBytes*3 {
			t.Fatalf("limits exceeded: %+v", c)
		}
	})
}

func gzipOf(data []byte) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.Write(data)
	gz.Close()
	return buf.Bytes()
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func TestExampleLicenseAndImports(t *testing.T) {
	pubspec := archivetest.Entry{Name: "pubspec.yaml", Body: archivetest.Pubspec("foo", "1.0.0")}
	read := func(t *testing.T, entries ...archivetest.Entry) *archive.Contents {
		t.Helper()
		c, err := archive.Read(bytes.NewReader(archivetest.Build(append(entries, pubspec)...)), archive.DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	t.Run("nothing to find", func(t *testing.T) {
		c := read(t, archivetest.Entry{Name: "lib/foo.dart", Body: "int one() => 1;\n"})
		if c.Example != "" || c.ExamplePath != "" || c.License != "" || len(c.Imports) != 0 {
			t.Fatalf("found something: %+v", c)
		}
	})

	t.Run("the best example wins whatever the order", func(t *testing.T) {
		for _, tc := range []struct {
			files []string
			want  string
		}{
			{[]string{"example/other.dart", "example/foo_example.dart", "example/lib/main.dart", "example/main.dart"}, "example/main.dart"},
			{[]string{"example/main.dart", "example/README.md"}, "example/README.md"},
			{[]string{"example/README.md", "example/example.md"}, "example/example.md"},
			{[]string{"example/zeta.dart", "example/foo_example.dart"}, "example/foo_example.dart"},
			{[]string{"example/zeta.dart", "example/lib/alpha.dart", "example/beta.dart"}, "example/beta.dart"},
			{[]string{"example/b_example.dart", "example/a_example.dart"}, "example/a_example.dart"},
			{[]string{"example/a_example.dart", "example/b_example.dart"}, "example/a_example.dart"},
			{[]string{"example/src/deep.dart", "example/pubspec.yaml", "example/notes.txt", "examples/main.dart", "lib/example/main.dart"}, ""},
		} {
			var entries []archivetest.Entry
			for _, f := range tc.files {
				entries = append(entries, archivetest.Entry{Name: f, Body: "// " + f})
			}
			c := read(t, entries...)
			want := ""
			if tc.want != "" {
				want = "// " + tc.want
			}
			if c.ExamplePath != tc.want || c.Example != want {
				t.Errorf("%v: got %q (%q), want %q", tc.files, c.ExamplePath, c.Example, tc.want)
			}
		}
	})

	t.Run("license", func(t *testing.T) {
		c := read(t,
			archivetest.Entry{Name: "COPYING", Body: "copying"},
			archivetest.Entry{Name: "LICENSE", Body: "the license"},
			archivetest.Entry{Name: "lib/LICENSE", Body: "nested"},
			archivetest.Entry{Name: "LICENSE.txt", Body: "text"})
		if c.License != "the license" {
			t.Fatalf("license: %q", c.License)
		}
	})

	t.Run("imports", func(t *testing.T) {
		c := read(t,
			archivetest.Entry{Name: "lib/foo.dart", Body: "// import 'dart:mirrors';\nimport 'dart:io';\nimport \"dart:convert\" show utf8;\n" +
				"  export 'dart:typed_data';\nimport 'package:path/path.dart';\nvar s = \"import 'dart:html';\";\n"},
			archivetest.Entry{Name: "lib/src/deep/web.dart", Body: "import 'dart:js_interop';\nimport 'dart:io';\n"},
			archivetest.Entry{Name: "bin/tool.dart", Body: "import 'dart:ffi';\n"},
			archivetest.Entry{Name: "test/foo_test.dart", Body: "import 'dart:isolate';\n"},
			archivetest.Entry{Name: "lib/notes.txt", Body: "import 'dart:ui';\n"})
		want := []string{"convert", "io", "js_interop", "typed_data"}
		if !slices.Equal(c.Imports, want) {
			t.Fatalf("imports: %v, want %v", c.Imports, want)
		}
	})

	t.Run("scanning stops at the limit", func(t *testing.T) {
		lim := archive.DefaultLimits
		lim.MaxScanBytes = 20
		data := archivetest.Build(pubspec,
			archivetest.Entry{Name: "lib/a.dart", Body: "import 'dart:io';\n// padding\n"},
			archivetest.Entry{Name: "lib/b.dart", Body: "import 'dart:html';\n"})
		c, err := archive.Read(bytes.NewReader(data), lim)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.Imports, []string{"io"}) {
			t.Fatalf("imports: %v", c.Imports)
		}
	})
}
