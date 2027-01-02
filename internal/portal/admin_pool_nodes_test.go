package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	nodesPool = "sim-a.example.com"
	nodesPath = "/admin/pools/" + nodesPool + "/nodes"
)

// poolNodesSite is newPoolSite with an accepted pool of newPoolCard on the nodes
// on; every node with that card: none given. Two cards more are on node-e. A
// reservation of the pool runs on node-a, one of another pool too.
func poolNodesSite(t *testing.T, on ...string) testServer {
	t.Helper()
	s := newPoolSite(t)
	s.invr.slices = append(s.invr.slices, partitionedCards(driverA, "node-e", newPoolCard, 2)...)
	c := acceptedPool(nodesPool)
	c.Spec.Model, c.Spec.AllNodes, c.Spec.Nodes = newPoolCard, len(on) == 0, on
	c.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: len(on) == 0, Nodes: on}
	s.kube.poolClasses[c.Name] = c
	for name, pool := range map[string]string{"runs": nodesPool, "elsewhere": "pool-b"} {
		s.kube.put(runningOn(s, name, pool, "node-a"))
	}
	return s
}

func runningOn(s testServer, name, pool, node string) *v1alpha1.GPUReservation {
	ga := reservedAssignment("team-b", name, s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour))
	ga.Spec.Pool, ga.Status.Node, ga.Status.Device = pool, node, "gpu-0"
	return ga
}

// nodesForm asks for the nodes on; every node: none given.
func nodesForm(on ...string) url.Values {
	if len(on) == 0 {
		return url.Values{formPoolNodes: {poolNodesAll}}
	}
	return url.Values{formPoolNodes: {poolNodesChosen}, formPoolNode: on}
}

const nodesKeep = "What runs there keeps its GPU until it ends. More time is not granted while the node is out of the pool; time asked for with oc is kept, and granted if the node comes back."

// TestPoolNodesConfirmation: every node that comes or goes by its name, and what
// runs where one goes.
func TestPoolNodesConfirmation(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		from, to []string
		want     []string
		not      []string
	}{
		"one more, one less": {[]string{"node-a", "node-b"}, []string{"node-b", "node-e"}, []string{
			"Change the nodes of pool SIM-A-80GB?", "Added: node-e (2 cards).", "Removed: node-a (1 reservation runs there).", nodesKeep,
			"Until the operator accepts the change, the old nodes stay in force.",
			"If this pool is also in a Git file, change the file too: its next sync can change the nodes again, or fail.",
			"It can be undone: choose the old nodes again, unless another pool has taken them meanwhile.",
		}, []string{"node-b"}},
		"nothing runs there":   {[]string{"node-a", "node-b"}, []string{"node-a"}, []string{"Removed: node-b (no reservation runs there)."}, []string{nodesKeep, "Added"}},
		"a list to every node": {[]string{"node-a"}, nil, []string{"From now on every node with this card, also nodes added later. Added now: node-b (1 card), node-e (2 cards)."}, []string{"Removed", nodesKeep}},
		"every node to a list": {nil, []string{"node-b"}, []string{"From now on these nodes only: node-b. A node added later is not in the pool.", "Removed: node-a (1 reservation runs there), node-e (no reservation runs there).", nodesKeep}, []string{"Added"}},
	} {
		s := poolNodesSite(t, tc.from...)
		text, confirm, code := askPool(t, s, nodesPath, nodesForm(tc.to...))
		if code != http.StatusOK || confirm.Get(fieldConfirm) != confirmYes || confirm.Get(fieldSeenUID) != "uid-"+nodesPool || len(poolWrites(s).calls) != 0 {
			t.Fatalf("%s: no confirmation: %d, writes %v\n%s", what, code, poolWrites(s).calls, text)
		}
		for _, want := range tc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s: no %q in\n%s", what, want, text)
			}
		}
		for _, not := range tc.not {
			if strings.Contains(text, not) {
				t.Errorf("%s: %q in\n%s", what, not, text)
			}
		}
	}
	// A reservation on a node that publishes nothing now is not left out, nor a
	// node behind a number; a warning of the operator is a line of its own.
	s := poolNodesSite(t)
	s.kube.put(runningOn(s, "lost", nodesPool, "node-x"))
	s.invr.classes["by-hand"] = class("by-hand", driverA)
	own, err := pools.ManagedPool{Name: nodesPool, UID: "uid-" + nodesPool, Driver: driverA, Attribute: "productName", Model: newPoolCard}.DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	s.invr.classes[nodesPool] = own
	for i := range 30 {
		s.invr.slices = append(s.invr.slices, partitionedCards(driverA, fmt.Sprintf("more-%02d", i), newPoolCard, 1)...)
	}
	text, _, _ := askPool(t, s, nodesPath, nodesForm("node-b"))
	for _, want := range []string{"node-x (1 reservation runs there)", "more-17 (no reservation", "more-29 (no reservation", "Warning: "} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	// A pool that was never accepted has no old nodes in force.
	s = poolNodesSite(t, "node-a")
	c := s.kube.poolClasses[nodesPool]
	c.Status.Accepted, c.Status.Conditions[0].Status, c.Status.Conditions[0].Reason = nil, metav1.ConditionFalse, pools.ReasonPoolNodeTaken
	if text, _, _ = askPool(t, s, nodesPath, nodesForm("node-b")); strings.Contains(text, "the old nodes stay") || !strings.Contains(text, "The operator decides after the write.") {
		t.Errorf("never accepted:\n%s", text)
	}
}

