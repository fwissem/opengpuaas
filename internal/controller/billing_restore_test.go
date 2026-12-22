package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// Envtest tests of docs/admin/backup-and-restore.md: the billing records
// saved with `oc get -o yaml` and created again with `oc create
// --validate=strict` give the same bills. They send the requests oc sends,
// on the raw objects: a field added to the record later is saved and
// restored with the others, and TestBillingRestoreFullLoss fails until one
// of its records has it.

// restoredRecords are the saved records of a test, by name, as JSON.
type restoredRecords map[string][]byte

// saveRecords reads the records of uids as `oc get -o yaml` does.
func saveRecords(t *testing.T, uids ...types.UID) restoredRecords {
	t.Helper()
	saved := restoredRecords{}
	for _, uid := range uids {
		raw, err := json.Marshal(readRecord(t, string(uid)))
		if err != nil {
			t.Fatal(err)
		}
		saved[string(uid)] = raw
	}
	return saved
}

func readRecord(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUUsageRecord"))
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Namespace: "opengpuaas", Name: name}, u); err != nil {
		t.Fatalf("read record %s: %v", name, err)
	}
	return u
}

// object is the saved record name as `oc create` sends it: the file as it
// is, without the resourceVersion.
func (s restoredRecords) object(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON(s[name]); err != nil {
		t.Fatal(err)
	}
	u.SetResourceVersion("")
	return u
}

// create creates the saved record name with c as `oc create
// --validate=strict` does.
func (s restoredRecords) create(t *testing.T, c client.Client, name string) error {
	t.Helper()
	return client.WithFieldValidation(c, metav1.FieldValidationStrict).Create(testCtx(t), s.object(t, name))
}

// restore creates every saved record as a cluster administrator.
func (s restoredRecords) restore(t *testing.T) {
	t.Helper()
	for name := range s {
		if err := s.create(t, adminClient, name); err != nil {
			t.Fatalf("restore record %s: %v", name, err)
		}
	}
}

// lose deletes every saved record from the cluster.
func (s restoredRecords) lose(t *testing.T) {
	t.Helper()
	for name := range s {
		if err := adminClient.Delete(testCtx(t), readRecord(t, name)); err != nil {
			t.Fatalf("delete record %s: %v", name, err)
		}
	}
}

// reports are what month m bills for the records of uids at now: the CSV
// export, and GB-hours, card-hours and cost per team.
func reports(t *testing.T, store billing.Store, m billing.Month, now time.Time, uids ...types.UID) (csv string, totals map[string]string) {
	t.Helper()
	all, err := store.List(testCtx(t), billing.Query{Month: &m})
	if err != nil {
		t.Fatal(err)
	}
	mine := slices.DeleteFunc(all, func(r billing.Record) bool { return !slices.Contains(uids, r.UID) })
	var b bytes.Buffer
	if err := (billing.Export{Month: m, WithOrganisation: true}).WriteCSV(&b, billing.Rows(mine, m, now)); err != nil {
		t.Fatal(err)
	}
	totals = map[string]string{}
	for _, l := range billing.Figures(mine, m, now, func(k billing.Key) billing.Key { return billing.Key{Team: k.Team} }) {
		totals[l.Team] = fmt.Sprintf("%s GB-hours, %s card-hours, %s units", billing.Decimal(l.GBHours()), billing.Decimal(l.CardHours()), billing.Decimal(l.Cost))
	}
	return b.String(), totals
}

// billedInterval is an interval with every attribute set.
func billedInterval(team string, start, end time.Time, why v1alpha1.UsageCloseReason) billing.Interval {
	gb, _ := billing.ParseWeight("0.123456")
	card, _ := billing.ParseWeight("2.5")
	atStart, atEnd := int64(10), int64(99)
	iv := billing.Interval{
		Attrs: billing.Attrs{Team: team, Organisation: "org", Level: testLevel, Kind: v1alpha1.KindTimed,
			Weights: billing.Weights{PerGBHour: &gb, PerCardHour: &card, From: start.Add(-time.Hour)}},
		Start: start, End: end, CloseReason: why, GPUSecondsAtStart: &atStart,
	}
	if !end.IsZero() {
		iv.GPUSecondsAtEnd = &atEnd
	}
	return iv
}

