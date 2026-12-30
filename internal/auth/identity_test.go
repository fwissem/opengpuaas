package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
			// The scopes of a token the proxy forwards (DefaultRequiredScopes).
			Extra: map[string]authenticationv1.ExtraValue{scopesExtraKey: {"user:info", "user:check-access", "role:" + LabelerRole + ":*"}}},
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
	t.Parallel()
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
			t.Parallel()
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
	t.Parallel()
	a := NewAuthenticator(newReviewer(), AuthenticatorOptions{CacheTTL: time.Minute})
	id, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken, "X-Forwarded-Groups", "admins"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"team-a", "system:authenticated:oauth", "system:authenticated"}
	if id.UID != "uid-alice" || !slices.Equal(id.Groups, want) || len(id.Extra[scopesExtraKey]) != 3 {
		t.Fatalf("identity = %+v, want the review's user, UID, groups (as returned) and extra", id)
	}
}

func TestAuthenticateReviewFailures(t *testing.T) {
	t.Parallel()
	r := newReviewer()
	r.err = errors.New("api down")
	a := NewAuthenticator(r, AuthenticatorOptions{CacheTTL: time.Minute})
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnauthenticated) || strings.Contains(err.Error(), aliceToken) {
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
	t.Parallel()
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

	// The cache is keyed by the tokens' SHA-256, never by the tokens.
	want := map[string]bool{}
	for _, tok := range []string{aliceToken, bobToken} {
		sum := sha256.Sum256([]byte(tok))
		want[hex.EncodeToString(sum[:])] = true
	}
	a.cache.mu.Lock()
	defer a.cache.mu.Unlock()
	for k := range a.cache.items {
		if !want[k] || strings.Contains(k, aliceToken) || strings.Contains(k, bobToken) {
			t.Errorf("cache key %q is not a token hash", k)
		}
	}
	a.refused.mu.Lock()
	defer a.refused.mu.Unlock()
	for k := range a.refused.items {
		if !want[k] {
			t.Errorf("refused-cache key %q is not a token hash", k)
		}
	}
}

func TestIdentityCacheTTLCapped(t *testing.T) {
	t.Parallel()
	a := NewAuthenticator(newReviewer(), AuthenticatorOptions{CacheTTL: time.Hour})
	if a.opts.CacheTTL != MaxIdentityCacheTTL {
		t.Fatalf("TTL = %s, want the cap", a.opts.CacheTTL)
	}
}

func TestAuthenticateCancelledContext(t *testing.T) {
	t.Parallel()
	// An already cancelled request sends no review.
	r := newReviewer()
	a := NewAuthenticator(r, AuthenticatorOptions{CacheTTL: time.Minute})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken).WithContext(ctx)); !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want ErrUnavailable and context.Canceled", err)
	}
	if r.count() != 0 {
		t.Fatal("review sent for a cancelled request")
	}
}

// gatedReviewer holds each review until release is closed and reports the
// context it ran under.
type gatedReviewer struct {
	inner   *fakeTokenReviewer
	started chan context.Context
	release chan struct{}
}

func (g gatedReviewer) Create(ctx context.Context, tr *authenticationv1.TokenReview, o metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	g.started <- ctx
	<-g.release
	return g.inner.Create(ctx, tr, o)
}

func TestSharedReviewSurvivesCancelledWaiter(t *testing.T) {
	t.Parallel()
	inner := newReviewer()
	g := gatedReviewer{inner: inner, started: make(chan context.Context, 1), release: make(chan struct{})}
	a := NewAuthenticator(g, AuthenticatorOptions{CacheTTL: time.Minute, Timeout: time.Minute})

	first, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error)
	go func() {
		_, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken).WithContext(first))
		firstErr <- err
	}()
	reviewCtx := <-g.started
	second := make(chan Identity)
	go func() {
		id, _ := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken))
		second <- id
	}()

	cancel()
	if err := <-firstErr; !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: err = %v", err)
	}
	if reviewCtx.Err() != nil {
		t.Fatal("the shared review was cancelled with its first waiter")
	}
	close(g.release)
	if id := <-second; id.User != "alice" {
		t.Fatalf("other waiter got %+v", id)
	}
	// The result reached the cache: no further review.
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err != nil || inner.count() != 1 {
		t.Fatalf("cache not filled: %v, reviews %d", err, inner.count())
	}
}

// A caller that missed the cache while another review was finishing must
// not review again once that review has stored its result.
func TestLateWaiterDoesNotReviewAgain(t *testing.T) {
	t.Parallel()
	inner := newReviewer()
	a := NewAuthenticator(inner, AuthenticatorOptions{CacheTTL: time.Minute})
	var once sync.Once
	a.beforeFlight = func() {
		// The cache is empty here: another request's review completes now.
		once.Do(func() { a.cache.Set(TokenKey(aliceToken), Identity{User: "alice"}) })
	}
	id, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken))
	if err != nil || id.User != "alice" || inner.count() != 0 {
		t.Fatalf("id %+v, err %v, reviews %d; want alice from the cache, no review", id, err, inner.count())
	}
}

