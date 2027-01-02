package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Unit tests of the publisher's computation.

func TestParsePolicyParams(t *testing.T) {
	got, err := ParsePolicyParams(DefaultPolicyParams)
	if err != nil || got != (types.NamespacedName{Namespace: "opengpuaas", Name: "opengpuaas-policy-params"}) {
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

// TestSizesPublisherWatchBoundsInformerWait: an informer that never syncs
// (a refused list or watch) must not hold Watch, and with it Start and the
// first publication, back for ever, and must not keep the healthy informers
// from getting their handlers: Watch gives up on it after informerTimeout,
// logs, and goes on.
func TestSizesPublisherWatchBoundsInformerWait(t *testing.T) {
	p := &SizesPublisher{informerTimeout: 50 * time.Millisecond}
	c := &sliceHangsCache{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	p.Watch(ctx, c)
	if ctx.Err() != nil || time.Since(start) > 5*time.Second {
		t.Errorf("Watch took %s, want about the informer timeout", time.Since(start))
	}
	// The other five informers (device classes, claims, assignments, the
	// metadata of the nodes outside OpenGPUaaS, pools) got their handlers
	// although the first one failed.
	if got := c.handlers(); len(got) != 5 {
		t.Errorf("handlers added for %v, want the five informers after the failing one", got)
	}
	// The real cache reports a sync that did not finish as a timeout error.
	w := informerWatch{cache: c, timeout: 50 * time.Millisecond, resync: time.Minute}
	if err := w.add(ctx, &resourcev1.ResourceSlice{}, "", toolscache.ResourceEventHandlerFuncs{}); !apierrors.IsTimeout(err) {
		t.Errorf("add with a hanging informer = %v, want a timeout error", err)
	}
}

// sliceHangsCache is a cache whose ResourceSlice informer never syncs:
// GetInformer returns only when its context ends. The others sync at once.
type sliceHangsCache struct {
	cache.Cache
	mu    sync.Mutex
	added []string
}

func (c *sliceHangsCache) GetInformer(ctx context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	if _, ok := obj.(*resourcev1.ResourceSlice); ok {
		<-ctx.Done()
		return nil, apierrors.NewTimeoutError(fmt.Sprintf("failed waiting for %T Informer to sync", obj), 0)
	}
	return recordingInformer{c: c, kind: fmt.Sprintf("%T", obj)}, nil
}

func (c *sliceHangsCache) handlers() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.added)
}

type recordingInformer struct {
	cache.Informer
	c    *sliceHangsCache
	kind string
}

func (i recordingInformer) AddEventHandler(toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	i.c.mu.Lock()
	defer i.c.mu.Unlock()
	i.c.added = append(i.c.added, i.kind)
	return nil, nil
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
	waitCalls := func(n int) {
		t.Helper()
		eventually(t, waitTimeout, fmt.Sprintf("%d calls", n), func(context.Context) (bool, string) {
			got := len(calls.get())
			return got >= n, fmt.Sprintf("%d calls", got)
		})
	}
	callsStay := func(n int, what string) {
		t.Helper()
		consistentlyEvery(t, 3*interval, interval/4, what, func(context.Context) string {
			if got := len(calls.get()); got != n {
				return fmt.Sprintf("%d calls, want %d", got, n)
			}
			return ""
		})
	}
	fail := make(chan bool, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDebounced(ctx, "test", trigger, nil, interval, 4*interval, func(context.Context) error {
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
		time.Sleep(5 * time.Millisecond) // pacing the triggers, not waiting for an effect
	}
	waitCalls(2)
	// No third call: that nothing happens has no observable but the time, so
	// the window is bounded to three intervals, long enough for a call the
	// debounce failed to merge.
	callsStay(2, "burst of 20 triggers")
	got := calls.get()
	if d := got[1].Sub(got[0]); d < interval {
		t.Errorf("calls %s apart, want at least %s", d, interval)
	}

	// A failure is retried without a trigger.
	fail <- true
	notify()
	waitCalls(4)
	got = calls.get()
	if d := got[3].Sub(got[2]); d < interval {
		t.Errorf("retry %s after the failure, want at least %s", d, interval)
	}

	// Nothing more without a trigger.
	callsStay(4, "after the retry, without a trigger")
	cancel()
	<-done
}

// Envtest: the controller publishes the sizes of the suite's pools in the
// status of their GPUPool, never in the parameter ConfigMap, and
// gpureservation-pool-policy refuses a size the pool does not offer and any
// new request or renewal on a pool switched off.

// poolPolicy is the policy that reads GPUPool.
const poolPolicy = "gpureservation-pool-policy"

// poolOffDenial is its refusal for a pool switched off.
func poolOffDenial(pool string) string {
	return "pool " + pool + " is switched off by an administrator"
}

// waitPoolSizes waits until the GPUPool of each suite pool carries the sizes
// the driver publishes for it (see createDeviceClasses).
func waitPoolSizes(t *testing.T) {
	t.Helper()
	for pool, sizes := range map[string][]string{testDeviceClass: {"20Gi", "80Gi"}, testPoolB: {"40Gi", "80Gi"}} {
		waitGPUPool(t, pool, "sizes of "+pool+" published", func(gp *v1alpha1.GPUPool) bool { return sizesAre(gp, sizes...) })
	}
}

// setPoolEnabled switches the pool as an administrator does; the cleanup
// switches it back on.
func setPoolEnabled(t *testing.T, pool string, enabled bool) {
	t.Helper()
	t.Cleanup(func() { patchPoolSpec(t, pool, map[string]any{"enabled": true}) })
	patchPoolSpec(t, pool, map[string]any{"enabled": enabled})
}

// patchParams merge-patches the parameter ConfigMap's data as c.
func patchParams(ctx context.Context, c client.Client, data map[string]any, opts ...client.PatchOption) error {
	body := map[string]any{"data": data}
	return c.Patch(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: policyParamsKey.Namespace, Name: policyParamsKey.Name}},
		client.RawPatch(types.MergePatchType, mustJSON(body)), opts...)
}

// setParamKey sets one key of the parameter ConfigMap as the cluster
// administrator (nil removes it) and restores the installed value when the
// test ends.
func setParamKey(t *testing.T, key string, value any) {
	t.Helper()
	t.Cleanup(func() {
		var old any
		if v, ok := initialParams[key]; ok {
			old = v
		}
		if err := patchParams(context.Background(), adminClient, map[string]any{key: old}); err != nil {
			t.Errorf("restore %s: %v", key, err)
		}
	})
	if err := patchParams(testCtx(t), adminClient, map[string]any{key: value}); err != nil {
		t.Fatalf("set %s: %v", key, err)
	}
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

// wantPoolPolicyDenial checks that err is gpureservation-pool-policy
// refusing with exactly want.
func wantPoolPolicyDenial(t *testing.T, what string, err error, want string) {
	t.Helper()
	wantDeniedWith(t, what, err, want)
	if err != nil && !strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+poolPolicy+"'") {
		t.Errorf("%s: denied by %q, want %s", what, err.Error(), poolPolicy)
	}
}

// TestSizesNotInParams: the sizes are published in the GPUPool status only;
// the parameter ConfigMap keeps what was installed, without sizes.* keys.
func TestSizesNotInParams(t *testing.T) {
	for k := range initialParams {
		if strings.HasPrefix(k, "sizes.") {
			t.Errorf("the ConfigMap of deploy/base has the key %s; sizes are published in GPUPool.status", k)
		}
	}
	waitPoolSizes(t)
	publishOnce(t)
	params, err := readPolicyParams()
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(params, initialParams) {
		t.Errorf("parameters after a publication = %v, want them as installed %v", params, initialParams)
	}
}

// unstructuredAssignment is an assignment whose spec.memory is sent as
// given, an integer for instance, which the typed client cannot send.
func unstructuredAssignment(ns, name, pool string, memory any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUReservation",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec":       map[string]any{"pool": pool, "memory": memory, "duration": "1h"},
	}}
}

