package portal

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

type journeyCase struct {
	// server makes the portal of the journey; nil: journeyServer.
	server func(t *testing.T, publicURL string) testServer
	seed   func(*testing.T, testServer, map[string]string)
	verify func(*testing.T, testServer, map[string]string)
}

var ciJourneys, labOnlyJourneys = journeyLists()

// The write fixtures live in a separate change based on the same dev
// revision. Keep both changes testable independently. Once registered,
// the complete set must be supplied or the inventory test fails.
type writeJourneyProvider interface {
	writeWorkflowCases() map[string][2]func(*testing.T, testServer, map[string]string)
}

func journeyLists() (map[string]journeyCase, map[string]string) {
	ci := firstJourneyCases()
	lab := labJourneyReasons()
	provider, ok := any(testServer{}).(writeJourneyProvider)
	if !ok {
		for _, id := range pendingWrites {
			lab[id] = "write or refusal fixture pending in F10-2"
		}
		return ci, lab
	}
	for id, pair := range provider.writeWorkflowCases() {
		ci[id] = journeyCase{seed: func(t *testing.T, s testServer, fx map[string]string) {
			switch id {
			case "A-renew", "A-delete", "A-make-lifetime", "T-team-quota", "T-team-switches", "T-namespace-labels", "B-team-quota-invalid", "B-back-reload", "B-stale-forms", "B-release-twice", "B-two-tabs", "B-rate-limit":
				seedJourneyReservation(s, fx)
			}
			if pair[0] != nil {
				pair[0](t, s, fx)
			}
		}, verify: pair[1]}
	}
	return ci, lab
}

func firstJourneyCases() map[string]journeyCase {
	cases := userJourneyCases()
	for _, id := range []string{"A-home", "A-pools-and-cards", "A-teams-namespaces", "A-usage", "A-guide", "A-inventory"} {
		cases[id] = journeyCase{}
	}
	// The past-page pool filter is built from ended billing records.
	cases["A-past"] = journeyCase{seed: func(t *testing.T, s testServer, fx map[string]string) {
		mem := &billing.Memory{}
		s.srv.billing = mem
		now := time.Now().UTC()
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		putRecords(t, mem, billed("past", fx["namespace"], fx["team"], 20, start, 1, nil))
	}}
	// A card with Xid 79, a node outside OpenGPUaaS, and a refused request of a
	// team that holds nothing.
	cases["A-observe"] = journeyCase{seed: func(t *testing.T, s testServer, fx map[string]string) {
		refused := assignment("big", "pool-a", "", "", v1alpha1.PhaseFailed)
		refused.Namespace, refused.Status.Team = "team-d", "team-d"
		refused.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonOverQuota}}
		s.invr.assignments = append(s.invr.assignments, refused)
		fx["refusedTeam"] = "team-d"
		s.kube.gpuPools = []v1alpha1.GPUPool{poolObject("pool-a"), poolObject("pool-b")}
		putFigures(t, s, "pool-a", 0, 3*time.Minute, 30720, 73, 300, 62)
		putErrors(t, s, "pool-a", 0, 3, 79)
		outside(s, "node-c", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-c", Phase: v1alpha1.NodePhaseUnmanaged})
		s.srv.inventory.Expire()
		fx["problem"], fx["card"], fx["nodeOutside"] = "Xid 79", cardPath(t, s, "pool-a", 0), "node-c"
	}}
	cases["A-nodes"] = nodeJourneyCase()
	cases["A-reservations"] = journeyCase{seed: func(_ *testing.T, s testServer, fx map[string]string) { seedJourneyReservation(s, fx) }}
	cases["B-double-click"] = journeyCase{verify: func(t *testing.T, s testServer, fx map[string]string) {
		s.kube.mu.Lock()
		defer s.kube.mu.Unlock()
		count := 0
		for _, a := range s.kube.assignments {
			if a.Namespace == fx["namespace"] {
				count++
			}
		}
		if count != 1 {
			t.Errorf("double submit left %d reservations, want one", count)
		}
	}}
	for id, w := range poolWorkflows() {
		cases[id] = w.journeyCase()
	}
	return cases
}

