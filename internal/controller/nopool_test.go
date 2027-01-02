package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// TestConfigWithoutAPool: an empty list is what the last pool leaves behind,
// not a mistake; the other rules of the list stay.
func TestConfigWithoutAPool(t *testing.T) {
	c := Config{AllocationPodImage: "img"}
	if err := c.Validate(); err != nil {
		t.Errorf("no pool: %v", err)
	}
	if c.offersPool("") || c.offersPool("a") {
		t.Error("a pool is offered")
	}
	c = Config{AllocationPodImage: "img", ManagedPools: []string{"a"}}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "managed pool a is not one of the pools") {
		t.Errorf("a managed pool that is not listed: %v", err)
	}
}

func TestUnknownPoolMessage(t *testing.T) {
	for want, pools := range map[string][]string{
		"pool x is not offered; pools: a, b":          {"a", "b"},
		"pool x is not offered: there is no pool now": nil,
	} {
		if got := unknownPoolMessage("x", pools); got != want {
			t.Errorf("%v: %q, want %q", pools, got, want)
		}
	}
}

// TestReleaseWithoutAPool: the controller's copy of a claim whose pool is no
// longer listed is cut down to its identity. A release reads the claim from
// the API server then: it waits for the pods that use it and gives the GPU
// back, as in a listed pool.
func TestReleaseWithoutAPool(t *testing.T) {
	world := func(t *testing.T, pods ...*corev1.Pod) *nodesWorld {
		t.Helper()
		n := newNodesWorld(t, acceptedClass(slotModelPool, 1, "a"), "a")
		c := n.stored(t)
		c.Status.Allocation = &resourcev1.AllocationResult{}
		c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{reservationEntry(n.ga)}
		for _, p := range pods {
			n.put(p)
			c.Status.ReservedFor = append(c.Status.ReservedFor, resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: p.Name, UID: p.UID})
		}
		n.put(c)
		n.cached(t)
		for _, o := range n.copy.objs {
			if _, err := trimClaim(nil)(o); err != nil {
				t.Fatal(err)
			}
		}
		n.client = patchedStatus{n.client}
		n.ga.Status.Phase = v1alpha1.PhaseReserved
		setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, "x")
		return n
	}

	t.Run("a pod uses it", func(t *testing.T) {
		n := world(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: "ns", UID: "pod-1"}})
		if _, done, err := n.release(t.Context(), n.ga); done || err != nil {
			t.Fatalf("done %t, %v", done, err)
		}
		if !slices.Equal(n.ga.Status.Consumers, []string{"train"}) || n.ga.Status.PodsStopAt == nil {
			t.Errorf("consumers %v, pods stop at %v, want the release to wait for the pod", n.ga.Status.Consumers, n.ga.Status.PodsStopAt)
		}
	})

	t.Run("nobody uses it", func(t *testing.T) {
		n := world(t)
		var patched []string
		n.client = countedPatches{Client: n.client, names: &patched}
		for range 3 { // the end of the hold is stored first
			if _, done, err := n.release(t.Context(), n.ga); done || err != nil {
				t.Fatalf("done %t, %v", done, err)
			}
			if len(patched) > 0 {
				return
			}
		}
		t.Error("the reservation's entry stays in the claim: the GPU is never given back")
	})

	t.Run("a tenant's claim has its name", func(t *testing.T) {
		n := world(t)
		n.claim.Status = resourcev1.ResourceClaimStatus{} // only the controller writes the reservation's entry
		n.tenants(t, false)
		n.cached(t)
		n.copy.drop(n.stored(t)) // as the cache: only labelled ones
		n.ga.Finalizers = []string{Finalizer}
		freed := false
		n.client = finalizerPatch{Client: n.client, freed: &freed}
		for range 3 {
			if _, done, err := n.release(t.Context(), n.ga); err != nil {
				t.Fatalf("done %t, %v", done, err)
			}
			if freed {
				break
			}
		}
		if !freed || n.stored(t) == nil || n.ga.Status.PodsStopAt != nil {
			t.Errorf("released %t, claim there %t, pods stop at %v; want the release over and the tenant's claim left alone",
				freed, n.stored(t) != nil, n.ga.Status.PodsStopAt)
		}
	})

	t.Run("no answer", func(t *testing.T) {
		n := world(t)
		n.live.fail = func(o client.Object) error {
			if _, ok := o.(*resourcev1.ResourceClaim); ok {
				return apierrors.NewServiceUnavailable("no answer")
			}
			return nil
		}
		if _, done, err := n.release(t.Context(), n.ga); done || err == nil {
			t.Errorf("done %t, %v, want the release tried again", done, err)
		}
	})
}

// unlistedWorld is a controller started after the pool of a waiting request
// left the settings: its copy of the request's claim is cut down. change edits
// the claim the API server has; named: a pool the operator managed.
func unlistedWorld(t *testing.T, named bool, change func(*resourcev1.ResourceClaim)) *nodesWorld {
	t.Helper()
	n := newNodesWorld(t, acceptedClass(slotModelPool, 1, "a"), "a")
	if _, err := n.allocate(t.Context(), n.ga, n.claim, time.Now(), false); err != nil || n.pod(t) == nil {
		t.Fatalf("no allocation pod: %v", err)
	}
	c := n.stored(t)
	if !named {
		c.Spec, c.Annotations = buildClaim(n.ga, slotModelPool, slotModelPool, nil).Spec, nil
	}
	change(c)
	n.put(c)
	n.trimmed(t)
	n.slots, n.cfg.Pools = nil, []string{"other"}
	n.client = patchedStatus{n.client}
	if err := n.live.Get(t.Context(), client.ObjectKeyFromObject(n.ga), n.ga); err != nil {
		t.Fatal(err)
	}
	recorded(n.told(t))
	n.live.claims = 0
	return n
}

