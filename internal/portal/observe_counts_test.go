package portal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// What the Overview counts, and what it says when a number leaves something
// out (observe.go).

// TestObserveTeamFilterCountsTheTeam: with a team chosen, the slices of the
// other teams on its cards are in no number.
func TestObserveTeamFilterCountsTheTeam(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	body := observe(t, s, "/admin/observe?team=team-a")
	wantTiles(t, body, map[string]string{"Free": "1", "Reserved": "1", "In use": "1", "Idle": "0"})
	containsAll(t, "the tiles", body, "on the cards of team-a", "held by team-a")
	wantTiles(t, observe(t, s, "/admin/observe?team=team-b"), map[string]string{"Reserved": "1", "In use": "0", "Idle": "1"})
	// A slice held by nobody known is not the team's.
	s = observeServer(t)
	s.invr.assignments[1].Status.ResourcePool = ""
	wantTiles(t, observe(t, s, "/admin/observe?team=team-a"), map[string]string{"Reserved": "1", "In use": "1"})
}

// TestObserveFreeBeforeMaintenance: a free slice of a card with a maintenance
// date is counted apart, as Free GPUs does; once the maintenance has started
// it is not free at all.
func TestObserveFreeBeforeMaintenance(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		from  time.Duration
		notes []string
	}{{time.Hour, []string{"1 more until "}}, {-time.Hour, []string{"1 in maintenance", "1 free slice not available"}}} {
		s := observeServer(t)
		gp := gpuPool("pool-a", true, "20Gi")
		gp.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-1", From: metav1.NewTime(s.clk.Now().Add(tt.from))}}
		s.invr.gpuPools = []v1alpha1.GPUPool{gp}
		body := observe(t, s, "/admin/observe")
		wantTiles(t, body, map[string]string{"Free": "1"})
		containsAll(t, "maintenance in "+tt.from.String(), body, tt.notes...)
	}
}

// TestObservePoolsClosed: free slices nobody can reserve are not passed off
// as free: the page names the pool that is switched off, or closed by its MIG
// mode, and says when the settings of the pools are not known.
func TestObservePoolsClosed(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", false, "20Gi")}
	containsAll(t, "switched off", observe(t, s, "/admin/observe"), "SIM-A 80"+nbsp+"GB is switched off: its free slices take no new reservation.")
	// The note is that pool's: it is not on the figures of another.
	if strings.Contains(observe(t, s, "/admin/observe?pool=pool-b"), "is switched off") {
		t.Error("the note of a pool is shown with another pool chosen")
	}
	containsAll(t, "its own filter", observe(t, s, "/admin/observe?pool=pool-a"), "is switched off")

	s = observeServer(t)
	gp := gpuPool("pool-a", true, "20Gi")
	gp.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionMIGModeMismatch, Status: metav1.ConditionTrue, Reason: "Mismatch", Message: "words of pool-a"}}
	s.invr.gpuPools = []v1alpha1.GPUPool{gp}
	containsAll(t, "MIG mismatch", observe(t, s, "/admin/observe"), "SIM-A 80"+nbsp+"GB is closed to new reservations: its driver is not in the MIG mode set for it.")

	s = observeServer(t)
	s.invr.poolsErr = errTest
	containsAll(t, "pools unreadable", observe(t, s, "/admin/observe"),
		"The settings of the pools cannot be read now: maintenance and cards kept for whole-card use are not in these figures.")
}

// TestObserveLostDevices: a reservation whose device or node is published no
// more does not leave the numbers silently.
func TestObserveLostDevices(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.invr.slices[0].Spec.Devices = s.invr.slices[0].Spec.Devices[1:]
	containsAll(t, "a slice gone", observe(t, s, "/admin/observe"),
		"In the whole cluster, 1 reservation holds a GPU the driver no longer publishes: it is not in these figures.")
	s = observeServer(t)
	s.invr.slices = s.invr.slices[1:]
	containsAll(t, "a node gone", observe(t, s, "/admin/observe"),
		"In the whole cluster, 2 reservations hold a GPU the driver no longer publishes: it is not in these figures.")
	// One card of a reservation of two is gone, the other still counts.
	s = newWriteServer(t)
	s.invr.slices = staticSlices(true)
	s.invr.slices[0].Spec.Devices = s.invr.slices[0].Spec.Devices[:1]
	two := observedHold("team-a", "pair", "pool-a", "node-a", "gpu-0", "80Gi", s.clk.Now(), metav1.ConditionFalse)
	two.Status.Devices = []string{"gpu-0", "gpu-1"}
	s.invr.assignments = []v1alpha1.GPUReservation{two}
	body := observe(t, s, "/admin/observe")
	wantTiles(t, body, map[string]string{"Reserved": "1"})
	containsAll(t, "a card of two gone", body, "1 reservation holds a GPU the driver no longer publishes")
	// A node that left on purpose is no loss.
	s = observeServer(t)
	outside(s, "node-b", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseDraining, Reservations: 1})
	if strings.Contains(observe(t, s, "/admin/observe"), "no longer publishes") {
		t.Error("the reservations of a node leaving are called lost")
	}
}

