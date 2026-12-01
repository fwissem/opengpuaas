package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Envtest tests of the GPUPool objects the publisher keeps.

func getGPUPool(ctx context.Context, name string) (*v1alpha1.GPUPool, error) {
	var gp v1alpha1.GPUPool
	err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &gp)
	return &gp, err
}

// waitGPUPool waits until the named GPUPool exists and ok accepts it.
func waitGPUPool(t *testing.T, name, what string, ok func(*v1alpha1.GPUPool) bool) *v1alpha1.GPUPool {
	t.Helper()
	var got *v1alpha1.GPUPool
	eventually(t, waitTimeout, what, func(ctx context.Context) (bool, string) {
		gp, err := getGPUPool(ctx, name)
		if err != nil {
			return false, err.Error()
		}
		got = gp
		return ok(gp), fmt.Sprintf("spec %+v status %+v", gp.Spec, gp.Status)
	})
	return got
}

func patchPoolSpec(t *testing.T, name string, spec map[string]any) {
	t.Helper()
	body := mustJSON(map[string]any{"spec": spec})
	err := adminClient.Patch(testCtx(t), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}}, client.RawPatch(types.MergePatchType, body))
	if err != nil {
		t.Fatal(err)
	}
}

func sizesAre(gp *v1alpha1.GPUPool, want ...string) bool {
	return slices.Equal(sizeStrings(gp.Status), want)
}

// publishOnce runs one publication of a fresh publisher on the live cluster,
// as a resync does.
func publishOnce(t *testing.T) {
	t.Helper()
	p := NewSizesPublisher(nil, adminClient, adminClient, types.NamespacedName{}, Config{
		Pools: testPools, ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute,
	})
	p.reader = adminClient
	if err := p.publish(testCtx(t)); err != nil {
		t.Fatal(err)
	}
}

func TestGPUPoolCreatedPerListedPool(t *testing.T) {
	for _, c := range []struct {
		pool, model string
		sizes       []string
		cards       int32
	}{
		{testDeviceClass, testModelA, []string{"20Gi", "80Gi"}, 1},
		{testPoolB, testModelB, []string{"40Gi", "80Gi"}, 2},
	} {
		gp := waitGPUPool(t, c.pool, "GPUPool of "+c.pool, func(gp *v1alpha1.GPUPool) bool {
			return sizesAre(gp, c.sizes...) && meta.IsStatusConditionTrue(gp.Status.Conditions, v1alpha1.PoolConditionSlicesSeen)
		})
		if !gp.Spec.Enabled || gp.Spec.DeviceClassName != c.pool || gp.Spec.DisplayName != "" {
			t.Errorf("%s spec %+v, want enabled with the class name and no display name", c.pool, gp.Spec)
		}
		if gp.Status.Cards != c.cards || gp.Status.Model != c.model {
			t.Errorf("%s status %+v, want %d cards of %s", c.pool, gp.Status, c.cards, c.model)
		}
		if gp.Status.CardMemory == nil || gp.Status.CardMemory.Cmp(resource.MustParse("80Gi")) != 0 {
			t.Errorf("%s card memory %v, want 80Gi", c.pool, gp.Status.CardMemory)
		}
		if gp.Status.ReadableName != c.pool || gp.Status.ObservedGeneration != gp.Generation {
			t.Errorf("%s readableName %q, observedGeneration %d of generation %d", c.pool, gp.Status.ReadableName, gp.Status.ObservedGeneration, gp.Generation)
		}
		for _, typ := range []string{v1alpha1.PoolConditionDeviceClassFound, v1alpha1.PoolConditionSlicesSeen, v1alpha1.PoolConditionListed} {
			if !meta.IsStatusConditionTrue(gp.Status.Conditions, typ) {
				t.Errorf("%s: condition %s is not true: %+v", c.pool, typ, gp.Status.Conditions)
			}
		}
	}
}

