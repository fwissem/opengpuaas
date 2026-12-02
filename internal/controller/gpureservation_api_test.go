package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func newAssignment(name string) *v1alpha1.GPUReservation {
	return &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.GPUReservationSpec{
			Pool:     testDeviceClass,
			Memory:   sliceOf("20Gi"),
			Duration: metav1.Duration{Duration: 72 * time.Hour},
		},
	}
}

// updateAssignment applies mutate to the latest version of ga and updates it,
// retrying on conflicts with the controller's own writes.
func updateAssignment(ctx context.Context, ga *v1alpha1.GPUReservation, mutate func(*v1alpha1.GPUReservation)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), ga); err != nil {
			return err
		}
		mutate(ga)
		return k8sClient.Update(ctx, ga)
	})
}

// The assignments of these tests live in the default namespace, which is not
// opted in: the controller marks them Failed and creates nothing.

func TestGPUReservationCreateAndRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("valid")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	var got v1alpha1.GPUReservation
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if want := resource.MustParse("20Gi"); got.Spec.Memory.Cmp(want) != 0 {
		t.Errorf("memory = %s, want 20Gi", got.Spec.Memory.String())
	}
	if got.Spec.Duration.Duration != 72*time.Hour {
		t.Errorf("duration = %s, want 72h", got.Spec.Duration.Duration)
	}
}

func TestGPUReservationRejectsMissingMemory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUReservation",
		"metadata":   map[string]any{"name": "no-memory", "namespace": "default"},
		"spec":       map[string]any{"duration": "72h"},
	}}
	err := k8sClient.Create(ctx, ga)
	if !apierrors.IsInvalid(err) {
		t.Fatalf("create without memory: got %v, want an invalid error", err)
	}
}

func TestGPUReservationRejectsNonPositiveDuration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("zero-duration")
	ga.Spec.Duration = metav1.Duration{}
	err := k8sClient.Create(ctx, ga)
	if !apierrors.IsInvalid(err) {
		t.Fatalf("create with zero duration: got %v, want an invalid error", err)
	}
}

func TestGPUReservationMemoryIsImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("immutable-memory")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	// The controller writes the assignment concurrently, so update the
	// latest version.
	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Memory = sliceOf("40Gi")
	})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("update of memory: got %v, want an invalid error", err)
	}
}

func TestGPUReservationDurationIsMutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("mutable-duration")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Duration = metav1.Duration{Duration: 96 * time.Hour}
	})
	if err != nil {
		t.Fatalf("update of duration: %v", err)
	}

	var got v1alpha1.GPUReservation
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Duration.Duration != 96*time.Hour {
		t.Errorf("duration = %s, want 96h", got.Spec.Duration.Duration)
	}
}

func TestGPUReservationRejectsMissingPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUReservation",
		"metadata":   map[string]any{"name": "no-pool", "namespace": "default"},
		"spec":       map[string]any{"memory": "20Gi", "duration": "72h"},
	}}
	if err := k8sClient.Create(ctx, ga); !apierrors.IsInvalid(err) {
		t.Fatalf("create without pool: got %v, want an invalid error", err)
	}
}

func TestGPUReservationPoolIsImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("immutable-pool")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}
	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Pool = testPoolB
	})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "pool is immutable") {
		t.Fatalf("update of pool: got %v, want the immutability error", err)
	}
}

// sliceOf is a spec.memory of the given size.
func sliceOf(size string) *resource.Quantity { return ptr.To(resource.MustParse(size)) }

// wholeCards asks for n whole cards instead of a size.
func wholeCards(n int32) func(*v1alpha1.GPUReservation) {
	return func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Memory = nil
		ga.Spec.Cards = &n
	}
}

// TestGPUReservationCardsRules: the CRD takes memory (a sliced pool) or cards
// (a whole-card pool, 1 to MaxWholeCards), never both; neither is one whole
// card; cards is immutable, and neither field can be added or removed after
// creation.
func TestGPUReservationCardsRules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	both := newAssignment("cards-and-memory")
	two := int32(2)
	both.Spec.Cards = &two
	if err := k8sClient.Create(ctx, both); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "not both") {
		t.Errorf("create with memory and cards: got %v, want the at-most-one error", err)
	}
	for _, n := range []int32{0, v1alpha1.MaxWholeCards + 1} {
		ga := newAssignment(fmt.Sprintf("cards-%d", n))
		wholeCards(n)(ga)
		if err := k8sClient.Create(ctx, ga); !apierrors.IsInvalid(err) {
			t.Errorf("create with cards %d: got %v, want an invalid error", n, err)
		}
	}
	neither := newAssignment("cards-absent")
	neither.Spec.Memory = nil
	if err := k8sClient.Create(ctx, neither); err != nil {
		t.Errorf("create with neither memory nor cards (one whole card): %v", err)
	}

	ga := newAssignment("cards-immutable")
	wholeCards(1)(ga)
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create with cards 1: %v", err)
	}
	for _, c := range []struct {
		what, want string
		mutate     func(*v1alpha1.GPUReservation)
	}{
		{"cards changed", "cards is immutable", func(g *v1alpha1.GPUReservation) { g.Spec.Cards = &two }},
		{"cards removed", "cannot be added or removed", func(g *v1alpha1.GPUReservation) { g.Spec.Cards = nil }},
		{"memory added", "cannot be added or removed", func(g *v1alpha1.GPUReservation) {
			g.Spec.Cards, g.Spec.Memory = nil, sliceOf("20Gi")
		}},
	} {
		err := updateAssignment(ctx, ga, c.mutate)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an invalid error containing %q", c.what, err, c.want)
		}
	}

	sliced := newAssignment("memory-removed")
	if err := k8sClient.Create(ctx, sliced); err != nil {
		t.Fatalf("create with memory: %v", err)
	}
	err := updateAssignment(ctx, sliced, func(g *v1alpha1.GPUReservation) { g.Spec.Memory = nil })
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "cannot be added or removed") {
		t.Errorf("memory removed: got %v, want the add-or-remove error", err)
	}
}

// TestGPUPoolMode: a GPUPool created without a mode is Sliced; only Sliced
// and WholeCard are accepted, and the mode may change (O9).
func TestGPUPoolMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	name := "gpu-mode-probe.example.com"
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: true}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatalf("create GPUPool: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), gp) })
	if gp.Spec.Mode != v1alpha1.PoolModeSliced {
		t.Errorf("mode = %q, want the default %q", gp.Spec.Mode, v1alpha1.PoolModeSliced)
	}
	gp.Spec.Mode = "Shared"
	if err := adminClient.Update(ctx, gp); !apierrors.IsInvalid(err) {
		t.Errorf("mode Shared: got %v, want an invalid error", err)
	}
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(gp), gp); err != nil {
		t.Fatalf("get GPUPool: %v", err)
	}
	gp.Spec.Mode = v1alpha1.PoolModeWholeCard
	if err := adminClient.Update(ctx, gp); err != nil {
		t.Errorf("mode WholeCard: %v", err)
	}
}
