package controller

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/inventory"
)

func TestParseCardList(t *testing.T) {
	for in, want := range map[string][]string{
		"":                        nil,
		" , ,":                    nil,
		"GPU-1":                   {"GPU-1"},
		" GPU-2 , GPU-1,GPU-2 ,,": {"GPU-1", "GPU-2"},
	} {
		if got := parseCardList(in); !slices.Equal(got, want) {
			t.Errorf("parseCardList(%q) = %q, want %q", in, got, want)
		}
	}
	data := map[string]string{
		"fullCardOnly.pool-a":     "GPU-A-1, GPU-A-0",
		"fullCardOnly.pool-b":     " ",
		"fullCardOnly.not-a-pool": "GPU-X",
		"sizes.pool-a":            "20Gi,80Gi",
	}
	got := fullCardOnlyFrom(data, []string{"pool-a", "pool-b"})
	if len(got) != 1 || !slices.Equal(got["pool-a"], []string{"GPU-A-0", "GPU-A-1"}) {
		t.Errorf("fullCardOnlyFrom = %v, want pool-a: GPU-A-0, GPU-A-1 only (pool-b empty, unknown pool ignored)", got)
	}
	if cardSet(nil) != nil {
		t.Error("cardSet(nil) is not nil")
	}
}

// TestExclusionSelector checks the text of the exclusion with zero, one and
// several cards, integer and quoted values, and that the scheduler's CEL
// library evaluates it as meant: excluded cards and only they are ruled
// out, a device without the attribute stays selectable.
func TestExclusionSelector(t *testing.T) {
	const driver = "gpu.example.com"
	size := CELSelector(driver, resource.MustParse("20Gi"))
	guard := `"uuid" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].uuid`
	tests := []struct {
		name  string
		attr  string
		cards []cardValue
		want  string
	}{
		{"none", "uuid", nil, ""},
		{"one", "uuid", []cardValue{{Value: "GPU-1"}}, ` && !(` + guard + ` in ["GPU-1"])`},
		{"several, sorted and deduplicated", "uuid", []cardValue{{Value: "GPU-3"}, {Value: "GPU-1"}, {Value: "GPU-3"}},
			` && !(` + guard + ` in ["GPU-1", "GPU-3"])`},
		{"integers", "index", []cardValue{{Value: "7", Int: true}, {Value: "3", Int: true}},
			` && !("index" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].index in [3, 7])`},
		{"qualified and quoted", "example.com/parent", []cardValue{{Value: `x"y`}},
			` && !("parent" in device.attributes["example.com"] && device.attributes["example.com"].parent in ["x\"y"])`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExclusionSelector(driver, tt.attr, tt.cards)
			if got != tt.want {
				t.Errorf("ExclusionSelector = %s, want %s", got, tt.want)
			}
			if got != "" && !isExclusionOf(size+got, size, driver, tt.attr) {
				t.Errorf("isExclusionOf does not accept its own text %s", got)
			}
		})
	}

	expr := size + ExclusionSelector(driver, "uuid", []cardValue{{Value: "GPU-1"}, {Value: "GPU-2"}})
	cache := dracel.NewCache(4, dracel.Features{EnableConsumableCapacity: true, EnableListTypeAttributes: true})
	c := cache.GetOrCompile(expr)
	if c.Error != nil {
		t.Fatalf("compile %s: %v", expr, c.Error)
	}
	dev := func(card *string, mem string) dracel.Device {
		d := dracel.Device{Driver: driver, Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse(mem)}}}
		if card != nil {
			d.Attributes = map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": {StringValue: card}}
		}
		return d
	}
	for _, tt := range []struct {
		name string
		dev  dracel.Device
		want bool
	}{
		{"excluded card", dev(ptr.To("GPU-1"), "20Gi"), false},
		{"other excluded card", dev(ptr.To("GPU-2"), "20Gi"), false},
		{"card not excluded", dev(ptr.To("GPU-0"), "20Gi"), true},
		{"card not excluded, other size", dev(ptr.To("GPU-0"), "80Gi"), false},
		{"device without the attribute", dev(nil, "20Gi"), true},
	} {
		ok, _, err := c.DeviceMatches(context.Background(), tt.dev)
		if err != nil || ok != tt.want {
			t.Errorf("%s: match %v, error %v; want %v and no error", tt.name, ok, err, tt.want)
		}
	}
}