// An administrator's edit of the spec is picked up (the readable name follows
// the display name) and survives every later publication.
func TestGPUPoolAdminEditSurvivesPublish(t *testing.T) {
	waitGPUPool(t, testPoolB, "GPUPool created", func(gp *v1alpha1.GPUPool) bool { return len(gp.Status.Sizes) > 0 })
	t.Cleanup(func() { patchPoolSpec(t, testPoolB, map[string]any{"displayName": nil, "enabled": true}) })
	patchPoolSpec(t, testPoolB, map[string]any{"displayName": "Pool B", "enabled": false})
	waitGPUPool(t, testPoolB, "readable name follows the display name", func(gp *v1alpha1.GPUPool) bool {
		return gp.Status.ReadableName == "Pool B" && gp.Status.ObservedGeneration == gp.Generation
	})
	publishOnce(t)
	publishOnce(t)
	gp, err := getGPUPool(testCtx(t), testPoolB)
	if err != nil {
		t.Fatal(err)
	}
	if gp.Spec.Enabled || gp.Spec.DisplayName != "Pool B" {
		t.Errorf("spec after the publications %+v, want the administrator's edit", gp.Spec)
	}
	if gp.Generation != gp.Status.ObservedGeneration || !sizesAre(gp, "40Gi", "80Gi") {
		t.Errorf("status after the publications %+v", gp.Status)
	}
}

// A deleted object of a listed pool comes back with the defaults, enabled.
func TestGPUPoolDeletedIsRecreated(t *testing.T) {
	old := waitGPUPool(t, testPoolB, "GPUPool created", func(gp *v1alpha1.GPUPool) bool { return len(gp.Status.Sizes) > 0 })
	t.Cleanup(func() { patchPoolSpec(t, testPoolB, map[string]any{"displayName": nil, "enabled": true}) })
	patchPoolSpec(t, testPoolB, map[string]any{"displayName": "Gone", "enabled": false})
	if err := adminClient.Delete(testCtx(t), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}}); err != nil {
		t.Fatal(err)
	}
	gp := waitGPUPool(t, testPoolB, "GPUPool recreated", func(gp *v1alpha1.GPUPool) bool {
		return gp.UID != old.UID && sizesAre(gp, "40Gi", "80Gi")
	})
	if !gp.Spec.Enabled || gp.Spec.DisplayName != "" {
		t.Errorf("recreated spec %+v, want the defaults", gp.Spec)
	}
}

// An object whose pool is not listed is never offered: a condition says so
// and no figure stays.
func TestGPUPoolUnlistedHasNoFigures(t *testing.T) {
	const name = "unlisted.example.com"
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: true}}
	ctx := testCtx(t)
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), gp) })
	gp.Status = v1alpha1.GPUPoolStatus{Cards: 3, Model: "stale", Sizes: []resource.Quantity{resource.MustParse("10Gi")}}
	if err := adminClient.Status().Update(ctx, gp); err != nil {
		t.Fatal(err)
	}
	got := waitGPUPool(t, name, "Listed=False", func(gp *v1alpha1.GPUPool) bool {
		c := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionListed)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.PoolReasonNotInPoolList
	})
	if len(got.Status.Sizes) != 0 || got.Status.Cards != 0 || got.Status.Model != "" || got.Status.CardMemory != nil {
		t.Errorf("figures on an unlisted pool: %+v", got.Status)
	}
	if !got.Spec.Enabled {
		t.Error("the controller changed the spec of an unlisted pool")
	}
}

// A listed pool whose DeviceClass does not exist: no sizes, no cards.
func TestGPUPoolMissingClass(t *testing.T) {
	const missing = "missing-class.example.com"
	f := newStartFixture(t, publishedWith(nil))
	f.p.pools = append(slices.Clone(testPools), missing)
	t.Cleanup(func() {
		_ = adminClient.Delete(context.Background(), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: missing}})
	})
	if err := f.p.publish(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	// Read at once: the running controller does not list this pool and
	// would mark it unlisted at its next publication.
	gp, err := getGPUPool(testCtx(t), missing)
	if err != nil {
		t.Fatal(err)
	}
	if len(gp.Status.Sizes) != 0 || gp.Status.Cards != 0 {
		t.Errorf("figures for a missing class: %+v", gp.Status)
	}
	if c := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionDeviceClassFound); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.PoolReasonDeviceClassNotFound {
		t.Errorf("DeviceClassFound = %+v", c)
	}
	if !gp.Spec.Enabled {
		t.Errorf("created with spec %+v, want enabled", gp.Spec)
	}
}

