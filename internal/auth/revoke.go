package auth

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	// RevokedUnknownExpiry is how long a signed-out token is refused when
	// its expiry is not known.
	RevokedUnknownExpiry = 24 * time.Hour
	// MaxRevokedTokens bounds the deny set; when it is full, the token
	// signed out first is dropped.
	MaxRevokedTokens = DefaultCacheSize
)

// revokedSet holds the SHA-256 of tokens signed out through the portal,
// each until the token's expiry, in insertion order. It lives in memory
// only: each replica holds its own, and a restart empties it. Safe for
// concurrent use.
type revokedSet struct {
	mu    sync.Mutex
	max   int
	now   func() time.Time
	order *list.List // front is the oldest
	items map[string]*list.Element
}

type revokedEntry struct {
	key   string
	until time.Time
}

func newRevokedSet(max int, now func() time.Time) *revokedSet {
	if now == nil {
		now = time.Now
	}
	return &revokedSet{max: max, now: now, order: list.New(), items: map[string]*list.Element{}}
}

// add refuses key until until, dropping the oldest entries when full.
func (s *revokedSet) add(key string, until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		s.order.Remove(el)
		delete(s.items, key)
	}
	for s.order.Len() >= s.max {
		oldest := s.order.Front()
		s.order.Remove(oldest)
		delete(s.items, oldest.Value.(*revokedEntry).key)
	}
	s.items[key] = s.order.PushBack(&revokedEntry{key: key, until: until})
}

// has reports whether key is refused now; an expired entry is dropped.
func (s *revokedSet) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[key]
	if !ok {
		return false
	}
	if !s.now().Before(el.Value.(*revokedEntry).until) {
		s.order.Remove(el)
		delete(s.items, key)
		return false
	}
	return true
}

func (s *revokedSet) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Len()
}

func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Revoke refuses, from now on, the token r carries (sign-out): until the
// token's expiry when its OAuthAccessToken object gave one, else for
// RevokedUnknownExpiry. Its cached identity is dropped. A later request with
// the token fails with ErrUnauthenticated, so a page goes through the
// relogin flow. Only the token's SHA-256 is kept, in this process only.
func (a *Authenticator) Revoke(r *http.Request) error {
	token, err := a.token(r)
	if err != nil {
		return err
	}
	key := tokenKey(token)
	now := a.now()
	until := now.Add(RevokedUnknownExpiry)
	if exp, ok := a.expiry.Get(key); ok && exp.After(now) {
		until = exp
	}
	a.revoked.add(key, until)
	a.cache.Delete(key)
	a.expiry.Delete(key)
	return nil
}

func (a *Authenticator) now() time.Time {
	if a.opts.Now != nil {
		return a.opts.Now()
	}
	return time.Now()
}

var errRevoked = fmt.Errorf("%w: token signed out", ErrUnauthenticated)
