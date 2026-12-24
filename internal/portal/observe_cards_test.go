package portal

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// cardPath is the address of the i-th card of pool.
func cardPath(t *testing.T, s testServer, pool string, i int) string {
	t.Helper()
	return "/admin/observe/cards/" + controller.CardHistoryName(pool, poolCards(t, s, pool)[i].card.ID)
}

// putFigures stores a card history whose latest slot closed ago before now.
func putFigures(t *testing.T, s testServer, pool string, i int, ago time.Duration, mem, util, power, temp int32) {
	t.Helper()
	f := usageSeries(s.clk.Now().Add(-ago-5*time.Minute), 5*time.Minute, repeat(12, mem), repeat(12, util))
	f.PowerWatts, f.TemperatureCelsius, f.State = repeat(12, power), repeat(12, temp), repeat(12, 0)
	putCardHistory(t, s, pool, poolCards(t, s, pool)[i], f)
}

// putSliceFigures stores the history of a reservation, of uid.
func putSliceFigures(s testServer, ga v1alpha1.GPUReservation, mem, util int32) {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if s.kube.histories == nil {
		s.kube.histories = map[string]*v1alpha1.GPUUsageHistory{}
	}
	s.kube.histories[ga.Namespace+"/"+ga.Name] = &v1alpha1.GPUUsageHistory{ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: ga.Name},
		Spec: v1alpha1.GPUUsageHistorySpec{Reservation: &v1alpha1.HistoryReservationRef{Name: ga.Name, UID: ga.UID}, Pool: ga.Spec.Pool,
			Fine: usageSeries(s.clk.Now().Add(-7*time.Minute), 5*time.Minute, []int32{mem}, []int32{util})}}
}

// cardRowHTML is the Cards page's row of a card.
func cardRowHTML(t *testing.T, body, path string) string {
	t.Helper()
	_, after, ok := strings.Cut(body, `<tr id="`+path[strings.LastIndex(path, "/")+1:]+`"`)
	if !ok {
		t.Fatalf("no row for %s", path)
	}
	row, _, _ := strings.Cut(after, "</tr>")
	return strings.ReplaceAll(row, nbsp, " ")
}

// TestObserveCards: one row per card with its node, model, layout, holders,
// figures, errors, health and last change; each figure with its age; on a MIG
// card the memory and use are said to be the slices', temperature and power
// the card's; a card without a figure says why.
func TestObserveCards(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putFigures(t, s, "pool-b", 0, 40*time.Minute, 81111, 91, 401, 71)
	body := observe(t, s, "/admin/observe/cards")

	sliced := cardRowHTML(t, body, cardPath(t, s, "pool-a", 0))
	containsAll(t, "the MIG card", sliced, ">Card 1</a>", "node-a", "SIM-A-80GB", `<ul class="slicebar"`, "team-a/train", "team-b/notebook",
		"73 %", "busiest slice", "30 GB", "all slices", "62 °C", "300 W", "3 min ago", "Healthy", "no Xid reported")
	stale := cardRowHTML(t, body, cardPath(t, s, "pool-b", 0))
	containsAll(t, "the stale card", stale, "no data", "last read 40 min ago", "team-c/whole")
	for _, old := range []string{"91 %", "401 W", "71 °C", "79.2 GB"} {
		if strings.Contains(stale, old) {
			t.Errorf("a stale figure %q is shown", old)
		}
	}
	containsAll(t, "the card without a history", cardRowHTML(t, body, cardPath(t, s, "pool-a", 1)), "no data", "no measurement yet", "nobody")
	if strings.Contains(cardRowHTML(t, body, cardPath(t, s, "pool-a", 1)), "0 %") {
		t.Error("a missing figure reads 0")
	}
}

// putErrors gives the stored history of a card its error columns: code in its
// newest slots, and an uncorrected memory error in each of them.
func putErrors(t *testing.T, s testServer, pool string, i, newest int, code int32) {
	t.Helper()
	f := s.kube.histories["opengpuaas/"+controller.CardHistoryName(pool, poolCards(t, s, pool)[i].card.ID)].Spec.Fine
	n := len(f.MemoryMiB)
	f.XidCode, f.ECCUncorrected = repeat(n, v1alpha1.NoReading), repeat(n, 0)
	for at := n - newest; at < n; at++ {
		f.XidCode[at], f.ECCUncorrected[at] = code, 1
	}
}

