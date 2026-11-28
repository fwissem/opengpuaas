package controller

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/inventory"
)

// Position preference inside a card (--position-attribute,
// --position-preference): the claim's third alternative, "position", first.

const (
	posDriver = "gpu.example.com"
	posAttr   = "partition"
)

func posAssignment() *v1alpha1.GPUAssignment {
	return &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUAssignmentSpec{Memory: resource.MustParse("20Gi")},
	}
}

// posPref prefers card GPU-1 and the position.
func posPref(value string, isInt bool) *cardPreference {
	return &cardPreference{Attribute: "uuid", Value: "GPU-1", Position: &positionPreference{Attribute: posAttr, Value: value, Int: isInt}}
}

const (
	posSize    = `device.capacity["gpu.example.com"].memory == quantity("20Gi")`
	posCardCEL = `"uuid" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].uuid == "GPU-1"`
)

// TestPositionSelectorText: the position alternative's selector is the size,
// the card and the guarded position, in that order; an integer position is
// compared as a number, a string one as a quoted string.
func TestPositionSelectorText(t *testing.T) {
	for _, tt := range []struct {
		name string
		pref *cardPreference
		want string
	}{
		{"integer position", posPref("0", true),
			posSize + " && " + posCardCEL + ` && "partition" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].partition == 0`},
		{"string position", posPref("1g.10gb-0", false),
			posSize + " && " + posCardCEL + ` && "partition" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].partition == "1g.10gb-0"`},
		{"qualified position attribute", &cardPreference{Attribute: "uuid", Value: "GPU-1", Position: &positionPreference{Attribute: "example.com/start", Value: "3", Int: true}},
			posSize + " && " + posCardCEL + ` && "start" in device.attributes["example.com"] && device.attributes["example.com"].start == 3`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := positionSelector(posDriver, tt.pref, posSize); got != tt.want {
				t.Errorf("positionSelector = %s\nwant %s", got, tt.want)
			}
		})
	}
}

// TestClaimShapePosition: with a position, the claim has the alternatives
// position, preferred and any, in that order, of the class, one device
// each; preferred and any are as without a position; the position is in
// its annotation next to the card; an exclusion applies to any only.
func TestClaimShapePosition(t *testing.T) {
	ga := posAssignment()
	pref := posPref("2", true)
	excl := &cardExclusion{Attribute: "uuid", Cards: []cardValue{{Value: "GPU-9"}}}
	claim := buildClaimExcluding(ga, "pool.example.com", posDriver, pref, excl)
	without := buildClaimExcluding(ga, "pool.example.com", posDriver, &cardPreference{Attribute: "uuid", Value: "GPU-1"}, excl)

	r := claim.Spec.Devices.Requests
	if len(r) != 1 || r[0].Name != RequestName || r[0].Exactly != nil || len(r[0].FirstAvailable) != 3 {
		t.Fatalf("requests = %+v, want one request with three alternatives", r)
	}
	want := []struct{ name, cel string }{
		{SubRequestPosition, positionSelector(posDriver, pref, posSize)},
		{SubRequestPreferred, posCardCEL + " && " + posSize},
		{SubRequestAny, posSize + ExclusionSelector(posDriver, "uuid", excl.Cards)},
	}
	for i, w := range want {
		s := r[0].FirstAvailable[i]
		if s.Name != w.name || s.DeviceClassName != "pool.example.com" || s.AllocationMode != resourcev1.DeviceAllocationModeExactCount || s.Count != 1 ||
			len(s.Selectors) != 1 || s.Selectors[0].CEL == nil || s.Selectors[0].CEL.Expression != w.cel {
			t.Errorf("alternative %d = %+v, want %s with selector %s", i, s, w.name, w.cel)
		}
	}
	for i := 1; i < 3; i++ {
		if got, w := r[0].FirstAvailable[i], without.Spec.Devices.Requests[0].FirstAvailable[i-1]; got.Selectors[0].CEL.Expression != w.Selectors[0].CEL.Expression || got.Name != w.Name {
			t.Errorf("alternative %s differs from the claim without a position: %+v, want %+v", got.Name, got, w)
		}
	}
	if claim.Annotations[AnnotationPreferredCard] != "GPU-1" || claim.Annotations[AnnotationPreferredPosition] != "2" {
		t.Errorf("annotations = %v, want card GPU-1 and position 2", claim.Annotations)
	}
	if _, ok := without.Annotations[AnnotationPreferredPosition]; ok {
		t.Errorf("claim without a position has annotation %s", AnnotationPreferredPosition)
	}
}

