package controller

import (
	"bytes"
	"context"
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
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// Envtest tests of docs/admin/backup-and-restore.md: the billing records
// saved with oc and created again give the same bills, and a record that is
// in the cluster is never changed. They send the requests of the page, on
// the raw objects: a field added to the record later is saved and restored
// with the others, and TestBillingRestoreFullLoss fails until one of its
// records has it.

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

// typed is the saved record name as the product reads it.
func (s restoredRecords) typed(t *testing.T, name string) v1alpha1.GPUUsageRecord {
	t.Helper()
	var r v1alpha1.GPUUsageRecord
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(s.object(t, name).Object, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// What the page's restore-open.sh does with a record that had not ended.
const (
	restoreKept   = "kept"
	restoreByHand = "by hand"
	restoreClosed = "closed"
	restoreAdded  = "added"
)

// restoreOpen restores the saved record name, which had not ended at the
// backup, by the rules of restore-open.sh, written again in Go: the script
// itself needs oc and does not run here. After a change of the page's
// commands, run them once by hand. The rules: a record in the cluster is left
// alone; without its reservation the record is created already closed at
// the backup; one whose reservation got its GPU after it is not created.
func (s restoredRecords) restoreOpen(t *testing.T, name string, backup time.Time) string {
	t.Helper()
	ctx := testCtx(t)
	was := s.typed(t, name)
	var now v1alpha1.GPUUsageRecord
	err := adminClient.Get(ctx, client.ObjectKey{Namespace: "opengpuaas", Name: name}, &now)
	if err == nil {
		if now.Spec.Memory.Cmp(was.Spec.Memory) != 0 || now.Spec.Cards != was.Spec.Cards {
			return restoreByHand
		}
		for _, o := range was.Spec.Overruns {
			if !slices.ContainsFunc(now.Spec.Overruns, func(n v1alpha1.UsageOverrun) bool { return n.Start.Equal(&o.Start) }) {
				return restoreByHand
			}
		}
		for _, iv := range was.Spec.Intervals {
			if !slices.ContainsFunc(now.Spec.Intervals, func(n v1alpha1.UsageInterval) bool {
				return n.Start.Equal(&iv.Start) && n.Team == iv.Team && n.Organisation == iv.Organisation && n.Level == iv.Level &&
					n.Kind == iv.Kind && n.CostPerGBHour == iv.CostPerGBHour && n.CostPerCardHour == iv.CostPerCardHour &&
					n.Currency == iv.Currency && n.LevelFactor == iv.LevelFactor && n.DiscountPercent == iv.DiscountPercent && n.PausedCards == iv.PausedCards && (n.Undated || !iv.Undated) &&
					(iv.End == nil || n.End.Equal(iv.End) && n.ClaimCreated.Equal(iv.ClaimCreated) && n.Undated == iv.Undated && n.WrongEnd == iv.WrongEnd)
			}) {
				return restoreByHand
			}
		}
		return restoreKept
	}
	if !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	last := was.Spec.Intervals[len(was.Spec.Intervals)-1]
	var ga v1alpha1.GPUReservation
	err = adminClient.Get(ctx, client.ObjectKey{Namespace: was.Spec.Reservation.Namespace, Name: was.Spec.Reservation.Name}, &ga)
	if client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	obj, done := s.object(t, name), restoreAdded
	if err != nil || string(ga.UID) != name {
		done = restoreClosed
		end := backup
		if last.End != nil {
			end = last.End.Time
		} else {
			if end.Before(last.Start.Time) {
				end = last.Start.Time
			}
			ivs, _, _ := unstructured.NestedSlice(obj.Object, "spec", "intervals")
			iv, ok := ivs[len(ivs)-1].(map[string]any)
			if !ok {
				t.Fatalf("intervals of record %s: %v", name, ivs)
			}
			iv["end"], iv["closeReason"] = end.UTC().Format(time.RFC3339), string(v1alpha1.UsageCloseOrphaned)
			if err := unstructured.SetNestedSlice(obj.Object, ivs, "spec", "intervals"); err != nil {
				t.Fatal(err)
			}
		}
		if err := unstructured.SetNestedField(obj.Object, string(v1alpha1.UsageEndOrphaned), "spec", "endReason"); err != nil {
			t.Fatal(err)
		}
		latest := end // with a wrong clock an earlier part can end later
		for _, iv := range was.Spec.Intervals {
			if iv.End != nil && iv.End.After(latest) {
				latest = iv.End.Time
			}
		}
		labels := obj.GetLabels()
		labels[billing.LabelEndMonth] = billing.MonthOf(latest).String()
		obj.SetLabels(labels)
	} else if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); last.End == nil &&
		(c == nil || c.Status != metav1.ConditionTrue || c.LastTransitionTime.After(backup)) {
		return restoreByHand
	}
	if err := client.WithFieldValidation(adminClient, metav1.FieldValidationStrict).Create(ctx, obj); err != nil {
		t.Fatalf("restore record %s: %v", name, err)
	}
	return done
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
		totals[l.Team] = fmt.Sprintf("%s GB-hours, %s card-hours, %s units, %s GB-hours not charged", billing.Decimal(l.GBHours()), billing.Decimal(l.CardHours()),
			billing.Decimal(l.Cost), billing.Decimal(l.NotChargedGBHours()))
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
	keepRecord(t, store, billing.Record{UID: uid, Namespace: "gone", Name: name, Pool: testDeviceClass, Model: testModelA, Node: "node-a",
		Memory: 20 << 30, Cards: cards, QuotaTeam: "red", EndReason: end, Intervals: ivs})
	return uid
}

// keepRecord stores r and deletes it at the end of the test.
func keepRecord(t *testing.T, store billing.Store, r billing.Record) billing.Record {
	t.Helper()
	r, err := store.Put(testCtx(t), r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = adminClient.Delete(testCtx(t), &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: string(r.UID)}})
	})
	return r
}

