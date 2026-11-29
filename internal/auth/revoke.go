package auth

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	// RevokedUnknownExpiry is how long a signed-out token is refused when
	// its expiry is not known. The portal's OAuthClient sets
	// accessTokenMaxAgeSeconds, so the expiry is normally known.
	RevokedUnknownExpiry = 24 * time.Hour
	// MaxRevokedTokens bounds the deny set. When it is full, expired
	// entries go first, then the token signed out first.
	MaxRevokedTokens = 100000
	// MaxRevokedPerUser bounds the entries of one user; beyond it, that
	// user's oldest entry goes, so one user cannot push others' out.
	MaxRevokedPerUser = 16
)

// revokedSet holds the SHA-256 of tokens signed out through the portal,
// each until the token's expiry, in insertion order. It lives in memory
// only: each replica holds its own, and a restart empties it. Safe for
// concurrent use.
type revokedSet struct {
	mu      sync.Mutex
	max     int
	perUser int
	now     func() time.Time
	order   *list.List // of *revokedEntry; front is the oldest
	items   map[string]*list.Element
	users   map[string][]*list.Element // per user, oldest first
}

type revokedEntry struct {
	key, user string
	until     time.Time
}

// newRevokedSet returns a set of at most max entries (MaxRevokedTokens when
// not positive), at most perUser of them for one user (MaxRevokedPerUser
// when not positive).
func newRevokedSet(max, perUser int, now func() time.Time) *revokedSet {
	if max <= 0 {
		max = MaxRevokedTokens
	}
	if perUser <= 0 {
		perUser = MaxRevokedPerUser
	}
	if now == nil {
		now = time.Now
	}
	return &revokedSet{max: max, perUser: perUser, now: now, order: list.New(),
		items: map[string]*list.Element{}, users: map[string][]*list.Element{}}
}

// remove drops el from every index. The caller holds s.mu.
func (s *revokedSet) remove(el *list.Element) {
	e := el.Value.(*revokedEntry)
	s.order.Remove(el)
	delete(s.items, e.key)
	els := slices.DeleteFunc(s.users[e.user], func(x *list.Element) bool { return x == el })
	if len(els) == 0 {
		delete(s.users, e.user)
	} else {
		s.users[e.user] = els
	}
}

// add refuses key, a token of user, until until. When user already has
// perUser entries, their oldest goes; when the set is full, the expired
// entries go, then the oldest.
func (s *revokedSet) add(key, user string, until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		s.remove(el)
	}
	for len(s.users[user]) >= s.perUser {
		s.remove(s.users[user][0])
	}
	if s.order.Len() >= s.max {
		now := s.now()
		for el := s.order.Front(); el != nil; {
			next := el.Next()
			if !now.Before(el.Value.(*revokedEntry).until) {
				s.remove(el)
			}
			el = next
		}
	}
	for s.order.Len() >= s.max {
		s.remove(s.order.Front())
	}
	el := s.order.PushBack(&revokedEntry{key: key, user: user, until: until})
	s.items[key] = el
	s.users[user] = append(s.users[user], el)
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
		s.remove(el)
		return false
	}
	return true
}

func (s *revokedSet) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Len()
}

// TokenKey is the key of a token in the identity cache and the revocation
// set: the full SHA-256 of the token, in hex. The token itself is never kept.
func TokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Revoke refuses, from now on, the token r carries, a token of id (sign-out):
// until the token's expiry when its OAuthAccessToken object gave one, else
// for RevokedUnknownExpiry. Its cached identity is dropped. A later request
// with the token fails with ErrUnauthenticated, so a page goes through the
// relogin flow. Only the token's SHA-256 is kept, in this process only.
func (a *Authenticator) Revoke(r *http.Request, id Identity) error {
	token, err := a.token(r)
	if err != nil {
		return err
	}
	key := TokenKey(token)
	now := a.now()
	until := now.Add(RevokedUnknownExpiry)
	if exp, ok := a.expiry.Get(key); ok && exp.After(now) {
		until = exp
	}
	a.revoked.add(key, id.User, until)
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
