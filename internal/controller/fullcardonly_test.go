package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// servingClient serves one GPUPool on a Get of its name, and answers the
// other names and every other kind with err.
type servingClient struct {
	client.Client
	pool *v1alpha1.GPUPool
	err  error
}

func (c servingClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if gp, ok := obj.(*v1alpha1.GPUPool); ok && c.pool != nil && key.Name == c.pool.Name {
		*gp = *c.pool
		return nil
	}
	return c.err
}

// TestFullCardOnlyReadsTheGPUPool: the cards reserved for whole-card use are
// the GPUPool's spec.wholeCardOnlyCards, read from the cache. A missing
// GPUPool, or a kind the API server does not serve, reserves none; any other
// read error is returned. The cards in maintenance come from the same read.
func TestFullCardOnlyReadsTheGPUPool(t *testing.T) {
	gvr := v1alpha1.GroupVersion.WithResource("gpupools").GroupResource()
	noKind := &meta.NoKindMatchError{GroupKind: v1alpha1.GroupVersion.WithKind("GPUPool").GroupKind()}
	from := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	pool := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Spec: v1alpha1.GPUPoolSpec{WholeCardOnlyCards: []string{"GPU-1", "GPU-2"},
		Maintenance: []v1alpha1.CardMaintenance{{Card: "GPU-3", From: metav1.NewTime(from)}}}}
	for _, tt := range []struct {
		name string
		c    servingClient
		want map[string]bool
		bad  bool
	}{
		{"cards listed", servingClient{pool: pool}, map[string]bool{"GPU-1": true, "GPU-2": true}, false},
		{"none listed", servingClient{pool: &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}}}, nil, false},
		{"no GPUPool", servingClient{err: apierrors.NewNotFound(gvr, "p")}, nil, false},
		{"kind not served", servingClient{err: noKind}, nil, false},
		{"unreadable", servingClient{err: errors.New("connection refused")}, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &GPUReservationReconciler{client: tt.c}
			got, maint, err := r.cardSettings(context.Background(), "p")
			if (err != nil) != tt.bad || !maps.Equal(got, tt.want) {
				t.Errorf("cardSettings = %v, %v; want %v, error %v", got, err, tt.want, tt.bad)
			}
			if wantMaint := tt.want != nil; (len(maint) == 1 && maint["GPU-3"].Equal(from)) != wantMaint {
				t.Errorf("cardSettings maintenance = %v, want GPU-3 from %v: %v", maint, from, wantMaint)
			}
		})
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
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: sliceOf("20Gi")},
	}
	const driver = "gpu.example.com"
	size := CELSelector(driver, *ga.Spec.Memory)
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
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: sliceOf("20Gi")},
	}
	const driver, attr = "gpu.example.com", "uuid"
	want := buildClaim(ga, "pool.example.com", driver, nil)
	size := CELSelector(driver, *ga.Spec.Memory)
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
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: testPoolB, Memory: sliceOf("40Gi")},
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
	size := CELSelector(testDriverB, *ga.Spec.Memory)
	ctx := context.Background()

	off := &GPUReservationReconciler{cfg: Config{Packing: PackingNone, CardAttribute: testCardAttribute}}
	got, preferred := off.place(ctx, ga, class, pool, want)
	if preferred != "" || got.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression != size+tail || len(got.OwnerReferences) != 1 {
		t.Errorf("packing none: %+v %q, want the exact claim excluding %s with its owner", got.Spec, preferred, testCardB1)
	}

	on := &GPUReservationReconciler{cfg: Config{Packing: PackingLeastRemaining, CardAttribute: testCardAttribute}}
	got, preferred = on.place(ctx, ga, class, pool, want)
	if preferred != testCardB || got.Spec.Devices.Requests[0].FirstAvailable[1].Selectors[0].CEL.Expression != size+tail {
		t.Errorf("packing: %+v %q, want preferring %s, any excluding %s", got.Spec, preferred, testCardB, testCardB1)
	}

	// The full size: the reserved card is preferred and nothing excluded.
	full := ga.DeepCopy()
	full.Spec.Memory = sliceOf("80Gi")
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
		"40Gi": "Pool p is full, contact the administrator. No free 40Gi device in pool p (2 of 4 in use, 1 card reserved for whole-card use); the reservation waits for a release",
		"20Gi": "Pool p is full, contact the administrator. No free 20Gi device in pool p (4 of 8 in use, 2 cards reserved for whole-card use); the reservation waits for a release",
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

