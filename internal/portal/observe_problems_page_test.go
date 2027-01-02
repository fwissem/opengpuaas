package portal

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
)

const problemsPath = "/admin/observe/problems"

// wholeNode is a GPU node as the API returns it.
func wholeNode(name string, ready corev1.ConditionStatus, since time.Time) corev1.Node {
	n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Labels: map[string]string{labelGPUPresent: labelTrue}}}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready, LastTransitionTime: metav1.NewTime(since)}}
	return n
}

// controllerWarning is a warning of the controller on an object of uid.
func controllerWarning(ns, kind, name string, uid types.UID, reason string, at time.Time) corev1.Event {
	e := assignmentEvent(ns, name, reason, "raw text of pool-a", at)
	e.Type, e.Source.Component = corev1.EventTypeWarning, controller.ControllerName
	e.InvolvedObject.Kind, e.InvolvedObject.UID = kind, uid
	if kind == kindNode {
		e.InvolvedObject.APIVersion = "v1"
	}
	if ns == metav1.NamespaceDefault {
		e.InvolvedObject.Namespace = ""
	}
	return e
}

// problemsServer is observeServer with something wrong of each kind: node-b is
// not ready, the first card of node-a reports Xid 79, a request of team-d is
// over its limit, and a pod of team-a's reservation cannot be stopped.
func problemsServer(t *testing.T) testServer {
	t.Helper()
	s := observeServer(t)
	now := s.clk.Now()
	putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
	putErrors(t, s, "pool-a", 0, 3, 79)
	putFigures(t, s, "pool-a", 1, 3*time.Minute, 0, 0, 60, 30)
	refused := assignment("big", "pool-a", "", "", v1alpha1.PhaseFailed)
	refused.Namespace, refused.UID, refused.Status.Team = "team-d", "uid-big", "team-d"
	refused.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonOverQuota, Message: "raw text of pool-a", LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}}
	s.invr.mu.Lock()
	s.invr.assignments = append(s.invr.assignments, refused)
	s.invr.mu.Unlock()
	s.srv.inventory.Expire()
	s.kube.nodes = []corev1.Node{wholeNode("node-a", corev1.ConditionTrue, now), wholeNode("node-b", corev1.ConditionFalse, now.Add(-2*time.Hour))}
	s.kube.events = append(s.kube.events, controllerWarning("team-a", kindGPUReservation, "train", "uid-team-a-train", "PodStopFailed", now.Add(-time.Minute)))
	return s
}

var problemRowPattern = regexp.MustCompile(`(?s)<tr>\s*<th scope="row">.*?</tr>`)

// problemRows are the rows of the Problems page, as text without tags.
func problemRows(body string) []string {
	tags := regexp.MustCompile(`<[^>]*>`)
	var out []string
	for _, row := range problemRowPattern.FindAllString(body, -1) {
		out = append(out, strings.Join(strings.Fields(strings.ReplaceAll(tags.ReplaceAllString(row, " "), nbsp, " ")), " "))
	}
	return out
}

// TestObserveProblemsPage: each problem with its level, its place with links,
// its start and what to do; errors first; no class name and no text of an
// object.
func TestObserveProblemsPage(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	body := observe(t, s, problemsPath)
	rows := problemRows(body)
	for i, want := range [][]string{
		{"Error", "Memory errors that the card could not correct", "(3 errors)", "card 1", "node node-a", "SIM-A 80 GB"},
		{"Error", "Last GPU error reported: Xid 79", "card 1", "node node-a", "The node lost contact with the card."},
		{"Error", "The node is not ready", "node node-b", "Check the node in the cluster"},
		{"Warning", "Over the team's limit", "reservation team-d/big", "team team-d", "Ask the team to release a reservation"},
		{"Error", "A pod could not be stopped", "reservation team-a/train", "from an event", "The controller tries again"},
	} {
		if i >= len(rows) {
			t.Fatalf("%d rows, want 5: %q", len(rows), rows)
		}
		for _, w := range want {
			if !strings.Contains(strings.ReplaceAll(rows[i], "&#39;", "'"), w) {
				t.Errorf("row %d lacks %q: %s", i, w, rows[i])
			}
		}
	}
	containsAll(t, "the page", body, "<h1>Problems</h1>", "5 problems", `href="`+cardPath(t, s, "pool-a", 0)+`">card 1</a>`,
		`href="/admin?namespace=team-d"`, "<code>OverQuota</code>", `<a href="/admin/observe/problems" aria-current="page">Problems</a>`)
	for _, bad := range []string{"raw text", "No problem", "is missing", "are missing"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page holds %q", bad)
		}
	}
}

