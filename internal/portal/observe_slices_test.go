package portal

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// The figures, states and read bounds of a card's slices (observe_cards.go).

// slicesOf is the slices section of a card's page.
func slicesOf(t *testing.T, s testServer, path string) string {
	t.Helper()
	return strings.ReplaceAll(section(t, s.do(http.MethodGet, path, "root").Body.String(), "slices"), nbsp, " ")
}

// TestObserveDynamicCard: a card cut on demand is a card in slices, though
// the driver could still give it whole: each slice has its own figures, and
// the card's are said to be its slices'. Held whole, the figures are the
// card's.
func TestObserveDynamicCard(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := s.clk.Now()
	a := observedHold("team-a", "train", "pool-a", "node-a", "card-0-part-0", "20Gi", now, metav1.ConditionFalse)
	b := observedHold("team-b", "notebook", "pool-a", "node-a", "card-0-part-1", "20Gi", now, metav1.ConditionTrue)
	w := observedHold("team-c", "all", "pool-a", "node-a", "card-1-full", "80Gi", now, metav1.ConditionFalse)
	s.invr.assignments = []v1alpha1.GPUReservation{a, b, w}
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putFigures(t, s, "pool-a", 1, 3*time.Minute, 61440, 95, 390, 75)
	putSliceFigures(s, a, 18432, 71)
	putSliceFigures(s, b, 12288, 0)
	slices := slicesOf(t, s, cardPath(t, s, "pool-a", 0))
	containsAll(t, "the slices", slices, "<h2>Slices</h2>", "71 %", "18 GB", "0 %", "12 GB", "40 GB not cut yet")
	if strings.Contains(slices, "73 %") || strings.Contains(slices, "30 GB") {
		t.Error("a slice shows the card's figures")
	}
	rows := observe(t, s, "/admin/observe/cards")
	containsAll(t, "the row", cardRowHTML(t, rows, cardPath(t, s, "pool-a", 0)), "busiest slice", "all slices")
	if whole := cardRowHTML(t, rows, cardPath(t, s, "pool-a", 1)); strings.Contains(whole, "busiest slice") || !strings.Contains(whole, "95 %") {
		t.Error("a card held whole reads as slices")
	}
	wantTiles(t, observe(t, s, cardPath(t, s, "pool-a", 1)), map[string]string{"Compute": "95" + " %", "Memory used": "60 GB"})
	// Nobody on it: no row, all of it still to cut.
	s.invr.assignments = nil
	s.srv.inventory.Expire()
	free := slicesOf(t, s, cardPath(t, s, "pool-a", 0))
	if !strings.Contains(free, "80 GB not cut yet") || strings.Contains(free, "<tbody>") {
		t.Errorf("a free card cut on demand:\n%s", free)
	}
}

// TestObservePartialDynamicCard: when the pool's class leaves out the whole
// GPU, the card's full size is only its largest slice: held, that slice is
// still a slice, and its neighbour never shows the card's figures.
func TestObservePartialDynamicCard(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := s.clk.Now()
	s.invr.slices = partitionedCards(driverA, "node-a", "SIM-A-80GB", 1)
	largest := &s.invr.slices[1].Spec.Devices[4]
	largest.Capacity["memory"] = resourcev1.DeviceCapacity{Value: qty("40Gi")}
	largest.ConsumesCounters[0].Counters = counters("40Gi", 2)
	a := observedHold("team-a", "train", "pool-a", "node-a", "card-0-full", "40Gi", now, metav1.ConditionFalse)
	b := observedHold("team-b", "notebook", "pool-a", "node-a", "card-0-part-1", "20Gi", now, metav1.ConditionTrue)
	s.invr.assignments = []v1alpha1.GPUReservation{a, b}
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putSliceFigures(s, a, 18432, 71)
	putSliceFigures(s, b, 12288, 0)
	slices := slicesOf(t, s, cardPath(t, s, "pool-a", 0))
	containsAll(t, "the slices", slices, "<h2>Slices</h2>", "71 %", "18 GB", "0 %", "12 GB")
	if strings.Contains(slices, "73 %") || strings.Contains(slices, "30 GB") {
		t.Error("a slice shows the card's figures")
	}
}

