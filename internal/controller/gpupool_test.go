package controller

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// Unit tests of the GPUPool status computation, from a fake inventory.

func fakePool(t *testing.T, devices ...resourcev1.Device) *inventory.Pool {
	t.Helper()
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "pool-x"}}
	sl := testSlice("x.example.com", "node-x", devices...)
	p, err := inventory.Build(context.Background(), class, "x.example.com", []resourcev1.ResourceSlice{*sl}, nil,
		inventory.Options{ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func gpuPool(name, displayName string, generation int64) *v1alpha1.GPUPool {
	return &v1alpha1.GPUPool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: generation},
		Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: name, DisplayName: displayName, Enabled: true},
	}
}

func condition(t *testing.T, s v1alpha1.GPUPoolStatus, typ string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	c := meta.FindStatusCondition(s.Conditions, typ)
	if c == nil || c.Status != status || c.Reason != reason {
		t.Errorf("condition %s = %+v, want %s/%s", typ, c, status, reason)
	}
}

func sizeStrings(s v1alpha1.GPUPoolStatus) []string {
	var out []string
	for _, q := range s.Sizes {
		out = append(out, q.String())
	}
	return out
}

func TestListedPoolStatus(t *testing.T) {
	one := fakePool(t,
		testDevice("d-1", testModelA, "GPU-0", "40Gi"),
		testDevice("d-0", testModelA, "GPU-0", "20Gi"),
		testDevice("d-2", testModelA, "GPU-0", "80Gi"))
	two := fakePool(t,
		testDevice("a-0", testModelB, "GPU-0", "40Gi"), testDevice("a-1", testModelB, "GPU-0", "80Gi"),
		testDevice("b-0", testModelB, "GPU-1", "40Gi"), testDevice("b-1", testModelB, "GPU-1", "80Gi"))
	mixed := fakePool(t,
		testDevice("a-0", testModelA, "GPU-0", "80Gi"),
		testDevice("b-0", testModelB, "GPU-1", "40Gi"))
	cardMemory80 := resource.MustParse("80Gi")

	st := listedStatus(gpuPool("pool-x", "", 3), one)
	if got := sizeStrings(st); !slices.Equal(got, []string{"20Gi", "40Gi", "80Gi"}) {
		t.Errorf("sizes %v", got)
	}
	if st.Cards != 1 || st.Model != testModelA || st.CardMemory == nil || st.CardMemory.Cmp(cardMemory80) != 0 {
		t.Errorf("figures %+v", st)
	}
	if st.ReadableName != testModelA+" 80 GB" || st.ObservedGeneration != 3 {
		t.Errorf("readableName %q, observedGeneration %d", st.ReadableName, st.ObservedGeneration)
	}
	condition(t, st, v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionTrue, v1alpha1.PoolReasonDeviceClassFound)
	condition(t, st, v1alpha1.PoolConditionSlicesSeen, metav1.ConditionTrue, v1alpha1.PoolReasonSlicesSeen)
	condition(t, st, v1alpha1.PoolConditionListed, metav1.ConditionTrue, v1alpha1.PoolReasonInPoolList)
	for _, c := range st.Conditions {
		if c.ObservedGeneration != 3 {
			t.Errorf("condition %s observedGeneration %d, want 3", c.Type, c.ObservedGeneration)
		}
	}

	if st := listedStatus(gpuPool("pool-x", "", 1), two); st.Cards != 2 || st.Model != testModelB || st.CardMemory == nil {
		t.Errorf("two cards: %+v", st)
	}
	// Cards that differ in size, and devices that differ in model, leave the
	// shared figures empty rather than guess.
	if st := listedStatus(gpuPool("pool-x", "", 1), mixed); st.Cards != 2 || st.CardMemory != nil || st.Model != "" {
		t.Errorf("mixed cards: %+v", st)
	}
	if st := listedStatus(gpuPool("pool-x", "Sim A", 1), one); st.ReadableName != "Sim A" {
		t.Errorf("display name: readableName %q", st.ReadableName)
	}
	// Cards that differ give the model alone; no model gives the pool name.
	if st := listedStatus(gpuPool("pool-x", "", 1), fakePool(t, testDevice("a-0", testModelA, "GPU-0", "80Gi"), testDevice("b-0", testModelA, "GPU-1", "40Gi"))); st.ReadableName != testModelA {
		t.Errorf("cards that differ: readableName %q", st.ReadableName)
	}
	if st := listedStatus(gpuPool("pool-x", "", 1), fakePool(t)); st.ReadableName != "pool-x" {
		t.Errorf("no devices: readableName %q", st.ReadableName)
	}
	// A model longer than the CRD allows is cut, and so is the name made of it.
	long := strings.Repeat("m", 100)
	if st := listedStatus(gpuPool("pool-x", "", 1), fakePool(t, testDevice("a-0", long, "GPU-0", "80Gi"))); len(st.Model) != 64 || len(st.ReadableName) > 128 {
		t.Errorf("long model: model %d bytes, readableName %d bytes", len(st.Model), len(st.ReadableName))
	}

	// The class exists and the driver publishes nothing.
	none := fakePool(t)
	st = listedStatus(gpuPool("pool-x", "", 1), none)
	if len(st.Sizes) != 0 || st.Cards != 0 || st.CardMemory != nil {
		t.Errorf("no devices: %+v", st)
	}
	condition(t, st, v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionTrue, v1alpha1.PoolReasonDeviceClassFound)
	condition(t, st, v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices)

	// The class is missing.
	obj := gpuPool("pool-x", "", 1)
	obj.Status = listedStatus(obj, one)
	st = listedStatus(obj, nil)
	if len(st.Sizes) != 0 || st.Cards != 0 || st.Model != "" || st.CardMemory != nil {
		t.Errorf("missing class kept figures: %+v", st)
	}
	condition(t, st, v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionFalse, v1alpha1.PoolReasonDeviceClassNotFound)
	condition(t, st, v1alpha1.PoolConditionSlicesSeen, metav1.ConditionFalse, v1alpha1.PoolReasonNoDevices)
	condition(t, st, v1alpha1.PoolConditionListed, metav1.ConditionTrue, v1alpha1.PoolReasonInPoolList)
}