// TestObserveProblemsFilters: the filters of the other pages, on the list.
func TestObserveProblemsFilters(t *testing.T) {
	t.Parallel()
	s := problemsServer(t)
	for query, want := range map[string]int{"node=node-a": 3, "node=node-b": 1, "team=team-d": 1, "pool=pool-b": 1, "pool=pool-a&team=team-a": 3, "node=node-z": 0} {
		if rows := problemRows(observe(t, s, problemsPath+"?"+query)); len(rows) != want {
			t.Errorf("?%s: %d rows, want %d: %q", query, len(rows), want, rows)
		}
	}
	containsAll(t, "no match", observe(t, s, problemsPath+"?node=node-z"), "No problem matches the filters", `href="/admin/observe/problems"`)
	// The tabs keep the filters.
	containsAll(t, "the tabs", observe(t, s, "/admin/observe?node=node-b"), `href="/admin/observe/problems?node=node-b">Problems</a>`)
}

// TestObserveProblemsNone: "No problem found" only when everything was read.
func TestObserveProblemsNone(t *testing.T) {
	t.Parallel()
	quiet := func() testServer {
		s := observeServer(t)
		s.kube.nodes = []corev1.Node{wholeNode("node-a", corev1.ConditionTrue, s.clk.Now()), wholeNode("node-b", corev1.ConditionTrue, s.clk.Now())}
		return s
	}
	if body := observe(t, quiet(), problemsPath); !strings.Contains(body, "No problem found") || strings.Contains(body, "alert-warning") {
		t.Errorf("a healthy fleet: %q", problemRows(body))
	}
	down := errors.New("the API is down")
	for name, tt := range map[string]struct {
		fail func(testServer)
		want string
	}{
		"pools":  {func(s testServer) { s.kube.listErrs = map[string]error{"*v1alpha1.GPUPoolList": down} }, "The pools&#39; own state cannot be read now"},
		"nodes":  {func(s testServer) { s.kube.listErrs = map[string]error{"*v1.NodeList": down} }, "The nodes cannot be read now"},
		"events": {func(s testServer) { s.kube.eventsErr = down }, "The events of the reservations cannot be read now"},
		"histories": {func(s testServer) { s.kube.historyErr = down },
			"The usage history of 3 cards cannot be read now: their errors and missing figures are not known."},
		"no application namespace": {func(s testServer) { s.srv.cfg.PolicyParams.Namespace = "" }, "The portal reads no usage history"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := quiet()
			tt.fail(s)
			body := observe(t, s, problemsPath)
			containsAll(t, "the page", body, tt.want, "No problem in what could be read")
			if strings.Contains(body, "No problem found") || strings.Contains(body, "the API is down") {
				t.Error("the page claims there is no problem, or shows the error")
			}
		})
	}
}