func TestPolicyGPUReservationSizes(t *testing.T) {
	waitPoolSizes(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	create := func(pool, memory string) error {
		ga := plainAssignment(ns, "size", time.Hour)
		ga.Spec.Pool, ga.Spec.Memory = pool, sliceOf(memory)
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
				wantPoolPolicyDenial(t, tc.memory+" on "+tc.pool, err, tc.want)
			}
		})
	}

	// spec.memory as an integer: 40Gi in bytes is admitted, 1Gi is not.
	t.Run("integer memory", func(t *testing.T) {
		ctx := testCtx(t)
		wantAllowed(t, "40Gi as an integer",
			alice.Create(ctx, unstructuredAssignment(ns, "int-40gi", testPoolB, int64(42949672960)), client.DryRunAll))
		wantPoolPolicyDenial(t, "1Gi as an integer",
			alice.Create(ctx, unstructuredAssignment(ns, "int-1gi", testPoolB, int64(1073741824)), client.DryRunAll),
			"pool "+testPoolB+" does not offer 1073741824; sizes: 40Gi, 80Gi (nearest larger: 40Gi)")
	})

	// A pool not offered is refused by rule (c) alone.
	err := create("other.example.com", "30Gi")
	wantDeniedWith(t, "pool not offered", err, "spec.pool other.example.com is not offered; pools: "+testPoolList)
}

