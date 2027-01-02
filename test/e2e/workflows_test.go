//go:build e2e && !dynamic

package e2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/portal"
)

// The scripted browser suite of the portal's journeys (test/workflows,
// docs/test-workflows.md): Node and Playwright drive a Chromium-based browser
// through the OAuth login and the pages, one journey per subtest. Each
// subtest makes the namespaces and reservations its journey needs with the
// helpers of this package, runs `node test/workflows/run.mjs --journey ID`,
// reads the report, and afterwards reads the cluster: a refused request must
// have created or changed nothing. Playwright is not vendored, as for
// test/a11y: a missing node, Playwright or browser fails the test with the
// way to fix it, it never skips.
//
//	E2E_WORKFLOWS_NODE_MODULES  folder with node_modules/playwright (default test/a11y/node_modules)
//	A11Y_BROWSER                Chromium-based browser (default: Edge at its Windows path)
//	E2E_WORKFLOWS_OUT           folder for the reports and screenshots (default: a temp folder)
//	E2E_WORKFLOWS_WORKERS       journeys at once, 1 to 4 (default 1); worker k > 1 runs as alice-k and gpu-admin-k
const (
	workflowsModulesEnv    = "E2E_WORKFLOWS_NODE_MODULES"
	workflowsBrowserEnv    = "A11Y_BROWSER"
	workflowsOutEnv        = "E2E_WORKFLOWS_OUT"
	workflowsWorkersEnv    = "E2E_WORKFLOWS_WORKERS"
	workflowsMaxWorkers    = 4
	workflowsDefaultEdge   = `C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe`
	workflowsJourneyBudget = 20 * time.Minute
)

// workflowIdentity is the pair of users one worker runs its journeys as: the
// portal keeps its sessions, its admin grant and its write rate limit per
// user, so two journeys at once never share one.
type workflowIdentity struct{ user, admin string }

// workflowIdentities reads E2E_WORKFLOWS_WORKERS: worker 1 is alice and
// gpu-admin, worker k is alice-k and gpu-admin-k, users of the lab with the
// same password.
func workflowIdentities(t *testing.T) []workflowIdentity {
	t.Helper()
	n := 1
	if v := os.Getenv(workflowsWorkersEnv); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > workflowsMaxWorkers {
			t.Fatalf("%s=%q: want a number from 1 to %d (one pair of users per worker)", workflowsWorkersEnv, v, workflowsMaxWorkers)
		}
	}
	ids := []workflowIdentity{{user: testUser, admin: adminTestUser}}
	for k := 2; k <= n; k++ {
		ids = append(ids, workflowIdentity{user: fmt.Sprintf("%s-%d", testUser, k), admin: fmt.Sprintf("%s-%d", adminTestUser, k)})
	}
	return ids
}

// workflowFixtures is what a journey reads from the fixtures file: names the
// test made, never the user names or the password.
type workflowFixtures struct {
	Namespace      string `json:"namespace,omitempty"`      // the user may edit it; it has a team and the level default
	OtherNamespace string `json:"otherNamespace,omitempty"` // another team's: the user has no role there
	Team           string `json:"team,omitempty"`           // the team of Namespace
	PoolSlice      string `json:"poolSlice,omitempty"`      // raw name of a pool that offers slices
	PoolWhole      string `json:"poolWhole,omitempty"`      // raw name of the whole-card pool
	PoolSecond     string `json:"poolSecond,omitempty"`     // raw name of the second pool (cards of 40 GB and 80 GB)
	Reservation    string `json:"reservation,omitempty"`    // a name for the reservation the journey makes, or the one that exists
	NewReservation string `json:"newReservation,omitempty"` // a name for a second reservation the journey makes
	Pod            string `json:"pod,omitempty"`            // a pod of the test that uses the reservation
	OtherTeam      string `json:"otherTeam,omitempty"`      // a team to move the namespace to

	NoTeamNamespace  string `json:"noTeamNamespace,omitempty"`  // the user may edit it; no team label
	NoLevelNamespace string `json:"noLevelNamespace,omitempty"` // the user may edit it; a team label, no level

	ReleaseAt string `json:"releaseAt,omitempty"` // the date the controller scheduled the idle release for, RFC 3339 UTC to the minute
	NoHourly  bool   `json:"noHourly,omitempty"`  // a real card: no hourly figure was seeded
	Problem   string `json:"problem,omitempty"`   // the text of a problem a card has on Observe
	Card      string `json:"card,omitempty"`      // the address of that card's page

	// The card of the run (cardSettings), for every journey: the size the
	// scenarios ask for as a page says it and as a request names it, and on a
	// real card that there is one pool, with the texts of all its sizes.
	SliceText string `json:"sliceText"`
	SliceSize string `json:"sliceSize"`
	OnePool   bool   `json:"onePool,omitempty"`
	SizeTexts string `json:"sizeTexts,omitempty"` // comma-separated

	durationAnchor time.Time        // captured before the journey; unexported
	id             workflowIdentity // who runs the journey; unexported, so never in the fixtures file
}

