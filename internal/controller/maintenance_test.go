package controller

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

var maintFrom = time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)

// maintReservation is a Reserved reservation created two days before the
// maintenance, expiring at end.
func maintReservation(end time.Time) *v1alpha1.GPUReservation {
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", Generation: 2,
		CreationTimestamp: metav1.NewTime(maintFrom.Add(-48 * time.Hour))}}
	ga.Spec.Duration = &metav1.Duration{Duration: end.Sub(ga.CreationTimestamp.Time)}
	ga.Status.Phase, ga.Status.ReadableDevice = v1alpha1.PhaseReserved, "SIM 40 GB slice"
	ga.Status.ExpiresAt = &metav1.Time{Time: end}
	return ga
}

func events(rec *record.FakeRecorder) []string {
	var out []string
	for len(rec.Events) > 0 {
		out = append(out, <-rec.Events)
	}
	return out
}

// TestMaintenanceBound: an extension of a reservation on a card in
// maintenance ends at the date at the latest: the bound is the smaller of the
// level's maximum and the date less the creation; without maintenance, or
// with the maximum not known (the renewal is held anyway), it is the maximum.
func TestMaintenanceBound(t *testing.T) {
	created := maintFrom.Add(-48 * time.Hour)
	m := &cardMaintenance{card: "GPU-1", from: maintFrom}
	tests := []struct {
		name    string
		maximum time.Duration
		m       *cardMaintenance
		want    time.Duration
		byMaint bool
	}{
		{"no maintenance", 168 * time.Hour, nil, 168 * time.Hour, false},
		{"the date binds", 168 * time.Hour, m, 48 * time.Hour, true},
		{"the maximum binds", 24 * time.Hour, m, 24 * time.Hour, false},
		{"maximum not known", 0, m, 0, false},
		{"a date before the creation", 168 * time.Hour, &cardMaintenance{card: "GPU-1", from: created.Add(-time.Hour)}, time.Nanosecond, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, byMaint := maintenanceBound(tt.maximum, created, tt.m)
			if got != tt.want || byMaint != tt.byMaint {
				t.Errorf("maintenanceBound = %v, %v; want %v, %v", got, byMaint, tt.want, tt.byMaint)
			}
		})
	}
}

// TestApplyDurationMaintenance: an extension across the date is cut to the
// date (Renewed); one that cannot move gives RenewalCapped with the
// maintenance message; a stored expiry already past the date is kept
// (decision 20).
func TestApplyDurationMaintenance(t *testing.T) {
	m := &cardMaintenance{card: "GPU-1", from: maintFrom}
	extend := func(ga *v1alpha1.GPUReservation, to time.Time) {
		ga.Spec.Duration = &metav1.Duration{Duration: to.Sub(ga.CreationTimestamp.Time)}
	}

	rec := record.NewFakeRecorder(4)
	r := &GPUReservationReconciler{recorder: rec}
	ga := maintReservation(maintFrom.Add(-24 * time.Hour))
	extend(ga, maintFrom.Add(24*time.Hour))
	r.applyDuration(ga, 168*time.Hour, true, m)
	if !ga.Status.ExpiresAt.Equal(&metav1.Time{Time: maintFrom}) {
		t.Errorf("cut extension: expires %v, want %v", ga.Status.ExpiresAt, maintFrom)
	}
	if ev := events(rec); len(ev) != 1 || !strings.HasPrefix(ev[0], "Normal Renewed") {
		t.Errorf("cut extension: events %v, want one Renewed", ev)
	}

	ga = maintReservation(maintFrom)
	extend(ga, maintFrom.Add(24*time.Hour))
	r.applyDuration(ga, 168*time.Hour, true, m)
	ev := events(rec)
	if !ga.Status.ExpiresAt.Equal(&metav1.Time{Time: maintFrom}) || len(ev) != 1 ||
		ev[0] != "Warning RenewalCapped "+maintenanceCappedMessage(ga, m, maintFrom) {
		t.Errorf("at the date: expires %v, events %v; want kept and one RenewalCapped with the maintenance message", ga.Status.ExpiresAt, ev)
	}
	if want := "spec.duration 72h asks for an end after 2026-12-12T10:00:00Z, when card GPU-1 goes into maintenance: " +
		"it can be extended to that date at most; it still expires at 2026-12-12T10:00:00Z"; maintenanceCappedMessage(ga, m, maintFrom) != want {
		t.Errorf("message\n got %q\nwant %q", maintenanceCappedMessage(ga, m, maintFrom), want)
	}

	ga = maintReservation(maintFrom.Add(24 * time.Hour))
	extend(ga, maintFrom.Add(48*time.Hour))
	r.applyDuration(ga, 168*time.Hour, true, m)
	if !ga.Status.ExpiresAt.Equal(&metav1.Time{Time: maintFrom.Add(24 * time.Hour)}) {
		t.Errorf("past the date already: expires %v, want kept", ga.Status.ExpiresAt)
	}
}

