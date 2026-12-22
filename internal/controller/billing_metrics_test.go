package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

const (
	billTestPoolA = "bill-a.example.com"
	billTestPoolB = "bill-b.example.com"
	billTestOrg   = "gpu.example.com/org"
)

// billTestNow is the scrape time of the billing metric tests: 90 minutes
// into the open interval of billTestRecords.
var billTestNow = time.Date(2026, time.December, 3, 11, 30, 0, 0, time.UTC)

// billTestRecords are three records: one closed in November (20Gi for an
// hour at 0.5 per GB-hour, 1800 s of activity), one open since 3 December
// 10:00 (two whole cards of 80Gi, Lifetime, unpriced) in a namespace that no
// longer has a team, and one closed in October, outside the two months.
func billTestRecords(t *testing.T) []billing.Record {
	t.Helper()
	half, err := billing.ParseWeight("0.5")
	if err != nil {
		t.Fatal(err)
	}
	oct := time.Date(2026, time.October, 5, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2026, time.November, 5, 0, 0, 0, 0, time.UTC)
	zero, halfHour := int64(0), int64(1800)
	red := billing.Attrs{Team: "red", Organisation: "north", Level: "gold", Kind: v1alpha1.KindTimed}
	priced := red
	priced.Weights = billing.Weights{PerGBHour: &half, From: nov}
	return []billing.Record{
		{
			UID: "rec-a", Namespace: "bill-red", Name: "a", Pool: billTestPoolA, Model: "SIM-A", Memory: 20 << 30,
			EndReason: v1alpha1.UsageEndDeleted,
			Intervals: []billing.Interval{{Attrs: priced, Start: nov, End: nov.Add(time.Hour),
				GPUSecondsAtStart: &zero, GPUSecondsAtEnd: &halfHour, CloseReason: v1alpha1.UsageCloseReleased}},
		},
		{
			UID: "rec-b", Namespace: "bill-gone", Name: "b", Pool: billTestPoolB, Model: "SIM-B", Memory: 160 << 30, Cards: 2,
			Intervals: []billing.Interval{{
				Attrs: billing.Attrs{Team: "blue", Organisation: "south", Level: "gold", Kind: v1alpha1.KindLifetime},
				Start: time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC), GPUSecondsAtStart: &zero,
			}},
		},
		{
			UID: "rec-c", Namespace: "bill-red", Name: "c", Pool: billTestPoolA, Model: "SIM-A", Memory: 20 << 30,
			EndReason: v1alpha1.UsageEndDeleted,
			Intervals: []billing.Interval{{Attrs: red, Start: oct, End: oct.Add(time.Hour), CloseReason: v1alpha1.UsageCloseReleased}},
		},
	}
}

// billTestSource is a leader's source over ledger: bill-red has a team,
// bill-gone has none any more. The store holds one open and two ended
// records.
func billTestSource(ledger *billing.Ledger, org bool) *billingSource {
	keys := teams.Keys{Team: stateTestLabel}
	if org {
		keys.Org = billTestOrg
	}
	elected := make(chan struct{})
	close(elected)
	return &billingSource{
		ledger:        ledger,
		reader:        &listReader{namespaces: []corev1.Namespace{stateNamespace("bill-red", true), stateNamespace("bill-gone", false)}},
		keys:          func() (teams.Keys, bool) { return keys, true },
		elected:       elected,
		pools:         []string{billTestPoolA, billTestPoolB},
		measuresUsage: true,
		count:         func(context.Context) (int, int, error) { return 1, 2, nil },
	}
}

// billingSeries are the billing series the registry serves, as
// "name{k=v,...}=value", sorted.
func billingSeries(t *testing.T, reg *prometheus.Registry) []string {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var out []string
	for _, f := range families {
		if !strings.HasPrefix(f.GetName(), "opengpuaas_billing_") {
			continue
		}
		for _, m := range f.GetMetric() {
			out = append(out, fmt.Sprintf("%s{%s}=%g", f.GetName(), labelString(m), m.GetCounter().GetValue()+m.GetGauge().GetValue()))
		}
	}
	slices.Sort(out)
	return out
}

