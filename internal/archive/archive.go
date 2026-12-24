// Package archive reads an uploaded package archive (a gzipped tar file) and
// extracts the files the registry needs, without writing anything to disk.
package archive

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Limits bounds the work done on one archive, so that a small upload cannot
// expand into something that exhausts the server.
type Limits struct {
	// MaxEntries is the largest number of tar entries.
	MaxEntries int
	// MaxUnpackedBytes is the largest total size of the files once unpacked.
	MaxUnpackedBytes int64
	// MaxPubspecBytes is the largest pubspec.yaml.
	MaxPubspecBytes int64
	// MaxTextBytes is how much of the README and the changelog is kept; a
	// longer file is cut off.
	MaxTextBytes int64
	// MaxScanBytes is how much Dart source in lib/ is searched for imports,
	// in total.
	MaxScanBytes int64
}

// DefaultLimits are generous for real packages: pub.dev caps the compressed
// archive at 100 MiB.
var DefaultLimits = Limits{
	MaxEntries:       50_000,
	MaxUnpackedBytes: 1 << 30,
	MaxPubspecBytes:  1 << 20,
	MaxTextBytes:     512 << 10,
	MaxScanBytes:     64 << 20,
}

// Contents is what was found in an archive.
type Contents struct {
	// Pubspec is the raw pubspec.yaml.
	Pubspec   []byte
	Readme    string
	Changelog string
	// Example is the file that best shows how the package is used, and
	// ExamplePath is where it was found. Both are empty if there is none.
	Example     string
	ExamplePath string
	// License is the text of the license file.
	License string
	// Imports are the dart: libraries that files under lib/ import or
	// export, such as "io" and "html", sorted.
	Imports []string
	// Entries and UnpackedBytes describe the archive as a whole.
	Entries       int
	UnpackedBytes int64
}

// InvalidError reports that the archive itself is unacceptable. Its message
// is worded for the person publishing the package. Any other error from Read
// is a failure to read the input.
type InvalidError struct{ msg string }

func (e *InvalidError) Error() string { return e.msg }

func invalid(format string, args ...any) error {
	return &InvalidError{msg: fmt.Sprintf(format, args...)}
}

// Files recognised as the README and the changelog, best match first. Names
// are compared without regard to case, and only at the root of the archive.
var (
	readmeNames    = []string{"readme.md", "readme.markdown", "readme.mdown", "readme", "readme.txt"}
	changelogNames = []string{"changelog.md", "changelog.markdown", "changelog.mdown", "changelog", "changelog.txt"}
	licenseNames   = []string{"license", "license.md", "license.txt", "copying", "copying.md", "copying.txt", "unlicense"}
)

// Files shown as the example, best match first. They are looked for under
// example/, without regard to case.
var exampleNames = []string{
	"example/example.md", "example/readme.md",
	"example/main.dart", "example/lib/main.dart", "example/bin/main.dart",
	"example/example.dart", "example/lib/example.dart",
}

// exampleRank returns how good a file is as the example; smaller is better,
// and noExample means it is not one. After the usual names comes any
// *_example.dart, then any other Dart file directly in example/ or
// example/lib/.
const noExample = 1 << 20

func exampleRank(lower string) int {
	if r := rank(exampleNames, lower); r < len(exampleNames) {
		return r
	}
	dir, file := path.Split(lower)
	if (dir != "example/" && dir != "example/lib/") || !strings.HasSuffix(file, ".dart") {
		return noExample
	}
	if strings.HasSuffix(file, "_example.dart") {
		return len(exampleNames)
	}
	return len(exampleNames) + 1
}

// A directive that brings in a dart: library. Dart allows only comments and
// other directives before them, so a line that starts with the keyword is
// one.
var dartImport = regexp.MustCompile(`(?m)^\s*(?:import|export)\s+['"]dart:([a-z_]+)['"]`)

// Read scans the archive in r.
func Read(r io.Reader, lim Limits) (*Contents, error) {
	src := &trackingReader{r: r}
	c, err := read(src, lim)
	if err == nil {
		return c, nil
	}
	if src.err != nil && src.err != io.EOF {
		// The input could not be read; that is not the uploader's fault.
		return nil, fmt.Errorf("reading archive: %w", src.err)
	}
	var inv *InvalidError
	if errors.As(err, &inv) {
		return nil, err
	}
	return nil, invalid("the archive is not a valid gzipped tar file (%v)", err)
}

