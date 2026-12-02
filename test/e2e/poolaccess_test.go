//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// generousDevices is the quota the fixture grants for each pool: high enough
// never to limit a scenario.
const generousDevices = "100"

// grantPool (idempotent) gives the namespace access to the pool with a quota of
// generousDevices and waits for the quota controller to fill status.hard. It
// is removed with the namespace.
func grantPool(t *testing.T, ns, pool string) {
	t.Helper()
	res := corev1.ResourceName(pool + ".deviceclass.resource.k8s.io/devices")
	sum := sha256.Sum256([]byte(pool))
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "access-" + hex.EncodeToString(sum[:4]), Namespace: ns},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{res: resource.MustParse(generousDevices)}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Create(ctx, quota); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create access quota for pool %s in %s: %v", pool, ns, err)
	}
	poll(t, time.Minute, "access quota status.hard set for "+pool, func(ctx context.Context) (bool, string) {
		var q corev1.ResourceQuota
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(quota), &q); err != nil {
			return false, err.Error()
		}
		_, ok := q.Status.Hard[res]
		return ok, fmt.Sprintf("hard=%v used=%v", q.Status.Hard, q.Status.Used)
	})
}

// grantPools gives the namespace access to every pool the policies allow.
func grantPools(t *testing.T, ns string) {
	t.Helper()
	for _, pool := range paramPools(t, policyParameters(t)) {
		grantPool(t, ns, pool)
	}
}

// TestNoPoolAccess checks that access to a pool is a quota: an assignment on a
// pool the namespace has no quota for fails with NoPoolAccess and recovers
// when the quota is created, while an assignment on a pool with a quota
// proceeds.
func TestNoPoolAccess(t *testing.T) {
	requireAssignmentAPI(t)
	pools := paramPools(t, policyParameters(t))
	if len(pools) < 2 {
		t.Fatalf("needs two pools, the policies allow %v: list a second pool in the policy parameters (the simulated driver publishes two)", pools)
	}
	a, b := pools[0], pools[1]
	ns := newTestNamespace(t, "access")
	optInOnly(t, ns)
	grantPool(t, ns, a)

	denied := newAssignment(ns, "denied")
	denied.Spec.Pool = b
	// Pool b offers 40Gi and 80Gi (hack/sim-driver pool B), not the default 20Gi.
	denied.Spec.Memory = resource.MustParse("40Gi")
	createAssignment(t, denied)
	want := "namespace " + ns + " has no GPU quota for pool " + b +
		"; ask an administrator to grant access by creating a ResourceQuota with " + b + ".deviceclass.resource.k8s.io/devices"
	waitForAssignment(t, denied, 2*time.Minute, "Failed with NoPoolAccess", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return g.Status.Phase == v1alpha1.PhaseFailed && c != nil && c.Status == metav1.ConditionFalse &&
			c.Reason == v1alpha1.ReasonNoPoolAccess && c.Message == want
	})

	granted := newAssignment(ns, "granted")
	granted.Spec.Pool = a
	createAssignment(t, granted)
	waitForAssignment(t, granted, 3*time.Minute, "assignment on the granted pool Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})

	grantPool(t, ns, b)
	waitForAssignment(t, denied, 3*time.Minute, "denied assignment Reserved after the quota", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}
