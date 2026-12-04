package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The stock of reservations (F3): a namespace holds at most
// reservationsPerNamespace GPUReservations, and one refused for good at
// admission is deleted refusedReservationTTL after its refusal.

// TestStockBefore: the stock a reservation is judged against is the other
// reservations of its namespace created before it (by name within one
// second), every one still stored, one being deleted included (a finalizer
// may hold it there), except one refused for good and not deleted yet,
// which goes by itself at its date.
func TestStockBefore(t *testing.T) {
	at := func(name string, sec int) v1alpha1.GPUReservation {
		return queueAssignment(name, testDeviceClass, sec, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	}
	refused := func(name string, sec int, reason string) v1alpha1.GPUReservation {
		return queueAssignment(name, testDeviceClass, sec, v1alpha1.PhaseFailed, reason)
	}
	gone := &metav1.Time{Time: time.Unix(1_800_000_100, 0)}
	deleting := at("deleting", 1)
	deleting.DeletionTimestamp = gone
	held := refused("held", 2, v1alpha1.ReasonOverStock)
	held.DeletionTimestamp = gone
	ga := at("m", 5)
	items := []v1alpha1.GPUReservation{
		at("earlier", 1), at("a-same-second", 5), ga, at("z-same-second", 5), at("later", 9),
		deleting, held, refused("churned", 2, v1alpha1.ReasonOverCreationLimit), refused("over", 3, v1alpha1.ReasonOverStock),
		refused("unoffered", 4, v1alpha1.ReasonUnknownPool), refused("over-quota", 4, v1alpha1.ReasonOverQuota),
	}
	// earlier, a-same-second, deleting, held (deleted, still stored),
	// unoffered and over-quota (a refusal that is not final, or one after
	// admission).
	if got := stockBefore(&ga, items); got != 6 {
		t.Errorf("stockBefore = %d, want 6", got)
	}
}

// forbiddingDeleter refuses every delete, as an older
// controller-restrictions-assignments without the rule for refusals does.
type forbiddingDeleter struct{ client.Client }

func (forbiddingDeleter) Delete(context.Context, client.Object, ...client.DeleteOption) error {
	return apierrors.NewForbidden(schema.GroupResource{Group: "opengpuaas.io", Resource: "gpureservations"}, "x",
		fmt.Errorf("ValidatingAdmissionPolicy denied"))
}

// TestDeleteRefusedForbiddenParks: a refused deletion is parked until the
// TTL, without an error that the workqueue would retry for ever.
func TestDeleteRefusedForbiddenParks(t *testing.T) {
	r := &GPUReservationReconciler{client: forbiddingDeleter{}, warned: &sync.Map{},
		teamPublisher: NewTeamPublisher(nil, nil, types.NamespacedName{})}
	ga := queueAssignment("refused", testDeviceClass, 0, v1alpha1.PhaseFailed, v1alpha1.ReasonOverStock)
	ga.Status.DeleteAfter = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	res, err := r.deleteRefused(testCtx(t), ga.DeepCopy(), &ga, ctrl.Result{})
	if err != nil || res.RequeueAfter != reservation.DefaultRefusedReservationTTL {
		t.Errorf("deleteRefused = %+v, %v; want a requeue after %s and no error", res, err, reservation.DefaultRefusedReservationTTL)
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
// deleted, until the test ends, in the settings the controller reads: a
// test-only override below the setting's minute.
func setRefusedTTL(t *testing.T, d time.Duration) {
	t.Helper()
	old := testReconciler.teamPublisher.refusedTTLOverride.Swap(int64(d))
	t.Cleanup(func() { testReconciler.teamPublisher.refusedTTLOverride.Store(old) })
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

// clusterAdmin is a cluster administrator (rule e3 lets it add a finalizer).
func clusterAdmin(t *testing.T) client.Client {
	t.Helper()
	return clientAs(t, rest.ImpersonationConfig{UserName: "envtest-cluster-admin", Groups: []string{"system:masters"}})
}

// TestRefusedReservationHeldByFinalizer (F3, H1): a reservation refused for
// good that a finalizer holds after its deletion is not reported deleted
// (no DeletedAfterRefusal event, no count), and it still counts in its
// namespace's stock, so a held one cannot be used to pass the cap.
func TestRefusedReservationHeldByFinalizer(t *testing.T) {
	setCreationLimit(t, "1", 1)
	setRefusedTTL(t, 3*time.Second)
	before := refusedDeletions(t, v1alpha1.ReasonOverCreationLimit)
	ctx := testCtx(t)
	ns := newNamespace(t, true)
	waitReason(t, churnAssignment(t, ns, "first"), v1alpha1.ReasonUnknownPool)
	held := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: ns, Finalizers: []string{"example.com/keep"}},
		Spec:       v1alpha1.GPUReservationSpec{Pool: unofferedPool, Duration: &metav1.Duration{Duration: time.Hour}},
	}
	if err := clusterAdmin(t).Create(ctx, held); err != nil {
		t.Fatalf("create the held reservation: %v", err)
	}
	t.Cleanup(func() {
		_ = updateAssignment(context.Background(), held, func(g *v1alpha1.GPUReservation) { g.Finalizers = nil })
	})
	waitForAssignment(t, held, "deleted after its TTL, held by its finalizer", func(g *v1alpha1.GPUReservation) bool {
		return !g.DeletionTimestamp.IsZero()
	})
	consistently(t, 3*time.Second, "no deletion reported for the held reservation", func(ctx context.Context) string {
		if n, err := eventCount(ctx, held, corev1.EventTypeNormal, eventDeletedAfterRefusal); err != nil || n != 0 {
			return fmt.Sprintf("events %d (%v)", n, err)
		}
		return ""
	})
	if got := refusedDeletions(t, v1alpha1.ReasonOverCreationLimit); got != before {
		t.Errorf("refused reservations deleted %v, want %v (held is not gone)", got, before)
	}
	var list v1alpha1.GPUReservationList
	if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	next := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "zz-next", UID: "next", CreationTimestamp: metav1.Now()}}
	if n := stockBefore(next, list.Items); n != 2 {
		t.Errorf("stock with the held reservation = %d, want 2 (first and held)", n)
	}
}