type workflowJourney struct {
	id    string
	admin bool
	// serial journeys run alone, before the others, as worker 1: they change
	// what every journey sees (settings, a pool, a cluster-wide count) or
	// end sessions on purpose.
	serial bool
	// setup makes the fixtures for the identity that runs the journey.
	setup func(t *testing.T, id workflowIdentity) workflowFixtures
	// verify reads the cluster after the journey; nil when the report is all.
	verify func(t *testing.T, fx workflowFixtures)
}

// workflowEnv is what every journey run shares.
type workflowEnv struct {
	node, script, browser, modules, hostRules, host, out, password string
	users                                                          *workflowUserClock
}

// workflowUserClock spaces the journeys of one user: the portal reuses a
// user's namespace list and teams for its --sar-cache-ttl, so a journey that
// signs in sooner after the last one of the same user reads that journey's
// deleted namespaces (the team tile of U-inventory, the team of U-billing).
type workflowUserClock struct {
	ttl   time.Duration
	mu    sync.Mutex
	ready map[string]time.Time // per user: when the portal's cache of the last journey is gone
}

// wait blocks until user's previous journey is older than the cache.
func (c *workflowUserClock) wait(user string) {
	c.mu.Lock()
	at := c.ready[user]
	c.mu.Unlock()
	time.Sleep(time.Until(at))
}

// done marks the end of user's journey: the portal answered its last page.
// The user's next journey starts hold later.
func (c *workflowUserClock) done(user string, hold time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready[user] = time.Now().Add(hold)
}

// portalCacheTTL is the portal Deployment's --sar-cache-ttl (as
// --sar-cache-ttl=D or --sar-cache-ttl D), or the portal's default when the
// argument is absent, plus a second of margin.
func portalCacheTTL(t *testing.T) time.Duration {
	t.Helper()
	var dep appsv1.Deployment
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: portalNamespace, Name: portalDeployment}, &dep); err != nil {
		t.Fatalf("read the portal Deployment %s/%s: %v", portalNamespace, portalDeployment, err)
	}
	const flag = "--sar-cache-ttl"
	ttl, from := portal.DefaultSARCacheTTL, "the portal's default"
	for _, c := range dep.Spec.Template.Spec.Containers {
		for i, a := range c.Args {
			v, ok := strings.CutPrefix(a, flag+"=")
			if !ok && a == flag && i+1 < len(c.Args) {
				v, ok = c.Args[i+1], true
			}
			if !ok {
				continue
			}
			d, err := time.ParseDuration(v)
			if err != nil {
				t.Fatalf("the portal's %s %q does not parse: %v", flag, v, err)
			}
			ttl, from = d, "the portal Deployment"
		}
	}
	t.Logf("portal %s is %s (%s): a user's next journey starts that plus 1s after the last", flag, ttl, from)
	return ttl + time.Second
}