// TestObserveCardErrors: the errors of the card's history, on the Cards page
// and on the card's own with what to do: the code of the last Xid, never a
// number of them, and the count of the memory errors. A code 0 is no error,
// and a history without the counter says it is not collected.
func TestObserveCardErrors(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putErrors(t, s, "pool-a", 0, 3, 79)
	putFigures(t, s, "pool-a", 1, 3*time.Minute, 0, 0, 60, 30)
	putErrors(t, s, "pool-a", 1, 12, 0)
	putFigures(t, s, "pool-b", 0, 3*time.Minute, 40960, 88, 410, 70)

	body := observe(t, s, "/admin/observe/cards")
	containsAll(t, "the card with an Xid", cardRowHTML(t, body, cardPath(t, s, "pool-a", 0)),
		"last error: 79", "first seen 18 min ago", "3 uncorrected memory errors in 1 h")
	containsAll(t, "the exporter that writes 0", cardRowHTML(t, body, cardPath(t, s, "pool-a", 1)), "no Xid reported")
	containsAll(t, "the card's page", observe(t, s, cardPath(t, s, "pool-a", 0)),
		"last error: 79, first seen 18 min ago", "The node lost contact with the card.", "3 uncorrected memory errors in 1 h")
	containsAll(t, "a history without the columns", observe(t, s, cardPath(t, s, "pool-b", 0)),
		"no Xid reported", "not collected (the exporter does not publish DCGM_FI_DEV_ECC_DBE_AGG_TOTAL)")
	for _, p := range []string{cardPath(t, s, "pool-a", 1), cardPath(t, s, "pool-b", 0)} {
		if b := observe(t, s, p); strings.Contains(b, "Xid 0") || strings.Contains(b, "error: 0") || strings.Contains(b, "Xid list") {
			t.Errorf("%s speaks of an error that is none", p)
		}
	}
}

// TestObserveCardsFailedRead: a history that cannot be read costs its card's
// figures only, with the reason.
func TestObserveCardsFailedRead(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.kube.historyErr = errors.New("the API is down")
	body := observe(t, s, "/admin/observe/cards")
	if n := strings.Count(body, "the usage history cannot be read now"); n != 3 {
		t.Errorf("%d cards say their history cannot be read, want 3", n)
	}
}

// TestObserveCardHealth: the health in words, and when it last changed, from
// the card's own history.
func TestObserveCardHealth(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	taintDevices(s.invr, driverB, "Lost", "gpu-0")
	putFigures(t, s, "pool-b", 0, 0, 1024, 1, 1, 1)
	h := s.kube.histories["opengpuaas/"+controller.CardHistoryName("pool-b", poolCards(t, s, "pool-b")[0].card.ID)]
	for i := 6; i < 12; i++ {
		h.Spec.Fine.State[i] = v1alpha1.CardStateUnhealthy
	}
	putFigures(t, s, "pool-a", 0, 0, 1024, 1, 1, 1)
	body := observe(t, s, "/admin/observe/cards")
	containsAll(t, "the unhealthy card", cardRowHTML(t, body, cardPath(t, s, "pool-b", 0)), "Unhealthy: ", "changed 30 min ago")
	containsAll(t, "the healthy card", cardRowHTML(t, body, cardPath(t, s, "pool-a", 0)), "Healthy", "no change in 1 h")
}

