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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// optOut removes the opt-in label of the namespace, as a cluster admin does.
func optOut(t *testing.T, ns string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:null}}}`, optInLabel)))
	if err := k8sClient.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, patch); err != nil {
		t.Fatalf("remove the opt-in label of %s: %v", ns, err)
	}
}

func namespaceCondition(g *v1alpha1.GPUReservation, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionNamespaceEnabled)
	return c != nil && c.Status == status && c.Reason == reason
}

// TestOptOutKeepsRunningAssignments checks point 2 of the opt-out decision:
// removing the label stops nothing, the assignment reports it in its
// NamespaceEnabled condition, and new assignments are refused.
func TestOptOutKeepsRunningAssignments(t *testing.T) {
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "optout")
	optIn(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)

	// Each API call gets its own deadline: the waits between them are long.
	opCtx := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		return ctx
	}
	ga := newAssignment(ns, "running")
	ga.Spec.Requester = testUser
	if err := alice.Create(opCtx(), ga); err != nil {
		t.Fatalf("create a GPUReservation as %s: %v", testUser, err)
	}
	t.Cleanup(func() { deleteAssignment(t, ga) })
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved, NamespaceEnabled=True", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != "" &&
			namespaceCondition(g, metav1.ConditionTrue, v1alpha1.ReasonNamespaceEnabled)
	})
	claimName, device, expiresAt := got.Status.ClaimName, got.Status.Device, got.Status.ExpiresAt
	t.Logf("assignment reserved claim %s, device %s, expires at %s", claimName, device, expiresAt)

	pod := consumerPod(ns, "consumer", claimName)
	if err := k8sClient.Create(opCtx(), pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete consumer pod: %v", err)
		}
	})
	podRunning := func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			return false, err.Error()
		}
		return p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil,
			fmt.Sprintf("phase=%s deleting=%v conditions=%v", p.Status.Phase, p.DeletionTimestamp != nil, p.Status.Conditions)
	}
	poll(t, 3*time.Minute, "consumer pod Running", podRunning)

	optOut(t, ns)
	got = waitForAssignment(t, ga, 90*time.Second, "NamespaceEnabled=False after opt-out", func(g *v1alpha1.GPUReservation) bool {
		return namespaceCondition(g, metav1.ConditionFalse, v1alpha1.ReasonNamespaceDisabled)
	})
	msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionNamespaceEnabled).Message
	t.Logf("condition after opt-out: %s", msg)
	if want := expiresAt.UTC().Format(time.RFC3339); !strings.Contains(msg, want) {
		t.Errorf("NamespaceDisabled message %q does not give the expiry %s", msg, want)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.ClaimName != claimName || got.Status.Device != device {
		t.Errorf("after opt-out: phase=%s claim=%s device=%s, want Reserved with claim %s and device %s",
			got.Status.Phase, got.Status.ClaimName, got.Status.Device, claimName, device)
	}
	if ok, seen := podRunning(opCtx()); !ok {
		t.Errorf("consumer pod after opt-out: %s, want it still Running", seen)
	}

	second := newAssignment(ns, "after-opt-out")
	second.Spec.Requester = testUser
	err := alice.Create(opCtx(), second)
	if err == nil {
		t.Cleanup(func() { deleteAssignment(t, second) })
	}
	wantPolicyDenial(t, "new assignment after opt-out", err, "is not enabled for GPU assignments")

	optInOnly(t, ns)
	got = waitForAssignment(t, ga, 90*time.Second, "NamespaceEnabled=True after re-enabling", func(g *v1alpha1.GPUReservation) bool {
		return namespaceCondition(g, metav1.ConditionTrue, v1alpha1.ReasonNamespaceEnabled)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("after re-enabling: phase=%s, want Reserved", got.Status.Phase)
	}

	// Clean up in order: the pod first, so the assignment can release its claim.
	if err := k8sClient.Delete(opCtx(), pod); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete consumer pod: %v", err)
	}
	poll(t, 2*time.Minute, "consumer pod gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	if err := k8sClient.Delete(opCtx(), ga); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete assignment: %v", err)
	}
	poll(t, 2*time.Minute, "assignment gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}