// markedRecord stores a record with every finding of the clock guard
// (decision 103) from start on: a part charged; after a gap of 90 seconds,
// whose hours are nobody's, the next part of the same hold, with a price in a
// currency, a factor and a discount; an undated hold;
// and one with a wrong end, whose finding is kept. As the controller does,
// it writes the record open, then ended: the time of that second write is
// what a restore loses.
func markedRecord(t *testing.T, store billing.Store, start time.Time) billing.Record {
	t.Helper()
	const h = time.Hour
	gap := start.Add(2*h + 90*time.Second)
	charged := billedInterval("red", start, start.Add(2*h), v1alpha1.UsageCloseTeamChanged)
	next := billedInterval("blue", gap, start.Add(5*h), v1alpha1.UsageCloseAllocationLost)
	next.Weights.Currency = "EUR"
	factor, _ := billing.ParseFactor("1.5")
	next.Weights.Factor = &factor
	percent, _ := billing.ParsePercent("12.5")
	next.Weights.Discount, next.Weights.DiscountFrom = &percent, start
	undated := billedInterval("blue", start.Add(6*h), start.Add(8*h), v1alpha1.UsageCloseAllocationLost)
	undated.Undated = true
	wrong := billedInterval("blue", start.Add(9*h), start.Add(9*h), v1alpha1.UsageCloseReleased)
	wrong.WrongEnd = true
	r := billing.Record{UID: types.UID("marked-" + randomSuffix(t)), Namespace: "gone", Name: "marked", Pool: testDeviceClass, Model: testModelA, Node: "node-a",
		Memory: 20 << 30, QuotaTeam: "red", Created: start.Add(-time.Minute), Overruns: []billing.Overrun{{Start: wrong.Start, PossibleEnd: start.Add(10 * h)}}}
	for _, iv := range []billing.Interval{charged, next, undated, wrong} {
		iv.ClaimCreated = iv.Start.Add(-10 * time.Second)
		r.Intervals = append(r.Intervals, iv)
	}
	r = keepRecord(t, store, r)
	r.EndReason = v1alpha1.UsageEndDeleted
	r, err := store.Put(testCtx(t), r)
	if err != nil {
		t.Fatal(err)
	}
	return r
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
// month is the same file, but for the flag not_checked, and the totals are
// the same: what the record says is not charged stays so, a gap in a hold
// stays a gap; the records
// still there are refused, not changed.
func TestBillingRestoreFullLoss(t *testing.T) {
	store := crStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	cur := billing.MonthOf(now)
	prev, p := cur.Prev(), cur.Prev().Start()
	moved := p.Add(3*time.Hour + 7*time.Second)
	// One of the two cards was not billed: without it the restored bill is double.
	oneOfTwo := billedInterval("red", p.Add(20*24*time.Hour), now, v1alpha1.UsageCloseReleased)
	oneOfTwo.PausedCards = 1
	uids := []types.UID{
		billedRecord(t, store, "sliced", 0, v1alpha1.UsageEndDeleted,
			billedInterval("red", p.Add(time.Hour), moved, v1alpha1.UsageCloseTeamChanged),
			billedInterval("blue", moved, p.Add(31*time.Hour), v1alpha1.UsageCloseReleased)),
		// Held over the change of month: in both reports.
		billedRecord(t, store, "cards", 2, v1alpha1.UsageEndExpired, oneOfTwo),
	}
	marked := markedRecord(t, store, p.Add(40*time.Hour))
	uids = append(uids, marked.UID)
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
	got, _, err := store.Get(testCtx(t), marked.UID)
	if err != nil || !reflect.DeepEqual(got.Intervals, marked.Intervals) || !reflect.DeepEqual(got.Overruns, marked.Overruns) || !got.Created.Equal(marked.Created) {
		t.Errorf("the marked record restored as %+v (err %v), want %+v", got, err, marked)
	}
	// Checked before, not any more: the restore loses the time of the last
	// write. The five charged parts say so, the two not charged keep their
	// flags.
	csv, totals := reports(t, store, prev, now, uids...)
	if a, b := strings.Count(csv, ",not_checked,"), strings.Count(pastCSV, ",not_checked,"); a != 5 || b != 0 {
		t.Errorf("%d rows not checked after the restore and %d before, want 5 and 0", a, b)
	}
	unflagged := func(s string) string { return strings.ReplaceAll(s, ",not_checked,", ",,") }
	if unflagged(csv) != unflagged(pastCSV) || !maps.Equal(totals, pastTotals) {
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
// whose reservation is gone is created already closed at the backup, so the
// controller never bills it further, whenever it looks. One created open
// would be billed until the controller finds it.
func TestBillingRestoreOpenRecord(t *testing.T) {
	store := crStore(t)
	backup := time.Now().UTC().Truncate(time.Second)
	start := backup.Add(-9 * time.Hour)
	closed := billedRecord(t, store, "closed", 0, "", billedInterval("red", start, backup.Add(-5*time.Hour), v1alpha1.UsageClosePriceChanged),
		billedInterval("red", backup.Add(-5*time.Hour), time.Time{}, ""))
	// Not ended, but nothing held since its card was lost.
	idle := billedRecord(t, store, "idle", 0, "", billedInterval("red", start, start.Add(time.Hour), v1alpha1.UsageCloseAllocationLost))
	// Opened between the time of the backup and its list.
	late := billedRecord(t, store, "late", 0, "", billedInterval("red", backup.Add(time.Second), time.Time{}, ""))
	open := billedRecord(t, store, "left-open", 0, "", billedInterval("red", start, time.Time{}, ""))
	saved := saveRecords(t, closed, idle, late, open)
	saved.lose(t)
	for _, uid := range []types.UID{closed, idle, late} {
		if got := saved.restoreOpen(t, string(uid), backup); got != restoreClosed {
			t.Errorf("record %s: %s, want %s", uid, got, restoreClosed)
		}
	}
	if err := saved.create(t, adminClient, string(open)); err != nil {
		t.Fatal(err)
	}
	found := backup.Add(30 * time.Minute)
	(&billingKeeper{r: testReconciler, now: func() time.Time { return found }}).run(testCtx(t))

	for uid, want := range map[types.UID]time.Time{closed: backup, idle: start.Add(time.Hour), late: backup.Add(time.Second), open: found} {
		r, ok, err := store.Get(testCtx(t), uid)
		if err != nil || !ok {
			t.Fatalf("record %s: found %v, err %v", uid, ok, err)
		}
		last := r.Intervals[len(r.Intervals)-1]
		if r.EndReason != v1alpha1.UsageEndOrphaned || !last.End.Equal(want) {
			t.Errorf("record %s: ended %q at %s, want Orphaned at %s", uid, r.EndReason, last.End, want)
		}
		if got := readRecord(t, string(uid)).GetLabels()[billing.LabelEndMonth]; got != billing.MonthOf(want).String() {
			t.Errorf("record %s: end month %q, want %s", uid, got, billing.MonthOf(want))
		}
	}
}

// TestBillingRestoreWrongEnd: a record closed at a wrong time bills hours
// nobody held and cannot be corrected, by a second restore neither: why the
// page refuses a time later than now.
func TestBillingRestoreWrongEnd(t *testing.T) {
	store := crStore(t)
	backup := time.Now().UTC().Truncate(time.Second)
	uid := billedRecord(t, store, "wrong", 0, "", billedInterval("red", backup.Add(-5*time.Hour), time.Time{}, ""))
	saved := saveRecords(t, uid)
	end := func() time.Time {
		r, found, err := store.Get(testCtx(t), uid)
		if err != nil || !found {
			t.Fatalf("found %v, err %v", found, err)
		}
		return r.Intervals[0].End
	}
	saved.lose(t)
	wrong := backup.Add(48 * time.Hour)
	if got := saved.restoreOpen(t, string(uid), wrong); got != restoreClosed || !end().Equal(wrong) {
		t.Fatalf("closed at a time to come: %s, end %s: the API server is not expected to refuse it", got, end())
	}
	if got := saved.restoreOpen(t, string(uid), backup); got != restoreKept || !end().Equal(wrong) {
		t.Errorf("a second restore: %s, end %s, want the record kept", got, end())
	}
	right := client.RawPatch(types.JSONPatchType, []byte(`[{"op":"replace","path":"/spec/intervals/0/end","value":"`+backup.Format(time.RFC3339)+`"}]`))
	if err := adminClient.Patch(testCtx(t), readRecord(t, string(uid)), right); err == nil || !strings.Contains(err.Error(), "final") {
		t.Errorf("a correction of the closed record: %v, want refused as final", err)
	}
}

// TestBillingRestorePartialLoss: some records are lost, others are in the
// cluster, one of them with hours the backup does not have. The restore
// adds the lost ones and changes no other, also when it is repeated; one
// closed at the backup keeps its earlier parts, the gap between them and its
// marks; the
// controller goes on with the record of a reservation that still exists.
func TestBillingRestorePartialLoss(t *testing.T) {
	store := crStore(t)
	hold := func(name string) (*v1alpha1.GPUReservation, string) {
		ns := newNamespace(t, true)
		ga := reserve(t, createAssignment(t, ns, name, time.Hour))
		waitForRecord(t, store, ga, "one open interval", intervals(1, true))
		return ga, ns
	}
	lostLive, _ := hold("lost")
	newer, newerNS := hold("newer")
	nextSecond()
	backup := time.Now().UTC().Truncate(time.Second)
	// An open hold in parts, undated, with a gap. The first part ends last, by
	// a clock that was ahead: the finding is kept.
	first := billedInterval("red", backup.Add(-3*time.Hour), backup.AddDate(0, 1, 0), v1alpha1.UsageClosePriceChanged)
	second := billedInterval("red", backup.Add(-time.Hour), time.Time{}, "")
	first.Undated, second.Undated = true, true
	parts := keepRecord(t, store, billing.Record{UID: types.UID("lost-open-" + randomSuffix(t)), Namespace: "gone", Name: "lost-open", Pool: testDeviceClass, Model: testModelA,
		Memory: 20 << 30, QuotaTeam: "red", Intervals: []billing.Interval{first, second}, Overruns: []billing.Overrun{{Start: first.Start, PossibleEnd: backup.Add(-2 * time.Hour)}}})
	lostOpen := parts.UID
	lostEnded := billedRecord(t, store, "lost-ended", 0, v1alpha1.UsageEndDeleted,
		billedInterval("red", backup.Add(-3*time.Hour), backup.Add(-2*time.Hour), v1alpha1.UsageCloseReleased))
	lost := saveRecords(t, lostLive.UID, lostOpen, lostEnded)
	survivor := saveRecords(t, newer.UID)

	// After the backup: one reservation moves to another team, and an open
	// record appears that the backup does not know.
	nextSecond()
	labelNamespace(t, newerNS, map[string]string{testTeamLabel: "moved-" + randomSuffix(t), testLevelLabel: testLevel})
	waitForRecord(t, store, newer, "two intervals, the second open", intervals(2, true))
	unknown := billedRecord(t, store, "unknown", 0, "", billedInterval("red", backup.Add(-time.Hour), time.Time{}, ""))
	before := saveRecords(t, newer.UID, unknown)
	lost.lose(t)

	restore := func() map[types.UID]string {
		if err := lost.create(t, adminClient, string(lostEnded)); client.IgnoreAlreadyExists(err) != nil {
			t.Fatal(err)
		}
		return map[types.UID]string{
			lostLive.UID: lost.restoreOpen(t, string(lostLive.UID), backup),
			lostOpen:     lost.restoreOpen(t, string(lostOpen), backup),
			newer.UID:    survivor.restoreOpen(t, string(newer.UID), backup),
		}
	}
	if got, want := restore(), (map[types.UID]string{lostLive.UID: restoreAdded, lostOpen: restoreClosed, newer.UID: restoreKept}); !maps.Equal(got, want) {
		t.Errorf("restore: %v, want %v", got, want)
	}
	restored := saveRecords(t, lostLive.UID, lostOpen, lostEnded)
	if got, want := restore(), (map[types.UID]string{lostLive.UID: restoreKept, lostOpen: restoreKept, newer.UID: restoreKept}); !maps.Equal(got, want) {
		t.Errorf("a second restore: %v, want %v", got, want)
	}
	for _, records := range []restoredRecords{before, restored} {
		for name, raw := range records {
			if again := saveRecords(t, types.UID(name)); !bytes.Equal(again[name], raw) {
				t.Errorf("the restore changed record %s:\n%s\nwas\n%s", name, again[name], raw)
			}
		}
	}

	closed, _, err := store.Get(testCtx(t), lostOpen)
	if err != nil {
		t.Fatal(err)
	}
	second.End, second.CloseReason = backup, v1alpha1.UsageCloseOrphaned
	if !reflect.DeepEqual(closed.Intervals, []billing.Interval{first, second}) || !reflect.DeepEqual(closed.Overruns, parts.Overruns) {
		t.Errorf("the record closed at the backup: %+v, want its two parts and the gap as they were, the second closed at %s", closed, backup)
	}
	if got, want := readRecord(t, string(lostOpen)).GetLabels()[billing.LabelEndMonth], billing.MonthOf(first.End).String(); got != want {
		t.Errorf("its end month %q, want %s, of its latest end", got, want)
	}

	was := lost.typed(t, string(lostLive.UID))
	if err := k8sClient.Delete(testCtx(t), lostLive); err != nil {
		t.Fatal(err)
	}
	waitForAssignmentGone(t, lostLive)
	after, _, err := store.Get(testCtx(t), lostLive.UID)
	if err != nil || len(after.Intervals) != 1 || !after.Ended() || !after.Intervals[0].Start.Equal(was.Spec.Intervals[0].Start.Time) ||
		!after.Intervals[0].End.After(backup) {
		t.Errorf("the restored record after the release: %+v (err %v), want its one interval, ended now", after, err)
	}
}

// TestBillingRestoreRewrittenRecord: the controller has written the record
// of a live reservation again after the loss, at today's team, from the
// start of the hold. It is not replaced. The hours of the backup up to its
// time, and those of the cluster after it, are the hold once.
func TestBillingRestoreRewrittenRecord(t *testing.T) {
	store := crStore(t)
	ns := newNamespace(t, true)
	ga := reserve(t, createAssignment(t, ns, "live", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	nextSecond()
	labelNamespace(t, ns, map[string]string{testTeamLabel: "moved-" + randomSuffix(t), testLevelLabel: testLevel})
	was := waitForRecord(t, store, ga, "two intervals, the second open", intervals(2, true))
	nextSecond()
	backup := time.Now().UTC().Truncate(time.Second)
	saved := saveRecords(t, ga.UID)
	saved.lose(t)
	// The controller starts after the loss and reconciles the reservation.
	restartManager(t)
	store = crStore(t)
	if err := k8sClient.Patch(testCtx(t), ga.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"duration":"2h"}}`))); err != nil {
		t.Fatalf("extend: %v", err)
	}
	again := waitForRecord(t, store, ga, "a new record without the past", intervals(1, true))
	if got := saved.restoreOpen(t, string(ga.UID), backup); got != restoreByHand {
		t.Errorf("a record written again: %s, want %s", got, restoreByHand)
	}
	if now, _, err := store.Get(testCtx(t), ga.UID); err != nil || !reflect.DeepEqual(now, again) {
		t.Errorf("the restore changed the record: %+v (err %v), want %+v", now, err, again)
	}
	end := backup.Add(time.Hour)
	held := func(r billing.Record, from, to time.Time) (sum time.Duration) {
		for _, iv := range r.Intervals {
			a, b := iv.Start, iv.End
			if b.IsZero() || b.After(to) {
				b = to
			}
			if a.Before(from) {
				a = from
			}
			sum += max(0, b.Sub(a))
		}
		return sum
	}
	start := was.Intervals[0].Start
	if got, want := held(was, start, backup)+held(again, backup, end), end.Sub(start); got != want {
		t.Errorf("the hours of the backup before its time and of the cluster after it: %s, want the hold once, %s", got, want)
	}
}

// TestBillingRestoreHeldAgain: a reservation loses its GPU after the backup
// and gets another. Its saved record, still open, would bill the time in
// between: it is not created, and nothing in the cluster covers an hour of
// the backup.
func TestBillingRestoreHeldAgain(t *testing.T) {
	store := crStore(t)
	ga := reserve(t, createAssignment(t, newNamespace(t, true), "again", time.Hour))
	waitForRecord(t, store, ga, "one open interval", intervals(1, true))
	nextSecond()
	backup := time.Now().UTC().Truncate(time.Second)
	saved := saveRecords(t, ga.UID)
	nextSecond()
	_, placed := loseAndPlaceAgain(t, ga)
	waitForRecord(t, store, ga, "the second hold open", func(r billing.Record) bool {
		n := len(r.Intervals)
		return r.Intervals[n-1].Open() && r.Intervals[n-1].Start.Equal(placed)
	})
	saveRecords(t, ga.UID).lose(t)
	if got := saved.restoreOpen(t, string(ga.UID), backup); got != restoreByHand {
		t.Errorf("a reservation held again since the backup: %s, want %s", got, restoreByHand)
	}
	if _, found, err := store.Get(testCtx(t), ga.UID); err != nil || found {
		t.Errorf("a record was created: found %v, err %v", found, err)
	}
	if !placed.After(backup) {
		t.Errorf("held again at %s, want after the backup %s", placed, backup)
	}
}

// TestBillingRestoreLostPool: how the page tells a lost pool, which it gives
// its saved settings back, from one it leaves alone. The controller makes a
// lost pool again as another object of generation 1; a pool that is only
// changed stays the same object, and a new one that somebody changed has
// another generation.
func TestBillingRestoreLostPool(t *testing.T) {
	read := func() *v1alpha1.GPUPool {
		var p v1alpha1.GPUPool
		if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: testPoolB}, &p); err != nil {
			t.Fatal(err)
		}
		return &p
	}
	was := waitForMadePool(t, testPoolB, "")
	t.Cleanup(func() { updatePool(t, testPoolB, func(p *v1alpha1.GPUPool) { p.Spec = was.Spec }) })
	name := "changed " + randomSuffix(t)
	updatePool(t, testPoolB, func(p *v1alpha1.GPUPool) { p.Spec.DisplayName = name })
	changed := read()
	if changed.UID != was.UID {
		t.Errorf("a changed pool has UID %s, want %s", changed.UID, was.UID)
	}
	if err := adminClient.Delete(testCtx(t), changed); err != nil {
		t.Fatal(err)
	}
	made := waitForMadePool(t, testPoolB, changed.UID)
	if made.Generation != 1 || made.Spec.DisplayName != "" {
		t.Errorf("a pool made again: generation %d, spec %+v, want 1 and no saved setting", made.Generation, made.Spec)
	}
	updatePool(t, testPoolB, func(p *v1alpha1.GPUPool) { p.Spec.DisplayName = name })
	if g := read().Generation; g == 1 {
		t.Error("a pool made again and changed still has generation 1: the page would write over the change")
	}
}

// TestBillingRestoreClosedPool: a pool lost while the cluster is in use. As
// restore-pools.sh does, the pool made again is closed, gets its applied prices
// and then its settings back, and is opened last: what runs goes on and stays
// in its record, a new request waits, and is served at the restored price, in
// the currency it had, whatever is set now. The hours of the running one
// without a price end when the restored price is written, not when the pool
// opens: only those are billed by hand.
func TestBillingRestoreClosedPool(t *testing.T) {
	store := crStore(t)
	setParamKey(t, billing.ParamCurrency, "EUR")
	setPricing(t, testDeviceClass, v1alpha1.PriceWeight{From: metav1.NewTime(time.Now().Add(-time.Hour)), CostPerGBHour: "0.5"})
	waitForPool(t, testDeviceClass, "the price applied", func(p *v1alpha1.GPUPool) bool { return len(p.Status.AppliedPricing) == 1 })
	setParamKey(t, billing.ParamCurrency, "USD") // the restored price must not get it
	var saved v1alpha1.GPUPool
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: testDeviceClass}, &saved); err != nil {
		t.Fatal(err)
	}
	ns := newNamespace(t, true)
	running := reserve(t, createAssignment(t, ns, "running", time.Hour))
	before := waitForRecord(t, store, running, "one open interval", intervals(1, true))
	if err := adminClient.Delete(testCtx(t), saved.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	waitForMadePool(t, testDeviceClass, saved.UID)

	updatePool(t, testDeviceClass, func(p *v1alpha1.GPUPool) { p.Spec.Enabled = new(false) })
	waitForRecord(t, store, running, "its hours have no price since the loss", func(r billing.Record) bool {
		last := r.Intervals[len(r.Intervals)-1]
		return last.Open() && last.Weights.PerGBHour == nil
	})
	nextSecond()
	waiting := createAssignment(t, ns, "waiting", time.Hour)
	waits := func(what string) {
		t.Helper()
		waitForAssignment(t, waiting, what, func(g *v1alpha1.GPUReservation) bool {
			return hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonPoolDisabled)
		})
	}
	waits("the new request waits: the pool is closed")
	prices := saved.Status.DeepCopy().AppliedPricing
	prices[0].EffectiveFrom = metav1.NewTime(time.Now().Truncate(time.Second))
	b, err := json.Marshal(map[string]any{"status": map[string]any{"appliedPricing": prices, "pricingByServerClock": nil}})
	if err != nil {
		t.Fatal(err)
	}
	made := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testDeviceClass}}
	if err := adminClient.Status().Patch(testCtx(t), &made, client.RawPatch(types.MergePatchType, b)); err != nil {
		t.Fatalf("a cluster administrator puts the prices back: %v", err)
	}
	updatePool(t, testDeviceClass, func(p *v1alpha1.GPUPool) {
		p.Spec = *saved.Spec.DeepCopy()
		p.Spec.Enabled = new(false)
	})
	restored := waitForPool(t, testDeviceClass, "the restored price applied", func(p *v1alpha1.GPUPool) bool { return len(p.Status.AppliedPricing) == 1 })
	waitForRecord(t, store, running, "its hours have the restored price", func(r billing.Record) bool {
		last := r.Intervals[len(r.Intervals)-1]
		return last.Open() && last.Weights.PerGBHour != nil && last.Weights.Currency == "EUR" && last.Start.Equal(restored.Status.AppliedPricing[0].EffectiveFrom.Time)
	})
	nextSecond()
	waits("the new request still waits: the settings are back, the pool is closed")
	got, err := getAssignment(testCtx(t), running)
	if err != nil || !hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved) || got.Status.Device != running.Status.Device {
		t.Errorf("the running reservation while the pool is closed: %+v (err %v), want it to hold its GPU", got, err)
	}
	rec, _, err := store.Get(testCtx(t), running.UID)
	if err != nil || !rec.Intervals[len(rec.Intervals)-1].Open() || !rec.Intervals[0].Start.Equal(before.Intervals[0].Start) {
		t.Errorf("its record while the pool is closed: %+v (err %v), want it open from %s", rec, err, before.Intervals[0].Start)
	}

	opened := time.Now()
	updatePool(t, testDeviceClass, func(p *v1alpha1.GPUPool) { p.Spec.Enabled = new(true) })
	reserve(t, waiting)
	rec, _, err = store.Get(testCtx(t), running.UID)
	if err != nil {
		t.Fatal(err)
	}
	unpriced := 0
	for i, iv := range rec.Intervals {
		if i > 0 && !iv.Start.Equal(rec.Intervals[i-1].End) {
			t.Errorf("the parts of the hold leave out or repeat time: %+v", rec.Intervals)
		}
		if iv.Weights.PerGBHour == nil {
			unpriced++
			if iv.Open() || !iv.End.Before(opened) {
				t.Errorf("hours without a price until %s, want an end before the pool opened at %s", iv.End, opened)
			}
		}
	}
	if unpriced != 1 {
		t.Errorf("%d parts without a price, want the one between the loss and the restored price: %+v", unpriced, rec.Intervals)
	}
	served := waitForRecord(t, store, waiting, "the request served", intervals(1, true))
	if w := served.Intervals[0].Weights.PerGBHour; w == nil || w.String() != "0.5" || served.Intervals[0].Weights.Currency != "EUR" {
		t.Errorf("the request is billed at %+v, want the restored price 0.5 in EUR", served.Intervals[0].Weights)
	}
}

// waitForMadePool waits for the pool the controller makes in place of gone.
func waitForMadePool(t *testing.T, pool string, gone types.UID) *v1alpha1.GPUPool {
	t.Helper()
	var p v1alpha1.GPUPool
	eventually(t, waitTimeout, "the pool made again", func(ctx context.Context) (bool, string) {
		p = v1alpha1.GPUPool{}
		err := adminClient.Get(ctx, client.ObjectKey{Name: pool}, &p)
		return err == nil && p.UID != gone, fmt.Sprintf("UID %s, err %v", p.UID, err)
	})
	return &p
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
