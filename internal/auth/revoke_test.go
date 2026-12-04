package auth

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestRevoke(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	created := clk.Now().Add(-time.Hour)
	objs := &fakeTokenObjects{objects: map[string]map[string]any{
		objectName(t, aliceToken): {"clientName": "opengpuaas", "userName": "alice", "expiresIn": int64(3 * 3600),
			"metadata": map[string]any{"name": objectName(t, aliceToken), "creationTimestamp": created.UTC().Format(time.RFC3339)}},
		objectName(t, bobToken): {"clientName": "opengpuaas", "userName": "bob"},
	}}
	reviewer := newReviewer()
	a := NewAuthenticator(reviewer, AuthenticatorOptions{CacheTTL: time.Minute, OAuthClient: "opengpuaas", Tokens: objs, Now: clk.Now})
	ids := map[string]Identity{}
	for _, tok := range []string{aliceToken, bobToken} {
		id, err := a.AuthenticateFresh(tokenRequest(DefaultTokenHeader, tok))
		if err != nil {
			t.Fatal(err)
		}
		ids[tok] = id
	}
	if err := a.Revoke(tokenRequest(DefaultTokenHeader, aliceToken), ids[aliceToken]); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.cache.Get(TokenKey(aliceToken)); ok {
		t.Error("the signed-out token's identity is still cached")
	}
	// An identity cached again (a review that was in flight) changes nothing:
	// the deny set is read first.
	a.cache.Set(TokenKey(aliceToken), ids[aliceToken])
	reviews := reviewer.count()
	for name, auth := range map[string]func() error{
		"cached": func() error { _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); return err },
		"fresh":  func() error { _, err := a.AuthenticateFresh(tokenRequest(DefaultTokenHeader, aliceToken)); return err },
	} {
		if err := auth(); !errors.Is(err, ErrUnauthenticated) || errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: a signed-out token: %v, want a refusal", name, err)
		}
	}
	if reviewer.count() != reviews {
		t.Error("a signed-out token was reviewed again")
	}
	// Another user's token is unaffected.
	if id, err := a.Authenticate(tokenRequest(DefaultTokenHeader, bobToken)); err != nil || id.User != "bob" {
		t.Errorf("bob after alice's sign-out: %v %v", id.User, err)
	}
	// Refused until the token's own expiry (created an hour ago, 3h life).
	clk.Advance(2*time.Hour - time.Second)
	if !a.revoked.has(TokenKey(aliceToken)) {
		t.Error("the deny entry ended before the token's expiry")
	}
	// A margin past the expiry, for the API server's clock running behind.
	clk.Advance(2 * time.Second)
	if !a.revoked.has(TokenKey(aliceToken)) {
		t.Error("the deny entry ended at the token's expiry, with no margin for clock skew")
	}
	clk.Advance(5 * time.Minute)
	if a.revoked.has(TokenKey(aliceToken)) {
		t.Error("the deny entry outlives the token and its margin")
	}

	// Without a known expiry (bob's object has none): RevokedUnknownExpiry.
	if err := a.Revoke(tokenRequest(DefaultTokenHeader, bobToken), ids[bobToken]); err != nil {
		t.Fatal(err)
	}
	clk.Advance(RevokedUnknownExpiry - time.Second)
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, bobToken)); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("bob within %s of his sign-out: %v", RevokedUnknownExpiry, err)
	}
	clk.Advance(2 * time.Second)
	if a.revoked.has(TokenKey(bobToken)) {
		t.Errorf("bob's deny entry outlives %s", RevokedUnknownExpiry)
	}

	// A request without a token revokes nothing.
	if err := a.Revoke(tokenRequest(), Identity{User: "alice"}); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("Revoke without a token: %v", err)
	}
}

// TestRevokedSetKeepsEveryLiveSignOut (F13): a user who signs out 17 tokens
// within their life, one more than the per-user cap of 0.2.0's first
// candidate, keeps every one refused until its own expiry.
func TestRevokedSetKeepsEveryLiveSignOut(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	s := newRevokedSet(MaxRevokedTokens, MaxRevokedPerUser, clk.Now)
	const n = 17
	for i := range n {
		mustAdd(t, s, fmt.Sprint("alice-", i), "alice", clk.Now().Add(8*time.Hour))
		clk.Advance(time.Minute)
	}
	for i := range n {
		if !s.has(fmt.Sprint("alice-", i)) {
			t.Errorf("signed-out token %d of %d is accepted again before its expiry", i, n)
		}
	}
	clk.Advance(8 * time.Hour)
	for i := range n {
		if s.has(fmt.Sprint("alice-", i)) {
			t.Errorf("token %d is refused after its expiry", i)
		}
	}
}

// mustAdd adds key to s and fails the test if it is refused.
func mustAdd(t *testing.T, s *revokedSet, key, user string, until time.Time) {
	t.Helper()
	if err := s.add(key, user, until); err != nil {
		t.Fatalf("add %s: %v", key, err)
	}
}