// TestClaimWithExclusion: the exact request and "any" carry the exclusion,
// "preferred" does not, and without excluded cards the claim is the same as
// buildClaim's.
func TestClaimWithExclusion(t *testing.T) {
	ga := &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUAssignmentSpec{Memory: resource.MustParse("20Gi")},
	}
	const driver = "gpu.example.com"
	size := CELSelector(driver, ga.Spec.Memory)
	excl := &cardExclusion{Attribute: "uuid", Cards: []cardValue{{Value: "GPU-9"}}}
	tail := ExclusionSelector(driver, "uuid", excl.Cards)
	pref := &cardPreference{Attribute: "uuid", Value: "GPU-1"}

	exact := buildClaimExcluding(ga, "pool.example.com", driver, nil, excl)
	if got := exact.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression; got != size+tail {
		t.Errorf("exact selector = %s, want %s", got, size+tail)
	}
	packed := buildClaimExcluding(ga, "pool.example.com", driver, pref, excl)
	alts := packed.Spec.Devices.Requests[0].FirstAvailable
	if got := alts[0].Selectors[0].CEL.Expression; got != preferredSelector(driver, pref, size) {
		t.Errorf("preferred selector = %s, want it without the exclusion", got)
	}
	if got := alts[1].Selectors[0].CEL.Expression; got != size+tail {
		t.Errorf("any selector = %s, want %s", got, size+tail)
	}

	for _, p := range []*cardPreference{nil, pref} {
		a, b := buildClaim(ga, "pool.example.com", driver, p), buildClaimExcluding(ga, "pool.example.com", driver, p, &cardExclusion{Attribute: "uuid"})
		if !reflect.DeepEqual(a, b) {
			t.Errorf("an empty exclusion changes the claim: %+v vs %+v", a.Spec, b.Spec)
		}
	}
}