// An unchanged inventory gives a status equal to the stored one, so the
// publisher writes nothing, and a changed one differs.
func TestListedPoolStatusUnchanged(t *testing.T) {
	devs := []resourcev1.Device{testDevice("d-0", testModelA, "GPU-0", "20Gi"), testDevice("d-1", testModelA, "GPU-0", "80Gi")}
	obj := gpuPool("pool-x", "", 1)
	obj.Status = listedStatus(obj, fakePool(t, devs...))
	// What the API server hands back: the same figures, other Quantity internals.
	obj.Status.Sizes = []resource.Quantity{resource.MustParse("20Gi"), resource.MustParse("80Gi")}
	if again := listedStatus(obj, fakePool(t, devs...)); !equality.Semantic.DeepEqual(again, obj.Status) {
		t.Errorf("status changed with nothing new:\n%+v\n%+v", again, obj.Status)
	}
	if changed := listedStatus(obj, fakePool(t, devs[0])); equality.Semantic.DeepEqual(changed, obj.Status) {
		t.Error("status did not change when a size vanished")
	}
	obj.Spec.DisplayName = "Renamed"
	if changed := listedStatus(obj, fakePool(t, devs...)); equality.Semantic.DeepEqual(changed, obj.Status) {
		t.Error("status did not change with the display name")
	}
}

func TestUnlistedPoolStatus(t *testing.T) {
	obj := gpuPool("pool-x", "Sim", 2)
	obj.Status = listedStatus(obj, fakePool(t, testDevice("d-0", testModelA, "GPU-0", "20Gi")))
	st := unlistedStatus(obj)
	if len(st.Sizes) != 0 || st.Cards != 0 || st.Model != "" || st.CardMemory != nil || st.ReadableName != "" {
		t.Errorf("figures written for an unlisted pool: %+v", st)
	}
	if len(st.Conditions) != 1 {
		t.Fatalf("conditions %+v, want Listed only", st.Conditions)
	}
	condition(t, st, v1alpha1.PoolConditionListed, metav1.ConditionFalse, v1alpha1.PoolReasonNotInPoolList)
	if st.ObservedGeneration != 2 {
		t.Errorf("observedGeneration %d", st.ObservedGeneration)
	}
	if !equality.Semantic.DeepEqual(unlistedStatus(&v1alpha1.GPUPool{ObjectMeta: obj.ObjectMeta, Status: st}), st) {
		t.Error("unlisted status is not stable")
	}
}

