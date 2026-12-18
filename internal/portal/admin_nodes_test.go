package portal

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// fakeNodes stands for the API server behind the administrator's own token
// for the GPU nodes: the whole GPUs a node advertises, the pods that use
// them, and the label patches, each call recorded with its token.
type fakeNodes struct {
	mu   sync.Mutex
	gpus map[string]int64
	// uids are the nodes' UIDs ("uid-" and the name by default); gone are
	// nodes deleted (read: NotFound).
	uids     map[string]types.UID
	gone     map[string]bool
	pods     map[string][]string
	podsErr  error
	patchErr error
	reads    []string
	patches  []patchCall
}

func (f *fakeNodes) Node(_ context.Context, token, node string) (NodeFacts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, token)
	if f.gone[node] {
		return NodeFacts{}, apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, node)
	}
	uid := f.uids[node]
	if uid == "" {
		uid = types.UID("uid-" + node)
	}
	return NodeFacts{UID: uid, GPUs: f.gpus[node]}, nil
}

func (f *fakeNodes) GPUPods(_ context.Context, token, node string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, token)
	return slices.Clone(f.pods[node]), f.podsErr
}

func (f *fakeNodes) Patch(_ context.Context, token, node string, body []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches = append(f.patches, patchCall{token: token, name: node, body: string(body)})
	return f.patchErr
}

func (f *fakeNodes) made() []patchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.patches)
}

func (f *fakeNodes) tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reads)
}

// newNodeServer is the Pools page of an administrator who may patch nodes,
// over the fixture's two GPU nodes: node-a (pool-a, two cards) and node-b
// (pool-b, one card).
func newNodeServer(t *testing.T) (testServer, *fakeNodes) {
	t.Helper()
	s := newWriteServer(t)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", verbPatch, "", resourceNodes, "", ""})
	s.sar.mu.Unlock()
	f := &fakeNodes{gpus: map[string]int64{}, pods: map[string][]string{}, uids: map[string]types.UID{}, gone: map[string]bool{}}
	s.srv.SetNodeClient(f)
	return s, f
}

// switchStack sets the policy parameter switchGPUStack to v ("" removes it);
// unreadable makes the policy parameters fail to read.
func switchStack(s testServer, v string, unreadable bool) {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if unreadable {
		s.kube.paramsFailFrom = 1
		return
	}
	if s.kube.params.Data == nil {
		s.kube.params.Data = map[string]string{}
	}
	if v == "" {
		delete(s.kube.params.Data, pools.ParamSwitchGPUStack)
		return
	}
	s.kube.params.Data[pools.ParamSwitchGPUStack] = v
}

// outside labels node opengpuaas.io/managed=false for the inventory and
// publishes st in pool's status.unmanagedNodes.
func outside(s testServer, node, pool string, st *v1alpha1.UnmanagedNodeStatus) {
	s.invr.mu.Lock()
	s.invr.unmanaged = append(s.invr.unmanaged, node)
	s.invr.mu.Unlock()
	published(s, pool, st)
}

// published puts st in pool's status.unmanagedNodes.
func published(s testServer, pool string, st *v1alpha1.UnmanagedNodeStatus) {
	if st == nil {
		return
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	for i := range s.kube.gpuPools {
		if s.kube.gpuPools[i].Name == pool {
			s.kube.gpuPools[i].Status.UnmanagedNodes = append(s.kube.gpuPools[i].Status.UnmanagedNodes, *st)
		}
	}
}

// heldOn is a reservation holding a device on node, ending at end.
func heldOn(s testServer, ns, name, node string, end time.Time) {
	ga := reservedAssignment(ns, name, s.clk.Now().Add(-time.Hour), end)
	ga.Status.Node, ga.Status.ResourcePool = node, node
	s.kube.put(ga)
}

func nodesSection(t *testing.T, s testServer) string {
	t.Helper()
	rec := s.do("GET", routeAdminPools, "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", routeAdminPools, rec.Code, rec.Body.String())
	}
	return section(t, rec.Body.String(), "nodes")
}