// TestIgnoredCards: a listed card the inventory did not reserve (a MIG card
// of a static pool, O6) is ignored; an unknown one is not counted here.
func TestIgnoredCards(t *testing.T) {
	pool := &inventory.Pool{Cards: []inventory.Card{{ID: "a", Attribute: "GPU-0"}, {ID: "b", Attribute: "GPU-1", FullCardOnly: true}}}
	for _, tt := range []struct {
		name string
		id   string
		want []string
	}{
		{name: "a card not reserved is ignored", id: "GPU-0", want: []string{"GPU-0"}},
		{name: "a reserved card is not", id: "GPU-1"},
		{name: "an unknown card is not counted here", id: "GPU-404"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := ignoredCards(pool, []string{tt.id}); !slices.Equal(got, tt.want) {
				t.Errorf("ignoredCards(%s) = %q, want %q", tt.id, got, tt.want)
			}
		})
	}
}

// TestExclusionMixedTypes: string and integer card values (one card with a
// string attribute, another with an integer one, or "3" and 3) go in one
// homogeneous list per type, which the scheduler's CEL library compiles,
// while a single mixed list does not compile. Both cards are excluded.
func TestExclusionMixedTypes(t *testing.T) {
	const driver = "gpu.example.com"
	size := CELSelector(driver, resource.MustParse("20Gi"))
	cards := []cardValue{{Value: "7", Int: true}, {Value: "GPU-1"}, {Value: "3"}, {Value: "3", Int: true}}
	tail := ExclusionSelector(driver, "uuid", cards)
	acc := `device.attributes["gpu.example.com"].uuid`
	guard := `"uuid" in device.attributes["gpu.example.com"]`
	want := ` && !(` + guard + ` && (` + acc + ` in ["3", "GPU-1"] || ` + acc + ` in [3, 7]))`
	if tail != want {
		t.Fatalf("ExclusionSelector = %s, want %s", tail, want)
	}
	got, ok := parseExclusion(size+tail, size, driver, "uuid")
	if !ok || len(got) != 4 {
		t.Errorf("parseExclusion of the mixed form = %v, %v; want the four cards", got, ok)
	}
	for _, bad := range []string{
		// Integers first.
		` && !(` + guard + ` && (` + acc + ` in [3, 7] || ` + acc + ` in ["3", "GPU-1"]))`,
		// One mixed list.
		` && !(` + guard + ` && ` + acc + ` in ["3", "GPU-1", 3, 7])`,
		// Two lists of one type.
		` && !(` + guard + ` && (` + acc + ` in ["3"] || ` + acc + ` in ["GPU-1"]))`,
		// The parenthesised form with a single list.
		` && !(` + guard + ` && (` + acc + ` in ["GPU-1"]))`,
		// Or-ed with something else.
		` && !(` + guard + ` && (` + acc + ` in ["3", "GPU-1"] || ` + acc + ` in [3, 7] || true))`,
	} {
		if isExclusionOf(size+bad, size, driver, "uuid") {
			t.Errorf("isExclusionOf accepts %s", bad)
		}
	}

	cache := dracel.NewCache(4, dracel.Features{EnableConsumableCapacity: true, EnableListTypeAttributes: true})
	if c := cache.GetOrCompile(size + ` && !(` + guard + ` && ` + acc + ` in ["GPU-1", 7])`); c.Error == nil {
		t.Error("a mixed list compiles: the two-list form would not be needed")
	}
	c := cache.GetOrCompile(size + tail)
	if c.Error != nil {
		t.Fatalf("compile %s: %v", size+tail, c.Error)
	}
	capacity := map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("20Gi")}}
	dev := func(attr resourcev1.DeviceAttribute) dracel.Device {
		return dracel.Device{Driver: driver, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"uuid": attr}, Capacity: capacity}
	}
	for _, tt := range []struct {
		name string
		dev  dracel.Device
		want bool
	}{
		{"excluded string card", dev(resourcev1.DeviceAttribute{StringValue: ptr.To("GPU-1")}), false},
		{"excluded string card 3", dev(resourcev1.DeviceAttribute{StringValue: ptr.To("3")}), false},
		{"excluded integer card", dev(resourcev1.DeviceAttribute{IntValue: ptr.To(int64(7))}), false},
		{"excluded integer card 3", dev(resourcev1.DeviceAttribute{IntValue: ptr.To(int64(3))}), false},
		{"string card not excluded", dev(resourcev1.DeviceAttribute{StringValue: ptr.To("GPU-0")}), true},
		{"integer card not excluded", dev(resourcev1.DeviceAttribute{IntValue: ptr.To(int64(4))}), true},
		{"device without the attribute", dracel.Device{Driver: driver, Capacity: capacity}, true},
	} {
		ok, _, err := c.DeviceMatches(context.Background(), tt.dev)
		if err != nil || ok != tt.want {
			t.Errorf("%s: match %v, error %v; want %v and no error", tt.name, ok, err, tt.want)
		}
	}
}

