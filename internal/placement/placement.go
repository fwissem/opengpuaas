// Package placement chooses the card a request should go to, so that cards
// are filled before whole cards are broken into (docs/architecture.md,
// section 5, "Packing"). It is pure logic over a pool inventory: the choice
// becomes the preferred alternative of the claim, the scheduler still makes
// the allocation and may fall back to any card.
package placement

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// MemoryCounter is the counter shown in a reason, when the card has it.
const MemoryCounter = "memory"

// Choice is the preferred card of a request.
type Choice struct {
	// Card is the chosen card.
	Card inventory.Card
	// Reason says why, in a few words, for the placement log.
	Reason string
	// Candidates is the number of cards that could take the request,
	// the chosen one included.
	Candidates int
}

// Choose returns the preferred card for one device of the size: among the
// cards with at least one free device of that size (free as the inventory
// defines it), the one with the least remaining capacity. For a card with
// counters that is the mean, over its counters, of what remains relative to
// what the counter set offers (RemainingRatio); cards without counters are
// compared by their number of free devices of any size. A card with counters
// comes before one without (a pool normally has one kind only). Ties are
// broken by card ID, so the choice is deterministic. ok is false when no card
// fits.
//
// A card reserved for whole-card use (inventory.Card.FullCardOnly) has free
// devices of its full size only, so it is a candidate for that size alone;
// for that size it comes before every card that is not reserved, which keeps
// the other cards' room for smaller requests.
func Choose(pool *inventory.Pool, size resource.Quantity) (Choice, bool) {
	var fit []inventory.Card
	for _, c := range pool.Cards {
		if c.FreeFor(size) > 0 {
			fit = append(fit, c)
		}
	}
	if len(fit) == 0 {
		return Choice{}, false
	}
	slices.SortStableFunc(fit, func(a, b inventory.Card) int {
		ar, br := reservedFor(a, size), reservedFor(b, size)
		switch {
		case ar && !br:
			return -1
		case !ar && br:
			return 1
		}
		return compareCards(a, b)
	})
	best := fit[0]
	why := reason(best, len(fit)-1)
	if reservedFor(best, size) {
		why = "reserved for whole-card use; " + why
	}
	return Choice{Card: best, Reason: why, Candidates: len(fit)}, true
}

// reservedFor reports whether the card is reserved for whole-card use and
// size is its full size.
func reservedFor(c inventory.Card, size resource.Quantity) bool {
	return c.FullCardOnly && c.IsFullSize(size)
}

