package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// transformOf returns the cache transform CacheOptions sets for objects of
// obj's type, the default one when the type has none of its own.
func transformOf(t *testing.T, opts cache.Options, obj any) toolscache.TransformFunc {
	t.Helper()
	for o, by := range opts.ByObject {
		if reflect.TypeOf(o) == reflect.TypeOf(obj) && by.Transform != nil {
			return by.Transform
		}
	}
	if opts.DefaultTransform == nil {
		t.Fatalf("no cache transform for %T", obj)
	}
	return opts.DefaultTransform
}

// junk is what a namespace user may add to an object's metadata: the
// managedFields of their writes and up to 256 KiB of annotations and labels
// (F3, F8).
func junk(m *metav1.ObjectMeta) {
	m.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationApply}}
	m.Annotations = map[string]string{"example.com/junk": strings.Repeat("x", 250<<10)}
	m.Labels = map[string]string{"example.com/junk": "x"}
}

// TestCacheTransformReservation (F3): the cached GPUReservation keeps what
// the controller reads (the reclaim mark, spec, status, finalizers) and
// drops the managedFields, the labels and every other annotation, so a
// tenant's junk metadata costs the controller nothing.
func TestCacheTransformReservation(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", Finalizers: []string{Finalizer}},
		Spec:       v1alpha1.GPUReservationSpec{Pool: testDeviceClass},
		Status:     v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved},
	}
	junk(&ga.ObjectMeta)
	ga.Annotations[v1alpha1.AnnotationReclaim] = `{"at":"2026-12-04T10:00:00Z","reason":"maintenance"}`
	ga.Annotations["opengpuaas.io/other"] = strings.Repeat("y", 250<<10)
	// Owner references are user metadata too (review M2): thousands fit in
	// an object.
	for i := range 1000 {
		ga.OwnerReferences = append(ga.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap",
			Name: fmt.Sprint("junk-", i), UID: types.UID(fmt.Sprint("u-", i))})
	}
	out, err := transformOf(t, CacheOptions(policyParamsKey, testPools), ga)(ga)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := out.(*v1alpha1.GPUReservation)
	if !ok {
		t.Fatalf("transform returned %T", out)
	}
	if got.ManagedFields != nil || got.Labels != nil || got.OwnerReferences != nil {
		t.Errorf("managedFields %v, labels %v, %d owner references: want none", got.ManagedFields, got.Labels, len(got.OwnerReferences))
	}
	if want := map[string]string{v1alpha1.AnnotationReclaim: ga.Annotations[v1alpha1.AnnotationReclaim]}; !reflect.DeepEqual(got.Annotations, want) {
		t.Errorf("annotations %d kept, want only the reclaim mark", len(got.Annotations))
	}
	if got.Spec.Pool != testDeviceClass || got.Status.Phase != v1alpha1.PhaseReserved || len(got.Finalizers) != 1 {
		t.Errorf("spec, status or finalizers changed: %+v", got)
	}
	// A reclaim mark too long to be a valid one is dropped too.
	long := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		v1alpha1.AnnotationReclaim: strings.Repeat("z", maxKeptAnnotation+1)}}}
	if out, _ := transformOf(t, CacheOptions(policyParamsKey, testPools), long)(long); len(out.(*v1alpha1.GPUReservation).Annotations) != 0 {
		t.Error("an oversized reclaim mark is kept")
	}
}

