package auth

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	// RevokedExpiryMargin is how long a signed-out token stays refused past
	// its expiry as this process computes it, for an API server whose clock
	// runs behind the portal's.
	RevokedExpiryMargin = 5 * time.Minute
	// MaxRevokedTokens bounds the deny set. When it is full, expired
	// entries go; an entry whose token is still valid never goes (F13), so
	// a set full of valid tokens refuses every sign-out until entries
	// expire.
	MaxRevokedTokens = 100000
	// MaxRevokedPerUser bounds the live entries of one user, so one user
	// cannot fill the set for the others: past it, that user's further
	// sign-out is refused, never an older entry dropped (F13).
	MaxRevokedPerUser = 256
)

// The refusals of a sign-out (F13): the user's share of the deny set, or the
// whole set, holds only tokens that are still valid.
var (
	ErrRevokedUserFull = errors.New("the user's sign-outs fill their share of the sign-out list")
	ErrRevokedListFull = errors.New("the sign-out list holds only tokens that are still valid")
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
	// earliest is a time no entry expires before, zero when not known: a
	// full set looks for expired entries only once one can have expired, not
	// on every refused sign-out.
	earliest time.Time
}

type revokedEntry struct {
	key, user string
	until     time.Time
}

// newRevokedSet returns a set of at most limit entries (MaxRevokedTokens when
// not positive), at most perUser of them for one user (MaxRevokedPerUser
// when not positive).
func newRevokedSet(limit, perUser int, now func() time.Time) *revokedSet {
	if limit <= 0 {
		limit = MaxRevokedTokens
	}
	if perUser <= 0 {
		perUser = MaxRevokedPerUser
	}
	if now == nil {
		now = time.Now
	}
	return &revokedSet{max: limit, perUser: perUser, now: now, order: list.New(),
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

// add refuses key, a token of user, until until (or later, when key is
// refused already). Expired entries make room; an entry whose token is still
// valid is never dropped, since that would accept a signed-out token again
// (F13). When user holds perUser live entries, add fails with
// ErrRevokedUserFull; when the set holds max, with ErrRevokedListFull; either
// way it changes nothing.
func (s *revokedSet) add(key, user string, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		if e := el.Value.(*revokedEntry); until.After(e.until) {
			e.until = until
		}
		return nil
	}
	now := s.now()
	expired := func(el *list.Element) bool { return !now.Before(el.Value.(*revokedEntry).until) }
	for _, el := range slices.Clone(s.users[user]) {
		if expired(el) {
			s.remove(el)
		}
	}
	if len(s.users[user]) >= s.perUser {
		return ErrRevokedUserFull
	}
	if s.order.Len() >= s.max && !now.Before(s.earliest) {
		s.earliest = time.Time{}
		for el := s.order.Front(); el != nil; {
			next := el.Next()
			if expired(el) {
				s.remove(el)
			} else if e := el.Value.(*revokedEntry); s.earliest.IsZero() || e.until.Before(s.earliest) {
				s.earliest = e.until
			}
			el = next
		}
	}
	if s.order.Len() >= s.max {
		return ErrRevokedListFull
	}
	if !s.earliest.IsZero() && until.Before(s.earliest) {
		s.earliest = until
	}
	el := s.order.PushBack(&revokedEntry{key: key, user: user, until: until})
	s.items[key] = el
	s.users[user] = append(s.users[user], el)
	return nil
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
// until the token's expiry when its OAuthAccessToken object gave one, plus
// RevokedExpiryMargin, else for RevokedUnknownExpiry. It fails, revoking
// nothing, with ErrRevokedUserFull or ErrRevokedListFull when the deny set
// has no room (F13). Its cached identity is dropped. A later request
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
		until = exp.Add(RevokedExpiryMargin)
	}
	if err := a.revoked.add(key, id.User, until); err != nil {
		return fmt.Errorf("signing out user %s: %w", id.User, err)
	}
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
