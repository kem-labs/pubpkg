package stats

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

type store struct {
	mu     sync.Mutex
	fail   bool
	calls  int
	totals map[string]int64 // "package version day" → count
}

func (s *store) AddDownloads(_ context.Context, downloads []meta.Download) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.fail {
		return errors.New("the database is away")
	}
	if s.totals == nil {
		s.totals = map[string]int64{}
	}
	for _, d := range downloads {
		s.totals[d.Package+" "+d.Version+" "+d.Day.Format(time.DateOnly)] += d.Count
	}
	return nil
}

func (s *store) total(key string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.totals[key]
}

func newRecorder(s Store, now *time.Time) *Recorder {
	return &Recorder{Store: s, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return *now }}
}

func TestRecordAndFlush(t *testing.T) {
	now := time.Date(2026, 6, 1, 23, 59, 0, 0, time.UTC)
	s := &store{}
	r := newRecorder(s, &now)

	if err := r.Flush(t.Context()); err != nil || s.calls != 0 {
		t.Errorf("flushing nothing: %v, %d writes", err, s.calls)
	}
	r.Record("http", "1.0.0")
	r.Record("http", "1.0.0")
	r.Record("http", "1.1.0")
	now = now.Add(2 * time.Minute) // past midnight, UTC
	r.Record("http", "1.0.0")
	if s.calls != 0 {
		t.Error("recording wrote to the store")
	}
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int64{"http 1.0.0 2026-06-01": 2, "http 1.1.0 2026-06-01": 1, "http 1.0.0 2026-06-02": 1} {
		if got := s.total(key); got != want {
			t.Errorf("%s: %d, want %d", key, got, want)
		}
	}
	if err := r.Flush(t.Context()); err != nil || s.calls != 1 {
		t.Errorf("a second flush wrote again: %v, %d writes", err, s.calls)
	}

	// What cannot be written is kept, and added to what comes after.
	s.fail = true
	r.Record("retry", "3.0.0")
	if err := r.Flush(t.Context()); err == nil {
		t.Fatal("no error from a failing store")
	}
	r.Record("retry", "3.0.0")
	s.fail = false
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.total("retry 3.0.0 2026-06-02"); got != 2 {
		t.Errorf("after a failed write: %d, want 2", got)
	}

	// A server without a recorder counts nothing and does not crash.
	var none *Recorder
	none.Record("http", "1.0.0")
}

func TestConcurrentRecording(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := &store{}
	r := newRecorder(s, &now)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 500 {
				r.Record("http", "1.0.0")
			}
			if err := r.Flush(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := r.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.total("http 1.0.0 2026-06-01"); got != 10000 {
		t.Errorf("counted %d downloads, want 10000", got)
	}
}

func TestRunFlushesOnceMoreWhenStopping(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s := &store{}
	r := newRecorder(s, &now)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { r.Run(ctx, time.Hour); close(done) }()
	r.Record("http", "1.0.0")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if got := s.total("http 1.0.0 2026-06-01"); got != 1 {
		t.Errorf("after stopping: %d, want 1", got)
	}
}
