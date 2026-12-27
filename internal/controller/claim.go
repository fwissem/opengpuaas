package controller

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// objectLabels are the labels of the claim and the allocation pod.
func objectLabels(ga *v1alpha1.GPUReservation) map[string]string {
	return map[string]string{
		LabelPartOf:     PartOfValue,
		LabelAssignment: assignmentLabelValue(ga.Name),
	}
}

// requestText is what a reservation asks for, for logs: its size, or
// "<n> whole cards" ("1 whole card").
func requestText(ga *v1alpha1.GPUReservation) string {
	if n, whole := ga.Spec.WholeCards(); whole {
		return fmt.Sprintf("%d whole %s", n, cardWord(int(n)))
	}
	return ga.Spec.Memory.String()
}

// cardPreference is the card a claim prefers: the value of the card
// attribute that the card's devices carry.
type cardPreference struct {
	// Attribute is the card attribute's name (--card-attribute).
	Attribute string
	// Value is its value on the preferred card.
	Value string
	// Int tells that the attribute is an integer.
	Int bool
	// Position, when set, is the device of the card the claim prefers
	// first (--position-preference).
	Position *positionPreference
}

// positionPreference is the device a claim prefers on its preferred card:
// the value of the position attribute that the device carries.
type positionPreference struct {
	// Attribute is the position attribute's name (--position-attribute).
	Attribute string
	// Value is its value on the preferred device.
	Value string
	// Int tells that the attribute is an integer.
	Int bool
}

// cardValue is the card attribute's value on one card, and whether the
// attribute is an integer.
type cardValue struct {
	Value string
	Int   bool
}

// cardExclusion names the cards a claim must not land on: the cards reserved
// for whole-card use, for a size that is not their full size.
type cardExclusion struct {
	// Attribute is the card attribute's name (--card-attribute).
	Attribute string
	// Cards are the excluded cards' values; ExclusionSelector sorts them.
	Cards []cardValue
}

// buildClaim returns the ResourceClaim of an assignment, without owner
// reference and without excluded cards (buildClaimExcluding).
func buildClaim(ga *v1alpha1.GPUReservation, deviceClass, driver string, pref *cardPreference) *resourcev1.ResourceClaim {
	return buildClaimExcluding(ga, deviceClass, driver, pref, nil)
}

// buildClaimExcluding returns the ResourceClaim of an assignment, without
// owner reference. Without a preferred card it has one exact request "gpu"
// for one device of the size. With one (packing), the request "gpu" is an
// ordered list of two alternatives, both one device of the size in the same
// class: "preferred" on the preferred card, then "any" on any card; the
// scheduler takes the first it can satisfy. The preferred card is also
// recorded in the annotation AnnotationPreferredCard.
//
// With a preferred position (pref.Position), a third alternative comes
// first: "position", the device at that position on the preferred card
// (positionSelector), and the position is recorded in the annotation
// AnnotationPreferredPosition. "preferred" and "any" are unchanged.
//
// With excluded cards (cards reserved for whole-card use), the selector of
// the exact request and of "any" also rules them out (ExclusionSelector), so
// the scheduler cannot place the claim there; "preferred" and "position"
// name a card that is never excluded. Without any, the claim is byte for
// byte buildClaim's.
func buildClaimExcluding(ga *v1alpha1.GPUReservation, deviceClass, driver string, pref *cardPreference, excl *cardExclusion) *resourcev1.ResourceClaim {
	size := CELSelector(driver, ga.Spec.SliceSize())
	anyCard := size
	if excl != nil {
		anyCard += ExclusionSelector(driver, excl.Attribute, excl.Cards)
	}
	claim := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ClaimName(ga.Name),
			Namespace: ga.Namespace,
			Labels:    objectLabels(ga),
		},
	}
	req := resourcev1.DeviceRequest{Name: RequestName}
	if pref == nil {
		req.Exactly = &resourcev1.ExactDeviceRequest{
			DeviceClassName: deviceClass,
			AllocationMode:  resourcev1.DeviceAllocationModeExactCount,
			Count:           1,
			Selectors:       celSelectors(anyCard),
		}
	} else {
		claim.Annotations = map[string]string{AnnotationPreferredCard: pref.Value}
		if pref.Position != nil {
			claim.Annotations[AnnotationPreferredPosition] = pref.Position.Value
			req.FirstAvailable = append(req.FirstAvailable, resourcev1.DeviceSubRequest{
				Name:            SubRequestPosition,
				DeviceClassName: deviceClass,
				AllocationMode:  resourcev1.DeviceAllocationModeExactCount,
				Count:           1,
				Selectors:       celSelectors(positionSelector(driver, pref, size)),
			})
		}
		req.FirstAvailable = append(req.FirstAvailable, []resourcev1.DeviceSubRequest{
			{
				Name:            SubRequestPreferred,
				DeviceClassName: deviceClass,
				AllocationMode:  resourcev1.DeviceAllocationModeExactCount,
				Count:           1,
				Selectors:       celSelectors(preferredSelector(driver, pref, size)),
			},
			{
				Name:            SubRequestAny,
				DeviceClassName: deviceClass,
				AllocationMode:  resourcev1.DeviceAllocationModeExactCount,
				Count:           1,
				Selectors:       celSelectors(anyCard),
			},
		}...)
	}
	claim.Spec.Devices.Requests = []resourcev1.DeviceRequest{req}
	return claim
}

