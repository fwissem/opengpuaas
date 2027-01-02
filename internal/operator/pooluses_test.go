package operator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// mixedUses are some pages of reservations and claims of the pools mine and
// other, in the states that count differently, and of no pool.
func mixedUses() *pagesKube {
	k := &pagesKube{}
	for i := range 4*claimPage + 2 {
		ga, claim := reserved(i)
		if i%3 == 1 {
			ga.Spec.Pool = "other"
			claim.Spec.Devices.Requests[0].Exactly.DeviceClassName = "other"
		}
		switch i % 7 {
		case 0:
			claim.Status.Allocation = &resourcev1.AllocationResult{}
		case 1:
			ga.Status.ClaimName = ""
		case 2:
			ga.Status.Phase = v1alpha1.PhaseFailed
		case 3:
			claim.OwnerReferences = nil
		case 4:
			ga.Status.Phase = v1alpha1.PhaseReleasing
		case 5:
			ga.Status.Phase, ga.UID = v1alpha1.PhaseReserved, "of another time"
		}
		k.reservations = append(k.reservations, ga)
		if i%5 != 4 {
			k.claims = append(k.claims, claim)
		}
		k.claims = append(k.claims, poolClaim("team-c", fmt.Sprint("nic", i), "nic.example.com"))
	}
	k.claims = append(k.claims, poolClaim("team-b", "last", "mine"))
	return k
}

// TestPoolUsesCountAsBefore: read in pages, the uses of a pool count as they do
// with the whole lists.
func TestPoolUsesCountAsBefore(t *testing.T) {
	t.Parallel()
	k := mixedUses()
	r := &Reconciler{Kube: k}
	names := []string{"mine", "other", "empty"}
	claims, claimsErr := r.claimsNaming(t.Context(), names)
	reservations, err := r.reservationsOf(t.Context(), names)
	if err = errors.Join(claimsErr, err); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		want, _ := pools.CountRemoval(name, k.reservations, k.claims)
		if got, _ := pools.CountRemoval(name, reservations, claims); got != want || got.Held() != (name != "empty") {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	if want := (len(k.claims) + claimPage - 1) / claimPage; !slices.Contains(k.reads, fmt.Sprint("claims ", want)) || slices.Contains(k.reads, fmt.Sprint("claims ", want+1)) {
		t.Errorf("read %q, want %d pages of claims", k.reads, want)
	}
}

// TestPoolUsesNeverInPart: a read that ends before the last page gives an error
// and nothing else, whatever the pages before had.
func TestPoolUsesNeverInPart(t *testing.T) {
	t.Parallel()
	notServed := apierrors.NewNotFound(schema.GroupResource{Resource: "gpureservations"}, "")
	for what, failure := range map[string]error{
		"no reason": errors.New("not now"),
		"expired":   apierrors.NewResourceExpired("the continue token is too old"),
		// The page before proved that the kind is served.
		"not found": notServed,
	} {
		for page := 1; page <= 3; page++ {
			k := mixedUses()
			k.failWith, k.failAt = failure, fmt.Sprint("claims ", page)
			r := &Reconciler{Kube: k, Discovery: kindsServed()}
			if claims, err := r.claimsNaming(t.Context(), []string{"mine"}); !errors.Is(err, failure) || claims != nil {
				t.Errorf("%s on page %d: %d claims, %v", what, page, len(claims), err)
			}
			k.failAt = fmt.Sprint("reservations ", page)
			reservations, err := r.reservationsOf(t.Context(), []string{"mine"})
			if page == 1 && what == "not found" {
				failure = nil // the cluster has no such kind, and so no reservation
			}
			if !errors.Is(err, failure) || reservations != nil {
				t.Errorf("%s on page %d: %d reservations, %v", what, page, len(reservations), err)
			}
			failure = k.failWith
		}
	}

	// Refused as not served, and served when asked again: from its first page.
	r := &Reconciler{Kube: &firstRefused{pagesKube: mixedUses(), refusal: notServed}, Discovery: kindsServed()}
	got, err := r.reservationsOf(t.Context(), []string{"mine"})
	want, _ := (&Reconciler{Kube: mixedUses()}).reservationsOf(t.Context(), []string{"mine"})
	if err != nil || len(got) == 0 || len(got) != len(want) {
		t.Errorf("served after all: %d reservations, %v; want %d", len(got), err, len(want))
	}
}

// TestPoolUsesTakeTheirTime: a read that gets no answer ends after usesLimit, and
// at once when the operator stops.
func TestPoolUsesTakeTheirTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, hang := range []string{"claims 3", "reservations 2"} {
			k := mixedUses()
			k.hangAt = hang
			r := &Reconciler{Kube: k}
			read := func(ctx context.Context) (n int, err error) {
				if strings.HasPrefix(hang, "claims") {
					claims, err := r.claimsNaming(ctx, []string{"mine"})
					return len(claims), err
				}
				reservations, err := r.reservationsOf(ctx, []string{"mine"})
				return len(reservations), err
			}
			began := time.Now()
			if n, err := read(t.Context()); n != 0 || !errors.Is(err, context.DeadlineExceeded) || time.Since(began) != usesLimit {
				t.Errorf("%s: %d after %s, %v", hang, n, time.Since(began), err)
			}
			stopped, stop := context.WithCancel(t.Context())
			time.AfterFunc(time.Second, stop)
			began = time.Now()
			if n, err := read(stopped); n != 0 || !errors.Is(err, context.Canceled) || time.Since(began) != time.Second {
				t.Errorf("%s, stopped: %d after %s, %v", hang, n, time.Since(began), err)
			}
		}
	})
}

