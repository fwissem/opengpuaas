package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// statusClient also stores the status of a reservation, on the version that
// was read.
type statusClient struct{ nodesClient }

func (c statusClient) Status() client.SubResourceWriter {
	return reservationStatus{slotStatus{world: c.world}}
}

type reservationStatus struct{ slotStatus }

func (s reservationStatus) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	sent, ok := obj.(*v1alpha1.GPUReservation)
	if !ok {
		return s.slotStatus.Patch(ctx, obj, patch, opts...)
	}
	var now v1alpha1.GPUReservation
	if err := s.world.Get(ctx, client.ObjectKeyFromObject(sent), &now); err != nil {
		return err
	}
	if now.ResourceVersion != sent.ResourceVersion {
		return apierrors.NewConflict(schema.GroupResource{}, sent.Name, errors.New("changed"))
	}
	sent.Status.DeepCopyInto(&now.Status)
	s.world.put(&now)
	return nil
}

// running is a controller process whose whole reconcile runs in memory. Its
// reservation was made ago, for an hour, and holds a GPU, when held for the
// controller too; the duration counts from the hand-over.
func running(t *testing.T, ago time.Duration, held bool) *nodesWorld {
	t.Helper()
	n := placingWorld(t)
	n.slotProcess.client = statusClient{n.slotProcess.client.(nodesClient)}
	n.fresh = nil // its copy is complete
	s := n.teamPublisher.Settings()
	s.DurationFromReserved = true
	s.Reservation.Timed = map[string]reservation.Timed{teams.DefaultLevels()[0]: {Default: time.Hour, Maximum: 48 * time.Hour}}
	n.teamPublisher.settings.Store(&s)
	close(n.teamPublisher.ready)

	made := metav1.NewTime(time.Now().Add(-ago).Truncate(time.Second))
	ends := metav1.NewTime(made.Add(time.Hour))
	ga := n.ga
	ga.Generation, ga.CreationTimestamp, ga.Finalizers = 1, made, []string{Finalizer}
	ga.Spec.Duration = &metav1.Duration{Duration: time.Hour}
	ga.Status.ObservedGeneration, ga.Status.ExpiresAt, ga.Status.Phase = 1, &ends, v1alpha1.PhasePending
	ga.Status.Conditions = []metav1.Condition{
		{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonWaitingForAllocation, ObservedGeneration: 1},
		{Type: v1alpha1.ConditionPoolEnabled, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonPoolEnabled, ObservedGeneration: 1},
		{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonWithinMaximum, ObservedGeneration: 1}}
	if held {
		ga.Status.Phase, ga.Status.ReservedAt, ga.Status.Device, ga.Status.ResourcePool, ga.Status.Node = v1alpha1.PhaseReserved, &made, "gpu-0", "a", "a"
		ga.Status.Conditions[0].Status, ga.Status.Conditions[0].Reason = metav1.ConditionTrue, v1alpha1.ReasonReserved
	}
	claim := buildClaim(ga, slotModelPool, slotModelPool, nil)
	nameCards(claim, slotConfig.namedCards()[slotModelPool].text)
	if err := controllerutil.SetControllerReference(ga, claim, n.slotProcess.client.Scheme()); err != nil {
		t.Fatal(err)
	}
	claim.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
		Results: []resourcev1.DeviceRequestAllocationResult{{Request: claim.Spec.Devices.Requests[0].Name, Driver: slotModelPool, Pool: "a", Device: "gpu-0"}}}}
	claim.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{reservationEntry(ga)}
	n.put(ga, claim)
	n.claim = claim
	return n
}

// longer edits the duration as a user does.
func (n *nodesWorld) longer(t *testing.T, d time.Duration) {
	t.Helper()
	ga := n.asStored(t)
	ga.Generation++
	ga.Spec.Duration = &metav1.Duration{Duration: d}
	n.put(ga)
}

func (n *nodesWorld) asStored(t *testing.T) *v1alpha1.GPUReservation {
	t.Helper()
	var ga v1alpha1.GPUReservation
	if err := n.slotWorld.Get(t.Context(), client.ObjectKeyFromObject(n.ga), &ga); err != nil {
		t.Fatal(err)
	}
	return &ga
}