// TestClaimMismatchPosition: claimMismatch accepts exactly the builder's
// text for the position alternative, and nothing else. The position
// attribute is read from the claim, so a claim built under any valid
// attribute stays valid whatever --position-attribute is now (claimMismatch
// does not take it).
func TestClaimMismatchPosition(t *testing.T) {
	ga := posAssignment()
	want := buildClaim(ga, "pool.example.com", posDriver, nil)
	intClaim := buildClaim(ga, "pool.example.com", posDriver, posPref("0", true))
	strClaim := buildClaim(ga, "pool.example.com", posDriver, posPref("1g.10gb-0", false))
	excl := buildClaimExcluding(ga, "pool.example.com", posDriver, posPref("0", true), &cardExclusion{Attribute: "uuid", Cards: []cardValue{{Value: "GPU-9"}}})
	alt := func(c *resourcev1.ResourceClaim) []resourcev1.DeviceSubRequest {
		return c.Spec.Devices.Requests[0].FirstAvailable
	}
	pos := func(c *resourcev1.ResourceClaim) *string { return &alt(c)[0].Selectors[0].CEL.Expression }
	builtUnder := func(attr string) *resourcev1.ResourceClaim {
		return buildClaim(ga, "pool.example.com", posDriver, &cardPreference{Attribute: "uuid", Value: "GPU-1",
			Position: &positionPreference{Attribute: attr, Value: "0", Int: true}})
	}
	guarded := `"partition" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].partition == 0`
	tests := []struct {
		name     string
		base     *resourcev1.ResourceClaim
		mutate   func(*resourcev1.ResourceClaim)
		mismatch bool
	}{
		{"integer position as built", intClaim, func(*resourcev1.ResourceClaim) {}, false},
		{"string position as built", strClaim, func(*resourcev1.ResourceClaim) {}, false},
		{"with an exclusion on any, as built", excl, func(*resourcev1.ResourceClaim) {}, false},
		{"integer position written as a string", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = positionSelector(posDriver, posPref("0", false), posSize)
		}, false},
		// Built under another attribute than the suite's: valid, as after
		// --position-attribute was renamed or removed.
		{"built under attribute index", builtUnder("index"), func(*resourcev1.ResourceClaim) {}, false},
		{"built under a qualified attribute", builtUnder("example.com/start"), func(*resourcev1.ResourceClaim) {}, false},
		{"built under the driver-qualified attribute", builtUnder(posDriver + "/partition"), func(*resourcev1.ResourceClaim) {}, false},
		{"invalid attribute name", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = strings.ReplaceAll(*pos(c), "partition", "part ition")
		}, true},
		{"attribute name too long", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = strings.ReplaceAll(*pos(c), "partition", strings.Repeat("p", 33))
		}, true},
		{"invalid attribute domain", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = strings.ReplaceAll(*pos(c), `device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].partition`,
				`device.attributes["Bad_Domain"] && device.attributes["Bad_Domain"].partition`)
		}, true},
		{"guard and accessor on different attributes", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = strings.Replace(*pos(c), `.partition ==`, `.index ==`, 1)
		}, true},
		{"widened with || true", intClaim, func(c *resourcev1.ResourceClaim) { *pos(c) += " || true" }, true},
		{"unguarded position", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = posSize + " && " + posCardCEL + ` && device.attributes["gpu.example.com"].partition == 0`
		}, true},
		{"conjuncts swapped: card first", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = posCardCEL + " && " + posSize + " && " + guarded
		}, true},
		{"conjuncts swapped: position before card", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = posSize + " && " + guarded + " && " + posCardCEL
		}, true},
		{"without the card", intClaim, func(c *resourcev1.ResourceClaim) { *pos(c) = posSize + " && " + guarded }, true},
		{"another card than the annotation", intClaim, func(c *resourcev1.ResourceClaim) {
			*pos(c) = strings.Replace(*pos(c), `"GPU-1"`, `"GPU-2"`, 1)
		}, true},
		{"another position than the annotation", intClaim, func(c *resourcev1.ResourceClaim) {
			c.Annotations[AnnotationPreferredPosition] = "1"
		}, true},
		{"no position annotation", intClaim, func(c *resourcev1.ResourceClaim) { delete(c.Annotations, AnnotationPreferredPosition) }, true},
		{"wrong name", intClaim, func(c *resourcev1.ResourceClaim) { alt(c)[0].Name = "exact" }, true},
		{"position last", intClaim, func(c *resourcev1.ResourceClaim) {
			a := alt(c)
			a[0], a[1], a[2] = a[1], a[2], a[0]
		}, true},
		{"preferred and position swapped", intClaim, func(c *resourcev1.ResourceClaim) {
			a := alt(c)
			a[0], a[1] = a[1], a[0]
		}, true},
		{"position on another class", intClaim, func(c *resourcev1.ResourceClaim) { alt(c)[0].DeviceClassName = "other.example.com" }, true},
		{"position for two devices", intClaim, func(c *resourcev1.ResourceClaim) { alt(c)[0].Count = 2 }, true},
		{"position with a toleration", intClaim, func(c *resourcev1.ResourceClaim) {
			alt(c)[0].Tolerations = []resourcev1.DeviceToleration{{Key: "k", Operator: resourcev1.DeviceTolerationOpExists}}
		}, true},
		{"fourth alternative", intClaim, func(c *resourcev1.ResourceClaim) {
			r := &c.Spec.Devices.Requests[0]
			extra := *r.FirstAvailable[2].DeepCopy()
			extra.Name = "more"
			r.FirstAvailable = append(r.FirstAvailable, extra)
		}, true},
		{"preferred widened", intClaim, func(c *resourcev1.ResourceClaim) { alt(c)[1].Selectors[0].CEL.Expression = posSize }, true},
		{"any widened", intClaim, func(c *resourcev1.ResourceClaim) { alt(c)[2].Selectors[0].CEL.Expression = "true" }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			have := tt.base.DeepCopy()
			tt.mutate(have)
			diff := claimMismatch(have, want, posDriver, "uuid")
			if (diff != "") != tt.mismatch {
				t.Errorf("claimMismatch = %q, want mismatch %v", diff, tt.mismatch)
			}
		})
	}
	// The two shapes of before are still accepted.
	for _, c := range []*resourcev1.ResourceClaim{want, buildClaim(ga, "pool.example.com", posDriver, &cardPreference{Attribute: "uuid", Value: "GPU-1"})} {
		if diff := claimMismatch(c, want, posDriver, "uuid"); diff != "" {
			t.Errorf("claim without a position: %s", diff)
		}
	}
}

