package controller

import (
	"cmp"
	"fmt"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

const textDriver = "gpu.example.com"

// textDevice is a device of the driver with this memory ("" for none) and
// these attributes, name to text.
func textDevice(memory string, attributes map[string]string) dracel.Device {
	d := dracel.Device{Driver: textDriver, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{},
		Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{}}
	if memory != "" {
		d.Capacity["memory"] = resourcev1.DeviceCapacity{Value: resource.MustParse(memory)}
	}
	for name, v := range attributes {
		d.Attributes[resourcev1.QualifiedName(name)] = resourcev1.DeviceAttribute{StringValue: ptr.To(v)}
	}
	return d
}

// TestWholeCardNeverASlice: with the CEL library of the scheduler, the claim
// of a whole card never matches a slice, also one with exactly the memory of
// the card, and an attribute or a memory that a device does not publish is no
// error, which would stop the allocation for every device. A slice asked for
// by its size is found whatever its type.
func TestWholeCardNeverASlice(t *testing.T) {
	cache := dracel.NewCache(16, dracel.Features{EnableConsumableCapacity: true, EnableListTypeAttributes: true})
	matches := func(t *testing.T, expr string, d dracel.Device) bool {
		t.Helper()
		c := cache.GetOrCompile(expr)
		if c.Error != nil {
			t.Fatalf("compile %s: %v", expr, c.Error)
		}
		ok, _, err := c.DeviceMatches(t.Context(), d)
		if err != nil {
			t.Fatalf("evaluate %s: %v", expr, err)
		}
		return ok
	}
	number := textDevice("80Gi", nil)
	number.Attributes["type"] = resourcev1.DeviceAttribute{IntValue: ptr.To(int64(1))}
	for _, tt := range []struct {
		name          string
		typeAttribute string
		device        dracel.Device
		whole, sized  bool
	}{
		{"a whole card", "type", textDevice("80Gi", map[string]string{"type": "gpu"}), true, true},
		{"a slice with the memory of the card", "type", textDevice("80Gi", map[string]string{"type": "mig"}), false, true},
		{"a smaller slice", "type", textDevice("40Gi", map[string]string{"type": "mig"}), false, false},
		{"no type", "type", textDevice("80Gi", nil), true, true},
		{"a type that is a number", "type", number, true, true},
		{"no memory", "type", textDevice("", map[string]string{"type": "vfio"}), false, false},
		{"the type in its own domain", "example.org/kind", textDevice("80Gi", map[string]string{"example.org/kind": "mig", "type": "gpu"}), false, true},
		{"a type of the driver when the setting names another", "example.org/kind", textDevice("80Gi", map[string]string{"type": "mig"}), true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			full := resource.MustParse("80Gi")
			if got := matches(t, claimText(textDriver, tt.typeAttribute, full, true), tt.device); got != tt.whole {
				t.Errorf("a whole card: matches %t, want %t", got, tt.whole)
			}
			if got := matches(t, claimText(textDriver, tt.typeAttribute, full, false), tt.device); got != tt.sized {
				t.Errorf("a size: matches %t, want %t", got, tt.sized)
			}
			// With a card ruled out, the clause of the type stays.
			ruledOut := claimText(textDriver, tt.typeAttribute, full, true) + ExclusionSelector(textDriver, "uuid", []cardValue{{Value: "GPU-X"}})
			if got := matches(t, ruledOut, tt.device); got != tt.whole {
				t.Errorf("a whole card with another one ruled out: matches %t, want %t", got, tt.whole)
			}
		})
	}
}

// textPool has a card with a fault, a healthy one, and one on a node that is
// not chosen, all of 80Gi.
func textPool() *inventory.Pool {
	card := func(id string, health inventory.Health) inventory.Card {
		return inventory.Card{ID: id, Attribute: id, Health: health, FullSize: resource.MustParse("80Gi"),
			Sizes: []inventory.Size{{Memory: resource.MustParse("80Gi"), Total: 1, Free: 1}}}
	}
	return &inventory.Pool{Name: "pool", Cards: []inventory.Card{card("GPU-A", inventory.HealthOK), card("GPU-BAD", inventory.HealthOther)},
		Unlisted: []inventory.Card{card("GPU-ELSEWHERE", inventory.HealthOK)}}
}

