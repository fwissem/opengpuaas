package auth

import (
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func TestCacheTTL(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	c := NewCache[int](time.Minute, 10, clk.Now)
	c.Set("a", 1)
	if v, ok := c.Get("a"); !ok || v != 1 {
		t.Fatalf("Get = %d, %v", v, ok)
	}
	clk.Advance(59 * time.Second)
	if _, ok := c.Get("a"); !ok {
		t.Fatal("entry expired early")
	}
	clk.Advance(time.Second)
	if _, ok := c.Get("a"); ok {
		t.Fatal("entry outlived its TTL")
	}
	if c.Len() != 0 {
		t.Fatalf("expired entry kept, len %d", c.Len())
	}
}

func TestCacheEvictsLeastRecentlyUsed(t *testing.T) {
	t.Parallel()
	c := NewCache[int](time.Hour, 3, newFakeClock().Now)
	for i := range 3 {
		c.Set(strconv.Itoa(i), i)
	}
	c.Get("0") // 1 is now the least recently used
	c.Set("3", 3)
	if c.Len() != 3 {
		t.Fatalf("len = %d, want 3", c.Len())
	}
	if _, ok := c.Get("1"); ok {
		t.Fatal("least recently used entry not evicted")
	}
	for _, k := range []string{"0", "2", "3"} {
		if _, ok := c.Get(k); !ok {
			t.Fatalf("entry %s evicted", k)
		}
	}
}

func TestCacheDefaultBound(t *testing.T) {
	t.Parallel()
	c := NewCache[int](time.Hour, 0, newFakeClock().Now)
	for i := range DefaultCacheSize + 5 {
		c.Set(strconv.Itoa(i), i)
	}
	if c.Len() != DefaultCacheSize {
		t.Fatalf("len = %d, want %d", c.Len(), DefaultCacheSize)
	}
	if _, ok := c.Get("0"); ok {
		t.Fatal("oldest entry not evicted")
	}
}
