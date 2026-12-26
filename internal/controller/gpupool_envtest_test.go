package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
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
	p := NewSizesPublisher(nil, adminClient, Config{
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
		{testPoolC, testModelC, []string{"80Gi"}, 2},
	} {
		gp := waitGPUPool(t, c.pool, "GPUPool of "+c.pool, func(gp *v1alpha1.GPUPool) bool {
			return sizesAre(gp, c.sizes...) && meta.IsStatusConditionTrue(gp.Status.Conditions, v1alpha1.PoolConditionSlicesSeen)
		})
		if !gp.Spec.SwitchedOn(false) || gp.Spec.DeviceClassName != c.pool || gp.Spec.DisplayName != "" {
			t.Errorf("%s spec %+v, want enabled with the class name and no display name", c.pool, gp.Spec)
		}
		if gp.Status.Cards != c.cards || gp.Status.Model != c.model {
			t.Errorf("%s status %+v, want %d cards of %s", c.pool, gp.Status, c.cards, c.model)
		}
		if gp.Status.CardMemory == nil || gp.Status.CardMemory.Cmp(resource.MustParse("80Gi")) != 0 {
			t.Errorf("%s card memory %v, want 80Gi", c.pool, gp.Status.CardMemory)
		}
		if gp.Status.ReadableName != c.model+" 80 GB" || gp.Status.ObservedGeneration != gp.Generation {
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
	if gp.Spec.SwitchedOn(false) || gp.Spec.DisplayName != "Pool B" {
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
	if !gp.Spec.SwitchedOn(false) || gp.Spec.DisplayName != "" {
		t.Errorf("recreated spec %+v, want the defaults", gp.Spec)
	}
}

// An object whose pool is not listed is never offered: a condition says so
// and no figure stays.
func TestGPUPoolUnlistedHasNoFigures(t *testing.T) {
	const name = "unlisted.example.com"
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(false)}}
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
	if !got.Spec.SwitchedOn(false) {
		t.Error("the controller changed the spec of an unlisted pool")
	}
}

// A listed pool whose DeviceClass does not exist: no sizes, no cards.
func TestGPUPoolMissingClass(t *testing.T) {
	const missing = "missing-class.example.com"
	f := newStartFixture(t)
	f.p.pools = append(slices.Clone(testPools), missing)
	rec := &statusRecorder{Client: adminClient}
	f.p.writer = rec
	t.Cleanup(func() {
		_ = adminClient.Delete(context.Background(), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: missing}})
	})
	if err := f.p.publish(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	// The running controller does not list this pool and marks it unlisted
	// at its next publication: judge what this publisher wrote, not what
	// the cluster holds by the time it is read.
	created, status := rec.created[missing], rec.status[missing]
	if created == nil || status == nil {
		t.Fatalf("created %v, status written %v", created, status)
	}
	if len(status.Sizes) != 0 || status.Cards != 0 {
		t.Errorf("figures for a missing class: %+v", status)
	}
	if c := meta.FindStatusCondition(status.Conditions, v1alpha1.PoolConditionDeviceClassFound); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.PoolReasonDeviceClassNotFound {
		t.Errorf("DeviceClassFound = %+v", c)
	}
	if !created.Spec.SwitchedOn(false) {
		t.Errorf("created with spec %+v, want enabled", created.Spec)
	}
}

// The sizes of a pool whose slices vanish are kept during the start-up grace
// and cleared after it.
func TestGPUPoolSizesClearedAfterGrace(t *testing.T) {
	f := newStartFixture(t)
	rec := &statusRecorder{Client: adminClient}
	f.p.writer = rec
	ctx := testCtx(t)
	waitGPUPool(t, testPoolB, "GPUPool published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "40Gi", "80Gi") })
	f.hide(testPoolB)
	f.p.startupGrace = time.Minute
	// The running controller still sees the slices and restores the figures
	// at its next publication: judge what this publisher wrote.
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	if st := rec.status[testPoolB]; st != nil {
		t.Fatalf("within the grace the status was written: %+v", st)
	}
	f.now = f.now.Add(2 * time.Minute)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	st := rec.status[testPoolB]
	if st == nil {
		t.Fatal("after the grace nothing was written")
	}
	if len(st.Sizes) != 0 || st.Cards != 0 {
		t.Errorf("after the grace: %+v", st)
	}
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionSlicesSeen); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.PoolReasonNoDevices {
		t.Errorf("SlicesSeen = %+v", c)
	}
}

