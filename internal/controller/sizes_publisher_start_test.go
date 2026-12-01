package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Tests of the publisher at controller start, when the driver may not have
// (re)published its ResourceSlices yet. publish is driven directly.

// hidingReader lists no ResourceSlice of the drivers in hidden, like an
// informer cache that has not received them yet.
type hidingReader struct {
	client.Client
	hidden map[string]bool
}

func (c *hidingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if sl, ok := list.(*resourcev1.ResourceSliceList); ok {
		kept := sl.Items[:0]
		for _, s := range sl.Items {
			if !c.hidden[s.Spec.Driver] {
				kept = append(kept, s)
			}
		}
		sl.Items = kept
	}
	return nil
}

// patchCounter counts the patches the publisher writes; the first failFirst
// of them fail with a conflict, without writing.
type patchCounter struct {
	client.Client
	n         atomic.Int32
	failFirst int32
}

func (c *patchCounter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if c.n.Add(1) <= c.failFirst {
		return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("concurrent edit"))
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

type startFixture struct {
	p      *SizesPublisher
	reader *hidingReader
	writer *patchCounter
	key    types.NamespacedName
	now    time.Time
	driver map[string]string // pool -> driver
	// graceAfter and graceFire are what the publisher armed for the end of
	// the grace.
	graceAfter time.Duration
	graceFire  func()
}

// newStartFixture builds a publisher on a ConfigMap holding data; nil data
// creates no ConfigMap. Its pool metrics are restored when the test ends.
func newStartFixture(t *testing.T, data map[string]string) *startFixture {
	t.Helper()
	ctx := testCtx(t)
	ns := newNamespaceWithoutPools(t, false)
	f := &startFixture{key: types.NamespacedName{Namespace: ns, Name: "params-" + randomSuffix(t)}, now: time.Now(), driver: map[string]string{}}
	if data != nil {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: f.key.Name}, Data: data}
		if err := adminClient.Create(ctx, cm); err != nil {
			t.Fatal(err)
		}
	}
	for _, pool := range testPools {
		var class resourcev1.DeviceClass
		if err := adminClient.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
			t.Fatal(err)
		}
		f.driver[pool] = DriverName(&class)
	}
	f.reader = &hidingReader{Client: adminClient, hidden: map[string]bool{}}
	f.writer = &patchCounter{Client: adminClient}
	f.p = NewSizesPublisher(nil, adminClient, f.writer, f.key, Config{
		Pools: testPools, ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute,
	})
	f.p.reader = f.reader
	f.p.now = func() time.Time { return f.now }
	f.p.armGrace = func(d time.Duration, fn func()) func() {
		f.graceAfter, f.graceFire = d, fn
		return func() {}
	}
	// The pool metrics and published sizes are package globals: a test that
	// hides a pool must not leave it deleted for the tests that follow.
	t.Cleanup(func() {
		restore := NewSizesPublisher(nil, adminClient, adminClient, types.NamespacedName{}, Config{
			Pools: testPools, ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute,
		})
		restore.reader = adminClient
		ctx, cancel := context.WithTimeout(context.Background(), sizesTimeout)
		defer cancel()
		if err := restore.publish(ctx); err != nil {
			t.Errorf("restore the pool metrics: %v", err)
		}
	})
	return f
}

func (f *startFixture) hide(pools ...string) {
	f.reader.hidden = map[string]bool{}
	for _, pool := range pools {
		f.reader.hidden[f.driver[pool]] = true
	}
}

func (f *startFixture) data(t *testing.T) map[string]string {
	t.Helper()
	var cm corev1.ConfigMap
	if err := adminClient.Get(testCtx(t), f.key, &cm); err != nil {
		t.Fatal(err)
	}
	return cm.Data
}

func publishedWith(extra map[string]string) map[string]string {
	d := maps.Clone(publishedSizes)
	maps.Copy(d, extra)
	return d
}

func requireData(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("%s: data = %v, want %v", what, got, want)
	}
}

// A cold (empty) first inventory removes nothing, and a later publication
// that sees pool A only publishes A and still keeps B.
func TestSizesPublisherKeepsUnseenPools(t *testing.T) {
	poolA, poolB := testPools[0], testPools[1]
	stale := publishedWith(map[string]string{sizesKey(poolA): "stale"})
	f := newStartFixture(t, stale)
	ctx := testCtx(t)

	f.hide(poolA, poolB)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	requireData(t, "cold first inventory", f.data(t), stale)
	if n := f.writer.n.Load(); n != 0 {
		t.Fatalf("%d patches with an empty inventory, want none", n)
	}

	f.hide(poolB)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	requireData(t, "pool A appeared", f.data(t), publishedSizes)
	if n := f.writer.n.Load(); n != 1 {
		t.Errorf("%d patches, want one (A published, nothing removed)", n)
	}
}

