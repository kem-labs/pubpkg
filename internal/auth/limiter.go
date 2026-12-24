package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// AttemptStore keeps counts of attempts where every server process sees
// them. meta.Store implements it.
type AttemptStore interface {
	AddAttempt(ctx context.Context, key string, at, windowStart time.Time) (int, error)
	Attempts(ctx context.Context, key string, windowStart time.Time) (int, error)
	ClearAttempts(ctx context.Context, key string) error
}

// Limiter slows down password guessing: after Max failures for a key within
// Window, further attempts for that key are refused until the window ends.
//
// With a Store the count is shared by every server process. Without one, or
// while the store cannot be reached, it is kept in memory, and with several
// processes the effective limit is multiplied by their number.
type Limiter struct {
	Max    int
	Window time.Duration
	// Store, if set, holds the counts. Keys are hashed before they are
	// stored, so the table holds no email or network addresses.
	Store AttemptStore
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	entries map[string]*attempts
}

func storeKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

type attempts struct {
	count int
	first time.Time
}

// maxLimiterEntries bounds memory: beyond it, expired entries are dropped.
const maxLimiterEntries = 10_000

func (l *Limiter) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Allowed reports whether another attempt for key may be made.
func (l *Limiter) Allowed(ctx context.Context, key string) bool {
	if l.Store != nil {
		if n, err := l.Store.Attempts(ctx, storeKey(key), l.now().Add(-l.Window)); err == nil {
			return n < l.Max
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	if e == nil {
		return true
	}
	if l.now().Sub(e.first) >= l.Window {
		delete(l.entries, key)
		return true
	}
	return e.count < l.Max
}

// Fail records a failed attempt for key.
func (l *Limiter) Fail(ctx context.Context, key string) {
	if l.Store != nil {
		now := l.now()
		if _, err := l.Store.AddAttempt(ctx, storeKey(key), now, now.Add(-l.Window)); err == nil {
			return
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.entries == nil {
		l.entries = map[string]*attempts{}
	}
	if len(l.entries) >= maxLimiterEntries {
		for k, e := range l.entries {
			if now.Sub(e.first) >= l.Window {
				delete(l.entries, k)
			}
		}
		if len(l.entries) >= maxLimiterEntries {
			// Under a flood of distinct keys, forget everything rather
			// than grow without bound.
			l.entries = map[string]*attempts{}
		}
	}
	e := l.entries[key]
	if e == nil || now.Sub(e.first) >= l.Window {
		l.entries[key] = &attempts{count: 1, first: now}
		return
	}
	e.count++
}

// Reset forgets the failures for key, after a success.
func (l *Limiter) Reset(ctx context.Context, key string) {
	if l.Store != nil {
		l.Store.ClearAttempts(ctx, storeKey(key))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, key)
}