// TestClaimTextRecognised: the claim made for a request is recognised as it is
// read back, in every form in which it is made: whole cards or a size, with
// and without a card to rule out, with and without chosen nodes. One that is
// not would be made again for ever.
func TestClaimTextRecognised(t *testing.T) {
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: textDriver}}
	sized := queueAssignment("r", "p", 0, v1alpha1.PhasePending, "")
	sized.Spec.Memory = sliceOf("80Gi")
	for name, ga := range map[string]*v1alpha1.GPUReservation{"whole cards": cardsAssignment(2), "a size": &sized} {
		for _, typeAttribute := range []string{"type", "example.org/kind"} {
			for _, nodes := range [][]string{nil, {"a"}} {
				t.Run(fmt.Sprintf("%s, %s, nodes %v", name, typeAttribute, nodes), func(t *testing.T) {
					_, whole := ga.Spec.WholeCards()
					mem := resource.MustParse("80Gi")
					r := &GPUReservationReconciler{cfg: Config{Packing: PackingLeastRemaining, CardAttribute: "uuid", TypeAttribute: typeAttribute}}
					want := buildClaim(ga, class.Name, textDriver, nil)
					if whole {
						want = buildWholeCardClaim(ga, class.Name, textDriver, typeAttribute, mem)
					}
					pool := textPool()
					made, _ := r.place(t.Context(), ga, class, pool, want.DeepCopy())
					made = made.DeepCopy()
					chooseNodes(made, nodes, pool, mem, textDriver, "uuid")

					if diff := claimMismatch(made, want, textDriver, "uuid"); diff != "" {
						t.Errorf("not recognised: %s", diff)
					}
					text := claimText(textDriver, typeAttribute, mem, whole)
					if why := unsafeUnderMarking(made, exclusionFor(pool, mem, "uuid"), text, textDriver, "uuid"); why != "" {
						t.Errorf("would be made again: %s", why)
					}
					last := made.Spec.Devices.Requests[0]
					var selectors []resourcev1.DeviceSelector
					if last.Exactly != nil {
						selectors = last.Exactly.Selectors
					} else {
						selectors = last.FirstAvailable[len(last.FirstAvailable)-1].Selectors
					}
					expr := selectors[0].CEL.Expression
					if !strings.HasPrefix(expr, text) || !strings.Contains(expr, "GPU-BAD") || strings.Contains(expr, "GPU-ELSEWHERE") != (nodes != nil) {
						t.Errorf("text %s", expr)
					}
				})
			}
		}
	}
}

// TestExclusionLeavesRoomForTheType: exclusionTooLarge counts the text without
// the clause of a whole card. The longest one still fits between the bound and
// the 10 KiB the API server takes.
func TestExclusionLeavesRoomForTheType(t *testing.T) {
	domain := strings.Repeat("d", 253)
	name := strings.Repeat("n", 32)
	mem := resource.MustParse("80Gi")
	clause := len(claimText(domain, domain+"/"+name, mem, true)) - len(claimText(domain, "", mem, false))
	if most := maxSelectorBytes + clause; most > 10<<10 {
		t.Errorf("a text may have %d bytes, more than the API server takes", most)
	}
}

