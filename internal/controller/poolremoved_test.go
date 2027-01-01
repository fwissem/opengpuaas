package controller

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// removedWorld is a nodesWorld whose allocation pod exists and whose pool was
// deleted since; the controller's copy shows both.
func removedWorld(t *testing.T) *nodesWorld {
	t.Helper()
	n := newNodesWorld(t, acceptedClass(slotModelPool, 1, "a"), "a")
	if _, err := n.allocate(t.Context(), n.ga, n.claim, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	n.deletePool()
	n.cached(t)
	recorded(n.told(t))
	return n
}

// told is the recorder of the world.
func (n *nodesWorld) told(t *testing.T) *record.FakeRecorder {
	t.Helper()
	rec, ok := n.recorder.(*record.FakeRecorder)
	if !ok {
		t.Fatalf("recorder %T", n.recorder)
	}
	return rec
}

// TestClaimOfAPoolBeingRemoved: a claim without a GPU is deleted with its
// pod, said once, in words that promise no other; the request is told to
// choose another pool. Whatever changed the claim meanwhile spares it.
func TestClaimOfAPoolBeingRemoved(t *testing.T) {
	look := func(t *testing.T, n *nodesWorld) error {
		t.Helper()
		_, again, after, err := n.nodesChanged(t.Context(), n.ga, n.claim)
		if err == nil && (!again || after != shortRequeue) {
			t.Errorf("again %t in %s, want a new look in %s", again, after, shortRequeue)
		}
		return err
	}

	t.Run("without a GPU", func(t *testing.T) {
		n := removedWorld(t)
		if err := look(t, n); err != nil {
			t.Fatal(err)
		}
		if n.stored(t) != nil || n.pod(t) != nil {
			t.Error("the claim or its pod is still there")
		}
		if n.ga.Status.Phase != v1alpha1.PhasePending || reservedReason(n.ga) != v1alpha1.ReasonPoolBeingRemoved || reservedMessage(n.ga) != poolRemovedText {
			t.Errorf("told %q, %q", reservedReason(n.ga), reservedMessage(n.ga))
		}
		ev := recorded(n.told(t))
		if len(ev) != 1 || !strings.HasPrefix(ev[0], corev1.EventTypeNormal+" "+eventClaimDeleted+" ") || !strings.Contains(ev[0], "is being removed") ||
			strings.Contains(ev[0], "again") || strings.Contains(ev[0], "recreated") {
			t.Errorf("events %q, want one that says why the claim is deleted", ev)
		}
		// The copy still shows the claim: nothing is said twice.
		if err := look(t, n); err != nil {
			t.Fatal(err)
		}
		if ev := recorded(n.told(t)); len(ev) != 0 {
			t.Errorf("events %q at the second look, want none", ev)
		}
	})

	for name, change := range map[string]func(*resourcev1.ResourceClaim){
		"allocated at that moment": func(c *resourcev1.ResourceClaim) { c.Status.Allocation = &resourcev1.AllocationResult{} },
		"changed at that moment":   func(c *resourcev1.ResourceClaim) { c.Labels = map[string]string{"x": "y"} },
	} {
		// Between the last read of the claim and its delete, and before it.
		for _, between := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", after the last read"}[between], func(t *testing.T) {
				n := removedWorld(t)
				do := func() {
					c := n.stored(t)
					change(c)
					n.put(c)
				}
				if between {
					n.client = beforeDelete{Client: n.client, do: do}
				} else {
					do()
				}
				if err := look(t, n); err != nil {
					t.Fatal(err)
				}
				if n.stored(t) == nil || n.pod(t) == nil {
					t.Error("the claim or its pod was deleted")
				}
				if ev := recorded(n.told(t)); len(ev) != 0 || reservedReason(n.ga) == v1alpha1.ReasonPoolBeingRemoved {
					t.Errorf("events %q, told %q, want nothing said of a claim that stays", ev, reservedReason(n.ga))
				}
			})
		}
	}

	t.Run("deleted by another at that moment", func(t *testing.T) {
		n := removedWorld(t)
		n.client = beforeDelete{Client: n.client, do: func() { n.drop(n.claim) }}
		if err := look(t, n); err != nil {
			t.Fatal(err)
		}
		if ev := recorded(n.told(t)); len(ev) != 0 || n.pod(t) != nil || reservedReason(n.ga) != v1alpha1.ReasonPoolBeingRemoved {
			t.Errorf("events %q, pod there %t, told %q, want the request told and no event", ev, n.pod(t) != nil, reservedReason(n.ga))
		}
	})

	t.Run("another's claim of the same name", func(t *testing.T) {
		n := removedWorld(t)
		c := n.stored(t)
		c.UID, c.OwnerReferences = "another", nil
		n.put(c)
		if err := look(t, n); err != nil {
			t.Fatal(err)
		}
		if got := n.stored(t); got == nil || got.UID != "another" {
			t.Error("another's claim was deleted")
		}
	})

	// It is a claim of the reservation, but not for the pool it asks for: a
	// mismatch, which verifyClaim refuses and nobody deletes.
	t.Run("a claim of another pool than the reservation's", func(t *testing.T) {
		n := removedWorld(t)
		n.ga.Spec.Pool = "another"
		if _, again, _, err := n.nodesChanged(t.Context(), n.ga, n.claim); again || err != nil {
			t.Errorf("again %t, %v, want the claim judged as it is", again, err)
		}
		if n.stored(t) == nil || reservedReason(n.ga) == v1alpha1.ReasonPoolBeingRemoved {
			t.Errorf("claim there %t, told %q", n.stored(t) != nil, reservedReason(n.ga))
		}
	})

	t.Run("no answer", func(t *testing.T) {
		for name, asked := range map[string]func(client.Object) bool{
			"to the pool":  func(o client.Object) bool { _, ok := o.(*v1alpha1.GPUPoolClass); return ok },
			"to the claim": func(o client.Object) bool { _, ok := o.(*resourcev1.ResourceClaim); return ok },
		} {
			n := removedWorld(t)
			n.live.fail = func(o client.Object) error {
				if asked(o) {
					return errors.New("no answer")
				}
				return nil
			}
			if err := look(t, n); err == nil {
				t.Errorf("%s: no error", name)
			}
			if n.stored(t) == nil || n.pod(t) == nil {
				t.Errorf("%s: the claim or its pod was deleted on a guess", name)
			}
			n.live.fail = nil
			if err := look(t, n); err != nil || n.stored(t) != nil {
				t.Errorf("%s: the next look: %v, claim there %t", name, err, n.stored(t) != nil)
			}
		}
	})

	t.Run("a refused request keeps its refusal", func(t *testing.T) {
		n := removedWorld(t)
		n.ga.Status.Phase = v1alpha1.PhaseFailed
		setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNameConflict, "x")
		if err := look(t, n); err != nil {
			t.Fatal(err)
		}
		if n.stored(t) != nil || n.ga.Status.Phase != v1alpha1.PhaseFailed || reservedReason(n.ga) != v1alpha1.ReasonNameConflict {
			t.Errorf("claim there %t, %s", n.stored(t) != nil, describe(n.ga))
		}
	})

	// The answer to its request came late: the slot still stands for it. Once
	// the claim is gone nothing would tell that it had come.
	t.Run("the slot stands for it", func(t *testing.T) {
		n := removedWorld(t)
		class := n.class()
		class.Status.Allocation = &v1alpha1.PoolAllocation{Controller: "a", Slot: &v1alpha1.PoolAllocationSlot{
			Namespace: n.ga.Namespace, Name: n.ga.Name, UID: n.ga.UID, Since: metav1.NewTime(n.now)}}
		n.put(class)
		n.cached(t)
		if err := look(t, n); err != nil {
			t.Fatal(err)
		}
		if n.stored(t) != nil || n.slot() != "" {
			t.Errorf("claim there %t, slot of %q, want both gone", n.stored(t) != nil, n.slot())
		}
	})
}