// TestPoolNodesAgainstWhatIsInForce: the nodes asked for last are not those in
// force. Every node that comes or goes is named against both.
func TestPoolNodesAgainstWhatIsInForce(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		inForce, asked, to []string
		want, not          []string
	}{
		"one in force goes": {[]string{"node-a", "node-b"}, []string{"node-b", "node-e"}, []string{"node-b"},
			[]string{"Removed: node-a (1 reservation runs there).", "No longer asked for: node-e (no reservation runs there).", nodesKeep}, []string{"Added", "Stays"}},
		"back to those in force": {[]string{"node-a", "node-b"}, []string{"node-b", "node-e"}, []string{"node-a", "node-b"},
			[]string{"Stays in the pool: node-a.", "No longer asked for: node-e (no reservation runs there)."}, []string{"Added", "Removed", nodesKeep}},
		"both": {[]string{"node-a", "node-b"}, []string{"node-b", "node-e"}, []string{"node-a", "node-b", "node-e"},
			[]string{"Stays in the pool: node-a.", "Asked for already, not in the pool yet: node-e (2 cards)."}, []string{"Added", "Removed"}},
		"every node in force": {nil, []string{"node-a"}, []string{"node-b"},
			[]string{"From now on these nodes only: node-b. A node added later is not in the pool.", "Stays in the pool: node-b.", "Removed: node-a (1 reservation runs there), node-e (no reservation runs there).", nodesKeep}, []string{"Added"}},
		"every node asked": {[]string{"node-a"}, nil, []string{"node-b"},
			[]string{"From now on these nodes only: node-b.", "Asked for already, not in the pool yet: node-b (1 card).", "Removed: node-a (1 reservation runs there).", "No longer asked for: node-e (no reservation runs there).", nodesKeep}, []string{"Added", "Stays"}},
		"to every node": {[]string{"node-a"}, []string{"node-b"}, nil,
			[]string{"Added now: node-e (2 cards).", "Stays in the pool: node-a.", "Asked for already, not in the pool yet: node-b (1 card)."}, []string{"Removed", nodesKeep}},
		"one in force that is not seen now": {[]string{"node-a", "node-gone"}, []string{"node-a"}, []string{"node-a", "node-gone"},
			[]string{"Stays in the pool: node-gone."}, []string{"Added", "Removed"}},
	} {
		s := poolNodesSite(t, tc.asked...)
		s.kube.poolClasses[nodesPool].Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: tc.inForce == nil, Nodes: tc.inForce}
		text, form, code := askPool(t, s, nodesPath, nodesForm(tc.to...))
		if code != http.StatusOK || form.Get(fieldConfirm) != confirmYes {
			t.Errorf("%s: no confirmation: %d\n%s", what, code, text)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s: no %q in\n%s", what, want, text)
			}
		}
		for _, not := range tc.not {
			if strings.Contains(text, not) {
				t.Errorf("%s: %q in\n%s", what, not, text)
			}
		}
		if _, _, code := askPool(t, s, nodesPath, form); code != http.StatusSeeOther || len(poolWrites(s).calls) != 1 {
			t.Errorf("%s: the button: %d, writes %v", what, code, poolWrites(s).calls)
		}
	}
	// Asked for every node, refused for the one of another pool: that one was
	// never here, so it does not go.
	s := poolNodesSite(t)
	s.kube.poolClasses[nodesPool].Status.Accepted = &v1alpha1.PoolClassNodes{Nodes: []string{"node-a"}}
	other := acceptedPool("other.example.com")
	other.Spec.Model, other.Spec.Nodes, other.Status.Accepted.Nodes = newPoolCard, []string{"node-e"}, []string{"node-e"}
	s.kube.poolClasses[other.Name] = other
	if text, _, code := askPool(t, s, nodesPath, nodesForm("node-b")); code != http.StatusOK || !strings.Contains(text, "Removed: node-a (1 reservation runs there).") || strings.Contains(text, "No longer asked for") {
		t.Errorf("the node of another pool: %d\n%s", code, text)
	}
	// Every node is in force, and a pool made by hand selects the cards of one
	// too: that one leaves, with what runs on it.
	s = poolNodesSite(t)
	for _, sl := range s.invr.slices {
		for _, d := range sl.Spec.Devices {
			if sl.Spec.Pool.Name == "node-a" {
				d.Attributes["parentUUID"] = resourcev1.DeviceAttribute{StringValue: new(*d.Attributes["parentUUID"].StringValue + "-by-hand")}
			}
		}
	}
	hand := class("by-hand", driverA)
	hand.Spec.Selectors[0].CEL.Expression = fmt.Sprintf(`device.driver == %q && device.attributes[%q].parentUUID.endsWith("-by-hand")`, driverA, driverA)
	s.invr.classes[hand.Name] = hand
	setNested(poolInstall(s).obj, []any{hand.Name}, "spec", "pools")
	setNested(poolInstall(s).obj, []any{hand.Name}, "status", "appliedSpec", "pools")
	if body := mainContent(s.do("GET", "/admin/pools/"+nodesPool, "root").Body.String()); !strings.Contains(body, "node-a, already in pool") || strings.Contains(body, "node-e, already in pool") {
		t.Fatalf("the pool made by hand has other cards:\n%s", body)
	}
	text, _, code := askPool(t, s, nodesPath, nodesForm("node-b"))
	for _, want := range []string{"Removed: node-a (1 reservation runs there), node-e (no reservation runs there).", nodesKeep} {
		if code != http.StatusOK || !strings.Contains(text, want) {
			t.Errorf("a node in force with cards of a pool made by hand: %d, no %q in\n%s", code, want, text)
		}
	}
	// What is in force changed after the look: asked again.
	s = poolNodesSite(t, "node-b", "node-e")
	_, form, _ := askPool(t, s, nodesPath, nodesForm("node-b"))
	s.kube.poolClasses[nodesPool].Status.Accepted.Nodes = []string{"node-a", "node-b"}
	if text, _, code := askPool(t, s, nodesPath, form); code != http.StatusOK || !strings.Contains(text, changedSinceMark) || len(poolWrites(s).calls) != 0 {
		t.Errorf("other nodes in force: %d, writes %v\n%s", code, poolWrites(s).calls, text)
	}
}

