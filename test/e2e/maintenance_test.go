//go:build e2e && !dynamic

// Maintenance mode (Part B) on the simulated driver's static MIG base: pool
// B is card 0 cut 2 x 40Gi and card 1 cut as one 80Gi slice on each node;
// pool C holds two whole cards of 80Gi. An administrator puts a card in
// maintenance from a date through the Pools page (or with oc): no
// reservation ending after the date is placed on it, renewals end at the
// date, running reservations are warned and never stopped, and the page
// lists the teams to warn. Nothing is written to the driver. Every
// scenario restores spec.maintenance when it ends. They run serially.

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// maintenanceInput is a date as the Pools page's form sends it: UTC, to the
// minute.
const maintenanceInput = "2006-01-02T15:04"

// portalAdmin logs gpu-admin in, bound to opengpuaas-admin for the test.
func portalAdmin(t *testing.T) (*http.Client, string) {
	t.Helper()
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	bindPortalAdmin(t)
	return portalLogin(t, host, tr, oauth, adminTestUser, password), host
}

// maintenancePost posts the Pools page's maintenance form of the pool whose
// field name has value, with the fields set, and wants the redirect.
func maintenancePost(t *testing.T, admin *http.Client, host, pool, name, value string, set url.Values) {
	t.Helper()
	code, _, body, err := portalDo(admin, http.MethodGet, host, "/admin/pools", nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /admin/pools: %d (%v)", code, err)
	}
	action := "/admin/pools/" + pool
	form := adminForm(t, string(body), action, name, value)
	for k, v := range set {
		form.fields[k] = v
	}
	code, loc, resp, err := portalPost(admin, host, action, form.fields)
	if err == nil && code == http.StatusOK {
		// Clearing a maintenance is confirmed first (the rule of 5 Dec
		// 2026): the page holds the same form with confirm=yes.
		confirm := pageForm(t, resp, action)
		if confirm.fields.Get("confirm") != "yes" || !strings.Contains(resp, "Cancel") {
			t.Fatalf("POST %s answered a page without the confirmation form; body %.500s", action, resp)
		}
		code, loc, resp, err = portalPost(admin, host, action, confirm.fields)
	}
	if err != nil || code != http.StatusSeeOther || !strings.HasPrefix(loc, "/admin/pools") {
		t.Fatalf("POST %s %s=%s: %d Location %q (%v); body %.500s", action, name, value, code, loc, err, resp)
	}
}

// setMaintenanceOnPage puts the card in maintenance from from through the
// Pools page.
func setMaintenanceOnPage(t *testing.T, admin *http.Client, host, pool, card string, from time.Time) {
	t.Helper()
	maintenancePost(t, admin, host, pool, "action", "set-maintenance", url.Values{
		"maintenanceTarget": {"card:" + card}, "maintenanceFrom": {from.UTC().Format(maintenanceInput)},
	})
}

// nextMinutes is the cluster's now plus d, rounded up to the next whole
// minute (the form's precision), in UTC: the controller starts maintenance
// by its own clock.
func nextMinutes(t *testing.T, d time.Duration) time.Time {
	t.Helper()
	return clusterNow(t).Add(d).Truncate(time.Minute).Add(time.Minute)
}

// maintenanceCondition is the reservation's Maintenance condition, nil when none.
func maintenanceCondition(g *v1alpha1.GPUReservation) *metav1.Condition {
	return meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionMaintenance)
}

// poolB40 asks for 40Gi of pool b for d, or the size of the real card.
func poolB40(ns, name string, d time.Duration) *v1alpha1.GPUReservation {
	ga := newAssignment(ns, name)
	ga.Spec.Pool, ga.Spec.Memory, ga.Spec.Duration = secondPool, sliceOf(card.second.slice), &metav1.Duration{Duration: d}
	return ga
}

