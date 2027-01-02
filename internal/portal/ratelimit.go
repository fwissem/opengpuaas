package portal

import (
	"container/list"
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
	// TokenWriteRateLimit is how many state-changing requests may be sent in
	// WriteRateWindow before their fresh token review, which costs two API
	// calls (F7), per identity. The review is what tells who sends a
	// request, so this limit cannot wait for it: it counts against the
	// identity an earlier review of the same token cached (mutating.go). It
	// is well above WriteRateLimit: a person using the pages never reaches
	// it.
	TokenWriteRateLimit = 60
	// UnknownTokenReviewRateLimit is how many writes whose token has no
	// cached identity may reach their fresh review in WriteRateWindow, all
	// such tokens together, for the whole portal (F7): a flood of made-up
	// tokens costs at most that many reviews.
	UnknownTokenReviewRateLimit = 300
	// NamespacesReadRateLimit is how many loads of My reservations one
	// identity may make in a minute (audit P-9): a load costs the portal's
	// ServiceAccount up to 32 usage history reads and two reads for each
	// namespace, and API Priority and Fairness throttles that account for
	// every user. A person using the page never reaches it.
	NamespacesReadRateLimit = 60
	// namespacesReadWindow is its window; one token comes back every
	// namespacesReadRetryAfter seconds, the Retry-After of the 429.
	namespacesReadWindow     = time.Minute
	namespacesReadRetryAfter = int(namespacesReadWindow / NamespacesReadRateLimit / time.Second)

	// maxRateBuckets bounds the memory of a limiter of identities: past
	// it, the bucket used the longest time ago is dropped.
	maxRateBuckets = 10000
)

// rateLimiter is an in-memory token bucket per key (an identity's Key, or a
// token's hash), at most size buckets: past it the least recently used goes,
// in constant time. It is per process: with several replicas each one
// counts on its own.
type rateLimiter struct {
	mu     sync.Mutex
	limit  float64
	window time.Duration
	size   int
	now    func() time.Time
	// buckets index order, whose front is the bucket used the longest time
	// ago.
	buckets map[string]*list.Element
	order   *list.List
}

type bucket struct {
	key    string
	tokens float64
	// last is when the bucket was last refilled.
	last time.Time
}

func newRateLimiter(limit int, window time.Duration, size int, now func() time.Time) *rateLimiter {
	return &rateLimiter{limit: float64(limit), window: window, size: size, now: now, buckets: map[string]*list.Element{}, order: list.New()}
}

// allow takes a token from key's bucket and reports whether there was one.
func (l *rateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	el, ok := l.buckets[key]
	if ok {
		l.order.MoveToBack(el)
	} else {
		if len(l.buckets) >= l.size {
			oldest := l.order.Front()
			l.order.Remove(oldest)
			delete(l.buckets, oldest.Value.(*bucket).key)
		}
		el = l.order.PushBack(&bucket{key: key, tokens: l.limit, last: now})
		l.buckets[key] = el
	}
	b := el.Value.(*bucket)
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = min(l.limit, b.tokens+l.limit*float64(elapsed)/float64(l.window))
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// refund gives back the token allow took from key's bucket, never past the
// limit. A bucket evicted meanwhile has nothing to give back to.
func (l *rateLimiter) refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if el, ok := l.buckets[key]; ok {
		b := el.Value.(*bucket)
		b.tokens = min(l.limit, b.tokens+1)
	}
}