// TestPoolAuditSaysWhatIsInForce: while a change waits, the nodes asked for do
// not say which ones the pool really had.
func TestPoolAuditSaysWhatIsInForce(t *testing.T) {
	t.Parallel()
	for path, ask := range map[string]url.Values{nodesPath: nodesForm("node-e"), deletePath: {}} {
		s := poolDeleteSite(t)
		s.kube.poolClasses[nodesPool].Status.Accepted.Nodes = []string{"node-a", "node-b"}
		_, form, _ := askPool(t, s, path, ask)
		if _, _, code := askPool(t, s, path, form); code != http.StatusSeeOther || !strings.Contains(s.logs.String(), `"inForce":"node-a,node-b"`) {
			t.Errorf("%s: %d, the nodes in force are not in the log", path, code)
		}
	}
}

// refusedPool is a pool that asks for the nodes on and has none.
func refusedPool(s testServer, on ...string) {
	c := poolClass("refused.example.com", metav1.ConditionFalse, pools.ReasonPoolNodeTaken, "Taken.")
	c.Spec.Model, c.Spec.Nodes = newPoolCard, on
	s.kube.poolClasses[c.Name] = c
}

// TestNodeOnlyAskedForIsNotTaken: a pool that asks for a node without having it
// takes it from nobody, and hides it from no confirmation.
func TestNodeOnlyAskedForIsNotTaken(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		from, to []string
		want     string
	}{
		"to every node":   {[]string{"node-a"}, nil, "Added now: node-b (1 card), node-e (2 cards)."},
		"from every node": {nil, []string{"node-b"}, "Removed: node-a (1 reservation runs there), node-e (no reservation runs there)."},
		"to that node":    {[]string{"node-a"}, []string{"node-a", "node-e"}, "Added: node-e (2 cards)."},
	} {
		s := poolNodesSite(t, tc.from...)
		refusedPool(s, "node-a", "node-e")
		if text, _, code := askPool(t, s, nodesPath, nodesForm(tc.to...)); code != http.StatusOK || !strings.Contains(text, tc.want) {
			t.Errorf("%s: %d, no %q in\n%s", what, code, tc.want, text)
		}
		if body := mainContent(s.do("GET", "/admin/pools/"+nodesPool, "root").Body.String()); strings.Contains(body, "already in pool") || strings.Contains(body, `value="node-e" disabled`) {
			t.Errorf("%s: the form says that a node is taken:\n%s", what, body)
		}
	}
	// The same on the form of a new pool, and in the cards without a pool.
	s := poolNodesSite(t, "node-a")
	refusedPool(s, "node-a", "node-e")
	if body := mainContent(s.do("GET", routeAdminNewPool, "root").Body.String()); strings.Contains(body, `value="node-e" disabled`) || !strings.Contains(body, `value="node-a" disabled`) {
		t.Errorf("a new pool:\n%s", body)
	}
	form := newPoolForm(formPoolName, "third.example.com", formPoolNodes, poolNodesChosen, formPoolNode, "node-e")
	if text, confirm, code := askNewPool(t, s, form); code != http.StatusOK || confirm.Get(fieldConfirm) != confirmYes {
		t.Errorf("a new pool on it: %d\n%s", code, text)
	}
	if _, models, body := poolLines(t, s); !slices.ContainsFunc(models, func(m string) bool {
		return strings.Contains(m, newPoolCard) && strings.Contains(m, "3 cards on 2 nodes")
	}) {
		t.Errorf("the cards without a pool: %q\n%s", models, textOf(body))
	}
}

