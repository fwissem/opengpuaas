package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

// TestMaintenanceEndFromReserved (decision 85): with durations counted from
// Reserved a request that never held ends at its placement + duration; one
// that held keeps its stored expiry; without the setting, its expiry.
func TestMaintenanceEndFromReserved(t *testing.T) {
	now := maintFrom.Add(-10 * time.Hour)
	expiry := metav1.NewTime(now.Add(-time.Hour))
	ga := &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Duration: &metav1.Duration{Duration: 8 * time.Hour}},
		Status: v1alpha1.GPUReservationStatus{ExpiresAt: &expiry}}
	if got := maintenanceEnd(ga, false, now); !got.Equal(expiry.Time) {
		t.Errorf("setting off: %s, want the expiry %s", got, expiry.Time)
	}
	if got := maintenanceEnd(ga, true, now); !got.Equal(now.Add(8 * time.Hour)) {
		t.Errorf("never held: %s, want now + 8h", got)
	}
	ga.Status.Device = "gpu-0"
	if got := maintenanceEnd(ga, true, now); !got.Equal(expiry.Time) {
		t.Errorf("held before: %s, want the expiry %s", got, expiry.Time)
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
	if got, want := maintenanceMessage(ga, m, false), "its card GPU-1 is in maintenance from 2026-12-12T10:00:00Z; "+
		"the reservation keeps running until 2026-12-15T10:00:00Z; release it before then or reserve again on another card"; got != want {
		t.Errorf("scheduled\n got %q\nwant %q", got, want)
	}
	if got, want := maintenanceMessage(ga, m, true), "its card GPU-1 has been in maintenance since 2026-12-12T10:00:00Z "+
		"and the reservation is still running; the administrator has been told"; got != want {
		t.Errorf("in progress\n got %q\nwant %q", got, want)
	}
	// A renamed device is no new message, so no new event.
	renamed := maintReservation(maintFrom.Add(72 * time.Hour))
	renamed.Status.ReadableDevice = "another name"
	if maintenanceMessage(renamed, m, false) != maintenanceMessage(ga, m, false) {
		t.Error("the message depends on the device's readable name")
	}
	if got, want := maintenanceBlocker(m), "card GPU-1 is in maintenance from 2026-12-12T10:00:00Z"; got != want {
		t.Errorf("blocker %q, want %q", got, want)
	}
	for _, tt := range []struct {
		name  string
		m     *cardMaintenance
		known bool
		want  string
	}{
		{"none", nil, true, ""},
		{"in maintenance", m, true, maintenanceBlocker(m)},
		{"not known", nil, false, maintenanceUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := maintenanceHold(tt.m, tt.known); got != tt.want {
				t.Errorf("maintenanceHold = %q, want %q", got, tt.want)
			}
		})
	}
}

// maintClient serves maintenanceOf's reads: the GPUPool, the claim (or
// claimErr) and the slices (or listErr).
type maintClient struct {
	client.Client
	pool     *v1alpha1.GPUPool
	claim    *resourcev1.ResourceClaim
	claimErr error
	slices   []resourcev1.ResourceSlice
	listErr  error
}

func (c maintClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *v1alpha1.GPUPool:
		*o = *c.pool
		return nil
	case *resourcev1.ResourceClaim:
		if c.claimErr != nil {
			return c.claimErr
		}
		*o = *c.claim
		return nil
	}
	return fmt.Errorf("unexpected get of %T %s", obj, key)
}

func (c maintClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if c.listErr != nil {
		return c.listErr
	}
	if l, ok := list.(*resourcev1.ResourceSliceList); ok {
		l.Items = c.slices
		return nil
	}
	return fmt.Errorf("unexpected list of %T", list)
}

