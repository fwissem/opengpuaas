package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// endedClaimTestLabel marks the namespaces the binding of
// gpureservation-ended-claim applies to in this suite (installPolicies).
// Elsewhere the controller tests make pods take the claim of an ended
// reservation on purpose, to test the controller's stop, the safety net
// behind the policy.
const endedClaimTestLabel = "envtest.opengpuaas.io/ended-claim-policy"

// endedClaimDenial is the refusal of gpureservation-ended-claim.
func endedClaimDenial(reservation string) string {
	return "reservation " + reservation + " has ended; create a new reservation"
}

// endedClaimNamespace is a namespace of newNamespace (a team, both pools
// granted, outside the bindings of the GPUReservation policies) under the
// binding of gpureservation-ended-claim.
func endedClaimNamespace(t *testing.T) string {
	t.Helper()
	ns := newNamespace(t, true)
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:"true"}}}`, endedClaimTestLabel)))
	if err := k8sClient.Patch(testCtx(t), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, patch); err != nil {
		t.Fatalf("label namespace %s: %v", ns, err)
	}
	return ns
}

// eventuallyAllowed waits until the request do makes is admitted: the
// policy reads the reservations through an informer.
func eventuallyAllowed(t *testing.T, what string, do func(context.Context) error) {
	t.Helper()
	eventually(t, waitTimeout, what, func(ctx context.Context) (bool, string) {
		err := do(ctx)
		return err == nil, fmt.Sprint(err)
	})
}

// TestPolicyEndedReservationClaim (decision 68) walks a reservation through
// its life with the controller and checks, at each stage, what
// gpureservation-ended-claim does with a new pod that names its claim:
// admitted while Reserved, refused with the reservation's name once
// Expired, admitted again once renewed, refused once released (Releasing,
// claim still in use until the stop date) and after Reclaim now. At every
// ended stage a pod without a claim, a pod naming a template of the same
// name, a pod naming the same claim name in another namespace and the
// controller's allocation pod are admitted, and the claim is still there:
// the policy, not the claim's absence, keeps new pods off.
func TestPolicyEndedReservationClaim(t *testing.T) {
	ctx := testCtx(t)
	ns := endedClaimNamespace(t)
	other := endedClaimNamespace(t)
	controller := clientAs(t, controllerIdentity)
	ga := reserve(t, createAssignment(t, ns, "ends", time.Hour))
	claimName := ClaimName(ga.Name)
	// The scheduler's delete-protection finalizer: the release deletes the
	// claim before it stops the pods.
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.AddFinalizer(c, resourcev1.Finalizer) })

	newPod := func(ctx context.Context) error {
		return k8sClient.Create(ctx, consumerPod(ns, "late-"+randomSuffix(t), claimName), client.DryRunAll)
	}
	// Reserved: a pod on the claim is admitted, and takes it.
	user := createPod(t, consumerPod(ns, "user", claimName))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry(user.Name, user.UID))
	})
	wantAllowed(t, "a pod on the claim of a Reserved reservation", newPod(ctx))

	notJudged := func(stage string) {
		t.Helper()
		ctx := testCtx(t)
		wantAllowed(t, stage+": a pod without a claim", k8sClient.Create(ctx, plainPod(ns, "plain-"+randomSuffix(t)), client.DryRunAll))
		templated := consumerPod(ns, "templated-"+randomSuffix(t), claimName)
		templated.Spec.ResourceClaims[0].ResourceClaimName = nil
		templated.Spec.ResourceClaims[0].ResourceClaimTemplateName = ptr.To(claimName)
		wantAllowed(t, stage+": a pod naming a template of the claim's name", k8sClient.Create(ctx, templated, client.DryRunAll))
		wantAllowed(t, stage+": a pod on the same claim name in another namespace",
			k8sClient.Create(ctx, consumerPod(other, "elsewhere-"+randomSuffix(t), claimName), client.DryRunAll))
		cur, err := getAssignment(ctx, ga)
		if err != nil {
			t.Fatal(err)
		}
		alloc := buildAllocationPod(cur, claimName, testImage, nil)
		if err := controllerutil.SetControllerReference(cur, alloc, testScheme); err != nil {
			t.Fatal(err)
		}
		wantAllowed(t, stage+": the controller's allocation pod", controller.Create(ctx, alloc, client.DryRunAll))
		claim, err := getClaim(ctx, ga)
		if err != nil {
			t.Fatalf("%s: claim: %v", stage, err)
		}
		t.Logf("%s: %s; claim allocated=%v deleting=%v reservedFor=%d", stage, describe(cur),
			claim.Status.Allocation != nil, !claim.DeletionTimestamp.IsZero(), len(claim.Status.ReservedFor))
	}

	// Expired: the claim stays, allocated, until the deletion date.
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, ga, "Expired with a stop date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.PodsStopAt != nil && g.Status.DeleteAfter != nil
	})
	eventuallyDenied(t, "a pod on the claim of an Expired reservation", newPod, endedClaimDenial(ga.Name))
	notJudged("Expired")
	assertUntouched(t, "Expired", user)

	// Renewed: Reserved again, new pods are admitted again.
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Hour} }); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, ga, "renewed to Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && hasCondition(g, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonRenewed)
	})
	eventuallyAllowed(t, "a pod on the claim of a renewed reservation", newPod)

	// Released while a pod uses the claim: Releasing, the claim kept until
	// the stop date (the release stop delay, 15 minutes).
	if err := k8sClient.Delete(ctx, ga.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, ga, "Releasing, claim in use until a stop date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReleasing && g.Status.PodsStopAt != nil &&
			hasCondition(g, v1alpha1.ConditionReleased, metav1.ConditionFalse, v1alpha1.ReasonClaimInUse)
	})
	eventuallyDenied(t, "a pod on the claim of a released reservation", newPod, endedClaimDenial(ga.Name))
	notJudged("Releasing")
	assertUntouched(t, "Releasing, before the stop date", user)

	// Reclaim now: the stop date is now, the claim is deleted (kept by its
	// finalizer while the pod stops) and the pod is stopped.
	value, err := ReclaimValue(time.Now(), "urgent job")
	if err != nil {
		t.Fatal(err)
	}
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, v1alpha1.AnnotationReclaim, value)))
	if err := k8sClient.Patch(ctx, ga.DeepCopy(), patch); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, ga, "condition Reclaimed", func(g *v1alpha1.GPUReservation) bool {
		return meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionReclaimed)
	})
	eventually(t, waitTimeout, "the consumer is terminating", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(user), &cur); err != nil {
			return false, err.Error()
		}
		return !cur.DeletionTimestamp.IsZero(), "not deleted"
	})
	eventuallyDenied(t, "a pod on the claim of a reclaimed reservation", newPod, endedClaimDenial(ga.Name))
	notJudged("Reclaimed")

	// The kubelet ends the pod, the resourceclaim controller drops the
	// claim's finalizer: claim and reservation go.
	if err := clientAs(t, nodeIdentity).Delete(ctx, user, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	removeEntry(t, ga, user.UID)
	eventually(t, waitTimeout, "reservation removed from the claim", func(ctx context.Context) (bool, string) {
		c, err := getClaim(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		return len(c.Status.ReservedFor) == 0, fmt.Sprintf("reservedFor=%v", c.Status.ReservedFor)
	})
	updateClaim(t, ga, func(c *resourcev1.ResourceClaim) { controllerutil.RemoveFinalizer(c, resourcev1.Finalizer) })
	waitForAssignmentGone(t, ga)
}

// TestPolicyEndedReservationLeavesOthersAlone (decision 68): while one
// reservation of a namespace has ended, another one of the same namespace
// is created, allocated through the controller's allocation pod (reserve
// fails if the policy refuses it), reserved, extended before its expiry,
// and new pods on its claim are admitted throughout; only the ended
// reservation's claim is refused.
func TestPolicyEndedReservationLeavesOthersAlone(t *testing.T) {
	ctx := testCtx(t)
	ns := endedClaimNamespace(t)
	old := reserve(t, createAssignment(t, ns, "old", time.Hour))
	if err := updateAssignment(ctx, old, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: time.Second} }); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, old, "Expired", func(g *v1alpha1.GPUReservation) bool { return g.Status.Phase == v1alpha1.PhaseExpired })
	eventuallyDenied(t, "a pod on the ended claim", func(ctx context.Context) error {
		return k8sClient.Create(ctx, consumerPod(ns, "late-"+randomSuffix(t), ClaimName(old.Name)), client.DryRunAll)
	}, endedClaimDenial(old.Name))

	next := reserve(t, createAssignment(t, ns, "next", time.Hour))
	onNext := func(ctx context.Context) error {
		return k8sClient.Create(ctx, consumerPod(ns, "next-"+randomSuffix(t), ClaimName(next.Name)), client.DryRunAll)
	}
	wantAllowed(t, "a pod on the new reservation's claim", onNext(ctx))

	// Extended before its expiry: still Reserved, pods still admitted.
	if err := updateAssignment(ctx, next, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour} }); err != nil {
		t.Fatal(err)
	}
	want := heldDurationAnchor(t, next).Add(2 * time.Hour)
	waitForAssignment(t, next, "extended, still Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
	})
	wantAllowed(t, "a pod on the extended reservation's claim", onNext(ctx))
}

// TestPolicyEndedReservationPendingAndFailed (decision 68, review S1, S2):
// a Pending reservation does not refuse pods on its claim, and neither does
// a reservation Failed with NameConflict, before or after its delete: the
// claim of its name belongs to someone else, whose pods must not be
// refused while the deleted reservation is held (here by a finalizer of
// another party).
func TestPolicyEndedReservationPendingAndFailed(t *testing.T) {
	ctx := testCtx(t)
	ns := endedClaimNamespace(t)

	pending := createAssignment(t, ns, "waiting", time.Hour)
	waitForAssignment(t, pending, "Pending", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && g.Status.ClaimName != ""
	})
	wantAllowed(t, "a pod on the claim of a Pending reservation",
		k8sClient.Create(ctx, consumerPod(ns, "on-pending", ClaimName(pending.Name)), client.DryRunAll))

	// A claim of the reservation's name that is not its own.
	owner := fakeAssignment(t, ns)
	owner.Name = "taken"
	foreign := buildClaim(owner, testDeviceClass, testDriver, nil)
	foreign.Labels = nil
	if err := claimWriter.Create(ctx, foreign); err != nil {
		t.Fatalf("create claim: %v", err)
	}
	const hold = "example.com/hold"
	failed := createAssignment(t, ns, "taken", time.Hour, func(g *v1alpha1.GPUReservation) { g.Finalizers = []string{hold} })
	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)
		cur, err := getAssignment(ctx, failed)
		if err == nil && controllerutil.RemoveFinalizer(cur, hold) {
			_ = k8sClient.Update(ctx, cur)
		}
	})
	waitForConflict(t, failed, "not controlled by this reservation")
	ownersPod := func(ctx context.Context) error {
		return k8sClient.Create(ctx, consumerPod(ns, "owners-"+randomSuffix(t), foreign.Name), client.DryRunAll)
	}
	wantAllowed(t, "the claim owner's pod while the reservation is Failed", ownersPod(ctx))

	if err := k8sClient.Delete(ctx, failed.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waitForAssignment(t, failed, "deleted, the controller's finalizer gone, held by the other", func(g *v1alpha1.GPUReservation) bool {
		return !g.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(g, Finalizer)
	})
	consistently(t, 3*time.Second, "the claim owner's pod after the delete", func(ctx context.Context) string {
		if err := ownersPod(ctx); err != nil {
			return err.Error()
		}
		return ""
	})
}
