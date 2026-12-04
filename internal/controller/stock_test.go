package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The stock of reservations (F3): a namespace holds at most
// reservationsPerNamespace GPUReservations, and one refused for good at
// admission is deleted refusedReservationTTL after its refusal.

// TestStockBefore: the stock a reservation is judged against is the other
// reservations of its namespace created before it (by name within one
// second), leaving out those being deleted and those refused for good,
// which go by themselves.
func TestStockBefore(t *testing.T) {
	at := func(name string, sec int) v1alpha1.GPUReservation {
		return queueAssignment(name, testDeviceClass, sec, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	}
	refused := func(name string, sec int, reason string) v1alpha1.GPUReservation {
		return queueAssignment(name, testDeviceClass, sec, v1alpha1.PhaseFailed, reason)
	}
	deleting := at("deleting", 1)
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Unix(1_800_000_100, 0)}
	ga := at("m", 5)
	items := []v1alpha1.GPUReservation{
		at("earlier", 1), at("a-same-second", 5), ga, at("z-same-second", 5), at("later", 9),
		deleting, refused("churned", 2, v1alpha1.ReasonOverCreationLimit), refused("over", 3, v1alpha1.ReasonOverStock),
		refused("unoffered", 4, v1alpha1.ReasonUnknownPool), refused("over-quota", 4, v1alpha1.ReasonOverQuota),
	}
	// earlier, a-same-second, unoffered and over-quota: a refusal that is
	// not final, or one after admission, still holds its place.
	if got := stockBefore(&ga, items); got != 4 {
		t.Errorf("stockBefore = %d, want 4", got)
	}
}

// setStock sets reservationsPerNamespace until the test ends and waits until
// the controller reads it; the cleanup waits for the installed value.
func setStock(t *testing.T, value string, want int) {
	t.Helper()
	t.Cleanup(func() {
		eventually(t, waitTimeout, "the controller reads the default stock", func(context.Context) (bool, string) {
			got := testReconciler.teamPublisher.Settings().ReservationsPerNamespace
			return got == reservation.DefaultReservationsPerNamespace, fmt.Sprint(got)
		})
	})
	setParamKey(t, reservation.ParamReservationsPerNamespace, value)
	eventually(t, waitTimeout, "the controller reads the stock "+value, func(context.Context) (bool, string) {
		got := testReconciler.teamPublisher.Settings().ReservationsPerNamespace
		return got == want, fmt.Sprint(got)
	})
}

// setRefusedTTL shortens the delay before a reservation refused for good is
// deleted, until the test ends: a test-only seam below the setting's
// minute, as setCreationWindow is for the churn window.
func setRefusedTTL(t *testing.T, d time.Duration) {
	t.Helper()
	old := testReconciler.refusedTTL.Swap(int64(d))
	t.Cleanup(func() { testReconciler.refusedTTL.Store(old) })
}

