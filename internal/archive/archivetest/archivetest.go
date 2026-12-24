// Package archivetest builds package archives for tests.
package archivetest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
)

// Entry is one tar entry. Typeflag defaults to a regular file.
type Entry struct {
	Name     string
	Body     string
	Typeflag byte
	Linkname string
}

// Build returns a gzipped tar archive with the given entries, in order.
func Build(entries ...Entry) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.Name, Mode: 0o644, Typeflag: e.Typeflag, Linkname: e.Linkname}
		if hdr.Typeflag == 0 {
			hdr.Typeflag = tar.TypeReg
		}
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.Body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			panic(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.Body)); err != nil {
				panic(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		panic(err)
	}
	if err := gz.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// Package returns an archive of a minimal, valid package.
func Package(name, version string) []byte {
	return Build(
		Entry{Name: "pubspec.yaml", Body: Pubspec(name, version)},
		Entry{Name: "README.md", Body: "# " + name + "\n"},
		Entry{Name: "CHANGELOG.md", Body: "## " + version + "\n\n- Release.\n"},
		Entry{Name: "LICENSE", Body: "Test license.\n"},
		Entry{Name: "lib/" + name + ".dart", Body: "int answer() => 42;\n"},
	)
}

// Pubspec returns a minimal pubspec.yaml.
func Pubspec(name, version string) string {
	return fmt.Sprintf("name: %s\nversion: %s\ndescription: Test package %s.\nenvironment:\n  sdk: ^3.0.0\n", name, version, name)
}
