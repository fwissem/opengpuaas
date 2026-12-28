package controller

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/internal/pools"
)

// The claims of a managed pool name the driver and the model of its cards
// (docs/architecture.md section 5, "The cards a claim names"). The scheduler
// gives a card that the DeviceClass and the claim both select, so a class that
// was changed can only mean no card, never another one. Both come from the
// operator, in --managed-pools, and are fixed for the life of the pool.

// PoolCards are the cards of a managed pool: the DRA driver that publishes
// them, and their product name.
type PoolCards struct {
	Driver, Model string
}

// The most the DRA API takes for the name of a driver, and a GPUPoolClass for
// its model.
const (
	maxDriverLength = 63
	maxModelLength  = 64
)

// ParseManagedPools reads --managed-pools: <name>=<driver>/<model>, with a comma
// between two pools. A name alone is a managed pool whose cards the operator has
// not written: it stays managed, and no claim is made in it. Anything else is an
// error, never a pool that would pass for one made by hand.
func ParseManagedPools(s string) (names []string, cards map[string]PoolCards, err error) {
	for _, entry := range SplitList(s) {
		name, text, named := strings.Cut(entry, "=")
		if slices.Contains(names, name) {
			return nil, nil, fmt.Errorf("managed pool %q is listed twice", name)
		}
		names = append(names, name)
		if !named {
			continue
		}
		driver, model, _ := strings.Cut(text, "/")
		if name == "" || len(validation.IsDNS1123Subdomain(driver)) > 0 || len(driver) > maxDriverLength ||
			model == "" || len(model) > maxModelLength || strings.Contains(model, "/") || strconv.Quote(model) != `"`+model+`"` {
			return nil, nil, fmt.Errorf("managed pool %q is not <name>=<driver>/<model>", entry)
		}
		if cards == nil {
			cards = map[string]PoolCards{}
		}
		cards[name] = PoolCards{Driver: driver, Model: model}
	}
	return names, cards, nil
}

// namedCards are the cards a claim names: text is the CEL text that selects
// them (pools.ProductSelector), driver the one in it.
type namedCards struct {
	driver, text string
}

// namedCards are the cards the claims of each managed pool name, by its name.
func (c *Config) namedCards() map[string]namedCards {
	out := make(map[string]namedCards, len(c.PoolCards))
	for pool, cards := range c.PoolCards {
		out[pool] = namedCards{driver: cards.Driver, text: pools.ProductSelector(cards.Driver, c.ProductAttribute, cards.Model)}
	}
	return out
}

// nameCards puts the cards before every selector of a claim about to be
// created. It is the last change of the claim, so that no form of it can be
// without them; "" changes nothing (a pool made by hand).
func nameCards(claim *resourcev1.ResourceClaim, cards string) {
	if cards == "" {
		return
	}
	for _, sel := range requestSelectors(claim) {
		sel.Expression = cards + cardsEnd + sel.Expression
	}
}

const cardsEnd = " && "

// cardsNamed reads the cards out of a claim, and returns a copy of the claim
// without them, which is the claim of a pool made by hand. ok is false unless
// every selector begins with the same cards, written as ProductSelector writes
// them. The names are read from the claim, not from the settings: these may have
// changed since it was made.
func cardsNamed(claim *resourcev1.ResourceClaim) (cards namedCards, rest *resourcev1.ResourceClaim, ok bool) {
	rest = claim.DeepCopy()
	selectors := requestSelectors(rest)
	if len(selectors) == 0 {
		return namedCards{}, nil, false
	}
	first := selectors[0].Expression
	driver, after, ok := cutQuoted(strings.TrimPrefix(first, "device.driver == "))
	if !ok {
		return namedCards{}, nil, false
	}
	attribute, ok := guardedAttribute(strings.TrimPrefix(after, cardsEnd), driver)
	if !ok {
		return namedCards{}, nil, false
	}
	model, _, ok := cutQuoted(strings.TrimPrefix(first, strings.TrimSuffix(pools.ProductSelector(driver, attribute, ""), `""`)))
	if !ok {
		return namedCards{}, nil, false
	}
	cards = namedCards{driver: driver, text: pools.ProductSelector(driver, attribute, model)}
	for _, sel := range selectors {
		if sel.Expression, ok = strings.CutPrefix(sel.Expression, cards.text+cardsEnd); !ok {
			return namedCards{}, nil, false
		}
	}
	return cards, rest, true
}

// requestSelectors are the CEL selectors of the claim, in all its requests and
// alternatives.
func requestSelectors(claim *resourcev1.ResourceClaim) []*resourcev1.CELDeviceSelector {
	var out []*resourcev1.CELDeviceSelector
	add := func(selectors []resourcev1.DeviceSelector) {
		for i := range selectors {
			if selectors[i].CEL != nil {
				out = append(out, selectors[i].CEL)
			}
		}
	}
	for i := range claim.Spec.Devices.Requests {
		req := &claim.Spec.Devices.Requests[i]
		if req.Exactly != nil {
			add(req.Exactly.Selectors)
		}
		for j := range req.FirstAvailable {
			add(req.FirstAvailable[j].Selectors)
		}
	}
	return out
}

// cardsOf are the cards the claims of the pool name; ok is false for a pool that
// is not managed, and for one whose cards are not known.
func (s *poolSlots) cardsOf(pool string) (cards namedCards, ok bool) {
	if s == nil {
		return namedCards{}, false
	}
	cards, ok = s.cards[pool]
	return cards, ok
}

// driverOf is the driver of the pool with this DeviceClass: for a managed pool
// the one its claims name, whatever the class says by now.
func (r *GPUReservationReconciler) driverOf(class *resourcev1.DeviceClass) string {
	if cards, ok := r.slots.cardsOf(class.Name); ok {
		return cards.driver
	}
	return DriverName(class)
}
