// Package events tells configured webhooks about what happens to packages:
// a version published, retracted or deleted, a package discontinued or
// deleted.
//
// Deliveries are made in the background, in the order the events happened,
// and are tried again when the receiver is down. They are kept in memory: an
// event that has not been delivered when the server stops, after the time
// Close allows, is lost. The audit log is the complete record.
package events

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/kem-labs/pubpkg/internal/policy"
)

// The events.
const (
	PackagePublished    = "package.published"
	VersionRetracted    = "version.retracted"
	VersionRestored     = "version.restored"
	PackageDiscontinued = "package.discontinued"
	PackageRestored     = "package.restored"
	VersionDeleted      = "version.deleted"
	PackageDeleted      = "package.deleted"
)

// Headers of a delivery, next to policy.SignatureHeader.
const (
	EventHeader    = "X-Pubpkg-Event"
	DeliveryHeader = "X-Pubpkg-Delivery"
)

// Event is one thing that happened. It is the body of a delivery.
type Event struct {
	// ID is unique per event and the same on every attempt to deliver it,
	// so a receiver can tell a repeat.
	ID   string    `json:"id"`
	Type string    `json:"event"`
	Time time.Time `json:"time"`
	// Actor is who did it: an email address, or "cli" for the command line
	// on the server.
	Actor   string `json:"actor"`
	Package string `json:"package"`
	// Version is empty for events about a whole package.
	Version string `json:"version,omitempty"`
	// URL is the package's page, when the server knows its public URL.
	URL string `json:"url,omitempty"`
	// Details differ per event; see docs/webhooks.md.
	Details map[string]any `json:"details,omitempty"`
}

// Hook is one receiver.
type Hook struct {
	URL    string
	Secret string
	// Events limits what is sent; empty means everything.
	Events  []string
	Timeout time.Duration
}

func (d *Dispatcher) result(r string) {
	if d.OnResult != nil {
		d.OnResult(r)
	}
}

func (h Hook) wants(event string) bool { return len(h.Events) == 0 || slices.Contains(h.Events, event) }

// Dispatcher delivers events to hooks. The zero value with Hooks set is
// ready after Start. A nil *Dispatcher accepts events and drops them.
type Dispatcher struct {
	Hooks  []Hook
	Logger *slog.Logger
	// PublicURL, if set, is the server's address for Event.URL.
	PublicURL string
	// UserAgent identifies the sender.
	UserAgent string
	// Client makes the requests; nil means one that follows no redirects.
	Client *http.Client
	// Backoff is how long to wait before each further attempt; nil means
	// 1s, 5s and 30s, so four attempts in all.
	Backoff []time.Duration
	// QueueSize is how many deliveries may wait per hook before new ones
	// are dropped; zero means 1000.
	QueueSize int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// OnResult, if set, is told how each delivery ended: "delivered",
	// "failed" or "dropped".
	OnResult func(result string)

	mu     sync.RWMutex // held for writing while the queues are closed
	closed bool
	queues []chan delivery
	wg     sync.WaitGroup
	stop   chan struct{}
}

type delivery struct {
	event Event
	body  []byte
}

// Start begins delivering. It must be called once, before Emit.
func (d *Dispatcher) Start() {
	if d == nil || len(d.Hooks) == 0 {
		return
	}
	if d.Client == nil {
		d.Client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if d.Backoff == nil {
		d.Backoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}
	}
	size := d.QueueSize
	if size <= 0 {
		size = 1000
	}
	d.stop = make(chan struct{})
	d.queues = make([]chan delivery, len(d.Hooks))
	for i, h := range d.Hooks {
		q := make(chan delivery, size)
		d.queues[i] = q
		d.wg.Go(func() { d.run(h, q) })
	}
}