// TestClaimOfAnotherAttribute: a claim made before a setting of the attributes
// changed is never a conflict, which would end the reservation: with its card
// it is handed over, without one it is made again, once. Whatever else differs
// still is a conflict.
func TestClaimOfAnotherAttribute(t *testing.T) {
	made := Config{Packing: PackingLeastRemaining, CardAttribute: "uuid", TypeAttribute: "type", PositionAttribute: "position"}
	other := func(change func(*Config)) Config {
		c := made
		change(&c)
		return c
	}
	packed := func(ga *v1alpha1.GPUReservation, c Config) *resourcev1.ResourceClaim {
		return buildClaim(ga, slotModelPool, slotModelPool, &cardPreference{Attribute: c.CardAttribute, Value: "GPU-A",
			Position: &positionPreference{Attribute: "position", Value: "0"}})
	}
	excluding := func(ga *v1alpha1.GPUReservation, c Config) *resourcev1.ResourceClaim {
		return buildClaimExcluding(ga, slotModelPool, slotModelPool, nil, &cardExclusion{Attribute: c.CardAttribute, Cards: []cardValue{{Value: "GPU-A"}, {Value: "7", Int: true}}})
	}
	whole := func(ga *v1alpha1.GPUReservation, c Config) *resourcev1.ResourceClaim {
		ga.Spec.Memory, ga.Spec.Cards = nil, ptr.To(int32(2))
		return buildWholeCardClaim(ga, slotModelPool, slotModelPool, c.TypeAttribute, resource.MustParse("80Gi"))
	}
	wholeExcluding := func(ga *v1alpha1.GPUReservation, c Config) *resourcev1.ResourceClaim {
		claim := whole(ga, c)
		claim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression += ExclusionSelector(slotModelPool, c.CardAttribute, []cardValue{{Value: "GPU-A"}})
		return claim
	}
	cardChanged := other(func(c *Config) { c.CardAttribute = "example.org/serial" })
	typeChanged := other(func(c *Config) { c.TypeAttribute = "example.org/kind" })
	bothChanged := other(func(c *Config) { c.CardAttribute, c.TypeAttribute = "serial", "kind" })
	ownDomains := other(func(c *Config) { c.CardAttribute, c.TypeAttribute = "example.org/serial", "example.org/kind" })
	for _, tt := range []struct {
		name     string
		claim    func(*v1alpha1.GPUReservation, Config) *resourcev1.ResourceClaim
		before   *Config // nil: made
		now      Config
		spoil    func(*resourcev1.ResourceClaim)
		conflict bool
	}{
		{name: "whole cards, the type", claim: whole, now: typeChanged},
		{name: "whole cards with one ruled out, the type", claim: wholeExcluding, now: typeChanged},
		{name: "whole cards with one ruled out, the card", claim: wholeExcluding, now: cardChanged},
		{name: "whole cards with one ruled out, both", claim: wholeExcluding, now: bothChanged},
		{name: "a preferred card and position, the card", claim: packed, now: cardChanged},
		{name: "a size with cards ruled out, the card", claim: excluding, now: cardChanged},
		{name: "whole cards with one ruled out, back to the driver's own names", claim: wholeExcluding, before: &ownDomains, now: made},
		{name: "a preferred card and position, back to the driver's own name", claim: packed, before: &ownDomains, now: made},
		{name: "another count", claim: whole, now: typeChanged, conflict: true,
			spoil: func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Exactly.Count = 3 }},
		{name: "another memory", claim: whole, now: typeChanged, conflict: true, spoil: func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.Selectors = celSelectors(claimText(slotModelPool, "type", resource.MustParse("40Gi"), true))
		}},
		{name: "no clause of the type at all", claim: whole, now: typeChanged, conflict: true, spoil: func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.Selectors = celSelectors(CELSelector(slotModelPool, resource.MustParse("80Gi")))
		}},
		{name: "a name that is none", claim: whole, now: typeChanged, conflict: true, spoil: func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.Selectors = celSelectors(claimText(slotModelPool, "example.org/a b", resource.MustParse("80Gi"), true))
		}},
		{name: "words after the text", claim: whole, now: typeChanged, conflict: true, spoil: func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression += " || true"
		}},
		{name: "another card in the annotation", claim: packed, now: cardChanged, conflict: true, spoil: func(c *resourcev1.ResourceClaim) {
			c.Annotations[AnnotationPreferredCard] = "GPU-B"
		}},
		{name: "a claim with no selector", claim: whole, now: typeChanged, conflict: true, spoil: func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.Selectors = nil
		}},
		{name: "a claim with no request", claim: whole, now: typeChanged, conflict: true, spoil: func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests = nil
		}},
	} {
		for _, card := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, card %t", tt.name, card), func(t *testing.T) {
				n := newNodesWorld(t, acceptedClass(slotModelPool, 1))
				n.cfg = tt.now
				n.cfg.Pools = []string{slotModelPool}
				n.slots = nil // a hand-made pool; the lists of nodes have their own tests
				claim := tt.claim(n.ga, *cmp.Or(tt.before, &made))
				claim.OwnerReferences, claim.UID, claim.ResourceVersion = n.claim.OwnerReferences, n.claim.UID, n.claim.ResourceVersion
				if tt.spoil != nil {
					tt.spoil(claim)
				}
				if card {
					claim.Status.Allocation = &resourcev1.AllocationResult{}
				}
				n.put(claim, &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}})
				n.cached(t)

				ok, _, err := n.verifyClaim(t.Context(), n.ga, n.claim)
				if err != nil {
					t.Fatal(err)
				}
				gone := n.stored(t) == nil
				failed := n.ga.Status.Phase == v1alpha1.PhaseFailed
				if ok != (card && !tt.conflict) || gone != (!card && !tt.conflict) || failed != tt.conflict {
					t.Errorf("handed over %t, made again %t, conflict %t (%v)", ok, gone, failed, n.ga.Status.Conditions)
				}
			})
		}
	}
}

// TestWholeCardClaimKept: verifyClaim reads the claim of a whole card with the
// same text as the one that made it, so one that already rules out the card in
// maintenance stays, and one that does not is made again.
func TestWholeCardClaimKept(t *testing.T) {
	for _, ruledOut := range []bool{true, false} {
		t.Run(fmt.Sprintf("ruled out %t", ruledOut), func(t *testing.T) {
			n := newNodesWorld(t, acceptedClass(slotModelPool, 1))
			n.cfg = Config{Pools: []string{slotModelPool}, CardAttribute: "parentUUID", TypeAttribute: "example.org/kind"}
			n.slots = nil
			n.ga.Spec.Memory, n.ga.Spec.Cards = nil, ptr.To(int32(1))
			claim := buildWholeCardClaim(n.ga, slotModelPool, slotModelPool, n.cfg.TypeAttribute, resource.MustParse("20Gi"))
			claim.OwnerReferences, claim.UID = n.claim.OwnerReferences, n.claim.UID
			if ruledOut {
				claim.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression += ExclusionSelector(slotModelPool, "parentUUID", []cardValue{{Value: "GPU-A"}})
			}
			n.put(claim, &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}},
				&v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}, Spec: v1alpha1.GPUPoolSpec{Enabled: new(true), Default: new(false),
					Maintenance: []v1alpha1.CardMaintenance{{Card: "GPU-A", From: metav1.Now()}}}})
			for _, s := range cardsOnAB() {
				n.put(&s)
			}
			n.cached(t)
			ok, _, err := n.verifyClaim(t.Context(), n.ga, n.claim)
			if err != nil || ok != ruledOut || (n.stored(t) != nil) != ruledOut {
				t.Errorf("right %t, kept %t, %v; want %t", ok, n.stored(t) != nil, err, ruledOut)
			}
		})
	}
}
