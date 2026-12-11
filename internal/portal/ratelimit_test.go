package portal

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
)

// validAssign posts an Assign form that reaches the API (a create).
func validAssign(t *testing.T, s testServer, user string) int {
	t.Helper()
	return s.postForm(t, routeAssign, user, assignForm("team-b", "pool-a", "80Gi", "1h", ""), true).Code
}

// invalidAssign posts an Assign form the portal refuses (422) before any
// write.
func invalidAssign(t *testing.T, s testServer, user string) int {
	t.Helper()
	return s.postForm(t, routeAssign, user, assignForm("team-b", "pool-z", "80Gi", "1h", ""), true).Code
}

// F8: a request the portal refuses before any write (validation, refused
// values) does not use the budget of writes, so a person fixing typos is not
// locked out.
func TestRefusedPostsDoNotUseTheWriteBudget(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for i := range 3 * WriteRateLimit {
		if code := invalidAssign(t, s, "alice"); code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid post %d: %d, want 422", i+1, code)
		}
	}
	if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
		t.Fatalf("valid post after the invalid ones: %d, want 303", code)
	}
	if n := len(s.kube.created); n != 1 {
		t.Fatalf("%d reservations created, want 1", n)
	}
}

// The protection stays for real writes: WriteRateLimit creates in a minute
// reach the API, the next is 429, and refused posts in between give no token
// back for it.
func TestValidWritesStillHitTheWriteLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for i := range WriteRateLimit {
		if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
			t.Fatalf("write %d: %d, want 303", i+1, code)
		}
		if code := invalidAssign(t, s, "alice"); code == http.StatusTooManyRequests && i < WriteRateLimit-1 {
			t.Fatalf("refused post after write %d: 429", i+1)
		}
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "80Gi", "1h", ""), true)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("write %d: %d, want 429 with Retry-After", WriteRateLimit+1, rec.Code)
	}
	if n := len(s.kube.created); n != WriteRateLimit {
		t.Fatalf("%d reservations created, want %d", n, WriteRateLimit)
	}
	// Another identity has its own budget.
	if code := validAssign(t, s, "root"); code == http.StatusTooManyRequests {
		t.Fatal("root limited by alice's writes")
	}
}

// A burst of concurrent writes cannot pass the limit: the token is taken
// before the handler runs, and only given back to a request that wrote
// nothing.
func TestConcurrentWritesCannotPassTheLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	var wg sync.WaitGroup
	var limited atomic.Int32
	for range 4 * WriteRateLimit {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if validAssign(t, s, "alice") == http.StatusTooManyRequests {
				limited.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := len(s.kube.created); n != WriteRateLimit {
		t.Fatalf("%d reservations created by a burst of %d, want %d (%d refused with 429)", n, 4*WriteRateLimit, WriteRateLimit, limited.Load())
	}
}

// A request that fails its CSRF check never reaches the handler, so it
// takes nothing from the budget of the person it claims to be.
func TestRefusedBeforeTheHandlerTakesNoBudget(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for range 2 * WriteRateLimit {
		s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "80Gi", "1h", ""), false)
	}
	for i := range WriteRateLimit {
		if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
			t.Fatalf("write %d: %d, want 303", i+1, code)
		}
	}
}

func TestRateLimiterRefundIsCapped(t *testing.T) {
	t.Parallel()
	l := newRateLimiter(2, WriteRateWindow, 4, newFakeClock().Now)
	l.refund("absent") // no bucket: nothing happens
	if !l.allow("k") {
		t.Fatal("first token refused")
	}
	l.refund("k")
	l.refund("k")
	if !l.allow("k") || !l.allow("k") || l.allow("k") {
		t.Fatal("a refund must restore one token, never past the limit of 2")
	}
}