// TestRevokedSetFullRefusesRatherThanEvicts (F13): a set full of live
// entries refuses a further one and drops none; a held key added again keeps
// its entry; an expired entry makes room.
func TestRevokedSetFullRefusesRatherThanEvicts(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	s := newRevokedSet(3, 16, clk.Now)
	until := clk.Now().Add(time.Hour)
	for i := range 3 {
		mustAdd(t, s, fmt.Sprint(i), fmt.Sprint("user-", i), until)
	}
	for i := 3; i < 5; i++ {
		if err := s.add(fmt.Sprint(i), fmt.Sprint("user-", i), until); !errors.Is(err, ErrRevokedListFull) {
			t.Errorf("add %d to a full set: %v, want ErrRevokedListFull", i, err)
		}
	}
	for i, want := range []bool{true, true, true, false, false} {
		if got := s.has(fmt.Sprint(i)); got != want {
			t.Errorf("entry %d held %v, want %v (a live entry is never dropped)", i, got, want)
		}
	}
	// A held key added again is no new entry, and keeps the later expiry.
	mustAdd(t, s, "2", "user-2", until.Add(time.Hour))
	clk.Advance(time.Hour)
	if !s.has("2") || s.has("0") {
		t.Error("a re-added key lost its later expiry, or an expired entry is still held")
	}
	mustAdd(t, s, "5", "user-5", clk.Now().Add(time.Hour))
}

func TestRevokedSetFullDropsExpiredFirst(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	s := newRevokedSet(3, 16, clk.Now)
	mustAdd(t, s, "old-live", "a", clk.Now().Add(time.Hour))
	mustAdd(t, s, "expiring", "b", clk.Now().Add(time.Minute))
	mustAdd(t, s, "live", "c", clk.Now().Add(time.Hour))
	clk.Advance(2 * time.Minute)
	mustAdd(t, s, "new", "d", clk.Now().Add(time.Hour))
	for key, want := range map[string]bool{"old-live": true, "expiring": false, "live": true, "new": true} {
		if got := s.has(key); got != want {
			t.Errorf("%s held %v, want %v (the expired entry goes, never a live one)", key, got, want)
		}
	}
}

// TestRevokedSetFullScansOnlyWhenOneCanHaveExpired: a full set remembers the
// earliest expiry of its entries and refuses at once until then; at that time
// the expired entry makes room.
func TestRevokedSetFullScansOnlyWhenOneCanHaveExpired(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	s := newRevokedSet(3, 16, clk.Now)
	for i, d := range []time.Duration{3 * time.Hour, time.Hour, 2 * time.Hour} {
		mustAdd(t, s, fmt.Sprint(i), fmt.Sprint("user-", i), clk.Now().Add(d))
	}
	if err := s.add("x", "user-x", clk.Now().Add(time.Hour)); !errors.Is(err, ErrRevokedListFull) {
		t.Fatalf("add to a full set: %v", err)
	}
	if want := clk.Now().Add(time.Hour); !s.earliest.Equal(want) {
		t.Errorf("earliest %v, want %v", s.earliest, want)
	}
	clk.Advance(time.Hour)
	mustAdd(t, s, "y", "user-y", clk.Now().Add(time.Hour))
	if s.has("1") || !s.has("0") || !s.has("y") {
		t.Error("the entry expired first did not make room for the new one")
	}
}

// TestRevokedSetPerUserCap (F13): past perUser live entries, the user's
// further sign-out is refused and none of their entries goes; another user is
// not affected; the user's expired entries make room.
func TestRevokedSetPerUserCap(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	s := newRevokedSet(100, 3, clk.Now)
	until := clk.Now().Add(time.Hour)
	mustAdd(t, s, "bob-1", "bob", until)
	for i := range 5 {
		err := s.add(fmt.Sprint("alice-", i), "alice", until)
		if want := i >= 3; errors.Is(err, ErrRevokedUserFull) != want {
			t.Errorf("alice's sign-out %d: %v, want refused %v", i, err, want)
		}
	}
	for key, want := range map[string]bool{"alice-0": true, "alice-1": true, "alice-2": true, "alice-3": false, "alice-4": false, "bob-1": true} {
		if got := s.has(key); got != want {
			t.Errorf("%s held %v, want %v (a user's live entries stay past %d)", key, got, want, 3)
		}
	}
	if s.len() != 4 || len(s.users["alice"]) != 3 || len(s.users["bob"]) != 1 {
		t.Errorf("%d entries, alice %d, bob %d", s.len(), len(s.users["alice"]), len(s.users["bob"]))
	}
	// The user's expired entries make room for a new one.
	clk.Advance(2 * time.Hour)
	mustAdd(t, s, "alice-5", "alice", clk.Now().Add(time.Hour))
	if s.has("alice-0") || !s.has("alice-5") || len(s.users["alice"]) != 1 {
		t.Errorf("after alice's expiry: alice-5 held %v, alice %d entries", s.has("alice-5"), len(s.users["alice"]))
	}
	// An entry dropped (expired) leaves the user's index too.
	clk.Advance(2 * time.Hour)
	for _, key := range []string{"alice-5", "bob-1"} {
		s.has(key)
	}
	if s.len() != 0 || len(s.users) != 0 {
		t.Errorf("after expiry: %d entries, %d users", s.len(), len(s.users))
	}
	// Guards against a cap that is not positive.
	d := newRevokedSet(0, -1, nil)
	if d.max != MaxRevokedTokens || d.perUser != MaxRevokedPerUser {
		t.Errorf("defaults %d, %d", d.max, d.perUser)
	}
}