// A pool already seen with sizes keeps them through one empty inventory (a
// driver pod restarting in a DaemonSet rollout) and loses them only when a
// second inventory, at least sizesEmptyConfirm later, is still empty.
func TestGPUPoolSizesKeptThroughOneEmptyInventory(t *testing.T) {
	f := newStartFixture(t)
	rec := &statusRecorder{Client: adminClient}
	f.p.writer = rec
	ctx := testCtx(t)
	waitGPUPool(t, testPoolB, "GPUPool published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "40Gi", "80Gi") })
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	// Past the start-up grace, which protects only pools never seen.
	f.now = f.now.Add(sizesStartupGrace)
	emptyOnce := func(what string) {
		t.Helper()
		f.hide(testPoolB)
		rec.status = nil
		if err := f.p.publish(ctx); err != nil {
			t.Fatal(err)
		}
		if st := rec.status[testPoolB]; st != nil {
			t.Fatalf("%s: one empty inventory wrote the status: %+v", what, st)
		}
	}
	emptyOnce("first loss")
	if f.graceFire == nil || f.graceAfter != sizesEmptyConfirm {
		t.Errorf("refresh armed = %v after %v, want one after %v", f.graceFire != nil, f.graceAfter, sizesEmptyConfirm)
	}

	// The slices come back: the next loss starts over.
	f.hide()
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(sizesEmptyConfirm)
	emptyOnce("loss after the slices came back")

	f.now = f.now.Add(sizesEmptyConfirm)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	st := rec.status[testPoolB]
	if st == nil {
		t.Fatal("a second empty inventory wrote nothing")
	}
	if len(st.Sizes) != 0 || st.Cards != 0 {
		t.Errorf("after the second empty inventory: %+v", st)
	}
}

// Each pool's empty inventory arms its own refresh: a second pool turning
// empty later does not stop the first pool's, which would delay its clearing
// to the second pool's time.
func TestGPUPoolEmptyConfirmRefreshPerPool(t *testing.T) {
	f := newStartFixture(t)
	f.p.writer = &statusRecorder{Client: adminClient}
	type armed struct {
		after   time.Duration
		stopped bool
	}
	var refreshes []*armed
	f.p.armGrace = func(d time.Duration, _ func()) func() {
		a := &armed{after: d}
		if d == sizesEmptyConfirm {
			refreshes = append(refreshes, a)
		}
		return func() { a.stopped = true }
	}
	ctx := testCtx(t)
	waitGPUPool(t, testDeviceClass, "GPUPool published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "20Gi", "80Gi") })
	waitGPUPool(t, testPoolB, "GPUPool published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "40Gi", "80Gi") })
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(sizesStartupGrace)
	f.hide(testDeviceClass)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(sizesEmptyConfirm / 2)
	f.hide(testDeviceClass, testPoolB)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	if len(refreshes) != 2 {
		t.Fatalf("%d refreshes armed after %v, want one per pool turned empty", len(refreshes), sizesEmptyConfirm)
	}
	if refreshes[0].stopped {
		t.Error("the second pool's empty inventory stopped the first pool's refresh")
	}
}

// Nothing is written when nothing changed: the object's resourceVersion stays.
func TestGPUPoolNoWriteWhenUnchanged(t *testing.T) {
	waitGPUPool(t, testDeviceClass, "GPUPool published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "20Gi", "80Gi") })
	before := settledGPUPool(t, testDeviceClass)
	publishOnce(t)
	after, err := getGPUPool(testCtx(t), testDeviceClass)
	if err != nil {
		t.Fatal(err)
	}
	if before.ResourceVersion != after.ResourceVersion || !equality.Semantic.DeepEqual(before.Status, after.Status) {
		t.Errorf("a publication with nothing new wrote: resourceVersion %s to %s", before.ResourceVersion, after.ResourceVersion)
	}
}

// settledGPUPool returns the pool once its resourceVersion has stayed the
// same for three debounce intervals: no publication of the manager's
// publisher is in flight any more. Nothing else shows that a run that writes
// nothing has finished, so the window is bounded by it and by waitTimeout.
// It polls four times per debounce interval, not at pollEvery: the window is
// seconds long and every poll is an API call.
func settledGPUPool(t *testing.T, name string) *v1alpha1.GPUPool {
	t.Helper()
	var settled *v1alpha1.GPUPool
	var since time.Time
	deadline := time.Now().Add(waitTimeout)
	for {
		gp, err := getGPUPool(testCtx(t), name)
		if err != nil {
			t.Fatalf("the GPUPool settled: %v", err)
		}
		if settled == nil || settled.ResourceVersion != gp.ResourceVersion {
			settled, since = gp, time.Now()
		}
		if time.Since(since) >= 3*sizesDebounce {
			return settled
		}
		if time.Now().After(deadline) {
			t.Fatalf("the GPUPool did not settle within %s; resourceVersion %s", waitTimeout, gp.ResourceVersion)
		}
		time.Sleep(sizesDebounce / 4)
	}
}

// statusRecorder passes everything through and keeps the objects the publisher
// created and the last status it wrote for each pool.
type statusRecorder struct {
	client.Client
	created map[string]*v1alpha1.GPUPool
	status  map[string]*v1alpha1.GPUPoolStatus
}

func (r *statusRecorder) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := r.Client.Create(ctx, obj, opts...); err != nil {
		return err
	}
	if gp, ok := obj.(*v1alpha1.GPUPool); ok {
		if r.created == nil {
			r.created = map[string]*v1alpha1.GPUPool{}
		}
		r.created[gp.Name] = gp.DeepCopy()
	}
	return nil
}

func (r *statusRecorder) Status() client.SubResourceWriter {
	return recordingStatus{r.Client.Status(), r}
}

type recordingStatus struct {
	client.SubResourceWriter
	r *statusRecorder
}

func (w recordingStatus) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if gp, ok := obj.(*v1alpha1.GPUPool); ok {
		if w.r.status == nil {
			w.r.status = map[string]*v1alpha1.GPUPoolStatus{}
		}
		st := gp.Status.DeepCopy()
		w.r.status[gp.Name] = st
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

// A status edited by someone else is repaired within the debounce, not at the
// next resync.
func TestGPUPoolForeignStatusEditIsRepaired(t *testing.T) {
	waitGPUPool(t, testDeviceClass, "GPUPool published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, "20Gi", "80Gi") })
	settledGPUPool(t, testDeviceClass)
	body := mustJSON(map[string]any{"status": map[string]any{"sizes": []string{"1Gi"}}})
	err := adminClient.Status().Patch(testCtx(t), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: testDeviceClass}}, client.RawPatch(types.MergePatchType, body))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, 4*sizesDebounce+waitTimeout/4, "the foreign status restored", func(ctx context.Context) (bool, string) {
		gp, err := getGPUPool(ctx, testDeviceClass)
		if err != nil {
			return false, err.Error()
		}
		return sizesAre(gp, "20Gi", "80Gi"), fmt.Sprintf("status %+v", gp.Status)
	})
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
	// The bytes of U+202E, U+2066, U+200B, U+FEFF, U+0085 and U+009F.
	for _, bad := range []string{"a\xe2\x80\xaeb", "a\xe2\x81\xa6b", "a\xe2\x80\x8bb", "a\xef\xbb\xbfb", "a\xc2\x85b", "a\xc2\x9fb"} {
		_, err = create("crd-ctrl.example.com", map[string]any{"deviceClassName": "crd-ctrl.example.com", "displayName": bad})
		deny(fmt.Sprintf("displayName %q", bad), err, "displayName")
	}
	if _, err = create("crd-accent.example.com", map[string]any{"deviceClassName": "crd-accent.example.com", "displayName": "Beschleuniger Grün – 80 Gi, É"}); err != nil {
		t.Errorf("an accented display name was refused: %v", err)
	}
	if _, err = create("Crd-Upper.example.com", map[string]any{"deviceClassName": "Crd-Upper.example.com"}); err == nil {
		t.Error("an upper-case class name was accepted")
	}

	// enabled left out stays left out, so that it can be told from true; an
	// explicit false stays false.
	u, err := create("crd-default.example.com", map[string]any{"deviceClassName": "crd-default.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if got, found, _ := unstructured.NestedBool(u.Object, "spec", "enabled"); found {
		t.Errorf("enabled left out became %v", got)
	}
	// A readable name may be as long as a pool name (253), not only a display name.
	long := strings.Repeat("n", 200)
	longBody := mustJSON(map[string]any{"status": map[string]any{"readableName": long}})
	if err := adminClient.Status().Patch(ctx, u, client.RawPatch(types.MergePatchType, longBody)); err != nil {
		t.Errorf("a readable name of 200 characters was refused: %v", err)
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

// TestGPUPoolLevelCRD: a pool opened by a service level is not a default
// pool; the level is a label value; lifetimeLimit takes the quantity markers
// of teamQuota, on the pool and on a team's override.
func TestGPUPoolLevelCRD(t *testing.T) {
	ctx := testCtx(t)
	create := func(name string, spec map[string]any) error {
		spec["deviceClassName"] = name
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUPool",
			"metadata": map[string]any{"name": name}, "spec": spec,
		}}
		err := adminClient.Create(ctx, u)
		if err == nil {
			t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), u) })
		}
		return err
	}
	deny := func(what string, err error, want string) {
		t.Helper()
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want an invalid error containing %q", what, err, want)
		}
	}
	const levelDefault = "a pool opened by a service level is not a default pool: set default to false"
	deny("level on a default pool", create("lvl-default.example.com", map[string]any{"level": "gold", "default": true}), levelDefault)
	deny("level on a pool created without default (it must be written)", create("lvl-nodef.example.com", map[string]any{"level": "gold"}), levelDefault)
	if err := create("lvl-gold.example.com", map[string]any{"level": "gold", "default": false, "lifetimeLimit": "40Gi"}); err != nil {
		t.Errorf("a gold pool, not default, with a lifetime limit: %v", err)
	}
	if err := create("lvl-empty.example.com", map[string]any{"level": "", "default": true}); err != nil {
		t.Errorf("an empty level on a default pool: %v", err)
	}
	deny("a level that is not a label value", create("lvl-bad.example.com", map[string]any{"level": "gold level", "default": false}), "spec.level")
	deny("a level of 64 characters", create("lvl-long.example.com", map[string]any{"level": strings.Repeat("g", 64), "default": false}), "spec.level")
	if err := create("lvl-zero.example.com", map[string]any{"lifetimeLimit": "0"}); err != nil {
		t.Errorf("lifetimeLimit 0: %v", err)
	}
	deny("lifetimeLimit -1", create("lvl-neg.example.com", map[string]any{"lifetimeLimit": "-1"}), "should match")
	deny("lifetimeLimit -1 as a number", create("lvl-negn.example.com", map[string]any{"lifetimeLimit": int64(-1)}),
		"lifetimeLimit must be a non-negative quantity")
	deny("lifetimeLimit of 33 characters", create("lvl-longq.example.com", map[string]any{"lifetimeLimit": strings.Repeat("1", 33)}), "spec.lifetimeLimit")

	team := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUTeam",
		"metadata": map[string]any{"name": "lvl-team"},
		"spec": map[string]any{"team": "lvl-team", "enabled": true, "pools": []any{
			map[string]any{"pool": "p", "lifetimeLimit": int64(-1)},
			map[string]any{"pool": "q", "lifetimeLimit": "-1"},
		}},
	}}
	err := adminClient.Create(ctx, team)
	deny("negative lifetime limits in a GPUTeam", err, "lifetimeLimit must be a non-negative quantity")
	deny("negative lifetime limits in a GPUTeam", err, "should match")
}