// TestUnsafeUnderMarking: a claim not yet allocated that could land on a
// card the current marking reserves is unsafe; one that excludes as much or
// more is safe.
func TestUnsafeUnderMarking(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: sliceOf("20Gi")},
	}
	const driver, attr = "gpu.example.com", "uuid"
	size := CELSelector(driver, *ga.Spec.Memory)
	ex := func(ids ...string) *cardExclusion {
		e := &cardExclusion{Attribute: attr}
		for _, id := range ids {
			e.Cards = append(e.Cards, cardValue{Value: id})
		}
		return e
	}
	pref := func(id string) *cardPreference { return &cardPreference{Attribute: attr, Value: id} }
	tests := []struct {
		name    string
		claim   *resourcev1.ResourceClaim
		current *cardExclusion
		unsafe  bool
	}{
		{"nothing reserved now", buildClaim(ga, "p", driver, pref("GPU-0")), nil, false},
		{"exact, made before the marking", buildClaim(ga, "p", driver, nil), ex("GPU-1"), true},
		{"packed, any made before the marking", buildClaim(ga, "p", driver, pref("GPU-0")), ex("GPU-1"), true},
		{"packed, preferring a now reserved card", buildClaimExcluding(ga, "p", driver, pref("GPU-1"), ex("GPU-2")), ex("GPU-1", "GPU-2"), true},
		{"packed, one reserved card missing", buildClaimExcluding(ga, "p", driver, pref("GPU-0"), ex("GPU-1")), ex("GPU-1", "GPU-2"), true},
		{"packed, as built now", buildClaimExcluding(ga, "p", driver, pref("GPU-0"), ex("GPU-1", "GPU-2")), ex("GPU-1", "GPU-2"), false},
		{"exact, as built now", buildClaimExcluding(ga, "p", driver, nil, ex("GPU-1")), ex("GPU-1"), false},
		{"narrower than needed (a reservation removed)", buildClaimExcluding(ga, "p", driver, pref("GPU-0"), ex("GPU-1", "GPU-2")), ex("GPU-2"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			why := unsafeUnderMarking(tt.claim, tt.current, size, driver, attr)
			if (why != "") != tt.unsafe {
				t.Errorf("unsafeUnderMarking = %q, want unsafe %v", why, tt.unsafe)
			}
		})
	}
}

