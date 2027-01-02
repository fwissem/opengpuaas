package portal

import (
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// poolLines are the rows of the table of the pools, as text, and poolModels the
// lines of the card models without a pool.
func poolLines(t *testing.T, s testServer) (rows, models []string, body string) {
	t.Helper()
	rec := s.do("GET", "/admin/pools", "root")
	if rec.Code != 200 {
		t.Fatalf("%d", rec.Code)
	}
	body = mainContent(rec.Body.String())
	part := func(from, to, sep string) (out []string) {
		_, rest, _ := strings.Cut(body, from)
		text, _, _ := strings.Cut(rest, to)
		pieces := strings.Split(text, sep)
		for _, p := range pieces[1:] {
			out = append(out, textOf("<p "+p))
		}
		return out
	}
	if rows = part(`id="pool-list"`, "</table>", "<tr"); len(rows) > 0 {
		rows = rows[1:] // the head
	}
	return rows, part(`id="free-models"`, "</ul>", "<li"), body
}

// oldPoolWords are the sentences of an installation whose pools are made by
// hand.
var oldPoolWords = []string{"never creates or deletes one", "adds the pools with their DeviceClasses", "The portal creates no DeviceClass", "--pools", "is out of scope here"}

// TestPoolsPageWithoutAnyPool: on a new installation the first page shows the
// cards there are, whatever driver publishes them.
func TestPoolsPageWithoutAnyPool(t *testing.T) {
	t.Parallel()
	s := newPoolServerWith(t, nil)
	rows, models, body := poolLines(t, s)
	if len(rows) != 0 || !slices.Equal(models, []string{"<script>alert(1)</script> , 1 card on 1 node", "SIM-A-80GB , 2 cards on 1 node Create a pool for SIM-A-80GB"}) {
		t.Errorf("rows %q, models %q", rows, models)
	}
	if strings.Contains(body, "<script>") {
		t.Error("markup came through")
	}
	text := textOf(body)
	if !strings.Contains(text, "No GPU pool yet") {
		t.Errorf("the page does not say that there is no pool:\n%s", text)
	}
	for _, old := range oldPoolWords {
		if strings.Contains(text, old) {
			t.Errorf("the page of an installation with managed pools says %q", old)
		}
	}
}

// TestPoolsPageLinesOfManagedPools: a line for each pool with its state and its
// page: also for one that the running portal does not know, for an
// administrator who may list the pools.
func TestPoolsPageLinesOfManagedPools(t *testing.T) {
	t.Parallel()
	s, list := newPoolServer(t, "pool-a")
	s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
	s.kube.poolClasses["new.example.com"] = poolClass("new.example.com", metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes.")
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings("pool-a", s.clk.Now()), poolObject("pool-b")}
	rows, _, body := poolLines(t, s)
	if len(rows) != 3 || !strings.Contains(rows[0], "Open") || !strings.HasSuffix(rows[0], "Pool page") ||
		strings.HasSuffix(rows[1], "Pool page") || !strings.Contains(rows[2], "A100") || !strings.Contains(rows[2], "Being prepared") || !strings.HasSuffix(rows[2], "Pool page") {
		t.Errorf("rows %q", rows)
	}
	for _, href := range []string{`href="/admin/pools/pool-a"`, `href="/admin/pools/new.example.com"`} {
		if !strings.Contains(body, href) {
			t.Errorf("no %s", href)
		}
	}
	if strings.Contains(body, `href="/admin/pools/pool-b"`) || strings.Contains(textOf(body), "Only a cluster administrator") {
		t.Error("a pool made by hand has a pool page, or the cluster administrator is told that he is none")
	}
	// Without the right nobody lists with his token, and he is told who may.
	revokeAll(s, poolManagerRules[0])
	before := list.calls
	rows, _, body = poolLines(t, s)
	if len(rows) != 2 || !strings.Contains(rows[0], "Open") || list.calls != before ||
		!strings.Contains(textOf(body), "Only a cluster administrator creates a pool, changes its nodes or deletes it.") {
		t.Errorf("a portal administrator: rows %q, %d lists", rows, list.calls-before)
	}
	// Preparing, closed or removed is no fault to warn of at the top.
	s.kube.gpuPools[0].Spec.Enabled = nil
	s.clk.Advance(InventoryCacheTTL + 1)
	if rows, _, body = poolLines(t, s); !strings.Contains(rows[0], "Ready and closed") || strings.Contains(textOf(body), "is disabled. Its running reservations") {
		t.Errorf("a closed pool: %q", rows)
	}
	// Gone from the cluster, still known to the running portal.
	delete(s.kube.poolClasses, "pool-a")
	if rows, _, _ = poolLines(t, s); !strings.Contains(rows[0], "Not known") {
		t.Errorf("a pool without its class whose name nobody noted: %q", rows)
	}
	s.kube.poolGuard["ValidatingAdmissionPolicy"].SetAnnotations(map[string]string{pools.AnnotationUsedPoolNames: `[{"name":"pool-a","uid":"uid-pool-a"}]`})
	if rows, _, _ = poolLines(t, s); !strings.Contains(rows[0], "Removed") {
		t.Errorf("a removed pool: %q", rows)
	}
}

// TestPoolsPageListUnreadable: the pools that the portal knows stay, and one
// sentence says that others may be missing. No text of the API server is shown.
func TestPoolsPageListUnreadable(t *testing.T) {
	t.Parallel()
	s, list := newPoolServer(t, "pool-a")
	s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
	s.kube.poolClasses["new.example.com"] = acceptedPool("new.example.com")
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings("pool-a", s.clk.Now())}
	list.err = apierrors.NewForbidden(classGR, "", errNotComplete)
	rows, _, body := poolLines(t, s)
	text := textOf(body)
	if len(rows) != 2 || !strings.Contains(rows[0], "Open") || !strings.Contains(text, "The list of the pools cannot be read now, so a pool that was just created can be missing here.") || strings.Contains(text, "forbidden") {
		t.Errorf("rows %q in\n%s", rows, text)
	}
	s.kube.poolClassErr = errNotComplete
	if rows, _, _ = poolLines(t, s); len(rows) != 2 || !strings.Contains(rows[0], "Not known now") {
		t.Errorf("the class unread too: %q", rows)
	}
}

