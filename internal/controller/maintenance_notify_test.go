package controller

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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