// TestObserveProblemsReadsAreBounded: nodes and events come in pages, at most
// 1000 and 500 a kind, by the controller as the source; what is left out is
// said. A team's events do not use up those of the fleet.
func TestObserveProblemsReadsAreBounded(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	now := s.clk.Now()
	for i := range maxProblemNodes + 150 {
		n := wholeNode(fmt.Sprintf("cpu-%04d", i), corev1.ConditionTrue, now)
		n.Labels = nil
		s.kube.nodes = append(s.kube.nodes, n)
	}
	s.kube.nodes[0] = wholeNode("node-a", corev1.ConditionTrue, now)
	for i := range maxProblemEvents + 50 {
		s.kube.events = append(s.kube.events, controllerWarning("team-a", kindGPUReservation, fmt.Sprintf("x-%d", i), "u", "PodStopFailed", now))
	}
	huge := controllerWarning("team-a", kindGPUReservation, "train", "uid-team-a-train", strings.Repeat("R", 5000), now)
	s.kube.events = append([]corev1.Event{huge}, s.kube.events...)
	s.kube.events = append(s.kube.events, controllerWarning("default", kindNode, "node-a", "uid-node-a", "DevicePluginGPUs", now))
	before := len(s.kube.listOpts)
	body := observe(t, s, problemsPath)
	containsAll(t, "the page", body, "Only the first 1000 nodes are read", "more than 500 warnings on the reservations", "A node still advertises GPUs")
	if strings.Contains(body, "RRRR") {
		t.Error("an event no controller writes is shown")
	}
	kinds := map[string]string{}
	for _, o := range s.kube.listOpts[before:] {
		if o.FieldSelector == nil {
			continue
		}
		kind, _ := o.FieldSelector.RequiresExactMatch("involvedObject.kind")
		source, _ := o.FieldSelector.RequiresExactMatch("source")
		typ, _ := o.FieldSelector.RequiresExactMatch("type")
		kinds[kind] = o.Namespace
		if source != controller.ControllerName || typ != corev1.EventTypeWarning || o.Limit != 10 {
			t.Errorf("a list of events of %s by %q %q, %d at once", kind, source, typ, o.Limit)
		}
	}
	want := map[string]string{kindGPUReservation: "", kindGPUPool: "default", kindNode: "default", kindGPUUsageRecord: "opengpuaas"}
	if fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Errorf("events read %v, want %v", kinds, want)
	}
}

// TestObserveProblemsPastTheHistories: a fleet of more cards than the page
// reads histories of says so, and reads those of the filter.
func TestObserveProblemsPastTheHistories(t *testing.T) {
	t.Parallel()
	s := manyCards(t, 70)
	body := observe(t, s, problemsPath)
	containsAll(t, "the page", body, "The figures and errors of 6 cards are not read", "Choose a node or a pool")
	if n := len(s.kube.historyGets); n != observeCardsPerPage {
		t.Errorf("%d histories read, want %d", n, observeCardsPerPage)
	}
	putFigures(t, s, "pool-a", 8, 3*time.Minute, 1024, 1, 1, 1) // the first card of node-001
	if strings.Contains(observe(t, s, problemsPath+"?node=node-001"), "are not read") {
		t.Error("the cards of one node are within the bound")
	}
	if n := len(s.kube.historyGets); n != observeCardsPerPage+8 {
		t.Errorf("%d histories read in all, want the 8 of the node more", n)
	}
}

// TestObserveProblemsTableIsCut: past 200 rows the page says how many there are.
func TestObserveProblemsTableIsCut(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	for i := range maxProblems + 5 {
		s.kube.nodes = append(s.kube.nodes, wholeNode(fmt.Sprintf("down-%03d", i), corev1.ConditionUnknown, s.clk.Now()))
	}
	body := observe(t, s, problemsPath)
	if rows := problemRows(body); len(rows) != maxProblems || !strings.Contains(body, "The first 200 of 205 problems") {
		t.Errorf("%d rows, and the count is there: %v", len(rows), strings.Contains(body, "of 205"))
	}
}

