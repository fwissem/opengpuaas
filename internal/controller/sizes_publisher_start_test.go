package controller

import (
	"context"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Tests of the publisher at controller start, when the cache has not seen the
// ResourceSlices yet.

// coldReader lists no ResourceSlice until warm is closed, like an informer
// cache that has not received its first list.
type coldReader struct {
	client.Client
	warm chan struct{}
}

func (c *coldReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*resourcev1.ResourceSliceList); ok {
		select {
		case <-c.warm:
		default:
			return nil
		}
	}
	return c.Client.List(ctx, list, opts...)
}

// patchCounter counts the patches the publisher writes.
type patchCounter struct {
	client.Client
	n atomic.Int32
}

func (c *patchCounter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	c.n.Add(1)
	return c.Client.Patch(ctx, obj, patch, opts...)
}

// unsyncedCache reports its informers synced only once warm is closed.
type unsyncedCache struct {
	cache.Cache
	warm chan struct{}
}

func (c *unsyncedCache) WaitForCacheSync(ctx context.Context) bool {
	select {
	case <-c.warm:
		return true
	case <-ctx.Done():
		return false
	}
}

// startParams creates a parameter ConfigMap that already publishes the sizes
// of the suite's pools, and a publisher on it reading through a cold reader.
func startParams(t *testing.T) (*SizesPublisher, *coldReader, *patchCounter, types.NamespacedName) {
	t.Helper()
	ns := newNamespaceWithoutPools(t, false)
	key := types.NamespacedName{Namespace: ns, Name: "params-" + randomSuffix(t)}
	data := maps.Clone(publishedSizes)
	data["pools"] = "kept"
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Data: data}
	if err := adminClient.Create(testCtx(t), cm); err != nil {
		t.Fatal(err)
	}
	reader := &coldReader{Client: adminClient, warm: make(chan struct{})}
	writer := &patchCounter{Client: adminClient}
	p := NewSizesPublisher(nil, adminClient, writer, key, Config{
		Pools: testPools, ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute,
	})
	p.reader = reader
	return p, reader, writer, key
}

func requireSizesKept(t *testing.T, key types.NamespacedName) {
	t.Helper()
	var cm corev1.ConfigMap
	if err := adminClient.Get(testCtx(t), key, &cm); err != nil {
		t.Fatal(err)
	}
	if got := sizesKeys(cm.Data); !maps.Equal(got, publishedSizes) {
		t.Fatalf("sizes keys = %v, want %v", got, publishedSizes)
	}
}

// TestSizesPublisherWaitsForSyncedCache: nothing is patched while the cache
// is not synced, and once it is the published sizes are left as they are.
func TestSizesPublisherWaitsForSyncedCache(t *testing.T) {
	p, reader, writer, key := startParams(t)
	p.cache = &unsyncedCache{warm: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- p.publish(testCtx(t)) }()

	select {
	case err := <-done:
		t.Fatalf("publish returned (%v) before the cache was synced", err)
	case <-time.After(time.Second):
	}
	requireSizesKept(t, key)
	close(reader.warm)
	close(p.cache.(*unsyncedCache).warm)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	requireSizesKept(t, key)
	if n := writer.n.Load(); n != 0 {
		t.Errorf("%d patches at start, want none", n)
	}
}

// TestSizesPublisherFirstPublishKeepsConfiguredPools: even if the cache
// reports itself synced too early, an empty inventory seen by the first
// publication removes nothing; a later publication that still sees nothing
// does remove (the slices really vanished).
func TestSizesPublisherFirstPublishKeepsConfiguredPools(t *testing.T) {
	p, reader, writer, key := startParams(t)
	ctx := testCtx(t)
	if err := p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	requireSizesKept(t, key)
	if n := writer.n.Load(); n != 0 {
		t.Fatalf("%d patches at the first publication, want none", n)
	}
	if err := p.publish(ctx); err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMap
	if err := adminClient.Get(ctx, key, &cm); err != nil {
		t.Fatal(err)
	}
	if got := sizesKeys(cm.Data); len(got) != 0 || cm.Data["pools"] != "kept" {
		t.Errorf("data after vanished slices = %v, want sizes keys removed and pools kept", cm.Data)
	}
	_ = reader
}