// TestGPUReservationPolicyRefusesUnparseableMemory (F15): behind the CRD's
// rule (as on a cluster whose CRD is older than its policies),
// gpureservation-static-policy (rule b2, decision 79) refuses a spec.memory
// that is not a quantity, on a pool with a GPUPool and on a listed pool
// without one, which gpureservation-pool-policy never sees.
func TestGPUReservationPolicyRefusesUnparseableMemory(t *testing.T) {
	const extra = "gpu-extra.example.com"
	waitPoolSizes(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ctx := testCtx(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := patchParams(ctx, k8sClient, map[string]any{"pools": initialParams["pools"]}); err != nil {
			t.Errorf("restore pools: %v", err)
		}
	})
	if err := patchParams(ctx, k8sClient, map[string]any{"pools": initialParams["pools"] + "," + extra}); err != nil {
		t.Fatal(err)
	}
	withoutQuantityRule(t, ns)
	const policy = "ValidatingAdmissionPolicy 'gpureservation-static-policy'"
	for _, pool := range []string{testPoolB, extra} {
		eventually(t, waitTimeout, "1e1.5 on "+pool+" refused by gpureservation-static-policy", func(ctx context.Context) (bool, string) {
			err := alice.Create(ctx, unstructuredAssignment(ns, "unparseable", pool, "1e1.5"), client.DryRunAll)
			return err != nil && strings.Contains(err.Error(), policy), fmt.Sprint(err)
		})
		err := alice.Create(ctx, unstructuredAssignment(ns, "unparseable", pool, "1e1.5"), client.DryRunAll)
		wantDeniedWith(t, "1e1.5 on "+pool, err, "spec.memory is not a quantity, for example 40Gi")
	}
}

// memoryRulesPath is where a version of the GPUReservation CRD keeps the
// rules of spec.memory.
var memoryRulesPath = []string{"schema", "openAPIV3Schema", "properties", "spec", "properties", "memory", "x-kubernetes-validations"}

// withoutQuantityRule removes the isQuantity rule of spec.memory from the
// GPUReservation CRD until the test ends, then restores the rules and waits
// until the API server refuses an unparseable spec.memory in ns again.
func withoutQuantityRule(t *testing.T, ns string) {
	t.Helper()
	ctx := testCtx(t)
	var rules []any
	if err := updateMemoryRules(ctx, func(old []any) []any {
		rules = old
		return slices.DeleteFunc(slices.Clone(old), func(r any) bool {
			m, _ := r.(map[string]any)
			rule, _ := m["rule"].(string)
			return strings.Contains(rule, "isQuantity(")
		})
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := updateMemoryRules(ctx, func([]any) []any { return rules }); err != nil {
			t.Errorf("restore the rules of spec.memory: %v", err)
			return
		}
		for {
			err := adminClient.Create(ctx, unstructuredAssignment(ns, "unparseable", testPoolB, "1e1.5"), client.DryRunAll)
			if apierrors.IsInvalid(err) {
				return
			}
			if ctx.Err() != nil {
				t.Errorf("the restored rules of spec.memory are not enforced: last result %v", err)
				return
			}
			time.Sleep(pollEvery)
		}
	})
}

