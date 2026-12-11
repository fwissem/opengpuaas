package portal

import (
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
		"ClaimDeleted", "PodRejected", "NoCapacity", "PoolDisabled", "PoolEnabled", "PlacementFallback", "ClaimRecreated",
		"MarkingTooLarge", "PositionFallback", "RenewalHeld", "RenewalCapped", "Renewed", "Shortened", "LifetimeApproved",
		"LifetimeActive", "AwaitingApproval", "ApprovalRefused", "OverLifetimeLimit", "DeletedAfterExpiry",
		"DeletedAfterIdleRelease", "DeletedAfterRefusal", "PodStopped", "PodStopFailed", "ForcedStop", "PodsStopSoon",
		"StaleConsumerPruned", "Reclaimed", "Queued", "IdleReleaseScheduled", "IdleReleaseCancelled", "IdleReleased",
		"BillingSplitsExhausted", "BillingRecordOrphaned", "BillingHoldNotRecorded", "OldWholeCardKey", "DevicePluginGPUs",
		"NoDevicesPublished", "NoDevicePublished", "ClaimOrphaned", "CardUnhealthy", "CardRecovered", "WithinMaximum",
		"MaximumLowered", "PoolOpen", "TeamMember", "WithinQuota", "TeamDisabled", "NoTeamLabel", "TeamChanged",
		"SwitchedOff", "NotGranted", "NoLevel", "BelowLevel", "OverQuota", "OverNamespaceCap", "OverCreationLimit",
		"OverStock", "PoolNotOpen", "NamespaceResourceQuota", "QuotaHeldByUnpublished", "MIGModeMismatch",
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
	s.kube.events = append(s.kube.events,
		assignmentEvent("team-a", "x", "StaleConsumerPruned", "pruned", now.Add(-time.Minute)),
		assignmentEvent("team-a", "x", "SomethingNew", "new", now.Add(-2*time.Minute)))
	body := s.do("GET", "/admin", "root").Body.String()
	containsAll(t, "the history", body,
		"Pods that no longer exist were removed from the claim&#39;s users",
		`<details><summary>Raw name</summary><code>StaleConsumerPruned</code></details>`,
		"<td>SomethingNew</td>")
}