// The sizes of a pool whose slices vanish are kept during the start-up grace
// and cleared after it, as the ConfigMap keys are.
func TestGPUPoolSizesClearedAfterGrace(t *testing.T) {
	f := newStartFixture(t, publishedWith(nil))
	ctx := testCtx(t)
	waitGPUPool(t, testPoolB, "GPUPool published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "40Gi", "80Gi") })
	f.hide(testPoolB)
	f.p.startupGrace = time.Minute
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	if gp, err := getGPUPool(ctx, testPoolB); err != nil || !sizesAre(gp, "40Gi", "80Gi") {
		t.Fatalf("within the grace: %v %+v", err, gp)
	}
	f.now = f.now.Add(2 * time.Minute)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	gp, err := getGPUPool(ctx, testPoolB)
	if err != nil {
		t.Fatal(err)
	}
	if len(gp.Status.Sizes) != 0 || gp.Status.Cards != 0 {
		t.Errorf("after the grace: %+v", gp.Status)
	}
	if c := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionSlicesSeen); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.PoolReasonNoDevices {
		t.Errorf("SlicesSeen = %+v", c)
	}
}

// Nothing is written when nothing changed: the object's resourceVersion stays.
func TestGPUPoolNoWriteWhenUnchanged(t *testing.T) {
	waitGPUPool(t, testDeviceClass, "GPUPool published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "20Gi", "80Gi") })
	time.Sleep(3 * sizesDebounce) // let a publication in flight finish
	before, err := getGPUPool(testCtx(t), testDeviceClass)
	if err != nil {
		t.Fatal(err)
	}
	publishOnce(t)
	after, err := getGPUPool(testCtx(t), testDeviceClass)
	if err != nil {
		t.Fatal(err)
	}
	if before.ResourceVersion != after.ResourceVersion || !equality.Semantic.DeepEqual(before.Status, after.Status) {
		t.Errorf("a publication with nothing new wrote: resourceVersion %s to %s", before.ResourceVersion, after.ResourceVersion)
	}
}

func TestGPUPoolCRDValidation(t *testing.T) {
	ctx := testCtx(t)
	create := func(name string, spec map[string]any) (*unstructured.Unstructured, error) {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUPool",
			"metadata": map[string]any{"name": name}, "spec": spec,
		}}
		err := adminClient.Create(ctx, u)
		if err == nil {
			t.Cleanup(func() { _ = adminClient.Delete(ctx, u) })
		}
		return u, err
	}
	deny := func(what string, err error, want string) {
		t.Helper()
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want an invalid error containing %q", what, err, want)
		}
	}

	_, err := create("other.example.com", map[string]any{"deviceClassName": "named-differently.example.com"})
	deny("name differs from the class", err, "metadata.name must equal spec.deviceClassName")
	_, err = create("crd-long.example.com", map[string]any{"deviceClassName": "crd-long.example.com", "displayName": strings.Repeat("x", 65)})
	deny("displayName of 65 characters", err, "displayName")
	for _, bad := range []string{"a\x00b", "a\x01b", "a\nb", "a\x7fb"} {
		_, err = create("crd-ctrl.example.com", map[string]any{"deviceClassName": "crd-ctrl.example.com", "displayName": bad})
		deny(fmt.Sprintf("displayName %q", bad), err, "displayName")
	}
	if _, err = create("Crd-Upper.example.com", map[string]any{"deviceClassName": "Crd-Upper.example.com"}); err == nil {
		t.Error("an upper-case class name was accepted")
	}

	// enabled defaults to true; an explicit false stays false.
	u, err := create("crd-default.example.com", map[string]any{"deviceClassName": "crd-default.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedBool(u.Object, "spec", "enabled"); !got {
		t.Errorf("enabled defaulted to %v, want true", got)
	}
	u, err = create("crd-off.example.com", map[string]any{"deviceClassName": "crd-off.example.com", "enabled": false, "displayName": "Ok name"})
	if err != nil {
		t.Fatal(err)
	}
	if got, found, _ := unstructured.NestedBool(u.Object, "spec", "enabled"); !found || got {
		t.Errorf("enabled false became %v (found %v)", got, found)
	}

	// The class never changes.
	if err := unstructured.SetNestedField(u.Object, "crd-default.example.com", "spec", "deviceClassName"); err != nil {
		t.Fatal(err)
	}
	deny("changing the class", adminClient.Update(ctx, u), "immutable")
}
