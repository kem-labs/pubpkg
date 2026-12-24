package baseurl

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func req(remote, host string, headers map[string]string) *http.Request {
	r := httptest.NewRequest("GET", "/api/packages/foo", nil)
	r.RemoteAddr = remote
	r.Host = host
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

func mustNew(t *testing.T, publicURL string, proxies ...string) *Resolver {
	t.Helper()
	r, err := New(publicURL, proxies)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFixedPublicURLAlwaysWins(t *testing.T) {
	r := mustNew(t, "https://pub.example.com/prefix/pub", "10.0.0.0/8")
	got := r.Base(req("10.1.2.3:5555", "internal:4000", map[string]string{
		"X-Forwarded-Host":  "evil.example.net",
		"X-Forwarded-Proto": "http",
	}))
	if got != "https://pub.example.com/prefix/pub" {
		t.Errorf("Base = %q", got)
	}
}

func TestDerivedFromRequest(t *testing.T) {
	r := mustNew(t, "")
	if got := r.Base(req("203.0.113.9:1234", "pub.example.com:4000", nil)); got != "http://pub.example.com:4000" {
		t.Errorf("Base = %q", got)
	}

	tlsReq := req("203.0.113.9:1234", "pub.example.com", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	if got := r.Base(tlsReq); got != "https://pub.example.com" {
		t.Errorf("Base over TLS = %q", got)
	}

	if got := r.Base(req("[2001:db8::1]:1234", "[::1]:4000", nil)); got != "http://[::1]:4000" {
		t.Errorf("Base with an IPv6 host = %q", got)
	}
}

func TestForwardedHeaders(t *testing.T) {
	const proxy = "10.1.2.3:5555"
	r := mustNew(t, "", "10.0.0.0/8", "192.168.1.10", "::1")

	cases := []struct {
		name    string
		remote  string
		headers map[string]string
		want    string
	}{
		{"x-forwarded", proxy,
			map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "pub.example.com"},
			"https://pub.example.com"},
		{"with prefix", proxy,
			map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "example.com", "X-Forwarded-Prefix": "/unpub/"},
			"https://example.com/unpub"},
		{"nested prefix", proxy,
			map[string]string{"X-Forwarded-Host": "example.com", "X-Forwarded-Prefix": "/a/b-c/d_e"},
			"http://example.com/a/b-c/d_e"},
		{"several hops: the first is the client-facing one", proxy,
			map[string]string{"X-Forwarded-Proto": "https, http", "X-Forwarded-Host": "pub.example.com, inner.local"},
			"https://pub.example.com"},
		{"non-default port", proxy,
			map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "pub.example.com", "X-Forwarded-Port": "8443"},
			"https://pub.example.com:8443"},
		{"default port is not appended", proxy,
			map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "pub.example.com", "X-Forwarded-Port": "443"},
			"https://pub.example.com"},
		{"port already in host", proxy,
			map[string]string{"X-Forwarded-Host": "pub.example.com:9000", "X-Forwarded-Port": "8443"},
			"http://pub.example.com:9000"},
		{"standard Forwarded header", proxy,
			map[string]string{"Forwarded": `for=192.0.2.60; proto=https; host="pub.example.com"`},
			"https://pub.example.com"},
		{"Forwarded wins over X-Forwarded", proxy,
			map[string]string{"Forwarded": "proto=https;host=a.example.com", "X-Forwarded-Host": "b.example.com"},
			"https://a.example.com"},
		{"only proto forwarded keeps the Host header", proxy,
			map[string]string{"X-Forwarded-Proto": "https"},
			"https://internal:4000"},
		{"single trusted address", "192.168.1.10:1",
			map[string]string{"X-Forwarded-Host": "pub.example.com"},
			"http://pub.example.com"},
		{"IPv6 loopback proxy", "[::1]:1",
			map[string]string{"X-Forwarded-Host": "pub.example.com"},
			"http://pub.example.com"},
		{"IPv4-mapped address of a trusted proxy", "[::ffff:10.1.2.3]:1",
			map[string]string{"X-Forwarded-Host": "pub.example.com"},
			"http://pub.example.com"},

		// Not from a trusted proxy: everything is ignored.
		{"untrusted sender", "203.0.113.9:1234",
			map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "evil.example.net", "X-Forwarded-Prefix": "/x"},
			"http://internal:4000"},
		{"neighbour of the single trusted address", "192.168.1.11:1",
			map[string]string{"X-Forwarded-Host": "evil.example.net"},
			"http://internal:4000"},

		// From a trusted proxy but malformed: each bad value is ignored.
		{"bad proto", proxy,
			map[string]string{"X-Forwarded-Proto": "javascript", "X-Forwarded-Host": "pub.example.com"},
			"http://pub.example.com"},
		{"host with a path", proxy,
			map[string]string{"X-Forwarded-Host": "pub.example.com/evil"},
			"http://internal:4000"},
		{"host with user info", proxy,
			map[string]string{"X-Forwarded-Host": "user@pub.example.com"},
			"http://internal:4000"},
		{"host with whitespace", proxy,
			map[string]string{"X-Forwarded-Host": "pub.example.com evil"},
			"http://internal:4000"},
		{"prefix without a leading slash", proxy,
			map[string]string{"X-Forwarded-Host": "example.com", "X-Forwarded-Prefix": "unpub"},
			"http://example.com"},
		{"prefix with parent segment", proxy,
			map[string]string{"X-Forwarded-Host": "example.com", "X-Forwarded-Prefix": "/a/../b"},
			"http://example.com"},
		{"prefix with a query", proxy,
			map[string]string{"X-Forwarded-Host": "example.com", "X-Forwarded-Prefix": "/a?b=c"},
			"http://example.com"},
		{"prefix that is another host", proxy,
			map[string]string{"X-Forwarded-Host": "example.com", "X-Forwarded-Prefix": "//evil.example.net"},
			"http://example.com"},
		{"bad port", proxy,
			map[string]string{"X-Forwarded-Host": "example.com", "X-Forwarded-Port": "80@evil"},
			"http://example.com"},
	}
	for _, c := range cases {
		if got := r.Base(req(c.remote, "internal:4000", c.headers)); got != c.want {
			t.Errorf("%s: Base = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestMalformedHostHeaderFallsBack(t *testing.T) {
	r := mustNew(t, "")
	for _, host := range []string{"", "a b", "evil.com/path", `x"y`, "<script>"} {
		if got := r.Base(req("203.0.113.9:1", host, nil)); got != "http://localhost" {
			t.Errorf("Host %q: Base = %q, want the fallback", host, got)
		}
	}
}

func TestNewRejectsBadInput(t *testing.T) {
	if _, err := New("", []string{"not-an-ip"}); err == nil {
		t.Error("a bad proxy entry was accepted")
	}
	if _, err := New("pub.example.com", nil); err == nil {
		t.Error("a public URL without a scheme was accepted")
	}
}

func TestStripPrefix(t *testing.T) {
	r := mustNew(t, "https://example.com/prefix/pub/")
	var gotPath, gotRaw string
	h := r.StripPrefix(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		gotPath, gotRaw = req.URL.Path, req.URL.EscapedPath()
	}))

	cases := map[string]string{
		// With the prefix: stripped.
		"/prefix/pub/api/packages/foo": "/api/packages/foo",
		"/prefix/pub/":                 "/",
		"/prefix/pub":                  "/",
		// Without it (the proxy already stripped it): unchanged.
		"/api/packages/foo": "/api/packages/foo",
		"/":                 "/",
		// Only a whole-segment match counts.
		"/prefix/public/x": "/prefix/public/x",
		"/prefix":          "/prefix",
	}
	for in, want := range cases {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", in, nil))
		if gotPath != want {
			t.Errorf("%s: handler saw %q, want %q", in, gotPath, want)
		}
	}

	// An escaped "+" in a version must survive the rewrite.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/prefix/pub/packages/foo/versions/1.0.0%2B1.tar.gz", nil))
	if gotPath != "/packages/foo/versions/1.0.0+1.tar.gz" || gotRaw != "/packages/foo/versions/1.0.0%2B1.tar.gz" {
		t.Errorf("escaped path: Path = %q, EscapedPath = %q", gotPath, gotRaw)
	}

	// The original request must not be modified.
	orig := httptest.NewRequest("GET", "/prefix/pub/x", nil)
	h.ServeHTTP(httptest.NewRecorder(), orig)
	if orig.URL.Path != "/prefix/pub/x" {
		t.Error("StripPrefix modified the caller's request")
	}

	// No prefix configured: the handler is returned as is.
	none := mustNew(t, "https://example.com")
	none.StripPrefix(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { gotPath = req.URL.Path })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/a/b", nil))
	if gotPath != "/a/b" {
		t.Errorf("no prefix: handler saw %q", gotPath)
	}
}