func TestPoolNodesWrite(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		change func(testServer, *fakePoolWrites)
		code   int
		flash  string
		page   string
		writes int
	}{
		"done":       {code: 303, flash: "pool-nodes-changed", writes: 1},
		"event lost": {change: func(s testServer, _ *fakePoolWrites) { s.srv.kube = noEvents{s.srv.kube} }, code: 303, flash: "pool-nodes-changed", writes: 1},
		"the operator reported meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { w.before = nil; status(s) }
		}, code: 303, flash: "pool-nodes-changed", writes: 2},
		"it moves always": {change: func(s testServer, w *fakePoolWrites) { w.before = func() { status(s) } },
			code: 409, page: "The pool is changing. Nothing was changed. Try again.", writes: 3},
		"a reservation came meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); s.kube.put(runningOn(s, "late", nodesPool, "node-a")) }
		}, code: 409, page: "Nothing was changed. Look at it again.", writes: 1},
		"another administrator meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); s.kube.poolClasses[nodesPool].Generation++ }
		}, code: 409, page: "Nothing was changed. Look at it again.", writes: 1},
		"the right goes meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); revokeAll(s, poolManagerRules[4]) }
		}, code: 403, page: "You may not do this any more. Nothing was changed.", writes: 1},
		"the reviews fail meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); s.sar.mu.Lock(); s.sar.failNamespaces = []string{""}; s.sar.mu.Unlock() }
		}, code: 503, page: "Nothing was changed. Try again.", writes: 1},
		"deleted meanwhile": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { status(s); s.kube.poolClasses[nodesPool].DeletionTimestamp = &metav1.Time{Time: s.clk.Now()} }
		}, code: 303, writes: 1},
		"the answer lost, and it is there": {change: func(_ testServer, w *fakePoolWrites) { w.err, w.lands = context.DeadlineExceeded, true },
			code: 303, flash: "pool-nodes-changed", writes: 1},
		"the answer lost, and it is not there": {change: func(_ testServer, w *fakePoolWrites) { w.err = errors.New("dial secret-host") },
			code: 502, page: "Change not confirmed. Open the page of the pool in a minute before you try again.", writes: 1},
		"refused by the cluster": {change: func(_ testServer, w *fakePoolWrites) {
			w.err = apierrors.NewForbidden(classGR, nodesPool, errors.New("secret-host"))
		}, code: 403, page: "The cluster refused this change with your rights. Nothing was changed.", writes: 1},
	} {
		s := poolNodesSite(t, "node-a", "node-b")
		_, form, _ := askPool(t, s, nodesPath, nodesForm("node-b", "node-e"))
		w := poolWrites(s)
		if tc.change != nil {
			tc.change(s, w)
		}
		rec := s.adminPost(t, nodesPath, "root", form, true)
		text, flash := textOf(mainContent(rec.Body.String())), flashOf(rec)
		if rec.Code != tc.code || flash != tc.flash || !strings.Contains(text, tc.page) || strings.Contains(text, "secret-host") || len(w.calls) != tc.writes {
			t.Errorf("%s: %d %q, writes %v, want %d %q %q\n%s", what, rec.Code, flash, w.calls, tc.code, tc.flash, tc.page, text)
		}
		if to := rec.Header().Get("Location"); rec.Code == http.StatusSeeOther && to != "/admin/pools/"+nodesPool {
			t.Errorf("%s: goes to %s", what, to)
		}
		if events := len(s.kube.recorded); what != "event lost" && (events == 1) != (tc.flash != "") {
			t.Errorf("%s: %d events", what, events)
		}
	}
	for what, tc := range map[string]struct {
		from, to []string
		patch    string
	}{
		"to a list":       {nil, []string{"node-e", "node-b"}, `"spec":{"allNodes":null,"nodes":["node-b","node-e"]}`},
		"to every node":   {[]string{"node-a"}, nil, `"spec":{"allNodes":true,"nodes":null}`},
		"to another list": {[]string{"node-a"}, []string{"node-b"}, `"spec":{"allNodes":null,"nodes":["node-b"]}`},
	} {
		s := poolNodesSite(t, tc.from...)
		_, form, _ := askPool(t, s, nodesPath, nodesForm(tc.to...))
		_, _, code := askPool(t, s, nodesPath, form)
		w := poolWrites(s)
		if code != http.StatusSeeOther || len(w.patches) != 1 || !strings.Contains(w.patches[0].body, tc.patch) {
			t.Fatalf("%s: %d, %v", what, code, w.patches)
		}
		if trail := trailOf(s.kube.poolClasses[nodesPool]); len(trail) != 1 || trail[0].By != "root" || trail[0].What != "Nodes changed" {
			t.Errorf("%s: the trail %+v", what, trail)
		}
		if ev := s.kube.recorded; len(ev) != 1 || ev[0].Reason != reasonAdminPoolNodes || ev[0].InvolvedObject.UID != "uid-"+nodesPool {
			t.Errorf("%s: events %+v", what, ev)
		}
		// Pressed twice: it is like this already.
		if rec := s.adminPost(t, nodesPath, "root", form, true); rec.Code != http.StatusSeeOther || flashOf(rec) != "pool-as-wanted" || len(w.calls) != 1 {
			t.Errorf("%s: the second press: %d, writes %v", what, rec.Code, w.calls)
		}
	}
}