func celSelectors(expression string) []resourcev1.DeviceSelector {
	return []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: expression}}}
}

// preferredSelector is the CEL selector of the "preferred" alternative: the
// card attribute has the preferred card's value, and the size selector.
func preferredSelector(driver string, pref *cardPreference, size string) string {
	return CardSelector(driver, pref.Attribute, pref.Value, pref.Int) + " && " + size
}

// positionSelector is the CEL selector of the "position" alternative: the
// size selector, the preferred card (CardSelector) and the preferred
// position (PositionSelector), in that order. pref.Position must be set.
func positionSelector(driver string, pref *cardPreference, size string) string {
	p := pref.Position
	return size + " && " + CardSelector(driver, pref.Attribute, pref.Value, pref.Int) + " && " +
		PositionSelector(driver, p.Attribute, p.Value, p.Int)
}

// PositionSelector returns the CEL expression that selects the devices whose
// position attribute has the given value, guarded by a presence test as
// CardSelector is: a device without the attribute (the simulated driver's
// full device may have no partition) is a non-match, not an evaluation
// error, so the claim falls back to its "preferred" alternative.
func PositionSelector(driver, attribute, value string, isInt bool) string {
	return CardSelector(driver, attribute, value, isInt)
}

// CardSelector returns the CEL expression that selects the devices whose
// card attribute has the given value. An unqualified attribute name is in the
// driver's domain, as in a ResourceSlice; an integer attribute is compared as
// a number.
//
// The comparison is guarded by a presence test. Without it, a device of the
// pool that lacks the attribute (on NVIDIA, parentUUID exists on MIG devices
// only) makes the expression fail at evaluation, which the scheduler reports
// as an allocation error rather than a non-match, so the claim would never
// fall back to its "any" alternative. The guard turns such a device into a
// non-match. Verified with the scheduler's CEL library
// (TestCardSelectorGuard); to re-check on the real scheduler with real GPUs
// (docs/architecture.md, section 5, "Verified on the simulated driver
// only").
func CardSelector(driver, attribute, value string, isInt bool) string {
	return cardAttributeRef(driver, attribute) + " == " + cardLiteral(cardValue{Value: value, Int: isInt})
}

// cardGuard is the presence test of the card attribute,
// "<name>" in device.attributes["<domain>"], and cardAccessor the attribute
// itself, device.attributes["<domain>"].<name>. An unqualified attribute name
// is in the driver's domain.
func cardGuard(driver, attribute string) string {
	domain, name := attributeDomain(driver, attribute)
	return fmt.Sprintf("%q in device.attributes[%q]", name, domain)
}