// ciOnlyJourneys are the journeys that the lab table must not have, each with
// its reason. A journey is in one of the two, never in none.
func ciOnlyJourneys() map[string]string {
	reasons := map[string]string{}
	for id, w := range poolWorkflows() {
		reasons[id] = w.why
	}
	reasons["A-nodes"] = nodesOffLab
	reasons["U-reserve-cost"] = "it needs a price in a currency and the OpenShift AI option, which the lab's pools do not have"
	return reasons
}

func labJourneyReasons() map[string]string {
	return map[string]string{
		"U-extend-expired":    "controller expiry",
		"U-ending-amber":      "controller expiry and card reuse",
		"U-idle-warning":      "controller idle detection",
		"U-usage-range":       "controller usage samples",
		"U-sign-out":          "OAuth proxy logout",
		"U-release-with-pods": "pods holding a claim",
		"A-reclaim":           "pods holding a claim",
		"A-settings":          "operator MIG switch",
		"B-session-expiry":    "OAuth proxy session expiry",
		"B-reclaim-no-reason": "pods holding a claim",
		"B-over-quota":        "admission policy quota enforcement",
	}
}

var pendingWrites = []string{
	"A-renew",
	"A-delete",
	"A-make-lifetime",
	"A-pool-settings",
	"A-price",
	"A-maintenance",
	"T-approve-lifetime",
	"T-approve-needs-limit",
	"T-refuse-lifetime",
	"T-team-quota",
	"T-team-switches",
	"T-namespace-labels",
	"B-own-request",
	"B-approve-stale",
	"B-team-quota-invalid",
	"B-other-team-namespace",
	"B-invalid-values",
	"B-back-reload",
	"B-no-access",
	"B-no-team-no-level",
	"B-stale-forms",
	"B-release-twice",
	"B-two-tabs",
	"B-csrf",
	"B-not-found",
	"B-rate-limit",
	"B-admin-routes",
}

// Read the actual table rather than maintaining a second list of journeys
// that have a cluster-side assertion after the browser finishes.
func workflowChecks(t *testing.T) map[string]bool {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "../../test/e2e/workflows_test.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	checks := make(map[string]bool)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "workflowJourneys" {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			list, ok := node.(*ast.CompositeLit)
			if !ok {
				return true
			}
			typ, ok := list.Type.(*ast.ArrayType)
			if !ok {
				return true
			}
			elem, ok := typ.Elt.(*ast.Ident)
			if !ok || elem.Name != "workflowJourney" {
				return true
			}
			for _, item := range list.Elts {
				row, ok := item.(*ast.CompositeLit)
				if !ok {
					t.Fatal("expected a workflowJourney literal")
				}
				id := ""
				verify := false
				for _, field := range row.Elts {
					kv, ok := field.(*ast.KeyValueExpr)
					if !ok {
						t.Fatal("expected named journey fields")
					}
					switch fmt.Sprint(kv.Key) {
					case "id":
						lit, ok := kv.Value.(*ast.BasicLit)
						if !ok {
							t.Fatal("expected literal journey ID")
						}
						id, err = strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatal(err)
						}
					case "verify":
						verify = true
					}
				}
				if _, seen := checks[id]; seen || id == "" {
					t.Fatalf("duplicate or empty e2e journey ID %q", id)
				}
				checks[id] = verify
			}
			return false
		})
	}
	if len(checks) == 0 {
		t.Fatal("no workflowJourneys entries found")
	}
	return checks
}