func TestClientIP(t *testing.T) {
	r, err := New("", []string{"10.0.0.0/8", "192.168.1.1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, remote string
		forwarded    []string
		want         string
	}{
		{"direct", "203.0.113.5:4000", nil, "203.0.113.5"},
		{"direct, with a header the client made up", "203.0.113.5:4000", []string{"1.2.3.4"}, "203.0.113.5"},
		{"one proxy", "10.0.0.2:4000", []string{"203.0.113.5"}, "203.0.113.5"},
		{"the client's own entries are ignored", "10.0.0.2:4000", []string{"1.2.3.4, 203.0.113.5"}, "203.0.113.5"},
		{"two proxies", "192.168.1.1:4000", []string{"203.0.113.5, 10.0.0.2"}, "203.0.113.5"},
		{"two header lines", "10.0.0.2:4000", []string{"1.2.3.4", "203.0.113.5 , 10.0.0.9"}, "203.0.113.5"},
		{"proxy without the header", "10.0.0.2:4000", nil, "10.0.0.2"},
		{"only proxies", "10.0.0.2:4000", []string{"10.0.0.7, 10.0.0.8"}, "10.0.0.7"},
		{"garbage", "10.0.0.2:4000", []string{"203.0.113.5, unknown"}, "10.0.0.2"},
		{"IPv6", "[2001:db8::1]:4000", nil, "2001:db8::1"},
		{"IPv4 in IPv6", "[::ffff:10.0.0.2]:4000", []string{"::ffff:203.0.113.5"}, "203.0.113.5"},
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = c.remote
		for _, f := range c.forwarded {
			req.Header.Add("X-Forwarded-For", f)
		}
		if got := r.ClientIP(req); got != c.want {
			t.Errorf("%s: ClientIP = %q, want %q", c.name, got, c.want)
		}
	}
}