// A listed pool inside the start-up grace keeps its figures and SlicesSeen,
// but its names, generation and the other conditions are current.
func TestProtectedPoolStatus(t *testing.T) {
	obj := gpuPool("pool-x", "", 1)
	obj.Status = listedStatus(obj, fakePool(t, testDevice("d-0", testModelA, "GPU-0", "20Gi"), testDevice("d-1", testModelA, "GPU-0", "80Gi")))
	stored := obj.Status
	obj.Generation = 2
	obj.Spec.DisplayName = "Renamed"

	// The driver shows nothing yet, and the class exists.
	st := protectedStatus(obj, fakePool(t))
	if got := sizeStrings(st); !slices.Equal(got, []string{"20Gi", "80Gi"}) || st.Cards != stored.Cards || st.Model != stored.Model || st.CardMemory == nil {
		t.Errorf("figures not kept: %+v", st)
	}
	if st.ReadableName != "Renamed" || st.ObservedGeneration != 2 {
		t.Errorf("readableName %q, observedGeneration %d, want Renamed and 2", st.ReadableName, st.ObservedGeneration)
	}
	// Without a display name the kept model and card memory name the pool.
	obj.Spec.DisplayName = ""
	if st := protectedStatus(obj, fakePool(t)); st.ReadableName != testModelA+" 80 GB" {
		t.Errorf("readableName %q, want the kept model and memory", st.ReadableName)
	}
	obj.Spec.DisplayName = "Renamed"
	condition(t, st, v1alpha1.PoolConditionSlicesSeen, metav1.ConditionTrue, v1alpha1.PoolReasonSlicesSeen)
	condition(t, st, v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionTrue, v1alpha1.PoolReasonDeviceClassFound)
	condition(t, st, v1alpha1.PoolConditionListed, metav1.ConditionTrue, v1alpha1.PoolReasonInPoolList)

	// The class vanished meanwhile: that is evidence, and says so.
	st = protectedStatus(obj, nil)
	condition(t, st, v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionFalse, v1alpha1.PoolReasonDeviceClassNotFound)
}

// withConditions keeps the five known types and each one's transition time
// while its status is unchanged; an unknown type is dropped.
func TestWithConditionsKeepsKnownTypesOnly(t *testing.T) {
	obj := gpuPool("pool-x", "", 1)
	pool := fakePool(t, testDevice("d-0", testModelA, "GPU-0", "20Gi"))
	obj.Status = listedStatus(obj, pool)
	then := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	for i := range obj.Status.Conditions {
		obj.Status.Conditions[i].LastTransitionTime = then
	}
	obj.Status.Conditions = append(obj.Status.Conditions, metav1.Condition{Type: "Foreign", Status: metav1.ConditionTrue, Reason: "X"})

	st := listedStatus(obj, pool)
	if len(st.Conditions) != 5 || meta.FindStatusCondition(st.Conditions, "Foreign") != nil {
		t.Fatalf("conditions %+v, want the five known types (CardsHealthy the fifth)", st.Conditions)
	}
	for _, c := range st.Conditions {
		if !c.LastTransitionTime.Equal(&then) {
			t.Errorf("%s transition time changed with its status", c.Type)
		}
	}

	obj.Status.Conditions = append(obj.Status.Conditions, metav1.Condition{Type: "Foreign", Status: metav1.ConditionTrue, Reason: "X"})
	if st := unlistedStatus(obj); len(st.Conditions) != 1 || st.Conditions[0].Type != v1alpha1.PoolConditionListed {
		t.Errorf("unlisted conditions %+v, want Listed only", st.Conditions)
	}
}