// After the grace an unseen configured pool loses its key.
func TestSizesPublisherRemovesUnseenPoolAfterGrace(t *testing.T) {
	poolA, poolB := testPools[0], testPools[1]
	f := newStartFixture(t, publishedWith(map[string]string{"pools": "kept"}))
	ctx := testCtx(t)
	f.hide(poolB)
	f.p.startupGrace = time.Minute
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(59 * time.Second)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	requireData(t, "within the grace", f.data(t), publishedWith(map[string]string{"pools": "kept"}))
	f.now = f.now.Add(2 * time.Second)
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"pools": "kept", sizesKey(poolA): publishedSizes[sizesKey(poolA)]}
	requireData(t, "after the grace", f.data(t), want)
}

// A pool that was seen, then vanishes, loses its key at once, and a pool
// left out of the configuration loses it on the first publication.
func TestSizesPublisherRemovesDeconfiguredPoolAtOnce(t *testing.T) {
	f := newStartFixture(t, publishedWith(map[string]string{"sizes.gone.example.com": "1Gi"}))
	f.hide(testPools...)
	if err := f.p.publish(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	requireData(t, "first publication", f.data(t), publishedSizes)
	if n := f.writer.n.Load(); n != 1 {
		t.Errorf("%d patches, want one", n)
	}
}

// A failed first patch (conflict) leaves the retry as guarded as the first
// attempt.
func TestSizesPublisherFailedPatchRetryRemovesNothing(t *testing.T) {
	poolA, poolB := testPools[0], testPools[1]
	f := newStartFixture(t, publishedWith(map[string]string{sizesKey(poolA): "stale"}))
	ctx := testCtx(t)
	f.writer.failFirst = 1
	f.hide(poolB)
	if err := f.p.publish(ctx); err == nil {
		t.Fatal("publish succeeded, want the conflict")
	}
	if err := f.p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	requireData(t, "after the retry", f.data(t), publishedSizes)
}

// A pool whose DeviceClass does not exist is evidence, not a cache gap: its
// key goes at once, inside the grace, while a pool whose class exists but
// shows no size yet is kept.
func TestSizesPublisherMissingClassRemovedAtOnce(t *testing.T) {
	const missing = "missing-class.example.com"
	f := newStartFixture(t, publishedWith(map[string]string{sizesKey(missing): "1Gi"}))
	f.p.pools = append(slices.Clone(testPools), missing)
	f.hide(testPools...)
	if err := f.p.publish(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	requireData(t, "missing class", f.data(t), publishedSizes)
	if n := f.writer.n.Load(); n != 1 {
		t.Errorf("%d patches, want one", n)
	}
}

// The end of the grace triggers a publication, which then removes the key of
// a pool that never showed up.
func TestSizesPublisherGraceEndTriggersPublication(t *testing.T) {
	poolA, poolB := testPools[0], testPools[1]
	f := newStartFixture(t, publishedWith(nil))
	f.hide(poolB)
	if err := f.p.publish(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	if f.graceFire == nil || f.graceAfter != sizesStartupGrace {
		t.Fatalf("grace armed = %v after %v, want a refresh after %v", f.graceFire != nil, f.graceAfter, sizesStartupGrace)
	}
	select {
	case <-f.p.trigger:
		t.Fatal("a publication was requested before the grace ended")
	default:
	}
	f.graceFire()
	select {
	case <-f.p.trigger:
	default:
		t.Fatal("the end of the grace requested no publication")
	}
	f.now = f.now.Add(sizesStartupGrace)
	if err := f.p.publish(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	requireData(t, "at the grace end", f.data(t), map[string]string{sizesKey(poolA): publishedSizes[sizesKey(poolA)]})
}

// stuckPoolReader never answers a list of GPUPools before the context ends,
// like a cache whose informer cannot sync (CRD missing, right missing).
type stuckPoolReader struct{ client.Reader }

func (r stuckPoolReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*v1alpha1.GPUPoolList); ok {
		<-ctx.Done()
		return ctx.Err()
	}
	return r.Reader.List(ctx, list, opts...)
}

// The ConfigMap sizes do not depend on the GPUPool kind: a list of GPUPools
// that never answers neither stops nor starves their publication.
func TestSizesPublishedWhenGPUPoolListIsStuck(t *testing.T) {
	f := newStartFixture(t, map[string]string{"pools": "kept"})
	f.p.reader = stuckPoolReader{f.reader}
	// The budget of one publication, shortened; the ConfigMap must be
	// patched within it, before the GPUPool list eats it.
	ctx, cancel := context.WithTimeout(testCtx(t), 3*time.Second)
	defer cancel()
	if err := f.p.publish(ctx); err == nil {
		t.Error("publish returned no error for the failed GPUPool list")
	}
	requireData(t, "sizes with a stuck GPUPool list", f.data(t), publishedWith(map[string]string{"pools": "kept"}))
}