func billingRegistry(t *testing.T, src *billingSource, now time.Time) *prometheus.Registry {
	t.Helper()
	c := &billingCollector{now: func() time.Time { return now }}
	c.setSource(src)
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	return reg
}

// TestBillingCollectorSeries enumerates every series the collector serves,
// with and without the organisation key: the two months only, never the
// level, the namespace series only for a namespace with a team now, card-hours
// only for whole cards, cost only where priced.
func TestBillingCollectorSeries(t *testing.T) {
	// Rebuilt from an empty store (ready), then given every record, the
	// October one included: the ledger holds it, the series leave it out.
	ledger := &billing.Ledger{}
	if err := ledger.Rebuild(context.Background(), &billing.Memory{}, billTestNow); err != nil {
		t.Fatal(err)
	}
	for _, r := range billTestRecords(t) {
		ledger.Set(r)
	}
	nov := "kind=Timed,model=SIM-A,month=2026-11,%spool=" + billTestPoolA + ",team=red"
	dec := "kind=Lifetime,model=SIM-B,month=2026-12,%spool=" + billTestPoolB + ",team=blue"
	want := func(org bool) []string {
		novL, decL := fmt.Sprintf(nov, ""), fmt.Sprintf(dec, "")
		if org {
			novL, decL = fmt.Sprintf(nov, "organisation=north,"), fmt.Sprintf(dec, "organisation=south,")
		}
		out := []string{
			"opengpuaas_billing_cost_units{" + novL + "}=10",
			"opengpuaas_billing_namespace_cost_units{month=2026-11,namespace=bill-red,pool=" + billTestPoolA + "}=10",
			"opengpuaas_billing_namespace_reserved_gb_hours{month=2026-11,namespace=bill-red,pool=" + billTestPoolA + "}=20",
			"opengpuaas_billing_not_charged_intervals{month=2026-11}=0",
			"opengpuaas_billing_not_charged_intervals{month=2026-12}=0",
			"opengpuaas_billing_open_intervals{pool=" + billTestPoolA + "}=0",
			"opengpuaas_billing_open_intervals{pool=" + billTestPoolB + "}=1",
			"opengpuaas_billing_records{state=ended}=2",
			"opengpuaas_billing_records{state=open}=1",
			"opengpuaas_billing_reserved_card_hours{" + decL + "}=3",
			"opengpuaas_billing_reserved_gb_hours{" + decL + "}=240",
			"opengpuaas_billing_reserved_gb_hours{" + novL + "}=20",
			"opengpuaas_billing_unpriced_gb_hours{" + decL + "}=240",
			"opengpuaas_billing_unpriced_gb_hours{" + novL + "}=0",
			"opengpuaas_billing_used_gpu_hours{" + decL + "}=0",
			"opengpuaas_billing_used_gpu_hours{" + novL + "}=0.5",
		}
		slices.Sort(out)
		return out
	}
	for _, org := range []bool{true, false} {
		t.Run(fmt.Sprintf("organisation key %v", org), func(t *testing.T) {
			got := billingSeries(t, billingRegistry(t, billTestSource(ledger, org), billTestNow))
			if w := want(org); !slices.Equal(got, w) {
				t.Errorf("series:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(w, "\n"))
			}
		})
	}

	// Without an activity source, no used series.
	src := billTestSource(ledger, false)
	src.measuresUsage = false
	for _, s := range billingSeries(t, billingRegistry(t, src, billTestNow)) {
		if strings.HasPrefix(s, "opengpuaas_billing_used_gpu_hours") {
			t.Errorf("without an activity source: %s", s)
		}
	}
}

// TestBillingCollectorLeaderOnly: a replica that does not lead serves no
// billing series, and the leader none until its ledger is rebuilt
// (opengpuaas_billing_ledger_ready, set by the keeper, tells).
func TestBillingCollectorLeaderOnly(t *testing.T) {
	ledger := &billing.Ledger{}
	src := billTestSource(ledger, true)
	src.elected = make(chan struct{})
	if got := billingSeries(t, billingRegistry(t, src, billTestNow)); len(got) != 0 {
		t.Errorf("before the election: %v, want none", got)
	}
	if got := billingSeries(t, billingRegistry(t, nil, billTestNow)); len(got) != 0 {
		t.Errorf("billing off: %v, want none", got)
	}
	src = billTestSource(ledger, true)
	if got := billingSeries(t, billingRegistry(t, src, billTestNow)); len(got) != 0 {
		t.Errorf("ledger not rebuilt: %v, want none", got)
	}
}

// TestBillingCollectorRestart: a ledger rebuilt from the store by a new
// leader serves the same values as the one before it, and a closed month's
// series stay constant while the current month's grow.
func TestBillingCollectorRestart(t *testing.T) {
	ctx := context.Background()
	var store billing.Memory
	for _, r := range billTestRecords(t) {
		if _, err := store.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	scrape := func(now time.Time) []string {
		ledger := &billing.Ledger{}
		if err := ledger.Rebuild(ctx, &store, now); err != nil {
			t.Fatal(err)
		}
		src := billTestSource(ledger, true)
		src.count = store.Count
		return billingSeries(t, billingRegistry(t, src, now))
	}
	before, after := scrape(billTestNow), scrape(billTestNow)
	if !slices.Equal(before, after) {
		t.Errorf("after a restart:\n%s\nbefore:\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
	later := scrape(billTestNow.Add(time.Hour))
	for i := range before {
		switch {
		case strings.Contains(before[i], "month=2026-11") && later[i] != before[i]:
			t.Errorf("a closed month's series moved: %s, then %s", before[i], later[i])
		case strings.HasPrefix(before[i], "opengpuaas_billing_reserved_gb_hours{") && strings.Contains(before[i], "month=2026-12") &&
			later[i] != strings.Replace(before[i], "=240", "=400", 1):
			t.Errorf("the current month after an hour: %s, want 400 GB-hours", later[i])
		}
	}
}

// registryCounter is the value of the registry's series of name with
// exactly the labels "k=v,...".
func registryCounter(t *testing.T, name, labels string) float64 {
	t.Helper()
	for _, m := range gather(t)[name].GetMetric() {
		if labelString(m) == labels {
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

// brokenStore fails every write: a store that cannot be written.
type brokenStore struct{ billing.Memory }

func (*brokenStore) Put(context.Context, billing.Record) (billing.Record, error) {
	return billing.Record{}, errors.New("injected put failure")
}

func (*brokenStore) Delete(context.Context, billing.Record) error {
	return errors.New("injected delete failure")
}

// TestClockDifference: the clocks are compared at a write, whatever the
// answer takes; a write the API server did not date changes nothing.
func TestClockDifference(t *testing.T) {
	sent := billTestNow.Add(300 * time.Millisecond)
	for _, tc := range []struct {
		name    string
		took    time.Duration
		written time.Time
		want    time.Duration
	}{
		{"the same second", time.Millisecond, billTestNow, 0},
		{"a slow answer", 9 * time.Second, billTestNow.Add(5 * time.Second), 0},
		{"ahead", time.Second, billTestNow.Add(-91 * time.Second), 90*time.Second + 300*time.Millisecond},
		{"behind", 700 * time.Millisecond, billTestNow.Add(121 * time.Second), -120 * time.Second},
	} {
		if got := clockDifference(sent, sent.Add(tc.took), tc.written); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	rec := billTestRecords(t)[0]
	rec.Written = time.Now().Add(-time.Hour)
	if _, err := (countedStore{Store: &billing.Memory{}}).Put(t.Context(), rec); err != nil {
		t.Fatal(err)
	}
	ms := gather(t)[metricBillingClockDifference].GetMetric()
	if len(ms) != 1 || ms[0].GetGauge().GetValue() < 3500 || ms[0].GetGauge().GetValue() > 3700 {
		t.Errorf("the clock an hour ahead: %v", ms)
	}
}

// claimReader reads one claim.
type claimReader struct {
	client.Client
	claim *resourcev1.ResourceClaim
	err   error
}

func (c claimReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if c.err == nil {
		c.claim.DeepCopyInto(obj.(*resourcev1.ResourceClaim))
	}
	return c.err
}

// TestClaimCreated: only the claim that holds the reservation's GPU dates its
// hold. One made anew after a loss is younger than the hold: with it, right
// hours would be set aside.
func TestClaimCreated(t *testing.T) {
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "g", Namespace: "ns", UID: "u"}}
	own := metav1.OwnerReference{UID: "u", Controller: new(true)}
	other := metav1.OwnerReference{UID: "another", Controller: new(true)}
	held := &resourcev1.AllocationResult{}
	for _, tc := range []struct {
		name  string
		owner metav1.OwnerReference
		alloc *resourcev1.AllocationResult
		err   error
		want  time.Time
	}{
		{"it holds the GPU", own, held, nil, billTestNow},
		{"made anew, nothing allocated", own, nil, nil, time.Time{}},
		{"of another reservation", other, held, nil, time.Time{}},
		{"unread", own, held, errors.New("injected read failure"), time.Time{}},
	} {
		claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(billTestNow),
			OwnerReferences: []metav1.OwnerReference{tc.owner}}, Status: resourcev1.ResourceClaimStatus{Allocation: tc.alloc}}
		r := &GPUReservationReconciler{client: claimReader{claim: claim, err: tc.err}}
		if got := r.claimCreated(t.Context(), ga); !got.Equal(tc.want) {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestCountedStore: each write of a record is counted by result, and each
// failed write (a conflict is not one) by operation.
func TestCountedStore(t *testing.T) {
	ctx := context.Background()
	writes := func(result string) float64 { return registryCounter(t, metricBillingRecordWrites, "result="+result) }
	failures := func(op string) float64 { return registryCounter(t, metricBillingWriteFailures, "operation="+op) }
	initBillingMetrics()
	ok0, conflict0, error0 := writes(writeOK), writes(writeConflict), writes(writeError)
	create0, update0, delete0 := failures(opCreate), failures(opUpdate), failures(opDelete)

	s := countedStore{Store: &billing.Memory{}}
	rec := billTestRecords(t)[0]
	stored, err := s.Put(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, rec); !errors.Is(err, billing.ErrConflict) { // created again
		t.Fatalf("a stale put: %v, want a conflict", err)
	}
	if err := s.Delete(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, stored); !errors.Is(err, billing.ErrGone) { // deleted since read
		t.Fatalf("an update of a deleted record: %v, want ErrGone", err)
	}
	broken := countedStore{Store: &brokenStore{}}
	if _, err := broken.Put(ctx, rec); err == nil {
		t.Fatal("a failing create succeeded")
	}
	if _, err := broken.Put(ctx, stored); err == nil {
		t.Fatal("a failing update succeeded")
	}
	if err := broken.Delete(ctx, stored); err == nil {
		t.Fatal("a failing delete succeeded")
	}

	if ok, conflict, failed := writes(writeOK)-ok0, writes(writeConflict)-conflict0, writes(writeError)-error0; ok != 1 || conflict != 1 || failed != 3 {
		t.Errorf("record writes: ok %g, conflict %g, error %g; want 1, 1, 3", ok, conflict, failed)
	}
	if c, u, d := failures(opCreate)-create0, failures(opUpdate)-update0, failures(opDelete)-delete0; c != 1 || u != 1 || d != 1 {
		t.Errorf("failed writes: create %g, update %g, delete %g; want 1 each", c, u, d)
	}
}

// TestCRStoreCount: the records of the store's namespace, not ended and
// ended, counted on the API server (envtest).
func TestCRStoreCount(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespaceWithoutPools(t, false)
	store := &billing.CRStore{Reader: adminClient, Writer: adminClient, Namespace: ns}
	if open, ended, err := store.Count(ctx); open != 0 || ended != 0 || err != nil {
		t.Fatalf("empty: %d open, %d ended, %v", open, ended, err)
	}
	for _, r := range billTestRecords(t) {
		if _, err := store.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
		obj := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: string(r.UID)}}
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), obj) })
	}
	if open, ended, err := store.Count(ctx); open != 1 || ended != 2 || err != nil {
		t.Errorf("%d open, %d ended, %v; want 1 and 2", open, ended, err)
	}
}

// TestBillingKeeperCounts: the keeper counts the records it retires and
// the orphans it closes.
func TestBillingKeeperCounts(t *testing.T) {
	m := &billing.Memory{}
	useBillingStore(t, m)
	ctx := testCtx(t)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.AddDate(0, -15, 0)
	attrs := billing.Attrs{Team: "red", Level: testLevel, Kind: v1alpha1.KindTimed}
	past := billing.Record{UID: "count-past", Namespace: "ns-x", Name: "past", Pool: testDeviceClass, Memory: 20 << 30,
		EndReason: v1alpha1.UsageEndDeleted,
		Intervals: []billing.Interval{{Attrs: attrs, Start: old, End: old.Add(time.Hour), CloseReason: v1alpha1.UsageCloseReleased}}}
	orphan := billing.Record{UID: "count-orphan", Namespace: "ns-gone", Name: "gone", Pool: testDeviceClass, Memory: 20 << 30,
		Intervals: []billing.Interval{{Attrs: attrs, Start: old}}}
	for _, r := range []billing.Record{past, orphan} {
		if _, err := m.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	retired0, orphans0 := registryCounter(t, metricBillingRecordsRetired, ""), registryCounter(t, metricBillingOrphansClosed, "")
	(&billingKeeper{r: testReconciler, now: func() time.Time { return now }}).run(ctx)
	if got := registryCounter(t, metricBillingRecordsRetired, "") - retired0; got != 1 {
		t.Errorf("records retired: +%g, want +1", got)
	}
	if got := registryCounter(t, metricBillingOrphansClosed, "") - orphans0; got != 1 {
		t.Errorf("orphans closed: +%g, want +1", got)
	}
}

// TestBillingFiguresAreGauges: the month-to-date figures are gauges, since
// a record that closes earlier than the last scrape corrects them downward.
func TestBillingFiguresAreGauges(t *testing.T) {
	ledger := &billing.Ledger{}
	if err := ledger.Rebuild(context.Background(), &billing.Memory{}, billTestNow); err != nil {
		t.Fatal(err)
	}
	for _, r := range billTestRecords(t) {
		ledger.Set(r)
	}
	families, err := billingRegistry(t, billTestSource(ledger, true), billTestNow).Gather()
	if err != nil {
		t.Fatal(err)
	}
	figures := map[string]bool{metricBillingReservedGBHours: true, metricBillingReservedCardHours: true, metricBillingCostUnits: true,
		metricBillingUnpricedGBHours: true, metricBillingUsedGPUHours: true, metricBillingNamespaceGBHours: true, metricBillingNamespaceCost: true}
	for _, f := range families {
		if figures[f.GetName()] {
			delete(figures, f.GetName())
			if f.GetType() != dto.MetricType_GAUGE || strings.HasSuffix(f.GetName(), "_total") {
				t.Errorf("%s is a %s, want a gauge without _total", f.GetName(), f.GetType())
			}
		}
	}
	if len(figures) != 0 {
		t.Errorf("figures not served: %v", figures)
	}
}

// TestBillingRecordsCountCached: the records are counted at most once per
// recordsCountEvery, whatever the number of scrapes.
func TestBillingRecordsCountCached(t *testing.T) {
	ledger := &billing.Ledger{}
	if err := ledger.Rebuild(context.Background(), &billing.Memory{}, billTestNow); err != nil {
		t.Fatal(err)
	}
	calls := 0
	src := billTestSource(ledger, true)
	src.count = func(context.Context) (int, int, error) { calls++; return calls, 0, nil }
	now := billTestNow
	c := &billingCollector{now: func() time.Time { return now }}
	c.setSource(src)
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(c)
	open := func() string {
		for _, s := range billingSeries(t, reg) {
			if strings.HasPrefix(s, metricBillingRecords+"{state=open}") {
				return s
			}
		}
		return ""
	}
	first := open()
	now = now.Add(recordsCountEvery - time.Second)
	if again := open(); again != first || calls != 1 {
		t.Errorf("within %s: %s after %s, %d counts; want the same, 1 count", recordsCountEvery, again, first, calls)
	}
	now = now.Add(2 * time.Second)
	if open(); calls != 2 {
		t.Errorf("after %s: %d counts, want 2", recordsCountEvery, calls)
	}
}

// TestBillingNotChargedMetric: an interval with impossible hours is in no
// figure; the gauge of its month counts it.
func TestBillingNotChargedMetric(t *testing.T) {
	ledger := &billing.Ledger{}
	if err := ledger.Rebuild(context.Background(), &billing.Memory{}, billTestNow); err != nil {
		t.Fatal(err)
	}
	start := billing.MonthOf(billTestNow).Start()
	half := billing.Weight(500_000)
	ledger.Set(billing.Record{UID: "bad", Namespace: "bill-red", Name: "bad", Pool: billTestPoolA, Model: "SIM-A", Memory: 20 << 30,
		EndReason: v1alpha1.UsageEndDeleted, Created: start, Written: start.Add(3 * time.Hour),
		Intervals: []billing.Interval{{Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed, Weights: billing.Weights{PerGBHour: &half, From: start}},
			Start: start, End: start.Add(721 * time.Hour), CloseReason: v1alpha1.UsageClosePriceChanged}}})
	families, err := billingRegistry(t, billTestSource(ledger, true), billTestNow).Gather()
	if err != nil {
		t.Fatal(err)
	}
	month := billing.MonthOf(billTestNow).String()
	got := map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "month" && l.GetValue() == month {
					got[f.GetName()] += m.GetGauge().GetValue()
				}
			}
		}
	}
	if got[metricBillingNotCharged] != 1 || got[metricBillingReservedGBHours] != 0 || got[metricBillingCostUnits] != 0 || got[metricBillingNamespaceGBHours] != 0 {
		t.Errorf("figures of the month %v, want one interval not charged and nothing reserved", got)
	}
}