// extendTo sets the reservation's duration with oc, as a user does.
func extendTo(t *testing.T, ga *v1alpha1.GPUReservation, d time.Duration) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
			return err
		}
		cur.Spec.Duration = &metav1.Duration{Duration: d}
		return k8sClient.Update(opContext(t), &cur)
	})
	if err != nil {
		t.Fatalf("extend %s: %v", ga.Name, err)
	}
}

// keepMaintenance puts the second pool back when the test ends: the portal writes
// its maintenance, so restorePool and not setPoolSpec. The simulated pool is first
// cleared of what an interrupted run left; a real card's run does not start with it.
func keepMaintenance(t *testing.T) {
	t.Helper()
	restorePool(t, secondPool)
	if !card.real {
		setPoolSpec(t, secondPool, map[string]any{"maintenance": nil})
	}
}

// TestMaintenanceScheduledWarnsAndBounds (scenarios 1 to 3): a 3-day 40Gi
// reservation on pool b; through the Admin editor its card goes into
// maintenance in 2 days. The reservation is told (Scheduled, one event) and
// keeps running; My reservations shows the chip and the words and offers no
// Extend past the date; the Pools page lists the card with the team, the
// namespace and the end, and the text to copy names the team;
// status.maintenance carries the team. A new 3-day request does not land on
// the card (another card, or NoCapacity with the maintenance hint). A 1-day
// reservation extended with oc to 3 days ends at the date.
func TestMaintenanceScheduledWarnsAndBounds(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	waitPoolBSizes(t, card.second.sizes)
	keepMaintenance(t)
	ns := newTestNamespace(t, "e2e-maint")
	joinTeam(t, ns)
	grantEdit(t, ns)
	long := poolB40(ns, "long", 72*time.Hour)
	createAssignment(t, long)
	held := waitReserved(t, long)
	card := held.Status.Card
	if card == "" {
		t.Fatalf("the reservation has no status.card: %+v", held.Status)
	}

	admin, host := portalAdmin(t)
	from := nextMinutes(t, 48*time.Hour)
	setMaintenanceOnPage(t, admin, host, secondPool, card, from)
	got := waitForAssignment(t, long, 2*time.Minute, "Maintenance True (Scheduled)", func(g *v1alpha1.GPUReservation) bool {
		c := maintenanceCondition(g)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonMaintenanceScheduled
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != held.Status.Device {
		t.Errorf("reservation on the card in maintenance: %s on %s, want kept Reserved", got.Status.Phase, got.Status.Device)
	}
	waitEventsWithReason(t, ns, v1alpha1.EventMaintenanceScheduled, 1)
	poll(t, 2*time.Minute, "status.maintenance carries the team", func(ctx context.Context) (bool, string) {
		var gp v1alpha1.GPUPool
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: secondPool}, &gp); err != nil {
			return false, err.Error()
		}
		for _, e := range gp.Status.Maintenance {
			if e.Card == card && slices.Contains(e.Teams, got.Status.Team) && slices.Contains(e.Namespaces, ns) {
				return true, ""
			}
		}
		return false, fmt.Sprintf("%+v", gp.Status.Maintenance)
	})
	poll(t, 2*time.Minute, "the Pools page lists the team to warn", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin/pools", nil)
		text := textOfHTML(string(b))
		return err == nil && code == http.StatusOK && strings.Contains(text, ns+"/long") &&
				strings.Contains(text, "ends after maintenance starts") && strings.Contains(text, got.Status.Team+": "+ns+"/long"),
			fmt.Sprintf("GET /admin/pools: %d (%v)", code, err)
	})

	password := userPassword(t)
	oauth := discoverOAuth(t)
	session := portalLogin(t, host, ingressTransport(t, host, oauth), oauth, testUser, password)
	poll(t, 2*time.Minute, "My reservations shows the maintenance", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
		text := textOfHTML(string(b))
		// The portal's own sentence (decision 42), the controller's message
		// staying under Technical details.
		return err == nil && code == http.StatusOK && strings.Contains(text, "Maintenance ") && strings.Contains(text, "goes into maintenance on") &&
			!strings.Contains(string(b), "/assignments/long/extend"), fmt.Sprintf("GET /namespaces: %d (%v)", code, err)
	})

	// A request ending after the date does not land on the card.
	next := poolB40(ns, "next", 72*time.Hour)
	createAssignment(t, next)
	placed := waitForAssignment(t, next, 3*time.Minute, "Reserved elsewhere or NoCapacity", func(g *v1alpha1.GPUReservation) bool {
		reason, _ := reservedReason(g)
		return g.Status.Phase == v1alpha1.PhaseReserved || reason == reasonNoCapacity
	})
	if _, msg := reservedReason(placed); placed.Status.Phase == v1alpha1.PhaseReserved && placed.Status.Card == card {
		t.Errorf("a 3-day request landed on the card in maintenance %s", card)
	} else if placed.Status.Phase != v1alpha1.PhaseReserved && !strings.Contains(msg, "in maintenance from") {
		t.Errorf("NoCapacity message %q, want the maintenance hint", msg)
	}
	deleteAssignment(t, next)

	// A 1-day reservation extended past the date ends at the date.
	short := poolB40(ns, "short", 24*time.Hour)
	createAssignment(t, short)
	shortHeld := waitReserved(t, short)
	want := heldDurationAnchor(t, shortHeld).Add(72 * time.Hour)
	extendTo(t, short, 72*time.Hour)
	cut := waitForAssignment(t, short, 2*time.Minute, "the extension cut at the date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Status.ExpiresAt != nil
	})
	if cut.Status.Card == card {
		want = from // on the card in maintenance: cut at the date
	}
	if !cut.Status.ExpiresAt.Time.Equal(want) {
		t.Errorf("short (card %s) expires %s, want %s (the card in maintenance is %s)", cut.Status.Card, cut.Status.ExpiresAt, want, card)
	}
	deleteAssignment(t, short)
	deleteAssignment(t, long)
}

