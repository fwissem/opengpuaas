package metricsauth

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	readerToken  = "sha256~reader"
	nobodyToken  = "sha256~nobody"
	readerSA     = "system:serviceaccount:openshift-monitoring:prometheus-k8s"
	nobodySA     = "system:serviceaccount:my-namespace:default"
	scopedToken  = "sha256~scoped"
	scopedUser   = "alice"
	scopesExtra  = "scopes.authorization.openshift.io"
	metricsPath  = "/metrics"
	metricsReply = "dra_gpu_portal_example 1\n"
)

// fakeReviews answers TokenReviews from a token table and
// SubjectAccessReviews from a set of users allowed to get /metrics.
type fakeReviews struct {
	mu      sync.Mutex
	users   map[string]authenticationv1.UserInfo
	allowed map[string]bool
	err     error
	tokens  int
	sars    []authorizationv1.SubjectAccessReviewSpec
}

func newFake() *fakeReviews {
	return &fakeReviews{
		users: map[string]authenticationv1.UserInfo{
			readerToken: {Username: readerSA, UID: "u1", Groups: []string{"system:serviceaccounts", "system:authenticated"}},
			nobodyToken: {Username: nobodySA, UID: "u2", Groups: []string{"system:authenticated"}},
			scopedToken: {Username: scopedUser, Groups: []string{"system:authenticated"},
				Extra: map[string]authenticationv1.ExtraValue{scopesExtra: {"user:info"}}},
		},
		allowed: map[string]bool{readerSA: true},
	}
}

type tokenReviews struct{ f *fakeReviews }

func (t tokenReviews) Create(_ context.Context, tr *authenticationv1.TokenReview, _ metav1.CreateOptions) (*authenticationv1.TokenReview, error) {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	t.f.tokens++
	if t.f.err != nil {
		return nil, t.f.err
	}
	out := tr.DeepCopy()
	if u, ok := t.f.users[tr.Spec.Token]; ok {
		out.Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: u}
	}
	return out, nil
}

type accessReviews struct{ f *fakeReviews }

func (a accessReviews) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	a.f.mu.Lock()
	defer a.f.mu.Unlock()
	a.f.sars = append(a.f.sars, sar.Spec)
	if a.f.err != nil {
		return nil, a.f.err
	}
	out := sar.DeepCopy()
	nr := sar.Spec.NonResourceAttributes
	// Scoped tokens are never allowed, as OpenShift's scope authorizer would
	// deny a user:info token any URL but its own.
	_, scoped := sar.Spec.Extra[scopesExtra]
	out.Status.Allowed = nr != nil && sar.Spec.ResourceAttributes == nil && nr.Path == metricsPath && nr.Verb == "get" &&
		a.f.allowed[sar.Spec.User] && !scoped
	return out, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newGuard(f *fakeReviews, c *clock) http.Handler {
	g := New(tokenReviews{f}, accessReviews{f}, Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    c.now,
	})
	return g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, metricsReply)
	}))
}

func do(h http.Handler, method, path string, auth ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	for _, a := range auth {
		r.Header.Add("Authorization", a)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestGuard(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		method string
		auth   []string
		want   int
	}{
		{"no token", http.MethodGet, nil, http.StatusUnauthorized},
		{"basic auth", http.MethodGet, []string{"Basic dXNlcjpwYXNz"}, http.StatusUnauthorized},
		{"empty bearer", http.MethodGet, []string{"Bearer "}, http.StatusUnauthorized},
		{"bad characters", http.MethodGet, []string{"Bearer a\"b"}, http.StatusUnauthorized},
		{"two headers", http.MethodGet, []string{"Bearer " + readerToken, "Bearer " + readerToken}, http.StatusUnauthorized},
		{"too long", http.MethodGet, []string{"Bearer " + strings.Repeat("a", 9000)}, http.StatusUnauthorized},
		{"unknown token", http.MethodGet, []string{"Bearer sha256~unknown"}, http.StatusUnauthorized},
		{"token without the right", http.MethodGet, []string{"Bearer " + nobodyToken}, http.StatusForbidden},
		{"scoped token", http.MethodGet, []string{"Bearer " + scopedToken}, http.StatusForbidden},
		{"reader", http.MethodGet, []string{"Bearer " + readerToken}, http.StatusOK},
		{"reader, lower-case scheme", http.MethodGet, []string{"bearer " + readerToken}, http.StatusOK},
		{"reader, HEAD", http.MethodHead, []string{"Bearer " + readerToken}, http.StatusOK},
		{"reader, POST", http.MethodPost, []string{"Bearer " + readerToken}, http.StatusForbidden},
		{"no token, POST", http.MethodPost, nil, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := do(newGuard(newFake(), &clock{time.Unix(0, 0)}), tc.method, metricsPath, tc.auth...)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d", w.Code, tc.want)
			}
			body := w.Body.String()
			if tc.want != http.StatusOK && strings.Contains(body, "dra_gpu_portal") {
				t.Errorf("refused request got the metrics: %q", body)
			}
			if tc.want == http.StatusOK && tc.method == http.MethodGet && body != metricsReply {
				t.Errorf("body %q, want the metrics", body)
			}
			if strings.Contains(body, "sha256~") {
				t.Errorf("the answer repeats the token: %q", body)
			}
		})
	}
}