// beforeDelete does something just before each delete of a claim.
type beforeDelete struct {
	client.Client
	do func()
}

func (b beforeDelete) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*resourcev1.ResourceClaim); ok {
		b.do()
	}
	return b.Client.Delete(ctx, obj, opts...)
}

// TestRequestInAPoolBeingRemoved: a request without a claim is told to choose
// another pool, whatever else holds it, and nothing is made; a refused one
// keeps its refusal; a pod left by a stop between the two deletions goes.
func TestRequestInAPoolBeingRemoved(t *testing.T) {
	granted := teamAccessState{status: metav1.ConditionTrue}
	for _, tt := range []struct {
		name    string
		phase   v1alpha1.GPUReservationPhase
		reason  string
		expired bool
		team    teamAccessState
		want    string
	}{
		{name: "waiting", phase: v1alpha1.PhasePending, reason: v1alpha1.ReasonNoCapacity, team: granted, want: v1alpha1.ReasonPoolBeingRemoved},
		{name: "lost its claim while it ran", phase: v1alpha1.PhaseReserved, reason: v1alpha1.ReasonReserved, team: granted, want: v1alpha1.ReasonPoolBeingRemoved},
		{name: "its team is switched off", phase: v1alpha1.PhasePending, reason: v1alpha1.ReasonTeamDisabled,
			team: teamAccessState{status: metav1.ConditionFalse, reason: v1alpha1.ReasonTeamDisabled}, want: v1alpha1.ReasonPoolBeingRemoved},
		{name: "expired without a claim", phase: v1alpha1.PhasePending, reason: v1alpha1.ReasonWaitingForAllocation, expired: true, team: granted, want: v1alpha1.ReasonPoolBeingRemoved},
		{name: "refused for good", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonOverQuota, team: granted, want: v1alpha1.ReasonOverQuota},
		{name: "refused for its size", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonUnknownSize, team: granted, want: v1alpha1.ReasonUnknownSize},
		{name: "refused for the mode", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonPoolModeMismatch, team: granted, want: v1alpha1.ReasonPoolModeMismatch},
		{name: "name conflict", phase: v1alpha1.PhaseFailed, reason: v1alpha1.ReasonNameConflict, team: granted, want: v1alpha1.ReasonNameConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := removedWorld(t)
			n.drop(n.claim)
			n.cached(t)
			n.ga.Status.Phase, n.ga.Status.ClaimName = tt.phase, ClaimName(n.ga.Name)
			setCondition(n.ga, v1alpha1.ConditionReserved, map[bool]metav1.ConditionStatus{true: metav1.ConditionTrue, false: metav1.ConditionFalse}[tt.phase == v1alpha1.PhaseReserved], tt.reason, "x")
			for i := range 2 {
				before := n.ga.Status.DeepCopy()
				claim, created, after, err := n.ensureClaim(t.Context(), n.ga, tt.expired, tt.team, false, v1alpha1.PoolModeSliced, nil, &poolRulesState{poolRemoved: true})
				if claim != nil || created || after != 0 || err != nil {
					t.Fatalf("claim %v, created %t, again in %s, %v", claim, created, after, err)
				}
				if got := reservedReason(n.ga); got != tt.want || (n.ga.Status.Phase == v1alpha1.PhaseFailed) != (tt.phase == v1alpha1.PhaseFailed) {
					t.Errorf("phase %s, reason %q, want %q", n.ga.Status.Phase, got, tt.want)
				}
				if i == 1 && !equality.Semantic.DeepEqual(before, &n.ga.Status) {
					t.Error("the second look changes the status")
				}
			}
			if tt.phase != v1alpha1.PhaseFailed && (n.pod(t) != nil || reservedMessage(n.ga) != poolRemovedText) {
				t.Errorf("pod there %t, told %q", n.pod(t) != nil, reservedMessage(n.ga))
			}
			if n.claims() != 0 {
				t.Error("a claim was made")
			}
		})
	}
}

