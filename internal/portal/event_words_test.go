package portal

import (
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
)

// TestEventWords: each reason the controller and the portal write has a
// plain sentence, and a reason without one is shown as it is.
func TestEventWords(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ reason, want string }{
		{"StaleConsumerPruned", "Pods that no longer exist were removed from the claim's users"},
		{"PodStopped", "A pod was stopped"},
		{"DeletedAfterExpiry", "Deleted after it expired"},
		{"OverQuota", "Over the team's limit"},
		{"AdminReclaimed", "Reclaimed by an administrator"},
		// True for every wait, whole cards and strict order included (review of #245).
		{"NoCapacity", "Waiting for a free GPU"},
		// Not made again in a pool being removed.
		{"ClaimDeleted", "The claim is being deleted"},
		{"SomethingNew", "SomethingNew"},
		{"", ""},
	} {
		if got := eventWords(tc.reason); got != tc.want {
			t.Errorf("eventWords(%q) = %q, want %q", tc.reason, got, tc.want)
		}
	}
}

// TestEventWordsCoverTheWritersReasons: no reason of the controller or the
// portal is left as jargon.
func TestEventWordsCoverTheWritersReasons(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{
		"Reserved", "Rejected", "Expired", "Unschedulable", "Released", "ClaimInUse", "AllocationLost", "NameConflict",
		"ClaimDeleted", "PodRejected", "NoCapacity", "PoolDisabled", "PoolEnabled", "NoPriceInForce", "CurrencyUnread", "PlacementFallback", "ClaimRecreated",
		"MarkingTooLarge", "PositionFallback", "RenewalHeld", "RenewalCapped", "Renewed", "Shortened", "LifetimeApproved",
		"LifetimeActive", "AwaitingApproval", "ApprovalRefused", "OverLifetimeLimit", "DeletedAfterExpiry",
		"DeletedAfterIdleRelease", "DeletedAfterRefusal", "PodStopped", "PodStopFailed", "ForcedStop", "PodsStopSoon",
		"StaleConsumerPruned", "Reclaimed", "Queued", "IdleReleaseScheduled", "IdleReleaseCancelled", "IdleReleased",
		"BillingSplitsExhausted", "BillingRecordOrphaned", "BillingHoldNotRecorded", "OldWholeCardKey", "DevicePluginGPUs",
		"NoDevicesPublished", "NoDevicePublished", "ClaimOrphaned", "CardUnhealthy", "CardRecovered", "WithinMaximum",
		"MaximumLowered", "NodeLeftPool", "StoredTimeGranted", "PoolOpen", "TeamMember", "WithinQuota", "TeamDisabled", "NoTeamLabel", "TeamChanged",
		"SwitchedOff", "NotGranted", "NoLevel", "BelowLevel", "OverQuota", "OverNamespaceCap", "OverCreationLimit",
		"OverStock", "OverWaitingLimit", "PoolNotOpen", "NamespaceResourceQuota", "QuotaHeldByUnpublished", "MIGModeMismatch",
		reasonAdminDeleted, reasonAdminRenewed, reasonPortalRenewed, reasonPortalReleased, reasonAdminPoolSaved,
		reasonAdminTeamSaved, reasonAdminLifetimeApproved, reasonAdminLifetimeRefused, reasonAdminLifetimeSet,
		reasonAdminNamespaceLabelled, reasonAdminReclaimed, reasonAdminMIGModeChanged, reasonPortalExtended,
		reasonPortalLifetimeRequested,
	} {
		if got := eventWords(reason); got == reason || got == "" || strings.HasSuffix(got, ".") {
			t.Errorf("eventWords(%q) = %q: no plain sentence", reason, got)
		}
	}
}

// TestAdminHistoryReasonInPlainWords: the History's Reason column says the
// sentence and keeps the raw name in a disclosure; an unknown reason is shown as it is.
func TestAdminHistoryReasonInPlainWords(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	pruned := assignmentEvent("team-a", "x", "StaleConsumerPruned", "pruned", now.Add(-time.Minute))
	pruned.Source.Component = eventComponent
	unknown := assignmentEvent("team-a", "x", "SomethingNew", "new", now.Add(-2*time.Minute))
	unknown.Source.Component = eventComponent
	s.kube.events = append(s.kube.events, pruned, unknown)
	body := s.do("GET", "/admin", "root").Body.String()
	containsAll(t, "the history", body,
		"Pods that no longer exist were removed from the claim&#39;s users",
		`<details><summary>Raw name</summary><code>StaleConsumerPruned</code></details>`,
		"<td>SomethingNew</td>")
}

// TestEventWordsCoverReasonsFoundInSource: the reasons the controller records
// as events (its event constants and the api constants on its recorder, onEvent
// and offEvent lines) and the portal's own reason constants all have a
// sentence, so a reason added later without one fails here.
func TestEventWordsCoverReasonsFoundInSource(t *testing.T) {
	t.Parallel()
	apiConsts := stringConsts(t, "../../api/v1alpha1", func(string) bool { return true })
	var reasons []string
	for _, v := range stringConsts(t, ".", func(n string) bool { return strings.HasPrefix(n, "reason") }) {
		reasons = append(reasons, v)
	}
	// Exported ones too (EventMaintenanceWebhookFailed, on a GPUPool), and
	// every Event constant of the api, whatever line records it.
	for _, v := range stringConsts(t, "../controller", func(n string) bool {
		return strings.HasPrefix(n, "event") || strings.HasPrefix(n, "Event")
	}) {
		reasons = append(reasons, v)
	}
	for n, v := range apiConsts {
		if strings.HasPrefix(n, "Event") {
			reasons = append(reasons, v)
		}
	}
	uses := regexp.MustCompile(`v1alpha1\.((?:Reason|Event|PoolReason)\w+)`)
	files, err := filepath.Glob("../controller/*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(src), "\n") {
			if !regexp.MustCompile(`recorder\.\w*Event|actionEvent|onEvent|offEvent`).MatchString(line) {
				continue
			}
			for _, m := range uses.FindAllStringSubmatch(line, -1) {
				if v, ok := apiConsts[m[1]]; ok {
					reasons = append(reasons, v)
				}
			}
		}
	}
	if len(reasons) < 40 {
		t.Fatalf("found only %d reasons in the source: the scan is broken", len(reasons))
	}
	for _, reason := range reasons {
		if got := eventWords(reason); got == reason {
			t.Errorf("the reason %q has no plain sentence in eventSentences", reason)
		}
	}
}

// stringConsts are the string constants of the Go files in dir (tests
// excluded) whose name keep accepts, by name.
func stringConsts(t *testing.T, dir string, keep func(name string) bool) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, entry := range entries {
		if name := entry.Name(); !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i >= len(vs.Values) || !keep(name.Name) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil {
							out[name.Name] = v
						}
					}
				}
			}
		}
	}
	return out
}

// TestAdminHistoryForeignEventShownRaw: only an event whose source is the
// portal or the controller is put in words; one claiming another source keeps
// its reason as written.
func TestAdminHistoryForeignEventShownRaw(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	e := assignmentEvent("team-a", "x", "PodStopped", "forged", s.clk.Now().Add(-time.Minute))
	e.Source.Component = "someone"
	s.kube.events = append(s.kube.events, e)
	body := s.do("GET", "/admin", "root").Body.String()
	if !strings.Contains(body, "<td>PodStopped</td>") || strings.Contains(body, "A pod was stopped") {
		t.Error("a foreign event was put in the project's words")
	}
}