// TestAdminNodesListEachGPUNode: Pools and cards lists each GPU node once
// with its switch "Managed by OpenGPUaaS", on, which leads to the
// confirmation of taking it out; the cards and reservations it holds are
// said in plain words.
func TestAdminNodesListEachGPUNode(t *testing.T) {
	t.Parallel()
	s, _ := newNodeServer(t)
	heldOn(s, "team-b", "held", "node-a", s.clk.Now().Add(2*time.Hour))
	nodes := nodesSection(t, s)
	for _, want := range []string{
		`id="node-node-a"`, `id="node-node-b"`,
		`action="/admin/nodes/node-a/managed"`, `name="managed" value="false"`,
		`role="switch" aria-checked="true"`, "Managed by OpenGPUaaS",
		// Each switch names its node, for a screen reader moving by controls.
		`aria-label="Managed by OpenGPUaaS: node node-a"`, `aria-label="Managed by OpenGPUaaS: node node-b"`,
		`data-reservations="1"`,
	} {
		if !strings.Contains(nodes, want) {
			t.Errorf("the nodes lack %q:\n%s", want, nodes)
		}
	}
	text := textOf(nodes)
	for _, want := range []string{"Node node-a", "2 cards", "1 reservation", "Node node-b", "1 card"} {
		if !strings.Contains(text, want) {
			t.Errorf("the nodes do not say %q: %s", want, text)
		}
	}
	if strings.Count(nodes, `id="node-node-a"`) != 1 {
		t.Error("node-a listed more than once")
	}
}

// TestAdminNodeOutsideIsAGreyedCard: a node outside OpenGPUaaS is a greyed
// card with its GPU setup in plain words (switching on here): "Not managed -
// N whole GPUs for other applications" once the controller publishes
// WholeCards (W22 section 6), N read with the administrator's token (else
// its cards); its phase in plain words and a link to the guide; the switch
// is off and leads back.
func TestAdminNodeOutsideIsAGreyedCard(t *testing.T) {
	t.Parallel()
	end := time.Date(2026, 12, 15, 18, 40, 0, 0, time.UTC)
	for _, tt := range []struct {
		name, phase string
		labelled    bool
		gpus        int64
		st          *v1alpha1.UnmanagedNodeStatus
		line        string
	}{
		{name: "leaving", labelled: true, phase: "Leaving OpenGPUaaS - 2 reservations left, last ends 15 Dec 18:40 UTC",
			st:   &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseDraining, Reservations: 2, LastEnd: &metav1.Time{Time: end}},
			line: "Its GPU setup changes to whole cards once the last reservation ends."},
		{name: "leaving without an end", labelled: true, phase: "Leaving OpenGPUaaS - 1 reservation left, with no end date",
			st:   &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseDraining, Reservations: 1},
			line: "Its GPU setup changes to whole cards once the last reservation ends."},
		{name: "not managed", labelled: true, gpus: 4, phase: "Not managed",
			st: &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged, GPUStack: v1alpha1.GPUStackWholeCards}, line: "Not managed - 4 whole GPUs for other applications"},
		{name: "whole GPUs unread: its cards", labelled: true, phase: "Not managed",
			st: &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged, GPUStack: v1alpha1.GPUStackWholeCards}, line: "Not managed - 1 whole GPU for other applications"},
		{name: "not published yet", labelled: true, phase: "Not managed", line: "Waiting for OpenGPUaaS to change its GPU setup to whole cards."},
		{name: "coming back", gpus: 4, phase: "Coming back - waiting for 1 pod to stop",
			st: &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseReturning, GPUPods: 1}, line: "Coming back"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, f := newNodeServer(t)
			switchStack(s, "true", false)
			f.gpus["node-b"] = tt.gpus
			if tt.labelled {
				outside(s, "node-b", "pool-b", tt.st)
			} else {
				published(s, "pool-b", tt.st)
			}
			card := regexpFind(t, nodesSection(t, s), `(?s)<li[^>]* id="node-node-b".*?</li>`)
			if !strings.Contains(card, "node-outside") {
				t.Errorf("not greyed: %s", card)
			}
			text := textOf(card)
			for _, want := range []string{tt.line, tt.phase, "How to use it"} {
				if !strings.Contains(text, want) {
					t.Errorf("the card does not say %q: %s", want, text)
				}
			}
			if !strings.Contains(card, `href="/admin/guide#nodes-outside-opengpuaas"`) {
				t.Errorf("no link to the guide: %s", card)
			}
			if tt.labelled && (!strings.Contains(card, `aria-checked="false"`) || !strings.Contains(card, `name="managed" value="true"`)) {
				t.Errorf("the switch is not off, or does not lead back: %s", card)
			}
			for _, tok := range f.tokens() {
				if tok != tokenRoot {
					t.Errorf("a node read used %q, not the administrator's token", tok)
				}
			}
		})
	}
}