// TestMaintenanceWholeCards (scenario 4): on pool C in whole cards, one card
// in maintenance (set with oc): a 1-card 3-day request lands on the other.
func TestMaintenanceWholeCards(t *testing.T) {
	requireWholeCardPool(t)
	setPoolSpec(t, wholeCardPool, map[string]any{"maintenance": nil})
	ns := newTestNamespace(t, "e2e-maint-whole")
	joinTeam(t, ns)
	// The card a first request gets is the one put in maintenance.
	first := reserved(t, cardsAssignment(ns, "first", 1))
	away := first.Status.Card
	deleteAssignment(t, first)
	if away == "" {
		t.Fatalf("the first whole card has no status.card: %+v", first.Status)
	}
	setPoolSpec(t, wholeCardPool, map[string]any{"maintenance": []map[string]any{
		{"card": away, "from": clusterNow(t).Add(24 * time.Hour).Format(time.RFC3339)},
	}})
	ga := cardsAssignment(ns, "one-card", 1)
	ga.Spec.Duration = &metav1.Duration{Duration: 72 * time.Hour}
	got := reserved(t, ga)
	if got.Status.Card == away {
		t.Errorf("the whole card landed on %s, in maintenance", away)
	}
	deleteAssignment(t, ga)
}

// TestMaintenanceStartsAndClears (scenarios 5 and 6): a 1-hour reservation
// on pool b whose card goes into maintenance in about 2 minutes (the form's
// precision): after the date it is InProgress, still Reserved; the Admin view
// shows "In maintenance" and the metric counts it started. Cleared through
// the editor: Cleared, the metric drops, and a request that waited (or not)
// is placed.
func TestMaintenanceStartsAndClears(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	waitPoolBSizes(t, card.second.sizes)
	keepMaintenance(t)
	ns := newTestNamespace(t, "e2e-maint-start")
	joinTeam(t, ns)
	scrape := controllerScraper(t, ns)
	ga := poolB40(ns, "running", time.Hour)
	createAssignment(t, ga)
	held := waitReserved(t, ga)

	admin, host := portalAdmin(t)
	from := nextMinutes(t, time.Minute)
	setMaintenanceOnPage(t, admin, host, secondPool, held.Status.Card, from)
	got := waitForAssignment(t, ga, untilCluster(t, from)+2*time.Minute, "Maintenance True (InProgress)", func(g *v1alpha1.GPUReservation) bool {
		c := maintenanceCondition(g)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonMaintenanceInProgress
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || !got.DeletionTimestamp.IsZero() {
		t.Errorf("reservation after the date: %s, want kept Reserved", got.Status.Phase)
	}
	waitEventsWithReason(t, ns, v1alpha1.EventMaintenanceStarted, 1)
	started := map[string]string{"pool": secondPool, "state": "started"}
	waitMetric(t, scrape, "opengpuaas_reservations_on_maintenance_cards", started, 1)
	poll(t, 2*time.Minute, "the Admin view shows In maintenance", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin", nil)
		return err == nil && code == http.StatusOK && strings.Contains(string(b), "In maintenance"), fmt.Sprintf("GET /admin: %d (%v)", code, err)
	})
	waiting := poolB40(ns, "waiting", time.Hour)
	createAssignment(t, waiting)

	maintenancePost(t, admin, host, secondPool, "maintenanceCard", held.Status.Card, nil)
	waitForAssignment(t, ga, 2*time.Minute, "Maintenance False (Cleared)", func(g *v1alpha1.GPUReservation) bool {
		c := maintenanceCondition(g)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonMaintenanceCleared
	})
	waitEventsWithReason(t, ns, v1alpha1.EventMaintenanceCleared, 1)
	waitMetric(t, scrape, "opengpuaas_reservations_on_maintenance_cards", started, 0)
	waitReserved(t, waiting)
	deleteAssignment(t, waiting)
	deleteAssignment(t, ga)
}

// TestMaintenanceNodeShortcut (scenario 7): "every card of this node" on the
// Pools page writes one entry per card of pool b on that node (two on the
// static base); nothing is written to the Node. The entries are removed when
// the test ends.
func TestMaintenanceNodeShortcut(t *testing.T) {
	requireAssignmentAPI(t)
	keepMaintenance(t)
	sl, err := poolBSlices(opContext(t))
	if err != nil || len(sl) == 0 || sl[0].Spec.NodeName == nil {
		t.Fatalf("pool b's slices: %v (%d)", err, len(sl))
	}
	node := *sl[0].Spec.NodeName
	var nodeBefore corev1.Node
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: node}, &nodeBefore); err != nil {
		t.Fatal(err)
	}
	admin, host := portalAdmin(t)
	maintenancePost(t, admin, host, secondPool, "action", "set-maintenance", url.Values{
		"maintenanceTarget": {"node:" + node}, "maintenanceFrom": {nextMinutes(t, 24*time.Hour).Format(maintenanceInput)},
	})
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: secondPool}, &gp); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range gp.Spec.Maintenance {
		got = append(got, e.Card)
	}
	if len(slices.Compact(slices.Clone(got))) != card.second.cards {
		t.Errorf("entries %v, want one per card of node %s: %d", got, node, card.second.cards)
	}
	var nodeAfter corev1.Node
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Name: node}, &nodeAfter); err != nil {
		t.Fatal(err)
	}
	if nodeAfter.Spec.Unschedulable != nodeBefore.Spec.Unschedulable || len(nodeAfter.Spec.Taints) != len(nodeBefore.Spec.Taints) {
		t.Errorf("node %s was cordoned or uncordoned", node)
	}
}

// waitEventsWithReason polls, up to a minute, until the namespace lists
// exactly want events with the reason: a condition written by the
// controller can be read before its event is listable.
func waitEventsWithReason(t *testing.T, ns, reason string, want int) {
	t.Helper()
	poll(t, time.Minute, fmt.Sprintf("%d %s event(s)", want, reason), func(ctx context.Context) (bool, string) {
		got := listEventsWithReason(ctx, t, ns, reason)
		return len(got) == want, fmt.Sprintf("%s events %v", reason, got)
	})
}