// sharingStatus makes a pool of its own (a DeviceClass that selects the
// driver of the same name, and one slice with devices), publishes it and
// returns the status the publisher wrote. The suite's pools are untouched.
func sharingStatus(t *testing.T, name string, class func(*resourcev1.DeviceClass), devices ...resourcev1.Device) *v1alpha1.GPUPoolStatus {
	t.Helper()
	ctx := testCtx(t)
	dc := &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{{
			CEL: &resourcev1.CELDeviceSelector{Expression: fmt.Sprintf("device.driver == %q", name)},
		}}},
	}
	class(dc)
	sl := testSlice(name, "sharing-pool", devices...)
	for _, o := range []client.Object{dc, sl} {
		if err := adminClient.Create(ctx, o); err != nil {
			t.Fatalf("create %T %s: %v", o, name, err)
		}
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), o) })
	}
	f := newStartFixture(t)
	f.p.pools = append(slices.Clone(testPools), name)
	rec := &statusRecorder{Client: adminClient}
	f.p.writer = rec
	t.Cleanup(func() {
		_ = adminClient.Delete(context.Background(), &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}})
	})
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	// The running controller does not list this pool: judge what this
	// publisher wrote, not what the cluster holds by the time it is read.
	st := rec.status[name]
	if st == nil {
		t.Fatalf("no status written for %s", name)
	}
	return st
}