// flashOf is the result that rec announces to the next page.
func flashOf(rec *httptest.ResponseRecorder) string {
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			return c.Value
		}
	}
	return ""
}

// status is a report of the operator on the pool, which changes no decision.
func status(s testServer) {
	c := s.kube.poolClasses[nodesPool].DeepCopy()
	c.ResourceVersion += "0"
	s.kube.poolClasses[nodesPool] = c
}

// TestPoolNodesAsksAgain: what the administrator decides on changed after the
// look.
func TestPoolNodesAsksAgain(t *testing.T) {
	t.Parallel()
	for what, change := range map[string]func(testServer, url.Values){
		"a reservation came": func(s testServer, _ url.Values) { s.kube.put(runningOn(s, "late", nodesPool, "node-a")) },
		"other nodes":        func(_ testServer, f url.Values) { f[formPoolNode] = []string{"node-a"} },
		"another pool":       func(s testServer, _ url.Values) { s.kube.poolClasses[nodesPool].UID = "uid-2" },
		"another version":    func(s testServer, _ url.Values) { s.kube.poolClasses[nodesPool].Generation++ },
		"a card more": func(s testServer, _ url.Values) {
			s.invr.slices = slices.Concat(partitionedCards(driverA, "node-a", newPoolCard, 2), partitionedCards(driverA, "node-b", newPoolCard, 1), partitionedCards(driverA, "node-e", newPoolCard, 3))
		},
		"yes without the lines": func(_ testServer, f url.Values) { f.Del(fieldSeen) },
	} {
		s := poolNodesSite(t, "node-a", "node-b")
		_, form, _ := askPool(t, s, nodesPath, nodesForm("node-b", "node-e"))
		change(s, form)
		text, _, code := askPool(t, s, nodesPath, form)
		if code != http.StatusOK || !strings.Contains(text, changedSinceMark) || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s: %d, writes %v\n%s", what, code, poolWrites(s).calls, text)
		}
	}
}

