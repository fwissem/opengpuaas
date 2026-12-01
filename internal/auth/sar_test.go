package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeSAR answers SubjectAccessReviews with a function and records them.
type fakeSAR struct {
	mu     sync.Mutex
	calls  []authorizationv1.SubjectAccessReviewSpec
	answer func(spec authorizationv1.SubjectAccessReviewSpec) (bool, error)
}

func (f *fakeSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	f.mu.Lock()
	f.calls = append(f.calls, sar.Spec)
	f.mu.Unlock()
	allowed, err := f.answer(sar.Spec)
	if err != nil {
		return nil, err
	}
	out := sar.DeepCopy()
	out.Status.Allowed = allowed
	out.Status.Denied = !allowed
	return out, nil
}

func (f *fakeSAR) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func sarCount(t *testing.T, result string) float64 {
	return counterValue(t, sarTotal.WithLabelValues(result))
}

var alice = Identity{User: "alice", Groups: []string{"system:authenticated", "team-a"}}

func TestCheckerResults(t *testing.T) {
	// serial: portal_sar_total package counter delta
	boom := errors.New("api down")
	f := &fakeSAR{answer: func(s authorizationv1.SubjectAccessReviewSpec) (bool, error) {
		switch s.ResourceAttributes.Namespace {
		case "allowed":
			return true, nil
		case "error":
			return false, boom
		}
		return false, nil
	}}
	c := NewChecker(f, time.Minute, time.Second, newFakeClock().Now)
	ctx := context.Background()

	before := map[string]float64{}
	for _, r := range []string{ResultAllowed, ResultDenied, ResultError} {
		before[r] = sarCount(t, r)
	}

	if ok, err := c.CanCreatePods(ctx, alice, "allowed"); !ok || err != nil {
		t.Fatalf("allowed: %v, %v", ok, err)
	}
	if ok, err := c.CanCreatePods(ctx, alice, "denied"); ok || err != nil {
		t.Fatalf("denied: %v, %v", ok, err)
	}
	if ok, err := c.CanCreatePods(ctx, alice, "error"); ok || !errors.Is(err, boom) {
		t.Fatalf("error: %v, %v (want false and the error)", ok, err)
	}

	for r, want := range map[string]float64{ResultAllowed: 1, ResultDenied: 1, ResultError: 1} {
		if got := sarCount(t, r) - before[r]; got != want {
			t.Errorf("portal_sar_total{result=%q} grew by %v, want %v", r, got, want)
		}
	}

	spec := f.calls[0]
	if spec.User != "alice" || !slices.Equal(spec.Groups, alice.Groups) {
		t.Errorf("review subject = %q %q", spec.User, spec.Groups)
	}
	ra := spec.ResourceAttributes
	if ra.Verb != "create" || ra.Group != "" || ra.Resource != "pods" || ra.Namespace != "allowed" || ra.Subresource != "" {
		t.Errorf("review attributes = %+v", *ra)
	}
}

func TestCheckerCache(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	allowed := true
	f := &fakeSAR{answer: func(authorizationv1.SubjectAccessReviewSpec) (bool, error) { return allowed, nil }}
	c := NewChecker(f, 30*time.Second, time.Second, clk.Now)
	ctx := context.Background()

	for range 3 {
		if ok, _ := c.CanCreatePods(ctx, alice, "ns"); !ok {
			t.Fatal("want allowed")
		}
	}
	if f.count() != 1 {
		t.Fatalf("reviews = %d, want 1 (cache hits)", f.count())
	}

	// Another namespace, another group set or another verb is a miss.
	other := Identity{User: "alice", Groups: []string{"system:authenticated"}}
	_, _ = c.CanCreatePods(ctx, alice, "ns2")
	_, _ = c.CanCreatePods(ctx, other, "ns")
	_, _ = c.Can(ctx, alice, "delete", "", "pods", "ns", "")
	if f.count() != 4 {
		t.Fatalf("reviews = %d, want 4", f.count())
	}

	// A denial is cached too, until the TTL runs out.
	clk.Advance(30 * time.Second)
	allowed = false
	if ok, _ := c.CanCreatePods(ctx, alice, "ns"); ok {
		t.Fatal("stale answer after TTL")
	}
	clk.Advance(10 * time.Second)
	allowed = true
	if ok, _ := c.CanCreatePods(ctx, alice, "ns"); ok {
		t.Fatal("cached denial not used within TTL")
	}
	if f.count() != 5 {
		t.Fatalf("reviews = %d, want 5", f.count())
	}
}

