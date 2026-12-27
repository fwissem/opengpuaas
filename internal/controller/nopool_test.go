package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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