// TestObserveMaintenanceStarted: a maintenance that started since the newest
// slot is a change of the card's state, as a fault is.
func TestObserveMaintenanceStarted(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	gp := gpuPool("pool-a", true, "20Gi")
	gp.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-1", From: metav1.NewTime(s.clk.Now().Add(-time.Minute))}}
	s.invr.gpuPools = []v1alpha1.GPUPool{gp}
	putFigures(t, s, "pool-a", 1, 4*time.Minute, 1024, 1, 1, 1)
	containsAll(t, "the row", cardRowHTML(t, observe(t, s, "/admin/observe/cards"), cardPath(t, s, "pool-a", 1)),
		"In maintenance", "changed in the last 9 min")
}

// TestEventViewBounded: every text of an event a page keeps is cut, not its
// message alone: the API bounds none of them, and whoever may create events
// writes them. The source is judged before it is cut.
func TestEventViewBounded(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 100<<10)
	e := assignmentEvent("team-a", long, long, long, time.Unix(0, 0))
	e.Type, e.Source.Component = long, controller.ControllerName+long
	v, ok := eventViewOf(&e, kindGPUReservation)
	if !ok || !v.Unverified {
		t.Fatalf("view %v, unverified %v: want a view of another source", ok, v.Unverified)
	}
	for name, text := range map[string]string{"type": v.Type, "reason": v.Reason, "message": v.Message, "name": v.Name, "object": v.Object, "source": v.Source} {
		if len(text) > maxMessageLength+len("...") || !utf8.ValidString(text) {
			t.Errorf("the %s keeps %d bytes, valid %v", name, len(text), utf8.ValidString(text))
		}
	}
	// What the cluster writes itself is kept whole.
	e = assignmentEvent("team-a", "train", "IdleReleaseScheduled", "m", time.Unix(0, 0))
	e.Type, e.Source.Component = "Warning", controller.ControllerName
	if v, _ := eventViewOf(&e, kindGPUReservation); v.Unverified || v.Reason != e.Reason || v.Type != e.Type || v.Source != controller.ControllerName || v.Object != "team-a/train" {
		t.Errorf("an ordinary event is changed: %+v", v)
	}
}

// TestEventViewWhereItIsWritten: whoever may create events in a namespace may
// write one that names an object of another, or a pool given that namespace:
// an event is one of its object only where the controller writes it, the
// object's namespace, the default one for a cluster-scoped object.
func TestEventViewWhereItIsWritten(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, kind, event, object string
		want                      bool
	}{
		{"a reservation in its namespace", kindGPUReservation, "team-a", "team-a", true},
		{"a reservation of another namespace", kindGPUReservation, "team-b", "team-a", false},
		{"a reservation without a namespace", kindGPUReservation, "team-a", "", false},
		{"a long namespace", kindGPUReservation, "team-a", strings.Repeat("a", 100<<10), false},
		{"a pool in the default namespace", kindGPUPool, metav1.NamespaceDefault, "", true},
		{"a pool in a team's namespace", kindGPUPool, "team-a", "", false},
		{"a pool given a namespace", kindGPUPool, "team-a", "team-a", false},
		{"a pool given the default namespace", kindGPUPool, metav1.NamespaceDefault, metav1.NamespaceDefault, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := assignmentEvent(tt.event, "x", "Reserved", "m", time.Unix(0, 0))
			e.InvolvedObject.Kind, e.InvolvedObject.Namespace = tt.kind, tt.object
			if _, ok := eventViewOf(&e, tt.kind); ok != tt.want {
				t.Errorf("shown %v, want %v", ok, tt.want)
			}
		})
	}
}