// reconciled is the reservation after a look with all that was changed.
func (n *nodesWorld) reconciled(t *testing.T) *v1alpha1.GPUReservation {
	t.Helper()
	n.copy.catchUp(n.slotWorld.memCluster)
	for _, f := range []*freshCopy{n.fresh, n.state.fresh} {
		if f != nil {
			f.looked = time.Time{}
		}
	}
	if _, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)}); err != nil {
		t.Fatal(err)
	}
	return n.asStored(t)
}

// access sets what the team may do in the pool.
func (n *nodesWorld) access(a v1alpha1.PoolAccess) {
	n.put(&v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "t"}, Spec: v1alpha1.GPUTeamSpec{Team: "t", Enabled: true,
		Pools: []v1alpha1.TeamPool{{Pool: slotModelPool, Access: a}}}})
}

// TestHandOverKeepsStoredTime: more time asked while the pool has no price
// does not come with the GPU: the hand-over counts what was granted, and the
// rest is given when there is a price.
func TestHandOverKeepsStoredTime(t *testing.T) {
	n := running(t, 10*time.Minute, false)
	n.settings(priced())
	n.longer(t, 20*time.Hour)
	before := time.Now().Truncate(time.Second)
	ga := n.reconciled(t)
	if !isReserved(ga) || ga.Status.ReservedAt == nil {
		t.Fatalf("not handed over: %+v", ga.Status)
	}
	if ends := ga.Status.ExpiresAt.Time; ends.Before(before.Add(time.Hour)) || ends.After(time.Now().Add(time.Hour)) {
		t.Errorf("ends %s, want an hour from the hand-over at %s", ends, before)
	}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolEnabled); c == nil ||
		!strings.Contains(c.Message, "asks for an expiry at "+ga.Status.ReservedAt.Add(20*time.Hour).UTC().Format(time.RFC3339)) {
		t.Errorf("told %+v, want the stored time from the hand-over", c)
	}
	n.settings(openSettings(slotModelPool))
	if ga = n.reconciled(t); !ga.Status.ExpiresAt.Time.Equal(ga.Status.ReservedAt.Add(20 * time.Hour).Truncate(time.Second)) {
		t.Errorf("with a price it ends %s, want 20 hours from %s", ga.Status.ExpiresAt, ga.Status.ReservedAt)
	}
}

// TestHandOverKeepsStoredTimeByHand: the same holds in a pool made by hand that
// is switched off, a deliberate change of 0.3: before, the time came with the GPU.
func TestHandOverKeepsStoredTimeByHand(t *testing.T) {
	n := running(t, 10*time.Minute, false)
	n.slots, n.cfg.ManagedPools = nil, nil
	off := openSettings(slotModelPool)
	off.Spec.Enabled = new(false)
	n.settings(off)
	n.longer(t, 20*time.Hour)
	ga := n.reconciled(t)
	if !isReserved(ga) || ga.Status.ExpiresAt.After(time.Now().Add(time.Hour)) {
		t.Fatalf("reserved %v, ends %s; want an hour from now", isReserved(ga), ga.Status.ExpiresAt)
	}
	n.settings(openSettings(slotModelPool))
	if ga = n.reconciled(t); !ga.Status.ExpiresAt.Time.Equal(ga.Status.ReservedAt.Add(20 * time.Hour).Truncate(time.Second)) {
		t.Errorf("switched on it ends %s, want 20 hours from %s", ga.Status.ExpiresAt, ga.Status.ReservedAt)
	}
}

// TestHandOverAfterTheEnd: a request that ended with more time stored, and whose
// GPU comes late, has no more than was granted.
func TestHandOverAfterTheEnd(t *testing.T) {
	n := running(t, 61*time.Minute, false)
	doubted := acceptedClass(slotModelPool, 1)
	refuse(doubted, poolguard.ReasonWrittenUnprotected)
	n.put(doubted) // holds more time, and lets the claim wait on
	n.longer(t, 20*time.Hour)
	claim := n.stored(t)
	allocation := claim.Status.Allocation
	claim.Status.Allocation = nil
	n.put(claim)
	n.reconciled(t)
	n.put(acceptedClass(slotModelPool, 1))
	n.reconciled(t) // the stored time is given up
	claim = n.stored(t)
	claim.Status.Allocation = allocation
	n.put(claim)
	if ga := n.reconciled(t); !isReserved(ga) || ga.Status.ExpiresAt.After(time.Now().Add(time.Hour)) {
		t.Errorf("reserved %v, ends %s; want at most an hour more", isReserved(ga), ga.Status.ExpiresAt)
	}
}