// Excluded returns the cards a request of the size must never land on: the
// cards reserved for whole-card use that have devices of the size although
// it is not their full size, and the unhealthy cards that have devices of the
// size (the driver may taint one slice and leave its siblings untainted),
// the cards withdrawn for maintenance (inventory.Card.Withdrawn), and the
// cards of nodes outside OpenGPUaaS (inventory.Pool.Unmanaged), sorted by
// card attribute. Only cards whose devices all carry the card attribute
// are listed, since a claim can name a card by that attribute only; the
// inventory reserves or withdraws no other card, the scheduler keeps
// claims off the tainted devices of the others, and the admission policy
// unmanaged-node-claims refuses an allocation on a node outside OpenGPUaaS.
func Excluded(pool *inventory.Pool, size resource.Quantity) []inventory.Card {
	var out []inventory.Card
	for _, c := range pool.Cards {
		reserved := c.FullCardOnly && !c.IsFullSize(size)
		if (reserved || c.Health != inventory.HealthOK || c.Withdrawn) && c.Attribute != "" && c.Offers(size) {
			out = append(out, c)
		}
	}
	for _, c := range pool.Unmanaged {
		if c.Attribute != "" && c.Offers(size) {
			out = append(out, c)
		}
	}
	slices.SortStableFunc(out, func(a, b inventory.Card) int {
		return cmp.Or(cmp.Compare(a.Attribute, b.Attribute), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// compareCards orders cards from the fullest to the emptiest.
func compareCards(a, b inventory.Card) int {
	ac, bc := len(a.Capacity) > 0, len(b.Capacity) > 0
	switch {
	case ac && !bc:
		return -1
	case !ac && bc:
		return 1
	case ac:
		if c := cmp.Compare(RemainingRatio(a), RemainingRatio(b)); c != 0 {
			return c
		}
	default:
		if c := cmp.Compare(a.FreeDevices(), b.FreeDevices()); c != 0 {
			return c
		}
	}
	return cmp.Compare(a.ID, b.ID)
}

// RemainingRatio is what remains of a card, between 0 (full) and 1 (unused).
// For a card with counters it is the mean, over the counters the set offers,
// of remaining divided by offered; a counter offered as zero is left out.
// For a card without counters it is its free devices over its devices.
func RemainingRatio(c inventory.Card) float64 {
	if len(c.Capacity) == 0 {
		total := c.TotalDevices()
		if total == 0 {
			return 0
		}
		return float64(c.FreeDevices()) / float64(total)
	}
	// In sorted counter order: a float sum depends on the order of its terms,
	// and two cards that tie must compare equal on every run.
	var sum float64
	n := 0
	for _, name := range slices.Sorted(maps.Keys(c.Capacity)) {
		total := c.Capacity[name]
		t := total.AsApproximateFloat64()
		if t <= 0 {
			continue
		}
		rem := c.Remaining[name]
		sum += max(0, rem.AsApproximateFloat64()) / t
		n++
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// reason describes the choice of card c, with others the number of other
// cards that fit.
func reason(c inventory.Card, others int) string {
	var why string
	switch total, ok := c.Capacity[MemoryCounter]; {
	case ok:
		rem := c.Remaining[MemoryCounter]
		why = fmt.Sprintf("least remaining %s of %s", rem.String(), total.String())
	case len(c.Capacity) > 0:
		why = fmt.Sprintf("least remaining %.0f%%", 100*RemainingRatio(c))
	default:
		why = fmt.Sprintf("fewest free devices, %d of %d", c.FreeDevices(), c.TotalDevices())
	}
	switch others {
	case 0:
		return fmt.Sprintf("card %s: %s; no other card fits", c.ID, why)
	case 1:
		return fmt.Sprintf("card %s: %s; 1 other card fits", c.ID, why)
	}
	return fmt.Sprintf("card %s: %s; %d other cards fit", c.ID, why, others)
}

// Position is the preferred device of a request inside the chosen card.
type Position struct {
	// Device is the chosen device's name.
	Device string
	// Value is the device's position attribute, Int whether it is an
	// integer (inventory.Device).
	Value string
	Int   bool
	// Remaining are the card's larger sizes, largest first, each with the
	// free devices that remain allocatable once Device is taken
	// (inventory.Card.LargerAfter).
	Remaining []inventory.Size
	// Candidates is the number of free devices of the size on the card that
	// carry the position attribute, the chosen one included.
	Candidates int
	// Reason says why, in a few words, for the placement log.
	Reason string
}

// ChoosePosition returns the preferred device for one device of the size on
// the card (docs/architecture.md, section 5, "Packing": position inside a
// card prefers the placement that leaves the most large shapes available).
// The candidates are the card's free devices of the size that carry the
// position attribute; a device without it cannot be named and is left to
// the card's alternative. Among them it takes the one that leaves the most
// free devices of the larger sizes, compared largest size first, then the
// lowest position (integers by value, strings by text, integers first), then
// the device name. ok is false when there is no candidate.
//
// On a driver whose partitions do not overlap (the simulated driver) every
// candidate leaves the same, so the lowest position is taken.
func ChoosePosition(card inventory.Card, size resource.Quantity) (Position, bool) {
	var best Position
	n := 0
	for _, d := range card.Members {
		if !d.Free || !d.HasPosition || d.Memory.Cmp(size) != 0 {
			continue
		}
		rem, ok := card.LargerAfter(d.Name)
		if !ok {
			continue
		}
		cand := Position{Device: d.Name, Value: d.Position, Int: d.PositionInt, Remaining: rem}
		if n == 0 || comparePositions(cand, best) < 0 {
			best = cand
		}
		n++
	}
	if n == 0 {
		return Position{}, false
	}
	best.Candidates = n
	best.Reason = positionReason(best)
	return best, true
}

// comparePositions orders candidates from the best to the worst.
func comparePositions(a, b Position) int {
	for i := range min(len(a.Remaining), len(b.Remaining)) {
		// More remaining is better, so b before a.
		if c := cmp.Compare(b.Remaining[i].Free, a.Remaining[i].Free); c != 0 {
			return c
		}
	}
	return cmp.Or(ComparePositionValues(a.Value, a.Int, b.Value, b.Int), cmp.Compare(a.Device, b.Device))
}

// ComparePositionValues orders position attribute values: integers by
// value, before strings, which are ordered by text.
func ComparePositionValues(a string, aInt bool, b string, bInt bool) int {
	switch {
	case aInt && bInt:
		ai, aerr := strconv.ParseInt(a, 10, 64)
		bi, berr := strconv.ParseInt(b, 10, 64)
		if aerr == nil && berr == nil {
			return cmp.Compare(ai, bi)
		}
		return cmp.Compare(a, b)
	case aInt:
		return -1
	case bInt:
		return 1
	}
	return cmp.Compare(a, b)
}

// positionReason describes the choice of a position.
func positionReason(p Position) string {
	var left []string
	for _, s := range p.Remaining {
		left = append(left, fmt.Sprintf("%d of %d %s", s.Free, s.Total, s.Memory.String()))
	}
	leaves := "no larger size on the card"
	if len(left) > 0 {
		leaves = "leaves " + strings.Join(left, ", ") + " free"
	}
	others := "no other candidate"
	switch p.Candidates {
	case 1:
	case 2:
		others = "1 other candidate"
	default:
		others = fmt.Sprintf("%d other candidates", p.Candidates-1)
	}
	return fmt.Sprintf("position %s (device %s): %s; %s", p.Value, p.Device, leaves, others)
}