func TestReadableCurrent(t *testing.T) {
	for _, tt := range []struct {
		prev, display, model string
		want                 bool
	}{
		{"", "", "M", false},
		{"M #1, 20 GB slice", "", "M", true},
		{"p #1, 20 GB slice", "", "M", true}, // the pool name, a pool with no model
		{"Sim A #1, 20 GB slice", "Sim A", "M", true},
		{"M #1, 20 GB slice", "Sim A", "M", false}, // display name set
		{"Sim A #1, 20 GB slice", "", "M", false},  // display name removed
		{"Sim A #1, 20 GB slice", "Sim B", "M", false},
	} {
		if got := readableCurrent(tt.prev, tt.display, tt.model, "p"); got != tt.want {
			t.Errorf("readableCurrent(%q, %q, %q) = %v, want %v", tt.prev, tt.display, tt.model, got, tt.want)
		}
	}
}

// SharingSafe (decision 15): True while no device of the pool can be shared
// by two claims; False says which of the two ways it could, and never names
// a node or a device.
func TestPoolSharingSafe(t *testing.T) {
	clean := fakePool(t, testDevice("d-0", testModelA, "GPU-0", "20Gi"))
	withConfig := fakePool(t, testDevice("d-0", testModelA, "GPU-0", "20Gi"))
	withConfig.ClassHasConfig = true
	shared := fakePool(t, testDevice("d-0", testModelA, "GPU-0", "20Gi"))
	shared.SharedDevices = 2
	both := fakePool(t, testDevice("d-0", testModelA, "GPU-0", "20Gi"))
	both.ClassHasConfig, both.SharedDevices = true, 1

	cases := []struct {
		name       string
		pool       *inventory.Pool
		status     metav1.ConditionStatus
		reason     string
		wantInText []string
	}{
		{"clean", clean, metav1.ConditionTrue, v1alpha1.PoolReasonSharingSafe, nil},
		{"class with config", withConfig, metav1.ConditionFalse, v1alpha1.PoolReasonDriverConfig, []string{"pool-x", "configuration"}},
		{"shared devices", shared, metav1.ConditionFalse, v1alpha1.PoolReasonSharedDevices, []string{"2 devices"}},
		{"both", both, metav1.ConditionFalse, v1alpha1.PoolReasonDriverConfig, []string{"pool-x", "1 device"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := listedStatus(gpuPool("pool-x", "", 4), c.pool)
			condition(t, st, v1alpha1.PoolConditionSharingSafe, c.status, c.reason)
			got := meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionSharingSafe)
			if got.ObservedGeneration != 4 {
				t.Errorf("observedGeneration %d, want 4", got.ObservedGeneration)
			}
			for _, w := range c.wantInText {
				if !strings.Contains(got.Message, w) {
					t.Errorf("message %q lacks %q", got.Message, w)
				}
			}
			if strings.Contains(got.Message, "node") || strings.Contains(got.Message, "d-0") {
				t.Errorf("message %q names a node or a device", got.Message)
			}
		})
	}

	// Inside the start-up grace the driver has shown nothing: an empty
	// inventory is no evidence of safety. The stored condition stays (False
	// keeps its reason and message), and none stored stays none.
	prot := gpuPool("pool-x", "", 4)
	prot.Status = listedStatus(prot, shared)
	stored := meta.FindStatusCondition(prot.Status.Conditions, v1alpha1.PoolConditionSharingSafe)
	st := protectedStatus(prot, fakePool(t))
	condition(t, st, v1alpha1.PoolConditionSharingSafe, metav1.ConditionFalse, v1alpha1.PoolReasonSharedDevices)
	if got := meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionSharingSafe); got.Message != stored.Message {
		t.Errorf("message %q, want the stored %q", got.Message, stored.Message)
	}
	if got := meta.FindStatusCondition(protectedStatus(gpuPool("pool-x", "", 4), fakePool(t)).Conditions, v1alpha1.PoolConditionSharingSafe); got != nil {
		t.Errorf("a protected pool with nothing stored gets SharingSafe: %+v", got)
	}

	// No class, no judgement; an unlisted pool has none either.
	obj := gpuPool("pool-x", "", 1)
	obj.Status = listedStatus(obj, shared)
	if got := meta.FindStatusCondition(listedStatus(obj, nil).Conditions, v1alpha1.PoolConditionSharingSafe); got != nil {
		t.Errorf("a missing class keeps SharingSafe: %+v", got)
	}
	if got := meta.FindStatusCondition(unlistedStatus(obj).Conditions, v1alpha1.PoolConditionSharingSafe); got != nil {
		t.Errorf("an unlisted pool keeps SharingSafe: %+v", got)
	}
}