// TestStoredTimeNeverRevives: whatever closed the pool, time stored then is
// given to a reservation that still runs, never to one that has ended.
func TestStoredTimeNeverRevives(t *testing.T) {
	refused := func(n *nodesWorld, yes bool) {
		c := acceptedClass(slotModelPool, 1)
		if yes {
			c.Status.Accepted = nil
		}
		n.put(c)
	}
	left := func(n *nodesWorld, yes bool) {
		if n.put(acceptedClass(slotModelPool, 1)); yes {
			n.put(acceptedClass(slotModelPool, 1, "b"))
		}
	}
	for _, tt := range []struct {
		name  string
		close func(n *nodesWorld, yes bool)
	}{
		{"no price", func(n *nodesWorld, yes bool) {
			if n.settings(openSettings(slotModelPool)); yes {
				n.settings(priced())
			}
		}},
		{"no access", func(n *nodesWorld, yes bool) {
			if n.access(v1alpha1.PoolAccessOn); yes {
				n.access(v1alpha1.PoolAccessOff)
			}
		}},
		{"its class is not vouched for", refused},
		{"its node left", left},
	} {
		for _, ended := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				ago := 30 * time.Minute
				if ended {
					ago = 61 * time.Minute
				}
				n := running(t, ago, true)
				ends := n.ga.Status.ExpiresAt.DeepCopy()
				tt.close(n, true)
				n.longer(t, 5*time.Hour)
				if ga := n.reconciled(t); !ga.Status.ExpiresAt.Equal(ends) {
					t.Fatalf("closed: ends %s, want %s", ga.Status.ExpiresAt, ends)
				}
				tt.close(n, false)
				n.reconciled(t)
				ga := n.reconciled(t)
				if ended != ga.Status.ExpiresAt.Equal(ends) {
					t.Errorf("ended %v: open again it ends %s, was %s", ended, ga.Status.ExpiresAt, ends)
				}
			})
		}
	}
}

// TestPriceNotToldWithoutAccess: a team that has no access to a pool is told
// that, and neither that the pool has no price nor when it starts.
func TestPriceNotToldWithoutAccess(t *testing.T) {
	soon := priced(priceFrom(time.Now().Add(time.Hour), "1", ""))
	for _, tt := range []struct {
		name     string
		settings *v1alpha1.GPUPool
		access   v1alpha1.PoolAccess
		told     string // the reason of Reserved
		price    bool
	}{
		{"with access", soon, v1alpha1.PoolAccessOn, v1alpha1.ReasonNoPriceInForce, true},
		{"without", soon, v1alpha1.PoolAccessOff, v1alpha1.ReasonPoolNotOpen, false},
		{"without, price in force", openSettings(slotModelPool), v1alpha1.PoolAccessOff, v1alpha1.ReasonPoolNotOpen, false},
	} {
		for _, held := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				n := running(t, time.Minute, held)
				if !held {
					n.drop(n.claim)
				}
				n.settings(tt.settings)
				n.access(tt.access)
				n.longer(t, 5*time.Hour)
				ga := n.reconciled(t)
				if got := reservedReason(ga); !held && got != tt.told {
					t.Errorf("waits for %s, want %s", got, tt.told)
				}
				told := ""
				for _, c := range ga.Status.Conditions {
					told += c.Reason + ": " + c.Message + "\n"
				}
				events := n.recorder.(*record.FakeRecorder).Events
				for len(events) > 0 {
					told += <-events + "\n"
				}
				if got := strings.Contains(strings.ToLower(told), "price"); got != tt.price {
					t.Errorf("the price told: %v, want %v:\n%s", got, tt.price, told)
				}
				if on := meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionPoolAccess); on != (tt.access == v1alpha1.PoolAccessOn) {
					t.Errorf("PoolAccess %v", on)
				}
			})
		}
	}
}

