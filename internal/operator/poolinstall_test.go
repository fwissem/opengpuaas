package operator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// poolsKube is a cluster with a full install and what the pools left in it.
type poolsKube struct {
	*fakeKube
	pools poolKube
}

func (k poolsKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	if kind := kindOf(obj); kind == "Namespace" || kind == "OpenGPUaaS" || k.pools.objs[kindOf(obj)+"/"+key.Name] == nil {
		return k.fakeKube.Get(ctx, key, obj)
	}
	return k.pools.Get(ctx, key, obj)
}

func (k poolsKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, counted := list.(*metav1.PartialObjectMetadataList); counted {
		return k.fakeKube.List(ctx, list, opts...)
	}
	return k.pools.List(ctx, list, opts...)
}

type uninstallRig struct {
	*poolRig
	kube *fakeKube
	r    *Reconciler
	c    *crClient
	cr   *v1alpha1.OpenGPUaaS
}

func newUninstallRig(t *testing.T, used ...string) *uninstallRig {
	g := &uninstallRig{poolRig: namesRig(t, used...), kube: &fakeKube{objects: installed("gpu-apps")}, c: &crClient{}, cr: deletingCR()}
	g.r = &Reconciler{Client: g.c, Kube: poolsKube{g.kube, poolKube{g.poolAPI}}, Now: g.poolRig.r.Now}
	return g
}

// ourClass is the DeviceClass that the operator made for the pool.
func ourClass(name string) *resourcev1.DeviceClass {
	c := labelledClass(name, "true", map[string]string{ManagedByLabel: ManagedByValue})
	c.Annotations = map[string]string{AnnotationPoolClassUID: "uid-" + name}
	return c
}

func accepted(c *v1alpha1.GPUPoolClass) { c.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: true} }

func finalized(c *v1alpha1.GPUPoolClass) { c.Finalizers = []string{PoolClassFinalizer} }

func (g *poolRig) deleted(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) }

// refused is one pass of the uninstall that must stop for the pools and
// remove nothing.
func (g *uninstallRig) refused(when string, says ...string) {
	g.t.Helper()
	res, err := g.r.uninstall(g.t.Context(), g.cr)
	if err != nil || res.RequeueAfter == 0 {
		g.t.Errorf("%s: %v, %v; want another look", when, res, err)
	}
	if len(g.kube.deleted) > 0 || g.c.updates > 0 {
		g.t.Errorf("%s: removed %v, wrote the OpenGPUaaS %d times", when, g.kube.deleted, g.c.updates)
	}
	for _, condition := range []string{ConditionDeleting, ConditionReady} {
		c := meta.FindStatusCondition(g.cr.Status.Conditions, condition)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonPoolsExist {
			g.t.Errorf("%s: %s is %+v", when, condition, c)
			continue
		}
		for _, s := range says {
			if !strings.Contains(c.Message, s) {
				g.t.Errorf("%s: %s says %q, want %q in it", when, condition, c.Message, s)
			}
		}
	}
}

// proceeds is one pass of the uninstall that the pools do not stop.
func (g *uninstallRig) proceeds(when string) {
	g.t.Helper()
	if _, err := g.r.uninstall(g.t.Context(), g.cr); err != nil && !errors.Is(err, errFinalizerRemoved) {
		g.t.Errorf("%s: %v", when, err)
	}
	if len(g.kube.deleted) == 0 && g.c.updates == 0 {
		g.t.Errorf("%s: nothing removed: %+v", when, g.cr.Status.Conditions)
	}
}