// inCostUnits is the currency of a site that has set none.
func inCostUnits() (string, bool) { return "", true }

// TestAppliedPricing: a spec entry is copied into status.appliedPricing the
// first time it is seen, effective at the later of its date and that
// sighting; before then an edit or a removal applies, after it the entry is
// frozen and the condition says the edit is ignored.
func TestAppliedPricing(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) metav1.Time { return metav1.NewTime(now.Add(d)) }
	pw := func(from metav1.Time, gb string) v1alpha1.PriceWeight {
		return v1alpha1.PriceWeight{From: from, CostPerGBHour: gb}
	}
	applied := func(from metav1.Time, gb string, eff metav1.Time) v1alpha1.AppliedPriceWeight {
		return v1alpha1.AppliedPriceWeight{PriceWeight: pw(from, gb), EffectiveFrom: eff}
	}
	for _, tc := range []struct {
		name       string
		spec       []v1alpha1.PriceWeight
		stored     []v1alpha1.AppliedPriceWeight
		want       []v1alpha1.AppliedPriceWeight
		wantStatus metav1.ConditionStatus // "": no condition
	}{
		{name: "no pricing"},
		{
			name: "future entry takes effect at its date",
			spec: []v1alpha1.PriceWeight{pw(at(24*time.Hour), "0.5")},
			want: []v1alpha1.AppliedPriceWeight{applied(at(24*time.Hour), "0.5", at(24*time.Hour))}, wantStatus: metav1.ConditionTrue,
		},
		{
			name: "backdated entry takes effect at first sighting",
			spec: []v1alpha1.PriceWeight{pw(at(-48*time.Hour), "0.5")},
			want: []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(0))}, wantStatus: metav1.ConditionTrue,
		},
		{
			name:   "an entry seen before keeps its first sighting",
			spec:   []v1alpha1.PriceWeight{pw(at(-48*time.Hour), "0.5")},
			stored: []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(-time.Hour))},
			want:   []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(-time.Hour))}, wantStatus: metav1.ConditionTrue,
		},
		{
			name:   "an entry not yet effective follows the spec",
			spec:   []v1alpha1.PriceWeight{pw(at(24*time.Hour), "0.7")},
			stored: []v1alpha1.AppliedPriceWeight{applied(at(24*time.Hour), "0.5", at(24*time.Hour))},
			want:   []v1alpha1.AppliedPriceWeight{applied(at(24*time.Hour), "0.7", at(24*time.Hour))}, wantStatus: metav1.ConditionTrue,
		},
		{
			name:   "an entry not yet effective is dropped with the spec",
			stored: []v1alpha1.AppliedPriceWeight{applied(at(24*time.Hour), "0.5", at(24*time.Hour))},
		},
		{
			name:   "an effective entry edited in the spec is ignored",
			spec:   []v1alpha1.PriceWeight{pw(at(-48*time.Hour), "0.9"), pw(at(24*time.Hour), "1")},
			stored: []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(-time.Hour))},
			want: []v1alpha1.AppliedPriceWeight{
				applied(at(-48*time.Hour), "0.5", at(-time.Hour)),
				applied(at(24*time.Hour), "1", at(24*time.Hour)),
			},
			wantStatus: metav1.ConditionFalse,
		},
		{
			// Until decision 99 it was dropped, and an hour of its time
			// written late lost its price.
			name: "a removed effective entry stays once a later one is in force: it prices the hours it was in force",
			spec: []v1alpha1.PriceWeight{pw(at(-48*time.Hour), "0.7")},
			stored: []v1alpha1.AppliedPriceWeight{
				applied(at(-72*time.Hour), "0.5", at(-3*time.Hour)),
				applied(at(-48*time.Hour), "0.7", at(-time.Hour)),
			},
			want: []v1alpha1.AppliedPriceWeight{
				applied(at(-72*time.Hour), "0.5", at(-3*time.Hour)),
				applied(at(-48*time.Hour), "0.7", at(-time.Hour)),
			},
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:   "a clock behind the first sighting does not move it",
			spec:   []v1alpha1.PriceWeight{pw(at(-48*time.Hour), "0.5")},
			stored: []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(5*time.Second))},
			want:   []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(5*time.Second))}, wantStatus: metav1.ConditionTrue,
		},
		{
			name:   "an entry first seen in the second of the last price, or by a clock behind it, takes effect after it",
			spec:   []v1alpha1.PriceWeight{pw(at(-48*time.Hour), "0.5"), pw(at(-24*time.Hour), "0.7")},
			stored: []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(5*time.Second))},
			want: []v1alpha1.AppliedPriceWeight{
				applied(at(-48*time.Hour), "0.5", at(5*time.Second)),
				applied(at(-24*time.Hour), "0.7", at(6*time.Second)),
			},
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:       "an effective entry removed from the spec stays",
			stored:     []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(-time.Hour))},
			want:       []v1alpha1.AppliedPriceWeight{applied(at(-48*time.Hour), "0.5", at(-time.Hour))},
			wantStatus: metav1.ConditionFalse,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := gpuPool("pool-x", "", 3)
			obj.Spec.Pricing = tc.spec
			obj.Status.AppliedPricing = tc.stored
			st := listedStatus(obj, nil)
			applyPricing(obj, &st, now, inCostUnits)
			if !equality.Semantic.DeepEqual(st.AppliedPricing, tc.want) {
				t.Errorf("appliedPricing = %+v, want %+v", st.AppliedPricing, tc.want)
			}
			c := meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionPricingApplied)
			switch {
			case tc.wantStatus == "" && c != nil:
				t.Errorf("condition %+v, want none", c)
			case tc.wantStatus == metav1.ConditionTrue:
				condition(t, st, v1alpha1.PoolConditionPricingApplied, metav1.ConditionTrue, v1alpha1.PoolReasonPricingApplied)
			case tc.wantStatus == metav1.ConditionFalse:
				condition(t, st, v1alpha1.PoolConditionPricingApplied, metav1.ConditionFalse, v1alpha1.PoolReasonAppliedWeightChanged)
			}
		})
	}
}

