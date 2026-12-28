package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// TestWholeCardClaimAccepted: the API server and the policies take the claim of
// whole cards from the controller, with the type attribute in the driver's
// domain or in its own, and with the longest exclusion beside it: the text is
// compiled and its cost estimated there.
func TestWholeCardClaimAccepted(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	on := policyNamespace(t, true, nil)
	var cards []cardValue
	for len(ExclusionSelector(testDriverB, testCardAttribute, cards)) < maxSelectorBytes-200 {
		cards = append(cards, cardValue{Value: strings.Repeat("c", 60) + string(rune('A'+len(cards)/26%26)) + string(rune('A'+len(cards)%26))})
	}
	for _, typeAttribute := range []string{"type", "example.org/kind"} {
		for name, exclusion := range map[string]string{"alone": "", "with cards ruled out": ExclusionSelector(testDriverB, testCardAttribute, cards)} {
			ga := fakeAssignment(t, on)
			claim := buildWholeCardClaim(ga, testPoolB, testDriverB, typeAttribute, resource.MustParse("80Gi"))
			claim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression += exclusion
			if err := controllerutil.SetControllerReference(ga, claim, testScheme); err != nil {
				t.Fatal(err)
			}
			wantAllowed(t, typeAttribute+", "+name, controller.Create(ctx, claim, client.DryRunAll))
		}
	}
}
