package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// What the controller does when it cannot be sure: a write whose answer never
// came, and a copy of the cluster that is not complete yet.

// neverMade is a client that gets a server error for the claim of the
// reservation "never", each time: the claim may exist, and does not.
type neverMade struct {
	client.Client
	tries *atomic.Int64
}

func (n neverMade) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c, ok := obj.(*resourcev1.ResourceClaim); ok && c.Name == ClaimName("never") {
		n.tries.Add(1)
		return apierrors.NewInternalError(errors.New("not made"))
	}
	return n.Client.Create(ctx, obj, opts...)
}

// TestUncertainClaimHoldsNobody: a claim whose creation fails again and again
// with a server error counts for its team's quota, but nobody is refused for
// good because of it and it does not hold the pool: another team waits for the
// gate's cap at most. The failing request is looked at all the time here; by
// itself it comes back once a minute, as long as the claim is remembered.
func TestUncertainClaimHoldsNobody(t *testing.T) {
	tries := &atomic.Int64{}
	testClient = func(c client.Client) client.Client { return neverMade{Client: c, tries: tries} }
	restartManager(t)
	testReconciler.queues.timeoutNs.Store(int64(3 * time.Second))
	t.Cleanup(func() { testClient = nil; restartManager(t) })
	_, a := newCrowdTeam(t, testDeviceClass, "20Gi", 1, 1, 1)
	_, b := newCrowdTeam(t, testDeviceClass, "20Gi", 1, 1, 1)
	never := createAssignment(t, a.namespaces[0], "never", time.Hour)
	eventually(t, waitTimeout, "a try", func(context.Context) (bool, string) { return tries.Load() > 0, "" })
	ctx, stop := context.WithCancel(context.Background())
	var looks sync.WaitGroup
	looks.Go(func() {
		for n := 0; ctx.Err() == nil; n++ {
			_ = updateAssignment(ctx, never, func(g *v1alpha1.GPUReservation) {
				g.Spec.Duration = &metav1.Duration{Duration: time.Hour + time.Duration(n%2)*time.Minute}
			})
			time.Sleep(300 * time.Millisecond)
		}
	})
	t.Cleanup(func() { stop(); looks.Wait() })

	other := createAssignment(t, b.namespaces[0], "other", time.Hour)
	next := createAssignment(t, a.namespaces[0], "next", time.Hour)
	got := waitForAssignment(t, next, "judged", func(g *v1alpha1.GPUReservation) bool { return reservedCondition(g) != nil })
	if got.Status.Phase != v1alpha1.PhasePending || reservedCondition(got).Message != quotaUnsureText {
		t.Errorf("the team's next request: %s; want it to wait, for no claim exists", describe(got))
	}
	waitForAssignmentWithin(t, 30*time.Second, other, "the other team's claim", func(g *v1alpha1.GPUReservation) bool {
		_, err := getClaim(testCtx(t), g)
		return err == nil
	})
	assertNoClaim(t, next) // the claim may exist all the same: it counts

	stop()
	looks.Wait()
	if err := k8sClient.Delete(testCtx(t), never); err != nil {
		t.Fatal(err)
	}
	waitForAssignmentWithin(t, 40*time.Second, next, "its claim, once the first is gone", func(g *v1alpha1.GPUReservation) bool {
		_, err := getClaim(testCtx(t), g)
		return err == nil
	})
}

// madeUnseen is a client whose first request for the claim of the reservation
// "unseen" finds it made already, by a try that got no answer, while the copy
// does not show it.
type madeUnseen struct {
	*lateReader
	asked *atomic.Bool
}

func (m madeUnseen) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c, ok := obj.(*resourcev1.ResourceClaim)
	if !ok || c.Name != ClaimName("unseen") || m.asked.Load() {
		return m.lateReader.Create(ctx, obj, opts...)
	}
	m.hide(client.ObjectKeyFromObject(c))
	if err := m.lateReader.Create(ctx, c.DeepCopy(), opts...); err != nil {
		return err
	}
	m.asked.Store(true)
	return apierrors.NewAlreadyExists(resourcev1.Resource("resourceclaims"), c.Name)
}

