package controller

import (
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// claimText is the CEL text of a claim for any card of its pool: the memory,
// and for a whole card also that the device is no slice. The class of a pool
// may select by product name, which a card and its slices share, and a slice
// may have exactly the memory of the card: the team would pay for a card and
// get a slice. Everything that builds or compares the text of a claim starts
// from this one; what is ruled out comes after it (ExclusionSelector).
//
// typeAttribute is --type-attribute, in the driver's domain or in its own. A
// device that does not publish it is no slice: a driver without types goes on
// working.
func claimText(driver, typeAttribute string, memory resource.Quantity, whole bool) string {
	text := CELSelector(driver, memory)
	if whole {
		text += ruledOutStart + CardSelector(driver, typeAttribute, inventory.TypeMIG, false) + ")"
	}
	return text
}

// ruledOutStart begins each clause that rules devices out of a text.
const ruledOutStart = " && !("

// madeForOtherAttributes tells whether the claim is the one wanted, but for the
// names of the type attribute and of the card attribute: it was made before
// one of these settings changed. As positionAttributeOf, it reads the names
// out of the claim and compares the whole text built again with them. size is
// the memory of the claim, whole that it is for whole cards.
func madeForOtherAttributes(have, want *resourcev1.ResourceClaim, driver, cardAttribute string, size resource.Quantity, whole bool) bool {
	if len(have.Spec.Devices.Requests) != 1 {
		return false
	}
	var anyCard, preferred string
	switch req := have.Spec.Devices.Requests[0]; {
	case req.Exactly != nil:
		anyCard = onlyText(req.Exactly.Selectors)
	case len(req.FirstAvailable) >= 2:
		anyCard = onlyText(req.FirstAvailable[len(req.FirstAvailable)-1].Selectors)
		preferred = onlyText(req.FirstAvailable[len(req.FirstAvailable)-2].Selectors)
	}
	text := CELSelector(driver, size)
	if whole {
		clause, _ := strings.CutPrefix(anyCard, text+ruledOutStart)
		typeAttribute, ok := guardedAttribute(clause, driver)
		if !ok {
			return false
		}
		text = claimText(driver, typeAttribute, size, true)
		want = want.DeepCopy()
		want.Spec.Devices.Requests[0].Exactly.Selectors = celSelectors(text)
	}
	clause, ruledOut := strings.CutPrefix(anyCard, text+ruledOutStart)
	if !ruledOut {
		clause = preferred
	}
	if name, ok := guardedAttribute(clause, driver); ok {
		cardAttribute = name
	}
	return claimMismatch(have, want, driver, cardAttribute) == ""
}

// onlyText is the text of a single CEL selector, "" for anything else.
func onlyText(selectors []resourcev1.DeviceSelector) string {
	if len(selectors) != 1 || selectors[0].CEL == nil {
		return ""
	}
	return selectors[0].CEL.Expression
}

// guardedAttribute reads the name of an attribute out of the presence guard
// (cardGuard) that text starts with. A name in the driver's domain is returned
// without it, as both are written alike. ok is false for a text that starts
// otherwise and for a name that is not valid; the caller still compares the
// whole text with the one built again from the name.
func guardedAttribute(text, driver string) (string, bool) {
	name, rest, ok := cutQuoted(text)
	if !ok {
		return "", false
	}
	if rest, ok = strings.CutPrefix(rest, " in device.attributes["); !ok {
		return "", false
	}
	domain, _, ok := cutQuoted(rest)
	if !ok {
		return "", false
	}
	if domain != driver {
		name = domain + "/" + name
	}
	return name, validateAttributeName(name) == nil
}

func cutQuoted(text string) (value, rest string, ok bool) {
	lit, err := strconv.QuotedPrefix(text)
	if err != nil {
		return "", "", false
	}
	value, err = strconv.Unquote(lit)
	return value, text[len(lit):], err == nil
}
