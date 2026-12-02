package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/placement"
)

// Cards reserved for whole-card use (docs/architecture.md, section 5,
// "Packing"). An administrator lists them per pool in the GPUPool's
// spec.wholeCardOnlyCards (the Pools page), as the values of the card
// attribute (--card-attribute) of the cards. Such a card takes only requests
// of its full size; smaller requests never land on it. The controller only
// reads the list, from its cache. gpupool-write-protection keeps the
// controller from creating a GPUPool that holds one.
// A card node label cannot be used: the driver puts several cards on one
// node and publishes no per-card label.

// fullCardOnlyFrom returns the reserved cards of each pool in pools from the
// GPUPools; a GPUPool of a pool that is not in pools is ignored.
func fullCardOnlyFrom(gps []v1alpha1.GPUPool, pools []string) map[string][]string {
	out := map[string][]string{}
	for _, gp := range gps {
		if len(gp.Spec.WholeCardOnlyCards) > 0 && slices.Contains(pools, gp.Name) {
			out[gp.Name] = gp.Spec.WholeCardOnlyCards
		}
	}
	return out
}

// cardSet is the set inventory.Options.FullCardOnly takes; nil when empty.
func cardSet(ids []string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// unknownCards returns the ids that name no card of the pool.
func unknownCards(pool *inventory.Pool, ids []string) []string {
	known := map[string]bool{}
	for _, c := range pool.Cards {
		if c.Attribute != "" {
			known[c.Attribute] = true
		}
	}
	var out []string
	for _, id := range ids {
		if !known[id] {
			out = append(out, id)
		}
	}
	return out
}

// reservedCards counts the pool's cards reserved for whole-card use.
func reservedCards(pool *inventory.Pool) int {
	n := 0
	for _, c := range pool.Cards {
		if c.FullCardOnly {
			n++
		}
	}
	return n
}

// exclusionFor returns the cards a claim of the size must rule out
// (placement.Excluded), or nil when there are none.
func exclusionFor(pool *inventory.Pool, size resource.Quantity, attribute string) *cardExclusion {
	cards := placement.Excluded(pool, size)
	if len(cards) == 0 {
		return nil
	}
	excl := &cardExclusion{Attribute: attribute}
	for _, c := range cards {
		excl.Cards = append(excl.Cards, cardValue{Value: c.Attribute, Int: c.AttributeInt})
	}
	return excl
}

// maxSelectorBytes bounds the selector of a claim's exact request or "any"
// alternative. The API server refuses a CEL expression longer than 10 KiB;
// the margin keeps the claim well inside it.
const maxSelectorBytes = 8 << 10

// exclusionTooLarge reports whether ruling out the reserved cards for the
// size would make the selector longer than maxSelectorBytes, and how many
// cards it would rule out.
func exclusionTooLarge(pool *inventory.Pool, size resource.Quantity, driver, attribute string) (int, bool) {
	excl := exclusionFor(pool, size, attribute)
	if excl == nil {
		return 0, false
	}
	sel := CELSelector(driver, size) + ExclusionSelector(driver, attribute, excl.Cards)
	return len(excl.Cards), len(sel) > maxSelectorBytes
}

// exclusionValues are the excluded cards' values, for a log line.
func exclusionValues(excl *cardExclusion) []string {
	if excl == nil {
		return nil
	}
	out := make([]string, len(excl.Cards))
	for i, c := range excl.Cards {
		out[i] = c.Value
	}
	return out
}

// fullCardOnly reads the cards of the pool reserved for whole-card use from
// its GPUPool, in the cache: the GPUPool watch requeues the pool's
// assignments when the list changes. While the GPUPool does not exist, or
// the API server does not serve the kind, no card is reserved.
func (r *GPUReservationReconciler) fullCardOnly(ctx context.Context, pool string) (map[string]bool, error) {
	var gp v1alpha1.GPUPool
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &gp); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the cards reserved for whole-card use from GPUPool %s: %w", pool, err)
	}
	return cardSet(gp.Spec.WholeCardOnlyCards), nil
}

// unsafeUnderMarking returns why a claim of the size, made by the controller
// under an earlier marking, could now land on a card reserved for
// whole-card use, or "" when it cannot. excl are the cards the current
// marking excludes for the size (exclusionFor). The claim has passed
// claimMismatch. A claim that excludes more than the current marking (a
// reservation was removed) is narrower than needed and safe. The "position"
// alternative of a claim of three alternatives names the preferred card, so
// it is unsafe exactly when "preferred" is.
func unsafeUnderMarking(claim *resourcev1.ResourceClaim, excl *cardExclusion, size, driver, attribute string) string {
	if excl == nil || len(claim.Spec.Devices.Requests) != 1 {
		return ""
	}
	req := claim.Spec.Devices.Requests[0]
	var selectors []resourcev1.DeviceSelector
	switch {
	case req.Exactly != nil:
		selectors = req.Exactly.Selectors
	case len(req.FirstAvailable) == 2 || len(req.FirstAvailable) == 3:
		selectors = req.FirstAvailable[len(req.FirstAvailable)-1].Selectors
		preferred := claim.Annotations[AnnotationPreferredCard]
		for _, c := range excl.Cards {
			if c.Value == preferred {
				return fmt.Sprintf("it prefers card %s, now reserved for whole-card use", preferred)
			}
		}
	}
	var have []cardValue
	if len(selectors) == 1 && selectors[0].CEL != nil {
		have, _ = parseExclusion(selectors[0].CEL.Expression, size, driver, attribute)
	}
	var missing []string
	for _, c := range excl.Cards {
		if !slices.Contains(have, c) {
			missing = append(missing, c.Value)
		}
	}
	if len(missing) > 0 {
		return fmt.Sprintf("it does not rule out %s, now reserved for whole-card use", strings.Join(missing, ", "))
	}
	return ""
}
