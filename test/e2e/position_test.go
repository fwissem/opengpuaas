//go:build e2e && dynamic

// Dynamic MIG only (decision 26): on static MIG the position preference does
// not apply.

package e2e

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// TestPositionOrder reserves four 20Gi slices of the empty first pool one
// after another. With --position-attribute=partition and the position
// preference turned on by the development overlay, each claim prefers the card
// the previous ones are on and, on it, the lowest free partition: the
// simulated driver's partitions do not overlap, so every candidate leaves
// the same larger shapes and the lowest position wins. The four land on one
// card at partitions 0, 1, 2 and 3, each through "gpu/position".
func TestPositionOrder(t *testing.T) {
	requireAssignmentAPI(t)
	waitFirstPoolFree(t)
	ns := newTestNamespace(t, "position")
	joinTeam(t, ns)

	card := ""
	for i := range partitionsPerCard {
		ga := reserveOne(t, ns, fmt.Sprintf("e2e-pos-%d", i))
		claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
		request, preferred := allocationRequest(t, ga)
		t.Logf("%s: device %s on card %s through %s (preferred card %s, position %s)", ga.Name, ga.Status.Device, ga.Status.Card,
			request, preferred, claim.Annotations[preferredPositionAnnotation])
		if i == 0 {
			card = ga.Status.Card
		}
		if ga.Status.Card != card {
			t.Errorf("%s: status.card = %q, want %q, the card of the first slice", ga.Name, ga.Status.Card, card)
		}
		if want := "-partition-" + strconv.Itoa(i); !strings.HasSuffix(ga.Status.Device, want) {
			t.Errorf("%s: status.device = %q, want a name ending in %s", ga.Name, ga.Status.Device, want)
		}
		if request != requestPosition {
			t.Errorf("%s: allocated through %q, want %q", ga.Name, request, requestPosition)
		}
		if got := claim.Annotations[preferredPositionAnnotation]; got != strconv.Itoa(i) {
			t.Errorf("%s: annotation %s = %q, want %d", ga.Name, preferredPositionAnnotation, got, i)
		}
	}
	if fallbacks := eventsWithReason(t, ns, "PositionFallback"); len(fallbacks) > 0 {
		t.Errorf("PositionFallback events: %v, want none", fallbacks)
	}
}