// TestMarkingTooLarge: a marking whose exclusion would make the selector
// longer than 8 KiB holds the assignment back with MarkingTooLarge and one
// event.
func TestMarkingTooLarge(t *testing.T) {
	size := resource.MustParse("40Gi")
	pool := func(n int) *inventory.Pool {
		p := &inventory.Pool{Name: testPoolB}
		for i := range n {
			id := fmt.Sprintf("GPU-%012d-0000-0000-0000-%012d", i, i) // 44 characters
			p.Cards = append(p.Cards, inventory.Card{ID: id, Attribute: id, FullCardOnly: true, FullSize: resource.MustParse("80Gi"),
				Sizes: []inventory.Size{{Memory: size, Total: 2, Held: 2}, {Memory: resource.MustParse("80Gi"), Total: 1, Free: 1}}})
		}
		return p
	}
	if l := len(pool(1).Cards[0].Attribute); l != 44 {
		t.Fatalf("id length %d, want 44", l)
	}
	if n, large := exclusionTooLarge(pool(100), size, testDriverB, testCardAttribute); large || n != 100 {
		t.Errorf("100 cards: %d, %v; want 100 and not too large", n, large)
	}
	if n, large := exclusionTooLarge(pool(200), size, testDriverB, testCardAttribute); !large || n != 200 {
		t.Errorf("200 cards: %d, %v; want 200 and too large", n, large)
	}
	if _, large := exclusionTooLarge(pool(200), resource.MustParse("80Gi"), testDriverB, testCardAttribute); large {
		t.Error("the full size excludes nothing, so it is never too large")
	}

	// The CRD bounds the list at 64 values of 64 characters (a pool-sized
	// 8 KiB selector is still reachable): plain values take 68 bytes each in
	// the selector, 4.4 KiB in all, but a value of quotes is escaped to twice
	// its length and 64 of them are past the bound.
	bounded := func(plain bool) *inventory.Pool {
		p := &inventory.Pool{Name: testPoolB}
		for i := range 64 {
			id := fmt.Sprintf("%s%02d", strings.Repeat(`"`, 62), i)
			if plain {
				id = fmt.Sprintf("%062d%02d", 0, i)
			}
			if len(id) != 64 {
				t.Fatalf("value length %d, want 64", len(id))
			}
			p.Cards = append(p.Cards, inventory.Card{ID: id, Attribute: id, FullCardOnly: true, FullSize: resource.MustParse("80Gi"),
				Sizes: []inventory.Size{{Memory: size, Total: 2, Held: 2}, {Memory: resource.MustParse("80Gi"), Total: 1, Free: 1}}})
		}
		return p
	}
	if n, large := exclusionTooLarge(bounded(true), size, testDriverB, testCardAttribute); large || n != 64 {
		t.Errorf("64 plain values of 64 characters: %d, %v; want 64 and not too large", n, large)
	}
	if n, large := exclusionTooLarge(bounded(false), size, testDriverB, testCardAttribute); !large || n != 64 {
		t.Errorf("64 values of 64 quotes: %d, %v; want 64 and too large", n, large)
	}

	rec := record.NewFakeRecorder(4)
	r := &GPUReservationReconciler{recorder: rec}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	r.markingTooLarge(ga, testPoolB, 200, 0, 0, 0)
	r.markingTooLarge(ga, testPoolB, 200, 0, 0, 0)
	c := reservedCondition(ga)
	want := "the whole-card marking of pool " + testPoolB + " names too many cards (200) for one claim selector; reduce the list"
	if ga.Status.Phase != v1alpha1.PhasePending || c == nil || c.Reason != v1alpha1.ReasonMarkingTooLarge || c.Message != want {
		t.Errorf("status = %s %+v, want Pending %s %q", ga.Status.Phase, c, v1alpha1.ReasonMarkingTooLarge, want)
	}
	if n := len(rec.Events); n != 1 {
		t.Errorf("%d events, want one", n)
	}
	if markingTooLargeRequeue != 60*time.Second {
		t.Errorf("requeue %s, want 60s", markingTooLargeRequeue)
	}
}

func TestTruncatedList(t *testing.T) {
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprint(i)
	}
	if got := truncatedList(ids[:3], 20); got != "0,1,2" {
		t.Errorf("short list = %q", got)
	}
	if got := truncatedList(ids, 20); !strings.HasSuffix(got, ",19 and 5 more") || strings.Contains(got, ",20") {
		t.Errorf("long list = %q, want 20 ids and 5 more", got)
	}
}