// updateMemoryRules replaces the rules of spec.memory in the GPUReservation
// CRD with change(the current rules).
func updateMemoryRules(ctx context.Context, change func([]any) []any) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
		if err := adminClient.Get(ctx, client.ObjectKey{Name: assignmentCRD}, crd); err != nil {
			return err
		}
		versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
		if err != nil || len(versions) != 1 {
			return fmt.Errorf("CRD versions: %v (%d)", err, len(versions))
		}
		v, ok := versions[0].(map[string]any)
		if !ok {
			return fmt.Errorf("CRD version is a %T", versions[0])
		}
		rules, _, err := unstructured.NestedSlice(v, memoryRulesPath...)
		if err != nil {
			return err
		}
		if err := unstructured.SetNestedSlice(v, change(rules), memoryRulesPath...); err != nil {
			return err
		}
		if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
			return err
		}
		return adminClient.Update(ctx, crd)
	})
}

// TestPoolPolicyUnpublishedSizes: a pool the parameters list whose GPUPool
// has no sizes, or that has no GPUPool at all, is left to the controller
// (UnknownSize, TestAssignmentUnknownSize): admission lets any size through.
// The pool is listed in the parameters only, not in the controller's
// --pools, so the controller keeps its GPUPool without figures.
func TestPoolPolicyUnpublishedSizes(t *testing.T) {
	const extra = "gpu-extra.example.com"
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ctx := testCtx(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := patchParams(ctx, k8sClient, map[string]any{"pools": initialParams["pools"]}); err != nil {
			t.Errorf("restore pools: %v", err)
		}
	})
	if err := patchParams(ctx, k8sClient, map[string]any{"pools": initialParams["pools"] + "," + extra}); err != nil {
		t.Fatal(err)
	}
	ga := plainAssignment(ns, "unpublished", time.Hour)
	ga.Spec.Pool, ga.Spec.Memory = extra, sliceOf("30Gi")
	eventually(t, waitTimeout, "30Gi on a pool without a GPUPool admitted", func(ctx context.Context) (bool, string) {
		err := alice.Create(ctx, ga.DeepCopy(), client.DryRunAll)
		return err == nil, fmt.Sprint(err)
	})

	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: extra}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: extra, Enabled: new(true), Default: new(false)}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), gp) })
	waitGPUPool(t, extra, "the unlisted GPUPool marked", func(gp *v1alpha1.GPUPool) bool {
		return meta.IsStatusConditionFalse(gp.Status.Conditions, v1alpha1.PoolConditionListed)
	})
	wantAllowed(t, "30Gi on a GPUPool without sizes", alice.Create(ctx, ga.DeepCopy(), client.DryRunAll))

	// Switched off, it is refused like any pool (the controller never
	// writes a spec, so this stays).
	patchPoolSpec(t, extra, map[string]any{"enabled": false})
	eventually(t, waitTimeout, "the pool switched off refused", func(ctx context.Context) (bool, string) {
		err := alice.Create(ctx, ga.DeepCopy(), client.DryRunAll)
		return err != nil && strings.HasSuffix(err.Error(), poolOffDenial(extra)), fmt.Sprint(err)
	})
}

// TestPoolPolicyUnlistedPoolNotAdmitted: a GPUPool alone offers nothing. A
// pool missing from the install list is refused by rule (c) whatever its
// GPUPool says, and the controller writes no figure on it
// (TestGPUPoolUnlistedHasNoFigures).
func TestPoolPolicyUnlistedPoolNotAdmitted(t *testing.T) {
	const name = "gpu-unlisted.example.com"
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	ctx := testCtx(t)
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(false)}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), gp) })
	ga := plainAssignment(ns, "unlisted", time.Hour)
	ga.Spec.Pool, ga.Spec.Memory = name, sliceOf("20Gi")
	wantDeniedWith(t, "a pool with a GPUPool but not listed", alice.Create(ctx, ga, client.DryRunAll),
		"spec.pool "+name+" is not offered; pools: "+testPoolList)
}

