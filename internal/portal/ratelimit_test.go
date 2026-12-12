package portal

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// validAssign posts an Assign form that reaches the API (a create).
func validAssign(t *testing.T, s testServer, user string) int {
	t.Helper()
	return s.postForm(t, routeAssign, user, assignForm("team-b", "pool-a", "80Gi", "1h", ""), true).Code
}

// invalidAssign posts an Assign form the portal refuses (422) before any
// write.
func invalidAssign(t *testing.T, s testServer, user string) int {
	t.Helper()
	return s.postForm(t, routeAssign, user, assignForm("team-b", "pool-z", "80Gi", "1h", ""), true).Code
}

// F8: a request the portal refuses before any write (validation, refused
// values) does not use the budget of writes, so a person fixing typos is not
// locked out.
func TestRefusedPostsDoNotUseTheWriteBudget(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for i := range 3 * WriteRateLimit {
		if code := invalidAssign(t, s, "alice"); code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid post %d: %d, want 422", i+1, code)
		}
	}
	if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
		t.Fatalf("valid post after the invalid ones: %d, want 303", code)
	}
	if n := len(s.kube.created); n != 1 {
		t.Fatalf("%d reservations created, want 1", n)
	}
}

// The protection stays for real writes: WriteRateLimit creates in a minute
// reach the API, the next is 429, and refused posts in between give no token
// back for it.
func TestValidWritesStillHitTheWriteLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for i := range WriteRateLimit {
		if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
			t.Fatalf("write %d: %d, want 303", i+1, code)
		}
		if code := invalidAssign(t, s, "alice"); code == http.StatusTooManyRequests && i < WriteRateLimit-1 {
			t.Fatalf("refused post after write %d: 429", i+1)
		}
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "80Gi", "1h", ""), true)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("write %d: %d, want 429 with Retry-After", WriteRateLimit+1, rec.Code)
	}
	if n := len(s.kube.created); n != WriteRateLimit {
		t.Fatalf("%d reservations created, want %d", n, WriteRateLimit)
	}
	// Another identity has its own budget.
	if code := validAssign(t, s, "root"); code == http.StatusTooManyRequests {
		t.Fatal("root limited by alice's writes")
	}
}

// A burst of concurrent writes cannot pass the limit: the token is taken
// before the handler runs, and only given back to a request that wrote
// nothing.
func TestConcurrentWritesCannotPassTheLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	var wg sync.WaitGroup
	var limited atomic.Int32
	for range 4 * WriteRateLimit {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if validAssign(t, s, "alice") == http.StatusTooManyRequests {
				limited.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := len(s.kube.created); n != WriteRateLimit {
		t.Fatalf("%d reservations created by a burst of %d, want %d (%d refused with 429)", n, 4*WriteRateLimit, WriteRateLimit, limited.Load())
	}
}

// A request that fails its CSRF check never reaches the handler, so it
// takes nothing from the budget of the person it claims to be.
func TestRefusedBeforeTheHandlerTakesNoBudget(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for range 2 * WriteRateLimit {
		s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "80Gi", "1h", ""), false)
	}
	for i := range WriteRateLimit {
		if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
			t.Fatalf("write %d: %d, want 303", i+1, code)
		}
	}
}

func TestRateLimiterRefundIsCapped(t *testing.T) {
	t.Parallel()
	l := newRateLimiter(2, WriteRateWindow, 4, newFakeClock().Now)
	l.refund("absent") // no bucket: nothing happens
	if !l.allow("k") {
		t.Fatal("first token refused")
	}
	l.refund("k")
	l.refund("k")
	for i := range 2 {
		if !l.allow("k") {
			t.Fatalf("token %d refused after the refunds", i+1)
		}
	}
	if l.allow("k") {
		t.Fatal("a refund went past the limit of 2")
	}
}

// F8 review: a refused post wrote nothing, so it expires no cache either: a
// person cannot make the portal re-list the cluster by posting refused forms.
func TestRefusedPostExpiresNoCache(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	built := func() bool {
		inv := s.srv.inventory
		inv.mu.Lock()
		defer inv.mu.Unlock()
		return !inv.built.IsZero()
	}
	s.do(http.MethodGet, routeInventory, "root")
	if !built() {
		t.Fatal("the inventory page left no cached view")
	}
	if code := invalidAssign(t, s, "alice"); code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid post: %d", code)
	}
	if !built() {
		t.Fatal("a post refused before any write expired the inventory cache")
	}
	if code := validAssign(t, s, "alice"); code != http.StatusSeeOther || built() {
		t.Fatalf("a write must expire it: %d, built %v", code, built())
	}
}