// failingReader fails every read.
type failingReader struct{}

func (failingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("connection refused")
}

func (failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("connection refused")
}

// poolListFailing serves no slice, claim or assignment and one DeviceClass
// (every Get of a class), and fails the list of GPUPools with err.
type poolListFailing struct {
	err   error
	class *resourcev1.DeviceClass
}

func (r poolListFailing) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if c, ok := obj.(*resourcev1.DeviceClass); ok {
		*c = *r.class
		return nil
	}
	return errors.New("unexpected get")
}

func (r poolListFailing) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if _, ok := list.(*v1alpha1.GPUPoolList); ok {
		return r.err
	}
	return nil
}

// TestPublishRecordsMetricsWhenGPUPoolsFailToList: the pool metrics must not
// depend on reading the GPUPools (Rule 1). Whether the kind is not served or
// the list is refused or times out, the gauges are computed with no card
// reserved, and the error is still returned for the retry.
func TestPublishRecordsMetricsWhenGPUPoolsFailToList(t *testing.T) {
	gk := v1alpha1.GroupVersion.WithKind("GPUPool").GroupKind()
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"kind not served", &meta.NoKindMatchError{GroupKind: gk}},
		{"forbidden", apierrors.NewForbidden(v1alpha1.GroupVersion.WithResource("gpupools").GroupResource(), "", errors.New("no"))},
		{"timeout", context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const pool = "listfail.example.com"
			recordFullCardOnly(pool, 3)
			t.Cleanup(func() { forgetPool(pool) })
			class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: pool}}
			p := &SizesPublisher{
				reader: poolListFailing{err: tt.err, class: class}, pools: []string{pool}, unknownLogged: map[string]string{},
				seen: map[string]bool{}, now: time.Now, armGrace: func(time.Duration, func()) func() { return func() {} },
			}
			err := p.publish(context.Background())
			if !errors.Is(err, tt.err) {
				t.Errorf("publish = %v, want the list error", err)
			}
			if n := fullCardOnlyGauge(t, pool); n != 0 {
				t.Errorf("gauge = %v, want it computed (0 reserved) although the GPUPools cannot be listed", n)
			}
		})
	}
}

// TestPublishKeepsMetricsWhenTheClusterIsUnreadable: when the inventory
// cannot be read at all, the publisher leaves the gauges as they are.
func TestPublishKeepsMetricsWhenTheClusterIsUnreadable(t *testing.T) {
	const pool = "unreadable.example.com"
	recordFullCardOnly(pool, 3)
	t.Cleanup(func() { forgetPool(pool) })
	p := &SizesPublisher{reader: failingReader{}, pools: []string{pool}, unknownLogged: map[string]string{}}
	if err := p.publish(context.Background()); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("publish = %v, want the read error", err)
	}
	if n := fullCardOnlyGauge(t, pool); n != 3 {
		t.Errorf("gauge = %v after a failed read, want 3 kept", n)
	}
}

// TestWarnsOfAnOldWholeCardKey: a parameter ConfigMap that still holds a
// fullCardOnly.<pool> key (an earlier release read it, this one does not) is
// said so with one Warning event on the pool's GPUPool, once per set of keys,
// so that the reservation is not lost silently on upgrade.
func TestWarnsOfAnOldWholeCardKey(t *testing.T) {
	rec := record.NewFakeRecorder(8)
	pool := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	p := &TeamPublisher{reader: servingClient{pool: pool, err: errors.New("not found")}, recorder: rec}
	ctx := context.Background()
	old := map[string]string{"fullCardOnly.p": "GPU-1,GPU-2", "fullCardOnly.gone": "GPU-9", "teamLabel": "x"}
	p.warnOldWholeCardKeys(ctx, old)
	p.warnOldWholeCardKeys(ctx, old)
	if len(rec.Events) != 1 {
		t.Fatalf("%d events for the same keys twice, want one (the key of the pool that exists)", len(rec.Events))
	}
	if e := <-rec.Events; !strings.HasPrefix(e, "Warning "+eventOldWholeCardKey+" ") || !strings.Contains(e, "spec.wholeCardOnlyCards") ||
		!strings.Contains(e, "fullCardOnly.p") {
		t.Errorf("event %q, want a Warning that names the key and the field", e)
	}
	p.warnOldWholeCardKeys(ctx, map[string]string{"teamLabel": "x"})
	if len(rec.Events) != 0 {
		t.Errorf("%d events for a ConfigMap without the keys, want none", len(rec.Events))
	}
	p.warnOldWholeCardKeys(ctx, old)
	if len(rec.Events) != 1 {
		t.Errorf("%d events when the keys come back, want one", len(rec.Events))
	}
}