// trimmed brings the copy up to date, as the cache has it without the pool.
func (n *nodesWorld) trimmed(t *testing.T) {
	t.Helper()
	n.cached(t)
	for _, o := range n.copy.objs {
		if _, err := trimClaim([]string{"other"})(o); err != nil {
			t.Fatal(err)
		}
	}
}

// look is a reconcile, with the access a team has to the pool by default: none
// once the pool is not listed.
func (n *nodesWorld) look(t *testing.T) (ctrl.Result, error) {
	t.Helper()
	return n.reconcileActive(t.Context(), n.ga, teamAccessState{status: metav1.ConditionTrue}, true, v1alpha1.PoolModeSliced, nil,
		&poolRulesState{access: pools.Access{Open: n.cfg.offersPool(n.ga.Spec.Pool)}})
}

// otherOwner gives the name of the request's claim to a claim that is not the
// request's, with or without the label only the controller sets.
func (n *nodesWorld) otherOwner(t *testing.T, labelled bool) {
	t.Helper()
	c := n.claim.DeepCopy()
	c.OwnerReferences, c.UID = nil, "another"
	if !labelled {
		c.Labels = nil
	}
	n.put(c)
}

// tenants gives the name of the request's claim to what a tenant can make: a
// claim with the request as its controlling owner, without our label; with pod
// also a pod made like the allocation pod, in its place.
func (n *nodesWorld) tenants(t *testing.T, pod bool) {
	t.Helper()
	c := n.claim.DeepCopy()
	c.Labels, c.UID = nil, "a-tenants"
	n.put(c)
	if !pod {
		return
	}
	p := n.pod(t)
	n.drop(p)
	p.Labels, p.UID = nil, "a-tenants-pod"
	if isAllocationPod(p, n.ga) || !selfBoundedPod(p, n.ga) {
		t.Fatal("not the pod of a tenant that is taken for one of ours")
	}
	n.put(p)
}

func givenGPU(c *resourcev1.ResourceClaim) {
	c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
		Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: slotModelPool, Pool: "a", Device: "gpu-0"}}}}
}

