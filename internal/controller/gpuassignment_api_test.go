package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

func newAssignment(name string) *v1alpha1.GPUAssignment {
	return &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.GPUAssignmentSpec{
			Pool:     testDeviceClass,
			Memory:   resource.MustParse("20Gi"),
			Duration: metav1.Duration{Duration: 72 * time.Hour},
		},
	}
}

// updateAssignment applies mutate to the latest version of ga and updates it,
// retrying on conflicts with the controller's own writes.
func updateAssignment(ctx context.Context, ga *v1alpha1.GPUAssignment, mutate func(*v1alpha1.GPUAssignment)) error {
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

func TestGPUAssignmentCreateAndRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("valid")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	var got v1alpha1.GPUAssignment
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

func TestGPUAssignmentRejectsMissingMemory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUAssignment",
		"metadata":   map[string]any{"name": "no-memory", "namespace": "default"},
		"spec":       map[string]any{"duration": "72h"},
	}}
	err := k8sClient.Create(ctx, ga)
	if !apierrors.IsInvalid(err) {
		t.Fatalf("create without memory: got %v, want an invalid error", err)
	}
}

func TestGPUAssignmentRejectsNonPositiveDuration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("zero-duration")
	ga.Spec.Duration = metav1.Duration{}
	err := k8sClient.Create(ctx, ga)
	if !apierrors.IsInvalid(err) {
		t.Fatalf("create with zero duration: got %v, want an invalid error", err)
	}
}

func TestGPUAssignmentMemoryIsImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("immutable-memory")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	// The controller writes the assignment concurrently, so update the
	// latest version.
	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUAssignment) {
		ga.Spec.Memory = resource.MustParse("40Gi")
	})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("update of memory: got %v, want an invalid error", err)
	}
}

func TestGPUAssignmentDurationIsMutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("mutable-duration")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUAssignment) {
		ga.Spec.Duration = metav1.Duration{Duration: 96 * time.Hour}
	})
	if err != nil {
		t.Fatalf("update of duration: %v", err)
	}

	var got v1alpha1.GPUAssignment
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Duration.Duration != 96*time.Hour {
		t.Errorf("duration = %s, want 96h", got.Spec.Duration.Duration)
	}
}

func TestGPUAssignmentRejectsMissingPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUAssignment",
		"metadata":   map[string]any{"name": "no-pool", "namespace": "default"},
		"spec":       map[string]any{"memory": "20Gi", "duration": "72h"},
	}}
	if err := k8sClient.Create(ctx, ga); !apierrors.IsInvalid(err) {
		t.Fatalf("create without pool: got %v, want an invalid error", err)
	}
}

func TestGPUAssignmentPoolIsImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("immutable-pool")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}
	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUAssignment) {
		ga.Spec.Pool = testPoolB
	})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "pool is immutable") {
		t.Fatalf("update of pool: got %v, want the immutability error", err)
	}
}