// TestUnsafeUnderMarkingMessageIsBounded: the reason of a claim made again
// names a few of the missing cards, so that the event it ends up in (at most
// 1024 bytes, with the claim's name) is never refused.
func TestUnsafeUnderMarkingMessageIsBounded(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: sliceOf("20Gi")},
	}
	const driver, attr = "gpu.example.com", "uuid"
	excl := &cardExclusion{Attribute: attr}
	for i := range 64 {
		excl.Cards = append(excl.Cards, cardValue{Value: fmt.Sprintf("%064d", i)})
	}
	why := unsafeUnderMarking(buildClaim(ga, "p", driver, nil), excl, CELSelector(driver, *ga.Spec.Memory), driver, attr)
	if msg := "claim " + strings.Repeat("c", 253) + " is made again: " + why; len(msg) >= 1024 || !strings.Contains(why, "and 59 more") {
		t.Errorf("%d bytes with a 253-character claim name: %q", len(msg), why)
	}
}

// queueEdgeReader serves a reservation list independently of one unreadable
// DeviceClass. Its other lists stay empty.
type queueEdgeReader struct {
	poolListFailing
	reservations   []v1alpha1.GPUReservation
	unreadablePool string
}

func (r *queueEdgeReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if class, ok := obj.(*resourcev1.DeviceClass); ok {
		if key.Name == r.unreadablePool {
			return context.DeadlineExceeded
		}
		*class = resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: key.Name}}
		return nil
	}
	return r.poolListFailing.Get(ctx, key, obj, opts...)
}

func (r *queueEdgeReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if reservations, ok := list.(*v1alpha1.GPUReservationList); ok {
		reservations.Items = make([]v1alpha1.GPUReservation, len(r.reservations))
		for i := range r.reservations {
			r.reservations[i].DeepCopyInto(&reservations.Items[i])
		}
		return nil
	}
	return r.poolListFailing.List(ctx, list, opts...)
}

