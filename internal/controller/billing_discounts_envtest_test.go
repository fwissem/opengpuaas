package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

const gputeamStatusDenial = "the status of a GPUTeam is written only by the GPU portal controller and cluster administrators"

// setDiscounts writes the discounts of a GPUTeam as a cluster administrator.
func setDiscounts(t *testing.T, name string, discounts ...v1alpha1.TeamDiscount) {
	t.Helper()
	ctx := testCtx(t)
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var gt v1alpha1.GPUTeam
		if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &gt); err != nil {
			return err
		}
		gt.Spec.Discounts = discounts
		return adminClient.Update(ctx, &gt)
	}); err != nil {
		t.Fatalf("set the discounts of GPUTeam %s: %v", name, err)
	}
}

// percents are the discounts of the intervals of rec; "" for none.
func percents(rec billing.Record) []string {
	var out []string
	for _, iv := range rec.Intervals {
		p := ""
		if d := iv.Weights.Discount; d != nil {
			p = d.String()
		}
		out = append(out, p)
	}
	return out
}

func wantPercents(t *testing.T, rec billing.Record, want ...string) {
	t.Helper()
	if got := percents(rec); fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Errorf("discounts %q, want %q: %+v", got, want, rec.Intervals)
	}
}

// pricedPoolNow gives the suite's pool a price that is in force: hours without
// one are not split at a discount.
func pricedPoolNow(t *testing.T) {
	t.Helper()
	setPricing(t, testDeviceClass, v1alpha1.PriceWeight{From: metav1.NewTime(time.Now().Add(-time.Hour)), CostPerGBHour: "1"})
	waitForPool(t, testDeviceClass, "the price applied", func(p *v1alpha1.GPUPool) bool { return len(p.Status.AppliedPricing) == 1 })
	nextSecond()
}

// TestBillingDiscountDate: a discount with a date to come splits the open
// interval exactly there: nothing else happens then, so the record wakes by
// itself. One of a team that has moved away since the admission still wakes
// the reservations its namespaces have now, and a deleted GPUTeam ends it.
func TestBillingDiscountDate(t *testing.T) { forEachStore(t, billingDiscountDate) }

func billingDiscountDate(t *testing.T, store billing.Store) {
	pricedPoolNow(t)
	ns := newNamespace(t, true) // its team has its name
	other := "moved-" + randomSuffix(t)
	newGPUTeam(t, other, other, true)
	ga := reserve(t, createAssignment(t, ns, "discount", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	nextSecond()
	labelNamespace(t, ns, map[string]string{testTeamLabel: other, testLevelLabel: testLevel})
	waitForRecord(t, store, ga, "split at the move", intervals(2, true))

	from := time.Now().UTC().Truncate(time.Second).Add(5 * time.Second)
	setDiscounts(t, other, percentFrom("12.5", from))
	rec := waitForRecord(t, store, ga, "split at the date of the discount", intervals(3, true))
	wantPercents(t, rec, "", "", "12.5")
	if iv := rec.Intervals[2]; !iv.Start.Equal(from) || !iv.Weights.DiscountFrom.Equal(from) {
		t.Errorf("the discount counts from %s and %s, want its date %s", iv.Start, iv.Weights.DiscountFrom, from)
	}

	nextSecond()
	deleted := time.Now().UTC().Truncate(time.Second)
	if err := adminClient.Delete(testCtx(t), &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: other}}); err != nil {
		t.Fatal(err)
	}
	rec = waitForRecord(t, store, ga, "split at the end of the GPUTeam", intervals(4, true))
	wantPercents(t, rec, "", "", "12.5", "")
	if iv := rec.Intervals[3]; iv.Start.Before(deleted) {
		t.Errorf("the discount ended at %s, before the GPUTeam went at %s", iv.Start, deleted)
	}
	releaseAndWait(t, ga)
}

// TestBillingDiscountOfTwoGPUTeams: of two GPUTeams of one team, one with
// 20 % and one with nothing, nothing counts; once the second is gone the
// first counts again, from then and not from its own date.
func TestBillingDiscountOfTwoGPUTeams(t *testing.T) { forEachStore(t, billingDiscountOfTwo) }