// TestClaimDeletedInAPoolBeingRemoved: somebody deletes the claim of a running
// reservation. In a pool being removed it is not promised another one.
func TestClaimDeletedInAPoolBeingRemoved(t *testing.T) {
	for _, removed := range []bool{true, false} {
		n := removedWorld(t)
		n.cfg.Pools = []string{n.ga.Spec.Pool}
		c := n.stored(t)
		c.DeletionTimestamp, c.Finalizers = &metav1.Time{Time: n.now}, []string{"resource.kubernetes.io/delete-protection"}
		c.Status.Allocation = &resourcev1.AllocationResult{}
		c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{reservationEntry(n.ga)}
		n.put(c)
		n.cached(t)
		n.client = patchedStatus{n.client}
		n.ga.Status.Phase = v1alpha1.PhaseReserved
		setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "x")
		if _, err := n.reconcileActive(t.Context(), n.ga, teamAccessState{status: metav1.ConditionTrue}, !removed, v1alpha1.PoolModeSliced, nil, &poolRulesState{poolRemoved: removed}); err != nil {
			t.Fatal(err)
		}
		said := strings.Join(append(recorded(n.told(t)), reservedMessage(n.ga)), " | ")
		if again := strings.Contains(said, "recreated"); again == removed || !strings.Contains(said, eventClaimDeleted) {
			t.Errorf("pool removed %t: said %q", removed, said)
		}
		if got := reservedReason(n.ga) == v1alpha1.ReasonPoolBeingRemoved; got != removed {
			t.Errorf("pool removed %t: reason %q", removed, reservedReason(n.ga))
		}
	}
}