// TestClaimMadeBeforeCountsForTheQuota: a claim that is found made already, by
// a try whose answer was lost, counts for its team's quota from that moment,
// also while the copy does not show it.
func TestClaimMadeBeforeCountsForTheQuota(t *testing.T) {
	late, asked := &lateReader{}, &atomic.Bool{}
	testClient = func(c client.Client) client.Client {
		late.Client = c
		return madeUnseen{lateReader: late, asked: asked}
	}
	restartManager(t)
	t.Cleanup(func() { testClient = nil; restartManager(t) })
	_, team := newCrowdTeam(t, testDeviceClass, "20Gi", 1, 1, 1)
	unseen := createAssignment(t, team.namespaces[0], "unseen", time.Hour)
	eventually(t, waitTimeout, "told that the claim exists", func(context.Context) (bool, string) { return asked.Load(), "" })
	next := createAssignment(t, team.namespaces[0], "next", time.Hour)
	got := waitForAssignment(t, next, "judged", func(g *v1alpha1.GPUReservation) bool { return reservedCondition(g) != nil })
	if reasonOf(got) != v1alpha1.ReasonOverQuota {
		t.Errorf("the team's next request: %s; want it over the quota", describe(got))
	}
	assertNoClaim(t, next)
	if _, err := getClaim(testCtx(t), unseen); err != nil {
		t.Errorf("the first claim: %v", err)
	}
	late.show()
}

// TestUncertainClaimFreesTheWaitingList: a member of the waiting list that is
// over its team's quota only because of a claim that may not exist keeps its
// place, but a device that is freed goes to the next team after a minute
// (headTurnTTL).
func TestUncertainClaimFreesTheWaitingList(t *testing.T) {
	tries := &atomic.Int64{}
	testClient = func(c client.Client) client.Client { return neverMade{Client: c, tries: tries} }
	restartManager(t)
	t.Cleanup(func() { testClient = nil; restartManager(t) })
	requirePoolBFree(t)
	blocks := newNamespace(t, true)
	device := blockerClaim(t, blocks, "device", "gpu-0-partition-0")
	blockerClaim(t, blocks, "device-kept", "gpu-0-partition-1")
	card := blockerClaim(t, blocks, "card", "gpu-1-full")
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testPoolB, "80Gi"))
	ns := namespaceOfTeam(t, team)
	listed := func(ns, name, size string) *v1alpha1.GPUReservation {
		ga := createAssignment(t, ns, name, time.Hour, onPool(testPoolB, size))
		t.Cleanup(func() { releaseAssignment(t, ga) })
		waitForAssignment(t, ga, "on the list", OnWaitingList)
		time.Sleep(1100 * time.Millisecond) // the list is in order of seconds
		return ga
	}
	listed(ns, "never", "80Gi")
	member := listed(ns, "member", "40Gi")
	other := listed(newNamespace(t, true), "other", "40Gi")
	if err := k8sClient.Delete(testCtx(t), card); err != nil {
		t.Fatal(err)
	}
	eventually(t, 40*time.Second, "a try", func(context.Context) (bool, string) { return tries.Load() > 0, "" })
	if err := k8sClient.Delete(testCtx(t), device); err != nil {
		t.Fatal(err)
	}
	waitForAssignmentWithin(t, headTurnTTL+40*time.Second, other, "the other team's claim", func(g *v1alpha1.GPUReservation) bool {
		_, err := getClaim(testCtx(t), g)
		return err == nil
	})
	assertNoClaim(t, member)
	if got, err := getAssignment(testCtx(t), member); err != nil || !OnWaitingList(got) {
		t.Errorf("the member lost its place: %v, %s", err, describe(got))
	}
}

