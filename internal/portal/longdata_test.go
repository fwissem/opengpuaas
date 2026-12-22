package portal

import (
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
	"github.com/fwissem/opengpuaas/internal/billing"
)

// The long sample data: what a big cluster puts on the portal's pages. The
// layout check (layout_test.go) measures the pages it gives.
const (
	longNodes        = 64
	longCards        = 8 * longNodes // half of them in each pool
	longReservations = 200           // all of team-b, a card each
	longLifetimes    = 30            // of these, waiting for an administrator
	longTeams        = 50
	longRecords      = 200                 // ended reservations, a namespace each: Past and the billing rows
	longCardErrors   = observeCardsPerPage // all that one view of Problems reads
	longRefused      = 36                  // requests over their limit: 100 problems with the errors
	longEvents       = 60
)

// longDataServer is a billing server, so at billingNow, with the long sample
// data in the stand-in API.
func longDataServer(t *testing.T) testServer {
	t.Helper()
	s, records := newBillingServer(t)
	s.kube.gpuPools = []v1alpha1.GPUPool{poolObject("pool-a"), poolObject("pool-b")}
	setLifetimeLimit(s, "40Gi")
	now := s.clk.Now()

	s.invr.mu.Lock()
	s.invr.slices, s.invr.assignments = nil, nil
	for n := range longNodes {
		node, driver, model := fmt.Sprintf("gpu-worker-%02d", n+1), driverA, "SIM-A-80GB"
		if n%2 == 1 {
			driver, model = driverB, "SIM-B-80GB"
		}
		slices := partitionedCards(driver, node, model, longCards/longNodes)
		for i := range slices {
			for _, d := range slices[i].Spec.Devices {
				// The helper numbers the cards of one node: make them the node's.
				d.Attributes["parentUUID"] = resourcev1.DeviceAttribute{StringValue: ptr.To(node + "-" + *d.Attributes["parentUUID"].StringValue)}
			}
		}
		s.invr.slices = append(s.invr.slices, slices...)
		s.kube.nodes = append(s.kube.nodes, wholeNode(node, corev1.ConditionTrue, now.Add(-24*time.Hour)))
	}
	s.invr.mu.Unlock()

	for i := range longReservations {
		name := fmt.Sprintf("training-run-%03d", i+1)
		if i%13 == 0 {
			name += "-long-name-for-distributed-experiment"
		}
		n, card := i/8, i%8
		ga := reservedAssignment("team-b", name, now.Add(-time.Hour), now.Add(time.Duration(1+i%71)*time.Hour))
		ga.Spec.Pool = []string{"pool-a", "pool-b"}[n%2]
		ga.Status.Team, ga.Status.Node = "team-b", fmt.Sprintf("gpu-worker-%02d", n+1)
		ga.Status.ResourcePool, ga.Status.Device = ga.Status.Node, fmt.Sprintf("card-%d-part-0", card)
		idle := metav1.ConditionFalse
		if i%7 == 0 {
			idle = metav1.ConditionTrue
		}
		withUsage(ga, v1alpha1.GPUReservationUsage{}, idle)
		if i < 6*longLifetimes && i%6 == 0 {
			ga.Spec.Kind = v1alpha1.KindLifetime
			ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime,
				Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonAwaitingApproval})
		}
		s.kube.put(ga)
		s.invr.assignments = append(s.invr.assignments, *s.kube.get("team-b", name))
	}
	for i := range longRefused {
		refused := assignment(fmt.Sprintf("too-big-%02d", i+1), "pool-b", "", "", v1alpha1.PhaseFailed)
		refused.Namespace, refused.Status.Team = "team-c", "team-c"
		refused.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse,
			Reason: v1alpha1.ReasonOverQuota, LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}}
		s.invr.assignments = append(s.invr.assignments, refused)
	}

	for i := range longTeams - 3 { // beside team-a, team-b and team-c
		team := fmt.Sprintf("research-team-%02d", i+1)
		s.kube.namespaces[team] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: team, Labels: teamed(team)}}
		s.kube.gpuTeams = append(s.kube.gpuTeams, teamObject(team, team))
	}
	half := billing.Weight(500_000)
	for i := range longRecords {
		id := fmt.Sprintf("%03d", i+1)
		putRecords(t, records, billed(id, "batch-"+id, fmt.Sprintf("research-team-%02d", i%longTeams+1), 20,
			time.Date(2026, 1, 5, i%24, 0, 0, 0, time.UTC), 1+i%9, &half))
	}
	for i := range longEvents {
		s.kube.events = append(s.kube.events, assignmentEvent("team-b", fmt.Sprintf("training-run-%03d", i+2), "Reserved", "a GPU is reserved", now.Add(-time.Duration(i)*time.Minute)))
	}

	// One reading in three is missing and one is old; the first cards report
	// an error.
	for _, pool := range []string{"pool-a", "pool-b"} {
		for i, card := range poolCards(t, s, pool) {
			if i%3 == 2 && i >= longCardErrors {
				continue
			}
			ago := 3 * time.Minute
			if i%3 == 1 {
				ago = 40 * time.Minute
			}
			fine := usageSeries(now.Add(-ago-5*time.Minute), 5*time.Minute, repeat(12, int32(1024*(i%64))), repeat(12, int32(i%101)))
			fine.PowerWatts, fine.TemperatureCelsius, fine.State = repeat(12, int32(70+i%320)), repeat(12, int32(30+i%55)), repeat(12, 0)
			if pool == "pool-a" && i < longCardErrors {
				fine.XidCode = repeat(12, 79)
			}
			putCardHistory(t, s, pool, card, fine)
		}
	}
	return s
}