// TestRemovePoolsPages: a removal goes on only when every page was read and none
// has a use of the pool.
func TestRemovePoolsPages(t *testing.T) {
	t.Parallel()
	// crowd are some pages of claims and reservations of another pool, before
	// anything called z in the order of the list.
	crowd := func(g *removalRig) {
		for i := range 2*claimPage + 1 {
			g.claim("mine", fmt.Sprint("c", i))
			g.reservation("mine", fmt.Sprint("c", i))
		}
	}
	for what, use := range map[string]struct {
		add  func(*removalRig)
		key  string
		want string
	}{
		"a claim":       {func(g *removalRig) { g.claim("a", "z") }, "ResourceClaim/z", "It still has: 1 claim outside a reservation."},
		"a reservation": {func(g *removalRig) { g.reservation("a", "z") }, "GPUReservation/z", "It still has: 1 waiting."},
	} {
		g := newRemovalRig(t, "a")
		g.deviceClass("a", "uid-a")
		crowd(g)
		use.add(g)
		g.wantText(what+" on the last page", g.steps(time.Hour, "a"), use.want)
		if !g.there("a") || g.objs["DeviceClass/a"] == nil {
			t.Fatalf("%s on the last page: the pool lost its class", what)
		}

		// The use is gone at the end of the list, not at its beginning: the look
		// counts it still, and the next one does not.
		kind, _, _ := strings.Cut(use.key, "/")
		g.once("list "+kind+" more", func() error { delete(g.objs, use.key); return nil })
		out, err := g.step()
		if err != nil || g.objs["DeviceClass/a"] == nil {
			t.Fatalf("%s deleted between two pages: %v", what, err)
		}
		g.wantText(what+" deleted between two pages", out.texts["a"], use.want)
		g.steps(10*time.Minute, "a")
		if g.there("a") {
			t.Errorf("%s: it does not go on", what)
		}

		// One that comes between two pages is seen by the next look, and long
		// before the class is released.
		g = newRemovalRig(t, "a")
		crowd(g)
		g.steps(removalDenied-40*time.Second, "a")
		g.once("list "+kind+" more", func() error { use.add(g); return nil })
		if _, err := g.step(); err != nil || g.objs[use.key] == nil {
			t.Fatalf("%s made between two pages: %v", what, err)
		}
		g.later(removalLook)
		g.wantText(what+" made between two pages", g.steps(time.Hour, "a"), use.want)
		if !g.there("a") {
			t.Fatalf("%s made between two pages: released", what)
		}

		for why, failure := range map[string]error{
			"fails":   errors.New("injected"),
			"expired": apierrors.NewResourceExpired("the continue token is too old"),
			"gone":    apierrors.NewNotFound(schema.GroupResource{}, ""),
		} {
			g := newRemovalRig(t, "a")
			g.r.Discovery = kindsServed()
			g.deviceClass("a", "uid-a")
			crowd(g)
			use.add(g)
			g.before = func(request string) error {
				if request == "list "+kind+" more" {
					return failure
				}
				return nil
			}
			text := ""
			for range 60 {
				out, err := g.step()
				if !errors.Is(err, failure) {
					t.Fatalf("%s, the second page %s: %v", what, why, err)
				}
				text = out.texts["a"]
				g.later(out.next)
			}
			g.wantText(what+", the second page "+why, text, "The operator cannot read the "+map[string]string{"ResourceClaim": "ResourceClaims", "GPUReservation": "reservations"}[kind])
			if !g.there("a") || g.objs["DeviceClass/a"] == nil {
				t.Errorf("%s, the second page %s: the pool lost its class", what, why)
			}
		}
	}
}

