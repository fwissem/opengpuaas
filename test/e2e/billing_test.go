//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// The billing record (decision 16) on a real cluster: the controller writes
// one GPUUsageRecord per reservation in the application namespace, from the
// times stored on the reservation, and nobody else writes one. Exact values
// are the business of the unit and envtests; these check consistency with
// the stored times.

// usageDenial is the refusal of gpuusagerecord-write-protection.
const usageDenial = "GPU usage records are written only by the GPU portal controller and cluster administrators"

// records reads the billing records of the application namespace.
func records() *billing.CRStore {
	return &billing.CRStore{Reader: k8sClient, Writer: k8sClient, Namespace: policyNamespace}
}

// reservedFor creates a reservation of one slice in a new namespace of its own team
// and waits until it is Reserved; the record is deleted at the end, as a
// cluster administrator may.
func reservedFor(t *testing.T, prefix string) (string, *v1alpha1.GPUReservation, time.Time) {
	t.Helper()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, prefix)
	joinTeam(t, ns)
	ga := newAssignment(ns, "billed")
	// Registered first, so it runs last: once the reservation is gone and
	// its record ended, the record is deleted.
	t.Cleanup(func() {
		poll(t, 2*time.Minute, "reservation gone", func(ctx context.Context) (bool, string) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
			return apierrors.IsNotFound(err), fmt.Sprint(err)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rec := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: policyNamespace, Name: string(ga.UID)}}
		if err := k8sClient.Delete(ctx, rec); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete the billing record: %v", err)
		}
	})
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	return ns, got, meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).LastTransitionTime.UTC()
}

// waitForRecord polls the record of ga until check accepts it.
func waitForRecord(t *testing.T, ga *v1alpha1.GPUReservation, what string, check func(billing.Record) bool) billing.Record {
	t.Helper()
	var got billing.Record
	poll(t, time.Minute, what, func(ctx context.Context) (bool, string) {
		r, found, err := records().Get(ctx, ga.UID)
		if err != nil || !found {
			return false, fmt.Sprintf("found %v, err %v", found, err)
		}
		got = r
		return check(r), fmt.Sprintf("%+v", r)
	})
	return got
}

// holdGPU keeps a reservation whose interval is open for a few seconds, before
// a delete whose figures are checked: times are recorded to the second, and an
// interval that begins and ends in the same one has no row (billing.Rows). It
// waits and compares no clock, so this machine's does not matter.
func holdGPU(t *testing.T) {
	t.Helper()
	time.Sleep(5 * time.Second)
}

