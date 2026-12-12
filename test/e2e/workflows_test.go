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
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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
const (
	workflowsModulesEnv    = "E2E_WORKFLOWS_NODE_MODULES"
	workflowsBrowserEnv    = "A11Y_BROWSER"
	workflowsOutEnv        = "E2E_WORKFLOWS_OUT"
	workflowsDefaultEdge   = `C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe`
	workflowsJourneyBudget = 20 * time.Minute
)

// workflowFixtures is what a journey reads from the fixtures file: names the
// test made, never the user names or the password.
type workflowFixtures struct {
	Namespace      string `json:"namespace,omitempty"`      // alice may edit it; it has a team and the level default
	OtherNamespace string `json:"otherNamespace,omitempty"` // another team's: alice has no role there
	Team           string `json:"team,omitempty"`           // the team of Namespace
	PoolSlice      string `json:"poolSlice,omitempty"`      // raw name of a pool that offers slices
	PoolWhole      string `json:"poolWhole,omitempty"`      // raw name of the whole-card pool
	PoolSecond     string `json:"poolSecond,omitempty"`     // raw name of the second pool (cards of 40 GB and 80 GB)
	Reservation    string `json:"reservation,omitempty"`    // a name for the reservation the journey makes, or the one that exists
	NewReservation string `json:"newReservation,omitempty"` // a name for a second reservation the journey makes
	Pod            string `json:"pod,omitempty"`            // a pod of the test that uses the reservation
	OtherTeam      string `json:"otherTeam,omitempty"`      // a team to move the namespace to

	NoTeamNamespace  string `json:"noTeamNamespace,omitempty"`  // alice may edit it; no team label
	NoLevelNamespace string `json:"noLevelNamespace,omitempty"` // alice may edit it; a team label, no level
}

type workflowJourney struct {
	id    string
	admin bool
	// setup makes the fixtures; nil for a journey the script skips.
	setup func(t *testing.T) workflowFixtures
	// skip is the reason a journey cannot run honestly: the subtest skips before
	// any fixture or browser (the script of the journey carries the same reason).
	skip string
	// verify reads the cluster after the journey; nil when the report is all.
	verify func(t *testing.T, fx workflowFixtures)
}

// workflowEnv is what every journey run shares.
type workflowEnv struct {
	node, script, browser, modules, hostRules, host, out, password string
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

// workflowNamespace is a namespace alice may edit, with a team and the level
// default.
func workflowNamespace(t *testing.T) string {
	t.Helper()
	ns := newTestNamespace(t, "e2e-wf")
	labelTeam(t, ns)
	grantEdit(t, ns)
	return ns
}

func workflowUser(t *testing.T) workflowFixtures {
	t.Helper()
	return workflowFixtures{Namespace: workflowNamespace(t), PoolSlice: firstPool(), PoolWhole: thirdPool}
}

// workflowReserved is workflowUser with a Timed reservation of alice that
// runs (the reservation is deleted with the namespace).
func workflowReserved(t *testing.T) workflowFixtures {
	t.Helper()
	fx := workflowUser(t)
	fx.Reservation = newTeam(t, "wf-r") // unique name, not a team
	reservedAs(t, fx.Namespace, fx.Reservation, v1alpha1.KindTimed)
	return fx
}

func workflowNamed(t *testing.T) workflowFixtures {
	t.Helper()
	fx := workflowUser(t)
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

// reservationExists fails unless the journey's reservation is there and alice's.
func reservationExists(t *testing.T, fx workflowFixtures) {
	t.Helper()
	var ga v1alpha1.GPUReservation
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: fx.Namespace, Name: fx.Reservation}, &ga); err != nil {
		t.Fatalf("the journey's reservation %s/%s: %v", fx.Namespace, fx.Reservation, err)
	}
	if ga.Spec.Requester != testUser {
		t.Errorf("the reservation records requester %q, want the user of the journey", ga.Spec.Requester)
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

// extendedOnce waits until the reservation's end is its creation plus the
// hour it asked for plus one day, and stays there: Back and Reload must not
// have added a second day.
func extendedOnce(t *testing.T, fx workflowFixtures) {
	t.Helper()
	key := client.ObjectKey{Namespace: fx.Namespace, Name: fx.Reservation}
	var ga v1alpha1.GPUReservation
	poll(t, time.Minute, "the end moved by one day", func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, key, &ga); err != nil {
			return false, err.Error()
		}
		return ga.Status.ExpiresAt != nil && ga.Status.ExpiresAt.Time.Equal(ga.CreationTimestamp.Add(25*time.Hour)), fmt.Sprintf("expiresAt %v", ga.Status.ExpiresAt)
	})
	time.Sleep(5 * time.Second)
	if err := k8sClient.Get(context.Background(), key, &ga); err != nil {
		t.Fatalf("read %s: %v", fx.Reservation, err)
	}
	if ga.Status.ExpiresAt == nil || !ga.Status.ExpiresAt.Time.Equal(ga.CreationTimestamp.Add(25*time.Hour)) {
		t.Errorf("the end is %v, not creation + 25h: the reservation was extended again", ga.Status.ExpiresAt)
	}
}

