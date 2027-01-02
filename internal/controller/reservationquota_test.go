package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The denials of controller-restrictions-quotas.
const (
	quotaNameDenial  = "the GPU portal controller may write only the ResourceQuota opengpuaas-reservations"
	quotaShapeDenial = "the ResourceQuota opengpuaas-reservations of the GPU portal controller may only count GPUReservations"
	quotaMetaDenial  = "the ResourceQuota opengpuaas-reservations of the GPU portal controller may carry no finalizer and no owner reference"
)

// TestReservationQuotaHard (decision 70): the stored bound is the stock plus
// one hour of creations; no stock limit, no quota.
func TestReservationQuotaHard(t *testing.T) {
	for _, tt := range []struct {
		name             string
		stock, creations int
		want             int
	}{
		{"defaults", reservation.DefaultReservationsPerNamespace, reservation.DefaultCreationsPerHour, 130},
		{"no churn limit", 100, 0, 100},
		{"no stock limit", 0, 30, 0},
		{"both off", 0, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := Settings{ReservationsPerNamespace: tt.stock, CreationsPerHour: tt.creations}
			if got := reservationQuotaHard(s); got != tt.want {
				t.Errorf("reservationQuotaHard(%d, %d) = %d, want %d", tt.stock, tt.creations, got, tt.want)
			}
		})
	}
	if got := reservationQuotaHard(NewTeamPublisher(nil, nil, policyParamsKey).Settings()); got != 130 {
		t.Errorf("the default bound is %d, want 130", got)
	}
}

// reservationQuota reads the publisher's quota in ns; nil when there is none.
func reservationQuota(t *testing.T, ns string) *corev1.ResourceQuota {
	t.Helper()
	var q corev1.ResourceQuota
	err := adminClient.Get(testCtx(t), client.ObjectKey{Namespace: ns, Name: ReservationQuotaName}, &q)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &q
}

// wantQuotaHard checks that ns holds the publisher's quota with hard as its
// only limit, no scope, and the project label.
func wantQuotaHard(t *testing.T, ns string, hard int64) {
	t.Helper()
	q := reservationQuota(t, ns)
	if q == nil {
		t.Fatalf("namespace %s holds no %s", ns, ReservationQuotaName)
	}
	got, ok := q.Spec.Hard[reservationQuotaResource]
	if len(q.Spec.Hard) != 1 || !ok || got.Value() != hard ||
		len(q.Spec.Scopes) != 0 || q.Spec.ScopeSelector != nil {
		t.Errorf("%s/%s spec = %+v, want only %s=%d", ns, ReservationQuotaName, q.Spec, reservationQuotaResource, hard)
	}
	if q.Labels[LabelPartOf] != PartOfValue {
		t.Errorf("%s/%s labels = %v, want %s=%s", ns, ReservationQuotaName, q.Labels, LabelPartOf, PartOfValue)
	}
}

// setQuotaStatus writes the status the quota controller of
// kube-controller-manager, which envtest has not got, would write: until a
// quota has one, the API server refuses every create it counts.
func setQuotaStatus(t *testing.T, ns, name string) {
	t.Helper()
	ctx := testCtx(t)
	var q corev1.ResourceQuota
	if err := adminClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &q); err != nil {
		t.Fatal(err)
	}
	q.Status.Hard = q.Spec.Hard.DeepCopy()
	q.Status.Used = corev1.ResourceList{}
	for k := range q.Spec.Hard {
		q.Status.Used[k] = resource.MustParse("0")
	}
	if err := adminClient.Status().Update(ctx, &q); err != nil {
		t.Fatal(err)
	}
}