// TestAdminNodesWithoutTheRight: an administrator who may not patch nodes
// sees the nodes but no working switch, with the reason.
func TestAdminNodesWithoutTheRight(t *testing.T) {
	t.Parallel()
	s, _ := newNodeServer(t)
	s.sar.revoke(rule{"group:portal-admins", verbPatch, "", resourceNodes, "", ""})
	nodes := nodesSection(t, s)
	if strings.Contains(nodes, `action="/admin/nodes/`) || !strings.Contains(textOf(nodes), "Only an administrator who may change nodes") {
		t.Errorf("a switch is offered, or no reason given:\n%s", nodes)
	}
}

// TestAdminNodeRoutesRefuseNonAdmins: the confirmation and the switch answer
// 404 to a user who is not an administrator, and nothing is patched.
func TestAdminNodeRoutesRefuseNonAdmins(t *testing.T) {
	t.Parallel()
	s, f := newNodeServer(t)
	if rec := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("GET by alice: %d, want 404", rec.Code)
	}
	if rec := s.adminPost(t, "/admin/nodes/node-a/managed", "alice", nodeForm("false", ""), true); rec.Code != http.StatusNotFound {
		t.Errorf("POST by alice: %d, want 404", rec.Code)
	}
	if p := f.made(); len(p) != 0 {
		t.Errorf("patched for a user: %v", p)
	}
}

// nodeForm is a confirmed switch to to from from, drawn with switching GPU
// setups off (the fixture's parameters have no switchGPUStack) for node-a
// (the fake's UID uid-node-a).
func nodeForm(to, from string) url.Values {
	return url.Values{formManaged: {to}, formFrom: {from}, fieldConfirm: {confirmYes}, formStack: {"off"}, fieldUID: {"uid-node-a"}}
}

// TestAdminNodeOffConfirmation: taking a node out asks first, in plain
// words: what stops, the reservations left with the last end and a link to
// delete each now, the change to whole cards and the reboot, and that it can
// be undone (switching GPU setups on). The page writes nothing.
func TestAdminNodeOffConfirmation(t *testing.T) {
	t.Parallel()
	s, f := newNodeServer(t)
	switchStack(s, "true", false)
	heldOn(s, "team-b", "early", "node-a", time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC))
	heldOn(s, "team-a", "late", "node-a", time.Date(2026, 12, 15, 18, 40, 0, 0, time.UTC))
	heldOn(s, "team-a", "elsewhere", "node-b", time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC))
	rec := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	body := mainContent(rec.Body.String())
	wantInOrder(t, "confirmation", body,
		"<h1>Take node node-a out of OpenGPUaaS?</h1>",
		"No new reservation is placed on its 2 cards",
		"2 reservations left run to their end; the last ends",
		// With the uid, as every other delete link: a reservation deleted and
		// created again with the same name is refused, not shown.
		`href="/admin/assignments/team-b/early/delete?uid=`+string(s.kube.get("team-b", "early").UID)+`"`, "Delete now",
		`href="/admin/assignments/team-a/late/delete?uid=`+string(s.kube.get("team-a", "late").UID)+`"`,
		"whole cards", "one reboot of the node on some clouds",
		"It can be undone",
		`<form method="post" action="/admin/nodes/node-a/managed"`,
		`name="managed" value="false"`, `name="confirm" value="yes"`,
		"Take out of OpenGPUaaS</button>",
		`href="/admin/pools#nodes">Cancel</a>`,
	)
	if strings.Contains(body, "elsewhere") {
		t.Error("a reservation of another node is listed")
	}
	if p := f.made(); len(p) != 0 {
		t.Errorf("the confirmation patched: %v", p)
	}
}

