package controller

import (
	"fmt"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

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

// ignoredCards returns the ids that name a card of the pool the inventory
// did not reserve: a MIG card of a static pool, which cannot be taken whole
// (O6).
func ignoredCards(pool *inventory.Pool, ids []string) []string {
	var out []string
	for _, id := range ids {
		if slices.ContainsFunc(pool.Cards, func(c inventory.Card) bool { return c.Attribute == id && !c.FullCardOnly }) {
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
// cards it would rule out. The clause of a whole card (claimText) is not
// counted: with the longest names it still fits in the margin
// (TestExclusionLeavesRoomForTheType).
func exclusionTooLarge(pool *inventory.Pool, size resource.Quantity, driver, attribute string) (int, bool) {
	excl := exclusionFor(pool, size, attribute)
	if excl == nil {
		return 0, false
	}
	sel := claimText(driver, "", size, false) + ExclusionSelector(driver, attribute, excl.Cards)
	return len(excl.Cards), len(sel) > maxSelectorBytes
}

// excludedCounts counts the cards a claim of the size rules out
// (placement.Excluded): those reserved for whole-card use and the unhealthy
// ones (a card that is both counts as unhealthy). Healthy cards withdrawn
// for maintenance are maintenanceExcluded's, cards of nodes outside
// OpenGPUaaS outsideExcluded's.
func excludedCounts(pool *inventory.Pool, size resource.Quantity) (reserved, unhealthy int) {
	for _, c := range placement.Excluded(pool, size) {
		switch {
		case c.Unmanaged:
		case c.Health != inventory.HealthOK:
			unhealthy++
		case !c.Withdrawn:
			reserved++
		}
	}
	return reserved, unhealthy
}

// maintenanceExcluded counts the healthy cards a claim of the size rules out
// because they are withdrawn for maintenance.
func maintenanceExcluded(pool *inventory.Pool, size resource.Quantity) int {
	n := 0
	for _, c := range placement.Excluded(pool, size) {
		if c.Health == inventory.HealthOK && c.Withdrawn && !c.Unmanaged {
			n++
		}
	}
	return n
}

// outsideExcluded counts the cards a claim of the size rules out because
// their node is outside OpenGPUaaS (decision 88), whatever their health.
func outsideExcluded(pool *inventory.Pool, size resource.Quantity) int {
	n := 0
	for _, c := range placement.Excluded(pool, size) {
		if c.Unmanaged {
			n++
		}
	}
	return n
}

// unnamedOutside counts the cards of nodes outside OpenGPUaaS that offer the
// size but lack the card attribute: a claim cannot rule them out
// (placement.Excluded names cards by that attribute only), so only the
// admission policy unmanaged-node-claims, which fails open, would keep a
// claim off them (security review L1).
func unnamedOutside(pool *inventory.Pool, size resource.Quantity) int {
	n := 0
	for _, c := range pool.Unmanaged {
		if c.Attribute == "" && c.Offers(size) {
			n++
		}
	}
	return n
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

// maxNamedCards bounds the cards the reason of a claim made again names: the
// reason goes into an event, which the API server cuts at 1024 bytes.
const maxNamedCards = 5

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
				return fmt.Sprintf("it prefers card %s, now reserved for whole-card use, unhealthy, in maintenance or outside OpenGPUaaS", preferred)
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
		return fmt.Sprintf("it does not rule out %s, now reserved for whole-card use, unhealthy, in maintenance or outside OpenGPUaaS", truncatedList(missing, maxNamedCards))
	}
	return ""
}
