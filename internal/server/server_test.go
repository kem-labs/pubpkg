package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type pinger struct{ err error }

func (p pinger) Ping(context.Context) error { return p.err }

// syncBuffer is a log sink that is safe to read while the server writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newTestHandler(checks map[string]Checker) (http.Handler, *syncBuffer) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return NewHandler(Options{Logger: logger, Checks: checks}), logs
}

func do(t *testing.T, h http.Handler, method, path string, header http.Header) (*http.Response, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	res := rec.Result()

	var body map[string]any
	raw, _ := io.ReadAll(res.Body)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("%s %s: body is not JSON: %q", method, path, raw)
		}
	}
	return res, body
}

func TestHealthz(t *testing.T) {
	// Liveness must not depend on dependencies.
	h, _ := newTestHandler(map[string]Checker{"database": pinger{errors.New("down")}})
	res, body := do(t, h, "GET", "/healthz", nil)
	if res.StatusCode != http.StatusOK || body["status"] != "ok" {
		t.Errorf("status = %d, body = %v", res.StatusCode, body)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestReadyz(t *testing.T) {
	t.Run("all healthy", func(t *testing.T) {
		h, _ := newTestHandler(map[string]Checker{"database": pinger{}, "storage": pinger{}})
		res, body := do(t, h, "GET", "/readyz", nil)
		if res.StatusCode != http.StatusOK || body["status"] != "ok" {
			t.Errorf("status = %d, body = %v", res.StatusCode, body)
		}
		checks, _ := body["checks"].(map[string]any)
		if checks["database"] != "ok" || checks["storage"] != "ok" {
			t.Errorf("checks = %v", checks)
		}
	})

	t.Run("one failing", func(t *testing.T) {
		h, logs := newTestHandler(map[string]Checker{
			"database": pinger{errors.New("secret-dsn-detail")},
			"storage":  pinger{},
		})
		req := httptest.NewRequest("GET", "/readyz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", rec.Code)
		}
		raw := rec.Body.String()
		if strings.Contains(raw, "secret-dsn-detail") {
			t.Errorf("response leaks the failure detail: %s", raw)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatal(err)
		}
		checks, _ := body["checks"].(map[string]any)
		if body["status"] != "unavailable" || checks["database"] != "failed" || checks["storage"] != "ok" {
			t.Errorf("body = %v", body)
		}
		if !strings.Contains(logs.String(), "secret-dsn-detail") {
			t.Error("the failure detail was not logged")
		}
	})
}

func TestUnknownPathsReturnJSONErrors(t *testing.T) {
	h, _ := newTestHandler(nil)
	// Including paths a pub client or Melos would request: these must never
	// come back as HTML (unpub issue #81).
	for _, path := range []string{"/", "/nope", "/api/packages/foo", "/packages/foo.json", "/healthz/extra"} {
		res, body := do(t, h, "GET", path, nil)
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", path, res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("GET %s Content-Type = %q", path, ct)
		}
		e, _ := body["error"].(map[string]any)
		if e["code"] != "not_found" || e["message"] == "" {
			t.Errorf("GET %s body = %v", path, body)
		}
	}
}

func TestWrongMethod(t *testing.T) {
	h, _ := newTestHandler(nil)
	res, _ := do(t, h, "POST", "/healthz", nil)
	// Only GET is routed; anything else falls through to the JSON 404.
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("POST /healthz status = %d, want 404", res.StatusCode)
	}
}

func TestRequestID(t *testing.T) {
	h, logs := newTestHandler(nil)

	res, _ := do(t, h, "GET", "/nope", nil)
	generated := res.Header.Get(RequestIDHeader)
	if len(generated) != 24 {
		t.Errorf("generated request ID = %q, want 24 hex characters", generated)
	}
	if !strings.Contains(logs.String(), generated) {
		t.Error("the access log does not include the request ID")
	}

	res2, _ := do(t, h, "GET", "/nope", nil)
	if res2.Header.Get(RequestIDHeader) == generated {
		t.Error("two requests got the same ID")
	}

	res, _ = do(t, h, "GET", "/nope", http.Header{RequestIDHeader: {"trace-abc_123.x"}})
	if got := res.Header.Get(RequestIDHeader); got != "trace-abc_123.x" {
		t.Errorf("a well-formed caller ID was replaced with %q", got)
	}

	for _, bad := range []string{"has space", "new\nline", `quote"`, "<script>", strings.Repeat("a", 65)} {
		res, _ = do(t, h, "GET", "/nope", http.Header{RequestIDHeader: {bad}})
		if got := res.Header.Get(RequestIDHeader); got == bad || len(got) != 24 {
			t.Errorf("caller ID %q was not replaced (got %q)", bad, got)
		}
	}
}