// TestPoolNodesForm: the nodes of the pool are ticked, one that publishes nothing
// now stays unless it is unticked, and one of another pool cannot be chosen.
func TestPoolNodesForm(t *testing.T) {
	t.Parallel()
	s := poolNodesSite(t, "node-a", "node-gone")
	other := acceptedPool("other.example.com")
	other.Spec.Model, other.Spec.Nodes, other.Status.Accepted.Nodes = newPoolCard, []string{"node-b"}, []string{"node-b"}
	s.kube.poolClasses[other.Name] = other
	body := mainContent(s.do("GET", "/admin/pools/"+nodesPool, "root").Body.String())
	for _, want := range []string{`action="` + nodesPath + `"`, `value="chosen" checked>`, `name="node" value="node-a" checked>`, `name="node" value="node-gone" checked>`, `name="node" value="node-b" disabled>`, `name="node" value="node-e">`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %s in\n%s", want, body)
		}
	}
	if text := textOf(body); !strings.Contains(text, "node-gone, not seen now, or outside OpenGPUaaS") || !strings.Contains(text, "node-e, 2 cards") || strings.Contains(text, "node-c") {
		t.Errorf("the nodes:\n%s", text)
	}
	// Kept when it stays ticked, also beside a change.
	if text, _, code := askPool(t, s, nodesPath, nodesForm("node-a", "node-e", "node-gone")); code != http.StatusOK || !strings.Contains(text, "Added: node-e (2 cards).") || strings.Contains(text, "Removed") {
		t.Errorf("a node not seen now is lost: %d\n%s", code, text)
	}
	if text, _, _ := askPool(t, s, nodesPath, nodesForm("node-a")); !strings.Contains(text, "Removed: node-gone (no reservation runs there).") {
		t.Errorf("unticked:\n%s", text)
	}
	// "Every node" with the ticks of the page left as they were is no riddle;
	// with other ticks it is.
	if text, _, code := askPool(t, s, nodesPath, url.Values{formPoolNodes: {poolNodesAll}, formPoolNode: {"node-a", "node-gone"}}); code == http.StatusUnprocessableEntity && strings.Contains(text, "You ticked nodes") {
		t.Errorf("the page's own ticks are refused:\n%s", text)
	}
	// The page's own ticks after somebody else changed the pool: he ticked none.
	if text, _, code := askPool(t, s, nodesPath, url.Values{formPoolNodes: {poolNodesAll}, formPoolNode: {"node-a"}}); code != http.StatusUnprocessableEntity || !strings.Contains(text, "If you ticked none, somebody changed the pool meanwhile: load its page again.") {
		t.Errorf("ticks of an older page: %d\n%s", code, text)
	}
	for what, tc := range map[string]struct {
		form url.Values
		want string
	}{
		"no choice":             {url.Values{}, "Choose every node, or only some."},
		"no node":               {url.Values{formPoolNodes: {poolNodesChosen}}, "Tick at least one node."},
		"every node, and ticks": {url.Values{formPoolNodes: {poolNodesAll}, formPoolNode: {"node-e"}}, "You ticked nodes and chose every node. Choose one of the two."},
		"another card's node":   {nodesForm("node-c"), "Node node-c has no card of this model now"},
		"another pool's node":   {nodesForm("node-a", "node-b"), "node-b"},
		"markup":                {nodesForm("<b>x"), "has no card of this model now"},
	} {
		tc.form.Set(fieldConfirm, confirmYes)
		text, _, code := askPool(t, s, nodesPath, tc.form)
		if code != http.StatusUnprocessableEntity || !strings.Contains(text, tc.want) || !strings.Contains(text, "Nothing was changed.") || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s: %d, writes %v, want %q\n%s", what, code, poolWrites(s).calls, tc.want, text)
		}
	}
	// What was ticked comes back with the refusal.
	if rec := s.adminPost(t, nodesPath, "root", nodesForm("node-a", "node-b", "node-e"), true); !strings.Contains(rec.Body.String(), `name="node" value="node-e" checked>`) || !strings.Contains(rec.Body.String(), "<details class=\"advanced\" id=\"nodes\" open>") {
		t.Errorf("the ticks are lost:\n%s", mainContent(rec.Body.String()))
	}
}