// TestBillingRecordLifecycle: a 20Gi reservation held about 5 s then
// deleted leaves one record with one closed interval from the stored
// Reserved=True time, ended Deleted, of exactly 20 x seconds / 3600 GB-hours
// (or the size of the real card's slice for 20).
func TestBillingRecordLifecycle(t *testing.T) {
	t.Parallel()
	ns, ga, start := reservedFor(t, "billing")
	slice := resource.MustParse(card.first.slice)
	memory := slice.Value()
	rec := waitForRecord(t, ga, "one open interval", func(r billing.Record) bool {
		return len(r.Intervals) == 1 && r.Intervals[0].Open()
	})
	if !rec.Intervals[0].Start.Equal(start) || rec.Intervals[0].Team != ns || rec.Memory != memory || rec.Namespace != ns {
		t.Errorf("open record %+v, want from %s for team %s", rec, start, ns)
	}
	time.Sleep(5 * time.Second)
	// The interval's end is stamped by the cluster's clock, and since
	// decision 46 the release completes within the second of the delete, so
	// the bounds come from the cluster where they can: the deletion
	// timestamp, read right after the delete while the finalizer holds the
	// reservation. Without it (already gone) and for the upper bound, the
	// API server's clock read before the delete and after the end.
	deleted := clusterNow(t)
	if err := k8sClient.Delete(opContext(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	var deleting v1alpha1.GPUReservation
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &deleting); err == nil && deleting.DeletionTimestamp != nil {
		deleted = deleting.DeletionTimestamp.Time
	}
	rec = waitForRecord(t, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	gone := clusterNow(t)
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{}); !apierrors.IsNotFound(err) {
		t.Errorf("the reservation after its record ended: %v, want gone", err)
	}
	iv := rec.Intervals[0]
	if len(rec.Intervals) != 1 || !iv.Start.Equal(start) || iv.End.Before(deleted) || iv.End.After(gone) ||
		iv.CloseReason != v1alpha1.UsageCloseReleased || rec.EndReason != v1alpha1.UsageEndDeleted {
		t.Fatalf("ended record %+v, want one interval from %s closed between %s and %s, Released, Deleted", rec, start, deleted, gone)
	}
	if m := billing.MonthOf(iv.Start); m == billing.MonthOf(iv.End) {
		lines := billing.Figures([]billing.Record{rec}, m, gone, func(billing.Key) billing.Key { return billing.Key{} })
		secs := int64(iv.End.Sub(iv.Start) / time.Second)
		if want := big.NewRat(memory*secs, 3600<<30); len(lines) != 1 || lines[0].GBHours().Cmp(want) != 0 {
			t.Errorf("GB-hours %v, want %s in GB x %d / 3600 = %s", lines, card.first.slice, secs, want.FloatString(6))
		}
	}
}

// TestBillingMetricsAgree: once a reservation's record has ended, the
// controller's opengpuaas_billing_reserved_gb_hours gauge of its team (the
// namespace's own) and month equals the record's GB-hours.
func TestBillingMetricsAgree(t *testing.T) {
	t.Parallel()
	ns, ga, _ := reservedFor(t, "billing-metrics")
	waitForRecord(t, ga, "one open interval", func(r billing.Record) bool { return len(r.Intervals) == 1 && r.Intervals[0].Open() })
	holdGPU(t)
	if err := k8sClient.Delete(opContext(t), ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	rec := waitForRecord(t, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	iv := rec.Intervals[0]
	m := billing.MonthOf(iv.Start)
	if m != billing.MonthOf(iv.End) {
		t.Skipf("the interval %s - %s crosses a month boundary", iv.Start, iv.End)
	}
	lines := billing.Figures([]billing.Record{rec}, m, time.Now(), func(billing.Key) billing.Key { return billing.Key{} })
	if len(lines) != 1 {
		t.Fatalf("figures of the record: %+v", lines)
	}
	want, _ := lines[0].GBHours().Float64()

	token := serviceAccountToken(t, ns, "billing-metrics-reader")
	bindMetricsReader(t, ns, "billing-metrics-reader")
	ca := serviceCA(t)
	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	var got float64
	poll(t, 2*time.Minute, "the team's reserved GB-hours", func(context.Context) (bool, string) {
		code, body := metricsGet(t, ca, ep.service, addr, token)
		if code != http.StatusOK {
			return false, fmt.Sprintf("status %d", code)
		}
		parser := expfmt.NewTextParser(model.UTF8Validation)
		families, err := parser.TextToMetricFamilies(strings.NewReader(body))
		if err != nil {
			return false, "parse: " + err.Error()
		}
		got = 0
		n := 0
		for _, s := range families["opengpuaas_billing_reserved_gb_hours"].GetMetric() {
			if findSeries(&dto.MetricFamily{Metric: []*dto.Metric{s}}, map[string]string{"team": ns, "month": m.String()}) != nil {
				got += s.GetGauge().GetValue()
				n++
			}
		}
		return n > 0 && got == want, fmt.Sprintf("%d series, %g GB-hours, want %g", n, got, want)
	})
}

// TestBillingTeamMove: a namespace relabelled to another team by a cluster
// administrator splits the record between the patch and the check.
func TestBillingTeamMove(t *testing.T) {
	t.Parallel()
	ns, ga, _ := reservedFor(t, "billing-move")
	waitForRecord(t, ga, "one open interval", func(r billing.Record) bool { return len(r.Intervals) == 1 && r.Intervals[0].Open() })
	time.Sleep(2 * time.Second) // past the second the interval opened in
	other := ns + "-moved"
	labelTeam(t, ns, other)
	// The split is stamped by the controller's clock, so both bounds come
	// from the API server's, not this machine's (a lab gate whose runner's
	// clock ran ahead put the patch a second after the split): when the team
	// label's manager changed it (the level it also owns is unchanged), and
	// the record's last write.
	var moved corev1.Namespace
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: ns}, &moved); err != nil {
		t.Fatalf("read namespace %s: %v", ns, err)
	}
	patched, ok := fieldSetAt(&moved, "f:metadata", "f:labels", "f:"+teamKey(t))
	if !ok {
		t.Fatalf("no manager owns the team label of %s: %+v", ns, moved.ManagedFields)
	}
	rec := waitForRecord(t, ga, "two intervals", func(r billing.Record) bool { return len(r.Intervals) == 2 })
	var stored v1alpha1.GPUUsageRecord
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: policyNamespace, Name: string(ga.UID)}, &stored); err != nil {
		t.Fatalf("read the billing record: %v", err)
	}
	written := lastWriteAt(&stored)
	split := rec.Intervals[1].Start
	if split.Before(patched) || split.After(written) || rec.Intervals[0].Team != ns || rec.Intervals[1].Team != other ||
		rec.Intervals[0].CloseReason != v1alpha1.UsageCloseTeamChanged {
		t.Errorf("intervals %+v, want a split from team %s to %s between %s and %s", rec.Intervals, ns, other, patched, written)
	}
}

// TestBillingRecordFenced: a namespace admin holding write rights on
// GPUUsageRecords (as OLM's aggregation into admin gives) cannot create one,
// in their namespace or the application namespace.
func TestBillingRecordFenced(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "billing-fence")
	joinTeam(t, ns)
	grantAdmin(t, ns)
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-gpuusagerecords-edit", Labels: map[string]string{"opengpuaas/test": "true"}},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpuusagerecords"}, Verbs: []string{"create"}}},
	}
	if err := k8sClient.Create(opContext(t), role); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create role: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), role) })
	grantRole(t, ns, testUser, role.Name)
	alice := userClient(t)
	record := func(namespace string) *v1alpha1.GPUUsageRecord {
		return &v1alpha1.GPUUsageRecord{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "forged"},
			Spec: v1alpha1.GPUUsageRecordSpec{
				Reservation: v1alpha1.UsageReservationRef{Namespace: ns, Name: "forged", UID: "00000000-0000-0000-0000-000000000000"},
				Pool:        firstPool(), Memory: resource.MustParse(card.first.slice),
				Intervals: []v1alpha1.UsageInterval{{Start: metav1.NewTime(time.Now().Add(-time.Hour)), Team: ns, Kind: v1alpha1.KindTimed}},
			},
		}
	}
	// Until the new binding is in effect RBAC refuses first; then the policy.
	poll(t, time.Minute, "the policy refuses the record", func(ctx context.Context) (bool, string) {
		err := alice.Create(ctx, record(ns), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), usageDenial), fmt.Sprint(err)
	})
	wantPolicyDenial(t, "a namespace admin creates a record in their namespace", alice.Create(opContext(t), record(ns), client.DryRunAll), usageDenial)
	if err := alice.Create(opContext(t), record(policyNamespace), client.DryRunAll); !apierrors.IsForbidden(err) {
		t.Errorf("a namespace admin creates a record in the application namespace: %v, want forbidden", err)
	}
}