func TestCheckerErrorsNotCached(t *testing.T) {
	t.Parallel()
	fail := true
	f := &fakeSAR{answer: func(authorizationv1.SubjectAccessReviewSpec) (bool, error) {
		if fail {
			return false, errors.New("timeout")
		}
		return true, nil
	}}
	c := NewChecker(f, time.Minute, time.Second, newFakeClock().Now)
	if ok, err := c.CanCreatePods(context.Background(), alice, "ns"); ok || err == nil {
		t.Fatal("want denied with an error")
	}
	fail = false
	if ok, err := c.CanCreatePods(context.Background(), alice, "ns"); !ok || err != nil {
		t.Fatalf("error was cached: %v, %v", ok, err)
	}
}

// rbacRule is a simplified RBAC rule: "*" matches anything, and a
// subresource is matched as "resource/subresource", as RBAC does.
type rbacRule struct {
	group                    string
	verbs, groups, resources []string
}

func (r rbacRule) allows(spec authorizationv1.SubjectAccessReviewSpec) bool {
	ra := spec.ResourceAttributes
	match := func(list []string, v string) bool { return slices.Contains(list, "*") || slices.Contains(list, v) }
	resource := ra.Resource
	if ra.Subresource != "" {
		resource += "/" + ra.Subresource
	}
	return slices.Contains(spec.Groups, r.group) && match(r.verbs, ra.Verb) && match(r.groups, ra.Group) && match(r.resources, resource)
}

func TestIsAdmin(t *testing.T) {
	t.Parallel()
	rules := []rbacRule{
		// The opengpuaas-admin rule, as P5 ships it.
		{group: "portal-admins", verbs: []string{AdminVerb}, groups: []string{APIGroup}, resources: []string{AdminResource}},
		// cluster-admin.
		{group: "cluster-admins", verbs: []string{"*"}, groups: []string{"*"}, resources: []string{"*"}},
		// A read-only wildcard role.
		{group: "auditors", verbs: []string{"get", "list", "watch"}, groups: []string{"*"}, resources: []string{"*"}},
		// Full rights on the main resource only.
		{group: "editors", verbs: []string{"*"}, groups: []string{APIGroup}, resources: []string{"gpureservations"}},
	}
	f := &fakeSAR{answer: func(s authorizationv1.SubjectAccessReviewSpec) (bool, error) {
		if s.ResourceAttributes.Namespace != "" || s.ResourceAttributes.Name != "" {
			return false, nil
		}
		for _, r := range rules {
			if r.allows(s) {
				return true, nil
			}
		}
		return false, nil
	}}
	c := NewChecker(f, time.Minute, time.Second, newFakeClock().Now)
	for group, want := range map[string]bool{"portal-admins": true, "cluster-admins": true, "auditors": false, "editors": false, "team-a": false} {
		id := Identity{User: "u-" + group, Groups: []string{group, "system:authenticated"}}
		if got, err := c.IsAdmin(context.Background(), id); got != want || err != nil {
			t.Errorf("IsAdmin(%s) = %v, %v; want %v", group, got, err, want)
		}
	}
	ra := f.calls[0].ResourceAttributes
	if ra.Verb != "administer" || ra.Group != APIGroup || ra.Resource != "gpureservations" || ra.Subresource != "admin" {
		t.Fatalf("marker attributes = %+v", *ra)
	}
}