// TestMaintenanceOf: the card of a reserved device is matched against the
// pool's entries. While it cannot be told (claim gone or not allocated, the
// resource pool being republished) known is false; a failed read is an
// error, wrapped; with no entry nothing is read past the GPUPool.
func TestMaintenanceOf(t *testing.T) {
	entry := []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(maintFrom)}}
	pool := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Spec: v1alpha1.GPUPoolSpec{Maintenance: entry}}
	dev := resourcev1.Device{Name: "gpu-0-p0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": {StringValue: ptr.To("GPU-0")}},
		Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("40Gi")}}}
	slice := func(count int64) []resourcev1.ResourceSlice {
		return []resourcev1.ResourceSlice{{Spec: resourcev1.ResourceSliceSpec{Driver: "a",
			Pool: resourcev1.ResourcePool{Name: "n1", Generation: 1, ResourceSliceCount: count}, Devices: []resourcev1.Device{dev}}}}
	}
	allocated := &resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: "a", Pool: "n1", Device: "gpu-0-p0"}}},
	}}}
	gvr := resourcev1.Resource("resourceclaims")
	tests := []struct {
		name      string
		c         maintClient
		wantM     bool
		wantKnown bool
		wantErr   string
	}{
		{"in maintenance", maintClient{pool: pool, claim: allocated, slices: slice(1)}, true, true, ""},
		{"no entry", maintClient{pool: &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}}}, false, true, ""},
		{"claim not in the cache", maintClient{pool: pool, claimErr: apierrors.NewNotFound(gvr, "r-gpu")}, false, false, ""},
		{"claim not allocated", maintClient{pool: pool, claim: &resourcev1.ResourceClaim{}}, false, false, ""},
		{"resource pool being republished", maintClient{pool: pool, claim: allocated, slices: slice(2)}, false, false, ""},
		{"claim unreadable", maintClient{pool: pool, claimErr: errors.New("connection refused")}, false, false, "get claim r-gpu: connection refused"},
		{"slices unreadable", maintClient{pool: pool, claim: allocated, listErr: errors.New("connection refused")}, false, false, "list resource slices"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &GPUReservationReconciler{client: tt.c, cfg: Config{CardAttribute: "uuid"}}
			ga := maintReservation(maintFrom.Add(time.Hour))
			ga.Spec.Pool, ga.Status.ClaimName = "p", "r-gpu"
			ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue}}
			m, known, err := r.maintenanceOf(context.Background(), ga)
			if (m != nil) != tt.wantM || known != tt.wantKnown || (err == nil) != (tt.wantErr == "") ||
				(err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("maintenanceOf = %v, %v, %v; want maintenance %v, known %v, error %q", m, known, err, tt.wantM, tt.wantKnown, tt.wantErr)
			}
		})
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
	// As place rules the excluded cards out of a whole-card claim.
	claim := buildWholeCardClaim(ga, "pool-c", driver, "type", mem)
	claim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression += ExclusionSelector(driver, attr, excl.Cards)
	if want := buildWholeCardClaim(ga, "pool-c", driver, "type", mem); claimMismatch(claim, want, driver, attr) != "" {
		t.Errorf("claimMismatch = %q, want the excluding claim kept", claimMismatch(claim, want, driver, attr))
	}
	if why := unsafeUnderMarking(buildWholeCardClaim(ga, "pool-c", driver, "type", mem), excl, claimText(driver, "type", mem, true), driver, attr); !strings.Contains(why, "GPU-1") {
		t.Errorf("a whole-card claim made before the entry: why %q, want it made again", why)
	}
	if why := unsafeUnderMarking(claim, excl, claimText(driver, "type", mem, true), driver, attr); why != "" {
		t.Errorf("the excluding claim: why %q, want kept", why)
	}
}