// TestUninstallRefusedWhilePoolsExist: a pool in use, being removed or with
// its DeviceClass only holds the uninstall, on every pass, whatever became of
// the namespace; nothing else about pools does.
func TestUninstallRefusedWhilePoolsExist(t *testing.T) {
	const pool = "a.example.com"
	for what, namespace := range map[string]func(*uninstallRig){
		"the namespace is there": func(*uninstallRig) {},
		"status.namespace unset": func(g *uninstallRig) { g.cr.Status.Namespace = "" },
		"the namespace is going": func(g *uninstallRig) { g.kube.terminating = map[string]bool{"gpu-apps": true} },
		"the namespace is gone":  func(g *uninstallRig) { delete(g.kube.objects, "Namespace/gpu-apps") },
	} {
		t.Run(what, func(t *testing.T) {
			for state, c := range map[string]struct {
				make func(*uninstallRig)
				says []string
			}{
				"accepted, without our finalizer": {func(g *uninstallRig) { g.alive(pool, accepted) }, []string{"1 managed pool still exists", "oc delete gpupoolclass <name>"}},
				"our finalizer, not accepted":     {func(g *uninstallRig) { g.alive(pool, finalized) }, []string{"1 managed pool still exists"}},
				"being removed":                   {func(g *uninstallRig) { g.alive(pool, accepted, finalized, g.deleted) }, []string{"1 managed pool is still being removed"}},
				"an orphan":                       {func(g *uninstallRig) { g.put(ourClass(pool)) }, []string{"1 managed pool is still being removed"}},
				"one of each": {func(g *uninstallRig) {
					g.alive("b.example.com", accepted)
					g.alive("c.example.com", accepted)
					g.alive("d.example.com", finalized, g.deleted)
					g.put(ourClass("b.example.com")) // counts once, with its class
					g.put(ourClass(pool))
				}, []string{"2 managed pools still exist", "2 managed pools are still being removed"}},
			} {
				t.Run(state, func(t *testing.T) {
					g := newUninstallRig(t, pool, "b.example.com", "c.example.com", "d.example.com")
					namespace(g)
					c.make(g)
					g.refused("first pass", c.says...)
					g.refused("second pass", c.says...)
				})
			}
			for state, make := range map[string]func(*uninstallRig){
				"no pool":        func(*uninstallRig) {},
				"a refused pool": func(g *uninstallRig) { g.alive(pool) },
				"held by another finalizer": func(g *uninstallRig) {
					g.alive(pool, g.deleted, func(c *v1alpha1.GPUPoolClass) { c.Finalizers = []string{"example.com/keep"} })
				},
				"a DeviceClass made by hand": func(g *uninstallRig) { g.put(labelledClass(pool, "true", nil)) },
				"our label and no UID":       func(g *uninstallRig) { g.put(labelledClass(pool, "true", ourClass(pool).Labels)) },
				"our label and an unknown UID": func(g *uninstallRig) {
					c := ourClass(pool)
					c.Annotations[AnnotationPoolClassUID] = "uid-of-another"
					g.put(c)
				},
				"a pool of spec.pools": func(g *uninstallRig) { g.cr.Spec.Pools = []string{pool}; g.put(ourClass(pool)) },
			} {
				t.Run(state, func(t *testing.T) {
					g := newUninstallRig(t, pool)
					namespace(g)
					make(g)
					g.proceeds(state)
				})
			}
		})
	}
}

