//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestPoolNotGranted checks that a pool that is not default and not granted
// to the namespace's team holds a request Pending with PoolNotOpen, while a
// request on an open pool proceeds, and that a grant (access On in the team's
// GPUTeam) places the waiting one. The ResourceQuota grant of 0.1 no longer
// decides access.
func TestPoolNotGranted(t *testing.T) {
	requireAssignmentAPI(t)
	pools := paramPools(t, policyParameters(t))
	if len(pools) < 2 {
		t.Fatalf("needs two pools, the policies allow %v: list a second pool in the policy parameters (the simulated driver publishes two)", pools)
	}
	a, b := pools[0], pools[1]
	ns := newTestNamespace(t, "access")
	labelTeam(t, ns)
	setPoolSpec(t, b, map[string]any{"default": false})

	waiting := newAssignment(ns, "waiting")
	waiting.Spec.Pool = b
	// Pool b offers 40Gi and 80Gi (hack/sim-driver pool B), not the default 20Gi.
	waiting.Spec.Memory = resource.MustParse("40Gi")
	createAssignment(t, waiting)
	want := "pool " + b + " is not open to team " + ns
	waitForAssignment(t, waiting, 2*time.Minute, "Pending with PoolNotOpen", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return g.Status.Phase == v1alpha1.PhasePending && c != nil && c.Status == metav1.ConditionFalse &&
			c.Reason == v1alpha1.ReasonPoolNotOpen && strings.Contains(c.Message, want)
	})

	open := newAssignment(ns, "open")
	open.Spec.Pool = a
	createAssignment(t, open)
	waitForAssignment(t, open, 3*time.Minute, "assignment on the open pool Reserved",
		func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved
		})

	setTeamPools(t, ns, v1alpha1.TeamPool{Pool: b, Access: v1alpha1.PoolAccessOn})
	waitForAssignment(t, waiting, 3*time.Minute, "waiting assignment Reserved after the grant",
		func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved
		})
}
