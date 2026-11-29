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
		objectName(t, aliceToken): {"clientName": "dra-gpu-portal", "userName": "alice", "expiresIn": int64(3 * 3600),
			"metadata": map[string]any{"name": objectName(t, aliceToken), "creationTimestamp": created.UTC().Format(time.RFC3339)}},
		objectName(t, bobToken): {"clientName": "dra-gpu-portal", "userName": "bob"},
	}}
	reviewer := newReviewer()
	a := NewAuthenticator(reviewer, AuthenticatorOptions{CacheTTL: time.Minute, OAuthClient: "dra-gpu-portal", Tokens: objs, Now: clk.Now})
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
	clk.Advance(2 * time.Second)
	if a.revoked.has(TokenKey(aliceToken)) {
		t.Error("the deny entry outlives the token")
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

func TestRevokedSetEviction(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	s := newRevokedSet(3, 16, clk.Now)
	until := clk.Now().Add(time.Hour)
	for i := range 5 {
		s.add(fmt.Sprint(i), fmt.Sprint("user-", i), until)
	}
	if s.len() != 3 {
		t.Fatalf("%d entries, want 3", s.len())
	}
	for i, want := range []bool{false, false, true, true, true} {
		if got := s.has(fmt.Sprint(i)); got != want {
			t.Errorf("entry %d held %v, want %v (the oldest go first)", i, got, want)
		}
	}
	// Adding a held key again moves it to the newest.
	s.add("2", "user-2", until)
	s.add("5", "user-5", until)
	if !s.has("2") || s.has("3") {
		t.Error("a re-added key was evicted before an older one")
	}
}

func TestRevokedSetFullDropsExpiredFirst(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	s := newRevokedSet(3, 16, clk.Now)
	s.add("old-live", "a", clk.Now().Add(time.Hour))
	s.add("expiring", "b", clk.Now().Add(time.Minute))
	s.add("live", "c", clk.Now().Add(time.Hour))
	clk.Advance(2 * time.Minute)
	s.add("new", "d", clk.Now().Add(time.Hour))
	for key, want := range map[string]bool{"old-live": true, "expiring": false, "live": true, "new": true} {
		if got := s.has(key); got != want {
			t.Errorf("%s held %v, want %v (the expired entry goes before the oldest live one)", key, got, want)
		}
	}
}

func TestRevokedSetPerUserCap(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	s := newRevokedSet(100, 3, clk.Now)
	until := clk.Now().Add(time.Hour)
	s.add("bob-1", "bob", until)
	for i := range 5 {
		s.add(fmt.Sprint("alice-", i), "alice", until)
	}
	for key, want := range map[string]bool{"alice-0": false, "alice-1": false, "alice-2": true, "alice-3": true, "alice-4": true, "bob-1": true} {
		if got := s.has(key); got != want {
			t.Errorf("%s held %v, want %v (a user's oldest goes past %d)", key, got, want, 3)
		}
	}
	if s.len() != 4 || len(s.users["alice"]) != 3 || len(s.users["bob"]) != 1 {
		t.Errorf("%d entries, alice %d, bob %d", s.len(), len(s.users["alice"]), len(s.users["bob"]))
	}
	// An entry dropped (expired) leaves the user's index too.
	clk.Advance(2 * time.Hour)
	for _, key := range []string{"alice-2", "alice-3", "alice-4", "bob-1"} {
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