// TestUninstallCannotReadPools: what cannot be read is not taken for absent.
func TestUninstallCannotReadPools(t *testing.T) {
	broken := errors.New("broken")
	for what, request := range map[string]string{
		"the classes": "list GPUPoolClass", "the names": "get " + vap + "/" + PoolClassProtectionPolicy,
		"the names on the binding": "get " + vapBinding + "/" + PoolClassProtectionPolicy, "the DeviceClasses": "list DeviceClass",
	} {
		t.Run(what, func(t *testing.T) {
			g := newUninstallRig(t, "a.example.com")
			g.before = func(r string) error {
				if r == request {
					return broken
				}
				return nil
			}
			if _, err := g.r.uninstall(t.Context(), g.cr); !errors.Is(err, broken) {
				t.Errorf("uninstall: %v", err)
			}
			if c := meta.FindStatusCondition(g.cr.Status.Conditions, ConditionDeleting); c == nil || c.Reason != "CountFailed" {
				t.Errorf("condition %+v", c)
			}
			if len(g.kube.deleted) > 0 || g.c.updates > 0 {
				t.Errorf("removed %v", g.kube.deleted)
			}
		})
	}
	t.Run("a list of names that nobody can read", func(t *testing.T) {
		g := newUninstallRig(t)
		g.annotate(vap, AnnotationUsedPoolNames, ptr("garbled"))
		g.annotate(vapBinding, AnnotationUsedPoolNames, ptr("garbled"))
		if _, err := g.r.uninstall(t.Context(), g.cr); err == nil || errors.Is(err, errFinalizerRemoved) || len(g.kube.deleted) > 0 {
			t.Errorf("uninstall: %v, removed %v", err, g.kube.deleted)
		}
		if c := meta.FindStatusCondition(g.cr.Status.Conditions, ConditionDeleting); c == nil || !strings.Contains(c.Message, "cannot be understood") || !strings.Contains(c.Message, usedPoolNamesConfirmed) {
			t.Errorf("the condition does not say what to do: %+v", c)
		}
	})
	t.Run("no list of names at all", func(t *testing.T) {
		rig := func() *uninstallRig {
			g := newUninstallRig(t)
			g.annotate(vap, AnnotationUsedPoolNames, nil)
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
			return g
		}
		g := rig()
		g.put(ourClass("a.example.com")) // proves that there was one
		if _, err := g.r.uninstall(t.Context(), g.cr); !errors.Is(err, errPoolNamesLost) || len(g.kube.deleted) > 0 {
			t.Errorf("with a DeviceClass of the operator: %v, removed %v", err, g.kube.deleted)
		}
		g = rig()
		g.put(ourClass("a.example.com"))
		g.cr.Spec.Pools = []string{"a.example.com"}
		g.put(labelledClass("b.example.com", "true", ourClass("b.example.com").Labels))
		g.proceeds("a pool made by hand, and one without the UID of a class")
		g = rig()
		g.failOn("list DeviceClass")
		if _, err := g.r.uninstall(t.Context(), g.cr); err == nil || len(g.kube.deleted) > 0 {
			t.Errorf("the DeviceClasses cannot be read: %v, removed %v", err, g.kube.deleted)
		}
		g = rig()
		g.before = func(r string) error {
			if r == "list DeviceClass" {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "DeviceClass"}}
			}
			return nil
		}
		g.proceeds("a cluster without DeviceClasses")
	})
	t.Run("the kind is not served", func(t *testing.T) {
		g := newUninstallRig(t)
		g.r.Discovery = servedKinds{}
		g.before = func(r string) error {
			if r == "list GPUPoolClass" {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "GPUPoolClass"}}
			}
			return nil
		}
		g.proceeds("not served")
	})
	t.Run("no managed pool ever", func(t *testing.T) {
		g := newUninstallRig(t)
		g.before = func(r string) error {
			if r == "list DeviceClass" {
				return broken
			}
			return nil
		}
		g.proceeds("no name of a managed pool")
	})
}