// A DeviceClass that carries a device configuration: SharingSafe is False
// with the reason DriverConfig, and the message names the class.
func TestGPUPoolSharingUnsafeWithClassConfig(t *testing.T) {
	const name = "sharing-config.example.com"
	st := sharingStatus(t, name, func(dc *resourcev1.DeviceClass) {
		dc.Spec.Config = []resourcev1.DeviceClassConfiguration{{DeviceConfiguration: resourcev1.DeviceConfiguration{
			Opaque: &resourcev1.OpaqueDeviceConfiguration{Driver: name, Parameters: runtime.RawExtension{Raw: []byte(`{"sharing":"timeSlicing"}`)}},
		}}}
	}, testDevice("d-0", testModelA, "GPU-0", "20Gi"))
	condition(t, *st, v1alpha1.PoolConditionSharingSafe, metav1.ConditionFalse, v1alpha1.PoolReasonDriverConfig)
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionSharingSafe); !strings.Contains(c.Message, name) {
		t.Errorf("the message %q does not name the class", c.Message)
	}
}

// A device that the driver lets several requests allocate: SharingSafe is
// False with the reason SharedDevices and the message counts devices. The
// control plane must keep the field (feature DRAConsumableCapacity); when it
// drops it, the inventory's reading is covered by inventory
// TestBuildSharingFacts and the test says so.
func TestGPUPoolSharingUnsafeWithSharedDevices(t *testing.T) {
	const name = "sharing-shared.example.com"
	shared := testDevice("d-shared", testModelA, "GPU-0", "20Gi")
	shared.AllowMultipleAllocations = ptr.To(true)
	st := sharingStatus(t, name, func(*resourcev1.DeviceClass) {}, testDevice("d-0", testModelA, "GPU-0", "20Gi"), shared)
	var stored resourcev1.ResourceSlice
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: name + "-sharing-pool"}, &stored); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(stored.Spec.Devices, func(d resourcev1.Device) bool { return ptr.Deref(d.AllowMultipleAllocations, false) }) {
		t.Skip("the envtest API server drops allowMultipleAllocations (DRAConsumableCapacity is off): see inventory TestBuildSharingFacts")
	}
	condition(t, *st, v1alpha1.PoolConditionSharingSafe, metav1.ConditionFalse, v1alpha1.PoolReasonSharedDevices)
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.PoolConditionSharingSafe); !strings.Contains(c.Message, "1 device") {
		t.Errorf("the message %q does not count the device", c.Message)
	}
}

