package pub_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

// fakeSigner stands in for blob storage that hands out signed URLs.
type fakeSigner struct {
	fail  bool
	calls []string
}

func (f *fakeSigner) SignedURL(_ context.Context, key string, ttl time.Duration, filename string) (string, error) {
	if f.fail {
		return "", errors.New("the storage service will not sign")
	}
	f.calls = append(f.calls, key+" "+ttl.String()+" "+filename)
	return "https://files.example.com/" + key + "?X-Amz-Signature=abc&name=" + url.QueryEscape(filename), nil
}

func TestSignedDownloads(t *testing.T) {
	signer := &fakeSigner{}
	e := newEnv(t, options{signer: signer})
	archive := e.mustPublish("foo", "1.0.0")
	v, err := e.meta.GetVersion(t.Context(), "foo", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	const path = "/packages/foo/versions/1.0.0.tar.gz"

	// The client is still checked before it is sent anywhere.
	if res := e.get(path, ""); res.status != 401 {
		t.Fatalf("without a token: %d", res.status)
	}
	if len(signer.calls) != 0 {
		t.Fatal("a URL was signed for a client that may not read the package")
	}

	res := e.get(path, e.read)
	if res.status != 302 {
		t.Fatalf("download: %d %s", res.status, res.raw)
	}
	loc := res.header.Get("Location")
	if !strings.HasPrefix(loc, "https://files.example.com/"+v.ArchiveKey+"?") || !strings.Contains(loc, "name=foo-1.0.0.tar.gz") {
		t.Errorf("Location = %q", loc)
	}
	if got := res.header.Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("Cache-Control = %q: the signed URL must not be stored", got)
	}
	if len(signer.calls) != 1 || signer.calls[0] != v.ArchiveKey+" 5m0s foo-1.0.0.tar.gz" {
		t.Errorf("signed %q", signer.calls)
	}

	// A client whose copy is current is told so without a redirect.
	res = e.do("GET", path, e.read, nil, map[string]string{"If-None-Match": `"` + v.ArchiveSHA256 + `"`})
	if res.status != 304 || res.header.Get("Location") != "" {
		t.Errorf("conditional download: %d, Location %q", res.status, res.header.Get("Location"))
	}
	// HEAD is answered here: it asks about the archive, not for it.
	if res := e.do("HEAD", path, e.read, nil, nil); res.status != 200 || res.header.Get("Content-Length") == "" {
		t.Errorf("HEAD: %d", res.status)
	}
	// A version that does not exist is still a 404.
	if res := e.get("/packages/foo/versions/9.9.9.tar.gz", e.read); res.status != 404 {
		t.Errorf("unknown version: %d", res.status)
	}

	// When storage will not sign, the archive is served from here.
	signer.fail = true
	res = e.get(path, e.read)
	if res.status != 200 || string(res.raw) != string(archive) {
		t.Errorf("download when signing fails: %d, %d bytes", res.status, len(res.raw))
	}
}