// TestApplyMaintenance: the transitions of the Maintenance condition on a
// reservation of a card in maintenance: Scheduled with one Warning event and
// a requeue at the date; InProgress with one Warning event once it passed;
// Cleared with one Normal event once the entry is gone; no condition on a
// reservation that ends at or before the date, or never concerned.
func TestApplyMaintenance(t *testing.T) {
	m := &cardMaintenance{card: "GPU-1", from: maintFrom}
	before, after := maintFrom.Add(-time.Hour), maintFrom.Add(time.Minute)
	cond := func(status metav1.ConditionStatus, reason string) *metav1.Condition {
		return &metav1.Condition{Type: v1alpha1.ConditionMaintenance, Status: status, Reason: reason}
	}
	scheduled := cond(metav1.ConditionTrue, v1alpha1.ReasonMaintenanceScheduled)
	started := cond(metav1.ConditionTrue, v1alpha1.ReasonMaintenanceInProgress)
	cleared := cond(metav1.ConditionFalse, v1alpha1.ReasonMaintenanceCleared)
	tests := []struct {
		name    string
		end     time.Time
		before  *metav1.Condition
		m       *cardMaintenance
		now     time.Time
		want    *metav1.Condition
		event   string
		requeue time.Duration
	}{
		{"never concerned", maintFrom.Add(time.Hour), nil, nil, before, nil, "", 0},
		{"ends before the date", maintFrom.Add(-time.Minute), nil, m, before, nil, "", 0},
		{"ends at the date", maintFrom, nil, m, before, nil, "", 0},
		{"runs past the date", maintFrom.Add(time.Hour), nil, m, before, scheduled, "Warning MaintenanceScheduled", time.Hour},
		{"still scheduled: no second event", maintFrom.Add(time.Hour), scheduled, m, before, scheduled, "", time.Hour},
		{"the date passed", maintFrom.Add(time.Hour), scheduled, m, after, started, "Warning MaintenanceStarted", 0},
		{"set with a past date", maintFrom.Add(time.Hour), nil, m, after, started, "Warning MaintenanceStarted", 0},
		{"still in progress", maintFrom.Add(time.Hour), started, m, after, started, "", 0},
		{"cleared", maintFrom.Add(time.Hour), started, nil, after, cleared, "Normal MaintenanceCleared", 0},
		{"shortened to end at the date", maintFrom, scheduled, m, before, cleared, "Normal MaintenanceCleared", 0},
		{"stays cleared", maintFrom.Add(time.Hour), cleared, nil, after, cleared, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := record.NewFakeRecorder(4)
			r := &GPUReservationReconciler{recorder: rec}
			ga := maintReservation(tt.end)
			if tt.before != nil {
				ga.Status.Conditions = []metav1.Condition{*tt.before}
				if tt.before.Status == metav1.ConditionTrue {
					ga.Status.Conditions[0].Message = maintenanceMessage(ga, m, tt.before.Reason == v1alpha1.ReasonMaintenanceInProgress)
				}
			}
			requeue := r.applyMaintenance(ga, tt.m, tt.now)
			got := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionMaintenance)
			switch {
			case tt.want == nil && got != nil:
				t.Errorf("condition %+v, want none", got)
			case tt.want != nil && (got == nil || got.Status != tt.want.Status || got.Reason != tt.want.Reason):
				t.Errorf("condition %+v, want %s/%s", got, tt.want.Status, tt.want.Reason)
			}
			ev := events(rec)
			switch {
			case tt.event == "" && len(ev) != 0:
				t.Errorf("events %v, want none", ev)
			case tt.event != "" && (len(ev) != 1 || !strings.HasPrefix(ev[0], tt.event)):
				t.Errorf("events %v, want one %q", ev, tt.event)
			}
			if requeue != tt.requeue {
				t.Errorf("requeue %v, want %v", requeue, tt.requeue)
			}
		})
	}
}

