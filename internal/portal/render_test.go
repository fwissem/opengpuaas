package portal

import (
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// TestRenderPagesToDir writes the pages the unit tests render, a normal
// user's and an administrator's, as complete HTML files into the folder
// RENDER_DIR names, with the static files beside them, so that a browser can
// open them from the disk and screenshots show the look. Without RENDER_DIR
// it is skipped:
//
//	RENDER_DIR=/tmp/pages go test -run TestRenderPagesToDir ./internal/portal/
func TestRenderPagesToDir(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("RENDER_DIR")
	if dir == "" {
		t.Skip("RENDER_DIR is not set")
	}
	renderPagesToDir(t, dir)
}

// renderPagesToDir writes every page the tests know into dir, each in both
// themes, with the static files beside them; the accessibility check
// (a11y_test.go) runs over the same files.
func renderPagesToDir(t *testing.T, dir string) {
	t.Helper()
	s := newWriteServer(t)
	setLifetimeLimit(s, "40Gi")
	waitingLifetimeRequest(s, "team-b", "wanted")

	pages := renderedPages(t, s)
	// Decision 44: mallory may deploy to a namespace without a team, so her
	// My reservations is the empty state that names it.
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"mallory", "create", "", "pods", "", "other"})
	s.sar.mu.Unlock()
	for _, p := range []struct{ name, path, user string }{
		{"root /admin/guide", "/admin/guide", "root"},
		{"mallory /namespaces", "/namespaces", "mallory"},
		{"mallory /billing", "/billing", "mallory"},
	} {
		pages[p.name] = s.do(http.MethodGet, p.path, p.user).Body.String()
	}
	// Decisions 41 and 42: Approvals with a request the limit of 0 blocks and
	// its one-step action, the team form it opens, and My reservations with an
	// approved Lifetime beside a reservation no pod uses yet.
	l0 := newWriteServer(t)
	waitingLifetimeRequest(l0, "team-b", "wanted")
	l0.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-b", "team-b")}
	pages["root limit0 /admin/approvals"] = l0.do(http.MethodGet, "/admin/approvals", "root").Body.String()
	pages["root limit0 /admin/teams/team-b"] = l0.do(http.MethodGet, "/admin/teams/team-b?pool=pool-a&lifetime=20&back=approvals", "root").Body.String()
	l0Now := l0.clk.Now()
	l0.kube.put(lifetimeRequest(l0, "forever", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "root"}, v1alpha1.ReasonLifetimeActive))
	nopod := reservedAssignment("team-b", "nopod", l0Now.Add(-time.Hour), l0Now.Add(23*time.Hour))
	nopod.Status.Consumers = nil
	l0.kube.put(withUsage(nopod, v1alpha1.GPUReservationUsage{UnknownSince: at(l0, -50*time.Minute)}, metav1.ConditionUnknown))
	pages["alice lifetime /namespaces"] = l0.do(http.MethodGet, "/namespaces", "alice").Body.String()
	// Rows in flight (round 5): the page shows the live note (decision 72,
	// no meta refresh); axe checks it in this state, and the Playwright
	// proof of the update loads this file.
	l0.kube.put(waitingAssignment(l0, "queued", 1, 2))
	placing := reservedAssignment("team-b", "placing", l0Now, l0Now.Add(23*time.Hour))
	placing.Status = v1alpha1.GPUReservationStatus{}
	l0.kube.put(placing)
	pages["alice inflight /namespaces"] = l0.do(http.MethodGet, "/namespaces", "alice").Body.String()
	// The Admin pages with rows (decision 34): reservations of three teams,
	// one idle, on the Reservations and Fragmentation pages; a pool in
	// Static MIG whose fixed layouts name the holders on Pools; and the
	// pages with nothing to show.
	rich := newWriteServer(t)
	waitingLifetimeRequest(rich, "team-b", "wanted")
	richNow := rich.clk.Now()
	idle := metav1.Condition{Type: v1alpha1.ConditionIdle, Status: metav1.ConditionTrue, Reason: "NoActivity"}
	teamOf := map[string]string{"one": "team-a", "two": "team-b", "three": "team-c", "other-pool": "team-b"}
	for _, a := range rich.invr.assignments {
		a.Status.Team = teamOf[a.Name]
		if a.Name == "two" {
			a.Status.Conditions = append(a.Status.Conditions, idle)
		}
		a.Spec.Requester = "alice"
		rich.kube.put(&a)
	}
	active := reservedAssignment("team-b", "active", richNow.Add(-time.Hour), richNow.Add(70*time.Hour))
	active.Status.Team = "team-b"
	rich.kube.put(active)
	pages["root admin rows"] = rich.do(http.MethodGet, "/admin", "root").Body.String()
	pages["root admin pools teams"] = rich.do(http.MethodGet, "/admin/pools", "root").Body.String()
	static := newWriteServer(t)
	static.invr.slices = append(staticSlices(false), partitionedCards(driverB, "node-b", modelB, 1)...)
	static.invr.assignments = nil
	for _, h := range []struct{ name, device, team string }{{"one", "s-0-0", "team-a"}, {"two", "s-0-1", "team-b"}, {"three", "s-1-0", "team-c"}} {
		a := assignment(h.name, "pool-a", "node-a", h.device, v1alpha1.PhaseReserved)
		a.Status.Team = h.team
		if h.name == "two" {
			a.Status.Conditions = []metav1.Condition{idle}
		}
		static.invr.assignments = append(static.invr.assignments, a)
		static.kube.put(&a)
	}
	pages["root admin pools static"] = static.do(http.MethodGet, "/admin/pools", "root").Body.String()
	// The Admin home with one row of each kind, and with none.
	home := newWriteServer(t)
	putHomeItems(home)
	pages["root admin home"] = home.do(http.MethodGet, routeAdminHome, "root").Body.String()
	// And with a notice: the count of Lifetime requests cannot be read.
	blind := newWriteServer(t)
	blind.failList(&v1alpha1.GPUReservationList{}, errors.New("the API is down"))
	pages["root problem /admin/home"] = blind.do(http.MethodGet, routeAdminHome, "root").Body.String()
	empty := newAdminServer(t)
	for _, p := range []string{"/admin", "/admin/approvals", "/admin/past", routeAdminHome} {
		pages["root empty "+p] = empty.do(http.MethodGet, p, "root").Body.String()
	}
	// The empty states: no pool, no reservation, a month without a line; and
	// a month with lines.
	e := newAdminServer(t)
	e.srv.inventory.pools = nil
	pages["alice no pool /inventory"] = e.do(http.MethodGet, "/inventory", "alice").Body.String()
	pages["root no pool /inventory"] = e.do(http.MethodGet, "/inventory", "root").Body.String()
	b, _ := newBillingServer(t)
	pages["alice lines /billing"] = b.do(http.MethodGet, "/billing?month=2026-01&group=namespace", "alice").Body.String()
	pages["alice empty /billing"] = b.do(http.MethodGet, "/billing?month=2025-12", "alice").Body.String()
	// The release confirmation, as TestConfirmPageLook asks for it.
	c := newTestServer(t)
	pages["alice empty /namespaces"] = c.do(http.MethodGet, "/namespaces", "alice").Body.String()
	pages["alice steps /assign"] = c.do(http.MethodGet, "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	two := newTestServer(t)
	grantAliceTeamA(two)
	pages["alice two namespaces /assign"] = two.do(http.MethodGet, "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	sizeFirst := newTestServer(t)
	poolBPublishes20(sizeFirst)
	pages["alice size first /assign"] = sizeFirst.do(http.MethodGet, "/assign?namespace=team-b", "alice").Body.String()
	now := c.clk.Now()
	c.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	pages["alice result /assign"] = c.do(http.MethodGet, "/assign?namespace=team-b&reserved=busy", "alice").Body.String()
	pages["confirm"] = c.do(http.MethodGet, "/namespaces/team-b/assignments/busy/release?uid="+string(c.kube.get("team-b", "busy").UID), "alice").Body.String()
	// Decision 45: the confirmation of a release no pod uses; the rule of 5
	// Dec 2026: the confirmation of a team switched off.
	free := reservedAssignment("team-b", "free", now.Add(-time.Hour), now.Add(5*time.Hour))
	free.Status.Consumers = nil
	c.kube.put(free)
	pages["confirm nopod"] = c.do(http.MethodGet, "/namespaces/team-b/assignments/free/release?uid="+string(c.kube.get("team-b", "free").UID), "alice").Body.String()
	// A namespace that lost its team while holding a reservation (decision
	// 44, code review 13): the quiet row lists it with Release only.
	lost := newTestServer(t)
	lost.sar.mu.Lock()
	for _, verb := range []string{"list", "get", "delete"} {
		lost.sar.rules = append(lost.sar.rules, rule{"alice", verb, auth.APIGroup, "gpureservations", "", "other"})
	}
	lost.sar.mu.Unlock()
	lost.kube.put(reservedAssignment("other", "left", now.Add(-time.Hour), now.Add(5*time.Hour)))
	pages["alice lost-team /namespaces"] = lost.do(http.MethodGet, "/namespaces", "alice").Body.String()
	teamOff := teamAServer(t)
	pages["root confirm team off"] = teamOff.adminPost(t, "/admin/teams/team-a/enabled", "root", unconfirmed(teamSave("3")), true).Body.String()
	// Decision 45: the quota bar at 80 % and at 100 %, on My reservations and
	// the team's page (the team holds 80Gi of pool-a).
	for _, limit := range []string{"100Gi", "80Gi"} {
		q := quotaFixture(t)
		setPoolSpec(q, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { l := qty(limit); sp.TeamQuota = &l })
		pages["alice quota "+limit+" /namespaces"] = q.do(http.MethodGet, "/namespaces", "alice").Body.String()
		pages["root quota "+limit+" /admin/teams/team-b"] = q.do(http.MethodGet, "/admin/teams/team-b", "root").Body.String()
	}
	// The dark console (decision 37): the Inventory of a user with two teams
	// beside a team that is not hers (named only for the administrator),
	// slices idle for hours and days, a team quota; the refused size of the
	// Reserve form; the sign-in pages and the guides carry the logo.
	red := redactionServer(t)
	pages["alice two teams /inventory"] = red.do(http.MethodGet, "/inventory", "alice").Body.String()
	pages["root teams /inventory"] = red.do(http.MethodGet, "/inventory", "root").Body.String()
	pages["root teams /admin/pools"] = red.do(http.MethodGet, "/admin/pools", "root").Body.String()
	q := quotaFixture(t)
	pages["alice refused size /assign"] = q.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "80Gi", "1h", ""), true).Body.String()
	pages["alice bad name /assign"] = c.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "x y"), true).Body.String()
	pages["alice quota /namespaces"] = q.do(http.MethodGet, "/namespaces", "alice").Body.String()
	// The wording of the states (proposal 1, F9 wording): Ready, Waiting,
	// Ending, Releasing, Refused with Request again, a Lifetime request awaiting
	// approval; and a refusal page in the user's words.
	w := newTestServer(t)
	wNow := w.clk.Now()
	w.kube.put(reservedAssignment("team-b", "ready", wNow.Add(-time.Hour), wNow.Add(23*time.Hour)))
	w.kube.put(waitingAssignment(w, "queued", 2, 3))
	ending := reservedAssignment("team-b", "ending", wNow.Add(-48*time.Hour), wNow.Add(-time.Hour))
	ending.Status.Phase = v1alpha1.PhaseExpired
	ending.Status.DeleteAfter = &metav1.Time{Time: wNow.Add(71 * time.Hour)}
	w.kube.put(ending)
	freeing := reservedAssignment("team-b", "freeing", wNow.Add(-time.Hour), wNow.Add(5*time.Hour))
	freeing.DeletionTimestamp = &metav1.Time{Time: wNow}
	freeing.Finalizers = []string{"opengpuaas.io/release"}
	freeing.Status.Phase = v1alpha1.PhaseReleasing
	freeing.Status.DeleteAfter = &metav1.Time{Time: wNow.Add(77 * time.Hour)}
	w.kube.put(freeing)
	failed := reservedAssignment("team-b", "failed", wNow.Add(-time.Hour), wNow.Add(71*time.Hour))
	failed.Status.Phase = v1alpha1.PhaseFailed
	w.kube.put(failed)
	waitingLifetimeRequest(w, "team-b", "wanted")
	pages["alice states /namespaces"] = w.do(http.MethodGet, "/namespaces", "alice").Body.String()
	pages["root states /admin"] = w.do(http.MethodGet, "/admin", "root").Body.String()
	n := quotaFixture(t)
	setLevel(n, "team-b", "")
	pages["alice no access refusal /assign"] = n.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true).Body.String()
	// The usage charts (decision 38): a slice gone idle with its release
	// scheduled, whole cards at work with their power and a gap in the
	// readings, and a reservation without a reading yet; 24 hours and 14
	// days.
	u := newTestServer(t)
	busyFixture(u)
	uNow := u.clk.Now()
	train := reservedAssignment("team-b", "train", uNow.Add(-20*24*time.Hour), uNow.Add(30*time.Hour))
	train.Spec.Memory, train.Spec.Cards = nil, ptr.To[int32](2)
	u.kube.put(withUsage(train, v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](97), AverageGPUPercent: ptr.To[int32](71),
		PeakMemory: sliceOf("150Gi"), LastActivity: at(u, -5*time.Minute)}, metav1.ConditionFalse))
	wave := func(n int, base, swing, period int32, gap int) []int32 {
		out := make([]int32, n)
		for i := range out {
			out[i] = base + swing*int32((i/int(period))%3) + int32(i%5)
			if gap > 0 && i/gap == 2 {
				out[i] = v1alpha1.NoReading
			}
		}
		return out
	}
	fine := usageSeries(uNow.Add(-5*time.Minute), 5*time.Minute, wave(288, 120000, 15000, 40, 30), wave(288, 55, 18, 30, 30))
	fine.PowerWatts = wave(288, 420, 120, 30, 30)
	coarse := usageSeries(uNow.Add(-time.Hour), time.Hour, wave(336, 110000, 20000, 24, 0), wave(336, 50, 20, 24, 0))
	coarse.PowerWatts = wave(336, 400, 150, 24, 0)
	putHistory(u, "team-b", "train", fine, coarse)
	fresh := reservedAssignment("team-b", "fresh", uNow.Add(-time.Minute), uNow.Add(5*time.Hour))
	u.kube.put(withUsage(fresh, v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](0), AverageGPUPercent: ptr.To[int32](0)}, metav1.ConditionFalse))
	pages["alice charts 24h /namespaces"] = u.do(http.MethodGet, "/namespaces", "alice").Body.String()
	pages["alice charts 14d /namespaces"] = u.do(http.MethodGet, "/namespaces?range=14d", "alice").Body.String()
	// The administrator charts (decision 38): an Overview with 30 days of
	// pool-a's history that moves day by day and the month's records, the
	// Overview with nothing yet, and the Pools page with each card's usage,
	// the first card unhealthy then in maintenance for an hour each.
	o := overviewServer(t)
	oNow := o.clk.Now()
	hourly := poolHourly(oNow)
	hourly.HeldMiB = wave(v1alpha1.PoolHistoryHours, 20480, 10240, 24, 0)
	hourly.IdleMiB = wave(v1alpha1.PoolHistoryHours, 2048, 4096, 36, 0)
	for i := 100; i < 124; i++ {
		hourly.HeldMiB[i], hourly.IdleMiB[i] = -1, -1
	}
	o.kube.poolHistories["pool-a"].Spec.Hourly = hourly
	pages["root charts /admin/usage"] = o.do(http.MethodGet, routeAdminUsage, "root").Body.String()
	pages["root empty /admin/usage"] = newAdminServer(t).do(http.MethodGet, routeAdminUsage, "root").Body.String()
	pc := newAdminServer(t)
	pcNow := pc.clk.Now()
	cards := poolCards(t, pc, "pool-a")
	first := usageSeries(pcNow.Add(-5*time.Minute), 5*time.Minute, wave(288, 40000, 12000, 40, 0), wave(288, 45, 20, 30, 0))
	first.PowerWatts, first.TemperatureCelsius = wave(288, 250, 80, 30, 0), wave(288, 55, 8, 30, 0)
	first.State = repeat(288, v1alpha1.CardStateOK)
	for i := 200; i < 224; i++ {
		first.State[i] = v1alpha1.CardStateUnhealthy
		if i >= 212 {
			first.State[i] = v1alpha1.CardStateMaintenance
		}
	}
	putCardHistory(t, pc, "pool-a", cards[0], first)
	putCardHistory(t, pc, "pool-a", cards[1], usageSeries(pcNow.Add(-5*time.Minute), 5*time.Minute, wave(288, 20480, 4096, 60, 30), wave(288, 12, 10, 60, 30)))
	pages["root card charts /admin/pools"] = pc.do(http.MethodGet, routeAdminPools, "root").Body.String()
	// At the development step of 30 s, the fine ring holds 2.4 hours: the
	// 24 hours take the hourly ring before it.
	q30 := newTestServer(t)
	q30Now := q30.clk.Now()
	q30.kube.put(withUsage(reservedAssignment("team-b", "quick", q30Now.Add(-30*time.Hour), q30Now.Add(40*time.Hour)),
		v1alpha1.GPUReservationUsage{PeakGPUPercent: ptr.To[int32](80), AverageGPUPercent: ptr.To[int32](42), PeakMemory: sliceOf("14Gi"),
			LastActivity: at(q30, -time.Minute)}, metav1.ConditionFalse))
	putHistory(q30, "team-b", "quick",
		usageSeries(q30Now.Add(-30*time.Second), 30*time.Second, wave(288, 12000, 2000, 40, 0), wave(288, 55, 20, 40, 0)),
		usageSeries(q30Now.Add(-time.Hour), time.Hour, wave(336, 9000, 3000, 5, 0), wave(336, 30, 15, 5, 0)))
	pages["alice charts 30s /namespaces"] = q30.do(http.MethodGet, "/namespaces", "alice").Body.String()

	renderObservePages(t, pages)
	renderObserveTimePages(t, pages)
	renderObserveCardTimePages(t, pages)

	// The MIG switch (decision 35): the card read-only (no escalate), with
	// the switch, and after a switch the operator applied while the drivers
	// still publish static MIG; the confirmation to Dynamic, its box ticked,
	// and refused by the version.
	ro, _, _ := newMIGServer(t)
	ro.sar.revoke(rule{"group:portal-admins", "escalate", "rbac.authorization.k8s.io", "clusterroles", "", ""})
	pages["root settings mig read-only"] = ro.do(http.MethodGet, "/admin/settings", "root").Body.String()
	sw, _, version := newMIGServer(t)
	pages["root settings mig switch"] = sw.do(http.MethodGet, "/admin/settings", "root").Body.String()
	swNow := sw.clk.Now()
	sw.kube.put(reservedAssignment("team-a", "one", swNow, swNow.Add(time.Hour)))
	sw.kube.put(reservedAssignment("team-b", "two", swNow, swNow.Add(time.Hour)))
	confirm := sw.do(http.MethodGet, routeAdminSettingsMIG+"?mode=Dynamic", "root").Body.String()
	pages["root settings mig confirm dynamic"] = strings.Replace(confirm, `value="yes" required>`, `value="yes" required checked>`, 1)
	version.version = "v1.35.3"
	pages["root settings mig confirm refused"] = sw.do(http.MethodGet, routeAdminSettingsMIG+"?mode=Dynamic", "root").Body.String()
	applied, install, _ := newMIGServer(t)
	applied.kube.params.Data["migMode"], applied.kube.params.Data["migTechnologyPreviewAcknowledged"] = "Dynamic", "true"
	done := installObject(v1alpha1.MIGModeDynamic, 4, 0)
	done.SetAnnotations(map[string]string{annotationTrail: `[{"at":"2026-01-01T00:00:00Z","by":"root","what":"MIG mode Static → Dynamic (Technology Preview acknowledged)","generation":4}]`})
	install.set(done, nil)
	// With the toast of the switch (round 7): the Playwright check of the
	// toast's place loads this file.
	pages["root settings mig after"] = applied.do(http.MethodGet, "/admin/settings", "root", "Cookie", flashCookie+"=mig-dynamic").Body.String()

	// The node switch (decision 91): a node outside on Pools and cards, the
	// confirmation of taking one out with a reservation left, that of bringing
	// one back, and the refused switch back with the pods that use its GPUs.
	nd, nf := newNodeServer(t)
	heldOn(nd, "team-b", "held", "node-a", nd.clk.Now().Add(2*time.Hour))
	outside(nd, "node-b", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged})
	outside(nd, "node-c", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-c", Phase: v1alpha1.NodePhaseUnmanaged})
	nf.gpus["node-b"], nf.pods["node-b"] = 4, []string{"ml/train-1"}
	pages["root node back confirm"] = nd.do(http.MethodGet, "/admin/nodes/node-c/managed?managed=true", "root").Body.String()
	pages["root nodes /admin/pools"] = nd.do(http.MethodGet, routeAdminPools, "root").Body.String()
	pages["root node off confirm"] = nd.do(http.MethodGet, "/admin/nodes/node-a/managed?managed=false", "root").Body.String()
	pages["root node back refused"] = nd.do(http.MethodGet, "/admin/nodes/node-b/managed?managed=true", "root").Body.String()

	maps.Copy(pages, managedPoolPages(t))

	// The rest of the pages, for the accessibility check (decision 43): the
	// approvals queue with a request to approve and one held, the Lifetime
	// rows of a user, a pool with cards in maintenance, the administrator's
	// Billing and Past reservations with rows, Teams and Namespaces, the help,
	// the sign-out pages, the refusal pages and a portal without a public URL.
	pages["root waiting /admin/approvals"] = s.do(http.MethodGet, routeAdminApprovals, "root").Body.String()
	held := newAdminServer(t)
	setLifetimeLimit(held, "30Gi")
	activeLifetime(held, "team-b", "running", "20Gi")
	waitingLifetimeRequest(held, "team-b", "wanted")
	pages["root held /admin/approvals"] = held.do(http.MethodGet, routeAdminApprovals, "root").Body.String()
	l := newTestServer(t)
	l.kube.put(lifetimeRequest(l, "requested", nil, v1alpha1.ReasonAwaitingApproval))
	l.kube.put(lifetimeRequest(l, "active", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"}, v1alpha1.ReasonLifetimeActive))
	l.kube.put(lifetimeRequest(l, "refused", &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "boss-admin", Reason: "no budget now"}, v1alpha1.ReasonApprovalRefused))
	l.kube.put(lifetimeRequest(l, "waiting", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"}, v1alpha1.ReasonOverLifetimeLimit))
	pages["alice lifetime rows /namespaces"] = l.do(http.MethodGet, routeNamespacesPage, "alice").Body.String()
	m := newWriteServer(t)
	m.clk.Advance(maintNow.Sub(m.clk.Now()))
	maintenance := poolSave(m.kube.pool("pool-a").ResourceVersion, "action", "set-maintenance", "maintenanceTarget", "node:node-a", "maintenanceFrom", "2026-12-13T08:15")
	if rec := m.adminTwice(t, "/admin/pools/pool-a", maintenance); rec.Code != http.StatusSeeOther {
		t.Fatalf("set the maintenance: %d %s", rec.Code, rec.Body.String())
	}
	pages["root maintenance /admin/pools"] = m.do(http.MethodGet, routeAdminPools, "root").Body.String()
	pages["root rows /admin/usage"] = b.do(http.MethodGet, "/admin/usage?month=2026-01", "root").Body.String()
	warned := newNotChargedServer(t)
	pages["root warnings /admin/usage"] = warned.do(http.MethodGet, "/admin/usage?month=2026-01", "root").Body.String()
	pages["root warnings /admin/past"] = warned.do(http.MethodGet, routeAdminPast+"?month=2026-01", "root").Body.String()
	pages["alice warnings /billing"] = warned.do(http.MethodGet, "/billing?month=2026-01&team=team-b", "alice").Body.String()
	past, records := newBillingServer(t)
	putRecords(t, records, pastRecord("r1", "team-a", time.Date(2026, 1, 12, 0, 0, 0, 0, time.UTC), 5, v1alpha1.UsageEndReclaimed))
	pages["root rows /admin/past"] = past.do(http.MethodGet, routeAdminPast, "root").Body.String()
	teams := newWriteServer(t)
	quota := resource.MustParse("40Gi")
	teams.kube.gpuTeams = []v1alpha1.GPUTeam{
		teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) { sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Quota: &quota}} }),
		teamObject("team-b", "team-b", func(sp *v1alpha1.GPUTeamSpec) { sp.Enabled = false }),
	}
	pages["root /admin/teams-namespaces"] = teams.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String()
	pages["root /admin/teams/team-a"] = teams.do(http.MethodGet, "/admin/teams/team-a", "root").Body.String()
	ns, _ := newLabelServer(t)
	ns.kube.put(reservedAssignment("team-b", "held", ns.clk.Now().Add(-time.Hour), ns.clk.Now().Add(time.Hour)))
	pages["root /admin/teams-namespaces ns"] = ns.do(http.MethodGet, routeAdminTeamsNamespaces, "root").Body.String()
	pages["alice /help"] = c.do(http.MethodGet, routeHelp, "alice").Body.String()
	pages["alice not found"] = c.do(http.MethodGet, "/no-such-page", "alice").Body.String()
	so := newTestServer(t)
	pages["alice /sign-out"] = so.do(http.MethodGet, routeSignOut, "alice").Body.String()
	pages["alice signed out"] = signOutAs(t, so, "alice", "").Body.String()
	refused := refusedRequests()["no token"]()
	refused.AddCookie(&http.Cookie{Name: reloginCookie, Value: "1"})
	pages["relogin"] = serve(newStrictServer(t), refused).Body.String()
	off := newTestServerPublicURL(t, "")
	pages["alice writes off /inventory"] = off.do(http.MethodGet, routeInventory, "alice").Body.String()
	pages["alice writes off refused"] = off.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true).Body.String()

	// A refusal page in their place would pass the accessibility check unseen.
	for name, want := range map[string]string{
		"root nodes /admin/pools": `id="node-node-c"`,
		"root node off confirm":   "Take out of OpenGPUaaS</button>",
		"root node back confirm":  "Bring back to OpenGPUaaS</button>",
		"root node back refused":  `id="node-refused"`,
	} {
		if !strings.Contains(pages[name], want) {
			t.Fatalf("the page %q lacks %s", name, want)
		}
	}

	if err := os.RemoveAll(filepath.Join(dir, "static")); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dir, "static"), ui.Static()); err != nil {
		t.Fatal(err)
	}
	file := strings.NewReplacer(" /", "-", " ", "-", "/", "-", "?", "-", "=", "-", "&", "-")
	// The static files from beside the page; the Signed out page stays (its
	// refresh would leave for the login proxy, which a file does not have).
	local := strings.NewReplacer(`"/static/`, `"static/`, `<meta http-equiv="refresh"`, `<meta name="refresh-off"`)
	// Each page twice: dark, as served, and light, as the switch leaves it
	// (the root without pf-v6-theme-dark; portal.js keeps what it finds).
	light := strings.NewReplacer(`<html lang="en" class="pf-v6-theme-dark">`, `<html lang="en">`)
	for name, body := range pages {
		for suffix, html := range map[string]string{"-dark": local.Replace(body), "-light": light.Replace(local.Replace(body))} {
			path := filepath.Join(dir, file.Replace(name)+suffix+".html")
			if err := os.WriteFile(path, []byte(html), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Logf("%d pages written to %s", len(pages), dir)
}
