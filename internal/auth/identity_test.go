package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeTokenReviewer knows a fixed set of tokens.
type fakeTokenReviewer struct {
	mu     sync.Mutex
	users  map[string]authenticationv1.UserInfo
	err    error
	calls  int
	tokens []string
}

func (f *fakeTokenReviewer) Create(_ context.Context, tr *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.tokens = append(f.tokens, tr.Spec.Token)
	if f.err != nil {
		return nil, f.err
	}
	out := tr.DeepCopy()
	if u, ok := f.users[tr.Spec.Token]; ok {
		out.Status.Authenticated = true
		out.Status.User = u
	}
	return out, nil
}

func (f *fakeTokenReviewer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

const (
	aliceToken = "sha256~alice-token-0123456789"
	bobToken   = "sha256~bob-token-0123456789"
)

func newReviewer() *fakeTokenReviewer {
	return &fakeTokenReviewer{users: map[string]authenticationv1.UserInfo{
		aliceToken: {Username: "alice", UID: "uid-alice", Groups: []string{"team-a", "system:authenticated:oauth", "system:authenticated"},
			Extra: map[string]authenticationv1.ExtraValue{scopesExtraKey: {"user:info", "user:check-access"}}},
		bobToken: {Username: "bob", Groups: []string{"system:authenticated"}},
	}}
}

func tokenRequest(headers ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	return r
}

func TestAuthenticate(t *testing.T) {
	tests := []struct {
		name     string
		bearer   bool
		headers  []string
		wantUser string
	}{
		{name: "token", headers: []string{DefaultTokenHeader, aliceToken}, wantUser: "alice"},
		{name: "token and matching user header", headers: []string{DefaultTokenHeader, aliceToken, DefaultUserHeader, "alice"}, wantUser: "alice"},
		{name: "bearer when accepted", bearer: true, headers: []string{"Authorization", "Bearer " + bobToken}, wantUser: "bob"},
		{name: "token header wins over bearer", bearer: true, headers: []string{DefaultTokenHeader, aliceToken, "Authorization", "Bearer " + bobToken}, wantUser: "alice"},
		{name: "forged groups header ignored", headers: []string{DefaultTokenHeader, bobToken, "X-Forwarded-Groups", "system:masters"}, wantUser: "bob"},
		{name: "no token", headers: []string{DefaultUserHeader, "alice"}},
		{name: "empty token", headers: []string{DefaultTokenHeader, ""}},
		{name: "unknown token", headers: []string{DefaultTokenHeader, "sha256~nobody"}},
		{name: "token twice", headers: []string{DefaultTokenHeader, aliceToken, DefaultTokenHeader, aliceToken}},
		{name: "oversized token", headers: []string{DefaultTokenHeader, strings.Repeat("a", MaxTokenLength+1)}},
		{name: "token with a space", headers: []string{DefaultTokenHeader, "abc def"}},
		{name: "token with a control character", headers: []string{DefaultTokenHeader, "abc\x01def"}},
		{name: "user header mismatch", headers: []string{DefaultTokenHeader, aliceToken, DefaultUserHeader, "bob"}},
		{name: "user header twice", headers: []string{DefaultTokenHeader, aliceToken, DefaultUserHeader, "alice", DefaultUserHeader, "alice"}},
		{name: "bearer not accepted by default", headers: []string{"Authorization", "Bearer " + bobToken}},
		{name: "basic auth refused", bearer: true, headers: []string{"Authorization", "Basic Ym9iOnB3"}},
		{name: "authorization twice", bearer: true, headers: []string{"Authorization", "Bearer " + bobToken, "Authorization", "Bearer " + bobToken}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := NewAuthenticator(newReviewer(), AuthenticatorOptions{UserHeader: DefaultUserHeader, AcceptBearer: tt.bearer, CacheTTL: time.Minute, Now: newFakeClock().Now})
			id, err := a.Authenticate(tokenRequest(tt.headers...))
			if tt.wantUser == "" {
				if !errors.Is(err, ErrUnauthenticated) {
					t.Fatalf("err = %v, want ErrUnauthenticated", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if id.User != tt.wantUser {
				t.Fatalf("user = %q, want %q", id.User, tt.wantUser)
			}
			if slices.Contains(id.Groups, "system:masters") {
				t.Fatal("groups taken from a header")
			}
		})
	}
}

func TestAuthenticateTakesTheReview(t *testing.T) {
	a := NewAuthenticator(newReviewer(), AuthenticatorOptions{CacheTTL: time.Minute})
	id, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken, "X-Forwarded-Groups", "admins"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"team-a", "system:authenticated:oauth", "system:authenticated"}
	if id.UID != "uid-alice" || !slices.Equal(id.Groups, want) || len(id.Extra[scopesExtraKey]) != 2 {
		t.Fatalf("identity = %+v, want the review's user, UID, groups (as returned) and extra", id)
	}
}

func TestAuthenticateReviewFailures(t *testing.T) {
	r := newReviewer()
	r.err = errors.New("api down")
	a := NewAuthenticator(r, AuthenticatorOptions{CacheTTL: time.Minute})
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); !errors.Is(err, ErrUnauthenticated) || strings.Contains(err.Error(), aliceToken) {
		t.Fatalf("err = %v", err)
	}
	// Failures are not cached.
	r.err = nil
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err != nil {
		t.Fatalf("failure was cached: %v", err)
	}

	// Too many groups.
	many := make([]string, MaxReviewGroups+1)
	for i := range many {
		many[i] = "g"
	}
	r.users["sha256~many"] = authenticationv1.UserInfo{Username: "many", Groups: many}
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, "sha256~many")); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("too many groups accepted: %v", err)
	}
}