// TestPolicyParamsControllerReadOnly: the controller's ServiceAccount may
// read the parameters (whole-card marking) and write nothing in them: its
// Role grants get only, and policy-params-protection no longer makes an
// exception for it. Until the sizes moved to GPUPool.status it could patch
// the sizes.* keys; that right is removed, which this test pins.
func TestPolicyParamsControllerReadOnly(t *testing.T) {
	ctx := testCtx(t)
	controller := clientAs(t, controllerIdentity)
	var cm corev1.ConfigMap
	wantAllowed(t, "get by the controller", controller.Get(ctx, policyParamsKey, &cm))

	rbacRefusal := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) || strings.Contains(err.Error(), "denied request") {
			t.Errorf("%s: got %v, want an RBAC refusal", what, err)
		}
	}
	dry := client.DryRunAll
	rbacRefusal("controller patches a sizes key", patchParams(ctx, controller, map[string]any{"sizes." + testPoolB: "40Gi,80Gi"}, dry))
	rbacRefusal("controller patches pools", patchParams(ctx, controller, map[string]any{"pools": testDeviceClass}, dry))
	rbacRefusal("controller updates the ConfigMap", controller.Update(ctx, cm.DeepCopy(), dry))
	rbacRefusal("controller deletes the ConfigMap", controller.Delete(ctx, cm.DeepCopy(), dry))

	// RBAC: no other ConfigMap, even in the namespace.
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: "other-" + randomSuffix(t)}, Data: map[string]string{"k": "v"}}
	if err := adminClient.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), other) })
	rbacRefusal("controller patches another ConfigMap",
		controller.Patch(ctx, other, client.RawPatch(types.MergePatchType, []byte(`{"data":{"k":"w"}}`)), dry))
	if err := controller.Get(ctx, client.ObjectKeyFromObject(other), &corev1.ConfigMap{}); !apierrors.IsForbidden(err) {
		t.Errorf("controller reads another ConfigMap: got %v, want forbidden", err)
	}

	// A ConfigMap editor may not touch a sizes key either, and alice has no
	// access at all.
	editor := clientAs(t, paramsEditorIdentity)
	wantDeniedWith(t, "editor changes a sizes key",
		patchParams(ctx, editor, map[string]any{"sizes." + testPoolB: "1Gi"}, dry), paramsDenial)
	alice := clientAs(t, aliceIdentity)
	if err := patchParams(ctx, alice, map[string]any{"timedMaximum.default": "8760h"}, dry); !apierrors.IsForbidden(err) {
		t.Errorf("alice changes timedMaximum.default: got %v, want forbidden", err)
	}

	// The policy, not only RBAC: with a Role that grants the controller
	// patch on the parameters, policy-params-protection still refuses it.
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: policyParamsKey.Namespace, Name: "envtest-controller-params-patch"},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"},
			ResourceNames: []string{policyParamsKey.Name}, Verbs: []string{"patch"}}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: role.Namespace, Name: role.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "opengpuaas-controller", Namespace: "opengpuaas"}},
	}
	for _, obj := range []client.Object{role, binding} {
		if err := adminClient.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = adminClient.Delete(context.Background(), obj) })
	}
	sizesPatch := func(ctx context.Context) error {
		return patchParams(ctx, controller, map[string]any{"sizes." + testPoolB: "40Gi,80Gi"}, dry)
	}
	eventually(t, waitTimeout, "the Role is in effect", func(ctx context.Context) (bool, string) {
		err := sizesPatch(ctx)
		return err == nil || strings.Contains(err.Error(), "denied request"), fmt.Sprint(err)
	})
	err := sizesPatch(ctx)
	wantDeniedWith(t, "controller patches a sizes key with a Role that grants patch", err, paramsDenial)
	if err != nil && !strings.Contains(err.Error(), "ValidatingAdmissionPolicy 'policy-params-protection'") {
		t.Errorf("denied by %q, want policy-params-protection", err.Error())
	}
}