// TestReservationQuotaKept (decision 70): the team publisher keeps, in every
// namespace with a team, the ResourceQuota opengpuaas-reservations, made with
// the bound of the settings, rewritten when the setting changes or an
// administrator edits it, deleted when the namespace loses its team or the
// setting is 0, and never touching an administrator's own quota. The API
// server then refuses the create over the bound, before storage, while a
// delete always passes. The publisher writes as the controller, so its
// ClusterRole and controller-restrictions-quotas apply.
func TestReservationQuotaKept(t *testing.T) {
	ctx := testCtx(t)
	ctrlClient, err := impersonatingClient(controllerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	// A publisher of its own (the suite's keeps no quota: envtest runs no
	// quota controller), reading as the administrator.
	p := NewTeamPublisher(nil, ctrlClient, policyParamsKey)
	p.reader = adminClient
	ns := teamNamespace(t, nil)
	other := teamNamespace(t, nil)
	t.Cleanup(func() { deleteAssignments(ns) })
	t.Cleanup(func() { _ = p.syncReservationQuotas(context.WithoutCancel(ctx), 0, nil) })

	// An administrator's own quota, which also counts reservations.
	own := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "site-objects", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			reservationQuotaResource: resource.MustParse("1000"), corev1.ResourcePods: resource.MustParse("50"),
		}},
	}
	if err := adminClient.Create(ctx, own); err != nil {
		t.Fatal(err)
	}

	// Made with the default bound, only where there is a team.
	hard := reservationQuotaHard(p.Settings())
	if err := p.syncReservationQuotas(ctx, hard, []string{ns}); err != nil {
		t.Fatal(err)
	}
	wantQuotaHard(t, ns, int64(hard))
	if q := reservationQuota(t, other); q != nil {
		t.Errorf("namespace %s without a team holds %+v", other, q.Spec)
	}

	// Rewritten on a setting change.
	if err := p.syncReservationQuotas(ctx, 3, []string{ns}); err != nil {
		t.Fatal(err)
	}
	wantQuotaHard(t, ns, 3)

	// An administrator's edit of it is undone.
	q := reservationQuota(t, ns)
	q.Spec.Hard[corev1.ResourcePods] = resource.MustParse("1")
	if err := adminClient.Update(ctx, q); err != nil {
		t.Fatal(err)
	}
	if err := p.syncReservationQuotas(ctx, 3, []string{ns}); err != nil {
		t.Fatal(err)
	}
	wantQuotaHard(t, ns, 3)

	// The administrator's own quota is left as it was.
	var gotOwn corev1.ResourceQuota
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(own), &gotOwn); err != nil {
		t.Fatal(err)
	}
	if len(gotOwn.Spec.Hard) != 2 || gotOwn.Spec.Hard.Pods().String() != "50" {
		t.Errorf("the administrator's quota changed: %+v", gotOwn.Spec)
	}

	// The third create passes, the fourth is refused before storage; the
	// stricter of the two quotas applies. A delete always passes.
	setQuotaStatus(t, ns, ReservationQuotaName)
	setQuotaStatus(t, ns, own.Name)
	for i := range 3 {
		if err := adminClient.Create(ctx, plainAssignment(ns, fmt.Sprint("r-", i), time.Hour)); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	err = adminClient.Create(ctx, plainAssignment(ns, "r-3", time.Hour))
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "exceeded quota: "+ReservationQuotaName) {
		t.Fatalf("the fourth create: %v, want exceeded quota: %s", err, ReservationQuotaName)
	}
	if err := adminClient.Delete(ctx, plainAssignment(ns, "r-0", time.Hour)); err != nil {
		t.Errorf("a delete over the bound: %v", err)
	}

	// Gone when the namespace loses its team, and with the setting 0.
	if err := p.syncReservationQuotas(ctx, 3, nil); err != nil {
		t.Fatal(err)
	}
	if q := reservationQuota(t, ns); q != nil {
		t.Errorf("namespace %s without a team still holds %+v", ns, q.Spec)
	}
	if err := p.syncReservationQuotas(ctx, 0, []string{ns}); err != nil {
		t.Fatal(err)
	}
	if q := reservationQuota(t, ns); q != nil {
		t.Errorf("the setting 0 left %+v", q.Spec)
	}
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(own), &gotOwn); err != nil {
		t.Errorf("the administrator's quota after the publisher's deletes: %v", err)
	}
}

