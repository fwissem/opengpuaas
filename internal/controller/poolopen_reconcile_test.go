package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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

// TestHandOverAfterTheEnd: a request that ended with more time stored, and whose
// GPU comes late, has no more than was granted.
func TestHandOverAfterTheEnd(t *testing.T) {
	n := running(t, 61*time.Minute, false)
	n.settings(priced())
	n.longer(t, 20*time.Hour)
	claim := n.stored(t)
	allocation := claim.Status.Allocation
	claim.Status.Allocation = nil
	n.put(claim)
	n.reconciled(t)
	n.settings(openSettings(slotModelPool))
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
				ga := n.reconciled(t)
				ga = n.reconciled(t)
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
