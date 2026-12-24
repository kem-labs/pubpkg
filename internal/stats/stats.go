// Package stats counts downloads. Counts are kept in memory and written to
// the store in batches, so that a download does not wait for a write.
package stats

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

// Store is the part of meta.Store the recorder needs.
type Store interface {
	AddDownloads(ctx context.Context, downloads []meta.Download) error
}

type key struct {
	pkg, version string
	day          int64 // days since the Unix epoch
}

const secondsPerDay = 24 * 60 * 60

// Recorder counts downloads. The zero value is not usable; set Store and
// Logger.
type Recorder struct {
	Store  Store
	Logger *slog.Logger
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	pending map[key]int64
}

// Record counts one download of a version, today. A nil recorder counts
// nothing.
func (r *Recorder) Record(pkg, version string) {
	if r == nil {
		return
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	k := key{pkg, version, now().Unix() / secondsPerDay}
	r.mu.Lock()
	if r.pending == nil {
		r.pending = map[key]int64{}
	}
	r.pending[k]++
	r.mu.Unlock()
}

// Flush writes the counts gathered so far. Counts that cannot be written are
// kept for the next attempt.
func (r *Recorder) Flush(ctx context.Context) error {
	r.mu.Lock()
	pending := r.pending
	r.pending = nil
	r.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	batch := make([]meta.Download, 0, len(pending))
	for k, n := range pending {
		batch = append(batch, meta.Download{
			Package: k.pkg, Version: k.version, Day: time.Unix(k.day*secondsPerDay, 0).UTC(), Count: n,
		})
	}
	err := r.Store.AddDownloads(ctx, batch)
	if err != nil {
		r.mu.Lock()
		if r.pending == nil {
			r.pending = map[key]int64{}
		}
		for k, n := range pending {
			r.pending[k] += n
		}
		r.mu.Unlock()
	}
	return err
}

// Run flushes every interval until ctx is done, and then once more.
func (r *Recorder) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := r.Flush(ctx); err != nil && ctx.Err() == nil {
				r.Logger.WarnContext(ctx, "could not store download counts; they are kept for the next attempt", "error", err)
			}
		case <-ctx.Done():
			// The server is stopping: write what is left.
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if err := r.Flush(final); err != nil {
				r.Logger.Warn("could not store the last download counts", "error", err)
			}
			cancel()
			return
		}
	}
}