func checkJourneyLists(ids []string, checks map[string]bool, ci map[string]journeyCase, lab, ciOnly map[string]string) error {
	seen := make(map[string]bool)
	for _, id := range ids {
		if seen[id] {
			return fmt.Errorf("duplicate browser journey %s", id)
		}
		seen[id] = true
		verify, onLab := checks[id]
		why, offLab := ciOnly[id]
		if onLab == offLab {
			return fmt.Errorf("%s must be in the lab table or in the CI-only list, and not in both", id)
		}
		if offLab && strings.TrimSpace(why) == "" {
			return fmt.Errorf("%s needs a CI-only reason", id)
		}
		entry, inCI := ci[id]
		reason, inLab := lab[id]
		if inCI == inLab {
			return fmt.Errorf("%s must be in exactly one journey list", id)
		}
		if inLab && offLab {
			return fmt.Errorf("%s runs nowhere: it is lab-only and CI-only", id)
		}
		if inLab && strings.TrimSpace(reason) == "" {
			return fmt.Errorf("%s needs a lab-only reason", id)
		}
		if inCI && verify && entry.verify == nil {
			return fmt.Errorf("%s needs a CI verification twin", id)
		}
	}
	if len(seen) == 0 || len(ci) == 0 {
		return fmt.Errorf("empty browser or CI journey list")
	}
	if len(seen) != len(checks)+len(ciOnly) || len(seen) != len(ci)+len(lab) {
		return fmt.Errorf("stale journey entries: browser %d, e2e %d, CI-only %d, CI %d, lab-only %d", len(seen), len(checks), len(ciOnly), len(ci), len(lab))
	}
	return nil
}

// Fast checks need no Node installation. The tagged suite also checks
// the actual exports, including computed names and shorthand properties.
func journeyLiteralIDs(data []byte) []string {
	re := regexp.MustCompile(`\bid\s*:\s*['"]([^'"]+)['"]`)
	var ids []string
	for _, m := range re.FindAllSubmatch(data, -1) {
		ids = append(ids, string(m[1]))
	}
	return ids
}

func TestJourneyInlineID(t *testing.T) {
	ids := journeyLiteralIDs([]byte("{ id: 'B-inline', run() {} }"))
	if len(ids) != 1 || ids[0] != "B-inline" {
		t.Fatal("missed inline journey")
	}
}

func TestJourneyInventory(t *testing.T) {
	paths, err := filepath.Glob("../../test/workflows/journeys/*.mjs")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, journeyLiteralIDs(data)...)
	}
	if err := checkJourneyLists(ids, workflowChecks(t), ciJourneys, labOnlyJourneys, ciOnlyJourneys()); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d CI, %d lab-only, %d CI-only", len(ciJourneys), len(labOnlyJourneys), len(ciOnlyJourneys()))
}

func TestJourneyListRejectsDrift(t *testing.T) {
	ids := []string{"a"}
	ci := map[string]journeyCase{"a": {}}
	checks := map[string]bool{"a": false}
	if err := checkJourneyLists(ids, checks, ci, nil, nil); err != nil {
		t.Fatal(err)
	}
	withC := map[string]journeyCase{"a": {}, "c": {}}
	if err := checkJourneyLists([]string{"a", "c"}, checks, withC, nil, map[string]string{"c": "why"}); err != nil {
		t.Errorf("a CI-only journey with its reason: %v", err)
	}
	for label, err := range map[string]error{
		"extra":                     checkJourneyLists([]string{"a", "b"}, checks, ci, nil, nil),
		"missing":                   checkJourneyLists(ids, checks, nil, nil, nil),
		"both":                      checkJourneyLists(ids, checks, ci, map[string]string{"a": "lab"}, nil),
		"missing twin":              checkJourneyLists(ids, map[string]bool{"a": true}, ci, nil, nil),
		"stale":                     checkJourneyLists(ids, checks, ci, map[string]string{"b": "lab"}, nil),
		"duplicate":                 checkJourneyLists([]string{"a", "a"}, checks, ci, nil, nil),
		"lab table and CI-only":     checkJourneyLists(ids, checks, ci, nil, map[string]string{"a": "why"}),
		"CI-only without a reason":  checkJourneyLists([]string{"a", "c"}, checks, withC, nil, map[string]string{"c": " "}),
		"CI-only and lab-only":      checkJourneyLists([]string{"a", "c"}, checks, ci, map[string]string{"c": "lab"}, map[string]string{"c": "why"}),
		"CI-only that is not there": checkJourneyLists(ids, checks, withC, nil, map[string]string{"c": "why"}),
	} {
		if err == nil {
			t.Errorf("accepted %s", label)
		}
	}
}