func TestAuthenticateCache(t *testing.T) {
	clk := newFakeClock()
	r := newReviewer()
	a := NewAuthenticator(r, AuthenticatorOptions{UserHeader: DefaultUserHeader, CacheTTL: time.Minute, Now: clk.Now})
	for range 3 {
		if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err != nil {
			t.Fatal(err)
		}
	}
	if r.count() != 1 {
		t.Fatalf("reviews = %d, want 1", r.count())
	}
	// The user header is compared on cache hits too.
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken, DefaultUserHeader, "bob")); err == nil {
		t.Fatal("user header mismatch accepted from the cache")
	}
	// The cache is keyed by token, not by user.
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, bobToken)); err != nil || r.count() != 2 {
		t.Fatalf("second token: %v, reviews %d", err, r.count())
	}
	// A revoked token is noticed after the TTL.
	delete(r.users, aliceToken)
	clk.Advance(59 * time.Second)
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err != nil {
		t.Fatal("cached identity lost early")
	}
	clk.Advance(time.Second)
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err == nil {
		t.Fatal("revoked token accepted after the TTL")
	}

	// The token itself is not a cache key.
	a.cache.mu.Lock()
	for k := range a.cache.items {
		if strings.Contains(k, "token") {
			t.Errorf("cache key %q holds the token", k)
		}
	}
	a.cache.mu.Unlock()
}

func TestIdentityCacheTTLCapped(t *testing.T) {
	a := NewAuthenticator(newReviewer(), AuthenticatorOptions{CacheTTL: time.Hour})
	if a.opts.CacheTTL != MaxIdentityCacheTTL {
		t.Fatalf("TTL = %s, want the cap", a.opts.CacheTTL)
	}
}

func TestAuthenticateCancelledContext(t *testing.T) {
	block := make(chan struct{})
	a := NewAuthenticator(blockingReviewer{release: block}, AuthenticatorOptions{CacheTTL: time.Minute})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := tokenRequest(DefaultTokenHeader, aliceToken).WithContext(ctx)
	if _, err := a.Authenticate(r); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	close(block)
}

type blockingReviewer struct{ release chan struct{} }

func (b blockingReviewer) Create(ctx context.Context, tr *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return tr, nil
}

func TestIdentityKey(t *testing.T) {
	a := Identity{User: "alice", Groups: []string{"system:authenticated"}}
	b := Identity{User: "alice", Groups: []string{"admins", "system:authenticated"}}
	c := Identity{User: "alice", Groups: []string{"system:authenticated"}, Extra: map[string][]string{"k": {"v"}}}
	d := Identity{User: "alice", UID: "x", Groups: []string{"system:authenticated"}}
	keys := map[string]bool{a.Key(): true, b.Key(): true, c.Key(): true, d.Key(): true}
	if len(keys) != 4 {
		t.Fatal("identities differing in groups, extra or UID share a cache key")
	}
	reordered := Identity{User: "alice", Groups: []string{"system:authenticated", "admins"}}
	if b.Key() != reordered.Key() {
		t.Fatal("group order changes the key")
	}
}

func TestMiddleware(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	var got Identity
	a := NewAuthenticator(newReviewer(), AuthenticatorOptions{UserHeader: DefaultUserHeader, CacheTTL: time.Minute})
	h := a.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, _ = FromContext(r.Context())
	}), func(_ *http.Request, err error) { log.Info("refused", "reason", err.Error()) })

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(DefaultTokenHeader, aliceToken))
	if rec.Code != http.StatusOK || got.User != "alice" {
		t.Fatalf("code %d, user %q", rec.Code, got.User)
	}
	for name, headers := range map[string][]string{
		"missing":   {DefaultUserHeader, "alice"},
		"unknown":   {DefaultTokenHeader, "sha256~unknown-secret"},
		"mismatch":  {DefaultTokenHeader, aliceToken, DefaultUserHeader, "bob"},
		"duplicate": {DefaultTokenHeader, aliceToken, DefaultTokenHeader, bobToken},
	} {
		t.Run(name, func(t *testing.T) {
			got = Identity{}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tokenRequest(headers...))
			if rec.Code != http.StatusUnauthorized || got.User != "" {
				t.Fatalf("code = %d, user %q; want 401 without reaching the handler", rec.Code, got.User)
			}
			if rec.Body.String() != "unauthorized\n" {
				t.Fatalf("body %q must be plain and give no detail", rec.Body.String())
			}
		})
	}
	for _, secret := range []string{aliceToken, bobToken, "unknown-secret"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("log holds a token:\n%s", logs.String())
		}
	}
}

func TestSARExtraDropsScopes(t *testing.T) {
	id := Identity{Extra: map[string][]string{scopesExtraKey: {"user:info"}, "other": {"v"}}}
	extra := id.sarExtra()
	if _, ok := extra[scopesExtraKey]; ok || len(extra["other"]) != 1 {
		t.Fatalf("sarExtra = %v", extra)
	}
	if (Identity{Extra: map[string][]string{scopesExtraKey: {"x"}}}).sarExtra() != nil {
		t.Fatal("want nil extra when only scopes are present")
	}
}
