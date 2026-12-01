package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

type startFixture struct {
	p      *SizesPublisher
	reader *hidingReader
	writer client.Client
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
	f.writer = adminClient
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

// The end of the grace triggers a publication, which then clears the figures
// of a pool that never showed up (TestGPUPoolSizesClearedAfterGrace).
func TestSizesPublisherGraceEndTriggersPublication(t *testing.T) {
	poolB := testPools[1]
	f := newStartFixture(t, map[string]string{})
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
}