func cardAccessor(driver, attribute string) string {
	domain, name := attributeDomain(driver, attribute)
	return fmt.Sprintf("device.attributes[%q].%s", domain, name)
}

func attributeDomain(driver, attribute string) (domain, name string) {
	if d, n, ok := strings.Cut(attribute, "/"); ok {
		return d, n
	}
	return driver, attribute
}

// cardAttributeRef is the presence guard and the reference to the card
// attribute, without the comparison: "<name>" in device.attributes["<domain>"]
// && device.attributes["<domain>"].<name>.
func cardAttributeRef(driver, attribute string) string {
	return cardGuard(driver, attribute) + " && " + cardAccessor(driver, attribute)
}

// cardLiteral is a card attribute's value as a CEL literal: a quoted string
// (strconv.Quote), or the number of an integer attribute.
func cardLiteral(v cardValue) string {
	if v.Int {
		return v.Value
	}
	return strconv.Quote(v.Value)
}

// ExclusionSelector returns what the controller appends to a size selector
// to rule cards out. When every value has the same type:
//
//	&& !(<guard> && <attribute> in [<values>])
//
// and when string and integer values are mixed, one list per type, strings
// first, because Kubernetes compiles DRA selectors with homogeneous aggregate
// literals and refuses a list that mixes types:
//
//	&& !(<guard> && (<attribute> in [<strings>] || <attribute> in [<integers>]))
//
// <guard> is "<name>" in device.attributes["<domain>"] and <attribute>
// device.attributes["<domain>"].<name>. Each list is deduplicated and sorted
// by text, so the selector is deterministic. The guard makes a device without
// the attribute a match, not an evaluation error (see CardSelector). It
// returns "" when there is no card to exclude.
func ExclusionSelector(driver, attribute string, cards []cardValue) string {
	if len(cards) == 0 {
		return ""
	}
	sorted := slices.Clone(cards)
	slices.SortFunc(sorted, compareCardValues)
	sorted = slices.Compact(sorted)
	var strs, ints []string
	for _, v := range sorted {
		if v.Int {
			ints = append(ints, cardLiteral(v))
		} else {
			strs = append(strs, cardLiteral(v))
		}
	}
	acc := cardAccessor(driver, attribute)
	in := func(lits []string) string { return acc + " in [" + strings.Join(lits, ", ") + "]" }
	var test string
	switch {
	case len(ints) == 0:
		test = in(strs)
	case len(strs) == 0:
		test = in(ints)
	default:
		test = "(" + in(strs) + " || " + in(ints) + ")"
	}
	return " && !(" + cardGuard(driver, attribute) + " && " + test + ")"
}

func compareCardValues(a, b cardValue) int {
	if c := cmp.Compare(a.Value, b.Value); c != 0 {
		return c
	}
	switch {
	case a.Int == b.Int:
		return 0
	case b.Int:
		return -1
	}
	return 1
}

// isExclusionOf reports whether selector is size followed by an exclusion
// clause exactly as ExclusionSelector builds it, for some non-empty list of
// cards.
func isExclusionOf(selector, size, driver, attribute string) bool {
	_, ok := parseExclusion(selector, size, driver, attribute)
	return ok
}