// manyCards is a cluster of n whole cards of pool-a, eight on a node, half of
// them held.
func manyCards(t *testing.T, n int) testServer {
	t.Helper()
	s := newWriteServer(t)
	now := s.clk.Now()
	s.invr.slices, s.invr.assignments = nil, nil
	for i := range n {
		node := fmt.Sprintf("node-%03d", i/8)
		d := dev("SIM-A-80GB", fmt.Sprintf("gpu-%d", i%8), "80Gi", fmt.Sprintf("GPU-%04d", i))
		d.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To("gpu")}
		if i%8 == 0 {
			s.invr.slices = append(s.invr.slices, resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: node},
				Spec: resourcev1.ResourceSliceSpec{Driver: driverA, NodeName: ptr.To(node), Pool: resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1}}})
		}
		last := &s.invr.slices[len(s.invr.slices)-1]
		last.Spec.Devices = append(last.Spec.Devices, d)
		if i%2 == 0 {
			s.invr.assignments = append(s.invr.assignments,
				observedHold(fmt.Sprintf("load-team-%03d", i), "training-job", "pool-a", node, d.Name, "80Gi", now, metav1.ConditionFalse))
		}
	}
	return s
}

// TestObserveCardsPaging: 64 cards a page, each page with its own histories,
// the filters kept in the links; a page past the end is the last.
func TestObserveCardsPaging(t *testing.T) {
	t.Parallel()
	s := manyCards(t, 130)
	for _, tt := range []struct {
		query string
		rows  int
		wants []string
	}{
		{"", 64, []string{"Cards 1 to 64 of 130", `href="/admin/observe/cards?page=2"`}},
		{"?page=2", 64, []string{"Cards 65 to 128 of 130", `href="/admin/observe/cards"`, `href="/admin/observe/cards?page=3"`}},
		{"?page=3", 2, []string{"Cards 129 to 130 of 130", `href="/admin/observe/cards?page=2"`}},
		{"?page=99", 2, []string{"Cards 129 to 130 of 130"}},
		{"?pool=pool-a&page=2", 64, []string{`href="/admin/observe/cards?page=3&amp;pool=pool-a"`}},
	} {
		gets0 := len(s.kube.historyGets)
		body := observe(t, s, "/admin/observe/cards"+tt.query)
		if n := strings.Count(body, `<tr id="card-`); n != tt.rows {
			t.Errorf("%q: %d rows, want %d", tt.query, n, tt.rows)
		}
		if gets := len(s.kube.historyGets) - gets0; gets != tt.rows {
			t.Errorf("%q: %d history reads for %d rows", tt.query, gets, tt.rows)
		}
		containsAll(t, tt.query, body, tt.wants...)
	}
}

// TestObserveCardPage: each slice of a MIG card with its team, namespace and
// reservation and its own memory and use; temperature and power the card's;
// the driver and its plugin; the recent events of the card's reservations.
func TestObserveCardPage(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	now := s.clk.Now()
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putSliceFigures(s, s.invr.assignments[0], 18432, 71)
	// An earlier reservation of the same name left a history: not this one's.
	other := s.invr.assignments[1]
	other.UID = "someone-else"
	putSliceFigures(s, other, 5120, 44)
	mine := assignmentEvent("team-a", "train", "CardUnhealthy", "the card was reported unhealthy in pool-a", now.Add(-10*time.Minute))
	mine.InvolvedObject.UID = s.invr.assignments[0].UID
	gone := assignmentEvent("team-a", "train", "Reserved", "an older one", now.Add(-time.Minute))
	gone.InvolvedObject.UID = "older"
	s.kube.events = append(s.kube.events, mine, gone, assignmentEvent("team-c", "whole", "Released", "another card", now))

	path := cardPath(t, s, "pool-a", 0)
	body := strings.ReplaceAll(observe(t, s, path), nbsp, " ")
	containsAll(t, "the card page", body, "<h1>Card 1, SIM-A 80 GB</h1>", "node-a", `href="/admin/observe/cards"`)
	wantTiles(t, body, map[string]string{"Temperature": "62 °C", "Power draw": "300 W", "Errors": "none"})
	if got := tileFigures(body); got["Compute"] != "" || got["Memory used"] != "" {
		t.Errorf("a MIG card shows a card-level figure: %v", got)
	}
	page := s.do(http.MethodGet, path, "root").Body.String()
	slices := strings.ReplaceAll(section(t, page, "slices"), nbsp, " ")
	containsAll(t, "the slices", slices, "team-a", "team-b", ">train</a>", ">notebook</a>", "71 %", "18 GB", "2 min ago",
		"no measurement yet", "Free", "no reservation, nothing to measure")
	if strings.Contains(slices, "44 %") {
		t.Error("the figures of another reservation of the same name are shown")
	}
	containsAll(t, "the driver", strings.ReplaceAll(section(t, page, "driver"), nbsp, " "), "Driver plugin", "Publishing 3 devices", "Healthy", "<code>GPU-0</code>")
	events := section(t, page, "events")
	containsAll(t, "the events", events, "team-a/train", "the card was reported unhealthy in SIM-A 80")
	if strings.Contains(events, "an older one") || strings.Contains(events, "another card") {
		t.Error("the events are not this card's reservations'")
	}

	// A whole card: one row, its figures the card's.
	putFigures(t, s, "pool-b", 0, 3*time.Minute, 40960, 88, 410, 70)
	whole := strings.ReplaceAll(observe(t, s, cardPath(t, s, "pool-b", 0)), nbsp, " ")
	wantTiles(t, whole, map[string]string{"Compute": "88 %", "Memory used": "40 GB", "Temperature": "70 °C", "Power draw": "410 W"})
}