func billingDiscountOfTwo(t *testing.T, store billing.Store) {
	pricedPoolNow(t)
	team := "Team_" + randomSuffix(t) // no valid object name: two GPUTeams can name it
	first, second := "a."+randomSuffix(t), "b."+randomSuffix(t)
	newGPUTeam(t, first, team, true)
	setDiscounts(t, first, percentFrom("20", time.Now().Add(-time.Hour)))
	ns := newNamespace(t, true)
	labelNamespace(t, ns, map[string]string{testTeamLabel: team, testLevelLabel: testLevel})
	waitForTeam(t, first, "the discount applied", func(gt *v1alpha1.GPUTeam) bool { return len(gt.Status.AppliedDiscounts) == 1 })
	ga := reserve(t, createAssignment(t, ns, "two-teams", time.Hour))
	rec := waitForRecord(t, store, ga, "one open interval", func(r billing.Record) bool { return len(r.Intervals) > 0 })
	n := len(rec.Intervals) // the first look can come before the namespace has the new label

	nextSecond()
	newGPUTeam(t, second, team, true)
	rec = waitForRecord(t, store, ga, "split when the second GPUTeam is seen", intervals(n+1, true))
	if got := percents(rec); got[n-1] != "20" || got[n] != "" {
		t.Errorf("with the second GPUTeam: %q", got)
	}
	nextSecond()
	before := time.Now().UTC().Truncate(time.Second)
	if err := adminClient.Delete(testCtx(t), &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: second}}); err != nil {
		t.Fatal(err)
	}
	rec = waitForRecord(t, store, ga, "split when the second GPUTeam is gone", intervals(n+2, true))
	if got := percents(rec); got[n] != "" || got[n+1] != "20" || rec.Intervals[n+1].Start.Before(before) {
		t.Errorf("without the second GPUTeam: %q from %s, want 20 from %s at the earliest", got, rec.Intervals[n+1].Start, before)
	}
	releaseAndWait(t, ga)
}

// TestAppliedDiscountsSurvivePublishes: the applied discounts stay through
// the publisher's other writes of the status, and an ignored edit is said.
func TestAppliedDiscountsSurvivePublishes(t *testing.T) {
	name := "kept-" + randomSuffix(t)
	newGPUTeam(t, name, name, true)
	past := percentFrom("10", time.Now().Add(-time.Hour))
	setDiscounts(t, name, past)
	gt := waitForTeam(t, name, "the discount applied", func(gt *v1alpha1.GPUTeam) bool { return len(gt.Status.AppliedDiscounts) == 1 })
	first := gt.Status.AppliedDiscounts[0].EffectiveFrom
	nextSecond()
	ns := newNamespace(t, true)
	labelNamespace(t, ns, map[string]string{testTeamLabel: name})
	past.Percent = "90"
	setDiscounts(t, name, past)
	gt = waitForTeam(t, name, "a namespace, and the edit refused", func(gt *v1alpha1.GPUTeam) bool {
		c := meta.FindStatusCondition(gt.Status.Conditions, v1alpha1.GPUTeamDiscountsApplied)
		return gt.Status.NamespaceCount == 1 && c != nil && c.Reason == v1alpha1.ReasonAppliedDiscountChanged
	})
	if a := gt.Status.AppliedDiscounts; len(a) != 1 || a[0].Percent != "10" || !a[0].EffectiveFrom.Equal(&first) {
		t.Errorf("applied %+v, want 10 %% since %s", a, first)
	}
}

// TestGPUTeamDiscounts: what a discount takes, and that every date the API
// server takes can be read: one that cannot would stop every read of the
// GPUTeams, and with it the access, the quotas and the bills of every team.
func TestGPUTeamDiscounts(t *testing.T) {
	ctx := testCtx(t)
	create := func(discounts ...map[string]any) error {
		name := "discount-" + randomSuffix(t)
		var list []any
		for _, d := range discounts {
			list = append(list, d)
		}
		gt := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"team": name, "enabled": true, "discounts": list}}}
		gt.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUTeam"))
		gt.SetName(name)
		err := adminClient.Create(ctx, gt)
		if err == nil {
			t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), gt) })
			if rerr := adminClient.Get(ctx, client.ObjectKey{Name: name}, &v1alpha1.GPUTeam{}); rerr != nil {
				t.Errorf("taken, and not readable: %v", rerr)
			}
		}
		return err
	}
	const day = "2030-12-23T00:00:00Z"
	for date, ok := range map[string]bool{
		day: true, "2030-12-23T01:02:03.5Z": true, "2030-12-23T01:02:03+05:30": true,
		"2030-12-23t00:00:00Z": false, "2030-12-23T00:00:00z": false, "2030-12-23 00:00:00Z": false, "2030-12-23T24:00:00Z": false,
		"2030-02-30T00:00:00Z": false, "2030-12-23T00:00:00": false, "2030-12-23": false,
	} {
		if err := create(map[string]any{"from": date, "percent": "10"}); (err == nil) != ok {
			t.Errorf("the date %q: %v, want taken %v", date, err, ok)
		}
	}
	for percent, ok := range map[string]bool{"0": true, "12.5": true, "100.00": true, "100.01": false, "101": false, "-5": false, "33.333": false,
		"10%": false, "": false, "1e1": false, "05": false} {
		if err := create(map[string]any{"from": day, "percent": percent}); (err == nil) != ok {
			t.Errorf("the percent %q: %v, want taken %v", percent, err, ok)
		}
	}
	wantRuleRefused(t, create(map[string]any{"from": day, "percent": "1"}, map[string]any{"from": "2030-12-23T01:00:00+01:00", "percent": "2"}),
		"two entries start in the same second")
	var many []map[string]any
	for i := range 13 {
		many = append(many, map[string]any{"from": fmt.Sprintf("2030-12-%02dT00:00:00Z", i+1), "percent": "1"})
	}
	if err := create(many[:12]...); err != nil {
		t.Errorf("12 discounts: %v", err)
	}
	if err := create(many...); err == nil {
		t.Error("13 discounts are taken")
	}
}

