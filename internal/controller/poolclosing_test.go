package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// TestPoolClosingPolicy: from the deletion of its GPUPoolClass on, a pool
// takes no new reservation and no longer one, at the API server already. What
// frees or shortens passes, other pools do not notice, and without any
// GPUPoolClass nothing is refused.
func TestPoolClosingPolicy(t *testing.T) {
	ns := newNamespace(t, true)
	pool, other := "closing-"+randomSuffix(t)+".example.com", "open-"+randomSuffix(t)+".example.com"
	running := reservationOf(t, ns, "running", pool)
	for _, u := range operator.PoolClosing() {
		if err := adminClient.Create(testCtx(t), u); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = adminClient.Delete(ctx, u)
		})
	}
	try := func(ctx context.Context, pool string) error {
		return k8sClient.Create(ctx, &v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "try-", Namespace: ns},
			Spec: v1alpha1.GPUReservationSpec{Pool: pool, Memory: sliceOf("20Gi"),
				Duration: &metav1.Duration{Duration: time.Hour}, Requester: "tester"},
		}, client.DryRunAll)
	}
	// Just installed, a policy refuses every request until the API server has
	// read the objects it is judged by ("not yet synced").
	eventually(t, waitTimeout, "a reservation without any GPUPoolClass", func(ctx context.Context) (bool, string) {
		err := try(ctx, pool)
		return err == nil, fmt.Sprint(err)
	})
	newManagedClass(t, pool)
	newManagedClass(t, other)
	removeManagedClass(t, pool)
	eventuallyDenied(t, "a new reservation", func(ctx context.Context) error { return try(ctx, pool) },
		"pool "+pool+" is being removed: choose another pool")
	if err := try(testCtx(t), other); err != nil {
		t.Errorf("another managed pool: %v", err)
	}
	if err := try(testCtx(t), "by-hand.example.com"); err != nil {
		t.Errorf("a pool made by hand: %v", err)
	}
	setDuration := func(d time.Duration) error {
		return updateAssignment(testCtx(t), running, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: d} })
	}
	if err := setDuration(2 * time.Hour); !apierrors.IsForbidden(err) {
		t.Errorf("made longer: %v, want refused", err)
	}
	if err := setDuration(30 * time.Minute); err != nil {
		t.Errorf("made shorter: %v", err)
	}
	if err := updateAssignment(testCtx(t), running, func(g *v1alpha1.GPUReservation) {
		g.Annotations = map[string]string{"example.com/note": "x"}
	}); err != nil {
		t.Errorf("another change: %v", err)
	}
	if err := k8sClient.Delete(testCtx(t), running); err != nil {
		t.Errorf("released: %v", err)
	}
	eventually(t, waitTimeout, "gone", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, running)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}
