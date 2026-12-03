package churn

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/internal/reservation"
)

var t0 = time.Date(2026, 12, 3, 14, 7, 30, 0, time.UTC)

// fakeClock is a settable now.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func uid(i int) types.UID { return types.UID(fmt.Sprint("uid-", i)) }

// fill observes n creations in ns, one a second from start.
func fill(l *Log, ns string, start time.Time, n int) {
	for i := range n {
		l.Observe(ns, uid(i), start.Add(time.Duration(i)*time.Second))
	}
}

func TestCheckBoundary(t *testing.T) {
	clk := &fakeClock{t: t0.Add(31 * time.Second)}
	tests := []struct {
		name        string
		created     time.Time
		limit       int
		wantRefuse  bool
		wantCount   int
		wantRetryAt time.Time
	}{
		// 30 creations from 14:07:30; the 31st is refused, retry once the
		// first leaves the window: 15:07:30, rounded up to 15:08.
		{name: "31st within the hour refused", created: t0.Add(30 * time.Second), limit: 30,
			wantRefuse: true, wantCount: 30, wantRetryAt: time.Date(2026, 12, 3, 15, 8, 0, 0, time.UTC)},
		{name: "under the limit", created: t0.Add(30 * time.Second), limit: 31, wantCount: 30},
		{name: "limit 0 is no limit", created: t0.Add(30 * time.Second), limit: 0, wantCount: 30},
		// Exactly one hour after the first: the window is open on the left.
		{name: "first creation leaves the window at exactly one hour", created: t0.Add(time.Hour), limit: 30, wantCount: 29},
		{name: "1st after the window allowed", created: t0.Add(time.Hour + 30*time.Second), limit: 30, wantCount: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := New(clk.Now)
			fill(l, "a", t0, 30)
			refuse, count, retryAt := l.Check("a", "r", tt.created, tt.limit, time.Hour)
			if refuse != tt.wantRefuse || count != tt.wantCount {
				t.Errorf("Check = %v, %d; want %v, %d", refuse, count, tt.wantRefuse, tt.wantCount)
			}
			if tt.wantRefuse && !retryAt.Equal(tt.wantRetryAt) {
				t.Errorf("retryAt = %s, want %s", retryAt, tt.wantRetryAt)
			}
		})
	}
}

// Creations made later than R never count for R, whatever the order they
// were observed in (a restart lists in key order).
func TestCheckIgnoresLaterCreations(t *testing.T) {
	clk := &fakeClock{t: t0.Add(time.Minute)}
	l := New(clk.Now)
	fill(l, "a", t0.Add(time.Second), 5)
	if refuse, count, _ := l.Check("a", "r", t0, 1, time.Hour); refuse || count != 0 {
		t.Errorf("Check = %v, %d; want admitted, 0", refuse, count)
	}
}

// Among creations in the same second each counts those observed before
// it: with limit 2, of three in one second the first two pass.
func TestCheckSameSecondOrderedAsSeen(t *testing.T) {
	clk := &fakeClock{t: t0}
	l := New(clk.Now)
	for i := range 3 {
		l.Observe("a", uid(i), t0)
	}
	for i, want := range []bool{false, false, true} {
		if refuse, count, _ := l.Check("a", uid(i), t0, 2, time.Hour); refuse != want || count != i {
			t.Errorf("creation %d: Check = %v, %d; want %v, %d", i, refuse, count, want, i)
		}
	}
	// Checking again gives the same answer: the count is stable.
	if refuse, _, _ := l.Check("a", uid(0), t0, 2, time.Hour); refuse {
		t.Error("the first creation is refused on a second check")
	}
}

// Observe is idempotent per uid, and a deletion never removes an entry.
func TestObserveIdempotent(t *testing.T) {
	clk := &fakeClock{t: t0}
	l := New(clk.Now)
	for range 3 {
		l.Observe("a", "x", t0)
	}
	if _, count, _ := l.Check("a", "r", t0.Add(time.Second), 1, time.Hour); count != 1 {
		t.Errorf("count = %d, want 1", count)
	}
}

// Namespaces are counted apart.
func TestCheckPerNamespace(t *testing.T) {
	clk := &fakeClock{t: t0.Add(time.Minute)}
	l := New(clk.Now)
	fill(l, "a", t0, 30)
	if refuse, count, _ := l.Check("b", "r", t0.Add(time.Minute), 30, time.Hour); refuse || count != 0 {
		t.Errorf("namespace b: Check = %v, %d; want admitted, 0", refuse, count)
	}
}