// TestSwitchPages: a pool gets its DeviceClass only when every page was read and
// none has a claim for it.
func TestSwitchPages(t *testing.T) {
	t.Parallel()
	waiting := func(t *testing.T) *switchRig {
		g := newSwitchRig(t)
		for i := range 2*claimPage + 1 {
			g.claimFor(fmt.Sprint("c", i), "nic.example.com", false, nil)
			g.reserved(fmt.Sprint("c", i), "mine")
		}
		g.add("a", cardA)
		return g
	}
	ready := func(g *switchRig) {
		g.until("the wait", func() bool { return strings.HasSuffix(g.says("a"), "3 minutes of waiting.") })
		g.later(classProtected)
	}

	g := waiting(t)
	g.claimFor("z", "a", true, nil)
	g.stays("a claim on the last page", func() bool { return g.deviceClass("a") == nil })
	g.wantText("a claim on the last page", g.says("a"), "1 claim already names this pool")
	delete(g.objs, "ResourceClaim/z")
	g.until("no claim", func() bool { return g.open("a") })

	for _, kind := range []string{"ResourceClaim", "GPUReservation"} {
		g := waiting(t)
		ready(g)
		g.failOn("list " + kind + " more")
		g.stays("the second page fails", func() bool { return g.deviceClass("a") == nil })
		g.before = nil
		g.until("it goes on", func() bool { return g.open("a") })
	}

	// The last look at the protection finds a protected class that the first did
	// not: the claims were not read for it.
	for _, class := range []string{"vendor", "nic.example.com"} {
		g := waiting(t)
		protect := func(names ...string) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.ProtectedDeviceClasses = names })
		}
		protect("vendor")
		ready(g)
		g.claimFor("z", class, false, nil)
		protect()
		again := false
		g.once("list GPUReservation", func() error { again = true; protect("vendor"); return nil })
		if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil || !again || g.deviceClass("a") != nil {
			t.Fatalf("protected again after the claims were read: %v, and the DeviceClass is %v", err, g.deviceClass("a"))
		}
		g.before = nil
		if class == "vendor" {
			g.stays("a claim through a protected class", func() bool { return g.deviceClass("a") == nil })
			g.wantText("a claim through a protected class", g.says("a"), "1 claim through vendor can take cards of this pool")
			continue
		}
		if _, err := g.r.ReconcilePoolClasses(g.ctx); err != nil || g.deviceClass("a") == nil {
			t.Errorf("no such claim: not made by the next look, %v: %q", err, g.says("a"))
		}
	}
}

// TestPoolNamesPutBackPages: the claims are counted to the last page, or not at
// all.
func TestPoolNamesPutBackPages(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"", "ResourceClaim", "GPUReservation"} {
		g := newRemovalRig(t, "a")
		for i := range 2*claimPage + 1 {
			g.claim("mine", fmt.Sprint("c", i))
			g.reservation("mine", fmt.Sprint("c", i))
		}
		g.claim("a", "z")
		want := "claimsOutsideReservations=1"
		if kind != "" {
			g.failOn("list " + kind + " more")
			want = "could not be counted"
		}
		if err := g.r.writePoolNames(g.ctx); err != nil {
			t.Fatal(err)
		}
		g.r.countNamesBack(g.ctx)
		if n := strings.Count(g.said.String(), want); n != len(namePolicies) {
			t.Errorf("%q fails: said %d times %q:\n%s", kind, n, want, g.said)
		}
	}
}

// TestPoolNamesPutBackFirst: users choose how long the count of their claims
// takes, so it comes after the last policy has its names again, and once for
// all of them.
func TestPoolNamesPutBackFirst(t *testing.T) {
	t.Parallel()
	for what, req := range map[string]ctrl.Request{
		"a look at the pools": poolClassesRequest,
		"an install pass":     {NamespacedName: types.NamespacedName{Name: v1alpha1.OpenGPUaaSName}},
	} {
		g := newPassRig(t, "a")
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Finalizers = []string{Finalizer} })
		g.passes("installed")
		g.claim("a", "outside")
		g.restart()
		for policy, list := range namePolicies {
			g.setVariable(policy, list, "[]")
		}
		g.said.Reset()
		written, counted, counts := map[string]bool{}, false, 0
		g.before = func(request string) error {
			verb, key, _ := strings.Cut(request, " ")
			policy, named := strings.CutPrefix(key, vap+"/")
			switch {
			case verb == "list" && (key == "ResourceClaim" || key == "GPUReservation"):
				counted = true
				if key == "ResourceClaim" {
					counts++
				}
			case named && namePolicies[policy] != "" && verb != "get":
				if counted {
					t.Errorf("%s: %s is written after claims or reservations were listed", what, policy)
				}
				written[policy] = true
			}
			return nil
		}
		if _, err := g.r.Reconcile(g.ctx, req); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if len(written) != len(namePolicies) || strings.Count(g.said.String(), "claimsOutsideReservations=1") != len(namePolicies) {
			t.Errorf("%s: written %v, and said:\n%s", what, written, g.said)
		}
		if req == poolClassesRequest && counts != 1 {
			t.Errorf("%s: the claims were listed %d times", what, counts)
		}
		g.said.Reset()
		g.before = nil
		if _, err := g.r.Reconcile(g.ctx, req); err != nil || strings.Contains(g.said.String(), "is back") {
			t.Errorf("%s: said again, %v:\n%s", what, err, g.said)
		}
	}
}