// workflowReport is the part of workflows-report.json the test reads.
type workflowReport struct {
	Error    string `json:"error"`
	Journeys []struct {
		ID          string `json:"id"`
		Status      string `json:"status"`
		Error       string `json:"error"`
		FailingStep string `json:"failingStep"`
		Failures    []struct {
			Check   string `json:"check"`
			Finding string `json:"finding"`
			Step    string `json:"step"`
			Message string `json:"message"`
		} `json:"failures"`
	} `json:"journeys"`
}

// workflowTooling finds node, Playwright and the browser, and fails the test
// with the way to fix it when one is missing.
func workflowTooling(t *testing.T) (node, browser, modules string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("the workflow suite needs node on PATH (it never skips): %v", err)
	}
	browser = cmp.Or(os.Getenv(workflowsBrowserEnv), workflowsDefaultEdge)
	modules = cmp.Or(os.Getenv(workflowsModulesEnv), filepath.Join("..", "a11y", "node_modules"))
	if _, err := os.Stat(browser); err != nil {
		t.Fatalf("the workflow suite needs a Chromium-based browser: none at %s; set %s (see docs/test-workflows.md, How to run)", browser, workflowsBrowserEnv)
	}
	if _, err := os.Stat(filepath.Join(modules, "playwright")); err != nil {
		t.Fatalf("the workflow suite needs Playwright: none at %s; set %s to a folder that has playwright (see docs/test-workflows.md, How to run)", modules, workflowsModulesEnv)
	}
	if modules, err = filepath.Abs(modules); err != nil {
		t.Fatal(err)
	}
	return node, browser, modules
}

// workflowNamespace is a namespace the journey's user may edit, with a team
// of its own and the level default.
func workflowNamespace(t *testing.T, id workflowIdentity) string {
	t.Helper()
	ns := newTestNamespace(t, "e2e-wf")
	labelTeam(t, ns)
	grantRole(t, ns, id.user, "edit")
	return ns
}

func workflowUser(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	return workflowFixtures{Namespace: workflowNamespace(t, id), PoolSlice: firstPool(), PoolWhole: thirdPool}
}

// workflowReserved is workflowUser with a Timed reservation of the user that
// runs (the reservation is deleted with the namespace).
func workflowReserved(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx, _ := workflowReservedGA(t, id)
	fx.durationAnchor = heldDurationAnchor(t, getReservation(t, fx))
	return fx
}

func workflowNamed(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx := workflowUser(t, id)
	fx.Reservation = newTeam(t, "wf-n")
	return fx
}

// reservationsIn lists the reservations of ns.
func reservationsIn(t *testing.T, ns string) []v1alpha1.GPUReservation {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var list v1alpha1.GPUReservationList
	if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
		t.Fatalf("list reservations of %s: %v", ns, err)
	}
	return list.Items
}

func wantReservations(n int, namespaces ...func(workflowFixtures) string) func(*testing.T, workflowFixtures) {
	return func(t *testing.T, fx workflowFixtures) {
		t.Helper()
		for _, of := range namespaces {
			ns := of(fx)
			if got := len(reservationsIn(t, ns)); got != n {
				t.Errorf("namespace %s holds %d reservations after the journey, want %d", ns, got, n)
			}
		}
	}
}

func inNamespace(fx workflowFixtures) string { return fx.Namespace }
func inOther(fx workflowFixtures) string     { return fx.OtherNamespace }

// reservationExists fails unless the journey's reservation is there and its user's.
func reservationExists(t *testing.T, fx workflowFixtures) {
	t.Helper()
	var ga v1alpha1.GPUReservation
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: fx.Namespace, Name: fx.Reservation}, &ga); err != nil {
		t.Fatalf("the journey's reservation %s/%s: %v", fx.Namespace, fx.Reservation, err)
	}
	if ga.Spec.Requester != fx.id.user {
		t.Errorf("the reservation records requester %q, want the user of the journey", ga.Spec.Requester)
	}
}

