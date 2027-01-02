//go:build !dynamic

package e2e

import (
	"fmt"
	"slices"
	"strings"
)

// allSlices is the size of every slice of the pool, card by card.
func (p testPool) allSlices() []string {
	return slices.Repeat(strings.Split(p.layout, ","), p.cards)
}

// journeyLeftOut is why a browser journey cannot be shown honestly on this
// card, "" when it runs. On the simulated driver every journey runs.
func (c cardSettings) journeyLeftOut(id string) string {
	if !c.real {
		return ""
	}
	return c.journeysLeftOut()[id]
}

func (c cardSettings) journeysLeftOut() map[string]string {
	out := map[string]string{
		"U-offline-pool": "one real card is one pool: taking it offline needs a real card loss, and a second pool to choose instead",
		"B-no-access":    "one real card is one pool: the journey needs a second pool, closed to the team",
		"A-observe":      "it shows a card error, and a real card's error cannot be planted",
	}
	if c.first.slice == c.first.cardMemory {
		for _, id := range []string{"U-reserve-slice", "U-full-pool", "U-lifetime-request", "U-show-sizes", "B-other-team-namespace", "B-double-click", "B-csrf", "B-over-quota"} {
			out[id] = "it chooses a slice, and the card is not cut: it runs on the cut card"
		}
	} else {
		out["U-reserve-whole-card"] = "the card is cut: it runs on the card that is not cut"
		if c.first.slices < 2 {
			out["U-lifetime-request"] = fmt.Sprintf("it holds two slices of %s, and the card is cut with one", c.first.slice)
		}
	}
	if err := c.first.measured(); err != nil {
		for _, id := range []string{"U-idle-warning", "U-usage-range"} {
			out[id] = err.Error()
		}
	}
	return out
}