// TestPodOfAClaimSomebodyDeleted: somebody deletes the claim of a request that
// waits in a pool being removed. Its allocation pod goes too.
func TestPodOfAClaimSomebodyDeleted(t *testing.T) {
	n := removedWorld(t)
	c := n.stored(t)
	c.DeletionTimestamp, c.Finalizers = &metav1.Time{Time: n.now}, []string{"resource.kubernetes.io/delete-protection"}
	n.put(c)
	n.cached(t)
	look := func() {
		t.Helper()
		if _, err := n.reconcileActive(t.Context(), n.ga, teamAccessState{status: metav1.ConditionTrue}, false, v1alpha1.PoolModeSliced, nil, &poolRulesState{poolRemoved: true}); err != nil {
			t.Fatal(err)
		}
	}
	look()
	n.drop(c)
	n.cached(t)
	look()
	if n.pod(t) != nil || reservedReason(n.ga) != v1alpha1.ReasonPoolBeingRemoved {
		t.Errorf("pod there %t, reason %q; want no pod and the request told", n.pod(t) != nil, reservedReason(n.ga))
	}
}

// TestRunningClaimMissingInTheCopy: in a pool being removed, a running
// reservation whose claim only the controller's copy does not show goes on with
// the claim the API server has; without an answer nothing is said.
func TestRunningClaimMissingInTheCopy(t *testing.T) {
	for _, tt := range []struct {
		name          string
		fail, another bool
		want          string // the reason of Reserved after the look
	}{
		{name: "it is there", want: v1alpha1.ReasonReserved},
		{name: "no answer", fail: true, want: v1alpha1.ReasonReserved},
		{name: "another has its name", another: true, want: v1alpha1.ReasonPoolBeingRemoved},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := removedWorld(t)
			c := n.stored(t)
			c.Status.Allocation = &resourcev1.AllocationResult{}
			if tt.another {
				c.UID, c.OwnerReferences = "another", nil
			}
			n.put(c)
			n.cached(t)
			if err := n.decide(t.Context()); err != nil { // started long ago, on a whole copy
				t.Fatal(err)
			}
			n.copy.drop(c)
			n.ga.Status.Phase, n.ga.Status.ClaimName, n.ga.Status.Device = v1alpha1.PhaseReserved, c.Name, "gpu-0"
			setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "x")
			before := n.ga.Status.DeepCopy()
			if tt.fail {
				n.live.fail = func(o client.Object) error {
					if _, ok := o.(*resourcev1.ResourceClaim); ok {
						return errors.New("no answer")
					}
					return nil
				}
			}
			claim, _, _, err := n.ensureClaim(t.Context(), n.ga, false, teamAccessState{status: metav1.ConditionTrue}, false, v1alpha1.PoolModeSliced, nil, &poolRulesState{poolRemoved: true})
			if (err != nil) != tt.fail || (claim != nil) != (!tt.fail && !tt.another) || claim != nil && claim.Status.Allocation == nil {
				t.Errorf("claim %v, error %v", claim, err)
			}
			if reservedReason(n.ga) != tt.want || !tt.another && !equality.Semantic.DeepEqual(before, &n.ga.Status) {
				t.Errorf("status changed: reason %q, want %q, device %q", reservedReason(n.ga), tt.want, n.ga.Status.Device)
			}
		})
	}
}

// patchedStatus accepts every patch of a status.
type patchedStatus struct{ client.Client }

func (p patchedStatus) Status() client.SubResourceWriter { return anyPatch{p.Client.Status()} }

type anyPatch struct{ client.SubResourceWriter }

func (anyPatch) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return nil
}