// TestObserveNodeComingBack: a node coming back whose cards are published
// already is counted, and its line says so.
func TestObserveNodeComingBack(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	published(s, "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseReturning, GPUPods: 2})
	wantTiles(t, observe(t, s, "/admin/observe"), map[string]string{"Reserved": "3"})
	out := section(t, s.do(http.MethodGet, "/admin/observe", "root").Body.String(), "outside")
	containsAll(t, "the node", out, "Coming back - waiting for 2 pods to stop", "1 GPU", "its cards are in the figures")
	if strings.Contains(out, "not known") || strings.Contains(out, "not measured outside") {
		t.Error("a node whose cards are counted reads as not known")
	}
	// The team chosen holds only a device of the node that is published no
	// more: the node is on its line, and none of its cards is in the figures.
	s = observeServer(t)
	published(s, "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseReturning})
	s.invr.assignments = append(s.invr.assignments,
		observedHold("team-z", "gone", "pool-b", "node-b", "gpu-9", "80Gi", s.clk.Now(), metav1.ConditionFalse))
	page := s.do(http.MethodGet, "/admin/observe?team=team-z", "root").Body.String()
	wantTiles(t, page, map[string]string{"Reserved": "0"})
	out = section(t, page, "outside")
	containsAll(t, "the node, its cards filtered out", out, "node-b", "1 GPU", "not in the figures: the filters leave its cards out")
	if strings.Contains(out, "its cards are in the figures") || strings.Contains(out, "no data: not in the figures") {
		t.Error("cards the filters leave out are said to be counted, or to give no data")
	}
}

// TestObserveWords: the smaller cases of the words beside the numbers.
func TestObserveWords(t *testing.T) {
	t.Parallel()
	// The measuring stopped after it had worked.
	s := observeServer(t)
	for i := range s.invr.assignments {
		a := &s.invr.assignments[i]
		a.Status.Conditions = a.Status.Conditions[:1]
		withUsage(a, v1alpha1.GPUReservationUsage{}, metav1.ConditionUnknown)
	}
	body := observe(t, s, "/admin/observe")
	wantTiles(t, body, map[string]string{"In use": "no data", "Idle": "no data"})
	containsAll(t, "measuring stopped", body, "not measured now")
	// The filter names a node that is only outside.
	s = observeServer(t)
	outside(s, "node-b", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged})
	for _, p := range []string{"/admin/observe", "/admin/observe/cards"} {
		containsAll(t, p, observe(t, s, p+"?node=node-b"), "No card of a pool matches the filters", "The matching nodes outside OpenGPUaaS are below.")
	}
	// A pool filter leaves out the nodes that are in no pool.
	if strings.Contains(observe(t, s, "/admin/observe?pool=pool-b"), "Nodes outside OpenGPUaaS") {
		t.Error("a node outside is shown under a pool")
	}
	// A class that cannot be evaluated.
	s = observeServer(t)
	s.invr.classes["pool-b"].Spec.Selectors = []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: "((("}}}
	containsAll(t, "the class", observe(t, s, "/admin/observe"), "GPU pool 2 is not in these figures: its device class cannot be evaluated.")
	// A label writes a product name with dashes.
	if !sameModel("SIM A 80GB", "SIM-A-80GB") || sameModel("SIM-A", "SIM-B") {
		t.Error("sameModel does not match a label with its product name")
	}
}