// Emit queues an event for every hook that wants it and returns at once.
// The event's ID and time are filled in when empty.
func (d *Dispatcher) Emit(ctx context.Context, e Event) {
	if d == nil || len(d.queues) == 0 {
		return
	}
	if e.ID == "" {
		var raw [12]byte
		rand.Read(raw[:])
		e.ID = "evt_" + hex.EncodeToString(raw[:])
	}
	if e.Time.IsZero() {
		if d.Now != nil {
			e.Time = d.Now()
		} else {
			e.Time = time.Now()
		}
	}
	e.Time = e.Time.UTC().Truncate(time.Millisecond)
	if e.URL == "" && d.PublicURL != "" && e.Type != PackageDeleted {
		e.URL = d.PublicURL + "/packages/" + e.Package
	}
	body, err := json.Marshal(e)
	if err != nil {
		d.Logger.ErrorContext(ctx, "could not encode an event", "event", e.Type, "error", err)
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	for i, h := range d.Hooks {
		if !h.wants(e.Type) {
			continue
		}
		select {
		case d.queues[i] <- delivery{event: e, body: body}:
		default:
			d.result("dropped")
			d.Logger.ErrorContext(ctx, "webhook queue is full; the event is dropped",
				"webhook", logURL(h.URL), "event", e.Type, "package", e.Package, "id", e.ID)
		}
	}
}

// Close stops accepting events, waits up to grace for queued deliveries to
// be made, and gives up on the rest.
func (d *Dispatcher) Close(grace time.Duration) {
	if d == nil || len(d.queues) == 0 {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	for _, q := range d.queues {
		close(q)
	}
	d.mu.Unlock()

	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		close(d.stop)
		<-done
	}
}

func (d *Dispatcher) run(h Hook, q <-chan delivery) {
	for dv := range q {
		select {
		case <-d.stop:
			d.result("dropped")
			d.Logger.Error("webhook delivery abandoned: the server is stopping",
				"webhook", logURL(h.URL), "event", dv.event.Type, "package", dv.event.Package, "id", dv.event.ID)
			continue
		default:
		}
		d.deliver(h, dv)
	}
}

// deliver tries until the receiver accepts the event, refuses it for good,
// or the attempts are used up.
func (d *Dispatcher) deliver(h Hook, dv delivery) {
	log := d.Logger.With("webhook", logURL(h.URL), "event", dv.event.Type, "package", dv.event.Package, "id", dv.event.ID)
	for attempt := 0; ; attempt++ {
		retry, err := d.send(h, dv)
		if err == nil {
			d.result("delivered")
			log.Debug("webhook delivered", "attempts", attempt+1)
			return
		}
		if !retry || attempt >= len(d.Backoff) {
			d.result("failed")
			log.Error("webhook delivery failed; giving up", "attempts", attempt+1, "error", err)
			return
		}
		log.Warn("webhook delivery failed; will try again", "attempt", attempt+1, "error", err)
		select {
		case <-time.After(d.Backoff[attempt]):
		case <-d.stop:
			d.result("dropped")
			log.Error("webhook delivery abandoned: the server is stopping", "attempts", attempt+1)
			return
		}
	}
}

// send makes one attempt. retry says whether another could succeed.
func (d *Dispatcher) send(h Hook, dv delivery) (retry bool, err error) {
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// Stopping the server ends an attempt that is under way.
	go func() {
		select {
		case <-d.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(dv.body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	ua := d.UserAgent
	if ua == "" {
		ua = "pubpkg"
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set(EventHeader, dv.event.Type)
	req.Header.Set(DeliveryHeader, dv.event.ID)
	if h.Secret != "" {
		req.Header.Set(policy.SignatureHeader, policy.Sign(h.Secret, dv.body))
	}
	res, err := d.Client.Do(req)
	if err != nil {
		return true, err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		return false, nil
	case res.StatusCode >= 500, res.StatusCode == http.StatusTooManyRequests, res.StatusCode == http.StatusRequestTimeout:
		return true, fmt.Errorf("the receiver answered %s", res.Status)
	default:
		// A redirect or a client error: the same request will fail again.
		return false, fmt.Errorf("the receiver answered %s", res.Status)
	}
}

// logURL is a webhook's address as the log shows it: without the path and
// query, where receivers often put a secret.
func logURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(webhook)"
	}
	return u.Scheme + "://" + u.Host
}