// poolStates are the states a reservation can be in when its pool goes or is
// switched off.
func poolStates(expires metav1.Time) map[string]*v1alpha1.GPUReservation {
	state := func(phase v1alpha1.GPUReservationPhase, status metav1.ConditionStatus, reason string) *v1alpha1.GPUReservation {
		ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}, Spec: v1alpha1.GPUReservationSpec{Pool: "p"},
			Status: v1alpha1.GPUReservationStatus{Phase: phase, ExpiresAt: expires.DeepCopy()}}
		setCondition(ga, v1alpha1.ConditionReserved, status, reason, "x")
		return ga
	}
	lifetime := state(v1alpha1.PhaseReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved)
	lifetime.Status.ExpiresAt, lifetime.Spec.Kind = nil, v1alpha1.KindLifetime
	lifetime.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	setCondition(lifetime, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive, "x")
	return map[string]*v1alpha1.GPUReservation{
		"running":  state(v1alpha1.PhaseReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved),
		"expired":  state(v1alpha1.PhaseExpired, metav1.ConditionTrue, v1alpha1.ReasonReserved),
		"lifetime": lifetime,
		"told":     state(v1alpha1.PhasePending, metav1.ConditionFalse, v1alpha1.ReasonPoolBeingRemoved),
		"pool off": state(v1alpha1.PhasePending, metav1.ConditionFalse, v1alpha1.ReasonPoolDisabled),
		"claim":    state(v1alpha1.PhasePending, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation),
		"refused":  state(v1alpha1.PhaseFailed, metav1.ConditionFalse, v1alpha1.ReasonOverQuota),
	}
}

func poolEnabledMessage(ga *v1alpha1.GPUReservation) string {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolEnabled); c != nil {
		return c.Message
	}
	return ""
}