// TestAdminNodeOffHoldersByEnd: the reservations left are listed by their
// end, the one without an end last, whatever order the store lists them in;
// equal ends by namespace and name.
func TestAdminNodeOffHoldersByEnd(t *testing.T) {
	t.Parallel()
	s, _ := newNodeServer(t)
	at := time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)
	forever := reservedAssignment("team-a", "a-forever", s.clk.Now().Add(-time.Hour), at)
	forever.Status.Node, forever.Status.ResourcePool = "node-a", "node-a"
	forever.Status.ExpiresAt, forever.Spec.Duration = nil, nil
	s.kube.put(forever)
	heldOn(s, "team-a", "b-late", "node-a", at.Add(2*time.Hour))
	heldOn(s, "team-b", "c-tie", "node-a", at)
	heldOn(s, "team-a", "d-tie", "node-a", at)
	rec := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	wantInOrder(t, "holders", mainContent(rec.Body.String()),
		"team-a/d-tie", "team-b/c-tie", "team-a/b-late", "team-a/a-forever")
}

// TestAdminNodeOffEndlessCounted: the confirmation counts the reservations
// with no end date: one is "it", two or more are counted.
func TestAdminNodeOffEndlessCounted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		endless []string
		want    string
	}{
		{name: "one", endless: []string{"forever-a"},
			want: "1 reservation left run to their end; one has no end date. Delete it below to free the node."},
		{name: "two", endless: []string{"forever-a", "forever-b"},
			want: "2 reservations left run to their end; 2 have no end date. Delete them below to free the node."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newNodeServer(t)
			for _, name := range tc.endless {
				ga := reservedAssignment("team-a", name, s.clk.Now().Add(-time.Hour), s.clk.Now())
				ga.Status.Node, ga.Status.ResourcePool = "node-a", "node-a"
				ga.Status.ExpiresAt, ga.Spec.Duration = nil, nil
				s.kube.put(ga)
			}
			rec := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "root")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
			}
			if text := textOf(mainContent(rec.Body.String())); !strings.Contains(text, tc.want) {
				t.Errorf("the confirmation does not say %q: %s", tc.want, text)
			}
		})
	}
}