// TestAppliedPricingKeepsEveryEntryOfTheSpec: however many entries are
// effective, one still in the spec is never dropped, so it never comes back
// as a first sighting at a later time.
func TestAppliedPricingKeepsEveryEntryOfTheSpec(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	obj := gpuPool("pool-x", "", 3)
	for i := range 70 {
		from := metav1.NewTime(now.Add(-time.Duration(70-i) * time.Hour))
		w := v1alpha1.PriceWeight{From: from, CostPerGBHour: "1"}
		obj.Spec.Pricing = append(obj.Spec.Pricing, w)
		obj.Status.AppliedPricing = append(obj.Status.AppliedPricing, v1alpha1.AppliedPriceWeight{PriceWeight: w, EffectiveFrom: from})
	}
	st := listedStatus(obj, nil)
	applyPricing(obj, &st, now, inCostUnits)
	if !equality.Semantic.DeepEqual(st.AppliedPricing, obj.Status.AppliedPricing) {
		t.Errorf("applied pricing has %d entries, want the 70 stored unchanged", len(st.AppliedPricing))
	}
}

// applyPass is one pass of the publisher over obj at now, the status stored
// and read back as the API server does it (times in whole seconds).
func applyPass(t *testing.T, obj *v1alpha1.GPUPool, now time.Time) {
	t.Helper()
	st := listedStatus(obj, nil)
	applyPricing(obj, &st, now, inCostUnits)
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	obj.Status = v1alpha1.GPUPoolStatus{}
	if err := json.Unmarshal(raw, &obj.Status); err != nil {
		t.Fatal(err)
	}
}

// TestAppliedPricingFractionOfASecond: a price dated with a fraction of a
// second is one entry, first seen once: later passes change nothing.
func TestAppliedPricingFractionOfASecond(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	for _, from := range []time.Time{now.Add(-500 * time.Millisecond), now.Add(time.Minute + 500*time.Millisecond)} {
		obj := gpuPool("pool-x", "", 3)
		obj.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(from), CostPerGBHour: "1"}}
		applyPass(t, obj, now)
		first := obj.Status.DeepCopy()
		for i := range 3 {
			applyPass(t, obj, now.Add(time.Duration(i+1)*10*time.Minute))
		}
		if len(first.AppliedPricing) != 1 || !equality.Semantic.DeepEqual(obj.Status, *first) {
			t.Errorf("from %s: applied %+v, then %+v", from.Format(time.RFC3339Nano), first.AppliedPricing, obj.Status.AppliedPricing)
		}
	}
}

