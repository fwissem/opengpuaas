package portal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// offTheBus is observeServer whose first card reports Xid 79 and memory errors
// in its 8 newest slots, the last closed ago before now, and nothing else.
func offTheBus(t *testing.T, ago time.Duration) testServer {
	t.Helper()
	s := observeServer(t)
	putFigures(t, s, "pool-a", 0, ago, 30720, 73, 300, 62)
	putErrors(t, s, "pool-a", 0, 8, 79)
	f := s.kube.histories["opengpuaas/"+controller.CardHistoryName("pool-a", poolCards(t, s, "pool-a")[0].card.ID)].Spec.Fine
	for _, v := range [][]int32{f.MemoryMiB, f.UtilizationPercent, f.PowerWatts, f.TemperatureCelsius} {
		for i := len(v) - 8; i < len(v); i++ {
			v[i] = v1alpha1.NoReading
		}
	}
	return s
}

// TestObserveCardErrorsWithoutFigures: a card off the bus reports its errors
// and nothing else. They are of today and shown, on both pages and in the
// file; once their own slot is old, only when it was read.
func TestObserveCardErrorsWithoutFigures(t *testing.T) {
	t.Parallel()
	s := offTheBus(t, 3*time.Minute)
	path := cardPath(t, s, "pool-a", 0)
	containsAll(t, "the row", cardRowHTML(t, observe(t, s, "/admin/observe/cards"), path),
		"last read 43 min ago", "last error: 79", "8 uncorrected memory errors in 1 h")
	containsAll(t, "the card's page", observe(t, s, path),
		"last error: 79, first seen 43 min ago", "The node lost contact with the card.", "8 uncorrected memory errors in 1 h")
	wantCells(t, "the file", observeFile(t, s, "/admin/observe/cards.csv")[0],
		map[string]string{"last_xid": "79", "memory_errors": "8 uncorrected memory errors in 1 h", "compute_percent": ""})

	s = offTheBus(t, 30*time.Minute)
	if body := observe(t, s, path); strings.Contains(body, "last error: 79") || !strings.Contains(body, "last read 30 min ago") {
		t.Error("an error read 30 min ago is shown as today's, or not dated by its own slot")
	}
}

// TestObserveErrorsTile: the figure of a healthy card is short and its words
// are the note: "no Xid reported" is wider than a fifth of the page.
func TestObserveErrorsTile(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	putFigures(t, s, "pool-b", 0, 3*time.Minute, 40960, 88, 410, 70)
	body := observe(t, s, cardPath(t, s, "pool-b", 0))
	wantTiles(t, body, map[string]string{"Errors": "none"})
	containsAll(t, "the tile", body, `<dd class="tile-note">no Xid reported</dd>`)
}

// TestObserveProblemsOfATeam: a team's filter keeps the problems of the cards
// it holds and of their nodes, as on the Overview and the Cards page.
func TestObserveProblemsOfATeam(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	taintDevices(s.invr, driverB, "Lost", "gpu-0")
	putErrors(t, s, "pool-a", 1, 3, 48)    // card 2 of node-a, held by nobody
	s.invr.assignments[2].Status.Node = "" // team-c's, reserved before the field existed
	s.invr.assignments = append(s.invr.assignments, observedHold("team-y", "gone", "pool-b", "node-b", "gpu-9", "80Gi", s.clk.Now(), ""))
	s.srv.inventory.Expire()
	for team, want := range map[string][]string{
		"team-c": {"card 1", "The node is not ready"}, // holds the lost card of node-b
		"team-y": {"The node is not ready"},           // holds a device node-b publishes no more
		"team-a": {"Memory errors", "Xid 79", "A pod could not be stopped"},
		"team-b": {"Memory errors", "Xid 79"}, // another slice of the same card
		"team-z": nil,
	} {
		rows := problemRows(observe(t, s, problemsPath+"?team="+team))
		if len(rows) != len(want) {
			t.Errorf("%s: %d rows, want %d: %q", team, len(rows), len(want), rows)
			continue
		}
		all := strings.Join(rows, "\n")
		for _, w := range want {
			if !strings.Contains(all, w) {
				t.Errorf("%s: no row has %q: %q", team, w, rows)
			}
		}
	}
}