// TestMaintenanceMessage: what the reservation's owner reads.
func TestMaintenanceMessage(t *testing.T) {
	m := &cardMaintenance{card: "GPU-1", from: maintFrom}
	ga := maintReservation(maintFrom.Add(72 * time.Hour))
	if got, want := maintenanceMessage(ga, m, false), "the card of SIM 40 GB slice (GPU-1) is in maintenance from 2026-12-12T10:00:00Z; "+
		"your reservation keeps running until 2026-12-15T10:00:00Z; release it before then or reserve again on another card"; got != want {
		t.Errorf("scheduled\n got %q\nwant %q", got, want)
	}
	if got, want := maintenanceMessage(ga, m, true), "the card of SIM 40 GB slice (GPU-1) has been in maintenance since 2026-12-12T10:00:00Z "+
		"and this reservation is still running; the administrator has been told"; got != want {
		t.Errorf("in progress\n got %q\nwant %q", got, want)
	}
	if got, want := maintenanceBlocker(m), "card GPU-1 is in maintenance from 2026-12-12T10:00:00Z"; got != want {
		t.Errorf("blocker %q, want %q", got, want)
	}
}

// TestMaintenanceStatus: status.maintenance lists the entries that name a
// card of the pool, with the node, whether the date passed, and the teams
// and namespaces of the reservations still running then (whole-card ones on
// every card they hold), sorted.
func TestMaintenanceStatus(t *testing.T) {
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Spec: v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{
		{Card: "GPU-1", From: metav1.NewTime(maintFrom)},
		{Card: "GPU-0", From: metav1.NewTime(maintFrom.Add(-time.Hour))},
		{Card: "GPU-404", From: metav1.NewTime(maintFrom)},
	}}}
	member := func(name string) inventory.Device {
		return inventory.Device{Name: name, Pool: "n1", Memory: resource.MustParse("40Gi")}
	}
	inv := &inventory.Pool{Name: "p", Cards: []inventory.Card{
		{ID: "n1/gpu-0", Node: "n1", Attribute: "GPU-0", Members: []inventory.Device{member("gpu-0-p0")}},
		{ID: "n1/gpu-1", Node: "n1", Attribute: "GPU-1", Members: []inventory.Device{member("gpu-1-p0"), member("gpu-1-p1")}},
	}}
	holder := func(name, ns, team, device string, end time.Time) v1alpha1.GPUReservation {
		ga := *maintReservation(end)
		ga.Name, ga.Namespace, ga.Spec.Pool = name, ns, "p"
		ga.Status.Team, ga.Status.ResourcePool, ga.Status.Device = team, "n1", device
		return ga
	}
	gas := []v1alpha1.GPUReservation{
		holder("late", "ns-b", "team-b", "gpu-1-p0", maintFrom.Add(time.Hour)),
		holder("early", "ns-c", "team-c", "gpu-1-p1", maintFrom),
		holder("also-late", "ns-a", "team-a", "gpu-1-p1", maintFrom.Add(2*time.Hour)),
		holder("on-0", "ns-a", "team-a", "gpu-0-p0", maintFrom.Add(time.Hour)),
	}
	got := maintenanceStatus(gp, inv, gas, maintFrom.Add(-30*time.Minute))
	want := []v1alpha1.CardMaintenanceStatus{
		{Card: "GPU-0", Node: "n1", From: metav1.NewTime(maintFrom.Add(-time.Hour)), Started: true, Reservations: 1,
			Teams: []string{"team-a"}, Namespaces: []string{"ns-a"}},
		{Card: "GPU-1", Node: "n1", From: metav1.NewTime(maintFrom), Reservations: 2,
			Teams: []string{"team-a", "team-b"}, Namespaces: []string{"ns-a", "ns-b"}},
	}
	if len(got) != len(want) {
		t.Fatalf("status %+v, want %+v", got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Card != w.Card || g.Node != w.Node || !g.From.Equal(&w.From) || g.Started != w.Started || g.Reservations != w.Reservations ||
			!slices.Equal(g.Teams, w.Teams) || !slices.Equal(g.Namespaces, w.Namespaces) {
			t.Errorf("entry %d = %+v, want %+v", i, g, w)
		}
	}
	if maintenanceStatus(&v1alpha1.GPUPool{}, inv, gas, maintFrom) != nil || maintenanceStatus(gp, nil, gas, maintFrom) != nil {
		t.Error("no entry, or no inventory: want no status")
	}
}