// TestForeignEventsAreNotShown: such an event is on neither page that shows
// events, whatever source it claims.
func TestForeignEventsAreNotShown(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	now := s.clk.Now()
	own := assignmentEvent("team-a", "train", "OwnReason", "m", now)
	other := assignmentEvent("team-a", "train", "OtherObject", "m", now) // in team-a, of a reservation of team-c
	other.InvolvedObject.Namespace = "team-c"
	other.Source.Component = controller.ControllerName
	other.InvolvedObject.UID = s.invr.assignments[0].UID
	elsewhere := assignmentEvent("team-c", "train", "OtherPlace", "m", now) // in team-c, of the reservation of team-a
	elsewhere.InvolvedObject.Namespace = "team-a"
	elsewhere.Source.Component = controller.ControllerName
	s.kube.events = append(s.kube.events, own, other, elsewhere)
	for _, p := range []string{"/admin", cardPath(t, s, "pool-a", 0)} {
		body := observe(t, s, p)
		if !strings.Contains(body, "OwnReason") {
			t.Errorf("%s lacks the event of its reservation", p)
		}
		for _, foreign := range []string{"OtherObject", "OtherPlace"} {
			if strings.Contains(body, foreign) {
				t.Errorf("%s shows %s", p, foreign)
			}
		}
	}
}

// TestObserveLastChange: the last change never contradicts the health beside
// it: a card that turned since the last slot changed since then, a history
// that stopped claims nothing, and the hourly slots reach past the fine ones.
func TestObserveLastChange(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	taintDevices(s.invr, driverB, "Lost", "gpu-0")
	putFigures(t, s, "pool-b", 0, 4*time.Minute, 1024, 1, 1, 1)
	putFigures(t, s, "pool-a", 0, 5*24*time.Hour, 1024, 1, 1, 1)
	putFigures(t, s, "pool-a", 1, 0, 1024, 1, 1, 1)
	h := s.kube.histories["opengpuaas/"+controller.CardHistoryName("pool-a", poolCards(t, s, "pool-a")[1].card.ID)]
	h.Spec.Coarse = usageSeries(s.clk.Now().Add(-2*time.Hour), time.Hour, repeat(6, 1), repeat(6, 1))
	h.Spec.Coarse.State = []int32{0, 0, 1, 1, 0, 0}
	body := observe(t, s, "/admin/observe/cards")
	containsAll(t, "just turned unhealthy", cardRowHTML(t, body, cardPath(t, s, "pool-b", 0)), "Unhealthy: ", "changed in the last 9 min") // the slot's five minutes and the four since
	stopped := cardRowHTML(t, body, cardPath(t, s, "pool-a", 0))
	containsAll(t, "a history that stopped", stopped, "last change: no data")
	if strings.Contains(stopped, "no change in") {
		t.Error("a history that stopped 5 days ago says nothing changed")
	}
	containsAll(t, "from the hourly slots", cardRowHTML(t, body, cardPath(t, s, "pool-a", 1)), "changed 3 h ago")
}

// TestObserveSliceStates: a slice of an unhealthy card is not available; one
// whose reservation has expired or is being released says so; a history that
// cannot be read costs that slice's figures only, and a page of cards logs it
// once.
func TestObserveSliceStates(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	taintDevices(s.invr, driverA, "Lost", "s-1-0")
	s.invr.assignments[0].Status.Phase = v1alpha1.PhaseExpired
	s.invr.assignments[1].Status.Phase = v1alpha1.PhaseReleasing
	s.kube.historyErr = errTest
	containsAll(t, "the unhealthy card", slicesOf(t, s, cardPath(t, s, "pool-a", 1)), "Not available")
	slices := slicesOf(t, s, cardPath(t, s, "pool-a", 0))
	containsAll(t, "the slices", slices, "Expired", "Being released")
	if n := strings.Count(slices, "the usage history cannot be read now"); n != 2 {
		t.Errorf("%d slices say their history cannot be read, want 2", n)
	}
	s.logs.Reset()
	observe(t, s, "/admin/observe/cards")
	if n := strings.Count(s.logs.String(), `"level":"WARN"`); n != 1 {
		t.Errorf("%d warnings for one page of cards, want 1", n)
	}
}