// TestWaitingClaimWithoutAPool: a request has its claim and is not Reserved
// when its pool leaves the settings. Nobody else would take the claim back, and
// the scheduler may still give it a GPU, so the claim is judged as the API
// server has it.
func TestWaitingClaimWithoutAPool(t *testing.T) {
	t.Run("no GPU", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		for range 2 { // the second time there is nothing left to do
			if _, err := n.look(t); err != nil {
				t.Fatal(err)
			}
			n.trimmed(t)
		}
		if n.stored(t) != nil || n.pod(t) != nil {
			t.Errorf("claim there %t, allocation pod there %t; want both gone", n.stored(t) != nil, n.pod(t) != nil)
		}
		if n.ga.Status.Phase != v1alpha1.PhasePending || reservedReason(n.ga) != v1alpha1.ReasonUnknownPool {
			t.Errorf("phase %s, reason %s; want Pending, %s", n.ga.Status.Phase, reservedReason(n.ga), v1alpha1.ReasonUnknownPool)
		}
		if said := recorded(n.told(t)); len(said) != 1 || !strings.Contains(said[0], eventClaimDeleted) {
			t.Errorf("events %q, want one %s", said, eventClaimDeleted)
		}
	})

	// Without a DeviceClass in the world: what it says is not asked.
	for name, named := range map[string]bool{"a GPU": false, "a GPU, of a pool that was managed": true} {
		t.Run(name, func(t *testing.T) {
			n := unlistedWorld(t, named, givenGPU)
			for range 3 { // the allocation pod is taken away first
				if _, err := n.look(t); err != nil {
					t.Fatal(err)
				}
			}
			if said := recorded(n.told(t)); len(said) != 1 || !strings.Contains(said[0], eventReserved) || len(n.ga.Status.PendingCloses) != 0 {
				t.Errorf("events %q, ended holds %v; want one hold that goes on, so one bill", said, n.ga.Status.PendingCloses)
			}
			if n.stored(t) == nil || n.pod(t) != nil {
				t.Errorf("claim there %t, allocation pod there %t; want the claim only", n.stored(t) != nil, n.pod(t) != nil)
			}
			if !isReserved(n.ga) || n.ga.Status.Device != "gpu-0" {
				t.Errorf("phase %s, reason %s, device %q; want it reserved, so billed and stopped at its end",
					n.ga.Status.Phase, reservedReason(n.ga), n.ga.Status.Device)
			}
		})
	}

	t.Run("whole cards", func(t *testing.T) {
		n := unlistedWorld(t, false, func(c *resourcev1.ResourceClaim) {
			givenGPU(c)
			second := c.Status.Allocation.Devices.Results[0]
			second.Device = "gpu-1"
			c.Status.Allocation.Devices.Results = append(c.Status.Allocation.Devices.Results, second)
		})
		n.ga.Spec.Memory, n.ga.Spec.Cards = nil, new(int32(2))
		for range 2 {
			if _, err := n.look(t); err != nil {
				t.Fatal(err)
			}
		}
		if !isReserved(n.ga) || !slices.Equal(n.ga.Status.Devices, []string{"gpu-0", "gpu-1"}) {
			t.Errorf("phase %s, devices %v; want both cards reserved", n.ga.Status.Phase, n.ga.Status.Devices)
		}
	})

	t.Run("a hold that lost its GPU", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		n.ga.Status.Phase = v1alpha1.PhaseReserved
		setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "x")
		for range 2 {
			if _, err := n.look(t); err != nil {
				t.Fatal(err)
			}
			n.trimmed(t)
		}
		if n.stored(t) != nil || reservedReason(n.ga) != v1alpha1.ReasonUnknownPool || len(n.ga.Status.PendingCloses) != 1 {
			t.Errorf("claim there %t, reason %s, ended holds %v; want it gone and the bill ended once",
				n.stored(t) != nil, reservedReason(n.ga), n.ga.Status.PendingCloses)
		}
	})

	t.Run("the end has passed", func(t *testing.T) {
		n := unlistedWorld(t, false, givenGPU)
		n.ga.Status.ExpiresAt = &metav1.Time{Time: time.Now().Add(-time.Minute)}
		if _, err := n.look(t); err != nil {
			t.Fatal(err)
		}
		if n.ga.Status.Phase != v1alpha1.PhaseExpired || !isReserved(n.ga) || n.ga.Status.PodsStopAt == nil || n.pod(t) != nil {
			t.Errorf("phase %s, reserved %t, pods stop at %v, allocation pod there %t; want it billed and its pods stopped",
				n.ga.Status.Phase, isReserved(n.ga), n.ga.Status.PodsStopAt, n.pod(t) != nil)
		}
	})

	t.Run("a GPU given while it is deleted", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		n.client = lateChange{n.client, func(o client.Object) error {
			if _, ok := o.(*resourcev1.ResourceClaim); ok {
				won := n.stored(t)
				givenGPU(won)
				n.put(won)
			}
			return nil
		}}
		if res, err := n.look(t); err != nil || res.RequeueAfter == 0 {
			t.Errorf("%+v, %v; want a new look", res, err)
		}
		if n.stored(t) == nil || len(recorded(n.told(t))) != 0 {
			t.Error("the claim that got its GPU is not left alone")
		}
		if _, err := n.look(t); err != nil || !isReserved(n.ga) {
			t.Errorf("phase %s, %v; want it reserved", n.ga.Status.Phase, err)
		}
	})

	t.Run("the pod is placed while it is deleted", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		n.client = lateChange{n.client, func(o client.Object) error {
			won, pod := n.stored(t), n.pod(t)
			if _, ok := o.(*corev1.Pod); ok && won != nil && won.Status.Allocation == nil {
				givenGPU(won)
				pod.Spec.NodeName = "a"
				n.put(won, pod)
			}
			return nil
		}}
		if res, err := n.look(t); err != nil || res.RequeueAfter == 0 {
			t.Errorf("%+v, %v; want a new look", res, err)
		}
		if n.stored(t) == nil || n.pod(t) == nil {
			t.Errorf("claim there %t, pod there %t; want both left alone", n.stored(t) != nil, n.pod(t) != nil)
		}
		for range 2 {
			if _, err := n.look(t); err != nil {
				t.Fatal(err)
			}
		}
		if !isReserved(n.ga) {
			t.Errorf("phase %s; want it reserved", n.ga.Status.Phase)
		}
	})

	t.Run("the pod changes while it is deleted", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		changed := false
		n.client = lateChange{n.client, func(o client.Object) error {
			if _, ok := o.(*corev1.Pod); ok && !changed {
				changed = true
				n.put(n.pod(t))
			}
			return nil
		}}
		for i := range 2 {
			if _, err := n.look(t); err != nil {
				t.Fatal(err)
			}
			if i == 0 && n.stored(t) == nil && n.pod(t) != nil {
				t.Fatal("the claim went before its pod")
			}
		}
		if n.stored(t) != nil || n.pod(t) != nil {
			t.Errorf("claim there %t, pod there %t; want both gone", n.stored(t) != nil, n.pod(t) != nil)
		}
	})

	t.Run("the pod is on a node and the claim has no GPU", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		pod := n.pod(t)
		pod.Spec.NodeName = "a"
		n.put(pod)
		if _, err := n.look(t); err != nil {
			t.Fatal(err)
		}
		if n.stored(t) != nil || n.pod(t) != nil {
			t.Errorf("claim there %t, pod there %t; want both gone", n.stored(t) != nil, n.pod(t) != nil)
		}
	})

	for _, step := range []string{"read", "delete"} {
		t.Run("the "+step+" of the pod fails once", func(t *testing.T) {
			n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
			left := 1
			fail := func(o client.Object) error {
				if _, ok := o.(*corev1.Pod); ok && left > 0 {
					left--
					return apierrors.NewServiceUnavailable("no answer")
				}
				return nil
			}
			if step == "read" {
				n.live.fail = fail
			} else {
				n.client = lateChange{n.client, fail}
			}
			if _, err := n.look(t); err == nil || n.stored(t) == nil {
				t.Errorf("error %v, claim there %t; want the error, and the claim kept for the next look", err, n.stored(t) != nil)
			}
			n.trimmed(t)
			if _, err := n.look(t); err != nil || n.stored(t) != nil || n.pod(t) != nil {
				t.Errorf("error %v, claim there %t, pod there %t; want both gone", err, n.stored(t) != nil, n.pod(t) != nil)
			}
		})
	}

	t.Run("the claim goes while its pod is looked up", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		n.live.fail = func(o client.Object) error {
			if _, ok := o.(*corev1.Pod); ok && n.stored(t) != nil {
				return n.client.Delete(t.Context(), n.stored(t))
			}
			return nil
		}
		if _, err := n.look(t); err != nil || n.stored(t) != nil || n.pod(t) != nil {
			t.Errorf("error %v, claim there %t, pod there %t; want no pod left behind", err, n.stored(t) != nil, n.pod(t) != nil)
		}
	})

	t.Run("the pod is placed before it is looked up", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		n.live.fail = func(o client.Object) error {
			if won := n.stored(t); won.Status.Allocation == nil {
				if _, ok := o.(*corev1.Pod); ok {
					pod := n.pod(t)
					givenGPU(won)
					pod.Spec.NodeName = "a"
					n.put(won, pod)
				}
			}
			return nil
		}
		if res, err := n.look(t); err != nil || res.RequeueAfter == 0 || n.stored(t) == nil || n.pod(t) == nil {
			t.Errorf("%+v, %v, claim there %t, pod there %t; want both left alone and a new look", res, err, n.stored(t) != nil, n.pod(t) != nil)
		}
	})

	t.Run("somebody else deleted the claim", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		if err := n.client.Delete(t.Context(), n.stored(t)); err != nil {
			t.Fatal(err)
		}
		n.trimmed(t)
		left := 1
		n.live.fail = func(o client.Object) error {
			if _, ok := o.(*corev1.Pod); ok && left > 0 {
				left--
				return apierrors.NewServiceUnavailable("no answer")
			}
			return nil
		}
		if _, err := n.look(t); err == nil {
			t.Error("the pod cannot be read, and no error")
		}
		for range 2 {
			if _, err := n.look(t); err != nil {
				t.Fatal(err)
			}
		}
		if n.pod(t) != nil || reservedReason(n.ga) != v1alpha1.ReasonUnknownPool {
			t.Errorf("pod there %t, reason %s; want no pod left behind", n.pod(t) != nil, reservedReason(n.ga))
		}
	})

	t.Run("only the copy has no claim", func(t *testing.T) {
		n := unlistedWorld(t, false, givenGPU)
		if err := n.decide(t.Context()); err != nil { // past the check of a start
			t.Fatal(err)
		}
		n.copy.drop(n.claim)
		if res, err := n.look(t); err != nil || res.RequeueAfter == 0 || n.pod(t) == nil || reservedReason(n.ga) != v1alpha1.ReasonUnknownPool {
			t.Errorf("%+v, %v, pod there %t; want the pod of a claim with a GPU left alone, and a new look", res, err, n.pod(t) != nil)
		}
	})

	// Whatever a look says of a request without a claim, the pod goes, and a
	// claim the copy does not show keeps a hold as it is.
	refused := func(n *nodesWorld) {
		n.ga.Status.Phase = v1alpha1.PhaseFailed
		setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverQuota, "x")
	}
	ended := func(n *nodesWorld) { n.ga.Status.ExpiresAt = &metav1.Time{Time: time.Now().Add(-time.Minute)} }
	on := teamAccessState{status: metav1.ConditionTrue}
	off := teamAccessState{status: metav1.ConditionFalse, reason: v1alpha1.ReasonTeamDisabled}
	for name, tt := range map[string]struct {
		state   func(*nodesWorld)
		team    teamAccessState
		poolErr error
		phase   v1alpha1.GPUReservationPhase
		want    string
	}{
		"the end has passed":                                      {ended, on, nil, v1alpha1.PhaseExpired, v1alpha1.ReasonUnknownPool},
		"the team is off":                                         {func(*nodesWorld) {}, off, nil, v1alpha1.PhasePending, v1alpha1.ReasonUnknownPool},
		"the namespace cannot be read":                            {func(*nodesWorld) {}, teamAccessState{status: metav1.ConditionUnknown, err: errors.New("x")}, nil, v1alpha1.PhasePending, v1alpha1.ReasonUnknownPool},
		"the settings cannot be read":                             {func(*nodesWorld) {}, on, errors.New("x"), v1alpha1.PhasePending, v1alpha1.ReasonUnknownPool},
		"it was refused":                                          {refused, on, nil, v1alpha1.PhaseFailed, v1alpha1.ReasonOverQuota},
		"it was refused and has ended":                            {func(n *nodesWorld) { refused(n); ended(n) }, on, nil, v1alpha1.PhaseExpired, v1alpha1.ReasonUnknownPool},
		"the claim of its name is not it":                         {func(n *nodesWorld) { n.otherOwner(t, true) }, on, nil, v1alpha1.PhaseFailed, v1alpha1.ReasonNameConflict},
		"another has the name, unlabelled":                        {func(n *nodesWorld) { n.otherOwner(t, false) }, on, nil, v1alpha1.PhasePending, v1alpha1.ReasonUnknownPool},
		"a tenant's claim has the name and names us as its owner": {func(n *nodesWorld) { n.tenants(t, false) }, on, nil, v1alpha1.PhasePending, v1alpha1.ReasonUnknownPool},
		"a tenant's claim and pod have the names":                 {func(n *nodesWorld) { n.tenants(t, true) }, on, nil, v1alpha1.PhasePending, v1alpha1.ReasonUnknownPool},
		"a hold, and a tenant's claim has the name": {func(n *nodesWorld) {
			n.tenants(t, false)
			n.ga.Status.Phase = v1alpha1.PhaseReserved
			setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "x")
		}, on, nil, v1alpha1.PhasePending, v1alpha1.ReasonUnknownPool},
	} {
		for how, live := range map[string]bool{"": false, ", read from the API server": true} {
			t.Run("no claim, "+name+how, func(t *testing.T) {
				n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
				n.drop(n.claim)
				tt.state(n)
				n.trimmed(t)
				if c := n.stored(t); c != nil && c.Labels[LabelPartOf] == "" { // as the cache: only labelled ones
					n.copy.drop(c)
				}
				if err := n.decide(t.Context()); err != nil {
					t.Fatal(err)
				}
				there := n.stored(t) != nil
				for i := range 2 {
					if live { // as whileBehind
						n.readLive()
					}
					res, err := n.reconcileActive(t.Context(), n.ga, tt.team, true, v1alpha1.PoolModeSliced, tt.poolErr, &poolRulesState{})
					if err != nil {
						t.Fatal(err)
					}
					if i == 0 && (res.RequeueAfter == 0 || res.RequeueAfter > shortRequeue) {
						t.Errorf("look again in %s, want it soon: the pod may have changed", res.RequeueAfter)
					}
					if i == 1 && res.RequeueAfter != 0 && res.RequeueAfter <= shortRequeue {
						t.Errorf("look again in %s, want no short timer once the pod is gone", res.RequeueAfter)
					}
				}
				if n.pod(t) != nil || (n.stored(t) != nil) != there || n.ga.Status.Phase != tt.phase || reservedReason(n.ga) != tt.want {
					t.Errorf("pod there %t, claim there %t (before %t), phase %s, reason %s; want no pod, the claim as it was, %s, %s",
						n.pod(t) != nil, n.stored(t) != nil, there, n.ga.Status.Phase, reservedReason(n.ga), tt.phase, tt.want)
				}
			})
		}
	}

	t.Run("a hold that has ended, a tenant's claim has the name, and the copy is behind", func(t *testing.T) {
		n := running(t, 2*time.Hour, true)
		n.cfg.Pools, n.slots = []string{"other"}, nil
		pod := buildAllocationPod(n.ga, n.claim.Name, "img", nil)
		if err := controllerutil.SetControllerReference(n.ga, pod, n.client.Scheme()); err != nil {
			t.Fatal(err)
		}
		n.claim.Status = resourcev1.ResourceClaimStatus{}
		n.tenants(t, false)
		unseen := n.claim.DeepCopy()
		unseen.Name, unseen.UID, unseen.OwnerReferences = "gpur-unseen", "unseen", nil
		n.put(pod, unseen)
		caughtUp := func() { // as the cache: only labelled claims
			n.copy.catchUp(n.slotWorld.memCluster)
			n.copy.drop(n.claim)
		}
		caughtUp()
		n.copy.drop(unseen)
		n.fresh = newFreshCopy(n.copy, n.slotWorld.memCluster)
		look := func() ctrl.Result {
			t.Helper()
			res, err := n.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n.ga)})
			if err != nil {
				t.Fatal(err)
			}
			return res
		}
		for i := range 2 {
			if res, got := look(), n.asStored(t); res.RequeueAfter == 0 || !isReserved(got) || len(got.Status.PendingCloses) != 0 {
				t.Errorf("look %d: %+v, %s; want the hold judged once the copy is complete", i, res, describe(got))
			}
		}
		if ok, _ := n.fresh.passed(); ok || n.pod(t) != nil || n.stored(t) == nil {
			t.Errorf("copy complete %t, pod there %t, claim there %t; want only the pod gone", ok, n.pod(t) != nil, n.stored(t) != nil)
		}
		n.fresh = nil // the copy is complete now
		caughtUp()
		look()
		first := n.asStored(t)
		caughtUp()
		if res, got := look(), n.asStored(t); res.RequeueAfter != 0 && res.RequeueAfter <= shortRequeue || got.Status.Phase != v1alpha1.PhaseExpired ||
			reservedReason(got) != v1alpha1.ReasonUnknownPool || len(first.Status.PendingCloses) != 1 || len(got.Status.PendingCloses) != 0 || n.stored(t) == nil {
			t.Errorf("%+v, %s, ended holds %v then %v, claim there %t; want it expired, ended once, and the tenant's claim as it was",
				res, describe(got), first.Status.PendingCloses, got.Status.PendingCloses, n.stored(t) != nil)
		}
	})

	for name, refuse := range map[string]func(*nodesWorld, *v1alpha1.GPUReservation){
		"": func(n *nodesWorld, _ *v1alpha1.GPUReservation) { n.cfg.Pools, n.slots = []string{"other"}, nil },
		", a listed pool": func(_ *nodesWorld, ga *v1alpha1.GPUReservation) {
			ga.Spec.Duration = &metav1.Duration{Duration: 100 * time.Hour} // over the maximum
		},
	} {
		t.Run("no claim, its first status was lost"+name, func(t *testing.T) {
			n := running(t, time.Minute, false)
			ga := n.asStored(t)
			refuse(n, ga)
			ga.Status = v1alpha1.GPUReservationStatus{}
			pod := buildAllocationPod(ga, n.claim.Name, "img", nil)
			if err := controllerutil.SetControllerReference(ga, pod, n.client.Scheme()); err != nil {
				t.Fatal(err)
			}
			n.drop(n.claim)
			n.put(ga, pod)
			if got := n.reconciled(t); got.Status.Phase != v1alpha1.PhaseFailed || n.pod(t) != nil {
				t.Errorf("phase %s, pod there %t; want it refused and no pod", got.Status.Phase, n.pod(t) != nil)
			}
		})
	}

	for name, tm := range map[string]teamAccessState{"": on, ", its namespace cannot be read": {status: metav1.ConditionUnknown, err: errors.New("x")}} {
		t.Run("a hold whose claim only the copy does not show"+name, func(t *testing.T) {
			n := unlistedWorld(t, false, givenGPU)
			for range 2 {
				if _, err := n.look(t); err != nil {
					t.Fatal(err)
				}
			}
			if !isReserved(n.ga) {
				t.Fatal("not reserved")
			}
			if err := n.decide(t.Context()); err != nil {
				t.Fatal(err)
			}
			n.copy.drop(n.claim)
			if _, err := n.reconcileActive(t.Context(), n.ga, tm, true, v1alpha1.PoolModeSliced, nil, &poolRulesState{}); err != nil {
				t.Fatal(err)
			}
			if !isReserved(n.ga) || len(n.ga.Status.PendingCloses) != 0 {
				t.Errorf("reserved %t, ended holds %v; want the hold and its bill to go on", isReserved(n.ga), n.ga.Status.PendingCloses)
			}
		})
	}

	t.Run("a hold whose claim lost our label", func(t *testing.T) {
		n := unlistedWorld(t, false, givenGPU)
		for range 2 {
			if _, err := n.look(t); err != nil {
				t.Fatal(err)
			}
		}
		if err := n.decide(t.Context()); err != nil || !isReserved(n.ga) {
			t.Fatalf("%v, reserved %t", err, isReserved(n.ga))
		}
		c := n.stored(t)
		c.Labels, c.Status.ReservedFor = nil, []resourcev1.ResourceClaimConsumerReference{reservationEntry(n.ga)}
		n.put(c)
		n.copy.drop(c)
		if _, err := n.look(t); err != nil || !isReserved(n.ga) || len(n.ga.Status.PendingCloses) != 0 {
			t.Errorf("%v, reserved %t, ended holds %v; want the hold and its bill to go on by our entry", err, isReserved(n.ga), n.ga.Status.PendingCloses)
		}
	})

	t.Run("no claim, and that cannot be read", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		n.drop(n.claim)
		n.trimmed(t)
		n.live.fail = func(o client.Object) error {
			if _, ok := o.(*resourcev1.ResourceClaim); ok {
				return apierrors.NewServiceUnavailable("no answer")
			}
			return nil
		}
		if _, err := n.look(t); err == nil || n.pod(t) == nil {
			t.Errorf("error %v, pod there %t; want the error and the pod kept", err, n.pod(t) != nil)
		}
	})

	t.Run("no claim, and the pod changes while it is deleted", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		n.drop(n.claim)
		n.trimmed(t)
		changed := false
		n.client = lateChange{n.client, func(o client.Object) error {
			if _, ok := o.(*corev1.Pod); ok && !changed {
				changed = true
				n.put(n.pod(t))
			}
			return nil
		}}
		if res, err := n.look(t); err != nil || res.RequeueAfter == 0 || n.pod(t) == nil {
			t.Errorf("%+v, %v, pod there %t; want it kept, and a new look", res, err, n.pod(t) != nil)
		}
		if _, err := n.look(t); err != nil || n.pod(t) != nil {
			t.Errorf("%v, pod there %t; want it gone", err, n.pod(t) != nil)
		}
	})

	t.Run("the claim is being deleted, the end has passed and the pod cannot be read", func(t *testing.T) {
		n := unlistedWorld(t, false, func(c *resourcev1.ResourceClaim) {
			givenGPU(c)
			c.DeletionTimestamp, c.Finalizers = &metav1.Time{Time: time.Now()}, []string{resourcev1.Finalizer}
		})
		ended(n)
		n.live.fail = func(o client.Object) error {
			if _, ok := o.(*corev1.Pod); ok {
				return apierrors.NewServiceUnavailable("no answer")
			}
			return nil
		}
		if _, err := n.look(t); err == nil || n.ga.Status.Phase != v1alpha1.PhaseExpired {
			t.Errorf("error %v, phase %s; want the error, and Expired", err, n.ga.Status.Phase)
		}
	})

	// The claim ends with its GPU, and the reservation has no entry in it yet.
	for _, used := range []bool{false, true} {
		t.Run(fmt.Sprintf("the claim is being deleted without our entry, used by a user's pod %t", used), func(t *testing.T) {
			n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
			c, pod := n.stored(t), n.pod(t)
			givenGPU(c)
			c.DeletionTimestamp, c.Finalizers = &metav1.Time{Time: time.Now()}, []string{resourcev1.Finalizer}
			c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{{Resource: "pods", Name: pod.Name, UID: pod.UID}}
			if used {
				c.Status.ReservedFor = append(c.Status.ReservedFor, resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: "train", UID: "uid-train"})
			}
			n.put(c)
			n.trimmed(t)
			if _, err := n.look(t); err != nil || (n.pod(t) != nil) != used {
				t.Errorf("%v, pod there %t; want it there only beside a user's pod", err, n.pod(t) != nil)
			}
			if reservedReason(n.ga) != v1alpha1.ReasonUnknownPool {
				t.Errorf("reason %s", reservedReason(n.ga))
			}
		})
	}

	t.Run("a hold that lost its GPU and a claim that cannot be deleted", func(t *testing.T) {
		n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
		n.ga.Status.Phase = v1alpha1.PhaseReserved
		setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "x")
		n.client = lateChange{n.client, func(o client.Object) error {
			if _, ok := o.(*resourcev1.ResourceClaim); ok {
				return apierrors.NewForbidden(resourcev1.Resource("resourceclaims"), o.GetName(), nil)
			}
			return nil
		}}
		for range 2 {
			orig := n.ga.DeepCopy()
			res, err := n.look(t)
			if err == nil {
				t.Fatal("no error")
			}
			n.events = &eventBuffer{target: n.recorder}
			if _, err = n.finish(t.Context(), orig, n.ga, res, err); err == nil || !n.events.committed {
				t.Errorf("error %v, status written %t; want both", err, n.events.committed)
			}
		}
		if isReserved(n.ga) || len(n.ga.Status.PendingCloses) != 1 {
			t.Errorf("reserved %t, ended holds %v; want the bill ended once", isReserved(n.ga), n.ga.Status.PendingCloses)
		}
	})

	t.Run("the claim is being deleted", func(t *testing.T) {
		n := unlistedWorld(t, false, func(c *resourcev1.ResourceClaim) {
			givenGPU(c)
			c.DeletionTimestamp, c.Finalizers = &metav1.Time{Time: time.Now()}, []string{resourcev1.Finalizer}
			c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{{APIGroup: v1alpha1.GroupVersion.Group, Resource: "gpureservations", Name: "r0", UID: "uid-0"}}
		})
		if _, err := n.look(t); err != nil {
			t.Fatal(err)
		}
		said := strings.Join(append(recorded(n.told(t)), reservedMessage(n.ga)), " | ")
		if strings.Contains(said, "recreated") || !strings.Contains(said, "while its pool is not offered") || !strings.Contains(said, eventClaimDeleted) || reservedReason(n.ga) != v1alpha1.ReasonUnknownPool {
			t.Errorf("reason %s, said %q; want that the pool is not offered and no promise", reservedReason(n.ga), said)
		}
	})

	t.Run("no answer", func(t *testing.T) {
		n := unlistedWorld(t, false, givenGPU)
		n.live.fail = func(o client.Object) error {
			if _, ok := o.(*resourcev1.ResourceClaim); ok {
				return apierrors.NewServiceUnavailable("no answer")
			}
			return nil
		}
		before := reservedReason(n.ga)
		if _, err := n.look(t); err == nil || reservedReason(n.ga) != before {
			t.Errorf("error %v, reason %s; want the error and nothing said", err, reservedReason(n.ga))
		}
	})

	t.Run("a claim without our label", func(t *testing.T) {
		n := unlistedWorld(t, false, func(c *resourcev1.ResourceClaim) { c.Labels = nil })
		if _, err := n.look(t); err != nil {
			t.Fatal(err)
		}
		if n.stored(t) == nil {
			t.Error("somebody's own claim is deleted")
		}
	})

	t.Run("a claim of another class", func(t *testing.T) {
		n := unlistedWorld(t, false, func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Exactly.DeviceClassName = "foreign" })
		if _, err := n.look(t); err != nil {
			t.Fatal(err)
		}
		if n.stored(t) == nil {
			t.Error("a claim that does not ask for the reservation's pool is deleted")
		}
	})

	// In a listed pool too, when the look makes no claim.
	for name, tt := range map[string]struct {
		state func(*nodesWorld)
		team  teamAccessState
		phase v1alpha1.GPUReservationPhase
		stays bool // the pod, beside a claim the copy does not show
	}{
		"no claim, the end has passed": {ended, on, v1alpha1.PhaseExpired, false},
		"no claim, the team is off":    {func(*nodesWorld) {}, off, v1alpha1.PhasePending, false},
		"no claim, it was refused":     {refused, on, v1alpha1.PhaseFailed, false},
		"a tenant's claim":             {func(n *nodesWorld) { n.tenants(t, false); n.copy.drop(n.claim) }, off, v1alpha1.PhasePending, false},
		"our claim":                    {func(n *nodesWorld) { n.put(n.claim); n.trimmed(t) }, off, v1alpha1.PhasePending, true},
		"a claim with our entry only": {func(n *nodesWorld) {
			c := n.claim.DeepCopy()
			c.Labels, c.Status.ReservedFor = nil, []resourcev1.ResourceClaimConsumerReference{reservationEntry(n.ga)}
			n.put(c)
			n.copy.drop(c)
		}, off, v1alpha1.PhasePending, true},
	} {
		t.Run("a listed pool, "+name, func(t *testing.T) {
			n := unlistedWorld(t, false, func(*resourcev1.ResourceClaim) {})
			n.cfg.Pools = []string{n.ga.Spec.Pool}
			n.drop(n.claim)
			n.trimmed(t)
			tt.state(n)
			if err := n.decide(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tt.stays { // past the check of a start
				n.copy.drop(n.claim)
			}
			for i := range 2 {
				res, err := n.reconcileActive(t.Context(), n.ga, tt.team, true, v1alpha1.PoolModeSliced, nil, &poolRulesState{access: pools.Access{Open: true}})
				if err != nil {
					t.Fatal(err)
				}
				if !tt.stays {
					n.copy.drop(buildAllocationPod(n.ga, n.claim.Name, "img", nil)) // as its event tells
				}
				if !tt.stays && i == 1 && res.RequeueAfter != 0 && res.RequeueAfter <= shortRequeue {
					t.Errorf("look again in %s, want no short timer once the pod is gone", res.RequeueAfter)
				}
			}
			if (n.pod(t) != nil) != tt.stays || n.ga.Status.Phase != tt.phase {
				t.Errorf("pod there %t, phase %s; want %t, %s", n.pod(t) != nil, n.ga.Status.Phase, tt.stays, tt.phase)
			}
		})
	}

	// Never taken over: the copy would not show it, so nothing would end it.
	for how, live := range map[string]bool{"": false, ", read from the API server": true} {
		t.Run("a listed pool, a tenant's claim has the name and names us as its owner"+how, func(t *testing.T) {
			n := placingWorld(t)
			n.slots, n.cfg.ManagedPools = nil, nil // made by hand
			n.tenants(t, false)
			if live { // as whileBehind
				n.readLive()
			}
			claim, _, _, err := n.ensureClaim(t.Context(), n.ga, false, teamAccessState{status: metav1.ConditionTrue, current: "t"}, true, v1alpha1.PoolModeSliced, nil,
				&poolRulesState{settings: n.teamPublisher.Settings(), access: pools.Access{Open: true}, team: "t"})
			if claim != nil || err != nil || n.ga.Status.Phase != v1alpha1.PhaseFailed || reservedReason(n.ga) != v1alpha1.ReasonNameConflict {
				t.Errorf("claim taken %t, error %v, phase %s, reason %s; want a name conflict", claim != nil, err, n.ga.Status.Phase, reservedReason(n.ga))
			}
			if made := n.queues.pool(slotModelPool).created; len(made) != 0 {
				t.Errorf("the pool's queue counts %v as made by the controller", made)
			}
		})
	}

	t.Run("a listed pool costs no read", func(t *testing.T) {
		n := newNodesWorld(t, acceptedClass(slotModelPool, 1, "a"), "a")
		n.cfg.Pools = []string{slotModelPool}
		if _, err := n.look(t); err != nil {
			t.Fatal(err)
		}
		if n.live.claims != 0 || n.stored(t) == nil {
			t.Errorf("%d reads of the claim, there %t; want none, and the claim kept", n.live.claims, n.stored(t) != nil)
		}
	})
}

