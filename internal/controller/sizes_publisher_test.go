package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/inventory"
)

// Unit tests of the publisher's computation.

func TestParsePolicyParams(t *testing.T) {
	got, err := ParsePolicyParams(DefaultPolicyParams)
	if err != nil || got != (types.NamespacedName{Namespace: "dra-gpu-portal", Name: "dra-gpu-portal-policy-params"}) {
		t.Errorf("ParsePolicyParams(default) = %v, %v", got, err)
	}
	if got, err := ParsePolicyParams(""); err != nil || got.Name != "" {
		t.Errorf("ParsePolicyParams(\"\") = %v, %v, want the zero name", got, err)
	}
	for _, bad := range []string{"name", "/name", "ns/", "a/b/c"} {
		if _, err := ParsePolicyParams(bad); err == nil {
			t.Errorf("ParsePolicyParams(%q) accepted", bad)
		}
	}
}

// TestDesiredSizes builds pools from slices whose devices give the same
// sizes in other spellings and orders: the values are canonical and
// ascending, and a pool without sizes or without a DeviceClass has no key.
func TestDesiredSizes(t *testing.T) {
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "pool-x"}}
	sl := testSlice("x.example.com", "node-x",
		testDevice("d-0", "m", "c", "81920Mi"),
		testDevice("d-1", "m", "c", "20480Mi"),
		testDevice("d-2", "m", "c", "40Gi"),
		testDevice("d-3", "m", "c", "42949672960"), // 40Gi again, in bytes: one size
		testDevice("d-4", "m", "c", "20Gi"))
	x, err := inventory.Build(context.Background(), class, "x.example.com", []resourcev1.ResourceSlice{*sl}, nil, inventory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := inventory.Build(context.Background(), class, "none.example.com", []resourcev1.ResourceSlice{*sl}, nil, inventory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := desiredSizes(map[string]*inventory.Pool{"x.example.com": x, "empty.example.com": empty, "noclass.example.com": nil})
	want := map[string]string{"sizes.x.example.com": "20Gi,40Gi,80Gi"}
	if !maps.Equal(got, want) {
		t.Errorf("desiredSizes = %v, want %v", got, want)
	}
}

func TestDiffSizes(t *testing.T) {
	data := map[string]string{
		"pools":                     "a.example.com,b.example.com",
		"maxDuration":               "168h",
		"sizes.a.example.com":       "20Gi,80Gi",
		"sizes.b.example.com":       "40Gi",
		"sizes.removed.example.com": "10Gi",
	}
	want := map[string]string{
		"sizes.a.example.com": "20Gi,80Gi", // unchanged
		"sizes.b.example.com": "40Gi,80Gi", // changed
		"sizes.c.example.com": "10Gi",      // new
	}
	got := diffSizes(data, want)
	wantChanges := []sizesChange{
		{Key: "sizes.b.example.com", Old: "40Gi", New: "40Gi,80Gi"},
		{Key: "sizes.c.example.com", New: "10Gi"},
		{Key: "sizes.removed.example.com", Old: "10Gi", Removed: true},
	}
	if fmt.Sprint(got) != fmt.Sprint(wantChanges) {
		t.Errorf("diffSizes = %+v, want %+v", got, wantChanges)
	}
	if got := diffSizes(want, want); len(got) != 0 {
		t.Errorf("no change expected, got %+v", got)
	}
	// Other keys are never removed, even with nothing to publish.
	if got := diffSizes(map[string]string{"pools": "a", "sizes.": "x"}, nil); fmt.Sprint(got) != fmt.Sprint([]sizesChange{{Key: "sizes.", Old: "x", Removed: true}}) {
		t.Errorf("diffSizes with nothing wanted = %+v", got)
	}
}

func TestSizesPatch(t *testing.T) {
	body, err := sizesPatch("42", []sizesChange{
		{Key: "sizes.b.example.com", Old: "40Gi", New: "40Gi,80Gi"},
		{Key: "sizes.old.example.com", Old: "10Gi", Removed: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"data":{"sizes.b.example.com":"40Gi,80Gi","sizes.old.example.com":null},"metadata":{"resourceVersion":"42"}}`
	if string(body) != want {
		t.Errorf("patch = %s, want %s", body, want)
	}
}

// callLog records the times fn was called.
type callLog struct {
	mu    sync.Mutex
	times []time.Time
}

func (c *callLog) add() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.times = append(c.times, time.Now())
}

func (c *callLog) get() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.times...)
}

// TestRunDebounced: a burst of triggers gives one call now and one after the
// interval; calls are never closer than the interval; a failure is retried
// without a trigger.
func TestRunDebounced(t *testing.T) {
	const interval = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trigger := make(chan struct{}, 1)
	notify := func() {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}
	var calls callLog
	fail := make(chan bool, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDebounced(ctx, trigger, nil, interval, 4*interval, func(context.Context) error {
			calls.add()
			select {
			case f := <-fail:
				if f {
					return errors.New("injected")
				}
			default:
			}
			return nil
		})
	}()

	// A burst: the first trigger calls at once, the rest merge into one call
	// an interval later.
	for range 20 {
		notify()
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(3 * interval)
	got := calls.get()
	if len(got) != 2 {
		t.Fatalf("burst of 20 triggers: %d calls, want 2", len(got))
	}
	if d := got[1].Sub(got[0]); d < interval {
		t.Errorf("calls %s apart, want at least %s", d, interval)
	}

	// A failure is retried without a trigger.
	fail <- true
	notify()
	time.Sleep(4 * interval)
	got = calls.get()
	if len(got) != 4 {
		t.Fatalf("after a failure: %d calls, want 4 (failed call and its retry)", len(got))
	}
	if d := got[3].Sub(got[2]); d < interval {
		t.Errorf("retry %s after the failure, want at least %s", d, interval)
	}

	// Nothing more without a trigger.
	time.Sleep(3 * interval)
	if n := len(calls.get()); n != 4 {
		t.Errorf("%d calls without a trigger, want 4", n)
	}
	cancel()
	<-done
}

// Envtest: the controller publishes the sizes of the suite's pools, and
// gpuassignment-policy refuses a size the pool does not offer.

// publishedSizes are the sizes keys the suite's pools must have (see
// createDeviceClasses).
var publishedSizes = map[string]string{
	"sizes." + testDeviceClass: "20Gi,80Gi",
	"sizes." + testPoolB:       "40Gi,80Gi",
}

func sizesKeys(data map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range data {
		if strings.HasPrefix(k, SizesKeyPrefix) {
			out[k] = v
		}
	}
	return out
}

// waitForPublishedSizes waits until the parameter ConfigMap holds exactly
// publishedSizes as sizes keys, and its other keys as installed.
func waitForPublishedSizes(t *testing.T) {
	t.Helper()
	eventually(t, waitTimeout, "sizes published", func(ctx context.Context) (bool, string) {
		var cm corev1.ConfigMap
		if err := adminClient.Get(ctx, policyParamsKey, &cm); err != nil {
			return false, err.Error()
		}
		others := maps.Clone(cm.Data)
		maps.DeleteFunc(others, func(k, _ string) bool { return strings.HasPrefix(k, SizesKeyPrefix) })
		return maps.Equal(sizesKeys(cm.Data), publishedSizes) && maps.Equal(others, initialParams), fmt.Sprint(cm.Data)
	})
}

// patchParams merge-patches the parameter ConfigMap's data as c.
func patchParams(ctx context.Context, c client.Client, data map[string]any, opts ...client.PatchOption) error {
	body := map[string]any{"data": data}
	return c.Patch(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyParamsKey.Namespace, Name: policyParamsKey.Name}},
		client.RawPatch(types.MergePatchType, mustJSON(body)), opts...)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// wantDeniedWith checks that err is an admission denial whose message is
// exactly want.
func wantDeniedWith(t *testing.T, what string, err error, want string) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("%s: allowed, want denied with %q", what, want)
	case !apierrors.IsForbidden(err):
		t.Errorf("%s: got %v, want a forbidden error with %q", what, err, want)
	case !strings.HasSuffix(err.Error(), "denied request: "+want):
		t.Errorf("%s: got %q, want the message %q", what, err.Error(), want)
	}
}

func TestSizesPublished(t *testing.T) {
	if got := sizesKeys(initialParams); len(got) != 0 {
		t.Errorf("the ConfigMap of deploy/base has sizes keys %v; only the controller writes them", got)
	}
	waitForPublishedSizes(t)
}

// unstructuredAssignment is an assignment whose spec.memory is sent as
// given, an integer for instance, which the typed client cannot send.
func unstructuredAssignment(ns, name, pool string, memory any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUAssignment",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       map[string]any{"pool": pool, "memory": memory, "duration": "1h"},
	}}
}

func TestPolicyGPUAssignmentSizes(t *testing.T) {
	waitForPublishedSizes(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	create := func(pool, memory string) error {
		ga := plainAssignment(ns, "size", time.Hour)
		ga.Spec.Pool, ga.Spec.Memory = pool, resource.MustParse(memory)
		return alice.Create(testCtx(t), ga, client.DryRunAll)
	}
	// The API server reads the parameters asynchronously.
	eventually(t, waitTimeout, "30Gi on pool b denied at admission", func(context.Context) (bool, string) {
		err := create(testPoolB, "30Gi")
		return err != nil && strings.Contains(err.Error(), "does not offer"), fmt.Sprint(err)
	})

	cases := []struct {
		pool, memory, want string // want empty: admitted
	}{
		{testPoolB, "30Gi", "pool " + testPoolB + " does not offer 30Gi; sizes: 40Gi, 80Gi (nearest larger: 40Gi)"},
		{testPoolB, "120Gi", "pool " + testPoolB + " does not offer 120Gi; sizes: 40Gi, 80Gi"},
		{testPoolB, "10Gi", "pool " + testPoolB + " does not offer 10Gi; sizes: 40Gi, 80Gi (nearest larger: 40Gi)"},
		{testPoolB, "40Gi", ""},
		{testPoolB, "40960Mi", ""},
		{testPoolB, "80Gi", ""},
		{testDeviceClass, "20Gi", ""},
		{testDeviceClass, "30Gi", "pool " + testDeviceClass + " does not offer 30Gi; sizes: 20Gi, 80Gi (nearest larger: 80Gi)"},
	}
	for _, tc := range cases {
		t.Run(tc.pool+"-"+tc.memory, func(t *testing.T) {
			err := create(tc.pool, tc.memory)
			if tc.want == "" {
				wantAllowed(t, tc.memory+" on "+tc.pool, err)
			} else {
				wantDeniedWith(t, tc.memory+" on "+tc.pool, err, tc.want)
			}
		})
	}

	// spec.memory as an integer: 40Gi in bytes is admitted, 1Gi is not.
	t.Run("integer memory", func(t *testing.T) {
		ctx := testCtx(t)
		wantAllowed(t, "40Gi as an integer",
			alice.Create(ctx, unstructuredAssignment(ns, "int-40gi", testPoolB, int64(42949672960)), client.DryRunAll))
		wantDeniedWith(t, "1Gi as an integer",
			alice.Create(ctx, unstructuredAssignment(ns, "int-1gi", testPoolB, int64(1073741824)), client.DryRunAll),
			"pool "+testPoolB+" does not offer 1073741824; sizes: 40Gi, 80Gi (nearest larger: 40Gi)")
	})

	// A pool not offered is refused by rule (c) alone.
	err := create("other.example.com", "30Gi")
	wantDeniedWith(t, "pool not offered", err, "spec.pool other.example.com is not offered; pools: "+testDeviceClass+", "+testPoolB)
}

// TestPolicySizesMissingKeyLeftToController: without the pool's sizes key
// (not published yet) admission lets an unknown size through, and the
// controller refuses it with UnknownSize, the second line of defence.
func TestPolicySizesMissingKeyLeftToController(t *testing.T) {
	waitForPublishedSizes(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	grantPool(t, ns, testPoolB, 10)
	key := "sizes." + testPoolB
	removeKey := func(ctx context.Context) error {
		return patchParams(ctx, k8sClient, map[string]any{key: nil})
	}
	t.Cleanup(func() {
		// Put the key back as the controller wrote it; the controller
		// publishes again only when a slice changes or on its resync.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := patchParams(ctx, k8sClient, map[string]any{key: publishedSizes[key]}); err != nil {
			t.Errorf("restore %s: %v", key, err)
		}
	})

	ga := plainAssignment(ns, "unpublished", time.Hour)
	ga.Spec.Pool, ga.Spec.Memory = testPoolB, resource.MustParse("30Gi")
	eventually(t, waitTimeout, "30Gi on pool b admitted without its sizes key", func(ctx context.Context) (bool, string) {
		// Removed again each time, in case the publisher has just put it back.
		if err := removeKey(ctx); err != nil {
			return false, err.Error()
		}
		// A create that timed out on the client may have been stored.
		err := alice.Create(ctx, ga.DeepCopy())
		return err == nil || apierrors.IsAlreadyExists(err), fmt.Sprint(err)
	})
	got := waitForAssignment(t, ga, "phase Failed, reason UnknownSize", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonUnknownSize)
	})
	want := "pool " + testPoolB + " does not offer 30Gi; sizes: 40Gi, 80Gi (nearest larger: 40Gi)"
	if msg := reservedCondition(got).Message; msg != want {
		t.Errorf("UnknownSize message = %q, want %q", msg, want)
	}
	assertNoClaim(t, ga)
	releaseAssignment(t, ga)
}

// TestPolicyParamsSizesWriters: the controller's ServiceAccount may change
// the sizes.* keys and nothing else of the parameters, and no other
// ConfigMap; everyone else is as before.
func TestPolicyParamsSizesWriters(t *testing.T) {
	waitForPublishedSizes(t)
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	controllerDenial := "the GPU portal controller may change only the sizes.* keys of the policy parameters"

	var cm corev1.ConfigMap
	wantAllowed(t, "get by the controller", controller.Get(ctx, policyParamsKey, &cm))

	dry := client.DryRunAll
	wantAllowed(t, "controller changes a sizes key",
		patchParams(ctx, controller, map[string]any{"sizes." + testPoolB: "40Gi,80Gi,160Gi"}, dry))
	wantAllowed(t, "controller adds a sizes key",
		patchParams(ctx, controller, map[string]any{"sizes.new.example.com": "10Gi"}, dry))
	wantAllowed(t, "controller removes a sizes key",
		patchParams(ctx, controller, map[string]any{"sizes." + testDeviceClass: nil}, dry))
	// The publisher patches; its Role grants no update.
	edited := cm.DeepCopy()
	edited.Data["sizes."+testPoolB] = "80Gi"
	if err := controller.Update(ctx, edited, dry); !apierrors.IsForbidden(err) || strings.Contains(err.Error(), "denied request") {
		t.Errorf("update by the controller: got %v, want an RBAC refusal", err)
	}

	for _, tc := range []struct {
		what string
		data map[string]any
	}{
		{"pools", map[string]any{"pools": testDeviceClass + ",evil.example.com"}},
		{"maxDuration", map[string]any{"maxDuration": "8760h"}},
		{"a new key", map[string]any{"extra": "x"}},
		{"removing a key", map[string]any{"optInLabel": nil}},
		{"pools along with sizes", map[string]any{"pools": testDeviceClass, "sizes." + testPoolB: "80Gi"}},
	} {
		wantDeniedWith(t, "controller changes "+tc.what, patchParams(ctx, controller, tc.data, dry), controllerDenial)
	}
	binary := map[string]any{"binaryData": map[string]any{"blob": "eA=="}}
	err := controller.Patch(ctx, cm.DeepCopy(), client.RawPatch(types.MergePatchType, mustJSON(binary)), dry)
	wantDeniedWith(t, "controller adds binaryData", err, controllerDenial)
	err = controller.Patch(ctx, cm.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"immutable":true}`)), dry)
	wantDeniedWith(t, "controller makes the ConfigMap immutable", err, controllerDenial)
	for what, patch := range map[string]string{
		"adds a label":             `{"metadata":{"labels":{"x":"y"}}}`,
		"adds an annotation":       `{"metadata":{"annotations":{"x":"y"}}}`,
		"adds a finalizer":         `{"metadata":{"finalizers":["example.com/hold"]}}`,
		"adds an owner reference":  `{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"Namespace","name":"default","uid":"00000000-0000-0000-0000-000000000001"}]}}`,
		"adds a label with a size": `{"metadata":{"labels":{"x":"y"}},"data":{"sizes.gpu-b.example.com":"80Gi"}}`,
	} {
		err := controller.Patch(ctx, cm.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(patch)), dry)
		wantDeniedWith(t, "controller "+what, err, controllerDenial)
	}
	if err := controller.Delete(ctx, cm.DeepCopy(), dry); !apierrors.IsForbidden(err) {
		t.Errorf("delete by the controller: got %v, want forbidden", err)
	}

	// RBAC: no other ConfigMap, even in the namespace.
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "dra-gpu-portal", Name: "other-" + randomSuffix(t)}, Data: map[string]string{"k": "v"}}
	if err := adminClient.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), other) })
	err = controller.Patch(ctx, other, client.RawPatch(types.MergePatchType, []byte(`{"data":{"k":"w"}}`)), dry)
	if !apierrors.IsForbidden(err) || strings.Contains(err.Error(), "denied request") {
		t.Errorf("controller patches another ConfigMap: got %v, want an RBAC refusal", err)
	}
	if err := controller.Get(ctx, client.ObjectKeyFromObject(other), &corev1.ConfigMap{}); !apierrors.IsForbidden(err) {
		t.Errorf("controller reads another ConfigMap: got %v, want forbidden", err)
	}

	// A ConfigMap editor may not touch the sizes keys either, and alice has
	// no access at all.
	editor := clientAs(t, paramsEditorIdentity)
	wantDeniedWith(t, "editor changes a sizes key",
		patchParams(ctx, editor, map[string]any{"sizes." + testPoolB: "1Gi"}, dry), paramsDenial)
	alice := clientAs(t, aliceIdentity)
	if err := patchParams(ctx, alice, map[string]any{"sizes." + testPoolB: "1Gi"}, dry); !apierrors.IsForbidden(err) {
		t.Errorf("alice changes a sizes key: got %v, want forbidden", err)
	}
	if err := patchParams(ctx, alice, map[string]any{"maxDuration": "8760h"}, dry); !apierrors.IsForbidden(err) {
		t.Errorf("alice changes maxDuration: got %v, want forbidden", err)
	}
}