// billedRecord stores the record of a reservation that no longer exists, and
// deletes it at the end of the test.
func billedRecord(t *testing.T, store billing.Store, name string, cards int32, end v1alpha1.UsageEndReason, ivs ...billing.Interval) types.UID {
	t.Helper()
	uid := types.UID(name + "-" + randomSuffix(t))
	r := billing.Record{UID: uid, Namespace: "gone", Name: name, Pool: testDeviceClass, Model: testModelA, Node: "node-a",
		Memory: 20 << 30, Cards: cards, QuotaTeam: "red", EndReason: end, Intervals: ivs}
	if _, err := store.Put(testCtx(t), r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = adminClient.Delete(testCtx(t), &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: string(uid)}})
	})
	return uid
}

// fieldPaths adds the JSON paths of the fields of typ, a list's items under
// the list's own path.
func fieldPaths(typ reflect.Type, path string, into map[string]bool) {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct || typ == reflect.TypeFor[metav1.Time]() || typ == reflect.TypeFor[resource.Quantity]() {
		into[path] = true
		return
	}
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		fieldPaths(f.Type, path+"."+name, into)
	}
}

// valuePaths adds the paths that v, decoded JSON, has a value for.
func valuePaths(v any, path string, into map[string]bool) {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			valuePaths(e, path+"."+k, into)
		}
	case []any:
		for _, e := range v {
			valuePaths(e, path, into)
		}
	default:
		into[path] = true
	}
}

// TestBillingRestoreFullLoss: every record is lost and created again from
// the backup. Each comes back equal, field by field; the export of a past
// month is the same file and this month's totals are the same; the records
// still there are refused, not changed.
func TestBillingRestoreFullLoss(t *testing.T) {
	store := crStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	cur := billing.MonthOf(now)
	prev, p := cur.Prev(), cur.Prev().Start()
	moved := p.Add(3*time.Hour + 7*time.Second)
	uids := []types.UID{
		billedRecord(t, store, "sliced", 0, v1alpha1.UsageEndDeleted,
			billedInterval("red", p.Add(time.Hour), moved, v1alpha1.UsageCloseTeamChanged),
			billedInterval("blue", moved, p.Add(31*time.Hour), v1alpha1.UsageCloseReleased)),
		// Held over the change of month: in both reports.
		billedRecord(t, store, "cards", 2, v1alpha1.UsageEndExpired,
			billedInterval("red", p.Add(20*24*time.Hour), now, v1alpha1.UsageCloseReleased)),
	}
	saved := saveRecords(t, uids...)

	want, have := map[string]bool{}, map[string]bool{}
	fieldPaths(reflect.TypeFor[v1alpha1.GPUUsageRecordSpec](), "spec", want)
	for name := range saved {
		valuePaths(saved.object(t, name).Object["spec"], "spec", have)
	}
	for _, path := range slices.Sorted(maps.Keys(want)) {
		if !have[path] {
			t.Errorf("no record of this test has a value for %s: nothing proves that a restore keeps it", path)
		}
	}

	pastCSV, pastTotals := reports(t, store, prev, now, uids...)
	_, curTotals := reports(t, store, cur, now, uids...)
	if len(pastTotals) != 2 || len(curTotals) != 1 {
		t.Fatalf("before the loss: %v last month, %v this month; want two teams and one", pastTotals, curTotals)
	}
	saved.lose(t)
	if _, lost := reports(t, store, prev, now, uids...); len(lost) != 0 {
		t.Fatalf("after the loss: %v", lost)
	}
	saved.restore(t)

	for name := range saved {
		got, was := readRecord(t, name), saved.object(t, name)
		if !reflect.DeepEqual(got.Object["spec"], was.Object["spec"]) || !reflect.DeepEqual(got.GetLabels(), was.GetLabels()) {
			t.Errorf("record %s restored as\n%v %v\nwant\n%v %v", name, got.GetLabels(), got.Object["spec"], was.GetLabels(), was.Object["spec"])
		}
	}
	if csv, totals := reports(t, store, prev, now, uids...); csv != pastCSV || !maps.Equal(totals, pastTotals) {
		t.Errorf("last month after the restore: %v\n%s\nwant %v\n%s", totals, csv, pastTotals, pastCSV)
	}
	if _, totals := reports(t, store, cur, now, uids...); !maps.Equal(totals, curTotals) {
		t.Errorf("this month after the restore: %v, want %v", totals, curTotals)
	}
	for name := range saved {
		version := readRecord(t, name).GetResourceVersion()
		if err := saved.create(t, adminClient, name); !apierrors.IsAlreadyExists(err) {
			t.Errorf("a second restore of %s: %v, want AlreadyExists", name, err)
		}
		if v := readRecord(t, name).GetResourceVersion(); v != version {
			t.Errorf("a second restore changed %s", name)
		}
	}
}