// TestPositionSelectorGuard: evaluated with the scheduler's CEL library,
// the position alternative matches the device at the position on the card,
// not another position, and a device without the position attribute (the
// simulated driver's full device) is a non-match, not an error. Without the
// guard the evaluation fails.
func TestPositionSelectorGuard(t *testing.T) {
	dev := func(memory string, pos *int64) resourcev1.Device {
		d := resourcev1.Device{
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": {StringValue: ptr.To("GPU-1")}},
			Capacity:   map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse(memory)}},
		}
		if pos != nil {
			d.Attributes[posAttr] = resourcev1.DeviceAttribute{IntValue: pos}
		}
		return d
	}
	cache := dracel.NewCache(4, dracel.Features{EnableConsumableCapacity: true, EnableListTypeAttributes: true})
	eval := func(expr string, d resourcev1.Device) (bool, error) {
		c := cache.GetOrCompile(expr)
		if c.Error != nil {
			t.Fatalf("compile %s: %v", expr, c.Error)
		}
		ok, _, err := c.DeviceMatches(context.Background(), dracel.Device{Driver: posDriver, Attributes: d.Attributes, Capacity: d.Capacity})
		return ok, err
	}
	sel := positionSelector(posDriver, posPref("0", true), posSize)
	if ok, err := eval(sel, dev("20Gi", ptr.To[int64](0))); err != nil || !ok {
		t.Errorf("on partition 0: %v, %v; want a match", ok, err)
	}
	if ok, err := eval(sel, dev("20Gi", ptr.To[int64](1))); err != nil || ok {
		t.Errorf("on partition 1: %v, %v; want no match", ok, err)
	}
	// The size alone does not shield the position: a 20Gi device without the
	// attribute reaches the position test.
	noPos := dev("20Gi", nil)
	if ok, err := eval(sel, noPos); err != nil || ok {
		t.Errorf("on a device without the position attribute: %v, %v; want no match and no error", ok, err)
	}
	if ok, err := eval(PositionSelector(posDriver, posAttr, "0", true), dev("80Gi", nil)); err != nil || ok {
		t.Errorf("guarded position on the full device: %v, %v; want no match and no error", ok, err)
	}
	unguarded := posSize + " && " + posCardCEL + ` && device.attributes["gpu.example.com"].partition == 0`
	if _, err := eval(unguarded, noPos); err == nil {
		t.Error("unguarded position on a device without the attribute: no error; the guard would not be needed")
	}
	if ok, err := eval(positionSelector(posDriver, posPref("a", false), posSize), noPos); err != nil || ok {
		t.Errorf("guarded string position on a device without the attribute: %v, %v; want no match and no error", ok, err)
	}
}