// TestReservedAfterTheFirstLook: a claim in flight at the change of controller
// gets its device while the copy is behind, and the reservation is reserved
// from the API server. The copy then has all of the first look, but not yet
// that device: the reservation keeps its GPU and its hold.
func TestReservedAfterTheFirstLook(t *testing.T) {
	serializeOff(t)
	ns := newNamespace(t, true)
	blocker := createAssignment(t, ns, "blocker", time.Hour)
	reserve(t, blocker)
	flight := createAssignment(t, ns, "flight", time.Hour)
	waitForPod(t, flight)
	copies := oldClaims{mu: &sync.Mutex{}, old: map[client.ObjectKey]*resourcev1.ResourceClaim{}}
	copies.hide(blocker, nil)
	c, err := getClaim(testCtx(t), flight)
	if err != nil {
		t.Fatal(err)
	}
	copies.hide(flight, c.DeepCopy())
	testClient = func(c client.Client) client.Client { copies.Client = c; return copies }
	restartManager(t)
	testReconciler.setSerializePerPool(false)
	t.Cleanup(func() { copies.open(); testClient = nil; restartManager(t) })
	waitBehind(t)
	before := reserve(t, flight)
	if ok, _ := testReconciler.fresh.passed(); ok {
		t.Fatal("not behind")
	}

	copies.mu.Lock()
	delete(copies.old, client.ObjectKey{Namespace: ns, Name: ClaimName(blocker.Name)})
	copies.mu.Unlock()
	waitComplete(t)
	minutes := 0
	look := func(n string) {
		t.Helper()
		minutes++ // an edit of the spec: the controller looks at it again
		if err := updateAssignment(testCtx(t), flight, func(g *v1alpha1.GPUReservation) {
			g.Spec.Duration = &metav1.Duration{Duration: time.Hour + time.Duration(minutes)*time.Minute}
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		g, err := getAssignment(testCtx(t), flight)
		if err != nil {
			t.Fatal(err)
		}
		now, was := reservedCondition(g), reservedCondition(before)
		if now.Status != metav1.ConditionTrue || !now.LastTransitionTime.Equal(&was.LastTransitionTime) ||
			g.Status.HoldEndedAt != nil || g.Status.Device != before.Status.Device {
			t.Errorf("%s: the hold ended although it has its GPU: %s", n, describe(g))
		}
	}
	look("without the device")
	copies.open()
	look("complete")
}

// TestClaimNow: the claim read from the API server is used only when it is the
// one the copy knows and still the reservation's: another object of its name,
// with a GPU of somebody else, is neither reserved nor counted.
func TestClaimNow(t *testing.T) {
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "one", UID: "one"}}
	claim := func(uid types.UID, owner *v1alpha1.GPUReservation) *resourcev1.ResourceClaim {
		c := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: ClaimName(ga.Name), UID: uid}}
		if owner != nil {
			c.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, v1alpha1.GroupVersion.WithKind("GPUReservation"))}
		}
		return c
	}
	other := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "two", UID: "two"}}
	known := claim("known", ga)
	for _, tc := range []struct {
		name string
		live *resourcev1.ResourceClaim
		used bool
	}{
		{"the same claim, now with its GPU", claim("known", ga), true},
		{"gone", nil, false},
		{"replaced by an unrelated claim", claim("new", nil), false},
		{"replaced by a claim of another reservation", claim("new", other), false},
		{"replaced by a new claim of this reservation", claim("new", ga), false},
		{"the same claim, no longer ours", claim("known", nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := &memCluster{}
			if tc.live != nil {
				tc.live.Status.Allocation = &resourcev1.AllocationResult{}
				live.put(tc.live)
			}
			got, err := freshReconciler(live.copyNow(), live).claimNow(t.Context(), ga, known)
			if err != nil {
				t.Fatal(err)
			}
			if used := got != nil && got.Status.Allocation != nil; used != tc.used {
				t.Errorf("used %v, want %v: %+v", used, tc.used, got)
			}
		})
	}
}

// waitBehind waits until the controller has looked once and waits for its copy.
func waitBehind(t *testing.T) {
	t.Helper()
	f := testReconciler.fresh
	eventually(t, waitTimeout, "the first look, behind", func(context.Context) (bool, string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return !f.since.IsZero(), "not yet"
	})
}

func waitComplete(t *testing.T) {
	t.Helper()
	eventually(t, 40*time.Second, "the copy has caught up", func(context.Context) (bool, string) {
		ok, _ := testReconciler.fresh.passed()
		return ok, "not yet"
	})
}

// oldNamespace is a client whose copy has one namespace as it was, until open.
type oldNamespace struct {
	client.Client
	old  *corev1.Namespace
	open *atomic.Bool
}

func (o oldNamespace) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if n, ok := obj.(*corev1.Namespace); ok && key.Name == o.old.Name && !o.open.Load() {
		o.old.DeepCopyInto(n)
		return nil
	}
	return o.Client.Get(ctx, key, obj, opts...)
}

func (o oldNamespace) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := o.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if l, ok := list.(*corev1.NamespaceList); ok && !o.open.Load() {
		items := append([]corev1.Namespace{}, l.Items...)
		for i := range items {
			if items[i].Name == o.old.Name {
				items[i] = *o.old.DeepCopy()
			}
		}
		l.Items = items
	}
	return nil
}