// TestLooksAgainWhenThePriceStarts: no event tells that a price begins, so the
// reconcile comes back for it.
func TestLooksAgainWhenThePriceStarts(t *testing.T) {
	n := running(t, time.Minute, false)
	n.drop(n.claim)
	n.settings(priced(priceFrom(time.Now().Add(10*time.Minute), "1", "")))
	n.copy.catchUp(n.slotWorld.memCluster)
	res, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)})
	if err != nil || res.RequeueAfter < 9*time.Minute || res.RequeueAfter > 11*time.Minute {
		t.Errorf("looks again in %s, %v; want when the price starts, in 10 minutes", res.RequeueAfter, err)
	}
}

// asking is running with a request whose claim and allocation pod its
// controller has made, and that has no GPU yet.
func asking(t *testing.T) *nodesWorld {
	t.Helper()
	n := running(t, time.Minute, false)
	n.drop(n.claim)
	n.reconciled(t)
	n.reconciled(t)
	if n.stored(t) == nil || n.pod(t) == nil {
		t.Fatalf("claim made %v, pod made %v: %+v", n.stored(t) != nil, n.pod(t) != nil, n.asStored(t).Status.Conditions)
	}
	return n
}

// allocated gives the claim its GPU at the API server.
func (n *nodesWorld) allocated(t *testing.T) {
	t.Helper()
	c := n.stored(t)
	c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
		Results: []resourcev1.DeviceRequestAllocationResult{{Request: c.Spec.Devices.Requests[0].Name, Driver: slotModelPool, Pool: "a", Device: "gpu-0"}}}}
	c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{reservationEntry(n.ga)}
	n.put(c)
}

func (n *nodesWorld) team(enabled bool, a v1alpha1.PoolAccess) {
	n.put(&v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "t"}, Spec: v1alpha1.GPUTeamSpec{Team: "t", Enabled: enabled,
		Pools: []v1alpha1.TeamPool{{Pool: slotModelPool, Access: a}}}})
}

func (n *nodesWorld) namespace(team string) {
	n.put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{teams.DefaultTeamKey: team, teams.DefaultLevelKey: teams.DefaultLevels()[0]}}})
}

func (n *nodesWorld) withoutLevel() {
	n.put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{teams.DefaultTeamKey: "t"}}})
}

// closings are the ways a managed pool closes to a request, and what it is told.
var closings = []struct {
	name   string
	close  func(*nodesWorld)
	reason string
}{
	{"no price", func(n *nodesWorld) { n.settings(priced()) }, v1alpha1.ReasonNoPriceInForce},
	{"a price for whole cards only", func(n *nodesWorld) {
		gp := priced(priceFrom(time.Now().Add(-time.Hour), "", "1"))
		gp.Spec.Mode = v1alpha1.PoolModeWholeCard
		n.settings(gp)
	}, v1alpha1.ReasonNoPriceInForce},
	{"switched off", func(n *nodesWorld) {
		gp := openSettings(slotModelPool)
		gp.Spec.Enabled = new(false)
		n.settings(gp)
	}, v1alpha1.ReasonPoolDisabled},
	{"no access", func(n *nodesWorld) { n.team(true, v1alpha1.PoolAccessOff) }, v1alpha1.ReasonPoolNotOpen},
	{"team switched off", func(n *nodesWorld) { n.team(false, v1alpha1.PoolAccessOn) }, v1alpha1.ReasonTeamDisabled},
	{"another team", func(n *nodesWorld) { n.namespace("u") }, v1alpha1.ReasonTeamChanged},
}

func (n *nodesWorld) reopen() {
	n.settings(openSettings(slotModelPool))
	n.team(true, v1alpha1.PoolAccessOn)
	n.namespace("t")
}

