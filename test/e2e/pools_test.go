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
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

const (
	controllerDeployment = "dra-gpu-portal-controller"
	// secondPool and secondPoolModel are the simulated driver's second card
	// model, which offers 40Gi slices.
	secondPool      = "gpu-b.example.com"
	secondPoolModel = "SIM-B-80GB"
)

var (
	firstPoolOnce  sync.Once
	firstPoolValue string
)

// firstPool is the pool the policies know: the deviceClass parameter of
// gpuassignment-policy, which an overlay sets to the first entry of the
// controller's --pools. It is read once; "" when the parameters cannot be
// read, which makes the API server refuse the assignment with a clear error.
func firstPool() string {
	firstPoolOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var cm corev1.ConfigMap
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: policyParams}, &cm); err == nil {
			firstPoolValue = cm.Data["deviceClass"]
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
	optIn(t, ns)

	ga := newAssignment(ns, "e2e-pool-b")
	ga.Spec.Pool = secondPool
	ga.Spec.Memory = resource.MustParse("40Gi")
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with a model", func(g *v1alpha1.GPUAssignment) bool {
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

// TestUnknownPoolRejected checks the controller's refusal of a pool it does
// not offer: phase Failed, reason UnknownPool, a message listing the pools.
// The admission policies do not check the pool yet; refusal at admission
// comes with feature 4, and then this test skips.
func TestUnknownPoolRejected(t *testing.T) {
	requireAssignmentAPI(t)
	pools := deployedPools(t)
	ns := newTestNamespace(t, "pool-unknown")
	optIn(t, ns)

	ga := newAssignment(ns, "e2e-unknown-pool")
	ga.Spec.Pool = "not-offered.example.com"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Create(ctx, ga); err != nil {
		if apierrors.IsForbidden(err) {
			t.Skipf("refused at admission (feature 4), the controller's check is covered by envtest: %v", err)
		}
		t.Fatalf("create assignment: %v", err)
	}
	t.Cleanup(func() { deleteAssignment(t, ga) })

	want := "pool not-offered.example.com is not offered; pools: " + strings.Join(pools, ", ")
	got := waitForAssignment(t, ga, time.Minute, "phase Failed, reason UnknownPool", func(g *v1alpha1.GPUAssignment) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return g.Status.Phase == v1alpha1.PhaseFailed && c != nil && c.Reason == v1alpha1.ReasonUnknownPool
	})
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; msg != want {
		t.Errorf("message = %q, want %q", msg, want)
	}
	if got.Status.ClaimName != "" {
		t.Errorf("claimName = %q, want none for a refused assignment", got.Status.ClaimName)
	}
}
