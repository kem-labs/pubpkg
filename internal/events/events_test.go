package events

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/policy"
)

type received struct {
	header http.Header
	body   []byte
}

// receiver records deliveries and answers with the statuses given, then 200.
type receiver struct {
	mu       sync.Mutex
	got      []received
	statuses []int
	srv      *httptest.Server
}

func newReceiver(t *testing.T, statuses ...int) *receiver {
	r := &receiver{statuses: statuses}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got = append(r.got, received{header: req.Header.Clone(), body: body})
		status := http.StatusOK
		if len(r.statuses) > 0 {
			status, r.statuses = r.statuses[0], r.statuses[1:]
		}
		r.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) all() []received {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]received(nil), r.got...)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func start(hooks ...Hook) *Dispatcher {
	d := &Dispatcher{Hooks: hooks, Logger: quiet(), Backoff: []time.Duration{time.Millisecond, time.Millisecond},
		PublicURL: "https://pub.example.com", UserAgent: "pubpkg/test"}
	d.Start()
	return d
}

func TestDelivery(t *testing.T) {
	r := newReceiver(t)
	d := start(Hook{URL: r.srv.URL, Secret: "hook-secret"})
	at := time.Date(2026, 5, 6, 7, 8, 9, 123456789, time.FixedZone("x", 7200))
	d.Emit(context.Background(), Event{Type: PackagePublished, Time: at, Actor: "ada@example.com", Package: "foo", Version: "1.2.0",
		Details: map[string]any{"new_package": true}})
	d.Close(5 * time.Second)

	got := r.all()
	if len(got) != 1 {
		t.Fatalf("%d deliveries, want 1", len(got))
	}
	var e map[string]any
	if err := json.Unmarshal(got[0].body, &e); err != nil {
		t.Fatal(err)
	}
	id, _ := e["id"].(string)
	if !strings.HasPrefix(id, "evt_") || e["event"] != "package.published" || e["time"] != "2026-05-06T05:08:09.123Z" ||
		e["actor"] != "ada@example.com" || e["package"] != "foo" || e["version"] != "1.2.0" ||
		e["url"] != "https://pub.example.com/packages/foo" || e["details"].(map[string]any)["new_package"] != true {
		t.Errorf("body = %s", got[0].body)
	}
	h := got[0].header
	if h.Get(EventHeader) != "package.published" || h.Get(DeliveryHeader) != id || h.Get("Content-Type") != "application/json" ||
		h.Get("User-Agent") != "pubpkg/test" {
		t.Errorf("headers = %v", h)
	}
	if h.Get(policy.SignatureHeader) != policy.Sign("hook-secret", got[0].body) {
		t.Errorf("signature = %q", h.Get(policy.SignatureHeader))
	}
}

func TestOnlyWantedEventsInOrder(t *testing.T) {
	all, some := newReceiver(t), newReceiver(t)
	d := start(Hook{URL: all.srv.URL}, Hook{URL: some.srv.URL, Events: []string{VersionDeleted, PackageDeleted}})
	for _, typ := range []string{PackagePublished, VersionRetracted, VersionDeleted, PackageDeleted} {
		d.Emit(context.Background(), Event{Type: typ, Package: "foo"})
	}
	d.Close(5 * time.Second)

	types := func(r *receiver) string {
		var out []string
		for _, g := range r.all() {
			out = append(out, g.header.Get(EventHeader))
		}
		return strings.Join(out, " ")
	}
	if got := types(all); got != "package.published version.retracted version.deleted package.deleted" {
		t.Errorf("the hook for everything got %q", got)
	}
	if got := types(some); got != "version.deleted package.deleted" {
		t.Errorf("the hook for deletions got %q", got)
	}
	for _, g := range all.all() {
		if g.header.Get(policy.SignatureHeader) != "" {
			t.Error("a hook without a secret got a signature")
		}
		// A deleted package has no page to link to.
		if g.header.Get(EventHeader) == PackageDeleted && strings.Contains(string(g.body), `"url"`) {
			t.Errorf("package.deleted carries a URL: %s", g.body)
		}
	}
}

func TestRetries(t *testing.T) {
	t.Run("until accepted", func(t *testing.T) {
		r := newReceiver(t, 503, 429)
		d := start(Hook{URL: r.srv.URL})
		d.Emit(context.Background(), Event{Type: PackagePublished, Package: "foo"})
		d.Close(5 * time.Second)
		got := r.all()
		if len(got) != 3 {
			t.Fatalf("%d attempts, want 3", len(got))
		}
		if got[0].header.Get(DeliveryHeader) != got[2].header.Get(DeliveryHeader) || string(got[0].body) != string(got[2].body) {
			t.Error("a repeated delivery differs from the first attempt")
		}
	})
	t.Run("gives up", func(t *testing.T) {
		r := newReceiver(t, 500, 500, 500, 500, 500)
		d := start(Hook{URL: r.srv.URL})
		d.Emit(context.Background(), Event{Type: PackagePublished, Package: "foo"})
		d.Emit(context.Background(), Event{Type: PackagePublished, Package: "bar"})
		d.Close(5 * time.Second)
		// Three attempts for the first event (two backoffs), then the second
		// event is still tried.
		if got := r.all(); len(got) != 6 {
			t.Errorf("%d attempts, want 6", len(got))
		}
	})
	t.Run("not after a refusal", func(t *testing.T) {
		r := newReceiver(t, 400, 302)
		d := start(Hook{URL: r.srv.URL})
		d.Emit(context.Background(), Event{Type: PackagePublished, Package: "foo"})
		d.Emit(context.Background(), Event{Type: PackagePublished, Package: "bar"})
		d.Close(5 * time.Second)
		if got := r.all(); len(got) != 2 {
			t.Errorf("%d attempts, want one per event", len(got))
		}
	})
}

func TestCloseAbandonsWhatCannotBeDelivered(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	d := start(Hook{URL: srv.URL})
	for range 3 {
		d.Emit(context.Background(), Event{Type: PackagePublished, Package: "foo"})
	}
	began := time.Now()
	d.Close(50 * time.Millisecond)
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("Close took %v with a receiver that never answers", took)
	}
	// Emitting and closing again afterwards do nothing.
	d.Emit(context.Background(), Event{Type: PackagePublished, Package: "foo"})
	d.Close(time.Second)
}

func TestNilAndEmpty(t *testing.T) {
	var d *Dispatcher
	d.Start()
	d.Emit(context.Background(), Event{Type: PackagePublished})
	d.Close(time.Second)

	e := &Dispatcher{Logger: quiet()}
	e.Start()
	e.Emit(context.Background(), Event{Type: PackagePublished})
	e.Close(time.Second)
}