func TestAccessLog(t *testing.T) {
	h, logs := newTestHandler(nil)
	do(t, h, "GET", "/nope?token=secret", nil)

	var entry map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if e["msg"] == "request" {
			entry = e
		}
	}
	if entry == nil {
		t.Fatalf("no access log entry in:\n%s", logs.String())
	}
	if entry["method"] != "GET" || entry["path"] != "/nope" || entry["status"] != float64(404) || entry["level"] != "INFO" {
		t.Errorf("entry = %v", entry)
	}
	if entry["bytes"] == float64(0) {
		t.Error("bytes not recorded")
	}
	if strings.Contains(logs.String(), "secret") {
		t.Error("the query string was logged")
	}
}

func TestProbesLogAtDebugLevel(t *testing.T) {
	h, logs := newTestHandler(nil)
	do(t, h, "GET", "/healthz", nil)
	if !strings.Contains(logs.String(), `"level":"DEBUG"`) || strings.Contains(logs.String(), `"level":"INFO"`) {
		t.Errorf("probe log level is wrong:\n%s", logs.String())
	}
}

func TestPanicBecomes500(t *testing.T) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	h := requestID(nil, accessLog(logger, recoverPanics(logger, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom-detail")
	}))))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "boom-detail") {
		t.Errorf("response leaks the panic value: %s", rec.Body.String())
	}
	id := rec.Header().Get(RequestIDHeader)
	if !strings.Contains(rec.Body.String(), id) {
		t.Errorf("response does not carry the request ID: %s", rec.Body.String())
	}
	if !strings.Contains(logs.String(), "boom-detail") || !strings.Contains(logs.String(), `"status":500`) {
		t.Errorf("panic not logged properly:\n%s", logs.String())
	}
}