func workflowJourneys() []workflowJourney {
	none := func(*testing.T) workflowFixtures { return workflowFixtures{} }
	return []workflowJourney{
		// Team user.
		{id: "U-inventory", setup: workflowUser},
		{id: "U-reserve-slice", setup: workflowNamed, verify: reservationExists},
		{id: "U-reserve-whole-card", setup: workflowNamed, verify: reservationExists},
		{id: "U-add-days", setup: workflowReserved, verify: extendedOnce},
		{id: "U-release", setup: workflowReserved, verify: reservationGone},
		{id: "U-full-pool", setup: workflowFull},
		{id: "U-use-in-pod", setup: workflowReserved},
		{id: "U-help", setup: none},
		{id: "U-add-days-bound", setup: workflowReserved, verify: notExtended},
		{id: "U-extend-expired", setup: workflowExpired},
		{id: "U-release-with-pods", setup: workflowConsumer},
		{id: "U-lifetime-request", setup: workflowTwoReservations},
		{id: "U-ending-soon", setup: workflowReserved},
		{id: "U-ending-amber", setup: workflowEndingSoon},
		{id: "U-past-reservations", setup: workflowUser},
		{id: "U-billing", setup: workflowUser},
		{id: "U-limit-table", setup: workflowAtLimit},
		{id: "U-no-team", setup: workflowNoTeam},
		{id: "U-theme", setup: none},
		{id: "U-sign-out", setup: none},
		{id: "U-no-reload-while-typing", setup: workflowReserved},
		{id: "U-show-sizes", setup: workflowUser},
		{id: "U-idle-warning", skip: "U20 needs the simulated usage source and the idle threshold to pass (minutes of real time); the idle e2e scenarios own it"},
		{id: "U-usage-range", skip: "U21 needs sampled usage history, which builds up over real time; the page offers no range links without it"},

		// Administrator.
		{id: "A-home", admin: true, setup: none},
		{id: "A-reservations", admin: true, setup: workflowReserved},
		{id: "A-pools-and-cards", admin: true, setup: func(*testing.T) workflowFixtures { return workflowFixtures{PoolSlice: firstPool()} }},
		{id: "A-teams-namespaces", admin: true, setup: func(t *testing.T) workflowFixtures {
			fx := workflowUser(t)
			fx.Team = testTeamOf(t, fx.Namespace)
			return fx
		}},
		{id: "A-renew", admin: true, setup: workflowReserved},
		{id: "A-delete", admin: true, setup: workflowReserved, verify: reservationGone},
		{id: "A-reclaim", admin: true, setup: workflowConsumer},
		{id: "A-make-lifetime", admin: true, setup: workflowTimedInLifetimeTeam},
		{id: "A-past", admin: true, setup: workflowUser},
		{id: "A-pool-settings", admin: true, setup: workflowPool},
		{id: "A-price", admin: true, setup: workflowPool},
		{id: "A-maintenance", admin: true, setup: workflowPoolSecond},
		{id: "A-usage", admin: true, setup: none},
		{id: "A-settings", admin: true, setup: none},
		{id: "A-guide", admin: true, setup: none},
		{id: "A-inventory", admin: true, setup: none},

		// Team administration, as the administrator.
		{id: "T-approve-lifetime", admin: true, setup: workflowLifetime("40Gi"), verify: decided(v1alpha1.DecisionApproved)},
		{id: "T-approve-needs-limit", admin: true, setup: workflowLifetime(""), verify: stillUndecided},
		{id: "T-refuse-lifetime", admin: true, setup: workflowLifetime("40Gi"), verify: decided(v1alpha1.DecisionRefused)},
		{id: "T-team-quota", admin: true, setup: workflowTeam},
		{id: "T-team-switches", admin: true, setup: workflowTeam},
		{id: "T-namespace-labels", admin: true, setup: workflowLabels},
		{id: "B-own-request", admin: true, setup: workflowOwnRequest, verify: stillUndecided},
		{id: "B-approve-stale", admin: true, setup: workflowLifetime("40Gi"), verify: stillUndecided},
		{id: "B-team-quota-invalid", admin: true, setup: workflowTeam, verify: quotaUnchanged},
		{id: "B-reclaim-no-reason", admin: true, setup: workflowConsumer, verify: notReclaimed},

		// Bad paths of the team user.
		{id: "B-other-team-namespace", setup: func(t *testing.T) workflowFixtures {
			fx := workflowUser(t)
			fx.OtherNamespace = newTestNamespace(t, "e2e-wf-other")
			labelTeam(t, fx.OtherNamespace) // a team of its own, and no role for alice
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
		{id: "B-session-expiry", setup: none},
		{id: "B-csrf", setup: workflowUser, verify: wantReservations(0, inNamespace)},
		{id: "B-not-found", setup: none},
		{id: "B-rate-limit", setup: workflowReserved, verify: notExtended},
		{id: "B-admin-routes", setup: workflowLifetime("40Gi"), verify: stillUndecided},
	}
}

// TestWorkflows runs every journey of test/workflows in its own subtest. Run
// one with -run TestWorkflows/U-release. The reports and screenshots stay in
// the folder the test logs.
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
	}
	t.Logf("reports and screenshots: %s", out)

	for _, j := range workflowJourneys() {
		t.Run(j.id, func(t *testing.T) {
			if j.skip != "" {
				t.Skipf("journey %s is skipped: %s", j.id, j.skip)
			}
			if j.admin {
				bindPortalAdmin(t)
			}
			var fx workflowFixtures
			if j.setup != nil {
				fx = j.setup(t)
			}
			runWorkflowJourney(t, env, j, fx)
			if j.verify != nil && !t.Failed() {
				j.verify(t, fx)
			}
		})
	}
}

// runWorkflowJourney runs one journey in the browser and fails the subtest
// with the report's failures. The password reaches the child only through its
// environment.
func runWorkflowJourney(t *testing.T, env workflowEnv, j workflowJourney, fx workflowFixtures) {
	t.Helper()
	user := testUser
	if j.admin {
		user = adminTestUser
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
	cmd.Env = append(os.Environ(), "WF_USER_TEAM="+testUser, "WF_USER_ADMIN="+adminTestUser, "WF_PASSWORD="+env.password)
	if idp := os.Getenv(identityEnv); idp != "" {
		cmd.Env = append(cmd.Env, "WF_IDP="+idp)
	}
	output, runErr := cmd.CombinedOutput()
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