// TestAdminNodeOffPatchesWithTheAdminToken: the confirmed switch sends one
// merge patch of the label only, with the administrator's own token, logs
// one admin write line, records an event on the Node, and shows its result
// on Pools and cards.
func TestAdminNodeOffPatchesWithTheAdminToken(t *testing.T) {
	t.Parallel()
	s, f := newNodeServer(t)
	rec := s.adminPost(t, "/admin/nodes/node-a/managed", "root", nodeForm("false", "true"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != routeAdminPools+"#nodes" {
		t.Fatalf("POST: %d to %q: %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	p := f.made()
	if len(p) != 1 || p[0].token != tokenRoot || p[0].name != "node-a" || p[0].body != `{"metadata":{"uid":"uid-node-a","labels":{"opengpuaas.io/managed":"false"}}}` {
		t.Fatalf("patches %+v, want one label patch of node-a with the administrator's token", p)
	}
	if n := strings.Count(s.logs.String(), `"msg":"admin write"`); n != 1 ||
		!strings.Contains(s.logs.String(), `"resource":"nodes","object":"node-a"`) || !strings.Contains(s.logs.String(), `"to":"false"`) {
		t.Errorf("%d admin write lines, want one for the node:\n%s", n, s.logs.String())
	}
	s.kube.mu.Lock()
	events := slices.Clone(s.kube.recorded)
	s.kube.mu.Unlock()
	if len(events) != 1 || events[0].Reason != reasonAdminNodeUnmanaged || events[0].InvolvedObject.Kind != "Node" ||
		events[0].InvolvedObject.Name != "node-a" || !strings.Contains(events[0].Message, "by root") {
		t.Errorf("events %+v, want one on node-a by root", events)
	}
	flash := ""
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			flash = c.Value
		}
	}
	page := s.do("GET", routeAdminPools, "root", "Cookie", flashCookie+"="+flash).Body.String()
	if !strings.Contains(page, "taken out of OpenGPUaaS") {
		t.Errorf("Pools and cards does not show the result (flash %q)", flash)
	}
}

// regexpFind returns the first match of pattern in body, failing without one.
func regexpFind(t *testing.T, body, pattern string) string {
	t.Helper()
	m := regexp.MustCompile(pattern).FindString(body)
	if m == "" {
		t.Fatalf("no match of %s in:\n%s", pattern, body)
	}
	return m
}

// TestAdminNodeBackRefusedWhilePodsUseGPUs (decision D2): bringing a node
// back is refused while pods use its whole GPUs, read live with the
// administrator's token; the confirmation and the refused write list them.
func TestAdminNodeBackRefusedWhilePodsUseGPUs(t *testing.T) {
	t.Parallel()
	s, f := newNodeServer(t)
	outside(s, "node-b", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged})
	f.pods["node-b"] = []string{"ml/train-1", "web/infer-2"}
	rec := s.do("GET", "/admin/nodes/node-b/managed?managed=true", "root")
	body := mainContent(rec.Body.String())
	if rec.Code != http.StatusOK || strings.Contains(body, `name="confirm" value="yes"`) {
		t.Fatalf("GET: %d, the form is offered while pods run:\n%s", rec.Code, textOf(body))
	}
	wantInOrder(t, "refusal", body, "<h1>Bring node node-b back to OpenGPUaaS?</h1>",
		"2 pods use the node&#39;s whole GPUs", "ml/train-1", "web/infer-2")
	rec = s.adminPost(t, "/admin/nodes/node-b/managed", "root", nodeForm("true", "false"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "ml/train-1") {
		t.Errorf("POST: %d, want 409 with the pods:\n%s", rec.Code, textOf(mainContent(rec.Body.String())))
	}
	if p := f.made(); len(p) != 0 {
		t.Errorf("patched while pods use the GPUs: %v", p)
	}
	for _, tok := range f.tokens() {
		if tok != tokenRoot {
			t.Errorf("the pods were read with %q, not the administrator's token", tok)
		}
	}
	// Unreadable pods are no "none" (E13): refused too.
	f.mu.Lock()
	f.pods["node-b"], f.podsErr = nil, errors.New("connection refused")
	f.mu.Unlock()
	if rec := s.adminPost(t, "/admin/nodes/node-b/managed", "root", nodeForm("true", "false"), true); rec.Code == http.StatusSeeOther || len(f.made()) != 0 {
		t.Errorf("POST with the pods unreadable: %d, patches %v", rec.Code, f.made())
	}
}

// TestAdminNodeBackPatches: with no pod on its whole GPUs, the confirmed
// switch back sets the label to true, with the node's UID as precondition
// (a node switched to whole cards, switching on).
func TestAdminNodeBackPatches(t *testing.T) {
	t.Parallel()
	s, f := newNodeServer(t)
	switchStack(s, "true", false)
	outside(s, "node-b", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged, GPUStack: v1alpha1.GPUStackWholeCards})
	rec := s.do("GET", "/admin/nodes/node-b/managed?managed=true", "root")
	wantInOrder(t, "confirmation", mainContent(rec.Body.String()), "<h1>Bring node node-b back to OpenGPUaaS?</h1>",
		"one reboot of the node on some clouds", "It can be undone", `name="confirm" value="yes"`, "Bring back to OpenGPUaaS</button>")
	form := nodeForm("true", "false")
	form.Set(formStack, "on")
	form.Set(fieldUID, "uid-node-b")
	rec = s.adminPost(t, "/admin/nodes/node-b/managed", "root", form, true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST: %d %s", rec.Code, textOf(mainContent(rec.Body.String())))
	}
	if p := f.made(); len(p) != 1 || p[0].token != tokenRoot || p[0].body != `{"metadata":{"uid":"uid-node-b","labels":{"opengpuaas.io/managed":"true"}}}` {
		t.Errorf("patches %+v, want the label set to true with the administrator's token", p)
	}
}

// TestAdminNodeSwitchRefusals: no right to patch nodes (403), a node that is
// not a GPU node of OpenGPUaaS (404), a value other than true or false
// (400), a label changed since the confirmation (409), an unconfirmed post
// (the confirmation again): nothing is patched.
func TestAdminNodeSwitchRefusals(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		path string
		form url.Values
		prep func(s testServer)
		code int
		says string
	}{
		{name: "no right", path: "/admin/nodes/node-a/managed", form: nodeForm("false", "true"), code: http.StatusForbidden, says: "may change nodes",
			prep: func(s testServer) { s.sar.revoke(rule{"group:portal-admins", verbPatch, "", resourceNodes, "", ""}) }},
		{name: "not a GPU node", path: "/admin/nodes/master-0/managed", form: nodeForm("false", "true"), code: http.StatusNotFound, says: "not a GPU node"},
		{name: "bad value", path: "/admin/nodes/node-a/managed", form: nodeForm("no", "true"), code: http.StatusBadRequest, says: "true or false"},
		{name: "bad name", path: "/admin/nodes/" + strings.Repeat("x", 254) + "/managed", form: nodeForm("false", "true"), code: http.StatusNotFound, says: "not a GPU node"},
		{name: "changed since", path: "/admin/nodes/node-a/managed", form: nodeForm("false", "false"), code: http.StatusConflict, says: "changed"},
		{name: "unconfirmed", path: "/admin/nodes/node-a/managed", form: url.Values{formManaged: {"false"}, formFrom: {"true"}}, code: http.StatusOK, says: "Take node node-a out of OpenGPUaaS?"},
		// Without its fence a portal token could change any field of a node:
		// the portal sends nothing then.
		{name: "fence does not guard nodes", path: "/admin/nodes/node-a/managed", form: nodeForm("false", "true"), code: http.StatusServiceUnavailable, says: "",
			prep: func(s testServer) {
				s.kube.mu.Lock()
				s.kube.fence.Spec.MatchConstraints.ResourceRules[0].Resources = []string{"namespaces"}
				s.kube.mu.Unlock()
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, f := newNodeServer(t)
			if tt.prep != nil {
				tt.prep(s)
			}
			rec := s.adminPost(t, tt.path, "root", tt.form, true)
			if rec.Code != tt.code || !strings.Contains(textOf(mainContent(rec.Body.String())), tt.says) {
				t.Errorf("%d, want %d saying %q:\n%s", rec.Code, tt.code, tt.says, textOf(mainContent(rec.Body.String())))
			}
			if p := f.made(); len(p) != 0 {
				t.Errorf("patched: %v", p)
			}
		})
	}
}