func TestLateWaiterHonoursRefusalAndRevocation(t *testing.T) {
	t.Parallel()
	inner := newReviewer()
	a := NewAuthenticator(inner, AuthenticatorOptions{CacheTTL: time.Minute})
	var onceA sync.Once
	a.beforeFlight = func() {
		onceA.Do(func() { a.refused.Set(TokenKey(aliceToken), struct{}{}) })
	}
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); !errors.Is(err, ErrUnauthenticated) || inner.count() != 0 {
		t.Fatalf("refused meanwhile: err %v, reviews %d", err, inner.count())
	}

	b := NewAuthenticator(newReviewer(), AuthenticatorOptions{CacheTTL: time.Minute})
	var onceB sync.Once
	b.beforeFlight = func() {
		onceB.Do(func() {
			b.cache.Set(TokenKey(aliceToken), Identity{User: "alice"})
			if err := b.revoked.add(TokenKey(aliceToken), "alice", time.Now().Add(time.Hour)); err != nil {
				t.Error(err)
			}
		})
	}
	if _, err := b.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked meanwhile: err %v", err)
	}
}

func TestRequiredScopes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		scopes []string // nil: no scopes extra (unscoped token)
		ok     bool
	}{
		{"matching set", []string{"user:info", "user:check-access"}, true},
		{"matching set, other order and repeated", []string{"user:check-access", "user:info", "user:info"}, true},
		{"subset", []string{"user:info"}, false},
		{"superset", []string{"user:info", "user:check-access", "user:full"}, false},
		{"other scope", []string{"user:full"}, false},
		{"empty scope list", []string{}, false},
		{"unscoped", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u := authenticationv1.UserInfo{Username: "alice", Groups: []string{"system:authenticated"}}
			if tt.scopes != nil {
				u.Extra = map[string]authenticationv1.ExtraValue{scopesExtraKey: tt.scopes}
			}
			r := &fakeTokenReviewer{users: map[string]authenticationv1.UserInfo{aliceToken: u}}
			a := NewAuthenticator(r, AuthenticatorOptions{CacheTTL: time.Minute,
				RequiredScopes: ParseScopes(" user:info , user:check-access ,")})
			_, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken))
			if tt.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tt.ok && !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("err = %v, want ErrUnauthenticated", err)
			}
		})
	}
}

// TestAlsoAcceptedScopes: with two sets exactly these two are accepted.
func TestAlsoAcceptedScopes(t *testing.T) {
	t.Parallel()
	today, more := ParseScopes(DefaultRequiredScopes), ParseScopes(PoolScopes)
	for _, tt := range []struct {
		name         string
		also, scopes []string
		ok           bool
	}{
		{"today's", more, today, true},
		{"with the pool scope", more, more, true},
		{"the pool scope in place of the labeler's", more, append(slices.Clone(today[:2]), more[3]), false},
		{"less than today's", more, today[:2], false},
		{"more than both", more, append(slices.Clone(more), "user:full"), false},
		{"another role", more, append(slices.Clone(today), "role:admin:*"), false},
		{"none", more, []string{}, false},
		{"no second set: today's", nil, today, true},
		{"no second set: with the pool scope", nil, more, false},
		{"no second set: none", nil, []string{}, false},
		{"an empty second set: none", []string{}, []string{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u := authenticationv1.UserInfo{Username: "alice", Groups: []string{"system:authenticated"}, Extra: map[string]authenticationv1.ExtraValue{scopesExtraKey: tt.scopes}}
			a := NewAuthenticator(&fakeTokenReviewer{users: map[string]authenticationv1.UserInfo{aliceToken: u}}, AuthenticatorOptions{CacheTTL: time.Minute, AlsoAcceptedScopes: tt.also})
			if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); (err == nil) != tt.ok || (err != nil && !errors.Is(err, ErrUnauthenticated)) {
				t.Errorf("%v, want accepted %v", err, tt.ok)
			}
		})
	}
}

func TestRefusedTokenCache(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	r := newReviewer()
	a := NewAuthenticator(r, AuthenticatorOptions{CacheTTL: time.Minute, Now: clk.Now})
	const unknown = "sha256~not-yet-valid"
	for range 3 {
		if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, unknown)); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("err = %v", err)
		}
	}
	if r.count() != 1 {
		t.Fatalf("reviews = %d, want 1 (refusal cached)", r.count())
	}
	r.mu.Lock()
	r.users[unknown] = authenticationv1.UserInfo{Username: "carol"}
	r.mu.Unlock()
	clk.Advance(RefusedTokenTTL - time.Second)
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, unknown)); err == nil {
		t.Fatal("refusal forgotten early")
	}
	clk.Advance(time.Second)
	if id, err := a.Authenticate(tokenRequest(DefaultTokenHeader, unknown)); err != nil || id.User != "carol" {
		t.Fatalf("refusal outlived its TTL: %v", err)
	}
	// Review errors are not remembered as refusals.
	r.mu.Lock()
	r.err = errors.New("api down")
	r.mu.Unlock()
	if _, err := a.AuthenticateFresh(tokenRequest(DefaultTokenHeader, bobToken)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	r.mu.Lock()
	r.err = nil
	r.mu.Unlock()
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, bobToken)); err != nil {
		t.Fatalf("a review error was cached as a refusal: %v", err)
	}
}