// TestSizesPublisherMissingParams runs a publisher against a ConfigMap that
// does not exist yet: it fails without publishing, reports the absence once
// (later attempts return errReported, which runDebounced logs at debug
// level only), and publishes once the ConfigMap exists, touching no other
// key.
func TestSizesPublisherMissingParams(t *testing.T) {
	ctx := testCtx(t)
	ns := newNamespaceWithoutPools(t, false)
	key := types.NamespacedName{Namespace: ns, Name: "params-" + randomSuffix(t)}
	p := NewSizesPublisher(nil, adminClient, adminClient, key, Config{
		Pools: testPools, ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute,
	})
	p.reader = adminClient

	for i := range 2 {
		err := p.publish(ctx)
		if !errors.Is(err, errReported) || !p.paramsMissing {
			t.Fatalf("attempt %d without the ConfigMap: err=%v missing=%v, want errReported and missing", i, err, p.paramsMissing)
		}
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Data: map[string]string{"pools": "kept", "sizes.gone.example.com": "1Gi"}}
	if err := adminClient.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := p.publish(ctx); err != nil || p.paramsMissing {
		t.Fatalf("with the ConfigMap: err=%v missing=%v", err, p.paramsMissing)
	}
	if err := adminClient.Get(ctx, key, cm); err != nil {
		t.Fatal(err)
	}
	want := maps.Clone(publishedSizes)
	want["pools"] = "kept"
	if !maps.Equal(cm.Data, want) {
		t.Errorf("data = %v, want %v", cm.Data, want)
	}
}

