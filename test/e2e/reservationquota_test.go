//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The reservation quota (decision 70) on a real cluster: the controller
// keeps the ResourceQuota opengpuaas-reservations in every namespace with a
// team, the cluster's quota controller fills its usage, and the API server
// refuses the create over the bound before storage.

// reservationQuotaResource is the one resource the quota counts.
const reservationQuotaResource corev1.ResourceName = "count/gpureservations.opengpuaas.io"

// reservationQuotaSettle is how long the controller may take to write the
// quota after a label or a parameter change, and the quota controller to
// fill its usage.
const reservationQuotaSettle = 90 * time.Second

// reservationQuotaOn tells whether the settings in force keep a quota
// (reservationsPerNamespace not 0).
func reservationQuotaOn(t *testing.T) bool {
	t.Helper()
	v, _ := paramValue(t, reservation.ParamReservationsPerNamespace)
	n, err := reservation.ParseReservationsPerNamespace(v)
	return err != nil || n != 0
}

// waitReservationQuota waits until ns holds the reservation quota with hard
// as its bound and the quota controller has filled its usage: until then
// the API server refuses every reservation create in ns ("status unknown
// for quota"). hard 0 waits for any bound.
func waitReservationQuota(t *testing.T, ns string, hard int64) *corev1.ResourceQuota {
	t.Helper()
	var q corev1.ResourceQuota
	poll(t, reservationQuotaSettle, "the reservation quota of "+ns, func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: controller.ReservationQuotaName}, &q); err != nil {
			return false, err.Error()
		}
		got, ok := q.Spec.Hard[reservationQuotaResource]
		_, used := q.Status.Used[reservationQuotaResource]
		status, filled := q.Status.Hard[reservationQuotaResource]
		ready := ok && used && filled && status.Cmp(got) == 0 && len(q.Spec.Hard) == 1 && (hard == 0 || got.Value() == hard)
		return ready, fmt.Sprintf("spec %v, status %v", q.Spec.Hard, q.Status)
	})
	return &q
}

// waitNoReservationQuota waits until ns holds no reservation quota.
func waitNoReservationQuota(t *testing.T, ns string) {
	t.Helper()
	poll(t, reservationQuotaSettle, "no reservation quota in "+ns, func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: controller.ReservationQuotaName}, &corev1.ResourceQuota{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

// TestReservationQuotaBoundsCreates: a namespace with a team gets the quota
// with the stock plus one hour of creations; with reservationsPerNamespace
// 2 and the churn limit off the bound is 2, the third create is refused by
// the API server before storage (nothing is stored), a delete passes, and
// with reservationsPerNamespace 0 the quota goes. The controller's token may
// write no other quota.
func TestReservationQuotaBoundsCreates(t *testing.T) {
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "e2e-rquota")
	if !reservationQuotaOn(t) {
		t.Skip("reservationsPerNamespace is 0 on this cluster: no reservation quota")
	}
	joinTeam(t, ns)

	stock, _ := paramValue(t, reservation.ParamReservationsPerNamespace)
	creations, _ := paramValue(t, reservation.ParamCreationsPerHour)
	s, err := reservation.ParseReservationsPerNamespace(stock)
	if err != nil {
		t.Fatal(err)
	}
	c, err := strconv.Atoi(creations)
	if err != nil {
		c = reservation.DefaultCreationsPerHour
	}
	waitReservationQuota(t, ns, int64(s+c))

	// The bound follows the settings.
	setParam(t, reservation.ParamCreationsPerHour, "0")
	setParam(t, reservation.ParamReservationsPerNamespace, "2")
	waitReservationQuota(t, ns, 2)
	for i := range 2 {
		createAssignment(t, newAssignment(ns, fmt.Sprint("rq-", i)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	third := newAssignment(ns, "rq-2")
	err = k8sClient.Create(ctx, third)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "exceeded quota: "+controller.ReservationQuotaName) {
		if err == nil {
			_ = k8sClient.Delete(ctx, third)
		}
		t.Fatalf("the third create: %v, want exceeded quota", err)
	}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(third), third); !apierrors.IsNotFound(err) {
		t.Errorf("the refused reservation: %v, want NotFound (refused before storage)", err)
	}
	if err := k8sClient.Delete(ctx, newAssignment(ns, "rq-0")); err != nil {
		t.Errorf("a delete at the bound: %v", err)
	}

	// The controller's token writes no other quota, and no other resource.
	ctrl := clientAs(t, controllerUser)
	other := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-other", Namespace: ns},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{reservationQuotaResource: resource.MustParse("1")}},
	}
	if err := ctrl.Create(ctx, other, client.DryRunAll); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "may write only the ResourceQuota") {
		t.Errorf("the controller creating another quota: %v", err)
	}
	pods := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: controller.ReservationQuotaName, Namespace: "default"},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")}},
	}
	if err := ctrl.Create(ctx, pods, client.DryRunAll); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "may only count GPUReservations") {
		t.Errorf("the controller limiting pods: %v", err)
	}

	// Off: the quota goes.
	setParam(t, reservation.ParamReservationsPerNamespace, "0")
	waitNoReservationQuota(t, ns)
}