// TestStockRefusesOverTheCap: with a cap of 2, the third reservation of a
// namespace is refused for good (OverStock) with a message naming the
// namespace and the cap; another namespace is not affected; once one is
// deleted, a new one passes again.
func TestStockRefusesOverTheCap(t *testing.T) {
	setStock(t, "2", 2)
	before := rejections(t, v1alpha1.ReasonOverStock)
	ns := newNamespace(t, true)
	first := waitReason(t, churnAssignment(t, ns, "s-0"), v1alpha1.ReasonUnknownPool)
	waitReason(t, churnAssignment(t, ns, "s-1"), v1alpha1.ReasonUnknownPool)
	over := waitReason(t, churnAssignment(t, ns, "s-2"), v1alpha1.ReasonOverStock)
	if msg, want := reservedMessage(over), fmt.Sprintf("namespace %s holds 2 GPU reservations, the most the administrator allows", ns); !strings.HasPrefix(msg, want) {
		t.Errorf("refusal message = %q, want it to start with %q", msg, want)
	}
	if over.Status.ClaimName != "" {
		t.Errorf("the refused reservation holds something: %s", describe(over))
	}
	waitForEvent(t, over, corev1.EventTypeWarning, eventRejected)
	eventually(t, waitTimeout, "the refusal counted", func(context.Context) (bool, string) {
		got := rejections(t, v1alpha1.ReasonOverStock)
		return got == before+1, fmt.Sprint(got)
	})
	waitReason(t, churnAssignment(t, newNamespace(t, true), "s-0"), v1alpha1.ReasonUnknownPool)

	if err := k8sClient.Delete(testCtx(t), first); err != nil {
		t.Fatal(err)
	}
	eventually(t, waitTimeout, "s-0 gone", func(ctx context.Context) (bool, string) {
		_, err := getAssignment(ctx, first)
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	// s-1 holds its place; s-2, refused for good, does not.
	waitReason(t, churnAssignment(t, ns, "s-3"), v1alpha1.ReasonUnknownPool)
}

// TestRefusedReservationDeletedAfterTTL: a reservation refused for good
// (here over the churn limit) gets a published deletion date and is deleted
// once it has passed, with a Normal event and the counter; a reservation
// refused for another reason, which an administrator can still mend, stays.
func TestRefusedReservationDeletedAfterTTL(t *testing.T) {
	setCreationLimit(t, "1", 1)
	setRefusedTTL(t, 3*time.Second)
	before := refusedDeletions(t, v1alpha1.ReasonOverCreationLimit)
	ns := newNamespace(t, true)
	kept := waitReason(t, churnAssignment(t, ns, "kept"), v1alpha1.ReasonUnknownPool)
	refused := waitReason(t, churnAssignment(t, ns, "refused"), v1alpha1.ReasonOverCreationLimit)
	eventually(t, waitTimeout, "the refused reservation deleted after its TTL", func(ctx context.Context) (bool, string) {
		got, err := getAssignment(ctx, refused)
		if err == nil {
			return false, describe(got)
		}
		return apierrors.IsNotFound(err), err.Error()
	})
	waitForEvent(t, refused, corev1.EventTypeNormal, eventDeletedAfterRefusal)
	// At least: in a whole suite run, an earlier test's refusal may reach
	// its own date meanwhile.
	if got := refusedDeletions(t, v1alpha1.ReasonOverCreationLimit); got < before+1 {
		t.Errorf("refused reservations deleted %v, want at least %v", got, before+1)
	}
	consistently(t, 5*time.Second, "the reservation refused UnknownPool stays", func(ctx context.Context) string {
		if _, err := getAssignment(ctx, kept); err != nil {
			return err.Error()
		}
		return ""
	})
}

// TestPolicyControllerDeletesRefusedForGood: controller-restrictions-
// assignments lets the controller delete a reservation refused for good at
// admission once its deletion date is published, never one refused for a
// reason that can still be mended, nor one with a claim.
func TestPolicyControllerDeletesRefusedForGood(t *testing.T) {
	setCreationLimit(t, "1", 1)
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	ns := newNamespace(t, true)
	unoffered := waitReason(t, churnAssignment(t, ns, "unoffered"), v1alpha1.ReasonUnknownPool)
	churned := waitForAssignment(t, churnAssignment(t, ns, "churned"), "refused for good with a deletion date", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverCreationLimit) && g.Status.DeleteAfter != nil
	})
	reserved := createAssignment(t, newNamespace(t, true), "reserved", time.Hour)
	reserve(t, reserved)

	const refused = "may delete only an expired GPUReservation"
	wantAllowed(t, "delete of a reservation refused for good", controller.Delete(ctx, churned.DeepCopy(), client.DryRunAll))
	wantDenied(t, "delete of a reservation refused UnknownPool", controller.Delete(ctx, unoffered.DeepCopy(), client.DryRunAll), refused)
	wantDenied(t, "delete of a Reserved reservation", controller.Delete(ctx, reserved.DeepCopy(), client.DryRunAll), refused)
}

// refusedDeletions reads opengpuaas_refused_reservations_deleted_total for
// the reason.
func refusedDeletions(t *testing.T, reason string) float64 {
	t.Helper()
	return counterValue(t, refusedDeleted, reason)
}
