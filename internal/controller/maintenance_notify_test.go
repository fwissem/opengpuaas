package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/notify"
)

// TestMaintenanceEvents: the webhook events of a status write (decision
// 87): an entry new or moved is scheduled, a date passing is started, an
// entry gone from spec is cleared; a change of teams or counts sends
// nothing, and a card that leaves the inventory (or a pool whose inventory
// is gone) sends nothing, neither when it leaves nor when it comes back.
func TestMaintenanceEvents(t *testing.T) {
	const pool = "gpu-a.example.com"
	d1 := metav1.NewTime(time.Date(2026, time.December, 20, 8, 0, 0, 0, time.UTC))
	d2 := metav1.NewTime(d1.Add(24 * time.Hour))
	spec := func(es ...v1alpha1.CardMaintenance) []v1alpha1.CardMaintenance { return es }
	entry := func(card string, from metav1.Time) v1alpha1.CardMaintenance {
		return v1alpha1.CardMaintenance{Card: card, From: from}
	}
	st := func(card string, from metav1.Time, started bool, n int32, teams ...string) v1alpha1.CardMaintenanceStatus {
		return v1alpha1.CardMaintenanceStatus{Card: card, Node: "node-" + card, From: from, Started: started, Reservations: n, Teams: teams}
	}
	list := func(s ...v1alpha1.CardMaintenanceStatus) []v1alpha1.CardMaintenanceStatus { return s }
	show := func(es []notify.Event) string {
		var out string
		for _, e := range es {
			out += fmt.Sprintf("%s %s %s %s %d %v;", e.Kind, e.Card, e.Node, e.From.Format(time.RFC3339), e.Reservations, e.Teams)
		}
		return out
	}
	type write struct {
		spec          []v1alpha1.CardMaintenance
		before, after []v1alpha1.CardMaintenanceStatus
		want          string
	}
	for _, tc := range []struct {
		name   string
		writes []write
	}{
		{"new entry", []write{{spec(entry("A", d1)), nil, list(st("A", d1, false, 2, "t1", "t2")),
			"scheduled A node-A 2026-12-20T08:00:00Z 2 [t1 t2];"}}},
		{"new entry already past", []write{{spec(entry("A", d1)), nil, list(st("A", d1, true, 1, "t1")),
			"started A node-A 2026-12-20T08:00:00Z 1 [t1];"}}},
		{"date moved", []write{{spec(entry("A", d2)), list(st("A", d1, false, 1, "t1")), list(st("A", d2, false, 0)),
			"scheduled A node-A 2026-12-21T08:00:00Z 0 [];"}}},
		{"date passes", []write{{spec(entry("A", d1)), list(st("A", d1, false, 1, "t1")), list(st("A", d1, true, 1, "t1")),
			"started A node-A 2026-12-20T08:00:00Z 1 [t1];"}}},
		{"counts fill in, read from a cache behind the last write", []write{
			{spec(entry("A", d1)), nil, list(st("A", d1, false, 0)), "scheduled A node-A 2026-12-20T08:00:00Z 0 [];"},
			{spec(entry("A", d1)), nil, list(st("A", d1, false, 1, "t1")), ""},
			{spec(entry("A", d1)), list(st("A", d1, false, 0)), list(st("A", d1, false, 2, "t1", "t2")), ""},
		}},
		{"teams and count change", []write{{spec(entry("A", d1)), list(st("A", d1, false, 1, "t1")), list(st("A", d1, false, 3, "t1", "t2", "t3")), ""}}},
		{"nothing changes", []write{{spec(entry("A", d1)), list(st("A", d1, true, 1, "t1")), list(st("A", d1, true, 1, "t1")), ""}}},
		{"entry removed from spec", []write{{nil, list(st("A", d1, false, 2, "t1")), nil,
			"cleared A node-A 2026-12-20T08:00:00Z 2 [t1];"}}},
		{"one of two removed", []write{{spec(entry("B", d1)), list(st("A", d1, true, 0), st("B", d1, true, 0)), list(st("B", d1, true, 0)),
			"cleared A node-A 2026-12-20T08:00:00Z 0 [];"}}},
		{"card leaves the inventory, then comes back", []write{
			{spec(entry("A", d1)), list(st("A", d1, false, 1, "t1")), nil, ""},
			{spec(entry("A", d1)), nil, list(st("A", d1, false, 1, "t1")), ""},
		}},
		{"pool inventory gone, back after the date", []write{
			{spec(entry("A", d1), entry("B", d1)), list(st("A", d1, false, 1, "t1"), st("B", d1, false, 0)), nil, ""},
			{spec(entry("A", d1), entry("B", d1)), nil, list(st("A", d1, true, 1, "t1"), st("B", d1, true, 0)),
				"started A node-A 2026-12-20T08:00:00Z 1 [t1];started B node-B 2026-12-20T08:00:00Z 0 [];"},
		}},
		{"card away, then removed from spec", []write{
			{spec(entry("A", d1)), list(st("A", d1, false, 1, "t1")), nil, ""},
			{nil, nil, nil, "cleared A node-A 2026-12-20T08:00:00Z 1 [t1];"},
			{spec(entry("A", d1)), nil, list(st("A", d1, false, 0)), "scheduled A node-A 2026-12-20T08:00:00Z 0 [];"},
		}},
		{"card away, then moved", []write{
			{spec(entry("A", d1)), list(st("A", d1, false, 1, "t1")), nil, ""},
			{spec(entry("A", d2)), nil, nil, "cleared A node-A 2026-12-20T08:00:00Z 1 [t1];"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m maintenanceNotices
			for i, w := range tc.writes {
				if got := show(m.events(pool, w.spec, w.before, w.after)); got != w.want {
					t.Errorf("write %d: events %q, want %q", i, got, w.want)
				}
			}
			for _, e := range m.events(pool, nil, nil, nil) {
				if e.Pool != pool {
					t.Errorf("pool %q", e.Pool)
				}
			}
		})
	}
	// Two pools keep apart.
	var m maintenanceNotices
	m.events("p1", spec(entry("A", d1)), list(st("A", d1, false, 0)), nil)
	if got := show(m.events("p2", nil, nil, nil)); got != "" {
		t.Errorf("another pool's away card: %q", got)
	}
}

// TestSyncGPUPoolsSendsEachWarningOnce (M2): a reservation on the card in
// maintenance fills in the counts of status.maintenance pass after pass, and
// the next pass may read the GPUPool from a cache that has not seen the
// previous status write yet. The scheduled warning is still sent once, the
// started one once when the date passes, also around a pass that keeps the
// stored (stale) status; a new leader (a restart) reads the stored status
// and sends nothing it already shows.
func TestSyncGPUPoolsSendsEachWarningOnce(t *testing.T) {
	ctx := context.Background()
	const pool, card = "gpu-m2.example.com", "GPU-M2-0"
	now := time.Now().Truncate(time.Second)
	from := metav1.NewTime(now.Add(time.Hour))
	stale := v1alpha1.GPUPool{
		ObjectMeta: metav1.ObjectMeta{Name: pool, Generation: 2},
		Spec: v1alpha1.GPUPoolSpec{DeviceClassName: pool, Enabled: new(true), Default: new(false),
			Maintenance: []v1alpha1.CardMaintenance{{Card: card, From: from}}},
	}
	invs := map[string]*inventory.Pool{pool: {Name: pool, Cards: []inventory.Card{{
		ID: card, Attribute: card, Node: "node-m2", Members: []inventory.Device{{Name: "d0", Pool: "rp-m2"}},
	}}}}
	holder := func(name, team string) v1alpha1.GPUReservation {
		return v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns-" + team},
			Spec:       v1alpha1.GPUReservationSpec{Pool: pool},
			Status:     v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, Device: "d0", ResourcePool: "rp-m2", Team: team},
		}
	}
	var sent []string
	newPublisher := func() (*SizesPublisher, *patchCounter) {
		w := &patchCounter{}
		return &SizesPublisher{
			reader: emptyPools{}, writer: w, pools: []string{pool}, reservationsKnown: true,
			now:    func() time.Time { return now },
			notify: func(e notify.Event) { sent = append(sent, fmt.Sprintf("%s %d %s", e.Kind, e.Reservations, e.ID()[:8])) },
		}, w
	}
	pass := func(p *SizesPublisher, gp *v1alpha1.GPUPool, holders ...v1alpha1.GPUReservation) {
		t.Helper()
		p.reservations = holders
		if err := p.syncGPUPools(ctx, []v1alpha1.GPUPool{*gp.DeepCopy()}, invs, nil); err != nil {
			t.Fatal(err)
		}
	}
	kinds := func() []string {
		out := make([]string, 0, len(sent))
		for _, s := range sent {
			out = append(out, s[:strings.LastIndexByte(s, ' ')])
		}
		return out
	}

	p, w := newPublisher()
	pass(p, &stale)
	// The counts fill in; the cache still shows the status before the first write.
	pass(p, &stale, holder("r1", "t1"))
	pass(p, &stale, holder("r1", "t1"), holder("r2", "t2"))
	if w.patches != 3 {
		t.Fatalf("%d status writes, want 3 (each pass writes, from the stale cache)", w.patches)
	}
	if got := kinds(); !slices.Equal(got, []string{"scheduled 0"}) {
		t.Errorf("warnings sent %v, want one scheduled", sent)
	}

	// The date passes, still read from the stale cache: one started.
	now = from.Add(time.Minute)
	pass(p, &stale, holder("r1", "t1"))
	pass(p, &stale, holder("r1", "t1"))
	if got := kinds(); !slices.Equal(got, []string{"scheduled 0", "started 1"}) {
		t.Errorf("warnings sent %v, want scheduled then one started", sent)
	}

	// Passes that keep the stored status, here a stale one from before the
	// date: the pool protected (its inventory empty for a moment, the node
	// drained for the work), then the reservations not listed. They send
	// nothing, and the next pass does not send started again.
	behind := stale.DeepCopy()
	behind.Status.Maintenance = []v1alpha1.CardMaintenanceStatus{{Card: card, Node: "node-m2", From: from,
		Reservations: 2, Teams: []string{"t1", "t2"}, Namespaces: []string{"ns-t1", "ns-t2"}}}
	if err := p.syncGPUPools(ctx, []v1alpha1.GPUPool{*behind.DeepCopy()}, invs, map[string]bool{pool: true}); err != nil {
		t.Fatal(err)
	}
	p.reservationsKnown = false
	pass(p, behind)
	p.reservationsKnown = true
	pass(p, &stale, holder("r1", "t1"))
	if got := kinds(); !slices.Equal(got, []string{"scheduled 0", "started 1"}) {
		t.Errorf("warnings sent around passes that keep the stored status %v, want scheduled then one started", sent)
	}

	// A new leader reads the stored status, which shows the started entry:
	// nothing is sent again.
	stored := stale.DeepCopy()
	stored.Status.Maintenance = []v1alpha1.CardMaintenanceStatus{{Card: card, Node: "node-m2", From: from, Started: true,
		Reservations: 1, Teams: []string{"t1"}, Namespaces: []string{"ns-t1"}}}
	p2, _ := newPublisher()
	pass(p2, stored, holder("r1", "t1"))
	if got := kinds(); !slices.Equal(got, []string{"scheduled 0", "started 1"}) {
		t.Errorf("warnings sent after a restart %v, want nothing new", sent)
	}
}