// TestObserveMenuAndOldAddress: Observe is an entry of the Administration
// menu, current on each of its pages, and the old fragmentation address leads
// to the Cards page.
func TestObserveMenuAndOldAddress(t *testing.T) {
	t.Parallel()
	s := observeServer(t)
	for _, p := range []string{"/admin/observe", "/admin/observe/cards", problemsPath, routeObserveTime, cardPath(t, s, "pool-a", 0)} {
		body := s.do(http.MethodGet, p, "root").Body.String()
		if !strings.Contains(body, currentEntry("/admin/observe", "observe", "Observe")) {
			t.Errorf("Observe is not the current entry of %s", p)
		}
		var tabs []string
		nav := regexp.MustCompile(`<nav class="observe-tabs" aria-label="Observe">.*?</nav>`).FindString(body)
		for _, a := range regexp.MustCompile(`>([^<]+)</a>`).FindAllStringSubmatch(nav, -1) {
			tabs = append(tabs, a[1])
		}
		if !slices.Equal(tabs, []string{"Overview", "Cards", "Problems", "Over time"}) {
			t.Errorf("the tabs of %s: %q", p, tabs)
		}
	}
	rec := s.do(http.MethodGet, "/admin/fragmentation", "root")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/observe/cards" {
		t.Errorf("the old address: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// TestProblemsOfAManagedPool: the advice for a pool made by hand is wrong for
// a managed one: the operator makes its device class and its place in the list.
// The page of the pool says what it waits for, and is one step away.
func TestProblemsOfAManagedPool(t *testing.T) {
	t.Parallel()
	for reason, typ := range map[string]string{
		v1alpha1.PoolReasonDeviceClassPreparing: v1alpha1.PoolConditionDeviceClassFound,
		v1alpha1.PoolReasonDeviceClassNotFound:  v1alpha1.PoolConditionDeviceClassFound,
		v1alpha1.PoolReasonNotInPoolList:        v1alpha1.PoolConditionListed,
	} {
		for _, managed := range []bool{true, false} {
			s := observeServer(t)
			s.kube.gpuPools = []v1alpha1.GPUPool{poolObject("pool-a")}
			s.kube.gpuPools[0].Status.Conditions = []metav1.Condition{probCond(typ, metav1.ConditionFalse, reason)}
			if managed {
				s.srv.cfg.ManagedPools = []string{"pool-a"}
			}
			body := observe(t, s, problemsPath)
			link := strings.Contains(body, `<a href="/admin/pools/pool-a">Pool page</a>`)
			says := strings.Contains(textOf(body), "The page of the pool says what it waits for.")
			if link != managed || says != managed || strings.Contains(textOf(body), problemHints[reason].Fix) == managed {
				t.Errorf("%s, managed %v: link %v, sentence %v\n%s", reason, managed, link, says, problemRows(body))
			}
			if file := fmt.Sprint(observeFile(t, s, "/admin/observe/problems.csv")); strings.Contains(file, "The page of the pool says") != managed {
				t.Errorf("%s, managed %v: the file says another thing than the page:\n%s", reason, managed, file)
			}
		}
	}
}

// TestUnknownPoolAdvice: where OpenGPUaaS manages the pools nobody edits a list.
func TestUnknownPoolAdvice(t *testing.T) {
	t.Parallel()
	for _, managed := range []bool{true, false} {
		s := observeServer(t)
		s.srv.cfg.ManagedPoolsSet = managed
		ga := assignment("lost", "pool-a", "", "", v1alpha1.PhaseFailed)
		ga.Namespace, ga.UID, ga.Status.Team = "team-d", "uid-lost", "team-d"
		ga.Status.Conditions = []metav1.Condition{probCond(v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownPool)}
		s.invr.mu.Lock()
		s.invr.assignments = append(s.invr.assignments, ga)
		s.invr.mu.Unlock()
		s.srv.inventory.Expire()
		body := textOf(observe(t, s, problemsPath))
		if strings.Contains(body, "create it on Pools and cards") != managed || strings.Contains(body, "add it to the installation's pool list") == managed {
			t.Errorf("managed %v:\n%s", managed, body)
		}
	}
}