// TestUninstallRepairsPolicies: a pool being removed waits for the policies
// that close its name, and no install pass puts them back while the
// OpenGPUaaS is being deleted: the uninstall does, as long as a pool is left.
func TestUninstallRepairsPolicies(t *testing.T) {
	t.Parallel()
	for name, breakIt := range map[string]func(*removalRig){
		"nothing is wrong":    func(*removalRig) {},
		"the policy is gone":  func(g *removalRig) { delete(g.objs, vap+"/"+reservationPolicy) },
		"the binding is gone": func(g *removalRig) { delete(g.objs, vapBinding+"/"+reservationPolicy) },
		"of another operator": func(g *removalRig) { g.setVariable(claimPolicy, "isController", "false") },
		"a change of the settings under way": func(g *removalRig) {
			g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
				cr.Status.PolicySettings.Pools = append(cr.Status.PolicySettings.Pools, "leaving")
			})
		},
		"no settings were kept": func(g *removalRig) { g.changeCR(func(cr *v1alpha1.OpenGPUaaS) { cr.Status.PolicySettings = nil }) },
	} {
		g := newRemovalRig(t, "a")
		g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
			cr.Finalizers, cr.DeletionTimestamp = []string{Finalizer}, ptr(metav1.NewTime(g.now))
		})
		g.typeChecks()
		breakIt(g)
		cr := g.cr()
		for end := g.now.Add(20 * time.Minute); g.there("a") && g.now.Before(end); g.later(removalLook) {
			if _, err := g.r.uninstall(g.ctx, cr); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionReady); c == nil || c.Reason != ReasonPoolsExist {
				t.Fatalf("%s: Ready is %+v", name, c)
			}
			g.put(cr)
			if _, err := g.step(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if g.there("a") {
			t.Errorf("%s: the pool is never removed", name)
		}
		g.wantIn(name, reservationPolicy, "a")
		if strings.HasPrefix(name, "a change") && !slices.Contains(cr.Status.PolicySettings.Pools, "leaving") {
			t.Errorf("%s: the uninstall ended it", name)
		}
	}

	// Nothing is made any more once no pool is left.
	u := newUninstallRig(t, "a")
	u.cr.Status.AppliedSpec, u.cr.Status.PolicySettings = u.cr.Spec.DeepCopy(), ptr(FromSpec(u.cr.Spec, Images{}).PolicySettings())
	u.proceeds("no pool is left")
	if len(u.kube.applied) > 0 {
		t.Errorf("made without a pool: %q", u.kube.applied)
	}

	g := newRemovalRig(t, "a")
	g.typeChecks()
	delete(g.objs, vap+"/"+reservationPolicy)
	g.changeCR(func(cr *v1alpha1.OpenGPUaaS) {
		cr.Finalizers = []string{Finalizer}
		g.failOn("create " + vap + "/" + reservationPolicy)
	})
	cr := g.cr()
	if _, err := g.r.uninstall(g.ctx, cr); err == nil {
		t.Error("a policy that cannot be made: no error")
	}
	if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting); c == nil || c.Reason != ReasonPoolsExist {
		t.Errorf("a policy that cannot be made: %+v", c)
	}
}

func (g *removalRig) changeCR(change func(*v1alpha1.OpenGPUaaS)) {
	g.t.Helper()
	cr := g.cr()
	change(cr)
	g.put(cr)
}

// typeChecks answers as the API server does when it has checked a policy.
func (g *removalRig) typeChecks() {
	g.before = func(r string) error {
		if key, ok := strings.CutPrefix(r, "get "); ok && strings.HasPrefix(key, vap+"/") && g.objs[key] != nil {
			u := g.objs[key]
			return unstructured.SetNestedMap(u.Object, map[string]any{"observedGeneration": u.GetGeneration(), "typeChecking": map[string]any{}}, "status")
		}
		return nil
	}
}