// parseExclusion returns the cards that selector excludes when it is size
// followed by an exclusion clause exactly as ExclusionSelector builds it, in
// either form. The lists are parsed and the clause rebuilt from them must
// give the same text, so only the controller's canonical form (homogeneous
// lists, sorted, without duplicates, quoted as strconv.Quote quotes) is
// accepted. A selector that is size alone excludes nothing and is not an
// exclusion.
func parseExclusion(selector, size, driver, attribute string) ([]cardValue, bool) {
	body, ok := strings.CutPrefix(selector, size+" && !("+cardGuard(driver, attribute)+" && ")
	if !ok {
		return nil, false
	}
	if body, ok = strings.CutSuffix(body, ")"); !ok {
		return nil, false
	}
	acc := cardAccessor(driver, attribute)
	var cards []cardValue
	if inner, ok := strings.CutPrefix(body, "("); ok {
		inner, ok = strings.CutSuffix(inner, ")")
		if !ok {
			return nil, false
		}
		first, rest, ok := parseLiteralList(inner, acc)
		if !ok {
			return nil, false
		}
		if rest, ok = strings.CutPrefix(rest, " || "); !ok {
			return nil, false
		}
		second, rest, ok := parseLiteralList(rest, acc)
		if !ok || rest != "" {
			return nil, false
		}
		cards = append(first, second...)
	} else {
		var rest string
		if cards, rest, ok = parseLiteralList(body, acc); !ok || rest != "" {
			return nil, false
		}
	}
	if size+ExclusionSelector(driver, attribute, cards) != selector {
		return nil, false
	}
	return cards, true
}

// parseLiteralList parses `<acc> in [<literals>]` at the start of s and
// returns the values and what follows the closing bracket. The list must not
// be empty.
func parseLiteralList(s, acc string) ([]cardValue, string, bool) {
	body, ok := strings.CutPrefix(s, acc+" in [")
	if !ok {
		return nil, "", false
	}
	var cards []cardValue
	for {
		var v cardValue
		if strings.HasPrefix(body, `"`) {
			lit, err := strconv.QuotedPrefix(body)
			if err != nil {
				return nil, "", false
			}
			if v.Value, err = strconv.Unquote(lit); err != nil {
				return nil, "", false
			}
			body = body[len(lit):]
		} else {
			end := strings.IndexAny(body, ",]")
			if end < 0 {
				return nil, "", false
			}
			// As strconv.FormatInt writes it, which is how the inventory
			// reads an integer attribute.
			if n, err := strconv.ParseInt(body[:end], 10, 64); err != nil || strconv.FormatInt(n, 10) != body[:end] {
				return nil, "", false
			}
			v = cardValue{Value: body[:end], Int: true}
			body = body[end:]
		}
		cards = append(cards, v)
		if rest, ok := strings.CutPrefix(body, "]"); ok {
			return cards, rest, true
		}
		if body, ok = strings.CutPrefix(body, ", "); !ok {
			return nil, "", false
		}
	}
}

// claimRequestClass returns the device class of a request the controller
// builds: that of its exact request or of its first alternative, or "".
func claimRequestClass(req resourcev1.DeviceRequest) string {
	switch {
	case req.Exactly != nil:
		return req.Exactly.DeviceClassName
	case len(req.FirstAvailable) > 0:
		return req.FirstAvailable[0].DeviceClassName
	}
	return ""
}

// allocatedAlternative returns the alternative of a packed claim an
// allocation result came from (SubRequestPosition, SubRequestPreferred or
// SubRequestAny), or "" for a claim without alternatives.
func allocatedAlternative(res resourcev1.DeviceRequestAllocationResult) string {
	_, sub, _ := strings.Cut(res.Request, "/")
	return sub
}

// hasPositionAlternative reports whether the claim's request starts with the
// position alternative.
func hasPositionAlternative(claim *resourcev1.ResourceClaim) bool {
	reqs := claim.Spec.Devices.Requests
	return len(reqs) == 1 && len(reqs[0].FirstAvailable) == 3 && reqs[0].FirstAvailable[0].Name == SubRequestPosition
}

// usedFallback reports whether an allocation result came from the "any"
// alternative of a packed claim, and whether the result is from a packed
// claim at all.
func usedFallback(res resourcev1.DeviceRequestAllocationResult) (fallback, packed bool) {
	_, sub, ok := strings.Cut(res.Request, "/")
	if !ok {
		return false, false
	}
	return sub == SubRequestAny, true
}