// TestPoolRemovedTexts: each state has a sentence that is true of it
// (follow-up 471), and the same look twice says nothing more. A claim that may
// be getting its GPU just now is told nothing: "delete this request" would be
// wrong a moment later.
func TestPoolRemovedTexts(t *testing.T) {
	expires := metav1.NewTime(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	const runs = "pool p is being removed: this reservation keeps running until it expires at 2026-12-03T09:00:00Z; it cannot be renewed"
	const noOther = ". If it loses its GPU it cannot get another one here."
	want := map[string]string{
		"running":  runs + noOther,
		"expired":  runs + noOther,
		"lifetime": "The pool is being removed. This reservation has no end date and keeps its GPU until it is deleted.",
		"told":     poolRemovedText,
		"pool off": "",
		"claim":    "",
		"refused":  "Pool p is being removed. This request was refused and holds no GPU.",
	}
	for name, ga := range poolStates(expires) {
		rec := record.NewFakeRecorder(16)
		r := &GPUReservationReconciler{recorder: rec}
		for range 2 {
			r.applyPoolRemoved(ga, nil)
		}
		if got := poolEnabledMessage(ga); got != want[name] {
			t.Errorf("%s: %q, want %q", name, got, want[name])
		}
		if n := len(recorded(rec)); n != map[bool]int{true: 1}[want[name] != ""] {
			t.Errorf("%s: %d events", name, n)
		}
	}
	pending := time.Date(2026, 12, 3, 12, 0, 0, 0, time.FixedZone("plus2", 2*3600))
	ga := poolStates(expires)["running"]
	(&GPUReservationReconciler{recorder: record.NewFakeRecorder(1)}).applyPoolRemoved(ga, &pending)
	if got := poolEnabledMessage(ga); !strings.Contains(got, "an expiry at 2026-12-03T10:00:00Z, which is not applied") || !strings.HasSuffix(got, noOther) {
		t.Errorf("a renewal held back: %q", got)
	}
}

// TestPoolOffTexts: the same for a pool switched off.
func TestPoolOffTexts(t *testing.T) {
	expires := metav1.NewTime(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	off := func(rest string) string { return "pool p is switched off by an administrator: " + rest }
	runs := off("this reservation keeps running until it expires at 2026-12-03T09:00:00Z; it cannot be renewed and new reservations wait")
	want := map[string]string{
		"running": runs, "expired": runs,
		"lifetime": off("this reservation has no end date and keeps running; new reservations wait"),
		"pool off": poolOffMessage("p"),
		"claim":    off("this request waits for its GPU; new reservations wait"),
		"refused":  off("this request was refused and holds no GPU"),
	}
	for name, ga := range poolStates(expires) {
		if name == "told" {
			continue // a pool being removed is never switched on again
		}
		(&GPUReservationReconciler{recorder: record.NewFakeRecorder(1)}).applyPoolState(ga, false, poolGate{}, nil, nil)
		if got := poolEnabledMessage(ga); got != want[name] {
			t.Errorf("%s: %q, want %q", name, got, want[name])
		}
	}
}

// TestLifetimeInAPoolBeingRemoved (follow-up 470): an approval is never
// activated, whatever else holds it and whoever saw the removal first, and no
// text promises it. A refusal is said as ever.
func TestLifetimeInAPoolBeingRemoved(t *testing.T) {
	const pool = "gate.example.com"
	expires := metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
	until := "runs as Timed until " + expires.UTC().Format(time.RFC3339)
	approved := &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	refused := &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: "no"}
	for _, tt := range []struct {
		name     string
		approval *v1alpha1.Approval
		blocked  string
		live     bool // only the API server knows of the removal
		pending  bool
		reason   string
		want     string
	}{
		{name: "asked", reason: v1alpha1.ReasonAwaitingApproval, want: until + "; it cannot become Lifetime: pool " + pool + " is being removed"},
		{name: "approved", approval: approved, reason: v1alpha1.ReasonNotRenewable, want: "approved, but pool " + pool + " is being removed: it " + until + " and never becomes Lifetime"},
		{name: "approved, the team is off too", approval: approved, blocked: "the namespace's team access is not granted (TeamDisabled)", reason: v1alpha1.ReasonNotRenewable,
			want: "approved, but pool " + pool + " is being removed: it " + until + " and never becomes Lifetime"},
		{name: "approved, the copy does not show the removal", approval: approved, blocked: poolRemovedHold(pool), live: true, reason: v1alpha1.ReasonNotRenewable,
			want: "approved, but pool " + pool + " is being removed: it " + until + " and never becomes Lifetime"},
		{name: "approved, without a GPU", approval: approved, pending: true, reason: v1alpha1.ReasonNotRenewable,
			want: "approved, but pool " + pool + " is being removed: it " + until + " and never becomes Lifetime"},
		{name: "refused", approval: refused, reason: v1alpha1.ReasonApprovalRefused, want: "Lifetime refused: no; it " + until},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ga := approvedLifetime("life", pool, "ns", "gate-team", 0)
			ga.Spec.Approval, ga.Status.ExpiresAt = tt.approval, &expires
			if tt.pending {
				ga.Status.Phase = v1alpha1.PhasePending
				setCondition(&ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonPoolBeingRemoved, poolRemovedText)
			}
			r, rec := lifetimeReconciler("40Gi", ga)
			rules := lifetimeRules(t, r, pool, "gate-team")
			rules.poolRemoved = !tt.live
			if tt.live {
				rules.longerHeld = poolRemovedHold(pool)
			}
			var said map[string]int
			for range 2 {
				out, err := r.applyLifetime(t.Context(), &ga, tt.blocked, rules, time.Now())
				if err != nil || out != (lifetimeOutcome{}) {
					t.Fatalf("%+v, %v", out, err)
				}
				events := map[string]int{}
				for _, e := range recorded(rec) {
					events[strings.Fields(e)[1]]++
				}
				if said == nil {
					said = events
				} else if len(events) != 0 {
					t.Errorf("events %v at the second look", events)
				}
			}
			c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionLifetime)
			if c == nil || c.Reason != tt.reason || c.Message != tt.want || reservation.LifetimeActive(&ga) || !ga.Status.ExpiresAt.Equal(&expires) {
				t.Errorf("Lifetime %+v, want %s %q", c, tt.reason, tt.want)
			}
			want := map[string]int{}
			if tt.approval == approved {
				want[eventLifetimeApproved] = 1
			} else if tt.approval == refused {
				want[v1alpha1.ReasonApprovalRefused] = 1
			}
			if !maps.Equal(said, want) {
				t.Errorf("events %v, want %v", said, want)
			}
		})
	}
	// Taking the request back works as ever.
	ga := approvedLifetime("life", pool, "ns", "gate-team", 0)
	ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindTimed, nil
	setCondition(&ga, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval, "x")
	r, _ := lifetimeReconciler("40Gi", ga)
	if _, err := r.applyLifetime(t.Context(), &ga, "", poolRulesState{poolRemoved: true}, time.Now()); err != nil || lifetimeReason(&ga) != "" {
		t.Errorf("withdrawn: %v, Lifetime %q", err, lifetimeReason(&ga))
	}
}