// sliceReserved is reservationExists for a journey that chose the asked size.
func sliceReserved(t *testing.T, fx workflowFixtures) {
	t.Helper()
	reservationExists(t, fx)
	if m := getReservation(t, fx).Spec.Memory; m == nil || m.Cmp(*sliceOf(card.first.slice)) != 0 {
		t.Errorf("the journey reserved %v, want a slice of %s", m, card.first.slice)
	}
}

// reservationGone waits for the released reservation to be deleted.
func reservationGone(t *testing.T, fx workflowFixtures) {
	t.Helper()
	poll(t, 2*time.Minute, "the released reservation is deleted", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKey{Namespace: fx.Namespace, Name: fx.Reservation}, &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(err), fmt.Sprintf("get: %v", err)
	})
}

// extendedOnce waits until the reservation's end is its captured duration start plus the
// hour it asked for plus one day, and stays there: Back and Reload must not
// have added a second day.
func extendedOnce(t *testing.T, fx workflowFixtures) {
	t.Helper()
	key := client.ObjectKey{Namespace: fx.Namespace, Name: fx.Reservation}
	var ga v1alpha1.GPUReservation
	want := fx.durationAnchor.Add(25 * time.Hour)
	poll(t, time.Minute, "the end moved by one day", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, key, &ga); err != nil {
			return false, err.Error()
		}
		return ga.Status.ExpiresAt != nil && ga.Status.ExpiresAt.Time.Equal(want), fmt.Sprintf("expiresAt %v", ga.Status.ExpiresAt)
	})
	time.Sleep(5 * time.Second)
	if err := k8sClient.Get(context.Background(), key, &ga); err != nil {
		t.Fatalf("read %s: %v", fx.Reservation, err)
	}
	if ga.Status.ExpiresAt == nil || !ga.Status.ExpiresAt.Time.Equal(want) {
		t.Errorf("the end is %v, want %v: the reservation was extended again", ga.Status.ExpiresAt, want)
	}
}

