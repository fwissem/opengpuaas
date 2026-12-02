package portal

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"unicode/utf8"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The "Cards reserved for whole-card use" checkboxes of the Pools page: they
// write GPUPool.spec.wholeCardOnlyCards, and the limits below are those of
// its CRD markers.

// Form fields of the checkboxes: one wholeCardOnly value per ticked card, and
// a marker that says the boxes were on the page, so that a form drawn without
// them (a whole-card pool) keeps the list.
const (
	formWholeCardOnly      = "wholeCardOnly"
	formWholeCardOnlyShown = "wholeCardOnlyShown"
	maxReservedCards       = 64
	maxCardValueChars      = 64
)

// cardValuePattern is the CRD's pattern of one value.
var cardValuePattern = regexp.MustCompile(`^[^\x00-\x1f\x7f,]+$`)

// errCardsSliced is the refusal of cards reserved in a whole-card pool.
var errCardsSliced = errors.New("cards are reserved for whole-card use in a Sliced pool only: untick them, or keep the pool Sliced")

// reserveBox is one checkbox: a card of the pool by the value of its card
// attribute. A listed value that names no card of the pool is Missing: it is
// shown ticked so that it can be unticked.
type reserveBox struct {
	// Number is the card's number in its pool; 0 for a Missing value.
	Number           int
	Value            string
	Checked, Missing bool
}

// reserveBoxes are the boxes of a pool: its cards that carry the card
// attribute, then the listed values that name none of them.
func reserveBoxes(cards []CardView, listed []string) []reserveBox {
	var out []reserveBox
	seen := map[string]bool{}
	for _, c := range cards {
		if c.Attribute == "" || seen[c.Attribute] {
			continue
		}
		seen[c.Attribute] = true
		out = append(out, reserveBox{Number: c.Number, Value: c.Attribute, Checked: slices.Contains(listed, c.Attribute)})
	}
	for _, v := range slices.Sorted(slices.Values(listed)) {
		if !seen[v] {
			out = append(out, reserveBox{Value: v, Checked: true, Missing: true})
		}
	}
	return out
}

// parseReservedCards reads the ticked values as the CRD does: sorted, once
// each, at most 64 of at most 64 characters, no comma or control character.
func parseReservedCards(values []string) ([]string, error) {
	var out []string
	for _, v := range values {
		if !utf8.ValidString(v) || utf8.RuneCountInString(v) > maxCardValueChars || !cardValuePattern.MatchString(v) {
			return nil, fmt.Errorf("a card is named by the value of its card attribute: 1 to %d characters, no comma or control character", maxCardValueChars)
		}
		out = append(out, v)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxReservedCards {
		return nil, fmt.Errorf("at most %d cards can be reserved for whole-card use", maxReservedCards)
	}
	return out, nil
}

// applyReservedCards sets the cards of next from the ticked boxes, when the
// form has them. A list that holds the ticked values already is left as it
// is, whatever its order. next is a copy of the pool as it is.
func applyReservedCards(next *v1alpha1.GPUPool, form url.Values) error {
	if form.Get(formWholeCardOnlyShown) != "" {
		cards, err := parseReservedCards(form[formWholeCardOnly])
		if err != nil {
			return err
		}
		have := slices.Clone(next.Spec.WholeCardOnlyCards)
		slices.Sort(have)
		if !slices.Equal(slices.Compact(have), cards) {
			next.Spec.WholeCardOnlyCards = cards
		}
	}
	if next.Spec.IsWholeCard() && len(next.Spec.WholeCardOnlyCards) > 0 {
		return errCardsSliced
	}
	return nil
}