// TestNoCapacityMessageMaintenance: a request that cannot fit only because
// of maintenance is told when a shorter one could use the card.
func TestNoCapacityMessageMaintenance(t *testing.T) {
	offers := func(size string) []inventory.Size {
		return []inventory.Size{{Memory: resource.MustParse(size), Total: 2}}
	}
	earlier := maintFrom.Add(-time.Hour)
	pool := &inventory.Pool{Name: "p", Sizes: []inventory.Size{{Memory: resource.MustParse("40Gi"), Total: 4, Maintenance: 2}},
		Cards: []inventory.Card{
			{ID: "a", Maintenance: &maintFrom, Withdrawn: true, Sizes: offers("40Gi")},
			{ID: "b", Maintenance: ptrTime(maintFrom.Add(time.Hour)), Withdrawn: true, Sizes: offers("40Gi")},
			// Earlier, but it offers no 40Gi device: not its date.
			{ID: "c", Maintenance: &earlier, Withdrawn: true, Sizes: offers("80Gi")},
		}}
	got := noCapacityMessage(pool, resource.MustParse("40Gi"))
	want := "Pool p is full, contact the administrator. No free 40Gi device in pool p (2 of 4 in use, 2 in maintenance); " +
		"the reservation waits for a release; 2 free 40Gi devices are on cards in maintenance from 2026-12-12T10:00:00Z: " +
		"a reservation ending before then can use them"
	if got != want {
		t.Errorf("message\n got %q\nwant %q", got, want)
	}
	pool.Sizes[0].Maintenance, pool.Sizes[0].Total = 1, 3
	if got, want := noCapacityMessage(pool, resource.MustParse("40Gi")),
		"; 1 free 40Gi device is on a card in maintenance from 2026-12-12T10:00:00Z: a reservation ending before then can use it"; !strings.HasSuffix(got, want) {
		t.Errorf("message %q, want it to end with %q", got, want)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

// TestWakeAtMaintenance: the publisher wakes just after the next date, at
// most one resync away (each publish arms it again): a date centuries ahead
// must not overflow the wait into a negative one that fires at once.
func TestWakeAtMaintenance(t *testing.T) {
	entry := func(at time.Time) []v1alpha1.GPUPool {
		return []v1alpha1.GPUPool{{Spec: v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{{Card: "c", From: metav1.NewTime(at)}}}}}
	}
	for _, tt := range []struct {
		name string
		at   time.Time
		want time.Duration
	}{
		{"in five minutes", maintFrom.Add(5 * time.Minute), 5*time.Minute + time.Second},
		{"in a day", maintFrom.Add(24 * time.Hour), 10*time.Minute + time.Second},
		{"in year 2400", time.Date(2400, time.January, 1, 0, 0, 0, 0, time.UTC), 10*time.Minute + time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got time.Duration
			p := &SizesPublisher{now: func() time.Time { return maintFrom }, resync: 10 * time.Minute,
				armGrace: func(d time.Duration, _ func()) func() { got = d; return func() {} }}
			p.wakeAtMaintenance(entry(tt.at))
			if got != tt.want {
				t.Errorf("wake in %v, want %v", got, tt.want)
			}
		})
	}
}

// TestMarkingTooLargeNamesMaintenanceCards: cards in maintenance are counted
// apart from those reserved for whole-card use, and the message names them.
func TestMarkingTooLargeNamesMaintenanceCards(t *testing.T) {
	size := []inventory.Size{{Memory: resource.MustParse("20Gi"), Total: 1}}
	pool := &inventory.Pool{Cards: []inventory.Card{
		{Attribute: "A", FullCardOnly: true, FullSize: resource.MustParse("80Gi"), Sizes: size},
		{Attribute: "B", Health: inventory.HealthOffBus, Withdrawn: true, Sizes: size},
		{Attribute: "C", Withdrawn: true, Sizes: size},
		{Attribute: "D", Withdrawn: true, Sizes: size},
	}}
	reserved, unhealthy := excludedCounts(pool, resource.MustParse("20Gi"))
	if away := maintenanceExcluded(pool, resource.MustParse("20Gi")); reserved != 1 || unhealthy != 1 || away != 2 {
		t.Errorf("counts reserved %d, unhealthy %d, maintenance %d; want 1, 1, 2", reserved, unhealthy, away)
	}
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4)}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	r.markingTooLarge(ga, "p", 1, 1, 2, 0)
	want := "pool p has too many cards to rule out in one claim selector: 1 reserved for whole-card use, 1 unhealthy and 2 in maintenance; " +
		"shorten the whole-card list, have the unhealthy cards repaired or clear maintenance entries"
	if c := reservedCondition(ga); c == nil || c.Message != want {
		t.Errorf("condition %+v, want %q", c, want)
	}
}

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