// TestPolicyGPUReservationSizeUpdates covers the pool policy on UPDATE. The
// CRD makes spec.memory and spec.pool immutable, so a changed size or pool is
// refused by the schema before admission. Once an assignment is reserved, its
// pool may be switched off: a new request and a renewal are refused, while a
// user's metadata-only update and the controller removing its release
// finalizer still pass, so the release never hangs.
func TestPolicyGPUReservationSizeUpdates(t *testing.T) {
	waitPoolSizes(t)
	requirePoolBFree(t)
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	grantPool(t, ns, testPoolB, 10)
	ctx := testCtx(t)

	ga := plainAssignment(ns, "resized", time.Hour)
	ga.Spec.Pool, ga.Spec.Memory = testPoolB, sliceOf("40Gi")
	if err := alice.Create(ctx, ga); err != nil {
		t.Fatalf("create 40Gi on pool b: %v", err)
	}
	waitForAssignment(t, ga, "finalizer added", func(g *v1alpha1.GPUReservation) bool { return len(g.Finalizers) > 0 })

	for _, tc := range []struct {
		what   string
		mutate func(*v1alpha1.GPUReservation)
		want   string
	}{
		{"memory to a size not offered", func(g *v1alpha1.GPUReservation) { g.Spec.Memory = sliceOf("30Gi") }, "memory is immutable"},
		{"pool to one without the size", func(g *v1alpha1.GPUReservation) { g.Spec.Pool = testDeviceClass }, "pool is immutable"},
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

	// An administrator switches pool b off.
	setPoolEnabled(t, testPoolB, false)
	probe := plainAssignment(ns, "probe", time.Hour)
	probe.Spec.Pool, probe.Spec.Memory = testPoolB, sliceOf("40Gi")
	eventually(t, waitTimeout, "admission sees the pool switched off", func(ctx context.Context) (bool, string) {
		err := alice.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		return err != nil && strings.HasSuffix(err.Error(), poolOffDenial(testPoolB)), fmt.Sprint(err)
	})
	wantPoolPolicyDenial(t, "new request on the pool switched off", alice.Create(ctx, probe.DeepCopy(), client.DryRunAll), poolOffDenial(testPoolB))
	wantPoolPolicyDenial(t, "renewal on the pool switched off",
		updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour} }),
		poolOffDenial(testPoolB))
	// A shortening moves the expiry earlier: it is not a renewal, and the
	// controller applies it whatever the switch says.
	wantAllowed(t, "shortening on the pool switched off",
		updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: 30 * time.Minute} }, client.DryRunAll))
	wantAllowed(t, "a request on another pool", alice.Create(ctx, plainAssignment(ns, "other-pool", time.Hour), client.DryRunAll))

	wantAllowed(t, "user adds a label to an assignment of the pool switched off",
		updateAs(ctx, alice, ga, func(g *v1alpha1.GPUReservation) {
			if g.Labels == nil {
				g.Labels = map[string]string{}
			}
			g.Labels["team"] = "a"
		}))

	// Release: the controller removes its finalizer with a metadata-only
	// UPDATE, which the pool policy must let through.
	if err := alice.Delete(ctx, ga); err != nil {
		t.Fatalf("delete: %v", err)
	}
	releaseAssignment(t, ga)
}

// TestGPUPoolSizesBounded: a GPUPool lists at most 64 sizes (CRD), which
// bounds the work of the pool policy per request (it refuses more anyway).
func TestGPUPoolSizesBounded(t *testing.T) {
	const name = "gpu-many.example.com"
	ctx := testCtx(t)
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(false)}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), gp) })
	var many []string
	for i := 1; i <= 65; i++ {
		many = append(many, fmt.Sprintf("%dGi", i))
	}
	body := mustJSON(map[string]any{"status": map[string]any{"sizes": many}})
	err := adminClient.Status().Patch(ctx, gp, client.RawPatch(types.MergePatchType, body))
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "sizes") {
		t.Errorf("65 sizes in the status: got %v, want the CRD's refusal", err)
	}
}

// TestReservationPublicationEvents: the gauge counts persisted Queued status,
// including changes that previously left the combined waiting predicate true.
func TestReservationPublicationEvents(t *testing.T) {
	queued := queueAssignment("queued", "pool-a", 0, v1alpha1.PhasePending, v1alpha1.ReasonQueued)
	capacity := queueAssignment("queued", "pool-a", 0, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
	placed := queueAssignment("queued", "pool-a", 0, v1alpha1.PhaseReserved, v1alpha1.ReasonReserved)
	moved := queued.DeepCopy()
	moved.Spec.Pool = "pool-b"
	deleting := queued.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	message := queued.DeepCopy()
	message.Status.Conditions[0].Message = "new position"
	for _, tc := range []struct {
		name      string
		old, next *v1alpha1.GPUReservation
		want      bool
	}{
		{"enters queue", &placed, &queued, true},
		{"leaves queue", &queued, &placed, true},
		{"queued to capacity", &queued, &capacity, true},
		{"capacity to queued", &capacity, &queued, true},
		{"pool changes", &queued, moved, true},
		{"deletion begins", &queued, deleting, true},
		{"message alone", &queued, message, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &SizesPublisher{trigger: make(chan struct{}, 1)}
			p.reservationPublicationEvents().OnUpdate(tc.old, tc.next)
			got := false
			select {
			case <-p.trigger:
				got = true
			default:
			}
			if got != tc.want {
				t.Errorf("publication notified = %t, want %t", got, tc.want)
			}
		})
	}
}