// TestGuardAsksForNonResourceGet checks the review: verb get on the
// request's path, the reviewed user, groups and extra (scopes included).
func TestGuardAsksForNonResourceGet(t *testing.T) {
	t.Parallel()
	f := newFake()
	h := newGuard(f, &clock{time.Unix(0, 0)})
	do(h, http.MethodGet, metricsPath, "Bearer "+readerToken)
	do(h, http.MethodGet, metricsPath, "Bearer "+scopedToken)
	if len(f.sars) != 2 {
		t.Fatalf("%d access reviews, want 2", len(f.sars))
	}
	s := f.sars[0]
	if s.ResourceAttributes != nil || s.NonResourceAttributes == nil || s.NonResourceAttributes.Path != metricsPath || s.NonResourceAttributes.Verb != "get" {
		t.Errorf("review %+v, want non-resource get %s", s, metricsPath)
	}
	if s.User != readerSA || s.UID != "u1" || len(s.Groups) != 2 {
		t.Errorf("review subject %q %q %v, want the reviewed identity", s.User, s.UID, s.Groups)
	}
	if got := f.sars[1].Extra[scopesExtra]; len(got) != 1 || got[0] != "user:info" {
		t.Errorf("scoped review extra %v, want the token's scopes", f.sars[1].Extra)
	}
}

func TestGuardCaches(t *testing.T) {
	t.Parallel()
	f := newFake()
	c := &clock{time.Unix(0, 0)}
	h := newGuard(f, c)
	for range 3 {
		if w := do(h, http.MethodGet, metricsPath, "Bearer "+readerToken); w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
		if w := do(h, http.MethodGet, metricsPath, "Bearer sha256~unknown"); w.Code != http.StatusUnauthorized {
			t.Fatalf("status %d", w.Code)
		}
	}
	if f.tokens != 2 || len(f.sars) != 1 {
		t.Errorf("%d token reviews and %d access reviews within the TTL, want 2 and 1", f.tokens, len(f.sars))
	}
	// A right revoked is seen after the TTL.
	f.allowed[readerSA] = false
	c.t = c.t.Add(DefaultCacheTTL)
	if w := do(h, http.MethodGet, metricsPath, "Bearer "+readerToken); w.Code != http.StatusForbidden {
		t.Errorf("after the TTL with the right revoked: status %d, want 403", w.Code)
	}
}

func TestGuardUnavailable(t *testing.T) {
	t.Parallel()
	f := newFake()
	f.err = errors.New("API server down")
	h := newGuard(f, &clock{time.Unix(0, 0)})
	w := do(h, http.MethodGet, metricsPath, "Bearer "+readerToken)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", w.Code)
	}
	if strings.Contains(w.Body.String(), "down") {
		t.Errorf("the body tells the cause: %q", w.Body.String())
	}
	// Errors are not cached: once the API server is back, the token works.
	f.err = nil
	if w := do(h, http.MethodGet, metricsPath, "Bearer "+readerToken); w.Code != http.StatusOK {
		t.Errorf("status %d after recovery, want 200", w.Code)
	}
}

func TestCacheTTLCapped(t *testing.T) {
	t.Parallel()
	f := newFake()
	c := &clock{time.Unix(0, 0)}
	g := New(tokenReviews{f}, accessReviews{f}, Options{CacheTTL: time.Hour, Now: c.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	h := g.Wrap(http.NotFoundHandler())
	do(h, http.MethodGet, metricsPath, "Bearer "+readerToken)
	c.t = c.t.Add(MaxCacheTTL)
	do(h, http.MethodGet, metricsPath, "Bearer "+readerToken)
	if f.tokens != 2 {
		t.Errorf("%d token reviews, want 2: the TTL must be capped at %s", f.tokens, MaxCacheTTL)
	}
}