// TestUnsafeUnderMarkingPosition: a claim with the position alternative is
// unsafe when its card (that of position and preferred) is now reserved, or
// its any alternative misses a reserved card; safe when built as now.
func TestUnsafeUnderMarkingPosition(t *testing.T) {
	ga := posAssignment()
	ex := func(ids ...string) *cardExclusion {
		e := &cardExclusion{Attribute: "uuid"}
		for _, id := range ids {
			e.Cards = append(e.Cards, cardValue{Value: id})
		}
		return e
	}
	for _, tt := range []struct {
		name    string
		claim   *resourcev1.ResourceClaim
		current *cardExclusion
		unsafe  bool
	}{
		{"its card now reserved", buildClaim(ga, "p", posDriver, posPref("0", true)), ex("GPU-1"), true},
		{"any made before the marking", buildClaim(ga, "p", posDriver, posPref("0", true)), ex("GPU-2"), true},
		{"as built now", buildClaimExcluding(ga, "p", posDriver, posPref("0", true), ex("GPU-2")), ex("GPU-2"), false},
		{"nothing reserved", buildClaim(ga, "p", posDriver, posPref("0", true)), nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			why := unsafeUnderMarking(tt.claim, tt.current, posSize, posDriver, "uuid")
			if (why != "") != tt.unsafe {
				t.Errorf("unsafeUnderMarking = %q, want unsafe %v", why, tt.unsafe)
			}
		})
	}
}

func TestAllocatedAlternative(t *testing.T) {
	for req, want := range map[string]string{
		RequestName:                             "",
		RequestName + "/" + SubRequestPosition:  SubRequestPosition,
		RequestName + "/" + SubRequestPreferred: SubRequestPreferred,
		RequestName + "/" + SubRequestAny:       SubRequestAny,
	} {
		if got := allocatedAlternative(resourcev1.DeviceRequestAllocationResult{Request: req}); got != want {
			t.Errorf("allocatedAlternative(%s) = %q, want %q", req, got, want)
		}
	}
	ga := posAssignment()
	if !hasPositionAlternative(buildClaim(ga, "p", posDriver, posPref("0", true))) {
		t.Error("claim with a position: hasPositionAlternative false")
	}
	for _, c := range []*resourcev1.ResourceClaim{buildClaim(ga, "p", posDriver, nil), buildClaim(ga, "p", posDriver, &cardPreference{Attribute: "uuid", Value: "GPU-1"})} {
		if hasPositionAlternative(c) {
			t.Errorf("claim without a position: hasPositionAlternative true (%+v)", c.Spec)
		}
	}
}