// TestTeamOfANewRequestWhileBehind: a namespace moves to another team around
// the change of controller, then a request is made in it. The team recorded,
// which nothing changes later, is the one the namespace has on the API server.
func TestTeamOfANewRequestWhileBehind(t *testing.T) {
	serializeOff(t)
	ns, other := newNamespace(t, true), newNamespace(t, true)
	var now corev1.Namespace
	if err := k8sClient.Get(testCtx(t), client.ObjectKey{Name: ns}, &now); err != nil {
		t.Fatal(err)
	}
	old, open := now.DeepCopy(), &atomic.Bool{}
	now.Labels[testTeamLabel] = other
	if err := k8sClient.Update(testCtx(t), &now); err != nil {
		t.Fatal(err)
	}
	testClient = func(c client.Client) client.Client { return oldNamespace{Client: c, old: old, open: open} }
	restartManager(t)
	testReconciler.setSerializePerPool(false)
	t.Cleanup(func() { open.Store(true); testClient = nil; restartManager(t) })
	waitBehind(t)

	ga := createAssignment(t, ns, "late", time.Hour)
	got := waitForAssignment(t, ga, "a team recorded", func(g *v1alpha1.GPUReservation) bool { return g.Status.Team != "" })
	if ok, _ := testReconciler.fresh.passed(); ok {
		t.Fatal("not behind")
	}
	if got.Status.Team != other {
		t.Errorf("team %q recorded for good, the namespace was in %q before the request", got.Status.Team, other)
	}
	assertNoClaim(t, ga)
	open.Store(true)
	waitForAssignmentWithin(t, 40*time.Second, ga, "its claim, once the copy is complete", func(g *v1alpha1.GPUReservation) bool {
		_, err := getClaim(testCtx(t), g)
		return err == nil
	})
}

// lostActivation is a client that gets no answer to the write that makes the
// reservation "first" an active Lifetime, although it is stored; the copy has
// the reservation as it was until open.
type lostActivation struct {
	client.Client
	mu  *sync.Mutex
	old map[client.ObjectKey]*v1alpha1.GPUReservation
}

func (l lostActivation) open() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.old)
	l.old[client.ObjectKey{}] = nil // lost once only
}

func (l lostActivation) as(ga *v1alpha1.GPUReservation) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if old := l.old[client.ObjectKeyFromObject(ga)]; old != nil {
		old.DeepCopyInto(ga)
	}
}

func (l lostActivation) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := l.Client.Get(ctx, key, obj, opts...)
	if ga, ok := obj.(*v1alpha1.GPUReservation); ok && err == nil {
		l.as(ga)
	}
	return err
}

func (l lostActivation) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := l.Client.List(ctx, list, opts...)
	if gas, ok := list.(*v1alpha1.GPUReservationList); ok && err == nil {
		gas.Items = append([]v1alpha1.GPUReservation{}, gas.Items...)
		for i := range gas.Items {
			l.as(&gas.Items[i])
		}
	}
	return err
}

func (l lostActivation) Status() client.SubResourceWriter {
	return lostActivationStatus{SubResourceWriter: l.Client.Status(), l: l}
}

type lostActivationStatus struct {
	client.SubResourceWriter
	l lostActivation
}

func (s lostActivationStatus) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	key := client.ObjectKeyFromObject(obj)
	s.l.mu.Lock()
	none := len(s.l.old) == 0
	s.l.mu.Unlock()
	ga, ok := obj.(*v1alpha1.GPUReservation)
	if !ok || !none || ga.Name != "first" || !reservation.LifetimeActive(ga) {
		return s.SubResourceWriter.Patch(ctx, obj, patch, opts...)
	}
	var old v1alpha1.GPUReservation
	if err := s.l.Client.Get(ctx, key, &old); err != nil {
		return err
	}
	s.l.mu.Lock()
	s.l.old[key] = &old
	s.l.mu.Unlock()
	if err := s.SubResourceWriter.Patch(ctx, obj, patch, opts...); err != nil {
		s.l.mu.Lock()
		delete(s.l.old, key)
		s.l.mu.Unlock()
		return err
	}
	return context.DeadlineExceeded
}