// TestPoolsPageModels: the cards that no pool gives, node by node.
func TestPoolsPageModels(t *testing.T) {
	t.Parallel()
	s := newPoolServerWith(t, nil)
	s.invr.slices = append(partitionedCards(driverA, "node-a", "NVIDIA A100-SXM4-80GB", 2), partitionedCards(driverA, "node-c", "NVIDIA A100-SXM4-80GB", 1)...)
	models := func() []string { _, m, _ := poolLines(t, s); return m }
	if got := models(); !slices.Equal(got, []string{"NVIDIA A100-SXM4-80GB , 3 cards on 2 nodes Create a pool for NVIDIA A100-SXM4-80GB"}) {
		t.Errorf("no pool: %q", got)
	}
	// A pool of chosen nodes leaves the others. The operator gives it its nodes
	// before it prepares it.
	c := poolClass("new.example.com", metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes.")
	c.Spec.Nodes, c.Status.Accepted = []string{"node-a"}, &v1alpha1.PoolClassNodes{Nodes: []string{"node-a"}}
	s.kube.poolClasses[c.Name] = c
	if got := models(); !slices.Equal(got, []string{"NVIDIA A100-SXM4-80GB , 1 card on 1 node Create a pool for NVIDIA A100-SXM4-80GB"}) {
		t.Errorf("a pool on node-a: %q", got)
	}
	c.Spec.Nodes, c.Spec.AllNodes, c.Status.Accepted = nil, true, &v1alpha1.PoolClassNodes{AllNodes: true}
	if got := models(); len(got) != 0 {
		t.Errorf("a pool on every node: %q", got)
	}
	c.Spec.Model = "NVIDIA L4"
	// A node outside OpenGPUaaS gives no pool a card.
	s.invr.unmanaged = []string{"node-c"}
	s.clk.Advance(InventoryCacheTTL + 1)
	if got := models(); !slices.Equal(got, []string{"NVIDIA A100-SXM4-80GB , 2 cards on 1 node Create a pool for NVIDIA A100-SXM4-80GB"}) {
		t.Errorf("node-c is outside: %q", got)
	}
	// Half published: no number, and what to do.
	s.invr.slices = s.invr.slices[1:2]
	s.clk.Advance(InventoryCacheTTL + 1)
	_, got, body := poolLines(t, s)
	if len(got) != 0 || !strings.Contains(textOf(body), "The driver is still publishing the cards of node node-a. Try again in a moment.") {
		t.Errorf("half published: %q\n%s", got, textOf(body))
	}
	s.invr.slices = nil
	s.clk.Advance(InventoryCacheTTL + 1)
	if _, _, body = poolLines(t, s); !strings.Contains(textOf(body), "No node publishes GPU cards now. Check the GPU driver, then load this page again.") {
		t.Errorf("nothing published:\n%s", textOf(body))
	}
}

const everyCardHasAPool = "Every card that names its model is in a pool, or on a node outside OpenGPUaaS."

// TestPoolsPageModelsOutsideOnly: cards on a node outside OpenGPUaaS are
// published: their driver has no fault.
func TestPoolsPageModelsOutsideOnly(t *testing.T) {
	t.Parallel()
	s := newPoolServerWith(t, nil)
	s.invr.slices, s.invr.unmanaged = partitionedCards(driverA, "node-a", "NVIDIA A100-SXM4-80GB", 2), []string{"node-a"}
	if _, models, body := poolLines(t, s); len(models) != 0 || !strings.Contains(textOf(body), everyCardHasAPool) || strings.Contains(textOf(body), "Check the GPU driver") {
		t.Errorf("%q\n%s", models, textOf(body))
	}
}

// TestPoolsPageModelsNeedTheList: without the list of the pools a card can be in
// one that the page does not know, and there can be pools.
func TestPoolsPageModelsNeedTheList(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		change func(testServer)
		want   string
	}{
		"no cluster administrator": {func(s testServer) { revokeAll(s, poolManagerRules[0]) }, "Only a cluster administrator sees which cards have no pool."},
		"the list failed":          {func(s testServer) { s.srv.poolClasses.(*fakePoolList).err = errNotComplete }, "The cards without a pool cannot be told now. Load this page again."},
	} {
		s := newPoolServerWith(t, nil)
		c := poolClass("new.example.com", metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes.")
		c.Spec.Model, c.Spec.Nodes, c.Spec.AllNodes = "SIM-A-80GB", nil, true
		s.kube.poolClasses[c.Name] = c
		tc.change(s)
		rows, models, body := poolLines(t, s)
		if text := textOf(body); len(rows)+len(models) != 0 || !strings.Contains(text, tc.want) || strings.Contains(text, "No GPU pool yet") || !strings.Contains(text, "A pool that was just created can be missing here.") {
			t.Errorf("%s: %q %q\n%s", what, rows, models, text)
		}
	}
}

// TestPoolsPageModelsOfHandMadePools: cards that a pool made by hand gives are
// not without a pool.
func TestPoolsPageModelsOfHandMadePools(t *testing.T) {
	t.Parallel()
	s, _ := newPoolServer(t)
	s.kube.gpuPools = []v1alpha1.GPUPool{poolObject("pool-a"), poolObject("pool-b")}
	if _, models, body := poolLines(t, s); len(models) != 0 || !strings.Contains(textOf(body), everyCardHasAPool) {
		t.Errorf("%q\n%s", models, textOf(body))
	}
}

// kustomizeParts are the parts of Pools and cards that differ between an
// installation with managed pools and one without: all above the nodes, and the
// card models without a pool.
func kustomizeParts(t *testing.T, s testServer) string {
	t.Helper()
	body := mainContent(s.do("GET", "/admin/pools", "root").Body.String())
	top, rest, ok := strings.Cut(body, `<section class="card" id="nodes">`)
	_, models, ok2 := strings.Cut(rest, `<h2>Card models without a pool</h2>`)
	if !ok || !ok2 {
		t.Fatalf("the page has other parts:\n%s", body)
	}
	return withoutBlankLines(top + "\n<!-- nodes and settings -->\n" + models)
}

func withoutBlankLines(text string) string {
	var out []string
	for line := range strings.Lines(text) {
		if strings.TrimSpace(line) != "" {
			out = append(out, strings.TrimRight(line, "\r\n"))
		}
	}
	return strings.Join(out, "\n")
}

// TestPoolsPageOnKustomize: an installation without managed pools shows what it
// showed before there were any, and does not know their pages.
func TestPoolsPageOnKustomize(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, poolManagerRules...)
	s.sar.mu.Unlock()
	want, err := os.ReadFile("testdata/pools_kustomize.html")
	if err != nil {
		t.Fatal(err)
	}
	if got := kustomizeParts(t, s); got != withoutBlankLines(string(want)) {
		t.Errorf("the page changed:\n%s", got)
	}
	for _, name := range []string{"not-there", "a.example.com"} {
		if rec := s.do("GET", "/admin/pools/"+name, "root"); !isNotFoundPage(rec) {
			t.Errorf("GET %s: %d, want the page of an unknown address", name, rec.Code)
		}
	}
	// A pool's address takes its settings only, as before.
	if rec := s.do("GET", "/admin/pools/pool-a", "root"); rec.Code != 405 || rec.Header().Get("Allow") != "POST" {
		t.Errorf("GET pool-a: %d, Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
}

// managedPoolPages are the pages of the managed pools: an open pool, one being
// prepared that the running portal does not know yet, one that goes, and a
// confirmation that asks again, with its file for Git.
func managedPoolPages(t *testing.T) map[string]string {
	t.Helper()
	s := managedPoolSite(t)
	site := newPoolSite(t)
	confirm, refused := newPoolForm(), newPoolForm(formPoolNodes, poolNodesChosen)
	pages := map[string]string{"root pool changed confirm": changedConfirmation(t, s),
		"root pool new models":  site.do("GET", routeAdminNewPool, "root").Body.String(),
		"root pool new confirm": site.adminPost(t, routeAdminNewPool, "root", confirm, true).Body.String(),
		"root pool new refused": site.adminPost(t, routeAdminNewPool, "root", refused, true).Body.String()}
	nodes := poolNodesSite(t, "node-a", "node-gone")
	pages["root pool nodes"] = nodes.do("GET", "/admin/pools/"+nodesPool, "root").Body.String()
	pages["root pool nodes confirm"] = nodes.adminPost(t, nodesPath, "root", nodesForm("node-b"), true).Body.String()
	pages["root pool nodes refused"] = nodes.adminPost(t, nodesPath, "root", nodesForm("node-c"), true).Body.String()
	gone := poolDeleteSite(t)
	pages["root pool delete confirm"] = gone.adminPost(t, deletePath, "root", url.Values{}, true).Body.String()
	pages["root pool held"] = s.adminPost(t, "/admin/pools/pool-a/delete", "root", url.Values{}, true).Body.String()
	for name, path := range map[string]string{
		"root managed /admin/pools": routeAdminPools, "root pool new": routeAdminNewPool, "root pool open": "/admin/pools/pool-a", "root pool prepared": "/admin/pools/new.example.com", "root pool going": "/admin/pools/old.example.com",
	} {
		rec := s.do("GET", path, "root")
		if rec.Code != 200 {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		pages[name] = rec.Body.String()
	}
	return pages
}

// TestPoolsPageModelsNeedEveryPool: a pool of the running portal whose class
// cannot be read can have any card, so none is said to be without a pool.
func TestPoolsPageModelsNeedEveryPool(t *testing.T) {
	t.Parallel()
	s := newPoolServerWith(t, []string{"pool-a"}, "pool-a")
	s.kube.poolClassErr = errNotComplete // not in the list, and the read of it fails
	_, models, body := poolLines(t, s)
	if text := textOf(body); len(models) != 0 || !strings.Contains(text, "The cards without a pool cannot be told now. Load this page again.") {
		t.Errorf("models %q\n%s", models, text)
	}
}

// TestPoolLevelsUnreadOnBothPages: the service levels say nothing about a pool
// without one, on its line as on its page.
func TestPoolLevelsUnreadOnBothPages(t *testing.T) {
	t.Parallel()
	for level, want := range map[string]string{"": "Open", "gold": "Accepted"} {
		s, _ := newPoolServer(t, "pool-a")
		s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
		gp := openSettings("pool-a", s.clk.Now())
		gp.Spec.Level = level
		s.kube.gpuPools = []v1alpha1.GPUPool{*gp}
		s.kube.params.Data[teams.ParamLevels] = "{"
		rows, _, _ := poolLines(t, s)
		if text := poolPageText(t, s, "pool-a"); len(rows) != 2 || strings.Contains(rows[0], "Accepted") != (want == "Accepted") || !strings.Contains(text, "State "+want) {
			t.Errorf("level %q: want %s on both, row %q\n%s", level, want, rows, text)
		}
	}
}

// TestPoolsPageLineOfABrokenPoolMadeByHand: without its DeviceClass it is not
// open, whatever its switch says.
func TestPoolsPageLineOfABrokenPoolMadeByHand(t *testing.T) {
	t.Parallel()
	s := newPoolServerWith(t, []string{"pool-b", "gone.example.com"})
	s.kube.gpuPools = []v1alpha1.GPUPool{poolObject("pool-b"), poolObject("gone.example.com")}
	rows, _, _ := poolLines(t, s)
	for _, row := range rows {
		want := "Open (made by hand)"
		if strings.Contains(row, "gone.example.com") {
			want = "Not known now (made by hand)"
		}
		if !strings.Contains(row, want) {
			t.Errorf("no %q in %q", want, row)
		}
	}
	if len(rows) != 2 {
		t.Errorf("rows %q", rows)
	}
}

// TestPoolsPageTellsTwinsApart: two pools of a model that the running portal
// does not know have the same title; the model and the technical name are on the
// line itself.
func TestPoolsPageTellsTwinsApart(t *testing.T) {
	t.Parallel()
	s := newPoolServerWith(t, nil)
	for _, name := range []string{"one.example.com", "two.example.com"} {
		s.kube.poolClasses[name] = poolClass(name, metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes.")
	}
	rows, _, body := poolLines(t, s)
	if len(rows) != 2 || !strings.Contains(body, `<br><code>one.example.com</code>`) || !strings.Contains(body, `<br><code>two.example.com</code>`) ||
		!strings.Contains(body, `<span class="muted">NVIDIA A100-SXM4-80GB</span>`) {
		t.Errorf("rows %q", rows)
	}
	if text := textOf(body); !strings.Contains(text, "This is a setting of the installation: see the Settings page. A pool created in the portal starts closed, unless it has settings already.") {
		t.Errorf("the start of a new pool reads as a setting:\n%s", text)
	}
}