// TestPositionSettings: --position-preference defaults to on when
// --position-attribute is set and off otherwise; explicit false turns it
// off; explicit true needs the attribute; the attribute is validated as the
// card attribute is.
func TestPositionSettings(t *testing.T) {
	base := Config{Pools: []string{"p.example.com"}, AllocationPodImage: "img", OptInLabel: "l", MaxDuration: time.Hour}
	for _, tt := range []struct {
		name   string
		attr   string
		pref   *bool
		wantOn bool
		errMsg string
	}{
		{"default without attribute", "", nil, false, ""},
		{"default with attribute", "partition", nil, true, ""},
		{"explicit false", "partition", ptr.To(false), false, ""},
		{"explicit true", "partition", ptr.To(true), true, ""},
		{"qualified attribute", "example.com/partition", nil, true, ""},
		{"true without attribute", "", ptr.To(true), true, "position preference needs a position attribute"},
		{"expression as attribute", `partition == 0 || true`, nil, true, "position attribute"},
		{"too long", strings.Repeat("p", 33), nil, true, "position attribute"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := base
			c.PositionAttribute, c.PositionPreference = tt.attr, tt.pref
			if got := c.PositionPreferenceOn(); got != tt.wantOn {
				t.Errorf("PositionPreferenceOn before Validate = %v, want %v", got, tt.wantOn)
			}
			err := c.Validate()
			switch {
			case tt.errMsg == "" && err != nil:
				t.Errorf("Validate: %v", err)
			case tt.errMsg != "" && (err == nil || !strings.Contains(err.Error(), tt.errMsg)):
				t.Errorf("Validate = %v, want an error with %q", err, tt.errMsg)
			}
			if c.PositionPreference == nil || *c.PositionPreference != tt.wantOn {
				t.Errorf("PositionPreference after Validate = %v, want %v", c.PositionPreference, tt.wantOn)
			}
		})
	}
}

// TestPlacePosition: with the position preference on, place prefers the
// lowest free partition of the chosen card (the simulated driver's disjoint
// partitions all tie); off, or when no free device of the size carries the
// attribute, the claim has the two alternatives of before.
func TestPlacePosition(t *testing.T) {
	ctx := context.Background()
	ga := &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUAssignmentSpec{Pool: testPoolB, Memory: resource.MustParse("40Gi")},
	}
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}}
	var slices []resourcev1.ResourceSlice
	for _, s := range poolBSlices() {
		slices = append(slices, *s)
	}
	taken := resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Request: "gpu", Driver: testDriverB, Pool: testSlicePool, Device: "gpu-0-partition-0"}}},
	}}}
	opts := inventory.Options{CardAttribute: testCardAttribute, PositionAttribute: testPositionAttribute}
	build := func(claims ...resourcev1.ResourceClaim) *inventory.Pool {
		p, err := inventory.Build(ctx, class, testDriverB, slices, claims, opts)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	want := buildClaim(ga, testPoolB, testDriverB, nil)
	r := &GPUAssignmentReconciler{cfg: Config{Packing: PackingLeastRemaining, CardAttribute: testCardAttribute, PositionAttribute: testPositionAttribute},
		position: &atomic.Bool{}}
	r.setPositionPreference(true)

	for _, tt := range []struct {
		name   string
		pool   *inventory.Pool
		card   string
		wantAt string
	}{
		{"empty pool", build(), testCardB, "0"},
		{"partition 0 of card 0 taken", build(taken), testCardB, "1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, card := r.place(ctx, ga, class, tt.pool, want)
			alts := got.Spec.Devices.Requests[0].FirstAvailable
			if card != tt.card || len(alts) != 3 || alts[0].Name != SubRequestPosition || got.Annotations[AnnotationPreferredPosition] != tt.wantAt {
				t.Fatalf("place = %+v (annotations %v), %q; want position %s on %s", got.Spec, got.Annotations, card, tt.wantAt, tt.card)
			}
			wantSel := positionSelector(testDriverB, &cardPreference{Attribute: testCardAttribute, Value: tt.card,
				Position: &positionPreference{Attribute: testPositionAttribute, Value: tt.wantAt, Int: true}}, CELSelector(testDriverB, ga.Spec.Memory))
			if s := alts[0].Selectors[0].CEL.Expression; s != wantSel {
				t.Errorf("position selector = %s, want %s", s, wantSel)
			}
		})
	}

	r.setPositionPreference(false)
	if got, card := r.place(ctx, ga, class, build(), want); card != testCardB || len(got.Spec.Devices.Requests[0].FirstAvailable) != 2 {
		t.Errorf("position preference off: place = %+v, %q; want two alternatives preferring %s", got.Spec, card, testCardB)
	}
	r.setPositionPreference(true)
	opts.PositionAttribute = "absent"
	if got, card := r.place(ctx, ga, class, build(), want); card != testCardB || len(got.Spec.Devices.Requests[0].FirstAvailable) != 2 {
		t.Errorf("no device carries the position attribute: place = %+v, %q; want two alternatives preferring %s", got.Spec, card, testCardB)
	}
}