// TestMaintenanceNoticeWhilePricesWait: a price that waits for its currency
// holds back no warning of a card maintenance, which has nothing to do with
// it; a status that was not written still sends none.
func TestMaintenanceNoticeWhilePricesWait(t *testing.T) {
	const pool, card = "gpu-m3.example.com", "GPU-M3-0"
	now := time.Now().Truncate(time.Second)
	invs := map[string]*inventory.Pool{pool: {Name: pool, Cards: []inventory.Card{{
		ID: card, Attribute: card, Node: "node-m3", Members: []inventory.Device{{Name: "d0", Pool: "rp-m3"}},
	}}}}
	for _, tc := range []struct {
		name   string
		known  bool  // the currency
		answer error // of the status write
		want   int
	}{
		{"the currency is known", true, nil, 1},
		{"a price waits", false, nil, 1},
		{"a price waits and the write fails", false, errors.New("connection reset"), 0},
		{"the write fails", true, errors.New("connection reset"), 0},
	} {
		s := &poolServer{pool: gpuPool(pool, "", 2), answer: tc.answer}
		s.pool.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(now.Add(-time.Hour)), CostPerGBHour: "1"}}
		s.pool.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: card, From: metav1.NewTime(now.Add(time.Hour))}}
		sent := 0
		p := &SizesPublisher{reader: emptyPools{}, writer: s, pools: []string{pool}, reservationsKnown: true,
			now: func() time.Time { return now }, notify: func(notify.Event) { sent++ },
			currency: func(context.Context) (string, bool) { return "EUR", tc.known }}
		for range 2 {
			if err := p.syncGPUPools(context.Background(), []v1alpha1.GPUPool{*s.pool.DeepCopy()}, invs, nil); (err == nil) != (tc.known && tc.answer == nil) {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
		if sent != tc.want {
			t.Errorf("%s: %d warnings, want %d", tc.name, sent, tc.want)
		}
	}
}