// TestPoolsWaitForInstall: without an OpenGPUaaS, or with one being deleted,
// no pool is accepted or changed; a pool in use keeps what it has.
func TestPoolsWaitForInstall(t *testing.T) {
	for what, leave := range map[string]func(*poolRig){
		"absent": func(g *poolRig) { delete(g.objs, "OpenGPUaaS/"+v1alpha1.OpenGPUaaSName) },
		"being deleted": func(g *poolRig) {
			cr := g.objs["OpenGPUaaS/"+v1alpha1.OpenGPUaaSName]
			cr.SetDeletionTimestamp(ptr(metav1.NewTime(g.now)))
			cr.SetFinalizers([]string{Finalizer})
		},
		// The policies that a removal waits for are not there then.
		"no spec was ever applied": func(g *poolRig) {
			delete(g.objs["OpenGPUaaS/"+v1alpha1.OpenGPUaaSName].Object["status"].(map[string]any), "appliedSpec")
		},
	} {
		t.Run(what, func(t *testing.T) {
			g := newPoolRig(t)
			g.put(publishing("n2", 1, cardA, cardB))
			g.add("in-use", cardA)
			g.change("in-use", func(c *v1alpha1.GPUPoolClass) { c.Spec.AllNodes, c.Spec.Nodes = false, []string{"n1"} })
			g.look()
			g.want("installed", "in-use", true, ReasonPoolAccepted)

			leave(g)
			g.add("new", cardB)
			g.look()
			g.want(what, "in-use", true, ReasonPoolAccepted)
			g.want(what, "new", false, ReasonPoolWaitingForInstall)
			if a := g.class("new").Status.Accepted; a != nil {
				t.Errorf("the new pool has the nodes %+v", a)
			}
			if g.held("new") {
				t.Error("the new pool has the finalizer")
			}
			if names := g.usedNames(t); slices.Contains(names, "new") {
				t.Errorf("the name of a pool that waits is used up: %v", names)
			}
			g.change("in-use", func(c *v1alpha1.GPUPoolClass) { c.Spec.Nodes = []string{"n1", "n2"} })
			g.look()
			g.want("a change of the nodes", "in-use", false, ReasonPoolWaitingForInstall)
			if a := g.class("in-use").Status.Accepted; a == nil || !slices.Equal(a.Nodes, []string{"n1"}) {
				t.Errorf("the pool in use has the nodes %+v", a)
			}

			delete(g.objs, "OpenGPUaaS/"+v1alpha1.OpenGPUaaSName)
			g.install()
			g.look()
			g.want("installed again", "in-use", true, ReasonPoolAccepted)
			g.want("installed again", "new", true, ReasonPoolAccepted)
		})
	}
}

// usedNames are the names on the policy.
func (g *poolRig) usedNames(t *testing.T) []string {
	t.Helper()
	list, err := pools.ParseUsedPoolNames(g.objs[vap+"/"+PoolClassProtectionPolicy].GetAnnotations()[AnnotationUsedPoolNames])
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, u := range list {
		names = append(names, u.Name)
	}
	return names
}

// TestNoPoolSlipsIntoUninstall: a class made at any moment of the uninstall
// is not accepted, and does not stop it.
func TestNoPoolSlipsIntoUninstall(t *testing.T) {
	g := newUninstallRig(t)
	cr := g.objs["OpenGPUaaS/"+v1alpha1.OpenGPUaaSName]
	cr.SetDeletionTimestamp(ptr(metav1.NewTime(g.now)))
	made := 0
	add := func(name string) { made++; g.add(name, cardA) }
	add("before")
	g.look()
	g.before = func(r string) error {
		if r == "list GPUPoolClass" && made == 1 {
			add("while-counting")
		}
		return nil
	}
	g.kube.keepNamespace = true
	g.proceeds("first pass")
	g.look()
	add("between")
	g.look()
	for _, name := range []string{"before", "while-counting", "between"} {
		g.want("during the uninstall", name, false, ReasonPoolWaitingForInstall)
	}
	g.kube.objects, g.kube.keepNamespace = map[string]bool{}, false
	if _, err := g.r.uninstall(t.Context(), g.cr); !errors.Is(err, errFinalizerRemoved) {
		t.Errorf("the uninstall does not end: %v", err)
	}
	delete(g.objs, "OpenGPUaaS/"+v1alpha1.OpenGPUaaSName)
	g.look()
	g.want("after the uninstall", "before", false, ReasonPoolWaitingForInstall)
	if a := g.class("before").Status.Accepted; a != nil {
		t.Errorf("accepted %+v", a)
	}
}
