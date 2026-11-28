package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/dra-gpu-portal/internal/inventory"
	"github.com/fwissem/dra-gpu-portal/internal/placement"
)

// Cards reserved for whole-card use (docs/architecture.md, section 5,
// "Packing"). An administrator lists them per pool in the guarded parameter
// ConfigMap (--policy-params), under "fullCardOnly.<pool>", as the
// comma-separated values of the card attribute (--card-attribute) of the
// cards. Such a card takes only requests of its full size; smaller requests
// never land on it. The controller only reads these keys:
// policy-params-protection lets its ServiceAccount change nothing but the
// sizes.* keys, and only whoever may change the policies may change these.
// A card node label cannot be used: the driver puts several cards on one
// node and publishes no per-card label.

// FullCardOnlyKeyPrefix starts the ConfigMap keys that list a pool's cards
// reserved for whole-card use.
const FullCardOnlyKeyPrefix = "fullCardOnly."

// fullCardOnlyKey is the ConfigMap key of a pool's reserved cards.
func fullCardOnlyKey(pool string) string { return FullCardOnlyKeyPrefix + pool }

// parseCardList splits a comma-separated list of card identities, trimming
// blanks and dropping empty entries and duplicates. The result is sorted.
func parseCardList(v string) []string {
	var out []string
	for id := range strings.SplitSeq(v, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// fullCardOnlyFrom returns the reserved cards of each pool from the
// ConfigMap's data. Keys for a pool that is not in pools are ignored.
func fullCardOnlyFrom(data map[string]string, pools []string) map[string][]string {
	out := map[string][]string{}
	for _, p := range pools {
		if ids := parseCardList(data[fullCardOnlyKey(p)]); len(ids) > 0 {
			out[p] = ids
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
// the parameter ConfigMap, uncached as the sizes publisher reads it: the
// controller may get only that one ConfigMap, so none is cached. Without
// --policy-params, or while the ConfigMap does not exist, no card is
// reserved.
func (r *GPUAssignmentReconciler) fullCardOnly(ctx context.Context, pool string) (map[string]bool, error) {
	if r.cfg.PolicyParams.Name == "" {
		return nil, nil
	}
	var cm corev1.ConfigMap
	if err := r.apiReader.Get(ctx, r.cfg.PolicyParams, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the cards reserved for whole-card use from %s: %w", r.cfg.PolicyParams, err)
	}
	return cardSet(parseCardList(cm.Data[fullCardOnlyKey(pool)])), nil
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