// TestLifetimeNoAnswer: a Lifetime is activated but the controller is not told,
// and its next tries are refused because its copy is old. It counts for the
// team's lifetime limit until the copy shows it: a second one waits.
func TestLifetimeNoAnswer(t *testing.T) {
	serializeOff(t)
	ns := newNamespace(t, true)
	setLifetimeLimit(t, ns, "", "20Gi")
	first := reserve(t, createAssignment(t, ns, "first", time.Hour, lifetimeKind))
	second := reserve(t, createAssignment(t, ns, "second", time.Hour, lifetimeKind))
	waitLifetime(t, first, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval)
	waitLifetime(t, second, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval)
	copies := lostActivation{mu: &sync.Mutex{}, old: map[client.ObjectKey]*v1alpha1.GPUReservation{}}
	testClient = func(c client.Client) client.Client { copies.Client = c; return copies }
	restartManager(t)
	testReconciler.setSerializePerPool(false)
	t.Cleanup(func() { copies.open(); testClient = nil; restartManager(t) })
	waitComplete(t)

	decide(t, first, approvalOf(v1alpha1.DecisionApproved, ""))
	waitLifetime(t, first, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive)
	time.Sleep(3 * time.Second) // several tries more
	decide(t, second, approvalOf(v1alpha1.DecisionApproved, ""))
	waitForAssignment(t, second, "decided", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && !hasCondition(g, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval)
	})
	time.Sleep(3 * time.Second)
	waitLifetime(t, second, metav1.ConditionFalse, v1alpha1.ReasonOverLifetimeLimit)
	copies.open()
	time.Sleep(2 * time.Second)
	waitLifetime(t, second, metav1.ConditionFalse, v1alpha1.ReasonOverLifetimeLimit)
	waitLifetime(t, first, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive)
}

// countReads counts what is read from a cluster.
type countReads struct {
	client.Client
	n *atomic.Int64
}

func (c countReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.n.Add(1)
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c countReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.n.Add(1)
	return c.Client.List(ctx, list, opts...)
}

// TestLiveReadsOfAQuota: judging a team's use from the API server, for a
// renewal or an expiry while the copy is behind, takes as many reads in a pool
// of 300 reservations as in one of 10, and counts what the copy counts.
func TestLiveReadsOfAQuota(t *testing.T) {
	const pool = "gate.example.com"
	for _, n := range []int{10, 300} {
		cluster := &memCluster{}
		var first *v1alpha1.GPUReservation
		for i := range n {
			ga := queueAssignment(fmt.Sprintf("r-%d", i), pool, i, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
			ga.Namespace, ga.Spec.Memory = fmt.Sprintf("gate-%d", i), sliceOf("20Gi")
			team := "t"
			if i >= 3 {
				team = "others"
			}
			cluster.put(&ga, queueClaim(&ga, true),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ga.Namespace, Labels: map[string]string{teams.DefaultTeamKey: team}}})
			if first == nil {
				first = &ga
			}
		}
		// One reservation of the team holds nothing.
		none := queueAssignment("none", pool, n, v1alpha1.PhasePending, "")
		none.Namespace, none.Spec.Memory = "gate-0", sliceOf("20Gi")
		cluster.put(&none)
		r := freshReconciler(cluster.copyNow(), cluster)
		access := func(limit string) pools.Access {
			q := resource.MustParse(limit)
			return pools.Access{Open: true, Limit: &q}
		}
		reads := &atomic.Int64{}
		live := *r
		live.client = liveReads{Client: r.client, live: countReads{Client: cluster, n: reads}}
		for limit, want := range map[string]string{"60Gi": "", "40Gi": v1alpha1.ReasonOverQuota} {
			reads.Store(0)
			fromCopy, _, err := r.overLimit(t.Context(), first, "t", access(limit))
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := live.overLimit(t.Context(), first, "t", access(limit))
			if err != nil {
				t.Fatal(err)
			}
			if got != want || fromCopy != want {
				t.Errorf("%d reservations, 3 of the team, limit %s: %q from the API server, %q from the copy, want %q", n, limit, got, fromCopy, want)
			}
			if reads.Load() > 4 {
				t.Errorf("%d reservations: %d reads of the API server, want 4 at most", n, reads.Load())
			}
		}
	}
}