// lateChange calls before when a delete arrives; its error is the answer.
type lateChange struct {
	client.Client
	before func(client.Object) error
}

func (c lateChange) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := c.before(obj); err != nil {
		return err
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// TestHoldsClaimWithoutAPool: a reservation whose first status write was lost
// is known by its claim, also when the claim's pool has left the settings.
func TestHoldsClaimWithoutAPool(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*resourcev1.ResourceClaim)
		want   bool
	}{
		"ours":          {func(*resourcev1.ResourceClaim) {}, true},
		"without label": {func(c *resourcev1.ResourceClaim) { c.Labels = nil }, false},
		"of another":    {func(c *resourcev1.ResourceClaim) { c.OwnerReferences[0].UID = "another" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			n := unlistedWorld(t, false, tc.change)
			if got, err := n.holdsClaim(t.Context(), n.ga); got != tc.want || err != nil {
				t.Errorf("holds its claim: %t, %v; want %t", got, err, tc.want)
			}
		})
	}
}

// finalizerPatch notes that the reservation lost our finalizer.
type finalizerPatch struct {
	client.Client
	freed *bool
}

func (c finalizerPatch) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
	if ga, ok := obj.(*v1alpha1.GPUReservation); ok && !controllerutil.ContainsFinalizer(ga, Finalizer) {
		*c.freed = true
	}
	return nil
}