// TestReadChangedPredicate (audit C-5): an update of a GPUReservation that
// changes only what the cache drops (labels, owner references, an annotation
// other than the reclaim mark) does not reconcile it, so a tenant's metadata
// writes no longer repeat the pod reads of its claim; every change of what
// the controller reads does, and so does a resync.
func TestReadChangedPredicate(t *testing.T) {
	trim := transformOf(t, CacheOptions(policyParamsKey, testPools), &v1alpha1.GPUReservation{})
	cached := func(ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
		t.Helper()
		out, err := trim(ga.DeepCopy())
		if err != nil {
			t.Fatal(err)
		}
		return out.(*v1alpha1.GPUReservation)
	}
	old := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", ResourceVersion: "1", Generation: 1,
			Finalizers: []string{Finalizer}, Labels: map[string]string{"example.com/l": "1"},
			Annotations: map[string]string{"example.com/a": "1"}},
		Spec:   v1alpha1.GPUReservationSpec{Pool: testDeviceClass, Duration: &metav1.Duration{Duration: time.Hour}},
		Status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved},
	}
	edit := func(f func(*v1alpha1.GPUReservation)) *v1alpha1.GPUReservation {
		n := old.DeepCopy()
		n.ResourceVersion = "2"
		f(n)
		return n
	}
	p := readChangedPredicate()
	for _, tt := range []struct {
		name string
		n    *v1alpha1.GPUReservation
		want bool
	}{
		{"label", edit(func(n *v1alpha1.GPUReservation) { n.Labels["example.com/l"] = "2" }), false},
		{"annotation", edit(func(n *v1alpha1.GPUReservation) { n.Annotations["example.com/a"] = "2" }), false},
		{"owner reference", edit(func(n *v1alpha1.GPUReservation) {
			n.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "u"}}
		}), false},
		{"resync", edit(func(n *v1alpha1.GPUReservation) { n.ResourceVersion = "1" }), true},
		{"spec", edit(func(n *v1alpha1.GPUReservation) {
			n.Generation, n.Spec.Duration = 2, &metav1.Duration{Duration: 2 * time.Hour}
		}), true},
		{"status", edit(func(n *v1alpha1.GPUReservation) { n.Status.Phase = v1alpha1.PhaseExpired }), true},
		{"reclaim mark", edit(func(n *v1alpha1.GPUReservation) {
			n.Annotations[v1alpha1.AnnotationReclaim] = `{"at":"2026-12-04T10:00:00Z","reason":"maintenance"}`
		}), true},
		{"deletion", edit(func(n *v1alpha1.GPUReservation) { n.DeletionTimestamp = ptr.To(metav1.Now()) }), true},
		{"finalizer", edit(func(n *v1alpha1.GPUReservation) { n.Finalizers = nil }), true},
	} {
		if got := p.Update(event.UpdateEvent{ObjectOld: cached(old), ObjectNew: cached(tt.n)}); got != tt.want {
			t.Errorf("update of the %s: %v, want %v", tt.name, got, tt.want)
		}
	}
	if !p.Create(event.CreateEvent{Object: old}) || !p.Delete(event.DeleteEvent{Object: old}) {
		t.Error("create and delete must pass")
	}
}

// TestCacheTransformClaim (F8): a claim of a listed pool, which only the
// controller can write (gpu-claim-write-protection), keeps its spec, status,
// own labels and annotations; any other claim carrying the label is cut down
// to its identity, whatever owner reference it claims, so it costs a few
// hundred bytes and names no pool.
func TestCacheTransformClaim(t *testing.T) {
	ga := queueAssignment("a", testDeviceClass, 0, v1alpha1.PhasePending, "")
	owned := queueClaim(&ga, true)
	junk(&owned.ObjectMeta)
	owned.Labels = objectLabels(&ga)
	owned.Annotations[AnnotationPreferredCard] = "GPU-0"
	owned.Spec = buildClaim(&ga, testDeviceClass, testDriver, nil).Spec
	transform := transformOf(t, CacheOptions(policyParamsKey, testPools), owned)
	out, err := transform(owned.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	got := out.(*resourcev1.ResourceClaim)
	if got.ManagedFields != nil || len(got.Annotations) != 1 || got.Annotations[AnnotationPreferredCard] != "GPU-0" {
		t.Errorf("the pool claim's metadata: managedFields %v, annotations %d", got.ManagedFields, len(got.Annotations))
	}
	if claimClass(got) != testDeviceClass || len(got.Status.ReservedFor) != 1 || got.Labels[LabelPartOf] != PartOfValue {
		t.Errorf("the pool claim lost what the controller reads: %+v", got)
	}

	// A tenant's claim with the label, a forged owner reference to a
	// reservation it can read, and a class outside the pools.
	forged := owned.DeepCopy()
	junk(&forged.ObjectMeta)
	forged.Labels[LabelPartOf] = PartOfValue
	forged.OwnerReferences = append(forged.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "u"})
	forged.Finalizers = []string{"example.com/junk"}
	forged.Spec.Devices.Requests[0].Exactly.DeviceClassName = "tenant.example.com"
	forged.Spec.Devices.Requests[0].Exactly.Selectors = []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: strings.Repeat("true && ", 1000) + "true"}}}
	out, err = transform(forged)
	if err != nil {
		t.Fatal(err)
	}
	got = out.(*resourcev1.ResourceClaim)
	if !reflect.DeepEqual(got.Spec, resourcev1.ResourceClaimSpec{}) || !reflect.DeepEqual(got.Status, resourcev1.ResourceClaimStatus{}) {
		t.Error("a claim of no listed pool keeps its spec or status")
	}
	if got.ManagedFields != nil || got.Annotations != nil || got.Finalizers != nil ||
		!reflect.DeepEqual(got.Labels, map[string]string{LabelPartOf: PartOfValue}) {
		t.Errorf("a claim of no listed pool keeps metadata: labels %v, annotations %d, finalizers %v",
			got.Labels, len(got.Annotations), got.Finalizers)
	}
	if ref := metav1.GetControllerOf(got); len(got.OwnerReferences) != 1 || ref == nil || ref.Kind != "GPUReservation" {
		t.Errorf("owner references %v, want the controller reference only", got.OwnerReferences)
	}
	if got.Name != forged.Name || got.Namespace != forged.Namespace || got.UID != forged.UID {
		t.Error("the identity of the claim changed")
	}
}