// TestClaimMismatchExclusion: claimMismatch accepts the exact request or
// "any" with an exclusion in the form the controller builds, whatever cards
// it lists (the marking may have changed since the claim was made), and
// rejects any other text.
func TestClaimMismatchExclusion(t *testing.T) {
	ga := &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUAssignmentSpec{Memory: resource.MustParse("20Gi")},
	}
	const driver, attr = "gpu.example.com", "uuid"
	want := buildClaim(ga, "pool.example.com", driver, nil)
	size := CELSelector(driver, ga.Spec.Memory)
	guard := cardAttributeRef(driver, attr)
	one := &cardExclusion{Attribute: attr, Cards: []cardValue{{Value: "GPU-1"}}}
	two := &cardExclusion{Attribute: attr, Cards: []cardValue{{Value: "GPU-2"}, {Value: "GPU-3"}}}
	ints := &cardExclusion{Attribute: attr, Cards: []cardValue{{Value: "3", Int: true}, {Value: "12", Int: true}}}
	pref := &cardPreference{Attribute: attr, Value: "GPU-0"}
	exactSel := func(c *resourcev1.ResourceClaim) *string {
		return &c.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression
	}
	anySel := func(c *resourcev1.ResourceClaim) *string {
		return &c.Spec.Devices.Requests[0].FirstAvailable[1].Selectors[0].CEL.Expression
	}
	set := func(sel func(*resourcev1.ResourceClaim) *string, v string) func(*resourcev1.ResourceClaim) {
		return func(c *resourcev1.ResourceClaim) { *sel(c) = v }
	}
	tests := []struct {
		name     string
		base     *resourcev1.ResourceClaim
		mutate   func(*resourcev1.ResourceClaim)
		mismatch bool
	}{
		{"exact with one card, as built", buildClaimExcluding(ga, "pool.example.com", driver, nil, one), nil, false},
		{"exact with integer cards, as built", buildClaimExcluding(ga, "pool.example.com", driver, nil, ints), nil, false},
		{"packed with one card, as built", buildClaimExcluding(ga, "pool.example.com", driver, pref, one), nil, false},
		{"packed with two cards, as built", buildClaimExcluding(ga, "pool.example.com", driver, pref, two), nil, false},
		{"packed without exclusion, now that cards are reserved", buildClaim(ga, "pool.example.com", driver, pref), nil, false},
		{"exclusion of another list (marking changed)", buildClaimExcluding(ga, "pool.example.com", driver, pref, one),
			set(anySel, size+ExclusionSelector(driver, attr, two.Cards)), false},
		{"unsorted list", buildClaimExcluding(ga, "pool.example.com", driver, pref, two),
			set(anySel, size+` && !(`+guard+` in ["GPU-3", "GPU-2"])`), true},
		{"duplicate", buildClaimExcluding(ga, "pool.example.com", driver, pref, one),
			set(anySel, size+` && !(`+guard+` in ["GPU-1", "GPU-1"])`), true},
		{"empty list", buildClaimExcluding(ga, "pool.example.com", driver, pref, one),
			set(anySel, size+` && !(`+guard+` in [])`), true},
		{"other spacing", buildClaimExcluding(ga, "pool.example.com", driver, pref, two),
			set(anySel, size+` && !(`+guard+` in ["GPU-2","GPU-3"])`), true},
		{"not negated", buildClaimExcluding(ga, "pool.example.com", driver, pref, one),
			set(anySel, size+` && (`+guard+` in ["GPU-1"])`), true},
		{"without the guard", buildClaimExcluding(ga, "pool.example.com", driver, pref, one),
			set(anySel, size+` && !(device.attributes["gpu.example.com"].uuid in ["GPU-1"])`), true},
		{"other attribute", buildClaimExcluding(ga, "pool.example.com", driver, pref, one),
			set(anySel, size+ExclusionSelector(driver, "index", one.Cards)), true},
		{"widened with or", buildClaimExcluding(ga, "pool.example.com", driver, pref, one),
			set(anySel, size+` && !(`+guard+` in ["GPU-1"]) || true`), true},
		{"injected after a literal", buildClaimExcluding(ga, "pool.example.com", driver, pref, one),
			set(anySel, size+` && !(`+guard+` in ["GPU-1"] || true)`), true},
		{"string escaped differently", buildClaimExcluding(ga, "pool.example.com", driver, nil, one),
			set(exactSel, size+` && !(`+guard+` in ["\x47PU-1"])`), true},
		{"integer with a plus sign", buildClaimExcluding(ga, "pool.example.com", driver, nil, ints),
			set(exactSel, size+` && !(`+guard+` in [+3, 12])`), true},
		{"exclusion on preferred", buildClaimExcluding(ga, "pool.example.com", driver, pref, one), func(c *resourcev1.ResourceClaim) {
			s := &c.Spec.Devices.Requests[0].FirstAvailable[0].Selectors[0].CEL.Expression
			*s += ExclusionSelector(driver, attr, one.Cards)
		}, true},
		{"exclusion before the size", buildClaimExcluding(ga, "pool.example.com", driver, nil, one),
			set(exactSel, `!(`+guard+` in ["GPU-1"]) && `+size), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			have := tt.base.DeepCopy()
			if tt.mutate != nil {
				tt.mutate(have)
			}
			diff := claimMismatch(have, want, driver, attr)
			if (diff != "") != tt.mismatch {
				t.Errorf("claimMismatch = %q, want mismatch %v", diff, tt.mismatch)
			}
		})
	}
}