// TestGPUUsageRecordDiscount: the discount of an interval is a percent, and
// final once the interval is closed. A full record of the longest names, with
// every field of its rate, is taken.
func TestGPUUsageRecordDiscount(t *testing.T) {
	ctx := testCtx(t)
	r := newUsageRecord(fmt.Sprintf("discount-%d", time.Now().UnixNano()))
	createRecord(t, ctx, r)
	set := func(i int, percent string) error {
		return updateRecord(t, ctx, r.Name, func(r *v1alpha1.GPUUsageRecord) {
			r.Spec.Intervals[i].DiscountPercent, r.Spec.Intervals[i].DiscountFrom = percent, recordAt(0)
		})
	}
	wantRuleRefused(t, set(0, "10"), "a closed interval is final")
	wantRuleRefused(t, set(1, "101"), "should match")
	if err := set(1, "12.5"); err != nil {
		t.Errorf("the open interval: %v", err)
	}
	full := newUsageRecord(fmt.Sprintf("full-rate-%d", time.Now().UnixNano()))
	full.Spec.Intervals = manyIntervals(v1alpha1.MaxUsageIntervals)
	for i := range full.Spec.Intervals {
		iv := &full.Spec.Intervals[i]
		iv.CostPerGBHour, iv.CostPerCardHour, iv.PriceFrom = "999999999.999999", "999999999.999999", recordAt(0)
		iv.Currency, iv.LevelFactor, iv.DiscountPercent, iv.DiscountFrom = "EUR", "999.999999", "99.99", recordAt(0)
	}
	createRecord(t, ctx, full)
	if err := updateRecord(t, ctx, full.Name, func(r *v1alpha1.GPUUsageRecord) { r.Spec.Intervals[v1alpha1.MaxUsageIntervals-1].Team = "blue" }); err != nil {
		t.Errorf("an update of a full record: %v", err)
	}
}

// TestPolicyGPUTeamStatus: the applied discounts are money, so only the
// controller and cluster administrators write the status of a GPUTeam,
// whatever a role grants; the metadata rule of the portal's account judges
// the other writes only.
func TestPolicyGPUTeamStatus(t *testing.T) {
	ctx := testCtx(t)
	name := "status-" + randomSuffix(t)
	newGPUTeam(t, name, name, true)
	const writer = "team-status-writer"
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "envtest-" + writer},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gputeams", "gputeams/status"}, Verbs: []string{"get", "patch", "update"}}}}
	portalAccount := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "opengpuaas", Name: "opengpuaas-portal"}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "envtest-" + writer},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects: []rbacv1.Subject{userSubject(writer), portalAccount}}
	for _, obj := range []client.Object{role, binding} {
		if err := adminClient.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), obj) })
	}
	waitForAccess(t, writer, "", "patch", v1alpha1.GroupVersion.Group, "gputeams")
	patch := func(c client.Client) error {
		body := mustJSON(map[string]any{"status": map[string]any{"appliedDiscounts": []map[string]string{
			{"from": "2026-01-01T00:00:00Z", "percent": "100", "effectiveFrom": "2026-01-01T00:00:00Z"}}}})
		return c.Status().Patch(ctx, &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: name}}, client.RawPatch(types.MergePatchType, body), client.DryRunAll)
	}
	wantDeniedWith(t, "a role holder writes the status", patch(clientAs(t, rest.ImpersonationConfig{UserName: writer, Groups: []string{"system:authenticated"}})), gputeamStatusDenial)
	wantDeniedWith(t, "the portal writes the status", patch(clientAs(t, portalIdentity)), gputeamStatusDenial)
	wantAllowed(t, "the controller writes the status", patch(clientAs(t, controllerIdentity)))
	wantAllowed(t, "a cluster administrator writes the status", patch(adminClient))
	// A status update can change the resource version even for a dry run.
	portal := clientAs(t, portalIdentity)
	discount := percentFrom("5", time.Now().Add(24*time.Hour))
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var gt v1alpha1.GPUTeam
		if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &gt); err != nil {
			return err
		}
		gt.Spec.Discounts = []v1alpha1.TeamDiscount{discount}
		return portal.Update(ctx, &gt, client.DryRunAll)
	})
	wantAllowed(t, "the portal sets a discount", err)
}