// Every write the portal makes marks its request before the call, so a write
// the API refuses still counts.
func TestEveryWritePathMarksTheRequest(t *testing.T) {
	t.Parallel()
	denied := apierrors.NewForbidden(gaResource, "x", errors.New("denied"))
	fk := newFakeKube()
	fk.createErr, fk.deleteErr, fk.patchErr, fk.updateErr = denied, denied, denied, denied
	kube := markingKube{Kube: fk}
	s := newTestServer(t)
	s.srv.SetNamespacePatcher(func(context.Context, string, string, []byte) error { return denied })
	s.srv.SetInstallObjectClient(&fakeInstall{patchErr: denied})
	obj := &v1alpha1.GPUReservation{}
	for name, call := range map[string]func(context.Context) error{
		"Create": func(ctx context.Context) error { return kube.Create(ctx, obj) },
		"Update": func(ctx context.Context) error { return kube.Update(ctx, obj) },
		"Patch":  func(ctx context.Context) error { return kube.Patch(ctx, obj, client.MergeFrom(obj)) },
		"Delete": func(ctx context.Context) error { return kube.Delete(ctx, obj) },
		"namespace patch": func(ctx context.Context) error {
			return s.srv.patchNamespace(ctx, "tok", "team-b", nil)
		},
		"install object patch": func(ctx context.Context) error {
			return s.srv.installObject.Patch(ctx, "tok", nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mark := &writeMark{}
			ctx := context.WithValue(context.Background(), writeMarkKey{}, mark)
			if err := call(ctx); err == nil {
				t.Fatal("the fake API did not refuse")
			}
			if !mark.wrote.Load() {
				t.Fatal("the write did not mark its request")
			}
		})
	}
}

// A write the API refuses (4xx or 5xx) keeps its token: the limit holds.
func TestRefusedByTheAPIKeepsTheToken(t *testing.T) {
	t.Parallel()
	for name, err := range map[string]error{
		"forbidden":      apierrors.NewForbidden(gaResource, "x", errors.New("denied")),
		"already exists": apierrors.NewAlreadyExists(gaResource, "x"),
		"server error":   apierrors.NewInternalError(errors.New("down")),
	} {
		t.Run("create "+name, func(t *testing.T) {
			s := newTestServer(t)
			s.kube.createErr = err
			for i := range WriteRateLimit {
				if code := validAssign(t, s, "alice"); code == http.StatusTooManyRequests || code == http.StatusSeeOther {
					t.Fatalf("write %d: %d", i+1, code)
				}
			}
			if code := validAssign(t, s, "alice"); code != http.StatusTooManyRequests {
				t.Fatalf("write %d: %d, want 429", WriteRateLimit+1, code)
			}
		})
	}
	t.Run("release forbidden", func(t *testing.T) {
		s := newTestServer(t)
		long := idleAssignment(s, "team-b", "long")
		s.kube.deleteErr = apierrors.NewForbidden(gaResource, "long", errors.New("denied"))
		path := "/namespaces/team-b/assignments/long/release"
		for i := range WriteRateLimit {
			if code := s.postForm(t, path, "alice", releaseForm(long), true).Code; code != http.StatusForbidden {
				t.Fatalf("release %d: %d", i+1, code)
			}
		}
		if code := s.postForm(t, path, "alice", releaseForm(long), true).Code; code != http.StatusTooManyRequests {
			t.Fatalf("release %d: %d, want 429", WriteRateLimit+1, code)
		}
	})
}

// A refusal with a 5xx is not given back either: with the API degraded the
// cap holds.
func TestServerErrorWithoutWriteKeepsTheToken(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.nsGetErr = errors.New("api down")
	for i := range WriteRateLimit {
		if code := invalidAssign(t, s, "alice"); code < 500 {
			t.Skipf("post %d: %d is not a 5xx on this path", i+1, code)
		}
	}
	s.kube.nsGetErr = nil
	if code := validAssign(t, s, "alice"); code != http.StatusTooManyRequests {
		t.Fatalf("after %d 5xx refusals: %d, want 429", WriteRateLimit, code)
	}
}
