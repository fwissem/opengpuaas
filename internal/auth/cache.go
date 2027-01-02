package auth

import (
	"container/list"
	"sync"
	"time"
)

// DefaultCacheSize bounds every cache of the package.
const DefaultCacheSize = 10000

// Cache is a map whose entries live for a fixed time and whose size is
// bounded: when full, the least recently used entry goes. It is safe for
// concurrent use.
type Cache[V any] struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	now   func() time.Time
	order *list.List // front is the most recently used
	items map[string]*list.Element
}

type cacheEntry[V any] struct {
	key     string
	val     V
	expires time.Time
}

// NewCache returns a cache keeping entries for ttl, holding at most limit
// entries (DefaultCacheSize when limit is not positive), and reading the time
// from now (time.Now when nil).
func NewCache[V any](ttl time.Duration, limit int, now func() time.Time) *Cache[V] {
	if limit <= 0 {
		limit = DefaultCacheSize
	}
	if now == nil {
		now = time.Now
	}
	return &Cache[V]{ttl: ttl, max: limit, now: now, order: list.New(), items: map[string]*list.Element{}}
}

// Get returns the value stored under key if it has not expired.
func (c *Cache[V]) Get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero V
	el, ok := c.items[key]
	if !ok {
		return zero, false
	}
	e := el.Value.(*cacheEntry[V])
	if !c.now().Before(e.expires) {
		c.order.Remove(el)
		delete(c.items, key)
		return zero, false
	}
	c.order.MoveToFront(el)
	return e.val, true
}

// Set stores val under key for the cache's TTL, evicting the least recently
// used entry when the cache is full.
func (c *Cache[V]) Set(key string, val V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	expires := c.now().Add(c.ttl)
	if el, ok := c.items[key]; ok {
		e := el.Value.(*cacheEntry[V])
		e.val, e.expires = val, expires
		c.order.MoveToFront(el)
		return
	}
	for c.order.Len() >= c.max {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*cacheEntry[V]).key)
	}
	c.items[key] = c.order.PushFront(&cacheEntry[V]{key: key, val: val, expires: expires})
}

// Len returns the number of entries, expired ones not yet dropped included.
func (c *Cache[V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// Delete removes the entry stored under key, if any.
func (c *Cache[V]) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.Remove(el)
		delete(c.items, key)
	}
}