// crowdedCard is one card of n fixed slices, each held by a reservation of
// its own with events events, the newest first.
func crowdedCard(t *testing.T, n, events int) testServer {
	t.Helper()
	s := newWriteServer(t)
	now := s.clk.Now()
	s.invr.slices = staticSlices(false)
	s.invr.slices[0].Spec.Devices, s.invr.assignments = nil, nil
	for i := range n {
		d := dev("SIM-A-80GB", fmt.Sprintf("s-%02d", i), "5Gi", "GPU-0")
		d.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("mig")}
		s.invr.slices[0].Spec.Devices = append(s.invr.slices[0].Spec.Devices, d)
		ns := fmt.Sprintf("crowd-%02d", i)
		s.invr.assignments = append(s.invr.assignments, observedHold(ns, "r", "pool-a", "node-a", d.Name, "5Gi", now, metav1.ConditionFalse))
		for j := range events {
			s.kube.events = append(s.kube.events, assignmentEvent(ns, "r", fmt.Sprintf("Event%02d%03d", i, j), "m", now.Add(-time.Duration(j*n+i)*time.Second)))
		}
	}
	return s
}

// TestObserveCardEventsCutShort: when the events read of a card's reservation
// are all an earlier one's and there were more, the page says some may be
// missing, not that there is none.
func TestObserveCardEventsCutShort(t *testing.T) {
	t.Parallel()
	s := crowdedCard(t, 1, 150)
	for i := range s.kube.events {
		s.kube.events[i].InvolvedObject.UID = "an-earlier-one"
	}
	path := cardPath(t, s, "pool-a", 0)
	events := section(t, s.do(http.MethodGet, path, "root").Body.String(), "events")
	containsAll(t, "the events", events, "Some events may be missing", "None of the events read is of these reservations.")
	if strings.Contains(events, "No event. The cluster") {
		t.Error("a list cut short reads as no event")
	}
	s.kube.events = nil
	events = section(t, s.do(http.MethodGet, path, "root").Body.String(), "events")
	if !strings.Contains(events, "No event. The cluster") || strings.Contains(events, "may be missing") {
		t.Error("a complete empty list does not read as no event")
	}
}

// TestObserveCardReadsBounded: the bounds of the reads themselves: the
// histories four at a time, at most eight holders on a card's page, each
// event list limited, and the newest twenty events shown, in order.
func TestObserveCardReadsBounded(t *testing.T) {
	t.Parallel()
	m := manyCards(t, 64)
	m.kube.historyPause = 2 * time.Millisecond
	observe(t, m, "/admin/observe/cards")
	if n := m.kube.historyMaxInFlight; n > 4 || n < 2 {
		t.Errorf("%d histories read at once, want 2 to 4", n)
	}

	s := crowdedCard(t, 10, 150)
	path := cardPath(t, s, "pool-a", 0)
	lists0, gets0 := len(s.kube.listOpts), len(s.kube.historyGets)
	events := section(t, s.do(http.MethodGet, path, "root").Body.String(), "events")
	eventLists := 0
	for _, o := range s.kube.listOpts[lists0:] {
		if o.FieldSelector == nil {
			continue
		}
		eventLists++
		if o.Limit != 10 {
			t.Errorf("events listed with limit %d, want 10", o.Limit)
		}
	}
	if gets := len(s.kube.historyGets) - gets0; eventLists != 8*10 || gets != 9 {
		t.Errorf("%d event lists and %d histories for ten holders, want 80 (100 events of 8, ten at a time) and 9", eventLists, gets)
	}
	if n := strings.Count(events, `<td data-label="When">`); n != 20 {
		t.Errorf("%d events, want 20", n)
	}
	wantInOrder(t, "the events", events, "Some events may be missing", "Event00000", "Event01000", "Event07000", "Event00001")
	containsAll(t, "the ninth holder", observe(t, s, path), "past the reservations this page reads")
	row := cardRowHTML(t, observe(t, s, "/admin/observe/cards"), path)
	containsAll(t, "the row", row, "crowd-03/r", "and 6 more")
	if strings.Contains(row, "crowd-04/r") {
		t.Error("a row names more than four holders")
	}
}