func TestCheckerSendsUIDAndExtraWithoutScopes(t *testing.T) {
	t.Parallel()
	f := &fakeSAR{answer: func(authorizationv1.SubjectAccessReviewSpec) (bool, error) { return true, nil }}
	c := NewChecker(f, time.Minute, time.Second, nil)
	id := Identity{User: "alice", UID: "u1", Groups: []string{"system:authenticated"},
		Extra: map[string][]string{scopesExtraKey: {"user:info"}, "authentication.kubernetes.io/credential-id": {"c1"}}}
	if _, err := c.CanCreatePods(context.Background(), id, "ns"); err != nil {
		t.Fatal(err)
	}
	s := f.calls[0]
	if s.UID != "u1" || len(s.Extra) != 1 || len(s.Extra["authentication.kubernetes.io/credential-id"]) != 1 {
		t.Fatalf("review spec = %+v", s)
	}
}

func TestCanFresh(t *testing.T) {
	t.Parallel()
	allowed := true
	f := &fakeSAR{answer: func(authorizationv1.SubjectAccessReviewSpec) (bool, error) { return allowed, nil }}
	c := NewChecker(f, time.Minute, time.Second, newFakeClock().Now)
	ctx := context.Background()
	if ok, _ := c.CanCreatePods(ctx, alice, "ns"); !ok {
		t.Fatal("want allowed")
	}
	allowed = false
	if ok, _ := c.CanCreatePods(ctx, alice, "ns"); !ok {
		t.Fatal("cached answer not used")
	}
	if ok, _ := c.CanCreatePodsFresh(ctx, alice, "ns"); ok {
		t.Fatal("fresh check read the cache")
	}
	// The fresh answer is stored.
	if ok, _ := c.CanCreatePods(ctx, alice, "ns"); ok {
		t.Fatal("fresh answer not stored")
	}
	if f.count() != 2 {
		t.Fatalf("reviews = %d, want 2", f.count())
	}
}

// gatedSAR allows everything once release is closed, ignoring its context.
type gatedSAR struct {
	started chan struct{}
	release chan struct{}
	calls   chan context.Context
}

func (g *gatedSAR) Create(ctx context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	g.calls <- ctx
	g.started <- struct{}{}
	<-g.release
	out := sar.DeepCopy()
	out.Status.Allowed = true
	return out, nil
}

func TestSharedCheckSurvivesCancelledCaller(t *testing.T) {
	t.Parallel()
	g := &gatedSAR{started: make(chan struct{}, 1), release: make(chan struct{}), calls: make(chan context.Context, 1)}
	c := NewChecker(g, time.Minute, time.Minute, nil)

	first, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error)
	go func() {
		_, err := c.CanCreatePods(first, alice, "ns")
		firstErr <- err
	}()
	<-g.started
	reviewCtx := <-g.calls

	second := make(chan bool)
	go func() {
		ok, _ := c.CanCreatePods(context.Background(), alice, "ns")
		second <- ok
	}()

	cancel()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: err = %v", err)
	}
	if reviewCtx.Err() != nil {
		t.Fatal("the shared review was cancelled with its first caller")
	}
	close(g.release)
	if !<-second {
		t.Fatal("the other caller did not get the shared answer")
	}

	// An already cancelled context sends no review.
	done, cancelDone := context.WithCancel(context.Background())
	cancelDone()
	if _, err := c.CanCreatePods(done, alice, "other"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-g.calls:
		t.Fatal("review sent for a cancelled context")
	default:
	}
}

// A caller that missed the cache while another review was finishing must not
// review again once that review has stored its answer.
func TestLateCheckDoesNotReviewAgain(t *testing.T) {
	t.Parallel()
	f := &fakeSAR{answer: func(authorizationv1.SubjectAccessReviewSpec) (bool, error) { return false, nil }}
	c := NewChecker(f, time.Minute, time.Second, newFakeClock().Now)
	var once sync.Once
	c.beforeFlight = func() {
		once.Do(func() {
			key := alice.Key() + "\x00" + strings.Join([]string{"get", "", "pods", "", "ns", ""}, "\x00")
			c.cache.Set(key, true)
		})
	}
	allowed, err := c.Can(context.Background(), alice, "get", "", "pods", "ns", "")
	if err != nil || !allowed || f.count() != 0 {
		t.Fatalf("allowed %v, err %v, reviews %d; want the cached true and no review", allowed, err, f.count())
	}
}