// TestTenantClaimReachesNoHandler (F8, F10), on the live cluster: with a
// reservation on pool b's waiting list, a namespace user's claim labelled as
// the portal's, with no owner reference and no request, reaches the
// controller's cache stripped of its junk, and none of the claim watches
// requeues anything for it. Before, its empty class stood for every pool:
// each change of it requeued every queued and waiting reservation.
func TestTenantClaimReachesNoHandler(t *testing.T) {
	ns := newNamespace(t, true)
	fillPoolB40(t, ns)
	waiting := createAssignment(t, ns, "tenant-claim-waits", time.Hour, onPool(testPoolB, "40Gi"))
	t.Cleanup(func() { releaseAssignment(t, waiting) })
	waitPlace(t, waiting, 1, 1)

	claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "tenant-claim", Namespace: newNamespace(t, true),
		Labels:      map[string]string{LabelPartOf: PartOfValue},
		Annotations: map[string]string{"example.com/junk": strings.Repeat("x", 64<<10)},
	}}
	// Written as the control plane: gpu-claim-write-protection refuses a
	// user's claim with no request today, by an evaluation error of its
	// requestsGPU variable; the controller must not depend on that.
	ctx := testCtx(t)
	if err := k8sClient.Create(ctx, claim); err != nil {
		t.Fatalf("create the tenant's claim: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), claim) })
	var cached resourcev1.ResourceClaim
	eventually(t, waitTimeout, "the tenant's claim in the controller's cache", func(ctx context.Context) (bool, string) {
		err := testReconciler.client.Get(ctx, client.ObjectKeyFromObject(claim), &cached)
		return err == nil, fmt.Sprint(err)
	})
	if cached.Annotations != nil || cached.ManagedFields != nil {
		t.Errorf("the cached tenant claim keeps %d annotations and %d managedFields entries", len(cached.Annotations), len(cached.ManagedFields))
	}
	for name, mapper := range map[string]func(context.Context, client.Object) []reconcile.Request{
		"queuedForClaim": testReconciler.queuedForClaim, "noCapacityAssignmentsForClaim": testReconciler.noCapacityAssignmentsForClaim,
		"heldOfTeamForClaim": testReconciler.heldOfTeamForClaim,
	} {
		if got := requestNames(mapper(ctx, &cached)); len(got) != 0 {
			t.Errorf("%s of the tenant's claim requeued %v, want none", name, got)
		}
	}
}

// TestClientOptionsKeepHistoriesUncached: the manager's client never caches
// the usage histories, so no Get through it starts an informer for them
// (decision 38, F3, F8); the controller's RBAC grants no list or watch
// either (TestControllerClusterRoleHasNoDeleteCollection).
func TestClientOptionsKeepHistoriesUncached(t *testing.T) {
	opts := ClientOptions()
	if opts.Cache == nil {
		t.Fatal("ClientOptions sets no cache options")
	}
	for _, want := range []client.Object{&v1alpha1.GPUUsageHistory{}, &v1alpha1.GPUPoolHistory{}} {
		found := false
		for _, o := range opts.Cache.DisableFor {
			found = found || reflect.TypeOf(o) == reflect.TypeOf(want)
		}
		if !found {
			t.Errorf("ClientOptions caches %T; want it in DisableFor", want)
		}
	}
}

// TestHistoryStepSetting: --usage-history-step defaults to 5 minutes and
// takes 30 seconds to 5 minutes that divide an hour.
func TestHistoryStepSetting(t *testing.T) {
	base := Config{Pools: []string{"p.example.com"}, AllocationPodImage: "img"}
	c := base
	if err := c.Validate(); err != nil || c.HistoryStep != v1alpha1.HistoryFineStep {
		t.Errorf("default step: %s, %v; want %s", c.HistoryStep, err, v1alpha1.HistoryFineStep)
	}
	for step, ok := range map[time.Duration]bool{30 * time.Second: true, time.Minute: true, 10 * time.Second: false,
		10 * time.Minute: false, 70 * time.Second: false} {
		c = base
		c.HistoryStep = step
		if err := c.Validate(); (err == nil) != ok {
			t.Errorf("step %s: %v, want accepted %v", step, err, ok)
		}
	}
}
