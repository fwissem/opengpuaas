package controller

import (
	"context"
	"slices"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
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
	if st.ReadableName != "pool-x" || st.ObservedGeneration != 3 {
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