// TestClaimTakenBackWhenThePoolCloses: a claim that has no GPU when its pool
// closes gets none: it goes with its allocation pod, the request waits and says
// why, and starts again when the pool opens. Also after a restart.
func TestClaimTakenBackWhenThePoolCloses(t *testing.T) {
	for _, tt := range closings {
		for _, restarted := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				n := asking(t)
				tt.close(n)
				if restarted {
					n.slots.id, n.fresh = "b", newFreshCopy(n.slotProcess.client, n.slotWorld.memCluster)
				}
				ga := n.reconciled(t)
				if n.stored(t) != nil || n.pod(t) != nil {
					t.Fatalf("claim there %v, pod there %v: %+v", n.stored(t) != nil, n.pod(t) != nil, ga.Status.Conditions)
				}
				if got := reservedReason(ga); got != tt.reason || ga.Status.Phase != v1alpha1.PhasePending {
					t.Errorf("%s, %s; want it waiting for %s", ga.Status.Phase, got, tt.reason)
				}
				if ga.Status.ReservedAt != nil || ga.Status.BilledSince != nil {
					t.Errorf("reserved at %v, billed since %v", ga.Status.ReservedAt, ga.Status.BilledSince)
				}
				events, told := n.recorder.(*record.FakeRecorder).Events, false
				for len(events) > 0 {
					told = strings.Contains(<-events, eventClaimDeleted) || told
				}
				if !told {
					t.Error("no event tells that the claim is gone")
				}
				if n.slot() != "" {
					t.Error("the slot is taken")
				}
				n.reopen()
				n.reconciled(t)
				if n.reconciled(t); n.stored(t) == nil || n.pod(t) == nil {
					t.Errorf("open again: claim %v, pod %v; %+v", n.stored(t) != nil, n.pod(t) != nil, n.asStored(t).Status.Conditions)
				}
			})
		}
	}
}

// TestCardThatCameWhileThePoolClosed: a claim that got its GPU before it could
// be taken back is kept, with its pod, and handed over.
func TestCardThatCameWhileThePoolClosed(t *testing.T) {
	for _, tt := range closings {
		for name, when := range map[string]func(*nodesWorld, func()){
			"before the look": func(_ *nodesWorld, came func()) { came() },
			"during it": func(n *nodesWorld, came func()) {
				n.live.teams = func() error { came(); return nil }
			},
		} {
			if name == "during it" && tt.reason == v1alpha1.ReasonTeamChanged {
				continue // reads no access
			}
			t.Run(tt.name+", "+name, func(t *testing.T) {
				n := asking(t)
				tt.close(n)
				n.copy.catchUp(n.slotWorld.memCluster)
				when(n, func() { n.allocated(t) })
				if _, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)}); err != nil {
					t.Fatal(err)
				}
				n.live.teams = nil
				if c := n.stored(t); c == nil || c.Status.Allocation == nil || n.pod(t) == nil {
					t.Fatalf("the claim with its GPU: %v, its pod there: %v", c, n.pod(t) != nil)
				}
				if ga := n.reconciled(t); !isReserved(ga) {
					t.Errorf("not handed over: %+v", ga.Status.Conditions)
				}
			})
		}
	}
}

// TestClaimStaysWhenTheNamespaceIsBack: the team and the level of the namespace
// come from the API server too, so a copy that is behind takes no claim back.
func TestClaimStaysWhenTheNamespaceIsBack(t *testing.T) {
	for name, left := range map[string]func(*nodesWorld){
		"another team": func(n *nodesWorld) { n.namespace("u") },
		"no team":      func(n *nodesWorld) { n.namespace("") },
		"no level":     (*nodesWorld).withoutLevel,
	} {
		t.Run(name, func(t *testing.T) {
			n := asking(t)
			left(n)
			n.copy.catchUp(n.slotWorld.memCluster)
			n.reopen()
			if _, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)}); err != nil {
				t.Fatal(err)
			}
			if n.stored(t) == nil || n.pod(t) == nil {
				t.Errorf("claim there %v, pod there %v: %+v", n.stored(t) != nil, n.pod(t) != nil, n.asStored(t).Status.Conditions)
			}
		})
	}
}

// TestLifetimeLimitNow: a Lifetime is judged by the limit that the API server
// has, also when the copy still has a higher one.
func TestLifetimeLimitNow(t *testing.T) {
	limited := func(gib string) *v1alpha1.GPUPool {
		limit := resource.MustParse(gib)
		gp := openSettings(slotModelPool)
		gp.Spec.LifetimeLimit = &limit
		return gp
	}
	for now, begins := range map[string]bool{"80Gi": true, "0": false} {
		n := running(t, 10*time.Minute, true)
		n.settings(limited("80Gi"))
		ga := n.asStored(t)
		ga.Generation++
		ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, approvalOf(v1alpha1.DecisionApproved, "")
		n.put(ga)
		n.copy.catchUp(n.slotWorld.memCluster)
		n.settings(limited(now))
		if _, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)}); err != nil {
			t.Fatal(err)
		}
		ga = n.asStored(t)
		if reservation.LifetimeActive(ga) != begins || (lifetimeReason(ga) == v1alpha1.ReasonOverLifetimeLimit) == begins {
			t.Errorf("limit now %s: active %v, told %s", now, reservation.LifetimeActive(ga), lifetimeReason(ga))
		}
	}
}