// TestBillingRestoreOpenRecord: a record that was open at the backup and
// whose reservation is gone. Closed by hand with the guide's patch it bills
// up to the backup and is final; left open, it is billed until the
// controller finds it.
func TestBillingRestoreOpenRecord(t *testing.T) {
	store := crStore(t)
	backup := time.Now().UTC().Truncate(time.Second)
	start := backup.Add(-9 * time.Hour)
	open := func(name string) types.UID {
		return billedRecord(t, store, name, 0, "", billedInterval("red", start, backup.Add(-5*time.Hour), v1alpha1.UsageClosePriceChanged),
			billedInterval("red", backup.Add(-5*time.Hour), time.Time{}, ""))
	}
	closed, left := open("closed"), open("left")
	// Not ended, but nothing held since its card was lost.
	idle := billedRecord(t, store, "idle", 0, "", billedInterval("red", start, start.Add(time.Hour), v1alpha1.UsageCloseAllocationLost))
	saved := saveRecords(t, closed, left, idle)
	saved.lose(t)
	saved.restore(t)

	end, reason := `{"op":"add","path":"/spec/intervals/1/end","value":"`+backup.Format(time.RFC3339)+`"},`+
		`{"op":"add","path":"/spec/intervals/1/closeReason","value":"Orphaned"},`, `{"op":"add","path":"/spec/endReason","value":"Orphaned"}`
	month := func(at time.Time) string {
		return `,{"op":"replace","path":"/metadata/labels/billing.opengpuaas.io~1end-month","value":"` + at.Format("2006-01") + `"}`
	}
	for uid, patch := range map[types.UID]string{closed: end + reason + month(backup), idle: reason + month(start.Add(time.Hour))} {
		if err := adminClient.Patch(testCtx(t), readRecord(t, string(uid)), client.RawPatch(types.JSONPatchType, []byte("["+patch+"]"))); err != nil {
			t.Fatalf("close record %s: %v", uid, err)
		}
	}
	found := backup.Add(30 * time.Minute)
	(&billingKeeper{r: testReconciler, now: func() time.Time { return found }}).run(testCtx(t))

	for uid, want := range map[types.UID]time.Time{closed: backup, left: found, idle: start.Add(time.Hour)} {
		r, ok, err := store.Get(testCtx(t), uid)
		if err != nil || !ok {
			t.Fatalf("record %s: found %v, err %v", uid, ok, err)
		}
		last := r.Intervals[len(r.Intervals)-1]
		if r.EndReason != v1alpha1.UsageEndOrphaned || !last.End.Equal(want) {
			t.Errorf("record %s: ended %q at %s, want Orphaned at %s", uid, r.EndReason, last.End, want)
		}
		if got := readRecord(t, string(uid)).GetLabels()[billing.LabelEndMonth]; got != want.Format("2006-01") {
			t.Errorf("record %s: end month %q, want %q", uid, got, want.Format("2006-01"))
		}
		m := billing.MonthOf(want)
		if _, totals := reports(t, store, m, found, uid); len(totals) != 1 {
			t.Errorf("record %s is not in the report of %s", uid, m)
		}
	}
	again := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"endReason":"Deleted"}}`))
	if err := adminClient.Patch(testCtx(t), readRecord(t, string(closed)), again); err == nil || !strings.Contains(err.Error(), "an ended record is final") {
		t.Errorf("a second correction of a closed record: %v, want refused", err)
	}
}

// TestBillingRestoreLiveRecord: the records are lost while a reservation
// holds its GPU. The controller writes a new record, without what came
// before; the saved one, put in its place, is the one the controller goes
// on with and closes at the release.
func TestBillingRestoreLiveRecord(t *testing.T) {
	store := crStore(t)
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "live", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	nextSecond()
	labelNamespace(t, ns, map[string]string{testTeamLabel: "moved-" + randomSuffix(t), testLevelLabel: testLevel})
	before := waitForRecord(t, store, ga, "two intervals, the second open", intervals(2, true))
	saved := saveRecords(t, ga.UID)
	saved.lose(t)
	// The controller starts after the loss, as on a new cluster or after a
	// disaster, and reconciles the reservation.
	restartManager(t)
	store = crStore(t)
	if err := k8sClient.Patch(testCtx(t), ga.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"duration":"2h"}}`))); err != nil {
		t.Fatalf("extend: %v", err)
	}
	waitForRecord(t, store, ga, "a new record without the past", intervals(1, true))

	if err := saved.create(t, adminClient, string(ga.UID)); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("restore over the controller's record: %v, want AlreadyExists", err)
	}
	for deadline := time.Now().Add(waitTimeout); ; {
		saved.lose(t)
		err := saved.create(t, adminClient, string(ga.UID))
		if err == nil {
			break
		}
		// The controller can write its record again in between.
		if !apierrors.IsAlreadyExists(err) || time.Now().After(deadline) {
			t.Fatalf("put the saved record in place of the controller's: %v", err)
		}
	}
	if err := k8sClient.Delete(testCtx(t), ga); err != nil {
		t.Fatal(err)
	}
	waitForAssignmentGone(t, ga)
	after, _, err := store.Get(testCtx(t), ga.UID)
	if err != nil || len(after.Intervals) != 2 || !after.Ended() {
		t.Fatalf("record after the release: %+v (err %v), want its two intervals, ended", after, err)
	}
	if !reflect.DeepEqual(after.Intervals[0], before.Intervals[0]) || !after.Intervals[1].Start.Equal(before.Intervals[1].Start) ||
		after.Intervals[1].Team != before.Intervals[1].Team {
		t.Errorf("intervals after the release %+v, want those of the backup, the second closed: %+v", after.Intervals, before.Intervals)
	}
}