// Seeding from a list of creation times (the billing ledger at a start)
// counts them like any creation.
func TestSeed(t *testing.T) {
	clk := &fakeClock{t: t0.Add(10 * time.Minute)}
	l := New(clk.Now)
	for i, d := range []time.Duration{0, time.Minute, 2 * time.Minute} {
		l.Observe("a", uid(i), t0.Add(d))
	}
	// The second seeded creation (14:08:30) leaving the window leaves two:
	// 15:08:30, rounded up.
	refuse, count, retryAt := l.Check("a", "r", t0.Add(10*time.Minute), 3, time.Hour)
	if !refuse || count != 3 || !retryAt.Equal(time.Date(2026, 12, 3, 15, 9, 0, 0, time.UTC)) {
		t.Errorf("Check = %v, %d, %s; want refused, 3, 15:09", refuse, count, retryAt)
	}
}

// Entries older than twice the window go; a namespace left empty is
// dropped.
func TestPrune(t *testing.T) {
	clk := &fakeClock{t: t0}
	l := New(clk.Now)
	fill(l, "a", t0, 3)
	l.Observe("b", "b0", t0)
	clk.Set(t0.Add(2*Window + time.Minute))
	l.Observe("c", "c0", clk.Now()) // sweeps every namespace
	if n := l.len("a"); n != 0 {
		t.Errorf("namespace a keeps %d entries, want 0", n)
	}
	if l.namespaces() != 1 {
		t.Errorf("%d namespaces kept, want 1 (c)", l.namespaces())
	}
}

// A creation decided late (a busy queue) is still counted against the
// creations of its hour.
func TestCheckDecidedLate(t *testing.T) {
	clk := &fakeClock{t: t0}
	l := New(clk.Now)
	fill(l, "a", t0, 2)
	clk.Set(t0.Add(90 * time.Minute))
	refuse, count, retryAt := l.Check("a", "r", t0.Add(2*time.Second), 2, time.Hour)
	if !refuse || count != 2 || !retryAt.Equal(clk.Now()) {
		t.Errorf("Check = %v, %d, %s; want refused, 2, now (%s)", refuse, count, retryAt, clk.Now())
	}
}

// A namespace keeps at most MaxCreationsPerHour+1 entries, the newest.
func TestCap(t *testing.T) {
	clk := &fakeClock{t: t0}
	l := New(clk.Now)
	fill(l, "a", t0, reservation.MaxCreationsPerHour+50)
	if n := l.len("a"); n != reservation.MaxCreationsPerHour+1 {
		t.Fatalf("%d entries kept, want %d", n, reservation.MaxCreationsPerHour+1)
	}
	created := t0.Add(time.Duration(reservation.MaxCreationsPerHour+50) * time.Second)
	clk.Set(created)
	if refuse, _, _ := l.Check("a", "r", created, reservation.MaxCreationsPerHour, 2*time.Hour); !refuse {
		t.Error("at the cap a creation passes the highest limit")
	}
}

func TestRetryAtRoundsUpToTheMinute(t *testing.T) {
	clk := &fakeClock{t: t0}
	l := New(clk.Now)
	// With limit 1 the next creation passes once the refused one itself
	// (14:08:00) leaves the window.
	on := time.Date(2026, 12, 3, 14, 8, 0, 0, time.UTC)
	l.Observe("a", "x", on.Add(-time.Second))
	clk.Set(on)
	if _, _, retryAt := l.Check("a", "r", on, 1, time.Hour); !retryAt.Equal(on.Add(time.Hour)) {
		t.Errorf("retryAt = %s, want %s (a whole minute stays)", retryAt, on.Add(time.Hour))
	}
}

// Observe and Check from several goroutines (run with -race).
func TestConcurrent(t *testing.T) {
	clk := &fakeClock{t: t0}
	l := New(clk.Now)
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 100 {
				u := types.UID(fmt.Sprint(g, "-", i))
				l.Observe("a", u, t0)
				l.Check("a", u, t0, 30, time.Hour)
			}
		})
	}
	wg.Wait()
	if n := l.len("a"); n != 400 {
		t.Errorf("%d entries, want 400", n)
	}
}