// reservationEntry is the reservedFor entry that makes the assignment a
// consumer of its claim.
func reservationEntry(ga *v1alpha1.GPUReservation) resourcev1.ResourceClaimConsumerReference {
	return resourcev1.ResourceClaimConsumerReference{
		APIGroup: ReservationAPIGroup,
		Resource: ReservationResource,
		Name:     ga.Name,
		UID:      ga.UID,
	}
}

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// testVersion makes a JSON patch fail when the object changed since it was read.
func testVersion(claim *resourcev1.ResourceClaim) jsonPatchOp {
	return jsonPatchOp{Op: "test", Path: "/metadata/resourceVersion", Value: claim.ResourceVersion}
}

// Since Kubernetes 1.36, writing status.reservedFor and status.allocation is
// authorised through the virtual subresource resourceclaims/binding (verb
// patch) on top of resourceclaims/status, so the controller's ClusterRole
// grants both. This applies to reservePatch and releasePatch.

// reservePatch returns the JSON patch that appends entry to the claim's
// status.reservedFor. It fails if the claim changed since it was read.
func reservePatch(claim *resourcev1.ResourceClaim, entry resourcev1.ResourceClaimConsumerReference) ([]byte, error) {
	ops := []jsonPatchOp{testVersion(claim)}
	if len(claim.Status.ReservedFor) == 0 {
		ops = append(ops, jsonPatchOp{Op: "add", Path: "/status/reservedFor", Value: []resourcev1.ResourceClaimConsumerReference{entry}})
	} else {
		ops = append(ops, jsonPatchOp{Op: "add", Path: "/status/reservedFor/-", Value: entry})
	}
	data, err := json.Marshal(ops)
	if err != nil {
		return nil, fmt.Errorf("encode reservation patch: %w", err)
	}
	return data, nil
}

// releasePatch returns the JSON patch that removes the entry at index from the
// claim's status.reservedFor and, when no entry remains, also removes
// status.allocation: the resourceclaim controller deallocates only when it
// removes the last pod entry itself, never for a non-pod entry.
func releasePatch(claim *resourcev1.ResourceClaim, index int) ([]byte, error) {
	entry := claim.Status.ReservedFor[index]
	path := fmt.Sprintf("/status/reservedFor/%d", index)
	ops := []jsonPatchOp{
		testVersion(claim),
		{Op: "test", Path: path + "/uid", Value: string(entry.UID)},
		{Op: "remove", Path: path},
	}
	if len(claim.Status.ReservedFor) == 1 && claim.Status.Allocation != nil {
		ops = append(ops, jsonPatchOp{Op: "remove", Path: "/status/allocation"})
	}
	data, err := json.Marshal(ops)
	if err != nil {
		return nil, fmt.Errorf("encode release patch: %w", err)
	}
	return data, nil
}

