package portal

import (
	"sync"
	"time"
)

// The rate of state-changing requests one identity may send.
const (
	// WriteRateLimit is how many state-changing requests an identity may
	// send in WriteRateWindow (a token bucket of this size, refilled over
	// the window).
	WriteRateLimit = 10
	// WriteRateWindow is the window of WriteRateLimit.
	WriteRateWindow = time.Minute
	// TokenWriteRateLimit is how many state-changing requests one token may
	// send in WriteRateWindow before its fresh review, which costs two API
	// calls (F7). It is keyed by the token's hash, since the identity is
	// not known yet, and well above WriteRateLimit: a person using the
	// pages never reaches it.
	TokenWriteRateLimit = 60

	// maxRateBuckets bounds the memory of the limiter: past it, the buckets
	// that are full again (identities idle for a window) are dropped.
	maxRateBuckets = 10000
)

// rateLimiter is an in-memory token bucket per key (an identity's Key). It
// is per process: with several replicas each one counts on its own.
type rateLimiter struct {
	mu      sync.Mutex
	limit   float64
	window  time.Duration
	now     func() time.Time
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	// last is when the bucket was last refilled; used is when its key last
	// asked (the eviction order).
	last, used time.Time
}

func newRateLimiter(limit int, window time.Duration, now func() time.Time) *rateLimiter {
	return &rateLimiter{limit: float64(limit), window: window, now: now, buckets: map[string]*bucket{}}
}

// allow takes a token from key's bucket and reports whether there was one.
func (l *rateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxRateBuckets {
			l.prune(now)
		}
		if len(l.buckets) >= maxRateBuckets {
			l.evictOldest()
		}
		b = &bucket{tokens: l.limit, last: now}
		l.buckets[key] = b
	}
	l.refill(b, now)
	b.used = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (l *rateLimiter) refill(b *bucket, now time.Time) {
	elapsed := now.Sub(b.last)
	if elapsed <= 0 {
		return
	}
	b.tokens = min(l.limit, b.tokens+l.limit*float64(elapsed)/float64(l.window))
	b.last = now
}

// prune drops the buckets that are full again: forgetting them changes
// nothing.
func (l *rateLimiter) prune(now time.Time) {
	for k, b := range l.buckets {
		if l.refill(b, now); b.tokens >= l.limit {
			delete(l.buckets, k)
		}
	}
}

// evictOldest drops the bucket used the longest time ago, when none could be
// pruned: the memory stays bounded, at the price of a fresh bucket for the
// identity least recently seen.
func (l *rateLimiter) evictOldest() {
	var oldest string
	var at time.Time
	for k, b := range l.buckets {
		if oldest == "" || b.used.Before(at) {
			oldest, at = k, b.used
		}
	}
	delete(l.buckets, oldest)
}