// TestPoolNamesPutBackTime: only a number for the log waits for this count, so
// it gets a few seconds and no more.
func TestPoolNamesPutBackTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, hang := range []string{"reservations 1", "claims 2"} {
			k := mixedUses()
			k.hangAt = hang
			said := &strings.Builder{}
			r := &Reconciler{Kube: k}
			r.sawNames(claimPolicy, []string{"mine"}, nil, false)
			began := time.Now()
			r.countNamesBack(logr.NewContext(t.Context(), logr.FromSlogHandler(slog.NewTextHandler(said, nil))))
			if took := time.Since(began); took != countLimit || !strings.Contains(said.String(), "could not be counted") {
				t.Errorf("%s: %s, and said %s", hang, took, said)
			}
			if hang == "reservations 1" && len(k.reads) != 1 {
				t.Errorf("read %q after the first list failed", k.reads)
			}
			// The next pass counts again, and only until it has.
			k.hangAt = ""
			for _, times := range []int{1, 0} {
				said.Reset()
				r.countNamesBack(logr.NewContext(t.Context(), logr.FromSlogHandler(slog.NewTextHandler(said, nil))))
				if n := strings.Count(said.String(), "claimsOutsideReservations="); n != times {
					t.Errorf("%s: counted %d times afterwards, want %d: %s", hang, n, times, said)
				}
			}
		}
	})
}

// TestPoolUsesOutOfTime: the class says when the limit of time is why a list
// cannot be read, and no other failure says so. The second list cannot help any
// more when the first has failed.
func TestPoolUsesOutOfTime(t *testing.T) {
	t.Parallel()
	for failure, outOfTime := range map[error]bool{noAnswer(context.DeadlineExceeded): true, errors.New("injected"): false} {
		says := func(where, text, what string) {
			t.Helper()
			if !strings.Contains(text, "cannot read "+what) || strings.Contains(text, "within its limit of time (very many or very large objects") != outOfTime || showsRequest(text) {
				t.Errorf("%s, %v: %q", where, failure, text)
			}
		}
		// fail fails this list, and the other one must not be asked for then.
		fail := func(before *func(string) error, first, second string) {
			failed := false
			*before = func(request string) error {
				if request == "list "+first {
					failed = true
					return failure
				}
				if failed && request == "list "+second {
					t.Errorf("%s is listed after %s failed", second, first)
				}
				return nil
			}
		}
		g := newRemovalRig(t, "a")
		fail(&g.before, "GPUReservation", "ResourceClaim")
		out, _ := g.step()
		says("removal", out.texts["a"], "the reservations")
		g.failWith("list ResourceClaim", failure)
		out, _ = g.step()
		says("removal", out.texts["a"], "the ResourceClaims")

		s := newSwitchRig(t)
		s.add("a", cardA)
		fail(&s.before, "ResourceClaim", "GPUReservation")
		_, _ = s.r.ReconcilePoolClasses(s.ctx)
		says("a new pool", s.says("a"), "the claims and the reservations")

		s = openRig(t)
		delete(s.objs, "DeviceClass/a")
		fail(&s.before, "ResourceClaim", "GPUReservation")
		_, _ = s.r.ReconcilePoolClasses(s.ctx)
		if s.open("a") {
			t.Error("open without its DeviceClass")
		}
		says("a pool without its DeviceClass", s.says("a"), "the claims and the reservations")
	}
}

// TestPoolUsesLimits: a user can make one object so large that a larger page
// does not fit in the memory of the operator, and the time also bounds how many
// small copies are kept. Measure the memory before one of them is raised.
func TestPoolUsesLimits(t *testing.T) {
	t.Parallel()
	if claimPage > 5 || usesLimit > 60*time.Second || countLimit > 5*time.Second {
		t.Errorf("pages of %d, %s for a list, %s for the count for the log", claimPage, usesLimit, countLimit)
	}
}

func (g *poolRig) failWith(request string, failure error) {
	g.before = func(r string) error {
		if r == request {
			return failure
		}
		return nil
	}
}

// firstRefused refuses the first list.
type firstRefused struct {
	*pagesKube
	refusal error
}

func (k *firstRefused) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := k.refusal; err != nil {
		k.refusal = nil
		return err
	}
	return k.pagesKube.List(ctx, list, opts...)
}