// TestPolicyGPUAssignmentSizeUpdates covers rule (f) on UPDATE. The CRD
// makes spec.memory and spec.pool immutable, so a changed size or pool is
// refused by the schema before admission: rule (f) only has to never refuse
// an UPDATE that keeps them. The case that matters: once an assignment is
// reserved, its size may disappear from sizes.<pool> (the driver changed);
// a user's metadata-only update and the controller removing its release
// finalizer must still pass, so the release never hangs.
func TestPolicyGPUAssignmentSizeUpdates(t *testing.T) {
	waitForPublishedSizes(t)
	requirePoolBFree(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	grantPool(t, ns, testPoolB, 10)
	ctx := testCtx(t)

	ga := plainAssignment(ns, "resized", time.Hour)
	ga.Spec.Pool, ga.Spec.Memory = testPoolB, resource.MustParse("40Gi")
	if err := alice.Create(ctx, ga); err != nil {
		t.Fatalf("create 40Gi on pool b: %v", err)
	}
	waitForAssignment(t, ga, "finalizer added", func(g *v1alpha1.GPUAssignment) bool { return len(g.Finalizers) > 0 })

	for _, tc := range []struct {
		what   string
		mutate func(*v1alpha1.GPUAssignment)
		want   string
	}{
		{"memory to a size not offered", func(g *v1alpha1.GPUAssignment) { g.Spec.Memory = resource.MustParse("30Gi") }, "memory is immutable"},
		{"pool to one without the size", func(g *v1alpha1.GPUAssignment) { g.Spec.Pool = testDeviceClass }, "pool is immutable"},
	} {
		err := updateAs(ctx, alice, ga, tc.mutate)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("update of %s: got %v, want the CRD's %q", tc.what, err, tc.want)
		}
	}
	// The typed client would send 40960Mi as 40Gi, an unchanged object; a
	// raw patch sends the string as written. The CRD compares the strings.
	err := alice.Patch(ctx, ga.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"memory":"40960Mi"}}`)))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "memory is immutable") {
		t.Errorf("update of memory from 40Gi to 40960Mi: got %v, want the CRD's \"memory is immutable\"", err)
	}

	reserveOn(t, ga, "gpu-0-partition-0")

	// The driver no longer lists 40Gi for pool b: narrowed by a policy
	// administrator, as the publisher would after a slice change.
	key := "sizes." + testPoolB
	policyAdmin := clientAs(t, policyAdminIdentity)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := patchParams(ctx, policyAdmin, map[string]any{key: publishedSizes[key]}); err != nil {
			t.Errorf("restore %s: %v", key, err)
		}
	})
	probe := plainAssignment(ns, "probe", time.Hour)
	probe.Spec.Pool, probe.Spec.Memory = testPoolB, resource.MustParse("40Gi")
	eventually(t, waitTimeout, "admission sees the narrowed sizes", func(ctx context.Context) (bool, string) {
		// Narrowed again each time, in case the publisher has just put
		// the sizes back.
		if err := patchParams(ctx, policyAdmin, map[string]any{key: "80Gi"}); err != nil {
			return false, err.Error()
		}
		err := alice.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		return err != nil && strings.HasSuffix(err.Error(), "pool "+testPoolB+" does not offer 40Gi; sizes: 80Gi (nearest larger: 80Gi)"), fmt.Sprint(err)
	})

	wantAllowed(t, "user adds a label to an assignment whose size is no longer listed",
		updateAs(ctx, alice, ga, func(g *v1alpha1.GPUAssignment) {
			if g.Labels == nil {
				g.Labels = map[string]string{}
			}
			g.Labels["team"] = "a"
		}))

	// Release: the controller removes its finalizer with a metadata-only
	// UPDATE, which rule (f) must let through.
	if err := alice.Delete(ctx, ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	releaseAssignment(t, ga)
}

// TestPolicySizesTooMany: a sizes key with more than 64 sizes is refused
// with a message naming the key, which bounds the work of rule (f).
func TestPolicySizesTooMany(t *testing.T) {
	waitForPublishedSizes(t)
	alice := clientAs(t, aliceIdentity)
	policyAdmin := clientAs(t, policyAdminIdentity)
	ns := policyNamespace(t, true, nil)
	key := "sizes." + testPoolB
	var many []string
	for i := 1; i <= 65; i++ {
		many = append(many, fmt.Sprintf("%dGi", i))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := patchParams(ctx, policyAdmin, map[string]any{key: publishedSizes[key]}); err != nil {
			t.Errorf("restore %s: %v", key, err)
		}
	})
	ga := plainAssignment(ns, "many", time.Hour)
	ga.Spec.Pool, ga.Spec.Memory = testPoolB, resource.MustParse("40Gi")
	want := "the policy parameters list 65 sizes for pool " + testPoolB + ", more than 64: ask an administrator to check the key " +
		key + " of the policy parameters"
	eventually(t, waitTimeout, "65 sizes refused", func(ctx context.Context) (bool, string) {
		if err := patchParams(ctx, policyAdmin, map[string]any{key: strings.Join(many, ",")}); err != nil {
			return false, err.Error()
		}
		err := alice.Create(ctx, ga.DeepCopy(), client.DryRunAll)
		return err != nil && strings.HasSuffix(err.Error(), "denied request: "+want), fmt.Sprint(err)
	})
}