// countedPatches notes the claims whose status is patched.
type countedPatches struct {
	client.Client
	names *[]string
}

func (c countedPatches) Status() client.SubResourceWriter {
	return countedPatch{SubResourceWriter: c.Client.Status(), names: c.names}
}

type countedPatch struct {
	client.SubResourceWriter
	names *[]string
}

func (c countedPatch) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
	if _, ok := obj.(*resourcev1.ResourceClaim); ok {
		*c.names = append(*c.names, obj.GetName())
	}
	return c.SubResourceWriter.Patch(ctx, obj, p, opts...)
}

// TestControllerWithoutAPool: with an empty list a running reservation is
// released to its end, and a new request is refused with the reason, makes no
// claim and can be deleted.
func TestControllerWithoutAPool(t *testing.T) {
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "running", time.Hour))
	pools := testPools
	t.Cleanup(func() { restartManager(t, func() { testPools = pools }) })
	restartManager(t, func() { testPools = nil })

	late := createAssignment(t, ns, "late", time.Hour)
	waitForAssignment(t, late, "refused", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed && reservedReason(g) == v1alpha1.ReasonUnknownPool
	})
	assertNoClaim(t, late)
	for _, g := range []*v1alpha1.GPUReservation{ga, late} {
		if err := k8sClient.Delete(testCtx(t), g); err != nil {
			t.Fatal(err)
		}
		eventually(t, waitTimeout, g.Name+" and its claim gone", func(ctx context.Context) (bool, string) {
			got, err := getAssignment(ctx, g)
			if err == nil {
				return false, describe(got)
			}
			_, claimErr := getClaim(ctx, g)
			return apierrors.IsNotFound(err) && apierrors.IsNotFound(claimErr), fmt.Sprintf("%v, claim: %v", err, claimErr)
		})
	}
}