// TestPlaceExcludesReservedCards: place puts the exclusion on the exact
// claim (packing none) and on "any" (packing), prefers no reserved card for
// a smaller size, and keeps want itself when nothing is reserved.
func TestPlaceExcludesReservedCards(t *testing.T) {
	ga := &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUAssignmentSpec{Pool: testPoolB, Memory: resource.MustParse("40Gi")},
	}
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}}
	card := func(id, attr string, reserved bool) inventory.Card {
		free := 2
		if reserved {
			free = 0
		}
		return inventory.Card{
			ID: id, Attribute: attr, FullCardOnly: reserved, FullSize: resource.MustParse("80Gi"),
			Sizes: []inventory.Size{{Memory: resource.MustParse("40Gi"), Total: 2, Free: free, Held: 2 - free}, {Memory: resource.MustParse("80Gi"), Total: 1, Free: 1}},
		}
	}
	pool := &inventory.Pool{Name: testPoolB, Cards: []inventory.Card{card("n/gpu-0", testCardB, false), card("n/gpu-1", testCardB1, true)}}
	want := buildClaim(ga, testPoolB, testDriverB, nil)
	want.OwnerReferences = []metav1.OwnerReference{{Name: "a"}}
	tail := ExclusionSelector(testDriverB, testCardAttribute, []cardValue{{Value: testCardB1}})
	size := CELSelector(testDriverB, ga.Spec.Memory)
	ctx := context.Background()

	off := &GPUAssignmentReconciler{cfg: Config{Packing: PackingNone, CardAttribute: testCardAttribute}}
	got, preferred := off.place(ctx, ga, class, pool, want)
	if preferred != "" || got.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression != size+tail || len(got.OwnerReferences) != 1 {
		t.Errorf("packing none: %+v %q, want the exact claim excluding %s with its owner", got.Spec, preferred, testCardB1)
	}

	on := &GPUAssignmentReconciler{cfg: Config{Packing: PackingLeastRemaining, CardAttribute: testCardAttribute}}
	got, preferred = on.place(ctx, ga, class, pool, want)
	if preferred != testCardB || got.Spec.Devices.Requests[0].FirstAvailable[1].Selectors[0].CEL.Expression != size+tail {
		t.Errorf("packing: %+v %q, want preferring %s, any excluding %s", got.Spec, preferred, testCardB, testCardB1)
	}

	// The full size: the reserved card is preferred and nothing excluded.
	full := ga.DeepCopy()
	full.Spec.Memory = resource.MustParse("80Gi")
	wantFull := buildClaim(full, testPoolB, testDriverB, nil)
	got, preferred = on.place(ctx, full, class, pool, wantFull)
	if preferred != testCardB1 || strings.Contains(got.Spec.Devices.Requests[0].FirstAvailable[1].Selectors[0].CEL.Expression, "!(") {
		t.Errorf("80Gi: %+v %q, want preferring the reserved %s without exclusion", got.Spec, preferred, testCardB1)
	}

	// Nothing reserved: want itself.
	pool.Cards[1] = card("n/gpu-1", testCardB1, false)
	if got, _ := off.place(ctx, ga, class, pool, want); got != want {
		t.Errorf("nothing reserved, packing none: got a new claim, want want itself")
	}
}

func TestNoCapacityMessageReserved(t *testing.T) {
	pool := &inventory.Pool{Name: "p", Sizes: []inventory.Size{
		{Memory: resource.MustParse("40Gi"), Total: 4, Free: 0, Held: 2, HeldCards: 1},
		{Memory: resource.MustParse("20Gi"), Total: 8, Free: 0, Held: 4, HeldCards: 2},
	}}
	for size, want := range map[string]string{
		"40Gi": "no free 40Gi device in pool p (2 of 4 in use, 1 card reserved for whole-card use); the assignment waits for a release",
		"20Gi": "no free 20Gi device in pool p (4 of 8 in use, 2 cards reserved for whole-card use); the assignment waits for a release",
	} {
		if got := noCapacityMessage(pool, resource.MustParse(size)); got != want {
			t.Errorf("noCapacityMessage(%s) = %q, want %q", size, got, want)
		}
	}
}

func TestUnknownAndReservedCards(t *testing.T) {
	pool := &inventory.Pool{Cards: []inventory.Card{{ID: "a", Attribute: "GPU-0"}, {ID: "b", Attribute: "GPU-1", FullCardOnly: true}, {ID: "c"}}}
	if got := unknownCards(pool, []string{"GPU-1", "GPU-404", "c"}); !slices.Equal(got, []string{"GPU-404", "c"}) {
		t.Errorf("unknownCards = %q, want GPU-404 and c (a card without the attribute cannot be named)", got)
	}
	if n := reservedCards(pool); n != 1 {
		t.Errorf("reservedCards = %d, want 1", n)
	}
}