// TestObserveCardEventsUnreadable: the events cannot be read: the page stands
// and says so.
func TestObserveCardEventsUnreadable(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	s.kube.eventsErr = errors.New("the API is down")
	containsAll(t, "the card page", observe(t, s, cardPath(t, s, "pool-a", 0)), "The events cannot be read now.")
}

// TestObserveCardNotFound: an address that is no card's answers 404 and leads
// back to the cards.
func TestObserveCardNotFound(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	for _, name := range []string{"card-0123456789abcdef", "card-zz", "GPU-0", "card-0123456789abcdef0"} {
		rec := s.do(http.MethodGet, "/admin/observe/cards/"+name, "root")
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `href="/admin/observe/cards"`) {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if n := len(s.kube.historyGets); n != 0 {
		t.Errorf("%d histories read for cards that do not exist", n)
	}
}

// TestObserveLoadBounded: the API calls of each page do not grow with the
// cards or the reservations: at most 64 histories, by name, never a list of
// them; the lists are the pools, the labels of the nodes when one is outside,
// on a card's page the events of its holders, and on Problems the nodes and
// the controller's warnings.
func TestObserveLoadBounded(t *testing.T) {
	t.Parallel()
	s := manyCards(t, 512)
	outside(s, "node-063", "pool-a", &v1alpha1.UnmanagedNodeStatus{Node: "node-063", Phase: v1alpha1.NodePhaseUnmanaged})
	card := cardPath(t, s, "pool-a", 0)
	s.do(http.MethodGet, "/admin/observe", "root") // the approvals count is cached
	for _, tt := range []struct {
		path                       string
		lists, gets, histories, kb int
	}{
		{"/admin/observe", 2, 1, 0, 64},
		{"/admin/observe/cards", 2, 1, 64, 256},
		{"/admin/observe/cards?team=load-team-400", 2, 1, 1, 128},
		{card, 3, 1, 1, 64},           // a whole card: its own history only
		{problemsPath, 7, 1, 64, 256}, // the nodes and four kinds of events besides
		{"/admin/observe/cards.csv", 2, 1, 64, 64},
		{"/admin/observe/problems.csv", 7, 1, 64, 64},
	} {
		lists0, gets0 := s.kube.apiCalls()
		histories0 := len(s.kube.historyGets)
		start := time.Now()
		rec := s.do(http.MethodGet, tt.path, "root")
		if took := time.Since(start); took > adminPageTimeBound {
			t.Errorf("%s took %v", tt.path, took)
		}
		lists1, gets1 := s.kube.apiCalls()
		histories := len(s.kube.historyGets) - histories0
		lists, gets := lists1-lists0, gets1-gets0-histories
		t.Logf("%s: %d lists, %d gets, %d histories, %d bytes", tt.path, lists, gets, histories, rec.Body.Len())
		if rec.Code != http.StatusOK || lists > tt.lists || gets > tt.gets || histories != tt.histories || rec.Body.Len() > tt.kb<<10 {
			t.Errorf("%s: want at most %d lists, %d gets, %d KiB and exactly %d histories", tt.path, tt.lists, tt.gets, tt.kb, tt.histories)
		}
	}
	for kind := range s.kube.listKinds {
		if strings.Contains(kind, "History") {
			t.Errorf("a list of histories: %s", kind)
		}
	}
}

// TestObserveRefusedToOthers: a user who is not an administrator gets 404 on
// each page and nothing is read for him; a right withdrawn ends at the next
// load, whatever the cache holds.
func TestObserveRefusedToOthers(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	paths := []string{"/admin/observe", "/admin/observe/cards", cardPath(t, s, "pool-a", 0), problemsPath,
		"/admin/observe/cards.csv", "/admin/observe/problems.csv", cardPath(t, s, "pool-a", 0) + "/slices.csv",
		"/admin/observe/time/hours.csv", "/admin/observe/time/teams.csv", cardPath(t, s, "pool-a", 0) + "/usage.csv"}
	lists0, gets0 := s.kube.apiCalls()
	for _, p := range paths {
		for _, user := range []string{"alice", "mallory"} {
			rec := s.do(http.MethodGet, p, user)
			if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "node-a") || strings.Contains(rec.Body.String(), "Observe") {
				t.Errorf("GET %s as %s: %d", p, user, rec.Code)
			}
		}
		if rec := s.do(http.MethodGet, p, ""); rec.Code == http.StatusOK {
			t.Errorf("GET %s without a login: 200", p)
		}
		if rec := s.do(http.MethodPost, p, "root"); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d, want 405: the pages are read only", p, rec.Code)
		}
	}
	if lists, gets := s.kube.apiCalls(); lists != lists0 || gets != gets0 || len(s.kube.historyGets) != 0 {
		t.Errorf("a refused request read %d lists, %d gets, %d histories", lists-lists0, gets-gets0, len(s.kube.historyGets))
	}
	observe(t, s, paths[0])
	s.sar.revoke(rule{"group:portal-admins", auth.AdminVerb, auth.APIGroup, "gpureservations", "admin", ""})
	if rec := s.do(http.MethodGet, paths[0], "root"); rec.Code != http.StatusNotFound {
		t.Errorf("an administrator whose right was withdrawn: %d, want 404 at once", rec.Code)
	}
}

