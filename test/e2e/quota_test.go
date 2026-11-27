//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// TestNamespaceQuotaLimitsAssignments checks that a namespace quota of one
// device holds back the second assignment with a clear message, and that it
// proceeds once the first assignment releases its device.
func TestNamespaceQuotaLimitsAssignments(t *testing.T) {
	requireAssignmentAPI(t)
	class := policyParameters(t)["deviceClass"]
	if class == "" {
		t.Fatal("policy parameter deviceClass is empty")
	}
	ns := newTestNamespace(t, "quota")
	optIn(t, ns)

	res := corev1.ResourceName(class + ".deviceclass.resource.k8s.io/devices")
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "gpus", Namespace: ns},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{res: resource.MustParse("1")}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Create(ctx, quota); err != nil {
		t.Fatalf("create quota: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, quota); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete quota: %v", err)
		}
	})
	// The quota controller fills in status.hard; until it has, nothing is enforced.
	poll(t, time.Minute, "quota status.hard set", func(ctx context.Context) (bool, string) {
		var q corev1.ResourceQuota
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(quota), &q); err != nil {
			return false, err.Error()
		}
		_, ok := q.Status.Hard[res]
		return ok, fmt.Sprintf("hard=%v used=%v", q.Status.Hard, q.Status.Used)
	})

	first := newAssignment(ns, "first")
	createAssignment(t, first)
	waitForAssignment(t, first, 3*time.Minute, "first assignment Reserved", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})

	second := newAssignment(ns, "second")
	createAssignment(t, second)
	got := waitForAssignment(t, second, 90*time.Second, "second assignment Pending with QuotaExceeded", func(g *v1alpha1.GPUAssignment) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return g.Status.Phase == v1alpha1.PhasePending && c != nil && c.Status == metav1.ConditionFalse &&
			c.Reason == v1alpha1.ReasonQuotaExceeded
	})
	msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message
	if !strings.Contains(msg, "(1 of 1 devices of class "+class+")") {
		t.Errorf("QuotaExceeded message %q does not name 1 of 1 devices of class %s", msg, class)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel2()
	if err := k8sClient.Delete(ctx2, first); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete first assignment: %v", err)
	}
	poll(t, 3*time.Minute, "first assignment gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(first), &v1alpha1.GPUAssignment{})
		return apierrors.IsNotFound(err), fmt.Sprintf("err=%v", err)
	})
	waitForAssignment(t, second, 3*time.Minute, "second assignment Reserved", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}