func TestServeShutsDownGracefully(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String()

	started := make(chan struct{})
	release := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(started)
			<-release
		}
		io.WriteString(w, "done")
	})

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() {
		served <- Serve(ctx, ln, h, 10*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	slow := make(chan string, 1)
	go func() {
		res, err := http.Get(url + "/slow")
		if err != nil {
			slow <- "error: " + err.Error()
			return
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		slow <- string(body)
	}()

	<-started
	cancel() // ask the server to stop while the request is in flight

	select {
	case err := <-served:
		t.Fatalf("Serve returned (%v) before the in-flight request finished", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	if got := <-slow; got != "done" {
		t.Errorf("in-flight request got %q, want it to complete", got)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the request finished")
	}

	if _, err := http.Get(url + "/"); err == nil {
		t.Error("the server still accepts connections after shutdown")
	}
}

func TestServeGivesUpAfterTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	})

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() {
		served <- Serve(ctx, ln, h, 100*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	go http.Get("http://" + ln.Addr().String() + "/")

	<-started
	cancel()
	select {
	case err := <-served:
		if err == nil {
			t.Error("Serve reported a clean shutdown although a request was cut off")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not give up after the shutdown timeout")
	}
}

type observed struct {
	mu       sync.Mutex
	requests []string
	inFlight float64
	limited  int
}

func (o *observed) Request(method, route string, code int, _ time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.requests = append(o.requests, fmt.Sprintf("%s|%s|%d", method, route, code))
}

func (o *observed) InFlight(d float64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.inFlight += d
}

func (o *observed) RateLimited() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.limited++
}

func TestObserverSeesRoutesNotPaths(t *testing.T) {
	obs := &observed{}
	h := NewHandler(Options{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Observer: obs,
		Register: func(mux *http.ServeMux) {
			mux.HandleFunc("GET /api/packages/{package}", func(w http.ResponseWriter, r *http.Request) {
				if obs.inFlight != 1 {
					t.Errorf("in flight during a request = %v", obs.inFlight)
				}
				w.WriteHeader(http.StatusTeapot)
			})
		},
		// A path prefix is removed before routing, as under a reverse proxy.
		Rewrite: func(next http.Handler) http.Handler { return http.StripPrefix("/pub", next) },
	})
	for _, path := range []string{"/pub/api/packages/foo", "/pub/api/packages/bar", "/pub/healthz", "/pub/nothing/here"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	want := []string{
		"GET|GET /api/packages/{package}|418", "GET|GET /api/packages/{package}|418",
		"GET|GET /healthz|200", "GET|/|404",
	}
	if !slices.Equal(obs.requests, want) {
		t.Errorf("observed %q, want %q", obs.requests, want)
	}
	if obs.inFlight != 0 {
		t.Errorf("in flight afterwards = %v", obs.inFlight)
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	obs := &observed{}
	h := NewHandler(Options{
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Observer:  obs,
		RateLimit: &RateLimit{PerMinute: 60, Burst: 3, Now: func() time.Time { return now }},
		// The client is whoever the proxy says it is.
		ClientAddr: func(r *http.Request) string { return r.Header.Get("X-Client") },
	})
	get := func(client, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Client", client)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := range 3 {
		if rec := get("10.0.0.1", "/nothing"); rec.Code != http.StatusNotFound {
			t.Fatalf("request %d within the burst: %d", i+1, rec.Code)
		}
	}
	rec := get("10.0.0.1", "/nothing")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("over the burst: %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	var body struct {
		Error struct{ Code, Message string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Code != "rate_limited" || body.Error.Message == "" {
		t.Errorf("body = %s", rec.Body)
	}
	if rec.Header().Get(RequestIDHeader) == "" {
		t.Error("a refused request has no request ID")
	}
	// Another client is not affected, and probes are never refused.
	if rec := get("10.0.0.2", "/nothing"); rec.Code != http.StatusNotFound {
		t.Errorf("another client: %d", rec.Code)
	}
	if rec := get("10.0.0.1", "/healthz"); rec.Code != http.StatusOK {
		t.Errorf("a probe from a limited client: %d", rec.Code)
	}
	// One token comes back per second.
	now = now.Add(time.Second)
	if rec := get("10.0.0.1", "/nothing"); rec.Code != http.StatusNotFound {
		t.Errorf("after waiting: %d", rec.Code)
	}
	if rec := get("10.0.0.1", "/nothing"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("straight after that: %d", rec.Code)
	}
	if obs.limited != 2 {
		t.Errorf("%d refusals observed, want 2", obs.limited)
	}
	if last := obs.requests[len(obs.requests)-1]; last != "GET|(none)|429" {
		t.Errorf("a refusal was observed as %q", last)
	}
}

func TestRateLimitForgetsIdleClients(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := &RateLimit{PerMinute: 60, Now: func() time.Time { return now }}
	for i := range 500 {
		l.allow(fmt.Sprintf("10.0.%d.%d", i/250, i%250))
	}
	now = now.Add(10 * time.Minute)
	l.allow("10.9.9.9")
	if n := len(l.buckets); n != 1 {
		t.Errorf("%d buckets kept after their clients went idle, want 1", n)
	}
	// The default burst is at least ten.
	for i := range 10 {
		if ok, _ := l.allow("10.9.9.8"); !ok {
			t.Fatalf("request %d refused within the default burst", i+1)
		}
	}
	if ok, wait := l.allow("10.9.9.8"); ok || wait <= 0 || wait > time.Second {
		t.Errorf("over the default burst: ok %v, wait %v", ok, wait)
	}
}

func TestRemoteAddrUsesClientAddr(t *testing.T) {
	var seen string
	h := NewHandler(Options{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		ClientAddr: func(*http.Request) string { return "203.0.113.9" },
		Register: func(mux *http.ServeMux) {
			mux.HandleFunc("GET /who", func(_ http.ResponseWriter, r *http.Request) { seen = RemoteAddr(r.Context()) })
		},
	})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/who", nil))
	if seen != "203.0.113.9" {
		t.Errorf("RemoteAddr = %q", seen)
	}
}