// queueMetricSeries distinguishes a missing metric series from an actual zero.
func queueMetricSeries(t *testing.T, pool string) (float64, bool) {
	t.Helper()
	for _, m := range gather(t)[metricQueueLength].GetMetric() {
		if labelValue(m, "pool") == pool {
			return m.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

// serial: publishes registered metrics.
func TestQueueGaugeIndependentOfPoolInventory(t *testing.T) {
	const poolA = "queue-edge-a.example.com"
	const poolB = "queue-edge-b.example.com"
	const unlisted = "queue-edge-unlisted.example.com"
	for _, pool := range []string{poolA, poolB, unlisted} {
		t.Cleanup(func() {
			queueLength.DeleteLabelValues(pool)
			forgetPool(pool)
		})
	}
	reader := &queueEdgeReader{
		unreadablePool: poolB,
		reservations: []v1alpha1.GPUReservation{
			queueAssignment("first", poolA, 0, v1alpha1.PhasePending, v1alpha1.ReasonQueued),
			queueAssignment("second", poolB, 1, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity),
			queueAssignment("outside", unlisted, 2, v1alpha1.PhasePending, v1alpha1.ReasonQueued),
		},
	}
	p := NewSizesPublisher(nil, nil, Config{Pools: []string{poolA, poolB}})
	p.reader = reader
	p.armGrace = func(time.Duration, func()) func() { return func() {} }
	p.newPoolsDefault = func(context.Context) (bool, bool) { return false, false }
	ctx := t.Context()
	check := func(pool string, want float64) {
		t.Helper()
		if got, present := queueMetricSeries(t, pool); !present || got != want {
			t.Errorf("queue gauge for %s = %v (present %t), want %v", pool, got, present, want)
		}
	}
	if err := p.publish(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("publish with one unreadable DeviceClass = %v, want inventory error", err)
	}
	check(poolA, 1)
	check(poolB, 0)
	if _, present := queueMetricSeries(t, unlisted); present {
		t.Error("an unconfigured pool has a queue series")
	}
	reader.reservations[0] = queueAssignment("first", poolA, 0, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
	reader.reservations[1] = queueAssignment("second", poolB, 1, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	if err := p.publish(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("publish while inventory is still unreadable = %v, want inventory error", err)
	}
	check(poolA, 0)
	check(poolB, 1)
	reader.unreadablePool = ""
	reader.reservations[1].DeletionTimestamp = ptr.To(metav1.Now())
	if err := p.publish(ctx); err != nil {
		t.Fatalf("publish after inventory recovery = %v", err)
	}
	check(poolA, 0)
	check(poolB, 0)
}

// A notification received after a pass has begun must drive another pass.
func TestRunDebouncedKeepsNotificationDuringPublish(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := &SizesPublisher{trigger: make(chan struct{}, 1)}
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDebounced(ctx, "test queue publication", p.trigger, nil, 0, time.Second, func(ctx context.Context) error {
			started <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	p.Notify()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first publication did not start")
	}
	p.Notify()
	close(release)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("notification during first publication did not start another pass")
	}
}

// reservationTimeoutReader waits for the actual reservation List deadline;
// every independent read observes cancellation just as a real reader would.
type reservationTimeoutReader struct {
	poolListFailing
	reservationErr error
}

func (r *reservationTimeoutReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.poolListFailing.Get(ctx, key, obj, opts...)
}

func (r *reservationTimeoutReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := list.(*v1alpha1.GPUReservationList); ok {
		<-ctx.Done()
		r.reservationErr = ctx.Err()
		return r.reservationErr
	}
	return r.poolListFailing.List(ctx, list, opts...)
}

// serial: publishes registered metrics.
// A reservation list timing out must preserve its last queue figure while
// inventory metrics still refresh. Synctest advances the real context timer
// in virtual time, so this never sleeps for the publication deadline.
func TestPublishInventoryWhenReservationListTimesOut(t *testing.T) {
	const pool = "queue-timeout.example.com"
	recordQueueLength(pool, 2)
	recordFullCardOnly(pool, 3)
	t.Cleanup(func() {
		queueLength.DeleteLabelValues(pool)
		forgetPool(pool)
	})

	synctest.Test(t, func(t *testing.T) {
		reader := &reservationTimeoutReader{
			poolListFailing: poolListFailing{class: &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: pool}}},
		}
		p := NewSizesPublisher(nil, nil, Config{Pools: []string{pool}})
		p.reader = reader
		p.startupGrace = 0
		p.armGrace = func(time.Duration, func()) func() { return func() {} }
		p.newPoolsDefault = func(context.Context) (bool, bool) { return false, false }
		if err := p.publish(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("publish = %v, want the reservation timeout for retry", err)
		}
		if !errors.Is(reader.reservationErr, context.DeadlineExceeded) {
			t.Errorf("reservation read ended with %v, want an actual expired deadline", reader.reservationErr)
		}
	})

	if n := fullCardOnlyGauge(t, pool); n != 0 {
		t.Errorf("inventory gauge = %v, want refreshed value 0 despite the reservation read timeout", n)
	}
	if got, present := queueMetricSeries(t, pool); !present || got != 2 {
		t.Errorf("queue gauge = %v (present %t), want last successful value 2", got, present)
	}
}