// workflowJourneys lists the journeys. A journey runs in parallel with the
// others unless it is serial: its fixtures are its own (namespaces, teams,
// reservations, the identity's users), and what it reads on a shared page is
// a row of its own or a property every row keeps (A-reservations filters on
// its namespace; A-usage, A-settings, A-home and U-inventory read headings and
// tiles, not counts). The first pool's 8 slices hold the at most 2 that one
// journey takes on each of the 4 workers. On a real card journeysLeftOut names
// the ones that are left out there.
func workflowJourneys() []workflowJourney {
	none := func(*testing.T, workflowIdentity) workflowFixtures { return workflowFixtures{} }
	return []workflowJourney{
		// Team user.
		{id: "U-inventory", setup: workflowUser},
		{id: "U-reserve-slice", setup: workflowNamed, verify: sliceReserved},
		{id: "U-reserve-whole-card", setup: workflowNamed, verify: reservationExists},
		{id: "U-add-days", setup: workflowReserved, verify: extendedOnce},
		{id: "U-release", setup: workflowReserved, verify: reservationGone},
		{id: "U-full-pool", serial: true, setup: workflowFull}, // fills the first pool and reads "Full" and "0 of N free"
		{id: "U-use-in-pod", setup: workflowReserved},
		{id: "U-help-search", setup: none},
		{id: "U-help", setup: none},
		{id: "U-add-days-bound", setup: workflowReserved, verify: notExtended},
		{id: "U-extend-expired", setup: workflowExpired},
		{id: "U-release-with-pods", setup: workflowConsumer},
		{id: "U-lifetime-request", setup: workflowTwoReservations},
		{id: "U-ending-soon", setup: workflowReserved},
		{id: "U-ending-amber", setup: workflowEndingSoon, verify: endedThenReused},
		{id: "U-past-reservations", setup: workflowUser},
		{id: "U-billing", setup: workflowUser},
		{id: "U-limit-table", setup: workflowAtLimit},
		{id: "U-no-team", setup: workflowNoTeam},
		{id: "U-theme", setup: none},
		{id: "U-sign-out", serial: true, setup: none}, // ends a session on purpose
		{id: "U-no-reload-while-typing", setup: workflowReserved},
		{id: "U-show-sizes", setup: workflowUser},
		{id: "U-offline-pool", serial: true, setup: workflowOfflinePool}, // takes the second pool's cards offline
		{id: "U-idle-warning", serial: true, setup: workflowIdleWarning}, // sets the cluster's idle settings: 1 min threshold, release On
		{id: "U-usage-range", setup: workflowUsageRange},

		// Administrator.
		{id: "A-home", admin: true, setup: none},
		{id: "A-reservations", admin: true, setup: workflowReserved},
		{id: "A-pools-and-cards", admin: true, setup: func(*testing.T, workflowIdentity) workflowFixtures { return workflowFixtures{PoolSlice: firstPool()} }},
		{id: "A-teams-namespaces", admin: true, setup: func(t *testing.T, id workflowIdentity) workflowFixtures {
			fx := workflowUser(t, id)
			fx.Team = testTeamOf(t, fx.Namespace)
			return fx
		}},
		{id: "A-renew", admin: true, setup: workflowReserved},
		{id: "A-delete", admin: true, setup: workflowReserved, verify: reservationGone},
		{id: "A-reclaim", admin: true, setup: workflowConsumer},
		{id: "A-make-lifetime", admin: true, setup: workflowTimedInLifetimeTeam},
		{id: "A-past", admin: true, setup: workflowUser},
		{id: "A-pool-settings", admin: true, serial: true, setup: workflowPool},     // renames the first pool, whose name other journeys read
		{id: "A-price", admin: true, serial: true, setup: workflowPool},             // changes the first pool's price entries (billing)
		{id: "A-maintenance", admin: true, serial: true, setup: workflowPoolSecond}, // puts a card of the second pool in maintenance
		{id: "A-usage", admin: true, setup: none},
		{id: "A-observe", admin: true, setup: workflowCardProblem},
		{id: "A-settings", admin: true, setup: none},
		{id: "A-guide", admin: true, setup: none},
		{id: "A-inventory", admin: true, setup: none},

		// Team administration, as the administrator.
		{id: "T-approve-lifetime", admin: true, serial: true, setup: workflowLifetime(card.first.times(2)), verify: decided(v1alpha1.DecisionApproved)}, // reads the bell's cluster-wide count of waiting requests
		{id: "T-approve-needs-limit", admin: true, setup: workflowLifetime(""), verify: stillUndecided},
		{id: "T-refuse-lifetime", admin: true, setup: workflowLifetime(card.first.times(2)), verify: decided(v1alpha1.DecisionRefused)},
		{id: "T-team-quota", admin: true, setup: workflowTeam},
		{id: "T-team-switches", admin: true, setup: workflowTeam},
		{id: "T-namespace-labels", admin: true, setup: workflowLabels},
		{id: "B-own-request", admin: true, setup: workflowOwnRequest, verify: stillUndecided},
		{id: "B-approve-stale", admin: true, setup: workflowLifetime(card.first.times(2)), verify: stillUndecided},
		{id: "B-team-quota-invalid", admin: true, setup: workflowTeam, verify: quotaUnchanged},
		{id: "B-reclaim-no-reason", admin: true, setup: workflowConsumer, verify: notReclaimed},

		// Bad paths of the team user.
		{id: "B-other-team-namespace", setup: func(t *testing.T, id workflowIdentity) workflowFixtures {
			fx := workflowUser(t, id)
			fx.OtherNamespace = newTestNamespace(t, "e2e-wf-other")
			labelTeam(t, fx.OtherNamespace) // a team of its own, and no role for the user
			return fx
		}, verify: wantReservations(0, inNamespace, inOther)},
		{id: "B-invalid-values", setup: workflowUser, verify: wantReservations(0, inNamespace)},
		{id: "B-double-click", setup: workflowNamed, verify: wantReservations(1, inNamespace)},
		{id: "B-back-reload", setup: workflowReserved, verify: extendedOnce},
		{id: "B-over-quota", setup: workflowAtLimit, verify: wantReservations(1, inNamespace)},
		{id: "B-no-access", setup: workflowNoAccess},
		{id: "B-no-team-no-level", setup: workflowNoLevel, verify: wantReservations(0, inNamespace, inNoTeam, inNoLevel)},
		{id: "B-stale-forms", setup: workflowReserved, verify: notExtended},
		{id: "B-release-twice", setup: workflowReserved, verify: reservationGone},
		{id: "B-two-tabs", setup: workflowReserved, verify: reservationGone},
		{id: "B-session-expiry", serial: true, setup: none}, // ends a session on purpose
		{id: "B-csrf", setup: workflowUser, verify: wantReservations(0, inNamespace)},
		{id: "B-not-found", setup: none},
		{id: "B-rate-limit", serial: true, setup: workflowReserved, verify: notExtended}, // walks into the write rate limit
		{id: "B-admin-routes", setup: workflowLifetime(card.first.times(2)), verify: stillUndecided},
	}
}