// TestBillingCollectorCurrencies: a team that held two sizes in a month,
// priced in cost units, EUR and USD, has one series of each figure and one
// amount per currency. The cost units hold no money, and hours priced in a
// currency are not unpriced.
func TestBillingCollectorCurrencies(t *testing.T) {
	ledger := &billing.Ledger{}
	if err := ledger.Rebuild(context.Background(), &billing.Memory{}, billTestNow); err != nil {
		t.Fatal(err)
	}
	one := billing.Weight(1_000_000)
	start := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	for i, currency := range []string{"", "EUR", "EUR", "USD"} {
		ledger.Set(billing.Record{
			UID: types.UID(fmt.Sprint("rec-", i)), Namespace: "bill-red", Name: fmt.Sprint("r", i), Pool: billTestPoolA, Model: "SIM-A",
			Memory: int64(10*(1+i)) << 30, EndReason: v1alpha1.UsageEndDeleted,
			Intervals: []billing.Interval{{
				Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed, Weights: billing.Weights{PerGBHour: &one, From: start, Currency: currency}},
				Start: start, End: start.Add(time.Hour), CloseReason: v1alpha1.UsageCloseReleased,
			}},
		})
	}
	src := billTestSource(ledger, false)
	src.measuresUsage = false
	labels := "kind=Timed,model=SIM-A,month=2026-12,pool=" + billTestPoolA + ",team=red"
	var got []string
	for _, s := range billingSeries(t, billingRegistry(t, src, billTestNow)) {
		if strings.Contains(s, "month=2026-12") && !strings.Contains(s, "not_charged") {
			got = append(got, s)
		}
	}
	want := []string{
		"opengpuaas_billing_amount{currency=EUR," + labels + "}=50",
		"opengpuaas_billing_amount{currency=USD," + labels + "}=40",
		"opengpuaas_billing_cost_units{" + labels + "}=10",
		"opengpuaas_billing_namespace_cost_units{month=2026-12,namespace=bill-red,pool=" + billTestPoolA + "}=10",
		"opengpuaas_billing_namespace_reserved_gb_hours{month=2026-12,namespace=bill-red,pool=" + billTestPoolA + "}=100",
		"opengpuaas_billing_reserved_gb_hours{" + labels + "}=100",
		"opengpuaas_billing_unpriced_gb_hours{" + labels + "}=0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("series:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