// TestClaimStaysWhileNothingIsKnown: what the API server does not tell takes no
// claim back and makes no allocation pod.
func TestClaimStaysWhileNothingIsKnown(t *testing.T) {
	n := asking(t)
	n.settings(priced())
	n.drop(n.pod(t))
	n.live.teams = func() error { return errNoAnswer }
	n.reconciled(t)
	if n.stored(t) == nil || n.pod(t) != nil {
		t.Errorf("claim there %v, pod made %v", n.stored(t) != nil, n.pod(t) != nil)
	}
}

// TestClaimOfAPoolByHandGoesOn: a pool made by hand that is switched off keeps
// the claims it has, as before.
func TestClaimOfAPoolByHandGoesOn(t *testing.T) {
	n := running(t, time.Minute, false)
	n.slots, n.cfg.ManagedPools = nil, nil
	n.drop(n.claim)
	n.reconciled(t)
	n.reconciled(t)
	off := openSettings(slotModelPool)
	off.Spec.Enabled = new(false)
	n.settings(off)
	if n.reconciled(t); n.stored(t) == nil || n.pod(t) == nil {
		t.Errorf("claim %v, pod %v", n.stored(t) != nil, n.pod(t) != nil)
	}
}

// TestLongerNeedsAccessNow: more time and a Lifetime ask the API server who has
// access, and are held when it was taken away or cannot be read.
func TestLongerNeedsAccessNow(t *testing.T) {
	for _, tt := range []struct {
		name string
		read func(*nodesWorld) error
		want string
	}{
		{"open", func(*nodesWorld) error { return nil }, ""},
		{"access taken away", func(n *nodesWorld) error { n.team(true, v1alpha1.PoolAccessOff); return nil }, "is not open to team t (SwitchedOff)"},
		{"team switched off", func(n *nodesWorld) error { n.team(false, v1alpha1.PoolAccessOn); return nil }, "team t is switched off"},
		{"not read", func(*nodesWorld) error { return errNoAnswer }, poolUncheckedHold},
		{"another team", func(n *nodesWorld) error { n.namespace("u"); return nil }, "(TeamChanged)"},
		{"no level", func(n *nodesWorld) error { n.withoutLevel(); return nil }, "is not open to team t (NoLevel)"},
	} {
		for _, kind := range []v1alpha1.ReservationKind{v1alpha1.KindTimed, v1alpha1.KindLifetime} {
			t.Run(tt.name+" "+string(kind), func(t *testing.T) {
				n := running(t, 10*time.Minute, true)
				ends := n.ga.Status.ExpiresAt.DeepCopy()
				n.longer(t, 5*time.Hour)
				if kind == v1alpha1.KindLifetime {
					limit := resource.MustParse("80Gi")
					gp := openSettings(slotModelPool)
					gp.Spec.LifetimeLimit = &limit
					n.settings(gp)
					ga := n.asStored(t)
					ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, approvalOf(v1alpha1.DecisionApproved, "")
					n.put(ga)
				}
				n.copy.catchUp(n.slotWorld.memCluster)
				if err := tt.read(n); err != nil { // the copy does not know
					n.live.teams = func() error { return err }
				}
				if _, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)}); err != nil {
					t.Fatal(err)
				}
				ga := n.asStored(t)
				longer := reservation.LifetimeActive(ga) || !ga.Status.ExpiresAt.Equal(ends)
				if longer != (tt.want == "") {
					t.Errorf("made longer: %v; ends %s, %+v", longer, ga.Status.ExpiresAt, ga.Status.Conditions)
				}
				told := ""
				for _, c := range ga.Status.Conditions {
					told += c.Message + "\n"
				}
				events := n.recorder.(*record.FakeRecorder).Events
				for len(events) > 0 {
					told += <-events + "\n"
				}
				if !strings.Contains(told, tt.want) {
					t.Errorf("not told %q:\n%s", tt.want, told)
				}
			})
		}
	}
}