// TestPolicyControllerRefusedDeleteDenials (L3): the controller may not
// delete a reservation stored as refused for good that has a claim name,
// nor one without a published deletion date.
func TestPolicyControllerRefusedDeleteDenials(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	ns := newNamespace(t, true)
	const refused = "may delete only an expired GPUReservation"
	cases := []struct {
		name  string
		claim string
		date  bool
		ga    *v1alpha1.GPUReservation
	}{
		{name: "with a claim name", claim: "gpur-x-gpu", date: true},
		{name: "without a deletion date"},
	}
	for i := range cases {
		cases[i].ga = waitReason(t, churnAssignment(t, ns, "l3-"+strings.ReplaceAll(cases[i].name, " ", "-")), v1alpha1.ReasonUnknownPool)
	}
	// The controller would date a forged refusal at once: it is stopped
	// while the stored status is forged, and started again after.
	if err := stopManager(); err != nil {
		t.Fatalf("stop the manager: %v", err)
	}
	t.Cleanup(func() {
		stop, err := startManager(impersonating(testCfg, controllerIdentity), testScheme)
		if err != nil {
			t.Fatalf("start the manager again: %v", err)
		}
		stopManager = stop
	})
	for _, tc := range cases {
		cur, err := getAssignment(ctx, tc.ga)
		if err != nil {
			t.Fatal(err)
		}
		cur.Status.ClaimName, cur.Status.DeleteAfter = tc.claim, nil
		if tc.date {
			cur.Status.DeleteAfter = &metav1.Time{Time: time.Now().Add(-time.Minute).Truncate(time.Second)}
		}
		setCondition(cur, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonOverStock, "forged")
		if err := adminClient.Status().Update(ctx, cur); err != nil {
			t.Fatal(err)
		}
		wantDenied(t, "delete of a reservation refused for good "+tc.name, controller.Delete(ctx, cur, client.DryRunAll), refused)
	}
}