// TestReservationQuotaPublished (decision 70): a publication keeps the quota
// of a namespace with a team label, with the bound of the settings read from
// the parameter ConfigMap, and none in a namespace without one. Every quota
// it made is deleted on return: other tests create reservations in their
// namespaces, which envtest's missing quota controller would refuse.
func TestReservationQuotaPublished(t *testing.T) {
	ctx := testCtx(t)
	ctrlClient, err := impersonatingClient(controllerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	p := NewTeamPublisher(nil, ctrlClient, policyParamsKey)
	p.reader = adminClient
	t.Cleanup(func() { _ = p.syncReservationQuotas(context.WithoutCancel(ctx), 0, nil) })
	teamed := teamNamespace(t, map[string]string{testTeamKey: "rq-" + randomSuffix(t)})
	plain := teamNamespace(t, nil)
	if err := p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	wantQuotaHard(t, teamed, int64(reservationQuotaHard(p.Settings())))
	if q := reservationQuota(t, plain); q != nil {
		t.Errorf("namespace %s without a team holds %+v", plain, q.Spec)
	}
}

// TestReservationQuotaFence (decision 70): the controller's token may write
// the ResourceQuota opengpuaas-reservations only, counting GPUReservations
// only, with no scope, finalizer or owner reference; RBAC keeps it from
// reading, changing or deleting any other quota.
func TestReservationQuotaFence(t *testing.T) {
	ctx := testCtx(t)
	ctrlClient, err := impersonatingClient(controllerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	ns := teamNamespace(t, nil)
	quota := func(name string, hard corev1.ResourceList) *corev1.ResourceQuota {
		return &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: corev1.ResourceQuotaSpec{Hard: hard}}
	}
	reservations := corev1.ResourceList{reservationQuotaResource: resource.MustParse("5")}
	withPods := corev1.ResourceList{reservationQuotaResource: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("0")}

	wantAllowed(t, "its own quota", ctrlClient.Create(ctx, quota(ReservationQuotaName, reservations), client.DryRunAll))
	wantDenied(t, "another quota", ctrlClient.Create(ctx, quota("other", reservations), client.DryRunAll), quotaNameDenial)
	wantDenied(t, "another resource", ctrlClient.Create(ctx, quota(ReservationQuotaName, withPods), client.DryRunAll), quotaShapeDenial)
	wantDenied(t, "pods only", ctrlClient.Create(ctx, quota(ReservationQuotaName, corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")}), client.DryRunAll), quotaShapeDenial)
	scoped := quota(ReservationQuotaName, reservations)
	scoped.Spec.Scopes = []corev1.ResourceQuotaScope{corev1.ResourceQuotaScopeTerminating}
	wantDenied(t, "a scope", ctrlClient.Create(ctx, scoped, client.DryRunAll), quotaShapeDenial)
	selected := quota(ReservationQuotaName, reservations)
	selected.Spec.ScopeSelector = &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{
		{ScopeName: corev1.ResourceQuotaScopeBestEffort, Operator: corev1.ScopeSelectorOpExists},
	}}
	wantDenied(t, "a scope selector", ctrlClient.Create(ctx, selected, client.DryRunAll), quotaShapeDenial)
	held := quota(ReservationQuotaName, reservations)
	held.Finalizers = []string{"example.com/hold"}
	wantDenied(t, "a finalizer", ctrlClient.Create(ctx, held, client.DryRunAll), quotaMetaDenial)
	owned := quota(ReservationQuotaName, reservations)
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: ns, UID: "0000"}}
	wantDenied(t, "an owner reference", ctrlClient.Create(ctx, owned, client.DryRunAll), quotaMetaDenial)

	// Updates: its own quota keeps its shape.
	if err := ctrlClient.Create(ctx, quota(ReservationQuotaName, reservations)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = adminClient.Delete(context.WithoutCancel(ctx), quota(ReservationQuotaName, nil))
	})
	var mine corev1.ResourceQuota
	if err := ctrlClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: ReservationQuotaName}, &mine); err != nil {
		t.Fatal(err)
	}
	mine.Spec.Hard = withPods
	wantDenied(t, "widening its own", ctrlClient.Update(ctx, &mine, client.DryRunAll), quotaShapeDenial)

	// An administrator's quota: RBAC refuses reading, updating and deleting it.
	site := quota("site-objects", withPods)
	if err := adminClient.Create(ctx, site); err != nil {
		t.Fatal(err)
	}
	if err := ctrlClient.Get(ctx, client.ObjectKeyFromObject(site), &corev1.ResourceQuota{}); !apierrors.IsForbidden(err) {
		t.Errorf("reading another quota: %v, want forbidden", err)
	}
	site.Spec.Hard = reservations
	if err := ctrlClient.Update(ctx, site, client.DryRunAll); !apierrors.IsForbidden(err) {
		t.Errorf("updating another quota: %v, want forbidden", err)
	}
	if err := ctrlClient.Delete(ctx, site, client.DryRunAll); !apierrors.IsForbidden(err) {
		t.Errorf("deleting another quota: %v, want forbidden", err)
	}
	// The cache's list and watch, by name only.
	var list corev1.ResourceQuotaList
	if err := ctrlClient.List(ctx, &list, client.MatchingFields{"metadata.name": ReservationQuotaName}); err != nil {
		t.Errorf("listing its own quotas: %v", err)
	}
	if err := ctrlClient.List(ctx, &list); !apierrors.IsForbidden(err) {
		t.Errorf("listing every quota: %v, want forbidden", err)
	}
}