// longDataPages are the pages the long sample data fills, by the name their
// height limit has.
func longDataPages(t *testing.T, s testServer) map[string]string {
	t.Helper()
	pages := map[string]string{}
	for _, p := range []struct{ name, path, user string }{
		{"free GPUs", "/inventory", "alice"},
		{"my reservations", "/namespaces", "alice"},
		{"reserve", "/assign?namespace=team-b", "alice"},
		{"home", routeAdminHome, "root"},
		{"reservations", "/admin", "root"},
		{"approvals", routeAdminApprovals, "root"},
		{"past reservations", routeAdminPast + "?month=2026-01", "root"},
		{"pools", routeAdminPools, "root"},
		{"teams", routeAdminTeamsNamespaces, "root"},
		{"team", "/admin/teams/team-b", "root"},
		{"usage", routeAdminUsage + "?month=2026-01&group=namespace", "root"},
		{"observe", "/admin/observe", "root"},
		{"observe cards", "/admin/observe/cards", "root"},
		{"observe card", cardPath(t, s, "pool-a", 0), "root"},
		{"observe problems", problemsPath, "root"},
		{"observe time", "/admin/observe/time", "root"},
	} {
		rec := s.do(http.MethodGet, p.path, p.user)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", p.path, rec.Code)
		}
		pages["long "+p.name] = rec.Body.String()
	}
	return pages
}

// TestLongDataFillsThePages: every page shows the long data it is measured
// with; a page that stays short because its data is missing proves nothing.
func TestLongDataFillsThePages(t *testing.T) {
	t.Parallel()
	pages := longDataPages(t, longDataServer(t))
	for _, tt := range []struct {
		page, mark string
		want       int
	}{
		{"free GPUs", `<li class="pool-card`, longCards},
		{"my reservations", `<h4 class="reservation-name">`, longReservations},
		{"reservations", `<tr class="detail"`, longReservations},
		{"approvals", `<tr id="req-`, longLifetimes},
		{"past reservations", `<tr><th scope="row"><span class="nowrap">`, longRecords},
		{"pools", `<li class="pool-card`, longCards},
		{"pools", `<strong>Node `, longNodes},
		{"teams", `>Team settings</a>`, longTeams},
		{"usage", `<th scope="row">batch-`, longRecords},
		{"observe cards", `<tr id="`, observeCardsPerPage},
		{"observe problems", `Last GPU error reported: Xid 79`, longCardErrors},
		{"observe problems", `Over the team`, longRefused},
	} {
		if n := strings.Count(pages["long "+tt.page], tt.mark); n != tt.want {
			t.Errorf("%s shows %q %d times, want %d", tt.page, tt.mark, n, tt.want)
		}
	}
}
