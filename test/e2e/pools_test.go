//go:build e2e

package e2e

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const controllerDeployment = "opengpuaas-controller"

// The pools of the run (realcard_test.go); on a real card both are the first
// pool too.
var (
	// secondPool and secondPoolModel are the simulated driver's second card
	// model, which offers 40Gi slices.
	secondPool      = card.second.name
	secondPoolModel = card.second.model
	// thirdPool is the simulated driver's whole-card pool: two cards on the
	// node, its class selects the full 80Gi devices.
	thirdPool = card.third.name
)

var (
	firstPoolOnce  sync.Once
	firstPoolValue string
)

// firstPool is the first pool the policies offer: the first entry of the
// pools parameter of gpureservation-policy, which equals the controller's
// --pools. It is read once; "" when the parameters cannot be
// read, which makes the API server refuse the assignment with a clear error.
func firstPool() string {
	firstPoolOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var cm corev1.ConfigMap
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: policyParams}, &cm); err == nil {
			firstPoolValue, _, _ = strings.Cut(cm.Data["pools"], ",")
			firstPoolValue = strings.TrimSpace(firstPoolValue)
		}
	})
	return firstPoolValue
}

// deployedPools returns the --pools of the installed controller.
func deployedPools(t *testing.T) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var dep appsv1.Deployment
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &dep); err != nil {
		t.Fatalf("read the controller Deployment %s/%s: %v", policyNamespace, controllerDeployment, err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, "--pools="); ok {
				var pools []string
				for p := range strings.SplitSeq(v, ",") {
					if p = strings.TrimSpace(p); p != "" {
						pools = append(pools, p)
					}
				}
				return pools
			}
		}
	}
	t.Fatalf("the controller Deployment has no --pools argument")
	return nil
}

// TestSecondPoolReserves checks that an assignment on the second pool gets a
// device of that model. Until the policy step teaches the admission policies
// every pool, controller-restrictions-claims refuses the controller's claim
// for a pool other than the first, and this test fails at "phase Reserved".
func TestSecondPoolReserves(t *testing.T) {
	requireAssignmentAPI(t)
	if pools := deployedPools(t); !slices.Contains(pools, secondPool) {
		t.Fatalf("the controller does not offer %s (--pools=%s)", secondPool, strings.Join(pools, ","))
	}
	ns := newTestNamespace(t, "pool-b")
	joinTeam(t, ns)

	ga := newAssignment(ns, "e2e-pool-b")
	ga.Spec.Pool = secondPool
	ga.Spec.Memory = sliceOf(card.second.slice)
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a model", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Model != ""
	})
	if got.Status.Model != secondPoolModel {
		t.Errorf("status.model = %q, want %q", got.Status.Model, secondPoolModel)
	}
	if got.Status.Card == "" {
		t.Error("status.card is empty, want the parent card of the device")
	}
	t.Logf("pool %s: device %s, model %s, card %s", secondPool, got.Status.Device, got.Status.Model, got.Status.Card)
}

// TestUnknownPoolRejected checks that a pool the controller does not offer is
// refused at admission by gpureservation-policy, with the pools that exist.
// The controller refuses it as well (phase Failed, reason UnknownPool) when
// admission is bypassed; the envtest suite covers that
// (TestAssignmentRejectsUnknownPool).
func TestUnknownPoolRejected(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	pools := deployedPools(t)
	ns := newTestNamespace(t, "pool-unknown")
	joinTeam(t, ns)

	ga := newAssignment(ns, "e2e-unknown-pool")
	ga.Spec.Pool = "not-offered.example.com"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := k8sClient.Create(ctx, ga)
	if err == nil {
		t.Cleanup(func() { deleteAssignment(t, ga) })
		t.Fatal("an assignment for a pool not offered was admitted, want it denied by gpureservation-policy")
	}
	want := "spec.pool not-offered.example.com is not offered; pools: " + strings.Join(pools, ", ")
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), want) {
		t.Fatalf("create for a pool not offered: got %v, want a denial with %q", err, want)
	}
	t.Logf("denied: %v", err)
}
