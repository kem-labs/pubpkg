package s3

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"

	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/blob/blobtest"
)

// fake starts an in-memory S3 service with one bucket.
func fake(t *testing.T) *httptest.Server {
	t.Helper()
	backend := s3mem.New()
	if err := backend.CreateBucket("packages"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gofakes3.New(backend).Server())
	t.Cleanup(srv.Close)
	return srv
}

func open(t *testing.T, o Options) *Store {
	t.Helper()
	if o.Bucket == "" {
		o.Bucket = "packages"
	}
	o.AccessKeyID, o.SecretAccessKey, o.PathStyle = "test-key", "test-secret", true
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestContract(t *testing.T) {
	blobtest.Run(t, func(t *testing.T) blob.Store {
		return open(t, Options{Endpoint: fake(t).URL})
	})
}

func TestContractWithPrefix(t *testing.T) {
	blobtest.Run(t, func(t *testing.T) blob.Store {
		return open(t, Options{Endpoint: fake(t).URL, Prefix: "/teams/mobile/"})
	})
}

// The same contract on a real service, when one is given:
//
//	PUBPKG_TEST_S3_ENDPOINT=http://127.0.0.1:9000 PUBPKG_TEST_S3_BUCKET=pubpkg-test \
//	PUBPKG_TEST_S3_ACCESS_KEY_ID=... PUBPKG_TEST_S3_SECRET_ACCESS_KEY=... go test ./internal/store/blob/s3
func TestContractReal(t *testing.T) {
	endpoint := os.Getenv("PUBPKG_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("PUBPKG_TEST_S3_ENDPOINT is not set")
	}
	n := 0
	blobtest.Run(t, func(t *testing.T) blob.Store {
		n++
		s, err := New(Options{
			Endpoint: endpoint, Bucket: os.Getenv("PUBPKG_TEST_S3_BUCKET"), Region: os.Getenv("PUBPKG_TEST_S3_REGION"),
			AccessKeyID: os.Getenv("PUBPKG_TEST_S3_ACCESS_KEY_ID"), SecretAccessKey: os.Getenv("PUBPKG_TEST_S3_SECRET_ACCESS_KEY"),
			PathStyle: true, Prefix: "contract-" + time.Now().UTC().Format("20060102T150405.000000000") + "-" + string(rune('a'+n%26)),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			var keys []string
			s.List(t.Context(), func(i blob.Info) error { keys = append(keys, i.Key); return nil })
			for _, k := range keys {
				s.Delete(t.Context(), k)
			}
		})
		if err := s.Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
		// A signed URL works without credentials, and only for its object.
		if _, err := s.Put(t.Context(), "signed/a.tar.gz", strings.NewReader("contents")); err != nil {
			t.Fatal(err)
		}
		u, err := s.SignedURL(t.Context(), "signed/a.tar.gz", time.Minute, "a.tar.gz")
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "contents" {
			t.Errorf("signed URL: %d %q", resp.StatusCode, body)
		}
		resp, err = http.Get(strings.Replace(u, "a.tar.gz", "b.tar.gz", 1))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				t.Error("a signed URL was accepted for another object")
			}
		}
		s.Delete(t.Context(), "signed/a.tar.gz")
		return s
	})
}

func TestPing(t *testing.T) {
	srv := fake(t)
	if err := open(t, Options{Endpoint: srv.URL}).Ping(t.Context()); err != nil {
		t.Errorf("Ping: %v", err)
	}
	if err := open(t, Options{Endpoint: srv.URL, Bucket: "missing"}).Ping(t.Context()); err == nil {
		t.Error("Ping succeeded for a bucket that does not exist")
	}
}

func TestSignedURL(t *testing.T) {
	srv := fake(t)
	s := open(t, Options{Endpoint: srv.URL, Prefix: "pub"})
	if _, err := s.Put(t.Context(), "archives/foo/1.0.0.tar.gz", strings.NewReader("archive bytes")); err != nil {
		t.Fatal(err)
	}
	raw, err := s.SignedURL(t.Context(), "archives/foo/1.0.0.tar.gz", 10*time.Minute, "foo-1.0.0.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Path != "/packages/pub/archives/foo/1.0.0.tar.gz" || q.Get("X-Amz-Expires") != "600" || q.Get("X-Amz-Signature") == "" {
		t.Errorf("signed URL = %s", raw)
	}
	if got := q.Get("response-content-disposition"); got != `attachment; filename="foo-1.0.0.tar.gz"` {
		t.Errorf("content disposition = %q", got)
	}
	if strings.Contains(raw, "test-secret") {
		t.Error("the signed URL contains the secret key")
	}
	// The URL needs no credentials of its own.
	resp, err := http.Get(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "archive bytes" {
		t.Errorf("GET signed URL: %d %q", resp.StatusCode, body)
	}

	if _, err := s.SignedURL(t.Context(), "../escape", time.Minute, ""); err == nil {
		t.Error("a signed URL was made for an invalid key")
	}
}

// Signed URLs point at the public endpoint when the server reaches the store
// at another address, as with MinIO next to it in a compose file.
func TestSignedURLPublicEndpoint(t *testing.T) {
	srv := fake(t)
	s := open(t, Options{Endpoint: srv.URL, PublicEndpoint: "https://files.example.com"})
	raw, err := s.SignedURL(t.Context(), "archives/a.tar.gz", time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(raw, "https://files.example.com/packages/archives/a.tar.gz?") {
		t.Errorf("signed URL = %s", raw)
	}
}

func TestList(t *testing.T) {
	s := open(t, Options{Endpoint: fake(t).URL, Prefix: "pub"})
	for _, k := range []string{"b/2", "a/1", "c"} {
		if _, err := s.Put(t.Context(), k, strings.NewReader(k)); err != nil {
			t.Fatal(err)
		}
	}
	var keys []string
	err := s.List(t.Context(), func(i blob.Info) error {
		keys = append(keys, i.Key)
		if i.Size != int64(len(i.Key)) {
			t.Errorf("%s: size %d", i.Key, i.Size)
		}
		return nil
	})
	if err != nil || strings.Join(keys, " ") != "a/1 b/2 c" {
		t.Errorf("List = %v, %v", keys, err)
	}
}

func TestOptions(t *testing.T) {
	for name, o := range map[string]Options{
		"no bucket":          {Endpoint: "http://127.0.0.1:9000"},
		"endpoint with path": {Endpoint: "http://127.0.0.1:9000/bucket", Bucket: "b"},
		"ftp endpoint":       {Endpoint: "ftp://127.0.0.1", Bucket: "b"},
		"bad prefix":         {Bucket: "b", Prefix: "a b"},
		"bad public":         {Bucket: "b", PublicEndpoint: "https://x/y"},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
	for name, o := range map[string]Options{
		"aws":       {Bucket: "b"},
		"bare host": {Endpoint: "minio.internal:9000", Bucket: "b"},
	} {
		if _, err := New(o); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