// TestWholeCardClaimExcluding: a whole-card claim rules out the cards in
// maintenance with the exclusion the sliced claims use; claimMismatch keeps
// it as the reservation's claim, and unsafeUnderMarking asks for a claim made
// before the entry to be made again.
func TestWholeCardClaimExcluding(t *testing.T) {
	const driver, attr = "gpu-c.example.com", "uuid"
	mem := resource.MustParse("80Gi")
	excl := &cardExclusion{Attribute: attr, Cards: []cardValue{{Value: "GPU-1"}}}
	ga := cardsAssignment(2)
	claim := buildWholeCardClaimExcluding(ga, "pool-c", driver, mem, excl)
	sel := claim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression
	if want := CELSelector(driver, mem) + ExclusionSelector(driver, attr, excl.Cards); sel != want {
		t.Errorf("selector %q, want %q", sel, want)
	}
	if want := buildWholeCardClaim(ga, "pool-c", driver, mem); claimMismatch(claim, want, driver, attr) != "" {
		t.Errorf("claimMismatch = %q, want the excluding claim kept", claimMismatch(claim, want, driver, attr))
	}
	if why := unsafeUnderMarking(buildWholeCardClaim(ga, "pool-c", driver, mem), excl, CELSelector(driver, mem), driver, attr); !strings.Contains(why, "GPU-1") {
		t.Errorf("a whole-card claim made before the entry: why %q, want it made again", why)
	}
	if why := unsafeUnderMarking(claim, excl, CELSelector(driver, mem), driver, attr); why != "" {
		t.Errorf("the excluding claim: why %q, want kept", why)
	}
}

// TestNoCapacityMessageMaintenance: a request that cannot fit only because
// of maintenance is told when a shorter one could use the card.
func TestNoCapacityMessageMaintenance(t *testing.T) {
	pool := &inventory.Pool{Name: "p", Sizes: []inventory.Size{{Memory: resource.MustParse("40Gi"), Total: 4, Maintenance: 2}},
		Cards: []inventory.Card{
			{ID: "a", Maintenance: &maintFrom, Withdrawn: true},
			{ID: "b", Maintenance: ptrTime(maintFrom.Add(time.Hour)), Withdrawn: true},
		}}
	got := noCapacityMessage(pool, resource.MustParse("40Gi"))
	if want := "; 2 free 40Gi devices are on cards in maintenance from 2026-12-12T10:00:00Z: a reservation ending before then can use them"; !strings.HasSuffix(got, want) {
		t.Errorf("message %q, want it to end with %q", got, want)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

// TestRecordPoolMaintenance: the cards in maintenance by state, from the
// cards' dates and the clock: scheduled before the date, started from it.
func TestRecordPoolMaintenance(t *testing.T) {
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	recordPool(&inventory.Pool{Name: "maint-metrics", Cards: []inventory.Card{
		{ID: "a", Maintenance: &past}, {ID: "b", Maintenance: &future}, {ID: "c", Maintenance: &future}, {ID: "d"},
	}})
	defer forgetPool("maint-metrics")
	got := map[string]float64{}
	for _, m := range gather(t)[metricCardsInMaintenance].GetMetric() {
		if labelValue(m, "pool") == "maint-metrics" {
			got[labelValue(m, "state")] = m.GetGauge().GetValue()
		}
	}
	if want := map[string]float64{maintenanceStarted: 1, maintenanceScheduled: 2}; !maps.Equal(got, want) {
		t.Errorf("%s = %v, want %v", metricCardsInMaintenance, got, want)
	}
}

// TestEarliestFutureMaintenance: the publisher wakes at the earliest date
// still to come of every pool, none when all have passed.
func TestEarliestFutureMaintenance(t *testing.T) {
	entry := func(d time.Duration) v1alpha1.CardMaintenance {
		return v1alpha1.CardMaintenance{Card: "c", From: metav1.NewTime(maintFrom.Add(d))}
	}
	gps := []v1alpha1.GPUPool{
		{Spec: v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{entry(-time.Hour), entry(3 * time.Hour)}}},
		{Spec: v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{entry(2 * time.Hour)}}},
	}
	if got := earliestFutureMaintenance(gps, maintFrom); !got.Equal(maintFrom.Add(2 * time.Hour)) {
		t.Errorf("earliest = %v, want %v", got, maintFrom.Add(2*time.Hour))
	}
	if got := earliestFutureMaintenance(gps, maintFrom.Add(4*time.Hour)); !got.IsZero() {
		t.Errorf("all passed: %v, want zero", got)
	}
}