// TestExpiredWhileBehind: while the copy is behind, an expired reservation
// whose claim the copy lacks is not told that it never had one.
func TestExpiredWhileBehind(t *testing.T) {
	ga := queueAssignment("ended", "gate.example.com", 0, v1alpha1.PhasePending, v1alpha1.ReasonUnschedulable)
	ga.Status.ClaimName = ClaimName(ga.Name)
	cluster := &memCluster{}
	old := cluster.copyNow()
	cluster.put(queueClaim(&ga, false))
	r := freshReconciler(old, cluster)
	r.cfg.Pools = []string{ga.Spec.Pool}
	try := func() time.Duration {
		t.Helper()
		claim, _, again, err := r.ensureClaim(t.Context(), &ga, true, teamAccessState{}, true, "", nil, &poolRulesState{})
		if claim != nil || err != nil {
			t.Fatalf("claim %v, %v", claim, err)
		}
		return again
	}
	if again := try(); again != freshCopyRetry || reservedReason(&ga) != v1alpha1.ReasonUnschedulable {
		t.Errorf("again in %s, %s; want again in %s and the status as it was", again, describe(&ga), freshCopyRetry)
	}
	cluster.drop(queueClaim(&ga, false)) // gone in both: now it is so
	r.fresh = newFreshCopy(old, cluster)
	if try(); reservedReason(&ga) != v1alpha1.ReasonWaitingForAllocation {
		t.Errorf("with a complete copy: %s, want it told that no claim was made", describe(&ga))
	}
}

// TestPollerWaitsForTheCopy: the usage poller of a controller waits for the
// controller's own first look.
func TestPollerWaitsForTheCopy(t *testing.T) {
	cluster := &memCluster{}
	old := cluster.copyNow()
	ga := queueAssignment("runs", "gate.example.com", 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	cluster.put(queueClaim(&ga, true))
	r := freshReconciler(old, cluster)
	p := r.newPoller(old, &fakeSource{}, ActivityConfig{Interval: time.Minute})
	if err := r.fresh.check(t.Context()); !errors.Is(err, errCopyBehind) || p.ready == nil || p.ready() {
		t.Fatalf("the poller reads a copy that is behind (%v)", err)
	}
	old.catchUp(cluster)
	r.fresh = newFreshCopy(old, cluster)
	if err := r.fresh.check(t.Context()); err != nil || !p.ready() {
		t.Errorf("the poller does not read a complete copy (%v)", err)
	}
}

// TestUnsureClaim: a claim that may not exist is held, but not in flight; its
// reservation keeps its place and its record of a missed turn; and a request
// that would join the waiting list is not refused because of it.
func TestUnsureClaim(t *testing.T) {
	const pool = "gate.example.com"
	cluster := &memCluster{}
	cluster.put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{teams.DefaultTeamKey: "t"}}})
	tried := queueAssignment("tried", pool, 1, v1alpha1.PhasePending, "")
	asks := queueAssignment("asks", pool, 2, v1alpha1.PhasePending, "")
	for _, ga := range []*v1alpha1.GPUReservation{&tried, &asks} {
		ga.Spec.Memory = sliceOf("20Gi")
		cluster.put(ga)
	}
	r := freshReconciler(cluster.copyNow(), cluster)
	q := r.queues.pool(pool)
	q.missedOwnTurn(tried.UID, time.Now())
	limit := resource.MustParse("20Gi")
	req := quota.Request{Team: "t", Pool: pool, Namespace: "ns", Memory: *asks.Spec.Memory}
	for _, unsure := range []bool{true, false} {
		if turn := (queueTurn{q: q}); unsure {
			turn.claimUnsure(&tried)
		} else {
			turn.claimCreated(&tried)
		}
		turn, v, err := r.enterPool(t.Context(), &asks, pool, nil)
		if err != nil {
			t.Fatal(err)
		}
		turn.done()
		if len(v.Held["t"]) != 1 {
			t.Errorf("unsure %v: held %v, want the claim", unsure, v.Held)
		}
		if inFlight := len(v.InFlight) == 1; inFlight == unsure || len(v.Waiting) == 1 != unsure {
			t.Errorf("unsure %v: in flight %v, waiting %v", unsure, names(v.InFlight), names(v.Waiting))
		}
		if _, kept := q.turns[tried.UID]; kept != unsure {
			t.Errorf("unsure %v: the record of its missed turn kept: %v", unsure, kept)
		}
		if msg := v.overWaitingLimit(&asks, req, quota.Limits{Team: &limit}, nil, 0); (msg == "") != unsure {
			t.Errorf("unsure %v: refused with %q", unsure, msg)
		}
	}
}
