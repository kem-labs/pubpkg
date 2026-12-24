package server

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// RateLimit bounds the requests of each client. It is a token bucket per
// client address: Burst requests may come at once, and the bucket refills at
// PerMinute. It lives in memory, so each server process counts for itself.
type RateLimit struct {
	PerMinute int
	// Burst of zero means a tenth of PerMinute, and at least 10.
	Burst int
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	swept   time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// maxBuckets bounds memory under a flood of distinct addresses.
const maxBuckets = 100_000

func (l *RateLimit) burst() float64 {
	if l.Burst > 0 {
		return float64(l.Burst)
	}
	return math.Max(10, float64(l.PerMinute)/10)
}

// allow takes a token for key. When there is none it reports how long until
// there is.
func (l *RateLimit) allow(key string) (ok bool, wait time.Duration) {
	now := time.Now()
	if l.Now != nil {
		now = l.Now()
	}
	perSecond := float64(l.PerMinute) / 60
	burst := l.burst()

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
		l.swept = now
	}
	// A bucket that has had time to fill up again is the same as no bucket.
	full := time.Duration(burst / perSecond * float64(time.Second))
	if now.Sub(l.swept) > full+time.Minute || len(l.buckets) >= maxBuckets {
		for k, b := range l.buckets {
			if now.Sub(b.at) > full {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) >= maxBuckets {
			l.buckets = map[string]*bucket{}
		}
		l.swept = now
	}

	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: burst, at: now}
		l.buckets[key] = b
	}
	b.tokens = math.Min(burst, b.tokens+now.Sub(b.at).Seconds()*perSecond)
	b.at = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / perSecond * float64(time.Second))
}

// rateLimit refuses requests from clients that make too many. Probes are
// exempt, so that a busy client cannot make the server look unhealthy to
// whatever watches it from the same address.
func rateLimit(l *RateLimit, limited func(), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		ok, wait := l.allow(RemoteAddr(r.Context()))
		if ok {
			next.ServeHTTP(w, r)
			return
		}
		if limited != nil {
			limited()
		}
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeError(w, http.StatusTooManyRequests, "rate_limited",
			"Too many requests from your address. Wait a moment and try again.")
	})
}