// A clean pool is SharingSafe, and the suite's own pools are.
func TestGPUPoolSharingSafe(t *testing.T) {
	gp := waitGPUPool(t, testDeviceClass, "SharingSafe published", func(gp *v1alpha1.GPUPool) bool {
		return meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionSharingSafe) != nil
	})
	condition(t, gp.Status, v1alpha1.PoolConditionSharingSafe, metav1.ConditionTrue, v1alpha1.PoolReasonSharingSafe)
}

// TestGPUPoolWholeCardOnlyCardsCRD: the cards reserved for whole-card use
// apply to a Sliced pool only (a mode left out is Sliced), hold at most 64
// values of at most 64 characters without a comma or a control character,
// and hold no value twice.
func TestGPUPoolWholeCardOnlyCardsCRD(t *testing.T) {
	ctx := testCtx(t)
	create := func(name string, spec map[string]any) error {
		spec["deviceClassName"] = name
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUPool",
			"metadata": map[string]any{"name": name}, "spec": spec,
		}}
		err := adminClient.Create(ctx, u)
		if err == nil {
			t.Cleanup(func() { _ = adminClient.Delete(context.WithoutCancel(ctx), u) })
		}
		return err
	}
	deny := func(what string, err error, want string) {
		t.Helper()
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want an invalid error containing %q", what, err, want)
		}
	}
	many := func(n int, long bool) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprintf("GPU-%d", i)
			if long {
				out[i] = fmt.Sprintf("GPU-%060d", i)
			}
		}
		return out
	}
	const slicedOnly = "wholeCardOnlyCards applies to a Sliced pool only"
	if err := create("wco-sliced.example.com", map[string]any{"mode": "Sliced", "wholeCardOnlyCards": []any{"GPU-1", "GPU-2"}}); err != nil {
		t.Errorf("cards on a Sliced pool: %v", err)
	}
	if err := create("wco-nomode.example.com", map[string]any{"wholeCardOnlyCards": []any{"GPU-1"}}); err != nil {
		t.Errorf("cards on a pool with no mode (Sliced by default): %v", err)
	}
	if err := create("wco-whole-empty.example.com", map[string]any{"mode": "WholeCard", "wholeCardOnlyCards": []any{}}); err != nil {
		t.Errorf("an empty list on a WholeCard pool: %v", err)
	}
	deny("cards on a WholeCard pool", create("wco-whole.example.com", map[string]any{"mode": "WholeCard", "wholeCardOnlyCards": []any{"GPU-1"}}), slicedOnly)
	if err := create("wco-64.example.com", map[string]any{"wholeCardOnlyCards": many(64, true)}); err != nil {
		t.Errorf("64 values of 64 characters: %v", err)
	}
	deny("65 values", create("wco-65.example.com", map[string]any{"wholeCardOnlyCards": many(65, false)}), "spec.wholeCardOnlyCards")
	deny("a value of 65 characters", create("wco-long.example.com", map[string]any{"wholeCardOnlyCards": []any{strings.Repeat("g", 65)}}), "spec.wholeCardOnlyCards")
	deny("an empty value", create("wco-empty.example.com", map[string]any{"wholeCardOnlyCards": []any{""}}), "should match")
	deny("a value with a comma", create("wco-comma.example.com", map[string]any{"wholeCardOnlyCards": []any{"GPU-1,GPU-2"}}), "should match")
	deny("a value with a control character", create("wco-ctl.example.com", map[string]any{"wholeCardOnlyCards": []any{"GPU-\n1"}}), "should match")
	deny("a value twice", create("wco-dup.example.com", map[string]any{"wholeCardOnlyCards": []any{"GPU-1", "GPU-1"}}), "Duplicate value")

	// The rule holds on update too: a mode change cannot leave cards behind.
	gp, err := getGPUPool(ctx, "wco-sliced.example.com")
	if err != nil {
		t.Fatal(err)
	}
	gp.Spec.Mode = v1alpha1.PoolModeWholeCard
	deny("switching a pool that holds cards to WholeCard", adminClient.Update(ctx, gp), slicedOnly)
}

// TestPublishKeepsNoReservations (F3): a publication reads every
// GPUReservation for the queue gauge and status.maintenance, and lets the
// set go once the GPUPool statuses are written: the publisher does not hold
// a second copy of the whole stock between two publications.
func TestPublishKeepsNoReservations(t *testing.T) {
	createAssignment(t, newNamespace(t, true), "published", time.Hour)
	p := NewSizesPublisher(nil, adminClient, Config{
		Pools: testPools, ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute,
	})
	p.reader = adminClient
	if err := p.publish(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	if p.reservations != nil || p.reservationsKnown {
		t.Errorf("after a publication the publisher keeps %d reservations (known %v), want none", len(p.reservations), p.reservationsKnown)
	}
}