// claimMismatch compares the spec of an existing claim with the one the
// controller would create without a preferred card (want, built by
// buildClaim with a nil preference). It returns "" when they match,
// otherwise what differs. The claim may have any shape buildClaim builds,
// whatever --packing and --position-preference say now: the exact request
// of want, or the two alternatives "preferred" and "any" of the same class
// and size, the preferred one selecting the card named in the claim's
// AnnotationPreferredCard (cardAttribute is --card-attribute; the card is
// compared as a string or as an integer), or the three alternatives
// "position", "preferred" and "any", the first selecting exactly as
// positionSelector builds it that card and the position of
// AnnotationPreferredPosition (as a string or as an integer).
//
// The position attribute is read from the claim's own "position" selector,
// not from --position-attribute: the setting may be removed or renamed
// while a claim made under it holds a valid reservation, and that claim is
// still the assignment's. The name read must be a valid attribute name
// (validateAttributeName), and the selector rebuilt with it must give the
// same text, so only the controller's canonical form passes.
//
// Only the fields the controller sets are allowed: an extra constraint,
// configuration, alternative, selector or admin access makes the claim
// something other than what the assignment asked for.
//
// The selector of the exact request and of "any" is the size selector,
// alone or followed by an exclusion of cards reserved for whole-card use in
// exactly the form ExclusionSelector builds, whatever cards it lists. Which
// cards are reserved is an administrator's setting that may change while a
// claim exists (between its creation and its reservation, or across a
// restart), and an exclusion only narrows the devices the claim may get, so
// a claim made under an earlier setting is still the assignment's claim and
// is kept, never failed or recreated.
func claimMismatch(have, want *resourcev1.ResourceClaim, driver, cardAttribute string) string {
	hd, wd := have.Spec.Devices, want.Spec.Devices
	if len(hd.Requests) != 1 {
		return fmt.Sprintf("has %d requests, want 1", len(hd.Requests))
	}
	if len(hd.Constraints) != 0 || len(hd.Config) != 0 {
		return "has constraints or configuration"
	}
	h, w := hd.Requests[0], wd.Requests[0]
	if h.Name != w.Name {
		return fmt.Sprintf("request is named %q, want %q", h.Name, w.Name)
	}
	we := w.Exactly
	size := we.Selectors[0].CEL.Expression
	// anyCard is the selector the exact request or "any" must have: the
	// size, or the size with a well-formed exclusion.
	anyCard := func(selectors []resourcev1.DeviceSelector) string {
		if len(selectors) == 1 && selectors[0].CEL != nil && isExclusionOf(selectors[0].CEL.Expression, size, driver, cardAttribute) {
			return selectors[0].CEL.Expression
		}
		return size
	}
	switch {
	case h.Exactly != nil && len(h.FirstAvailable) == 0:
		he := h.Exactly
		if he.AdminAccess != nil && *he.AdminAccess {
			return "request asks for admin access"
		}
		return deviceMismatch("request", he.DeviceClassName, he.AllocationMode, he.Count, he.Tolerations, he.Capacity, he.Selectors, we, anyCard(he.Selectors))
	case h.Exactly == nil && (len(h.FirstAvailable) == 2 || len(h.FirstAvailable) == 3):
		card := have.Annotations[AnnotationPreferredCard]
		if card == "" {
			return fmt.Sprintf("request has alternatives but the claim has no %s annotation", AnnotationPreferredCard)
		}
		alts := h.FirstAvailable
		var position *resourcev1.DeviceSubRequest
		if len(alts) == 3 {
			if alts[0].Name != SubRequestPosition {
				return fmt.Sprintf("the first of three alternatives is named %q, want %q", alts[0].Name, SubRequestPosition)
			}
			position, alts = &alts[0], alts[1:]
		}
		pref, other := alts[0], alts[1]
		if pref.Name != SubRequestPreferred || other.Name != SubRequestAny {
			return fmt.Sprintf("alternatives are named %q and %q, want %q and %q", pref.Name, other.Name, SubRequestPreferred, SubRequestAny)
		}
		if diff := deviceMismatch("alternative "+SubRequestAny, other.DeviceClassName, other.AllocationMode, other.Count, other.Tolerations, other.Capacity, other.Selectors, we, anyCard(other.Selectors)); diff != "" {
			return diff
		}
		// The attributes' types are not recorded: either form is one the
		// controller may have built.
		cards := typedChoices(card)
		var choices []string
		for _, c := range cards {
			choices = append(choices, preferredSelector(driver, &cardPreference{Attribute: cardAttribute, Value: c.Value, Int: c.Int}, size))
		}
		if diff := oneOf("alternative "+SubRequestPreferred, pref, we, choices); diff != "" {
			return diff
		}
		if position == nil {
			return ""
		}
		pos := have.Annotations[AnnotationPreferredPosition]
		if pos == "" {
			return fmt.Sprintf("request has a %s alternative but the claim has no %s annotation", SubRequestPosition, AnnotationPreferredPosition)
		}
		positionAttribute, ok := "", false
		if len(position.Selectors) == 1 && position.Selectors[0].CEL != nil {
			positionAttribute, ok = positionAttributeOf(position.Selectors[0].CEL.Expression, size, driver, cardAttribute, cards)
		}
		if !ok {
			return fmt.Sprintf("alternative %s: its selector names no valid position attribute after the size and the card", SubRequestPosition)
		}
		choices = nil
		for _, c := range cards {
			for _, p := range typedChoices(pos) {
				choices = append(choices, positionSelector(driver, &cardPreference{Attribute: cardAttribute, Value: c.Value, Int: c.Int,
					Position: &positionPreference{Attribute: positionAttribute, Value: p.Value, Int: p.Int}}, size))
			}
		}
		return oneOf("alternative "+SubRequestPosition, *position, we, choices)
	}
	return "request is neither an exact request nor the alternatives the controller builds (preferred and any, or position, preferred and any)"
}