// renderObservePages adds the Observe pages to the pages TestRenderPagesToDir
// writes: a fleet with a MIG card at work, a stale and an unhealthy card, a
// node leaving OpenGPUaaS and one outside it; the page of a MIG card, of a
// whole card and of a card nobody reads; a page of many cards; and no match.
func renderObservePages(t *testing.T, pages map[string]string) {
	t.Helper()
	s := observeServer(t)
	now := s.clk.Now()
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putSliceFigures(s, s.invr.assignments[0], 18432, 71)
	putSliceFigures(s, s.invr.assignments[1], 12288, 0)
	putFigures(t, s, "pool-b", 0, 2*time.Minute, 40960, 88, 410, 70)
	for i, e := range []corev1.Event{
		assignmentEvent("team-a", "train", "Reserved", "reserved a 20Gi slice in pool-a", now.Add(-time.Hour)),
		assignmentEvent("team-b", "notebook", "IdleReleaseScheduled", "no GPU activity since "+now.Add(-3*time.Hour).UTC().Format(timeFormat), now.Add(-20*time.Minute)),
	} {
		e.Source.Component = controller.ControllerName
		if i == 1 {
			e.Type = corev1.EventTypeWarning
		}
		s.kube.events = append(s.kube.events, e)
	}
	pages["root observe card sliced"] = s.do(http.MethodGet, cardPath(t, s, "pool-a", 0), "root").Body.String()
	pages["root observe card free"] = s.do(http.MethodGet, cardPath(t, s, "pool-a", 1), "root").Body.String()
	pages["root observe card whole"] = s.do(http.MethodGet, cardPath(t, s, "pool-b", 0), "root").Body.String()

	m := manyCards(t, 24)
	putFigures(t, m, "pool-a", 0, 2*time.Minute, 61440, 96, 395, 74)
	putFigures(t, m, "pool-a", 1, 50*time.Minute, 61440, 96, 395, 74)
	taintDevices(m.invr, driverA, "Lost", "gpu-3")
	m.invr.assignments = append(m.invr.assignments, observedHold("team-long-name-research", "distributed-training-run-42", "pool-a", "node-001", "gpu-5", "80Gi", now, metav1.ConditionTrue))
	outside(m, "node-002", "pool-a", &v1alpha1.UnmanagedNodeStatus{Node: "node-002", Phase: v1alpha1.NodePhaseDraining, Reservations: 4, LastEnd: ptr.To(metav1.NewTime(now.Add(26 * time.Hour)))})
	outside(m, "node-009", "pool-a", &v1alpha1.UnmanagedNodeStatus{Node: "node-009", Phase: v1alpha1.NodePhaseUnmanaged, GPUStack: v1alpha1.GPUStackWholeCards})
	m.kube.nodeLabels = map[string]map[string]string{"node-009": {v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse, labelGPUCount: "4", labelGPUProduct: "SIM-A-80GB"}}
	m.srv.inventory.Expire() // built already, for the histories
	pages["root observe fleet"] = m.do(http.MethodGet, "/admin/observe", "root").Body.String()
	pages["root observe fleet cards"] = m.do(http.MethodGet, "/admin/observe/cards", "root").Body.String()
	pages["root observe overview"] = s.do(http.MethodGet, "/admin/observe", "root").Body.String()
	pages["root observe cards"] = s.do(http.MethodGet, "/admin/observe/cards", "root").Body.String()
	pages["root observe no match"] = s.do(http.MethodGet, "/admin/observe/cards?team=team-z", "root").Body.String()

	putFigures(t, s, "pool-a", 1, 3*time.Minute, 0, 0, 60, 30)
	pages["root observe problems none"] = s.do(http.MethodGet, problemsPath, "root").Body.String()
	p := problemsServer(t)
	p.kube.nodes = append(p.kube.nodes, wholeNode("gpu-node-with-a-long-name-17", corev1.ConditionTrue, now))
	pages["root observe problems"] = p.do(http.MethodGet, problemsPath, "root").Body.String()
	pages["root observe card xid"] = p.do(http.MethodGet, cardPath(t, p, "pool-a", 0), "root").Body.String()
	bus := offTheBus(t, 3*time.Minute)
	pages["root observe card off bus"] = bus.do(http.MethodGet, cardPath(t, bus, "pool-a", 0), "root").Body.String()
	pages["root observe cards off bus"] = bus.do(http.MethodGet, "/admin/observe/cards", "root").Body.String()
	p.kube.eventsErr = errors.New("the API is down")
	pages["root observe problems in part"] = p.do(http.MethodGet, problemsPath+"?node=node-b", "root").Body.String()
}

// TestObserveStylesheet: the Observe rules under the floor of charts.css: a
// token of portal.css for every colour and font, no outside file; linked by
// the Observe pages.
func TestObserveStylesheet(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	css := s.do(http.MethodGet, "/static/observe.css", "").Body.String()
	rules := cssComment.ReplaceAllString(css, "")
	for _, bad := range []string{"http://", "https://", "@import", "url(", ":root", "font-family"} {
		if strings.Contains(rules, bad) {
			t.Errorf("observe.css contains %q", bad)
		}
	}
	if m := cssColour.FindString(rules); m != "" || !strings.Contains(rules, ".observe-cards") {
		t.Errorf("a colour outside the tokens (%q), or no rule", m)
	}
	const link = `<link rel="stylesheet" href="/static/observe.css">`
	for p, want := range map[string]bool{"/admin/observe": true, "/admin/observe/cards": true, cardPath(t, s, "pool-a", 0): true, problemsPath: true, "/admin/pools": false} {
		if got := strings.Contains(s.do(http.MethodGet, p, "root").Body.String(), link); got != want {
			t.Errorf("%s links observe.css: %v, want %v", p, got, want)
		}
	}
}
