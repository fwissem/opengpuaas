package controller

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// objectLabels are the labels of the claim and the allocation pod.
func objectLabels(ga *v1alpha1.GPUAssignment) map[string]string {
	return map[string]string{
		LabelPartOf:     PartOfValue,
		LabelAssignment: assignmentLabelValue(ga.Name),
	}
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
}

// buildClaim returns the ResourceClaim of an assignment, without owner
// reference. Without a preferred card it has one exact request "gpu" for one
// device of the size. With one (packing), the request "gpu" is an ordered
// list of two alternatives, both one device of the size in the same class:
// "preferred" on the preferred card, then "any" on any card; the scheduler
// takes the first it can satisfy. The preferred card is also recorded in the
// annotation AnnotationPreferredCard.
func buildClaim(ga *v1alpha1.GPUAssignment, deviceClass, driver string, pref *cardPreference) *resourcev1.ResourceClaim {
	size := CELSelector(driver, ga.Spec.Memory)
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
			Selectors:       celSelectors(size),
		}
	} else {
		claim.Annotations = map[string]string{AnnotationPreferredCard: pref.Value}
		req.FirstAvailable = []resourcev1.DeviceSubRequest{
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
				Selectors:       celSelectors(size),
			},
		}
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
	domain, name := driver, attribute
	if d, n, ok := strings.Cut(attribute, "/"); ok {
		domain, name = d, n
	}
	lit := strconv.Quote(value)
	if isInt {
		lit = value
	}
	return fmt.Sprintf("%q in device.attributes[%q] && device.attributes[%q].%s == %s", name, domain, domain, name, lit)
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
func reservationEntry(ga *v1alpha1.GPUAssignment) resourcev1.ResourceClaimConsumerReference {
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
// otherwise what differs. The claim may have either shape buildClaim
// builds, whatever --packing says now: the exact request of want, or the two
// alternatives "preferred" and "any" of the same class and size, the
// preferred one selecting the card named in the claim's
// AnnotationPreferredCard (cardAttribute is --card-attribute; the card is
// compared as a string or as an integer). Only the fields the controller
// sets are allowed: an extra constraint, configuration, alternative,
// selector or admin access makes the claim something other than what the
// assignment asked for.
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
	switch {
	case h.Exactly != nil && len(h.FirstAvailable) == 0:
		he := h.Exactly
		if he.AdminAccess != nil && *he.AdminAccess {
			return "request asks for admin access"
		}
		return deviceMismatch("request", he.DeviceClassName, he.AllocationMode, he.Count, he.Tolerations, he.Capacity, he.Selectors, we, size)
	case h.Exactly == nil && len(h.FirstAvailable) == 2:
		card := have.Annotations[AnnotationPreferredCard]
		if card == "" {
			return fmt.Sprintf("request has alternatives but the claim has no %s annotation", AnnotationPreferredCard)
		}
		pref, other := h.FirstAvailable[0], h.FirstAvailable[1]
		if pref.Name != SubRequestPreferred || other.Name != SubRequestAny {
			return fmt.Sprintf("alternatives are named %q and %q, want %q and %q", pref.Name, other.Name, SubRequestPreferred, SubRequestAny)
		}
		if diff := deviceMismatch("alternative "+SubRequestAny, other.DeviceClassName, other.AllocationMode, other.Count, other.Tolerations, other.Capacity, other.Selectors, we, size); diff != "" {
			return diff
		}
		// The card attribute's type is not recorded: either form is one
		// the controller may have built.
		choices := []string{preferredSelector(driver, &cardPreference{Attribute: cardAttribute, Value: card}, size)}
		if _, err := strconv.ParseInt(card, 10, 64); err == nil {
			choices = append(choices, preferredSelector(driver, &cardPreference{Attribute: cardAttribute, Value: card, Int: true}, size))
		}
		var diff string
		for _, c := range choices {
			if diff = deviceMismatch("alternative "+SubRequestPreferred, pref.DeviceClassName, pref.AllocationMode, pref.Count, pref.Tolerations, pref.Capacity, pref.Selectors, we, c); diff == "" {
				return ""
			}
		}
		return diff
	}
	return "request is neither an exact request nor the alternatives preferred and any"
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