// TestAppliedPricingDropsTheOldestWhenFull: the status keeps at most
// maxAppliedPricing entries; the superseded ones no longer in the spec go,
// the oldest first, never one of the spec nor the one in force.
func TestAppliedPricingDropsTheOldestWhenFull(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	entry := func(i int) v1alpha1.AppliedPriceWeight { // in force from i hours after a start in the past
		from := metav1.NewTime(now.Add(time.Duration(i-100) * time.Hour))
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: from, CostPerGBHour: "1"}, EffectiveFrom: from}
	}
	obj := gpuPool("pool-x", "", 3)
	for i := range maxAppliedPricing {
		obj.Status.AppliedPricing = append(obj.Status.AppliedPricing, entry(i))
	}
	next := v1alpha1.PriceWeight{From: metav1.NewTime(now.Add(time.Hour)), CostPerGBHour: "2"}
	obj.Spec.Pricing = []v1alpha1.PriceWeight{entry(0).PriceWeight, next}
	applyPass(t, obj, now)
	got := obj.Status.AppliedPricing
	want := []time.Time{entry(0).From.UTC()}
	for i := 2; i < maxAppliedPricing; i++ {
		want = append(want, entry(i).From.UTC())
	}
	want = append(want, next.From.UTC())
	if !slices.EqualFunc(got, want, func(a v1alpha1.AppliedPriceWeight, from time.Time) bool { return a.From.Time.Equal(from) }) {
		t.Errorf("%d entries %+v, want all but the second", len(got), got)
	}
}

// poolStatusWriter gives each GPUPool status written to on.
type poolStatusWriter struct {
	client.Client
	on func(*v1alpha1.GPUPool)
}

func (w poolStatusWriter) Status() client.SubResourceWriter { return poolStatusPatch{on: w.on} }

type poolStatusPatch struct {
	client.SubResourceWriter
	on func(*v1alpha1.GPUPool)
}

func (w poolStatusPatch) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	pool, ok := obj.(*v1alpha1.GPUPool)
	if !ok {
		return errors.New("not a GPUPool")
	}
	w.on(pool)
	return nil
}

// TestScheduledPriceInForceSurvivesAClockSetBack: a price scheduled for a
// date took effect then and a billing record took it; the clock is then set
// back before that date and the entry is edited, or removed. The price stays
// as the record has it, so a hold written late costs the same. Without such
// a record the entry is still in the future, and follows the spec.
func TestScheduledPriceInForceSurvivesAClockSetBack(t *testing.T) {
	date := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	entry := func(gb string, from time.Time) v1alpha1.AppliedPriceWeight {
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: gb}, EffectiveFrom: metav1.NewTime(from)}
	}
	older, scheduled, edited := entry("1", date.Add(-time.Hour)), entry("2", date), entry("9", date)
	for _, tc := range []struct {
		name string
		spec []v1alpha1.PriceWeight
		// gb is the price at the date once the record took it, and with no record.
		gb, unbilled string
	}{
		{"edited", []v1alpha1.PriceWeight{older.PriceWeight, edited.PriceWeight}, "2", "9"},
		{"removed", []v1alpha1.PriceWeight{older.PriceWeight}, "2", "1"},
	} {
		for _, billed := range []bool{true, false} {
			obj := gpuPool("pool-x", "", 3)
			obj.Spec.Pricing = tc.spec
			obj.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{older, scheduled}
			var got *billing.Tariff
			ledger := &billing.Ledger{}
			if billed {
				ledger.Set(billing.Record{UID: "u", Pool: "pool-x", Intervals: []billing.Interval{{Attrs: billing.Attrs{Weights: billing.Weights{From: date}}, Start: date}}})
			}
			p := &SizesPublisher{now: func() time.Time { return date.Add(-time.Second) }, lastPrice: ledger.LastPrice,
				writer: poolStatusWriter{on: func(w *v1alpha1.GPUPool) { got = billing.NewTariff(w.Status.AppliedPricing) }}}
			if err := p.writePricedStatus(context.Background(), obj, listedStatus(obj, nil)); err != nil || got == nil {
				t.Fatalf("%s: written %v, %v", tc.name, got != nil, err)
			}
			want := tc.unbilled
			if billed {
				want = tc.gb
			}
			if w, _ := got.At(date.Add(time.Minute)); w.PerGBHour == nil || w.PerGBHour.String() != want {
				t.Errorf("%s, billed %v: price %v from %s, want %s", tc.name, billed, w.PerGBHour, w.From, want)
			}
		}
	}
}