// TestObserveOnDemandCounts: on Dynamic MIG the devices overlap: the free
// part is memory still to cut, never a number of devices, and the models say
// so.
func TestObserveOnDemandCounts(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t) // three cards of 80 GB, four slices of 20 GB held
	body := strings.ReplaceAll(observe(t, s, "/admin/observe"), nbsp, " ")
	wantTiles(t, body, map[string]string{"Free": "160 GB", "Reserved": "4"})
	containsAll(t, "the models", body, "to cut on demand", "2 cards cut on demand", "1 card cut on demand")
	// Beside a pool of fixed slices, both are said.
	s = newWriteServer(t)
	s.invr.slices = append(staticSlices(true), partitionedCards(driverB, "node-b", modelB, 1)...)
	s.invr.assignments = nil
	body = strings.ReplaceAll(observe(t, s, "/admin/observe"), nbsp, " ")
	wantTiles(t, body, map[string]string{"Free": "2"})
	containsAll(t, "both kinds", body, "and 80 GB to cut on demand")
	// A maintenance date and a team are said here too.
	s = newWriteServer(t)
	s.invr.gpuPools[0].Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(s.clk.Now().Add(time.Hour))}}
	s.invr.assignments[0].Status.Team = "team-a"
	body = strings.ReplaceAll(observe(t, s, "/admin/observe?team=team-a"), nbsp, " ")
	containsAll(t, "maintenance on demand", body, "to cut on demand on the cards of team-a", "60 GB of it on cards with a maintenance date")
}

// TestObserveHolders: who holds a device: every card of a reservation of
// several, a reservation older than status.resourcePool by its card, and a
// device held by one that names no card.
func TestObserveHolders(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.invr.slices = staticSlices(true)
	two := observedHold("team-a", "pair", "pool-a", "node-a", "gpu-0", "80Gi", s.clk.Now(), metav1.ConditionFalse)
	two.Status.Devices = []string{"gpu-0", "gpu-1"}
	s.invr.assignments = []v1alpha1.GPUReservation{two}
	wantTiles(t, observe(t, s, "/admin/observe"), map[string]string{"Free": "0", "Reserved": "2", "In use": "2"})
	containsAll(t, "the second card", cardRowHTML(t, observe(t, s, "/admin/observe/cards"), cardPath(t, s, "pool-a", 1)), "team-a/pair")

	s = observeServer(t)
	old := &s.invr.assignments[0]
	old.Status.ResourcePool, old.Status.Card = "", "GPU-0"
	containsAll(t, "by its card", cardRowHTML(t, observe(t, s, "/admin/observe/cards"), cardPath(t, s, "pool-a", 0)), "team-a/train")

	s = observeServer(t)
	s.invr.assignments[0].Status.ResourcePool = ""
	wantTiles(t, observe(t, s, "/admin/observe"), map[string]string{"Reserved": "3"})
	containsAll(t, "no card named", observe(t, s, cardPath(t, s, "pool-a", 0)), "its reservation does not name this card")
}

// TestObserveHeldBack: a driver that publishes several devices on a card with
// neither counters nor a MIG type: on a card kept for whole-card use the
// smaller ones are held back, and the rows and the number say what the bar
// says.
func TestObserveHeldBack(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.invr.slices[0].Spec.Devices = []resourcev1.Device{dev("SIM-A-80GB", "p-0", "20Gi", "GPU-0"),
		dev("SIM-A-80GB", "p-1", "20Gi", "GPU-0"), dev("SIM-A-80GB", "p-2", "80Gi", "GPU-0")}
	s.invr.assignments = nil
	s.invr.gpuPools = []v1alpha1.GPUPool{reserving(gpuPool("pool-a", true, "20Gi", "80Gi"), "GPU-0")}
	containsAll(t, "the tile", observe(t, s, "/admin/observe"), "2 held back for whole cards")
	slices := slicesOf(t, s, cardPath(t, s, "pool-a", 0))
	if bar, rows := strings.Count(slices, "held for a whole card</li>"), strings.Count(slices, "Held back for a whole card"); bar != 2 || rows != 2 {
		t.Errorf("the bar holds back %d devices, the rows %d, want 2 and 2", bar, rows)
	}
}

// TestObserveKeptWhole: the memory still to cut on a card kept for whole-card
// use takes no slice, and the page says how much that is.
func TestObserveKeptWhole(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t) // card GPU-1 is kept, 40 GB of it free
	containsAll(t, "the tile", strings.ReplaceAll(observe(t, s, "/admin/observe"), nbsp, " "), "40 GB of it on cards kept for whole-card use")
	s.invr.gpuPools[0].Spec.WholeCardOnlyCards = nil
	s.srv.inventory.Expire()
	if strings.Contains(observe(t, s, "/admin/observe"), "kept for whole-card use") {
		t.Error("the note stays without a card kept")
	}
}
