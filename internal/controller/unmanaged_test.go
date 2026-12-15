package controller

import (
	"context"
	"strings"
	"testing"
	"time"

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
