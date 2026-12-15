package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestUnmanagedNodeLeavesThePool (F13): pool b gets two more cards on a
// node of their own. Managed, the node adds them to the published figures.
// Labelled opengpuaas.io/managed=false, it leaves the pool: the published
// card count drops back, and a new request's claim prefers no card of it
// and rules both out of its "any" alternative, so that the scheduler cannot
// place it there.
func TestUnmanagedNodeLeavesThePool(t *testing.T) {
	const cardX0, cardX1 = "GPU-B-X0", "GPU-B-X1"
	node := createNode(t, "pool-b-extra-"+randomSuffix(t), nil).Name
	before := waitGPUPool(t, testPoolB, "pool b's GPUPool", func(*v1alpha1.GPUPool) bool { return true }).Status.Cards
	for _, s := range twoCardSlices(testDriverB, testModelB, cardX0, cardX1) {
		s.Name += "-" + node
		s.Spec.Pool.Name, s.Spec.NodeName = node, ptr.To(node)
		if err := adminClient.Create(testCtx(t), s); err != nil {
			t.Fatalf("create slice %s: %v", s.Name, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := client.IgnoreNotFound(adminClient.Delete(ctx, s)); err != nil {
				t.Errorf("delete slice %s: %v", s.Name, err)
			}
		})
	}
	waitGPUPool(t, testPoolB, "the managed node's two cards published", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.Cards == before+2
	})

	setManaged(t, node, v1alpha1.LabelManagedFalse)
	testReconciler.sizesPublisher.Notify()
	waitGPUPool(t, testPoolB, "the node outside left out of the published cards", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.Cards == before
	})

	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "outside", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, ga) })
	waitForPod(t, ga)
	claim, err := getClaim(testCtx(t), ga)
	if err != nil {
		t.Fatal(err)
	}
	if pref := claim.Annotations[AnnotationPreferredCard]; pref == cardX0 || pref == cardX1 {
		t.Errorf("the claim prefers card %s, on the node outside OpenGPUaaS", pref)
	}
	req := claim.Spec.Devices.Requests[0]
	sel := ""
	switch {
	case req.Exactly != nil:
		sel = req.Exactly.Selectors[0].CEL.Expression
	case len(req.FirstAvailable) > 0:
		sel = req.FirstAvailable[len(req.FirstAvailable)-1].Selectors[0].CEL.Expression
	}
	for _, card := range []string{cardX0, cardX1} {
		if !strings.Contains(sel, `"`+card+`"`) {
			t.Errorf("the claim's selector does not rule out %s of the node outside: %s", card, sel)
		}
	}
}

// TestUnmanagedNodeStatus (F13 part 2): pool b gets two cards on a node of
// their own. Labelled opengpuaas.io/managed=false once the pool has
// settled, the node watch alone publishes it, Unmanaged since no
// reservation holds a device there. Back to managed while a pod on it
// requests nvidia.com/gpu, it is Returning with that pod; once the pod is
// gone it leaves the list at the next publication.
func TestUnmanagedNodeStatus(t *testing.T) {
	node := createNode(t, "pool-b-phase-"+randomSuffix(t), nil).Name
	before := waitGPUPool(t, testPoolB, "pool b's GPUPool", func(*v1alpha1.GPUPool) bool { return true }).Status.Cards
	for _, s := range twoCardSlices(testDriverB, testModelB, "GPU-B-Y0", "GPU-B-Y1") {
		s.Name += "-" + node
		s.Spec.Pool.Name, s.Spec.NodeName = node, ptr.To(node)
		if err := adminClient.Create(testCtx(t), s); err != nil {
			t.Fatalf("create slice %s: %v", s.Name, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := client.IgnoreNotFound(adminClient.Delete(ctx, s)); err != nil {
				t.Errorf("delete slice %s: %v", s.Name, err)
			}
		})
	}
	waitGPUPool(t, testPoolB, "the managed node's two cards published", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.Cards == before+2
	})
	entry := func(gp *v1alpha1.GPUPool) *v1alpha1.UnmanagedNodeStatus {
		for i := range gp.Status.UnmanagedNodes {
			if gp.Status.UnmanagedNodes[i].Node == node {
				return &gp.Status.UnmanagedNodes[i]
			}
		}
		return nil
	}
	if e := entry(settledGPUPool(t, testPoolB)); e != nil {
		t.Fatalf("a managed node is published as %+v", *e)
	}

	// No Notify: only the node watch can trigger this publication.
	setManaged(t, node, v1alpha1.LabelManagedFalse)
	waitGPUPool(t, testPoolB, "the node outside published as Unmanaged", func(gp *v1alpha1.GPUPool) bool {
		e := entry(gp)
		return e != nil && e.Phase == v1alpha1.NodePhaseUnmanaged && e.Reservations == 0 && gp.Status.Cards == before
	})

	ns := newNamespaceWithoutPools(t, false)
	gpu := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	pod := createPod(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "whole-gpu", Namespace: ns},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Image: testImage,
			Resources: corev1.ResourceRequirements{Limits: gpu}}}}})
	deletePod := func() error {
		// On a node with no kubelet, only a deletion without grace ends it.
		return client.IgnoreNotFound(adminClient.Delete(context.WithoutCancel(testCtx(t)), pod, client.GracePeriodSeconds(0)))
	}
	t.Cleanup(func() {
		if err := deletePod(); err != nil {
			t.Errorf("delete pod %s: %v", pod.Name, err)
		}
	})
	setManaged(t, node, "")
	waitGPUPool(t, testPoolB, "the node back to managed published as Returning with its pod", func(gp *v1alpha1.GPUPool) bool {
		e := entry(gp)
		return e != nil && e.Phase == v1alpha1.NodePhaseReturning && e.GPUPods == 1 &&
			slices.Equal(e.Pods, []string{ns + "/whole-gpu"})
	})

	if err := deletePod(); err != nil {
		t.Fatalf("delete pod %s: %v", pod.Name, err)
	}
	// Pods are not watched: the resync, here a Notify, publishes it.
	testReconciler.sizesPublisher.Notify()
	waitGPUPool(t, testPoolB, "the node with no GPU pod left out of the list", func(gp *v1alpha1.GPUPool) bool {
		return entry(gp) == nil
	})
}