// TestLivePricesNeverReadInsideAPriceWrite: a first sighting is given its
// time and written under the lock that the read before a billing write
// shares, so that such a read never falls between the two.
func TestLivePricesNeverReadInsideAPriceWrite(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	p := &SizesPublisher{}
	free := func() bool {
		if !p.pricing.TryRLock() {
			return false
		}
		p.pricing.RUnlock()
		return true
	}
	dated, written := false, false
	p.now = func() time.Time { dated = !free(); return now }
	p.writer = poolStatusWriter{on: func(*v1alpha1.GPUPool) { written = !free() }}
	obj := gpuPool("pool-x", "", 3)
	obj.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(now.Add(-time.Hour)), CostPerGBHour: "1"}}
	if err := p.writePricedStatus(context.Background(), obj, listedStatus(obj, nil)); err != nil || !dated || !written {
		t.Errorf("locked when dated %v, when written %v (err %v), want both", dated, written, err)
	}
	read := false
	r := &GPUReservationReconciler{sizesPublisher: p, apiReader: &poolView{get: func(*v1alpha1.GPUPool) error {
		if p.pricing.TryLock() {
			p.pricing.Unlock()
			t.Error("a live read does not hold the lock")
		}
		read = true
		return nil
	}}}
	if _, err := r.livePrices(context.Background(), "pool-x", now); err != nil || !read || !free() {
		t.Errorf("read %v, lock free after %v (err %v)", read, free(), err)
	}
}

// TestRemovedPricesStillPriceTheirHours: prices 1, 2 from the first hour and
// 3 from the second; an administrator removes the old ones after three hours
// while the billing store is down. Written after five hours, the record
// prices each hour as it was.
func TestRemovedPricesStillPriceTheirHours(t *testing.T) {
	start := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	hour := func(n int) time.Time { return start.Add(time.Duration(n) * time.Hour) }
	obj := gpuPool("pool-x", "", 3)
	for i, gb := range []string{"1", "2", "3"} {
		obj.Spec.Pricing = append(obj.Spec.Pricing, v1alpha1.PriceWeight{From: metav1.NewTime(hour(i)), CostPerGBHour: gb})
	}
	seen := func(now time.Time) billing.Observation {
		applyPass(t, obj, now)
		return billing.Observation{Now: now, Holding: true, HeldSince: start, AttrsKnown: true, Tariff: billing.NewTariff(obj.Status.AppliedPricing),
			Attrs: billing.Attrs{Team: "red", Level: testLevel, Kind: v1alpha1.KindTimed}}
	}
	rec, _ := billing.Next(billing.Record{UID: "u", Memory: 20 << 30}, seen(start))
	obj.Spec.Pricing = obj.Spec.Pricing[2:]
	seen(hour(3))
	ending := seen(hour(5))
	ending.Ending, ending.EndReason = true, v1alpha1.UsageEndDeleted
	rec, _ = billing.Next(rec, ending)

	sum := new(big.Rat)
	for _, row := range billing.Rows([]billing.Record{rec}, billing.MonthOf(start), hour(5)) {
		if row.Cost == nil {
			t.Fatalf("an unpriced interval: %+v", rec.Intervals)
		}
		sum.Add(sum, row.Cost)
	}
	if want := big.NewRat(20*(1+2+3+3+3), 1); sum.Cmp(want) != 0 {
		t.Errorf("cost %s, want %s: %+v", sum.FloatString(2), want.FloatString(2), rec.Intervals)
	}
}