// TestBillingRestoreRetention: a restored record keeps its age. One older
// than the retention is deleted at the controller's next run, so the
// retention is set before the restore.
func TestBillingRestoreRetention(t *testing.T) {
	store := crStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	ended := func(name string, months int) types.UID {
		at := billing.MonthOf(now).Start().AddDate(0, -months, 0)
		return billedRecord(t, store, name, 0, v1alpha1.UsageEndDeleted, billedInterval("red", at, at.Add(time.Hour), v1alpha1.UsageCloseReleased))
	}
	months := testReconciler.teamPublisher.Settings().RetentionMonths
	kept, old := ended("kept", months), ended("old", months+1)
	saved := saveRecords(t, kept, old)
	saved.lose(t)
	saved.restore(t)
	(&billingKeeper{r: testReconciler, now: func() time.Time { return now }}).run(testCtx(t))
	for uid, want := range map[types.UID]bool{kept: true, old: false} {
		if _, found, err := store.Get(testCtx(t), uid); err != nil || found != want {
			t.Errorf("record %s with a retention of %d months: found %v (err %v), want %v", uid, months, found, err, want)
		}
	}
}

// TestBillingRestoreRefusals: only a cluster administrator restores, and a
// file with a field this version does not know is refused, not stored
// without it.
func TestBillingRestoreRefusals(t *testing.T) {
	ctx := testCtx(t)
	store := crStore(t)
	at := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	uid := billedRecord(t, store, "refused", 0, v1alpha1.UsageEndDeleted, billedInterval("red", at, at.Add(time.Hour), v1alpha1.UsageCloseReleased))
	name := string(uid)
	saved := saveRecords(t, uid)
	saved.lose(t)

	// Every right on the records, as OLM's -edit role or a widened role
	// gives: the policy alone keeps them out.
	if err := adminClient.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: usageRecordsEditRole},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpuusagerecords"}, Verbs: []string{"*"}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = adminClient.Delete(testCtx(t), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: usageRecordsEditRole}})
	})
	for who, subject := range map[string]rbacv1.Subject{"rita": userSubject("rita"), portalSA: portalSubject} {
		bindClusterRole(t, "opengpuaas", usageRecordsEditRole, subject)
		waitForAccess(t, who, "opengpuaas", "create", v1alpha1.GroupVersion.Group, "gpuusagerecords")
		c := clientAs(t, rest.ImpersonationConfig{UserName: who, Groups: []string{"system:authenticated"}})
		wantDeniedWith(t, who+" restores a record", saved.create(t, c, name), usageRecordWriterDenial)
	}
	admin := opengpuaasAdmin(t, "opengpuaas")
	if err := saved.create(t, admin, name); !apierrors.IsForbidden(err) {
		t.Errorf("a portal administrator restores a record: %v, want forbidden", err)
	}

	for _, path := range [][]string{{"spec", "futureMoney"}, {"spec", "reservation", "futureMoney"}} {
		newer := saved.object(t, name)
		if err := unstructured.SetNestedField(newer.Object, "x", path...); err != nil {
			t.Fatal(err)
		}
		raw, err := newer.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		if err := (restoredRecords{name: raw}).create(t, adminClient, name); err == nil || !strings.Contains(err.Error(), "futureMoney") {
			t.Errorf("a record with the unknown field %v: %v, want refused with its name", path, err)
		}
	}
	saved.restore(t) // the refusals left nothing in its way
}