func TestAuthenticateFresh(t *testing.T) {
	t.Parallel()
	r := newReviewer()
	a := NewAuthenticator(r, AuthenticatorOptions{CacheTTL: time.Minute})
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	delete(r.users, aliceToken) // revoked
	r.mu.Unlock()
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err != nil {
		t.Fatal("cached identity not used")
	}
	if _, err := a.AuthenticateFresh(tokenRequest(DefaultTokenHeader, aliceToken)); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("fresh review read the cache: %v", err)
	}
	// The fresh refusal replaces the cached identity.
	if _, err := a.Authenticate(tokenRequest(DefaultTokenHeader, aliceToken)); err == nil {
		t.Fatal("fresh result not stored")
	}
	if r.count() != 2 {
		t.Fatalf("reviews = %d, want 2", r.count())
	}
}

// TestToken: Token gives the forwarded token only as the authenticator
// reads it (the header, checked), never something else of the request.
func TestToken(t *testing.T) {
	t.Parallel()
	a := NewAuthenticator(newReviewer(), AuthenticatorOptions{})
	if tok, err := a.Token(tokenRequest(DefaultTokenHeader, aliceToken, "Authorization", "Bearer "+bobToken)); err != nil || tok != aliceToken {
		t.Errorf("Token = %q, %v; want the header's token", tok, err)
	}
	for name, r := range map[string]*http.Request{
		"none":         tokenRequest(),
		"bearer only":  tokenRequest("Authorization", "Bearer "+bobToken),
		"twice":        tokenRequest(DefaultTokenHeader, aliceToken, DefaultTokenHeader, bobToken),
		"invalid char": tokenRequest(DefaultTokenHeader, "sha256~a b"),
	} {
		if tok, err := a.Token(r); !errors.Is(err, ErrUnauthenticated) || tok != "" {
			t.Errorf("%s: Token = %q, %v; want unauthenticated", name, tok, err)
		}
	}
}

func TestIdentityKey(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
			// serial: one handler and one captured identity shared by the rows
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
	t.Parallel()
	id := Identity{Extra: map[string][]string{scopesExtraKey: {"user:info"}, "other": {"v"}}}
	extra := id.sarExtra()
	if _, ok := extra[scopesExtraKey]; ok || len(extra["other"]) != 1 {
		t.Fatalf("sarExtra = %v", extra)
	}
	if (Identity{Extra: map[string][]string{scopesExtraKey: {"x"}}}).sarExtra() != nil {
		t.Fatal("want nil extra when only scopes are present")
	}
}

func TestMiddlewareUnavailable(t *testing.T) {
	t.Parallel()
	r := newReviewer()
	r.err = errors.New("timeout")
	a := NewAuthenticator(r, AuthenticatorOptions{CacheTTL: time.Minute})
	reached := false
	h := a.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tokenRequest(DefaultTokenHeader, aliceToken))
	if rec.Code != http.StatusServiceUnavailable || reached || rec.Body.String() != "service unavailable\n" {
		t.Fatalf("code %d body %q reached %v; want 503", rec.Code, rec.Body.String(), reached)
	}
}

// TestMayUseRole: a token without scopes has all of its user's rights. One with
// scopes has a role's only when it names that role, for every namespace, and
// nothing else: an empty list is a limit too, not the absence of one.
func TestMayUseRole(t *testing.T) {
	t.Parallel()
	const role = "role:" + PoolEditorRole + ":*"
	for _, tt := range []struct {
		name  string
		extra map[string][]string
		want  bool
	}{
		{"no extra: a full token", nil, true},
		{"other extra only: a full token", map[string][]string{"other": {"x"}}, true},
		{"the role", map[string][]string{scopesExtraKey: ParseScopes(PoolScopes)}, true},
		{"today's scopes", map[string][]string{scopesExtraKey: ParseScopes(DefaultRequiredScopes)}, false},
		{"empty list", map[string][]string{scopesExtraKey: {}}, false},
		{"nil list", map[string][]string{scopesExtraKey: nil}, false},
		{"empty scope", map[string][]string{scopesExtraKey: {""}}, false},
		{"one namespace", map[string][]string{scopesExtraKey: {"role:" + PoolEditorRole + ":default"}}, false},
		{"with escalation", map[string][]string{scopesExtraKey: {role + ":!"}}, false},
		{"longer name", map[string][]string{scopesExtraKey: {"role:" + PoolEditorRole + "s:*"}}, false},
		{"longer name in front", map[string][]string{scopesExtraKey: {"role:x" + PoolEditorRole + ":*"}}, false},
		{"other case", map[string][]string{scopesExtraKey: {strings.ToUpper(role)}}, false},
		{"all in one text", map[string][]string{scopesExtraKey: {PoolScopes}}, false},
		{"without the kind", map[string][]string{scopesExtraKey: {PoolEditorRole}}, false},
	} {
		if got := (Identity{User: "root", Extra: tt.extra}).MayUseRole(PoolEditorRole); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}
