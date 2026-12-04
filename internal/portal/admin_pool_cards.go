package portal

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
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

// invisibleRune is a control or formatting character: the C0 and C1 controls,
// zero width and direction marks, and the line and paragraph separators, which
// a display name refuses too. One rule with the controller's check of a
// reclaim reason.
var invisibleRune = controller.InvisibleRune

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
	// Reason is set, and the box disabled, when the form cannot send the
	// value (a card with such a value cannot be reserved from the page).
	Reason string
}

// cardValueOK tells whether the form may send v: the CRD's limits, and no
// invisible formatting character (as for a display name).
func cardValueOK(v string) bool {
	return utf8.ValidString(v) && utf8.RuneCountInString(v) <= maxCardValueChars && cardValuePattern.MatchString(v) &&
		!strings.ContainsFunc(v, invisibleRune)
}

// reserveBoxes are the boxes of a pool: its cards that carry the card
// attribute, then the listed values that name none of them. On static MIG
// (staticMIG) the box of a MIG card is disabled: such a card is never taken
// whole, so the marking does not apply to it (decision 26, O6); a value
// already listed stays enabled, so that it can be unticked.
func reserveBoxes(cards []CardView, listed []string, staticMIG bool) []reserveBox {
	var out []reserveBox
	seen := map[string]bool{}
	for _, c := range cards {
		if c.Attribute == "" || seen[c.Attribute] {
			continue
		}
		seen[c.Attribute] = true
		b := reserveBox{Number: c.Number, Value: c.Attribute, Checked: slices.Contains(listed, c.Attribute)}
		if !b.Checked && !cardValueOK(c.Attribute) {
			b.Reason = "cannot be reserved from the page (value has a comma or is too long)"
			if utf8.RuneCountInString(c.Attribute) <= maxCardValueChars && !strings.Contains(c.Attribute, ",") {
				b.Reason = "cannot be reserved from the page (value holds a control or invisible formatting character)"
			}
		}
		if !b.Checked && staticMIG && c.card != nil && !c.card.Whole() {
			b.Reason = "a MIG card is never taken whole: the marking does not apply in Static MIG"
		}
		out = append(out, b)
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
		if !cardValueOK(v) {
			return nil, fmt.Errorf("a card is named by the value of its card attribute: 1 to %d characters, no comma, control or invisible formatting character", maxCardValueChars)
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

// cardsChange says which values a save added and removed, for the trail:
// "+A +B −C", cut to 120 characters with an ellipsis.
func cardsChange(old, next []string) string {
	var parts []string
	for _, v := range slices.Sorted(slices.Values(next)) {
		if !slices.Contains(old, v) {
			parts = append(parts, "+"+v)
		}
	}
	for _, v := range slices.Sorted(slices.Values(old)) {
		if !slices.Contains(next, v) {
			parts = append(parts, "−"+v)
		}
	}
	s := strings.Join(parts, " ")
	if r := []rune(s); len(r) > maxCardsChangeChars {
		s = string(r[:maxCardsChangeChars-1]) + "…"
	}
	return s
}

// maxCardsChangeChars bounds the values a trail entry names.
const maxCardsChangeChars = 120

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