// TestObserveProblemsOfATeamWithoutANode: a card whose slice names no single
// node does not make every row without a node its team's.
func TestObserveProblemsOfATeamWithoutANode(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	last := &s.invr.slices[len(s.invr.slices)-1].Spec // node-b's, held by team-c
	last.NodeName, last.AllNodes = nil, ptr.To(true)
	s.kube.gpuPools[0].Status.Conditions = []metav1.Condition{{Type: v1alpha1.PoolConditionListed, Status: metav1.ConditionFalse, Reason: "NotListed"}}
	if rows := problemRows(observe(t, s, problemsPath)); len(rows) != 1 {
		t.Fatalf("%q, want the pool's row alone", rows)
	}
	if rows := problemRows(observe(t, s, problemsPath+"?team=team-c")); len(rows) != 0 {
		t.Errorf("team-c gets the row of another pool: %q", rows)
	}
}

// TestObserveProblemsFilterKeepsMissingFigures: that a card gives no figure is
// a problem when others do, also where the filter leaves these out. The page
// still reads 64 histories at most, and no others when the cards chosen give
// figures.
func TestObserveProblemsFilterKeepsMissingFigures(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	now := s.clk.Now()
	s.kube.nodes = []corev1.Node{wholeNode("node-a", corev1.ConditionTrue, now), wholeNode("node-b", corev1.ConditionTrue, now)}
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putFigures(t, s, "pool-a", 1, 3*time.Minute, 30720, 73, 300, 62)
	for _, q := range []string{"", "?node=node-b", "?pool=pool-b", "?team=team-c"} {
		rows := problemRows(observe(t, s, problemsPath+q))
		if len(rows) != 1 || !strings.Contains(rows[0], "DCGM figures are missing") || !strings.Contains(rows[0], "node-b") {
			t.Errorf("%q: %q, want the missing figures of node-b", q, rows)
		}
	}
	before := len(s.kube.historyGets)
	observe(t, s, problemsPath+"?node=node-a")
	if n := len(s.kube.historyGets) - before; n != 2 {
		t.Errorf("%d histories read for a node with figures, want its 2", n)
	}
	m := manyCards(t, 90)
	observe(t, m, problemsPath+"?node=node-001")
	if n := len(m.kube.historyGets); n != observeCardsPerPage {
		t.Errorf("%d histories read, want %d", n, observeCardsPerPage)
	}
}

// TestObserveProblemsInputs: the page hands over the pools' conditions, the
// nodes' resources and the dates of statuses and events; it marks what only an
// event says, colours each level and links the card of the row's own pool.
func TestObserveProblemsInputs(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	now := s.clk.Now()
	node := wholeNode("node-a", corev1.ConditionTrue, now)
	node.Status.Allocatable = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("2")}
	s.kube.nodes = []corev1.Node{node, wholeNode("node-b", corev1.ConditionTrue, now)}
	gp := &s.kube.gpuPools[0]
	gp.UID = "uid-pool-a"
	gp.Status.Conditions = []metav1.Condition{{Type: v1alpha1.PoolConditionListed, Status: metav1.ConditionFalse, Reason: "NotListed",
		LastTransitionTime: metav1.NewTime(now.Add(-26 * time.Hour))}}
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putFigures(t, s, "pool-a", 1, 3*time.Minute, 30720, 73, 300, 62)
	putFigures(t, s, "pool-b", 0, 3*time.Minute, 30720, 73, 300, 62)
	putErrors(t, s, "pool-b", 0, 3, 79)
	const billing = "BillingHoldNotRecorded"
	s.kube.events = append(s.kube.events, controllerWarning("default", kindGPUPool, "pool-a", "uid-pool-a", "MaintenanceWebhookFailed", now.Add(-50*time.Minute)),
		controllerWarning("opengpuaas", kindGPUUsageRecord, "rec-1", "", billing, now.Add(-40*time.Minute)),
		controllerWarning("opengpuaas", kindGPUUsageRecord, "rec-1", "", billing, now.Add(-39*time.Minute)),
		controllerWarning("opengpuaas", kindGPUUsageRecord, "rec-2", "", billing, now.Add(-38*time.Minute)))
	body := observe(t, s, problemsPath)
	row := func(reason string) string {
		for _, r := range problemRowPattern.FindAllString(body, -1) {
			if strings.Contains(r, "<code>"+reason+"</code>") {
				return r
			}
		}
		t.Errorf("no row of %s: %q", reason, problemRows(body))
		return ""
	}
	since := func(ago time.Duration) string { return now.Add(-ago).UTC().Format("2006-01-02T15:04") }
	containsAll(t, "the pool's row", row("NotListed"), since(26*time.Hour))
	containsAll(t, "the node's row", row("DevicePluginGPUs"), "node node-a", "label-orange")
	containsAll(t, "the pool's event", row("MaintenanceWebhookFailed"), since(50*time.Minute), "from an event")
	containsAll(t, "the billing records", row(billing), since(40*time.Minute), "from an event", "a billing record", "(2 records)", "label-red")
	containsAll(t, "the card's row", row(problemXidReported), `href="`+cardPath(t, s, "pool-b", 0)+`"`, "label-red")
	if strings.Contains(row(billing), "whole fleet") || strings.Contains(row("DevicePluginGPUs"), "from an event") {
		t.Error("a row says the wrong place or source")
	}
}