// TestLongerAtTheLevelNow: more time that the level of the copy allows and the
// level of the namespace now does not is not given.
func TestLongerAtTheLevelNow(t *testing.T) {
	n := running(t, 10*time.Minute, true)
	lower := teams.DefaultLevels()[1]
	s := n.teamPublisher.Settings()
	s.Reservation.Timed[lower] = reservation.Timed{Default: time.Hour, Maximum: 24 * time.Hour}
	n.teamPublisher.settings.Store(&s)
	ends := n.ga.Status.ExpiresAt.DeepCopy()
	n.longer(t, 40*time.Hour)
	n.copy.catchUp(n.slotWorld.memCluster)
	n.put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{teams.DefaultTeamKey: "t", teams.DefaultLevelKey: lower}}})
	res, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)})
	if err != nil {
		t.Fatal(err)
	}
	if ga := n.asStored(t); !ga.Status.ExpiresAt.Equal(ends) || res.RequeueAfter <= 0 || res.RequeueAfter > noCapacityRequeue {
		t.Errorf("ends %s instead of %s, looks again in %s", ga.Status.ExpiresAt, ends, res.RequeueAfter)
	}
	if ga, most := n.reconciled(t), n.ga.Status.ReservedAt.Add(24*time.Hour); !ga.Status.ExpiresAt.Time.Equal(most) {
		t.Errorf("once the copy knows the level it ends %s, want the most of that level, %s", ga.Status.ExpiresAt, most)
	}
}

// TestLifetimeAtTheLastWord: what changes between the look at the pool and the
// start of a Lifetime counts: it is asked again under the pool's lock.
func TestLifetimeAtTheLastWord(t *testing.T) {
	limited := func(gib string) *v1alpha1.GPUPool {
		limit := resource.MustParse(gib)
		gp := openSettings(slotModelPool)
		gp.Spec.LifetimeLimit = &limit
		return gp
	}
	for name, tt := range map[string]struct {
		change func(*nodesWorld) error
		reason string
		says   string
	}{
		"nothing":           {func(*nodesWorld) error { return nil }, v1alpha1.ReasonLifetimeActive, ""},
		"limit lowered":     {func(n *nodesWorld) error { n.settings(limited("0")); return nil }, v1alpha1.ReasonOverLifetimeLimit, ""},
		"access taken away": {func(n *nodesWorld) error { n.team(true, v1alpha1.PoolAccessOff); return nil }, v1alpha1.ReasonNotRenewable, "(SwitchedOff)"},
		"team switched off": {func(n *nodesWorld) error { n.team(false, v1alpha1.PoolAccessOn); return nil }, v1alpha1.ReasonNotRenewable, "team t is switched off"},
		"another team":      {func(n *nodesWorld) error { n.namespace("u"); return nil }, v1alpha1.ReasonNotRenewable, "(TeamChanged)"},
		"no price": {func(n *nodesWorld) error {
			gp := limited("80Gi")
			gp.Status = priced().Status
			n.settings(gp)
			return nil
		}, v1alpha1.ReasonNotRenewable, "has no price in force"},
		"not read": {func(*nodesWorld) error { return errNoAnswer }, v1alpha1.ReasonNotRenewable, poolUncheckedHold},
	} {
		t.Run(name, func(t *testing.T) {
			n := running(t, 10*time.Minute, true)
			n.settings(limited("80Gi"))
			ga := n.asStored(t)
			ga.Generation++
			ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, approvalOf(v1alpha1.DecisionApproved, "")
			n.put(ga)
			n.copy.catchUp(n.slotWorld.memCluster)
			looks := 0
			n.live.fail = func(obj client.Object) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					if looks++; looks == 2 {
						return tt.change(n)
					}
				}
				return nil
			}
			res, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)})
			if err != nil {
				t.Fatal(err)
			}
			ga = n.asStored(t)
			c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionLifetime)
			if looks != 2 || c == nil || c.Reason != tt.reason || !strings.Contains(c.Message, tt.says) {
				t.Errorf("%d looks, told %+v, want %s %q", looks, c, tt.reason, tt.says)
			}
			if tt.reason != v1alpha1.ReasonLifetimeActive && (res.RequeueAfter <= 0 || res.RequeueAfter > createdClaimTTL) {
				t.Errorf("looks again in %s", res.RequeueAfter)
			}
		})
	}
}
