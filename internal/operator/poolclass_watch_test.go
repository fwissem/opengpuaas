package operator

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// watchManager is as much of a manager as SetupWithManager needs. It is also
// the cache and each of its informers: the test sends the events.
type watchManager struct {
	manager.Manager
	cache.Cache
	scheme     *runtime.Scheme
	controller manager.Runnable
	mu         sync.Mutex // the controller starts its watches side by side
	handlers   map[string][]toolscache.ResourceEventHandler
}

func (m *watchManager) Add(r manager.Runnable) error          { m.controller = r; return nil }
func (m *watchManager) GetCache() cache.Cache                 { return m }
func (m *watchManager) GetScheme() *runtime.Scheme            { return m.scheme }
func (m *watchManager) GetLogger() logr.Logger                { return logr.Discard() }
func (m *watchManager) Start(context.Context) error           { return nil }
func (m *watchManager) WaitForCacheSync(context.Context) bool { return true }
func (m *watchManager) GetControllerOptions() config.Controller {
	return config.Controller{SkipNameValidation: new(true)} // several in one process
}

func (m *watchManager) GetInformer(_ context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	kind := kindOf(obj)
	if meta, ok := obj.(*metav1.PartialObjectMetadata); ok {
		kind = meta.Kind
	}
	return watchInformer{m: m, kind: kind}, nil
}

type watchInformer struct {
	cache.Informer
	toolscache.ResourceEventHandlerRegistration
	m    *watchManager
	kind string
}

func (i watchInformer) HasSynced() bool { return true }
func (i watchInformer) HasSyncedChecker() toolscache.DoneChecker {
	return i.Informer.HasSyncedChecker() // not asked for
}

func (i watchInformer) AddEventHandlerWithOptions(h toolscache.ResourceEventHandler, _ toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	i.m.mu.Lock()
	defer i.m.mu.Unlock()
	i.m.handlers[i.kind] = append(i.m.handlers[i.kind], h)
	return i, nil
}

// run starts the operator's controller as the manager does. From here on the
// time is the clock's. The function it returns sends the events of one change.
func (g *poolRig) run() (changed func(kind, name string, change func())) {
	g.t.Helper()
	time.Sleep(time.Until(g.now))
	g.r.Now = time.Now
	m := &watchManager{scheme: runtime.NewScheme(), handlers: map[string][]toolscache.ResourceEventHandler{}}
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(m.scheme); err != nil {
			g.t.Fatal(err)
		}
	}
	if err := g.r.SetupWithManager(m); err != nil {
		g.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(g.t.Context())
	done := make(chan error, 1)
	go func() { done <- m.controller.Start(ctx) }()
	g.t.Cleanup(func() {
		synctest.Wait() // stopped with a request in its hands, the queue can hang
		stop()
		if err := <-done; err != nil {
			g.t.Errorf("controller: %v", err)
		}
	})
	return func(kind, name string, change func()) {
		g.t.Helper()
		synctest.Wait()
		before := g.objs[kind+"/"+name]
		change()
		after := g.objs[kind+"/"+name]
		if len(m.handlers[kind]) == 0 {
			g.t.Errorf("nobody watches the kind %s", kind)
		}
		for _, h := range m.handlers[kind] {
			switch {
			case before == nil:
				h.OnAdd(after.DeepCopy(), false)
			case after == nil:
				h.OnDelete(before.DeepCopy())
			default:
				h.OnUpdate(before.DeepCopy(), after.DeepCopy())
			}
		}
		// A look comes a few seconds late; the one that nothing asks for only
		// after ten minutes.
		time.Sleep(10 * time.Second)
		synctest.Wait()
	}
}

// TestPoolClassLongAfterStart: a cluster that has no pool class, DeviceClass,
// ResourceSlice nor OpenGPUaaS sends no event. The operator settles the record
// of the first gap all the same, within a minute, so a pool made after that
// needs no review.
func TestPoolClassLongAfterStart(t *testing.T) {
	for _, after := range []time.Duration{time.Minute, 24 * time.Hour} {
		t.Run(after.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := bareRig(t)
				clear(g.objs)
				time.Sleep(time.Until(g.now))
				g.r.Now = time.Now
				if err := g.r.ProtectPoolClasses(t.Context()); err != nil { // as cmd/operator does
					t.Fatal(err)
				}
				changed := g.run()
				time.Sleep(after)
				synctest.Wait()
				g.put(publishing("n1", 1, cardA))
				changed("GPUPoolClass", "a", func() { g.add("a", cardA) })
				// Not refused for a review: it waits for the install only.
				g.want("the first pool", "a", false, ReasonPoolWaitingForInstall)
			})
		})
	}
}

// TestPoolClassesWatched: a change of anything a verdict depends on brings a
// new one within seconds; a write of a status that changes nothing does not.
func TestPoolClassesWatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newPoolRig(t)
		g.install("hand")
		g.put(labelledClass("hand", `device.attributes["gpu.example.com"].model == "`+cardA+`"`, nil))
		g.put(labelledClass("b", `device.driver == "x"`, nil))
		// Taken off the list already, but the application still runs with it.
		install := func(f func(*v1alpha1.OpenGPUaaS)) {
			cr := &v1alpha1.OpenGPUaaS{}
			if err := g.Get(t.Context(), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, cr); err != nil {
				t.Fatal(err)
			}
			f(cr)
			g.put(cr)
		}
		install(func(cr *v1alpha1.OpenGPUaaS) { cr.Spec.Pools = []string{"other"} })
		changed := g.run()
		time.Sleep(time.Minute)

		changed("GPUPoolClass", "a", func() { g.add("a", cardA) })
		g.want("a new class", "a", false, ReasonPoolCardsInHandMade)
		changed("GPUPoolClass", "b", func() { g.add("b", cardB) })
		g.want("a new class", "b", false, ReasonPoolNameTaken)
		changed("DeviceClass", "b", func() { delete(g.objs, "DeviceClass/b") })
		g.want("its name is free", "b", true, ReasonPoolAccepted)
		changed("ResourceSlice", publishing("n1", 1).Name, func() { g.put(publishing("n1", 1, cardA)) })
		g.want("its cards are gone", "b", true, ReasonPoolModelNotPublished)
		changed("OpenGPUaaS", v1alpha1.OpenGPUaaSName, func() {
			install(func(cr *v1alpha1.OpenGPUaaS) { cr.Status.AppliedSpec = cr.Spec.DeepCopy() })
		})
		g.want("no longer a pool made by hand", "a", true, ReasonPoolAccepted)

		requests := 0
		g.before = func(string) error { requests++; return nil }
		changed("GPUPoolClass", "a", func() {
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Status.Conditions[0].Message = "x" })
		})
		if requests != 0 {
			t.Errorf("%d requests for a write of a status", requests)
		}
	})
}

// TestPoolClassesUnsettledLook: while the record is not settled the next look
// comes when it can be, not at the resync.
func TestPoolClassesUnsettledLook(t *testing.T) {
	g := bareRig(t)
	for _, tc := range []struct{ later, want time.Duration }{
		{0, DefaultFenceSettle},
		{10 * time.Second, DefaultFenceSettle - 10*time.Second},
		{DefaultFenceSettle - 10*time.Second - time.Millisecond, time.Second},
		{time.Second, resyncPeriod},
	} {
		g.later(tc.later)
		res, err := g.r.ReconcilePoolClasses(t.Context())
		if err != nil || res.RequeueAfter != tc.want {
			t.Errorf("%s later: next look after %s, %v; want %s", tc.later, res.RequeueAfter, err, tc.want)
		}
	}
}