// TestObserveProblemsOfTheWholeFleet: the activity source is no card's.
func TestObserveProblemsOfTheWholeFleet(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	for i := range s.invr.assignments {
		s.invr.assignments[i].Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionUnknown,
			Reason: v1alpha1.ReasonSourceUnavailable, LastTransitionTime: metav1.NewTime(s.clk.Now())}}
	}
	containsAll(t, "a source that is down", observe(t, s, problemsPath+"?node=node-b"), "the whole fleet")
}

// TestObserveFilesSayWhatTheTableSays: a planned maintenance, a whole card,
// the slices' team beside their namespace, and a node leaving OpenGPUaaS.
func TestObserveFilesSayWhatTheTableSays(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.invr.assignments[0].Status.Team = "crew-a" // a team is not its namespace
	gp := gpuPool("pool-a", true, "20Gi")
	gp.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-1", From: metav1.NewTime(s.clk.Now().Add(48 * time.Hour))}}
	s.invr.gpuPools = []v1alpha1.GPUPool{gp}
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	outside(s, "node-c", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-c", Phase: v1alpha1.NodePhaseDraining, Reservations: 1})
	s.invr.assignments = append(s.invr.assignments, observedHold("team-d", "left", "pool-b", "node-c", "gpu-9", "80Gi", s.clk.Now(), ""))
	s.srv.inventory.Expire()

	cards := observeFile(t, s, "/admin/observe/cards.csv")
	wantCells(t, "the MIG card", cards[0], map[string]string{"in_slices": "yes", "last_change": "no change in 1 h", "health": "Healthy"})
	wantCells(t, "the whole card", cards[2], map[string]string{"in_slices": "no"})
	if h := cards[1]["health"]; !strings.HasPrefix(h, "Healthy, maintenance from ") {
		t.Errorf("a planned maintenance: %q", h)
	}
	wantCells(t, "the slice", observeFile(t, s, cardPath(t, s, "pool-a", 0)+"/slices.csv")[0],
		map[string]string{"team": "crew-a", "namespace": "team-a", "reservation": "train"})
	node := observeFile(t, s, "/admin/observe/outside.csv")[0]
	wantCells(t, "the node leaving", node, map[string]string{"reservations_left": "team-d/left", "figures": "not measured outside OpenGPUaaS"})
	if !strings.HasPrefix(node["state"], "Leaving OpenGPUaaS") {
		t.Errorf("the state of the node leaving: %q", node["state"])
	}
	if rec := s.do(http.MethodGet, "/admin/observe", "root"); !strings.Contains(rec.Body.String(), "not measured outside OpenGPUaaS") {
		t.Error("the page and the file say something else of the node's figures")
	}
}
