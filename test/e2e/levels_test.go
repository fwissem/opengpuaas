//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// levelKey is the level label key in force (data.levelLabel of the policy
// parameters).
func levelKey(t *testing.T) string {
	t.Helper()
	k, ok := paramValue(t, "levelLabel")
	if !ok || k == "" {
		t.Fatal("the policy parameters set no levelLabel")
	}
	return k
}

// removeLevel removes the level label of ns, as a cluster administrator does.
func removeLevel(t *testing.T, ns string) {
	t.Helper()
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:null}}}`, levelKey(t))))
	if err := k8sClient.Patch(opCtx(t), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, patch); err != nil {
		t.Fatalf("remove the level label of %s: %v", ns, err)
	}
}

// poolAccessIs tells whether the PoolAccess condition has the status and
// reason.
func poolAccessIs(g *v1alpha1.GPUReservation, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionPoolAccess)
	return c != nil && c.Status == status && c.Reason == reason
}

// TestMinimumDuration (decision 66, C3-6): with the minimum duration at 10m
// (the suite runs with 1s; restored when the test ends), gpureservation-policy
// refuses a request below it with a message naming the minimum, and admits
// one at it (dry runs). It ends once the suite's 1s is in force again.
func TestMinimumDuration(t *testing.T) {
	ns := newTestNamespace(t, "min-duration")
	labelTeam(t, ns)
	// Registered before setParam, so it runs after its restore (review of
	// #192): the next scenarios ask for seconds.
	t.Cleanup(func() {
		second := newAssignment(ns, "one-second")
		second.Spec.Duration.Duration = time.Second
		poll(t, time.Minute, "the suite's minimum of 1s back in force", func(ctx context.Context) (bool, string) {
			err := k8sClient.Create(ctx, second.DeepCopy(), client.DryRunAll)
			return err == nil, fmt.Sprint(err)
		})
	})
	setParam(t, "minimumDuration", "10m")
	short := newAssignment(ns, "short")
	short.Spec.Duration.Duration = time.Millisecond
	poll(t, time.Minute, "a request below the minimum refused", func(ctx context.Context) (bool, string) {
		err := k8sClient.Create(ctx, short.DeepCopy(), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "spec.duration 1ms is below the minimum of 10m: request at least 10m"), fmt.Sprint(err)
	})
	at := newAssignment(ns, "at-minimum")
	at.Spec.Duration.Duration = 10 * time.Minute
	if err := k8sClient.Create(opContext(t), at, client.DryRunAll); err != nil {
		t.Errorf("a request at the minimum: %v, want admitted", err)
	}
}

// TestNoLevelNoGPU: a namespace with a team but no service level gets no
// GPU. Once the level label is removed, gpureservation-policy refuses a new
// request (dry run) and an extension with a message naming the label; the
// reservation the controller placed before keeps running with
// PoolAccess=False/NoLevel, and it is released.
func TestNoLevelNoGPU(t *testing.T) {
	t.Parallel()
	s := newTeamScenario(t, "nolevel")
	removeLevel(t, s.ns)
	want := "namespace " + s.ns + " has no GPU service level: ask a cluster administrator to set the label " + levelKey(t)
	denied(t, "new request without a level", s.request, want)
	waitForAssignment(t, s.ga, 90*time.Second, "PoolAccess=False/NoLevel, still Reserved", func(g *v1alpha1.GPUReservation) bool {
		return poolAccessIs(g, metav1.ConditionFalse, v1alpha1.ReasonNoLevel) && g.Status.Phase == v1alpha1.PhaseReserved &&
			g.Status.Device == s.got.Status.Device
	})
	denied(t, "extension without a level", s.renew, want)
	s.release(t)
}

// TestDefaultLevelSeesDefaultPools: the second pool set to open at level
// gold (not default; restored when the test ends). A request of a namespace
// at level default waits Pending (PoolNotOpen, PoolAccess=False/BelowLevel);
// the same request from a gold namespace of the same team is placed.
func TestDefaultLevelSeesDefaultPools(t *testing.T) {
	requireAssignmentAPI(t)
	pools := paramPools(t, policyParameters(t))
	need := min(2, len(card.pools())) // the one pool of a real card serves as well
	if len(pools) < need {
		t.Fatalf("needs %d pools, the policies allow %v: list a second pool in the policy parameters (the simulated driver publishes two)", need, pools)
	}
	b := pools[need-1]
	low := newTestNamespace(t, "lvl-default")
	labelTeam(t, low)
	gold := newTestNamespace(t, "lvl-gold")
	labelTeam(t, gold, low)
	labelLevel(t, gold, "gold")
	setPoolSpec(t, b, map[string]any{"default": false, "level": "gold"})
	onB := func(ns, name string) *v1alpha1.GPUReservation {
		ga := newAssignment(ns, name)
		// Pool b offers 40Gi and 80Gi (hack/sim-driver pool B), not the default 20Gi.
		ga.Spec.Pool, ga.Spec.Memory = b, sliceOf(card.second.slice)
		return ga
	}

	waiting := onB(low, "below-level")
	createAssignment(t, waiting)
	want := "pool " + b + " opens at level gold; namespace " + low + " is at level default"
	waitForAssignment(t, waiting, 2*time.Minute, "Pending PoolNotOpen, PoolAccess=False/BelowLevel", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return g.Status.Phase == v1alpha1.PhasePending && c != nil && c.Reason == v1alpha1.ReasonPoolNotOpen &&
			strings.Contains(c.Message, want) && poolAccessIs(g, metav1.ConditionFalse, v1alpha1.ReasonBelowLevel)
	})

	placed := onB(gold, "at-gold")
	createAssignment(t, placed)
	waitForAssignment(t, placed, 3*time.Minute, "the gold namespace's request Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}
