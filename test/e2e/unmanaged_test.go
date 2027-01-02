//go:build e2e && !dynamic

// Nodes outside OpenGPUaaS (F13 part 1, decision 88) on the simulated
// driver's static base: a node labelled opengpuaas.io/managed=false leaves
// pool b with the real scheduler, which writes the allocations the admission
// policy unmanaged-node-claims judges. The scenario removes the label when it
// ends (after a killed run: oc label node <node> opengpuaas.io/managed-).

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// setNodeManaged writes the node's label opengpuaas.io/managed; "" removes
// it.
func setNodeManaged(ctx context.Context, node, value string) error {
	label := "null"
	if value != "" {
		label = fmt.Sprintf("%q", value)
	}
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:%s}}}`, v1alpha1.LabelManaged, label)))
	return k8sClient.Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, patch)
}

// waitPoolBCards waits until pool b's GPUPool counts want cards.
func waitPoolBCards(t *testing.T, what string, want int32) {
	t.Helper()
	poll(t, 3*time.Minute, what, func(ctx context.Context) (bool, string) {
		var gp v1alpha1.GPUPool
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: secondPool}, &gp); err != nil {
			return false, err.Error()
		}
		return gp.Status.Cards == want, fmt.Sprintf("cards %d, want %d", gp.Status.Cards, want)
	})
}

// TestUnmanagedNodeLeavesPoolB: the first node of pool b's driver is
// labelled opengpuaas.io/managed=false. The GPUPool's card count drops by
// that node's cards, and a new 40Gi reservation is not placed there: on
// another node when there is one, else it waits saying that every node is
// outside OpenGPUaaS. Once the label is removed the count is back and
// placement comes back: the waiting reservation is placed, and a new one is.
func TestUnmanagedNodeLeavesPoolB(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	waitPoolBSizes(t, card.second.sizes)
	sl, err := poolBSlices(opContext(t))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range sl {
		if s.Spec.NodeName != nil && !slices.Contains(names, *s.Spec.NodeName) {
			names = append(names, *s.Spec.NodeName)
		}
	}
	if len(names) == 0 {
		t.Fatalf("no slice of %s names a node", secondPool)
	}
	slices.Sort(names)
	node, nodes := names[0], int32(len(names)) //nolint:gosec // a handful of nodes
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: secondPool}, &gp); err != nil {
		t.Fatal(err)
	}
	before := gp.Status.Cards
	perNode := before / nodes // the simulated driver repeats its cards on every node

	// Registered first, so that it runs last: the label never outlives the test. On
	// a real card a label that is there already is refused, and only the one
	// written here is taken off.
	marked := identified(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}})
	if live, _, err := metaOf(opContext(t), k8sClient, marked); card.real && (err != nil || live == nil || live.Labels[v1alpha1.LabelManaged] != "") {
		t.Fatalf("node %s: %v, or it has the label %s already: nothing was changed", node, err, v1alpha1.LabelManaged)
	}
	t.Cleanup(func() {
		if card.real {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := setNodeManaged(ctx, node, ""); err != nil {
			t.Errorf("remove the label %s of node %s: %v; remove it by hand before the next run", v1alpha1.LabelManaged, node, err)
		}
	})
	var takeOff func() error
	if err := changeShared(k8sClient, func(back func() error) { takeOff = back; atEnd(t)(back) }, marked, !card.real, func(*unstructured.Unstructured) map[string]any {
		return map[string]any{"metadata": map[string]any{"labels": map[string]any{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}}}
	}); err != nil {
		t.Fatalf("label node %s: %v", node, err)
	}

	ns := newTestNamespace(t, "e2e-unmanaged")
	joinTeam(t, ns)
	outside := newAssignment(ns, "outside")
	outside.Spec.Pool, outside.Spec.Memory = secondPool, sliceOf(card.second.slice)
	createAssignment(t, outside)
	if nodes == 1 {
		waitForAssignment(t, outside, 2*time.Minute, "Pending: every node of pool b is outside OpenGPUaaS", func(g *v1alpha1.GPUReservation) bool {
			reason, msg := reservedReason(g)
			return g.Status.Phase == v1alpha1.PhasePending && reason == v1alpha1.ReasonNoDevicePublished &&
				strings.Contains(msg, "outside OpenGPUaaS")
		})
	} else if got := waitReserved(t, outside); got.Status.Node == node {
		t.Errorf("reservation %s placed on node %s, which is outside OpenGPUaaS", outside.Name, node)
	}
	// The reservation's change brings a publication: the node's cards leave.
	waitPoolBCards(t, "node "+node+"'s cards out of pool b", before-perNode)

	// Back in OpenGPUaaS.
	if err := takeOff(); err != nil {
		t.Fatalf("remove the label of node %s: %v", node, err)
	}
	if nodes == 1 {
		if got := waitReserved(t, outside); got.Status.Node != node {
			t.Errorf("reservation %s placed on node %q, want %s (the only node)", outside.Name, got.Status.Node, node)
		}
	}
	back := newAssignment(ns, "back")
	back.Spec.Pool, back.Spec.Memory = secondPool, sliceOf(card.second.slice)
	createAssignment(t, back)
	waitReserved(t, back)
	waitPoolBCards(t, "node "+node+"'s cards back in pool b", before)
	deleteAssignment(t, back)
	deleteAssignment(t, outside)
}