// positionAttributeOf reads the position attribute out of a "position"
// selector: after the exact size and card text (in one of the card's forms),
// the presence guard "<name>" in device.attributes["<domain>"]. A name in
// the driver's domain is returned unqualified, as positionSelector writes
// both alike. ok is false when the selector does not start that way or the
// name is not a valid attribute name; the caller still compares the whole
// selector with the one rebuilt from the name.
func positionAttributeOf(selector, size, driver, cardAttribute string, cards []cardValue) (string, bool) {
	for _, c := range cards {
		rest, ok := strings.CutPrefix(selector, size+" && "+CardSelector(driver, cardAttribute, c.Value, c.Int)+" && ")
		if !ok {
			continue
		}
		lit, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return "", false
		}
		name, err := strconv.Unquote(lit)
		if err != nil {
			return "", false
		}
		rest, ok = strings.CutPrefix(rest[len(lit):], " in device.attributes[")
		if !ok {
			return "", false
		}
		if lit, err = strconv.QuotedPrefix(rest); err != nil {
			return "", false
		}
		domain, err := strconv.Unquote(lit)
		if err != nil {
			return "", false
		}
		attr := name
		if domain != driver {
			attr = domain + "/" + name
		}
		return attr, validateAttributeName(attr) == nil
	}
	return "", false
}

// typedChoices are the forms in which the controller may have written an
// attribute value it recorded as text: a string, and an integer when it
// reads as one.
func typedChoices(v string) []cardValue {
	out := []cardValue{{Value: v}}
	if _, err := strconv.ParseInt(v, 10, 64); err == nil {
		out = append(out, cardValue{Value: v, Int: true})
	}
	return out
}

// oneOf compares an alternative with the exact request the controller
// builds, its selector being one of choices.
func oneOf(what string, s resourcev1.DeviceSubRequest, we *resourcev1.ExactDeviceRequest, choices []string) string {
	var diff string
	for _, c := range choices {
		if diff = deviceMismatch(what, s.DeviceClassName, s.AllocationMode, s.Count, s.Tolerations, s.Capacity, s.Selectors, we, c); diff == "" {
			return ""
		}
	}
	return diff
}

// deviceMismatch compares one exact request or alternative with the exact
// request the controller builds, the selector being want.
func deviceMismatch(what, class string, mode resourcev1.DeviceAllocationMode, count int64, tolerations []resourcev1.DeviceToleration,
	capacity *resourcev1.CapacityRequirements, selectors []resourcev1.DeviceSelector, we *resourcev1.ExactDeviceRequest, want string) string {
	switch {
	case class != we.DeviceClassName:
		return fmt.Sprintf("%s: device class is %q, want %q", what, class, we.DeviceClassName)
	case mode != we.AllocationMode || count != we.Count:
		return fmt.Sprintf("%s: allocation is %s/%d, want %s/%d", what, mode, count, we.AllocationMode, we.Count)
	case len(tolerations) != 0 || capacity != nil:
		return fmt.Sprintf("%s has tolerations or a capacity request", what)
	case len(selectors) != 1 || selectors[0].CEL == nil || selectors[0].CEL.Expression != want:
		return fmt.Sprintf("%s: selectors differ, want %s", what, want)
	}
	return ""
}