// TestWorkflows runs every journey of test/workflows in its own subtest. Run
// one with -run TestWorkflows/U-release. The reports and screenshots stay in
// the folder the test logs. The serial journeys run first, one by one, as
// worker 1; then the others, E2E_WORKFLOWS_WORKERS at a time, each as the
// worker it takes from the pool (go test's -parallel must be at least as
// high, or fewer run at once).
func TestWorkflows(t *testing.T) {
	requireAssignmentAPI(t)
	node, browser, modules := workflowTooling(t)
	script, err := filepath.Abs(filepath.Join("..", "workflows", "run.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	out := os.Getenv(workflowsOutEnv)
	if out == "" {
		if out, err = os.MkdirTemp("", "workflows-"); err != nil {
			t.Fatal(err)
		}
	}
	host := portalHost(t)
	oauth := discoverOAuth(t)
	addr, _ := ingressAddress(t, oauth)
	env := workflowEnv{
		node: node, script: script, browser: browser, modules: modules, host: host, out: out,
		hostRules: "MAP *." + ingressDomain(t, host) + " " + addr,
		password:  userPassword(t),
		users:     &workflowUserClock{ttl: portalCacheTTL(t), ready: map[string]time.Time{}},
	}
	t.Logf("reports and screenshots: %s", out)

	ids := workflowIdentities(t)
	// Once for the whole run: the binding is one ClusterRoleBinding, and the
	// cleanups run after every subtest, parallel ones included.
	for _, id := range ids {
		bindWorkflowAdmin(t, id.admin)
	}
	workers := make(chan workflowIdentity, len(ids))
	for _, id := range ids {
		workers <- id
	}

	journeys := workflowJourneys()
	for _, j := range journeys {
		if j.serial {
			t.Run(j.id, func(t *testing.T) { workflowSubtest(t, env, j, ids[0]) })
		}
	}
	if len(ids) > 1 {
		requirePoolHeadroom(t, len(ids))
	}
	for _, j := range journeys {
		if j.serial {
			continue
		}
		t.Run(j.id, func(t *testing.T) {
			if len(ids) > 1 {
				t.Parallel()
			}
			id := <-workers
			// Registered first, so it runs last: the identity goes back once
			// the journey's namespaces are gone and its sessions deleted.
			t.Cleanup(func() { workers <- id })
			workflowSubtest(t, env, j, id)
		})
	}
}

// workflowSubtest makes the journey's fixtures for id, runs it and reads the
// cluster afterwards.
func workflowSubtest(t *testing.T, env workflowEnv, j workflowJourney, id workflowIdentity) {
	t.Helper()
	if why := card.journeyLeftOut(j.id); why != "" {
		t.Skipf("journey %s is left out on this card: %s", j.id, why)
	}
	var fx workflowFixtures
	if j.setup != nil {
		fx = j.setup(t, id)
	}
	fx.id = id
	fx.SliceText, fx.SliceSize = gbLabel(card.first.slice), card.first.slice
	if card.real {
		fx.OnePool = true
		var texts []string
		for _, size := range card.first.sizeList() {
			texts = append(texts, gbLabel(size))
		}
		fx.SizeTexts = strings.Join(texts, ",")
	}
	runWorkflowJourney(t, env, j, fx)
	if j.verify != nil && !t.Failed() {
		j.verify(t, fx)
	}
}

// runWorkflowJourney runs one journey in the browser and fails the subtest
// with the report's failures. The password reaches the child only through its
// environment.
func runWorkflowJourney(t *testing.T, env workflowEnv, j workflowJourney, fx workflowFixtures) {
	t.Helper()
	user := fx.id.user
	if j.admin {
		user = fx.id.admin
	}
	t.Cleanup(func() { deletePortalTokens(t, user) })

	out := filepath.Join(env.out, j.id)
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	fixtures := filepath.Join(out, "fixtures.json")
	raw, err := json.Marshal(fx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixtures, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), workflowsJourneyBudget)
	defer cancel()
	cmd := exec.CommandContext(ctx, env.node, env.script,
		"--base", "https://"+env.host, "--browser", env.browser, "--node-modules", env.modules,
		"--journey", j.id, "--out", out, "--fixtures", fixtures, "--host-rules", env.hostRules)
	cmd.Env = append(os.Environ(), "WF_USER_TEAM="+fx.id.user, "WF_USER_ADMIN="+fx.id.admin, "WF_PASSWORD="+env.password)
	if idp := os.Getenv(identityEnv); idp != "" {
		cmd.Env = append(cmd.Env, "WF_IDP="+idp)
	}
	env.users.wait(user)
	output, runErr := cmd.CombinedOutput()
	hold := env.users.ttl
	if j.id == "B-rate-limit" {
		// It may empty the user's write bucket: the next journey gets it full.
		hold = max(hold, portal.WriteRateWindow)
	}
	env.users.done(user, hold)
	t.Logf("%s\nreport and screenshots: %s", output, out)

	var exit *exec.ExitError
	switch {
	case runErr == nil:
		skipIfSkipped(t, out)
		return
	case errors.As(runErr, &exit) && exit.ExitCode() == 1:
		reportWorkflowFailures(t, out)
	default:
		t.Fatalf("the browser suite could not run (exit code and tooling error above): %v", runErr)
	}
}

// reportWorkflowFailures fails t with the failures of the report in dir.
func reportWorkflowFailures(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "workflows-report.json"))
	if err != nil {
		t.Fatalf("a journey failed and left no report: %v", err)
	}
	var rep workflowReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("read the report: %v", err)
	}
	for _, j := range rep.Journeys {
		if j.Status == "pass" {
			continue
		}
		t.Errorf("journey %s failed, first at %q", j.ID, j.FailingStep)
		for i, f := range j.Failures {
			if i == 15 {
				t.Errorf("... %d more in the report", len(j.Failures)-i)
				break
			}
			t.Errorf("[%s %s] %s: %s", f.Check, f.Finding, f.Step, f.Message)
		}
	}
}

// skipIfSkipped skips the subtest, with the script's reason, when the journey
// says it cannot run honestly (a journey the catalogue lists but real time or
// hardware decides).
func skipIfSkipped(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "workflows-report.json"))
	if err != nil {
		t.Fatalf("the journey left no report: %v", err)
	}
	var rep workflowReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("read the report: %v", err)
	}
	for _, j := range rep.Journeys {
		if j.Status == "skipped" {
			t.Skipf("journey %s is skipped by its script: %s", j.ID, j.Error)
		}
	}
}