// TestPoolNodesGuards: each write asks its own right, at the form and at the
// button, and what cannot be read stops it.
func TestPoolNodesGuards(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		change func(testServer)
		code   int
	}{
		"no cluster administrator any more": {func(s testServer) { revokeAll(s, poolManagerRules[0]) }, 403},
		"the right to change is gone":       {func(s testServer) { revokeAll(s, poolManagerRules[4]) }, 403},
		"the marker is gone":                {func(s testServer) { revokeAll(s, poolManagerRules[3]) }, 403},
		"the reviews fail":                  {func(s testServer) { s.sar.mu.Lock(); s.sar.failNamespaces = []string{""}; s.sar.mu.Unlock() }, 503},
		"the protection sees no change": {func(s testServer) {
			setNested(s.kube.poolGuard["ValidatingAdmissionPolicy"], []any{map[string]any{"apiGroups": []any{"opengpuaas.io"}, "apiVersions": []any{"*"}, "operations": []any{"CREATE", "DELETE"}, "resources": []any{"gpupoolclasses"}}},
				"spec", "matchConstraints", "resourceRules")
		}, 503},
		"the reservations unread": {func(s testServer) {
			s.kube.listErrs = map[string]error{"*v1alpha1.GPUReservationList": errors.New("no")}
		}, 503},
		"the cards unread": {func(s testServer) { s.invr.listErr = errors.New("no") }, 503},
		"the pools unread": {func(s testServer) { s.srv.poolClasses.(*fakePoolList).err = errors.New("no") }, 503},
		"the pool is gone": {func(s testServer) { delete(s.kube.poolClasses, nodesPool) }, 404},
		"the pool goes": {func(s testServer) {
			s.kube.poolClasses[nodesPool].DeletionTimestamp = &metav1.Time{Time: s.clk.Now()}
		}, 303},
		"another pool took the node": {func(s testServer) {
			o := acceptedPool("other.example.com")
			o.Spec.Model, o.Spec.Nodes, o.Status.Accepted.Nodes = newPoolCard, []string{"node-e"}, []string{"node-e"}
			s.kube.poolClasses[o.Name] = o
		}, 422},
	} {
		s := poolNodesSite(t, "node-a", "node-b")
		_, form, _ := askPool(t, s, nodesPath, nodesForm("node-b", "node-e"))
		tc.change(s)
		if text, _, code := askPool(t, s, nodesPath, form); code != tc.code || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s: %d, want %d, writes %v\n%s", what, code, tc.code, poolWrites(s).calls, text)
		}
		// Nor is there a confirmation to look at without the right.
		if text, confirm, code := askPool(t, s, nodesPath, nodesForm("node-b")); tc.code == http.StatusForbidden && (code != tc.code || confirm.Get(fieldConfirm) != "") {
			t.Errorf("%s: asked to confirm: %d\n%s", what, code, text)
		}
	}
	s := poolNodesSite(t, "node-a", "node-b")
	for _, user := range []string{"alice", "mallory"} {
		if rec := s.adminPost(t, nodesPath, user, nodesForm("node-b"), true); !isNotFoundPage(rec) {
			t.Errorf("%s: %d", user, rec.Code)
		}
	}
	if rec := s.adminPost(t, "/admin/pools/Not_A_Name/nodes", "root", nodesForm("node-b"), true); rec.Code != http.StatusNotFound {
		t.Errorf("a name no pool can have: %d", rec.Code)
	}
	// No form for who may not change it, nor for a pool that goes.
	revokeAll(s, poolManagerRules[4])
	if body := s.do("GET", "/admin/pools/"+nodesPool, "root").Body.String(); strings.Contains(body, nodesPath) || !strings.Contains(textOf(body), "Only a cluster administrator creates a pool, changes its nodes or deletes it.") {
		t.Error("offered to who may not")
	}
	s = managedPoolSite(t)
	if body := s.do("GET", "/admin/pools/old.example.com", "root").Body.String(); strings.Contains(body, "/nodes\"") {
		t.Error("offered for a pool that goes")
	}
}