func read(src io.Reader, lim Limits) (*Contents, error) {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return nil, invalid("the archive is not gzip-compressed")
	}
	defer gz.Close()

	var (
		c             = &Contents{}
		tr            = tar.NewReader(gz)
		readmeRank    = len(readmeNames)
		changelogRank = len(changelogNames)
		licenseRank   = len(licenseNames)
		bestExample   = noExample
		imports       = map[string]bool{}
		scanned       int64
		seenPubspec   bool
	)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}

		c.Entries++
		if c.Entries > lim.MaxEntries {
			return nil, invalid("the archive has more than %d entries", lim.MaxEntries)
		}

		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader:
			continue
		case tar.TypeReg, tar.TypeDir:
		case tar.TypeSymlink, tar.TypeLink:
			return nil, invalid("the archive contains a link (%q); links are not allowed", hdr.Name)
		default:
			return nil, invalid("the archive contains %q, which is neither a file nor a directory", hdr.Name)
		}

		name, err := cleanName(hdr.Name)
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}

		if hdr.Size < 0 {
			return nil, invalid("the archive entry %q has a negative size", hdr.Name)
		}
		c.UnpackedBytes += hdr.Size
		if c.UnpackedBytes > lim.MaxUnpackedBytes || c.UnpackedBytes < 0 {
			return nil, invalid("the archive unpacks to more than %d bytes", lim.MaxUnpackedBytes)
		}

		lower := strings.ToLower(name)
		switch {
		case name == "pubspec.yaml":
			if seenPubspec {
				return nil, invalid("the archive contains pubspec.yaml more than once")
			}
			seenPubspec = true
			if hdr.Size > lim.MaxPubspecBytes {
				return nil, invalid("pubspec.yaml is larger than %d bytes", lim.MaxPubspecBytes)
			}
			if c.Pubspec, err = io.ReadAll(tr); err != nil {
				return nil, err
			}

		case rank(readmeNames, lower) < readmeRank:
			readmeRank = rank(readmeNames, lower)
			if c.Readme, err = readText(tr, lim.MaxTextBytes); err != nil {
				return nil, err
			}

		case rank(changelogNames, lower) < changelogRank:
			changelogRank = rank(changelogNames, lower)
			if c.Changelog, err = readText(tr, lim.MaxTextBytes); err != nil {
				return nil, err
			}

		case rank(licenseNames, lower) < licenseRank:
			licenseRank = rank(licenseNames, lower)
			if c.License, err = readText(tr, lim.MaxTextBytes); err != nil {
				return nil, err
			}

		// Of two files that are equally good, the one that sorts first is
		// kept, so that the order of the archive does not matter.
		case exampleRank(lower) < bestExample ||
			(exampleRank(lower) == bestExample && bestExample < noExample && name < c.ExamplePath):
			bestExample = exampleRank(lower)
			c.ExamplePath = name
			if c.Example, err = readText(tr, lim.MaxTextBytes); err != nil {
				return nil, err
			}

		case strings.HasPrefix(name, "lib/") && strings.HasSuffix(name, ".dart") && scanned < lim.MaxScanBytes:
			// Directives come first in a file, so the start is enough.
			source, err := io.ReadAll(io.LimitReader(tr, min(256<<10, lim.MaxScanBytes-scanned)))
			if err != nil {
				return nil, err
			}
			scanned += int64(len(source))
			for _, m := range dartImport.FindAllSubmatch(source, -1) {
				imports[string(m[1])] = true
			}
		}
	}
	for lib := range imports {
		c.Imports = append(c.Imports, lib)
	}
	slices.Sort(c.Imports)

	if !seenPubspec {
		return nil, invalid("the archive has no pubspec.yaml at its root")
	}
	return c, nil
}

// rank returns the position of name in names, or len(names) if absent.
func rank(names []string, name string) int {
	for i, n := range names {
		if n == name {
			return i
		}
	}
	return len(names)
}

// cleanName normalises an entry name and rejects any that could refer to
// something outside the package directory when the archive is unpacked.
func cleanName(raw string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\x00\\") {
		return "", invalid("the archive contains an entry with an unusable name (%q)", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", invalid("the archive contains an absolute path (%q)", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", invalid("the archive contains a path that leaves the package directory (%q)", raw)
		}
	}
	return path.Clean(raw), nil
}

// readText reads up to max bytes as text, replacing invalid UTF-8.
func readText(r io.Reader, max int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, max))
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(data), "\uFFFD"), nil
}

// trackingReader remembers the first error of the underlying reader, so that
// a failing source can be told apart from corrupt data.
type trackingReader struct {
	r   io.Reader
	err error
}

func (t *trackingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && t.err == nil {
		t.err = err
	}
	return n, err
}
