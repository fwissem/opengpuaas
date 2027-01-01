package operator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	closingKey = vap + "/" + reservationPolicy
	bindingKey = vapBinding + "/" + reservationPolicy
)

// removalRig is an installed cluster in which these managed pools are being
// deleted, each held by the operator's finalizer. What the operator logs is in
// said.
type removalRig struct {
	*poolRig
	ctx  context.Context
	said *strings.Builder
}

func newRemovalRig(t *testing.T, deleted ...string) *removalRig {
	t.Helper()
	g := &removalRig{poolRig: namesRig(t, deleted...), said: &strings.Builder{}}
	g.ctx = logr.NewContext(t.Context(), logr.FromSlogHandler(slog.NewTextHandler(g.said, nil)))
	g.installed("mine")
	for _, name := range deleted {
		g.alive(name, func(c *v1alpha1.GPUPoolClass) {
			c.Finalizers = []string{PoolClassFinalizer}
			c.DeletionTimestamp = ptr(metav1.NewTime(g.now))
			c.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: true}
		})
	}
	g.writes = nil
	return g
}

// installed puts the install object and the policies there, as an install pass
// with these pools leaves them.
func (g *removalRig) installed(pools ...string) {
	g.t.Helper()
	g.install(pools...)
	cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, UID: "uid-cr"}, Spec: customSpec()}
	cr.Spec.Pools = pools
	settings := FromSpec(cr.Spec, Images{}).PolicySettings()
	cr.Status.AppliedSpec, cr.Status.PolicySettings, cr.Status.Namespace = cr.Spec.DeepCopy(), &settings, cr.Spec.Namespace
	g.put(cr)
	g.policiesBack()
}

func (g *removalRig) policiesBack() {
	g.t.Helper()
	want, err := Render(FromSpec(g.cr().Spec, Images{}))
	if err != nil {
		g.t.Fatal(err)
	}
	for _, u := range want[PartPolicies] {
		if _, named := namePolicies[u.GetName()]; named && g.objs[u.GetKind()+"/"+u.GetName()] == nil {
			g.store(u.GetKind()+"/"+u.GetName(), u.DeepCopy())
		}
	}
}

func (g *removalRig) cr() *v1alpha1.OpenGPUaaS {
	g.t.Helper()
	var cr v1alpha1.OpenGPUaaS
	if err := g.r.Kube.Get(g.t.Context(), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &cr); err != nil {
		g.t.Fatal(err)
	}
	return &cr
}

// restart is a new process of the operator.
func (g *removalRig) restart() {
	old := g.r
	g.r = &Reconciler{Client: old.Client, Kube: old.Kube, Discovery: old.Discovery, OperatorNamespace: old.OperatorNamespace, OperatorUID: old.OperatorUID, Now: old.Now}
}

// step is the removals of a look, and the protection of the DeviceClasses that
// every look keeps at its end. Without the used names there is none to keep.
func (g *removalRig) step() (poolRemovals, error) {
	out, err := g.r.removePools(g.ctx)
	if fenceErr := g.r.keepDeviceClassFence(g.ctx); err == nil && !errors.Is(fenceErr, errPoolNamesLost) {
		err = fenceErr
	}
	return out, err
}

// steps goes on for this time, as the operator would, and says why it waits
// for the pool then; "": the class is not there any more.
func (g *removalRig) steps(d time.Duration, name string) string {
	g.t.Helper()
	text := ""
	for end := g.now.Add(d); !g.now.After(end); {
		out, err := g.step()
		if err != nil {
			g.t.Fatalf("removePools: %v", err)
		}
		if text = out.texts[name]; out.next == 0 {
			break
		}
		if out.next > removalLook {
			g.t.Fatalf("the next look is in %s", out.next)
		}
		g.later(out.next)
	}
	return text
}

func (g *removalRig) wantText(when, got, want string) {
	g.t.Helper()
	if !strings.HasPrefix(got, "This pool is being removed.") || !strings.Contains(got, want) {
		g.t.Errorf("%s: the class says %q, want %q", when, got, want)
	}
}

func (g *removalRig) there(name string) bool { return g.objs["GPUPoolClass/"+name] != nil }

func (g *removalRig) reservation(pool, name string, change ...func(*v1alpha1.GPUReservation)) {
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, UID: types.UID("uid-" + name)}}
	ga.Spec.Pool = pool
	for _, f := range change {
		f(ga)
	}
	g.put(ga)
}

func (g *removalRig) claim(pool, name string) {
	c := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, UID: types.UID("uid-" + name)}}
	c.Spec.Devices.Requests = []resourcev1.DeviceRequest{{Name: "gpu", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: pool}}}
	g.put(c)
}

func (g *removalRig) deviceClass(name, uid string) {
	c := labelledClass(name, "true", map[string]string{ManagedByLabel: ManagedByValue})
	if uid != "" {
		c.Annotations = map[string]string{AnnotationPoolClassUID: uid}
	}
	g.put(c)
}

// own are the writes for the removal itself.
func (g *removalRig) own() []string {
	return slices.DeleteFunc(slices.Clone(g.writes), func(w string) bool { return strings.Contains(w, PoolClassProtectionPolicy) })
}

// The whole life of a removal: closed at once, held by what uses the pool,
// then the DeviceClass, then the final wait, then the finalizer.
func TestRemovePools(t *testing.T) {
	t.Parallel()
	g := newRemovalRig(t, "a")
	g.deviceClass("a", "uid-a")
	g.reservation("a", "r1", func(ga *v1alpha1.GPUReservation) { ga.Status.Phase = v1alpha1.PhaseReserved })
	g.reservation("a", "r2")
	g.reservation("mine", "other")
	closed := g.now
	text := g.steps(time.Hour, "a")
	g.wantText("in use", text, "It still has: 1 running, 1 waiting.")
	g.wantIn("closed", reservationPolicy, "a")
	g.wantIn("closed", claimPolicy, "a")
	if g.objs["DeviceClass/a"] == nil || !g.there("a") {
		t.Fatal("a pool in use lost its DeviceClass or its class")
	}

	said, before := g.said.Len(), len(g.writes)
	g.before = func(request string) error {
		if verb, _, _ := strings.Cut(request, " "); !slices.Contains([]string{"get", "list"}, verb) {
			t.Errorf("nothing changed, and asked for: %s", request)
		}
		return nil
	}
	g.steps(10*time.Minute, "a")
	g.before = nil
	if g.said.Len() != said || len(g.writes) != before {
		t.Errorf("nothing changed, and it was written or logged again:\n%s", g.said.String()[said:])
	}

	delete(g.objs, "GPUReservation/r1")
	g.wantText("one left", g.steps(0, "a"), "It still has: 1 waiting.")
	delete(g.objs, "GPUReservation/r2")
	emptied := g.now
	g.wantText("empty", g.steps(removalLearn-10*time.Second, "a"), "until no older request can arrive")
	if g.objs["DeviceClass/a"] != nil {
		t.Error("the DeviceClass is still there")
	}
	g.steps(time.Minute, "a")
	if g.there("a") {
		t.Fatal("the class is still held")
	}
	if took := g.now.Sub(emptied); took < removalLearn {
		t.Errorf("released %s after the pool was empty", took)
	}
	if g.now.Sub(closed) < removalDenied {
		t.Error("released too early after the names were closed")
	}
	g.wantIn("removed", reservationPolicy, "a")
	if len(g.r.removals) != 0 || len(g.r.removalSaid) != 0 {
		t.Error("something of the removal is still remembered")
	}
	if out, err := g.step(); err != nil || out.next != 0 || len(out.texts) != 0 {
		t.Errorf("nothing is being removed, and it says %+v, %v", out, err)
	}
}

// An empty pool waits for the denial, and is not released a moment before.
func TestRemovePoolsEmpty(t *testing.T) {
	t.Parallel()
	g := newRemovalRig(t, "a")
	g.steps(0, "a") // closes
	closed := g.now
	for g.there("a") {
		at := g.now
		out, err := g.step()
		if err != nil {
			t.Fatal(err)
		}
		if g.there("a") {
			g.later(out.next)
		} else if took := at.Sub(closed); took < removalDenied || took > removalDenied+removalLook {
			t.Errorf("released %s after it was closed", took)
		}
	}
	if want := []string{"patch " + vap + "/" + claimPolicy, "patch " + vap + "/gpu-claim-template-write-protection", "patch " + vap + "/" + userPolicy,
		"patch " + vap + "/gpu-extended-resource-protection", "patch " + closingKey,
		"create " + fenceKey, "create " + fenceBindingKey, "patch GPUPoolClass/a", "patch " + fenceKey}; !slices.Equal(g.own(), want) {
		t.Errorf("written %q, want %q", g.own(), want)
	}
}

// Another tool's finalizer stays, and the pool is released all the same.
func TestRemovePoolsForeignFinalizer(t *testing.T) {
	t.Parallel()
	g := newRemovalRig(t, "a")
	g.change("a", func(c *v1alpha1.GPUPoolClass) {
		c.Finalizers = []string{"foregroundDeletion", PoolClassFinalizer, "example.com/x"}
	})
	g.steps(5*time.Minute, "a")
	if got := g.class("a").Finalizers; !slices.Equal(got, []string{"foregroundDeletion", "example.com/x"}) {
		t.Errorf("finalizers %q", got)
	}
	if out, err := g.step(); err != nil || out.next != 0 {
		t.Errorf("a released class is looked at again: %+v, %v", out, err)
	}
}

// A stop after any write, or at any moment, ends in the same state, and the
// class is never released before a full wait of the running process.
func TestRemovePoolsStops(t *testing.T) {
	t.Parallel()
	for stop := 0; stop < 9; stop++ {
		g := newRemovalRig(t, "a")
		g.deviceClass("a", "uid-a")
		started := g.now
		stopped := false
		g.before = func(string) error {
			if !stopped && len(g.own()) == stop {
				stopped = true
				return errors.New("the process stops")
			}
			return nil
		}
		restarts := 0
		for i := 0; i < 200 && (g.there("a") || g.objs["DeviceClass/a"] != nil); i++ {
			was := stopped
			out, _ := g.step()
			if stopped && !was {
				g.restart()
				restarts++
				started = g.now
			}
			if !g.there("a") {
				if took := g.now.Sub(started); took < removalDenied {
					t.Errorf("stop after write %d: released %s after the start", stop, took)
				}
			}
			g.later(max(out.next, time.Second))
		}
		if g.there("a") || g.objs["DeviceClass/a"] != nil || restarts > 1 {
			t.Errorf("stop after write %d: not removed (%d restarts)", stop, restarts)
		}
		g.wantIn("removed", reservationPolicy, "a")
	}
	t.Run("again and again", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		for i := 0; i < 20; i++ {
			g.steps(removalDenied-40*time.Second, "a")
			g.restart()
		}
		if !g.there("a") {
			t.Error("released by a process that did not wait long enough")
		}
	})
}

// A DeviceClass of ours whose class is gone is closed, emptied and removed
// all the same; one that is not ours is left alone.
func TestRemovePoolsDeviceClass(t *testing.T) {
	t.Parallel()
	t.Run("orphan", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		delete(g.objs, "GPUPoolClass/a")
		g.deviceClass("a", "uid-a")
		g.claim("a", "outside")
		g.steps(time.Hour, "a")
		g.wantIn("closed", reservationPolicy, "a")
		if g.objs["DeviceClass/a"] == nil {
			t.Fatal("removed while a claim uses it")
		}
		delete(g.objs, "ResourceClaim/outside")
		g.steps(10*time.Minute, "a")
		if g.objs["DeviceClass/a"] != nil || len(g.r.removals) != 0 {
			t.Error("the removal does not end")
		}
	})
	t.Run("a class without our finalizer", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = []string{"example.com/x"} })
		if out, err := g.step(); err != nil || out.next != 0 {
			t.Errorf("released, and looked at: %+v, %v", out, err)
		}
		g.deviceClass("a", "uid-a")
		g.steps(10*time.Minute, "a")
		if g.objs["DeviceClass/a"] != nil {
			t.Error("its DeviceClass is not removed")
		}
	})
	t.Run("not ours", func(t *testing.T) {
		for name, tc := range map[string]struct {
			uid  string
			with func(*removalRig)
		}{
			"no UID":         {"", nil},
			"an unknown UID": {"uid-x", nil},
			"another's UID":  {"uid-b", nil},
			"without the label": {"uid-a", func(g *removalRig) {
				c := labelledClass("a", "true", nil)
				c.Annotations = map[string]string{AnnotationPoolClassUID: "uid-a"}
				g.put(c)
			}},
		} {
			g := newRemovalRig(t, "a", "b")
			g.deviceClass("a", tc.uid)
			if tc.with != nil {
				delete(g.objs, "DeviceClass/a")
				tc.with(g)
			}
			g.wantText(name, g.steps(time.Hour, "a"), "an administrator deletes it only after a check that nothing uses it")
			if g.objs["DeviceClass/a"] == nil || !g.there("a") {
				t.Errorf("%s: something was removed", name)
			}
			if g.there("b") {
				t.Errorf("%s: the other pool waits too", name)
			}
			delete(g.objs, "GPUPoolClass/a")
			g.restart()
			if out, _ := g.step(); out.next != 0 || g.objs["DeviceClass/a"] == nil {
				t.Errorf("%s: taken for an orphan", name)
			}
		}
	})
	t.Run("the name of a pool made by hand", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		g.deviceClass("a", "uid-a")
		g.installed("mine", "a")
		g.wantText("typed", g.steps(time.Hour, "a"), "Its name is also in spec.pools")
		g.wantIn("typed", reservationPolicy)
		if g.objs["DeviceClass/a"] == nil {
			t.Error("the DeviceClass of a pool made by hand was removed")
		}
		delete(g.objs, "GPUPoolClass/a")
		g.restart()
		if out, err := g.step(); err != nil || out.next != 0 {
			t.Errorf("its DeviceClass is taken for an orphan: %+v, %v", out, err)
		}
		g.r.removals["a"] = RemovalMemory{}
		delete(g.objs, "DeviceClass/a")
		if out, err := g.step(); err != nil || out.next != 0 || len(g.r.removals) != 0 {
			t.Errorf("a pool made by hand is still being removed: %+v, %v", out, err)
		}
	})
	t.Run("of a living pool", func(t *testing.T) {
		g := newRemovalRig(t)
		g.note("lives")
		g.alive("lives", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = []string{PoolClassFinalizer} })
		g.deviceClass("lives", "uid-lives")
		if err := g.r.keepDeviceClassFence(g.ctx); err != nil {
			t.Fatal(err)
		}
		g.writes = nil
		if out, err := g.step(); err != nil || out.next != 0 || len(g.writes) != 0 {
			t.Errorf("looked at: %+v, %v, written %q", out, err, g.writes)
		}
	})
	// Nothing is deleted while another could make the DeviceClass again.
	for what, broken := range map[string]func(*removalRig){
		"no protection":        func(g *removalRig) { delete(g.objs, fenceKey) },
		"no binding of it":     func(g *removalRig) { delete(g.objs, fenceBindingKey) },
		"a binding that warns": func(g *removalRig) { g.changeSpec(fenceBindingKey, warnOnly) },
		"no entry of the pool": func(g *removalRig) { g.setVariable(DeviceClassProtectionPolicy, poolClassesVariable, "{}") },
		"an entry of another": func(g *removalRig) {
			g.setVariable(DeviceClassProtectionPolicy, poolClassesVariable, `{"a": {"uid": "other"}}`)
		},
		"its name is not there": func(g *removalRig) { g.setVariable(DeviceClassProtectionPolicy, managedNamesList, "[]") },
	} {
		for _, orphan := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, orphan %v", what, orphan), func(t *testing.T) {
				t.Parallel()
				g := newRemovalRig(t, "a")
				g.deviceClass("a", "uid-a")
				if orphan {
					delete(g.objs, "GPUPoolClass/a")
				}
				if _, err := g.r.removePools(g.ctx); err != nil { // the name goes into the lists
					t.Fatal(err)
				}
				for range 20 {
					if err := g.r.keepDeviceClassFence(g.ctx); err != nil {
						t.Fatal(err)
					}
					broken(g)
					if _, err := g.r.removePools(g.ctx); err != nil {
						t.Fatal(err)
					}
					g.later(removalLook)
				}
				if g.objs["DeviceClass/a"] == nil {
					t.Fatal("deleted")
				}
				g.steps(10*time.Minute, "a")
				if g.objs["DeviceClass/a"] != nil {
					t.Error("not deleted when the protection is back")
				}
			})
		}
	}
	t.Run("the last trace waits again after another protection", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		g.deviceClass("a", "uid-a")
		delete(g.objs, "GPUPoolClass/a")
		for i := range 20 {
			if i > 0 {
				g.objs[fenceKey].SetUID(types.UID(fmt.Sprint("made again ", i)))
			}
			g.steps(0, "a")
			g.later(removalLook)
		}
		if g.objs["DeviceClass/a"] == nil {
			t.Fatal("deleted")
		}
		g.steps(10*time.Minute, "a")
		if g.objs["DeviceClass/a"] != nil {
			t.Error("not deleted after the whole time")
		}
	})
	t.Run("changed since it was read", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		g.steps(0, "a")
		g.deviceClass("a", "uid-a")
		g.once("delete DeviceClass/a", func() error { g.deviceClass("a", "uid-x"); return nil })
		g.later(time.Second)
		if _, err := g.step(); err != nil {
			t.Fatal(err)
		}
		if g.objs["DeviceClass/a"] == nil {
			t.Error("another DeviceClass than the one read was deleted")
		}
	})
}

// The denial is whole, or the pool waits; and its times start again.
func TestRemovePoolsDenialBroken(t *testing.T) {
	t.Parallel()
	edit := func(key string, value any, path ...string) func(*removalRig) {
		return func(g *removalRig) {
			u := g.objs[key].DeepCopy()
			if err := unstructured.SetNestedField(u.Object, value, path...); err != nil {
				g.t.Fatal(err)
			}
			g.store(key, u)
		}
	}
	rules := func(field string, value any) func(*removalRig) {
		return func(g *removalRig) {
			u := g.objs[closingKey].DeepCopy()
			list, _, _ := unstructured.NestedSlice(u.Object, "spec", "matchConstraints", "resourceRules")
			list[0].(map[string]any)[field] = value
			_ = unstructured.SetNestedSlice(u.Object, list, "spec", "matchConstraints", "resourceRules")
			g.store(closingKey, u)
		}
	}
	condition := []any{map[string]any{"name": "x", "expression": "false"}}
	for name, breakIt := range map[string]func(*removalRig){
		"policy gone":            func(g *removalRig) { delete(g.objs, closingKey) },
		"binding gone":           func(g *removalRig) { delete(g.objs, bindingKey) },
		"binding warns":          edit(bindingKey, []any{"Warn"}, "spec", "validationActions"),
		"binding of another":     edit(bindingKey, "another", "spec", "policyName"),
		"binding narrowed":       edit(bindingKey, map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"a": "b"}}}, "spec", "matchResources"),
		"binding with parameter": edit(bindingKey, map[string]any{"name": "x"}, "spec", "paramRef"),
		"policy with condition":  edit(closingKey, condition, "spec", "matchConditions"),
		"policy matches exactly": edit(closingKey, "Exact", "spec", "matchConstraints", "matchPolicy"),
		"policy ignores errors":  edit(closingKey, "Ignore", "spec", "failurePolicy"),
		"policy leaves some out": edit(closingKey, []any{map[string]any{"apiGroups": []any{"*"}}}, "spec", "matchConstraints", "excludeResourceRules"),
		"policy of some names":   rules("resourceNames", []any{"x"}),
		"policy of one scope":    rules("scope", "Cluster"),
		"another controller":     func(g *removalRig) { g.setVariable(reservationPolicy, "controllerServiceAccount", `"x"`) },
		"no list at all":         func(g *removalRig) { g.setVariable(reservationPolicy, closedNamesList, "") },
		"not installed":          func(g *removalRig) { delete(g.objs, "OpenGPUaaS/cluster") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newRemovalRig(t, "a")
			g.steps(removalDenied-20*time.Second, "a")
			was := map[string]*unstructured.Unstructured{}
			for _, key := range []string{closingKey, bindingKey, "OpenGPUaaS/cluster"} {
				was[key] = g.objs[key].DeepCopy()
			}
			breakIt(g)
			g.wantText("broken", g.steps(10*time.Minute, "a"), "New requests are not refused for certain")
			if !g.there("a") {
				t.Fatal("released without the denial")
			}
			for key, u := range was {
				if g.objs[key] == nil {
					u.SetUID("") // made again
				}
				g.store(key, u)
			}
			g.wantText("whole again", g.steps(removalDenied-20*time.Second, "a"), "until no older request can arrive")
			if g.steps(time.Minute, "a"); g.there("a") {
				t.Error("it does not go on")
			}
		})
	}
	t.Run("defaults of the API server", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		for _, key := range []string{closingKey, vap + "/" + claimPolicy} {
			edit(key, "Equivalent", "spec", "matchConstraints", "matchPolicy")(g)
			edit(key, map[string]any{}, "spec", "matchConstraints", "namespaceSelector")(g)
			edit(key, map[string]any{}, "spec", "matchConstraints", "objectSelector")(g)
		}
		rules("scope", "*")(g)
		g.steps(removalDenied+time.Minute, "a")
		if g.there("a") {
			t.Error("what the API server fills in is taken for a change")
		}
	})
	t.Run("deleted and put back between two looks", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		g.steps(removalDenied-20*time.Second, "a")
		u := g.objs[closingKey].DeepCopy()
		delete(g.objs, closingKey)
		u.SetUID("")
		g.store(closingKey, u)
		g.steps(removalDenied-20*time.Second, "a")
		if !g.there("a") {
			t.Error("the time before the policy was made again counts")
		}
	})
	t.Run("the name taken out by hand", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		g.steps(removalDenied-20*time.Second, "a")
		g.setVariable(reservationPolicy, closedNamesList, "[]")
		g.steps(removalDenied-20*time.Second, "a")
		g.wantIn("closed again", reservationPolicy, "a")
		if !g.there("a") {
			t.Error("the time before the name was back counts")
		}
	})
}

// Just before the finalizer goes, the names and the denial are read once more.
func TestRemovePoolsConfirms(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*removalRig)
		// waits: a full time from the change on.
		waits bool
	}{
		"the name is taken out": {func(g *removalRig) { g.setVariable(reservationPolicy, closedNamesList, "[]") }, true},
		"the policy is changed and changed back": {func(g *removalRig) {
			u := g.objs[closingKey].DeepCopy()
			u.SetGeneration(u.GetGeneration() + 2)
			u.SetResourceVersion("x")
			g.objs[closingKey] = u
		}, true},
		"this process is stopped":           {func(g *removalRig) { g.later(classWriteLimit) }, false},
		"one copy of the used name is lost": {func(g *removalRig) { g.annotate(vapBinding, AnnotationUsedPoolNames, ptr("[]")) }, false},
	} {
		g := newRemovalRig(t, "a")
		// The second read of the denial within one look is the one after the
		// count, once the time is over.
		var at time.Time
		for i := 0; i < 60 && at.IsZero(); i++ {
			reads, m := 0, g.r.removals["a"]
			due := !m.Since.IsZero() && g.now.Sub(m.Since) >= removalDenied
			g.before = func(request string) error {
				if due && request == "get "+vap+"/"+PoolClassProtectionPolicy {
					if reads++; reads == 2 {
						g.later(10 * time.Second) // a slow count
						at = g.now
						tc.change(g)
					}
				}
				return nil
			}
			out, err := g.step()
			if err != nil {
				t.Fatal(err)
			}
			g.later(out.next)
		}
		g.before = nil
		if at.IsZero() {
			t.Fatalf("%s: the change was not made", name)
		}
		if !g.there("a") {
			t.Fatalf("%s: released", name)
		}
		if tc.waits {
			if since := g.r.removals["a"].Since; !since.IsZero() && since.Before(at) {
				t.Errorf("%s: in place since %s before the change", name, at.Sub(since))
			}
			g.steps(removalDenied-50*time.Second, "a")
			if !g.there("a") {
				t.Errorf("%s: the time before the change counts", name)
			}
			g.steps(2*time.Minute, "a")
			if g.there("a") {
				t.Errorf("%s: it does not go on", name)
			}
		}
	}
}

// A process that is stopped after the names and the denial were confirmed, with
// only the sending left, sends nothing.
func TestRemovePoolsStoppedBeforeSending(t *testing.T) {
	t.Parallel()
	for request, left := range map[string]string{"patch GPUPoolClass/a": "GPUPoolClass/a", "delete DeviceClass/a": "DeviceClass/a"} {
		g := newRemovalRig(t, "a")
		if left == "DeviceClass/a" {
			delete(g.objs, "GPUPoolClass/a")
			g.deviceClass("a", "uid-a")
		}
		stopped := false
		g.once(request, func() error { stopped = true; g.later(classWriteLimit); return nil })
		for i := 0; i < 60 && !stopped; i++ {
			out, err := g.step()
			if err != nil {
				t.Fatal(err)
			}
			if stopped && out.next != time.Second {
				t.Errorf("%s: the next look in %s", request, out.next)
			}
			g.later(out.next)
		}
		if !stopped || g.objs[left] == nil {
			t.Errorf("%s: asked %v, sent on a look that is %s old", request, stopped, classWriteLimit)
		}
		g.steps(removalDenied+time.Minute, "a")
		if g.objs[left] != nil {
			t.Errorf("%s: it does not go on", request)
		}
	}
}

// What cannot be read or written makes that pool wait, and nothing else.
func TestRemovePoolsFailures(t *testing.T) {
	t.Parallel()
	for _, request := range []string{
		"get " + closingKey, "get " + bindingKey, "get " + vap + "/" + PoolClassProtectionPolicy, "get " + vapBinding + "/" + PoolClassProtectionPolicy,
		"get OpenGPUaaS/cluster", "list GPUPoolClass", "list DeviceClass", "list GPUReservation", "list ResourceClaim",
		"patch " + closingKey, "delete DeviceClass/a", "patch GPUPoolClass/a",
	} {
		g := newRemovalRig(t, "a")
		g.deviceClass("a", "uid-a")
		g.failOn(request)
		for range 100 {
			out, err := g.step()
			if err != nil && request != "list GPUPoolClass" && out.next == 0 {
				t.Errorf("%s: no next look", request)
			}
			g.later(max(out.next, time.Second))
		}
		if !g.there("a") {
			t.Errorf("%s: released", request)
		}
		if !strings.HasPrefix(request, "patch GPUPoolClass") && g.objs["DeviceClass/a"] == nil {
			t.Errorf("%s: the DeviceClass is removed", request)
		}
		g.before = nil
		g.steps(10*time.Minute, "a")
		if g.there("a") {
			t.Errorf("%s: it does not go on", request)
		}
	}

	t.Run("one pool holds up no other", func(t *testing.T) {
		g := newRemovalRig(t, "a", "b", "c")
		g.claim("b", "outside")
		g.failOn("patch GPUPoolClass/a")
		for range 60 {
			out, _ := g.step()
			g.later(max(out.next, time.Second))
		}
		if g.there("c") || !g.there("a") || !g.there("b") {
			t.Errorf("there: a %v, b %v, c %v; want c released only", g.there("a"), g.there("b"), g.there("c"))
		}
		out, err := g.step()
		if err == nil || !strings.Contains(err.Error(), "remove the pool a") {
			t.Errorf("the error is %v", err)
		}
		g.wantText("b", out.texts["b"], "1 claim outside a reservation")
		g.wantText("a", out.texts["a"], "cannot take its finalizer off")
	})
	t.Run("the class changed since it was read", func(t *testing.T) {
		g := newRemovalRig(t, "a")
		g.once("patch GPUPoolClass/a", func() error {
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Finalizers = append(c.Finalizers, "example.com/x") })
			return nil
		})
		g.steps(5*time.Minute, "a")
		if got := g.class("a").Finalizers; !slices.Equal(got, []string{"example.com/x"}) {
			t.Errorf("finalizers %q: the write was not made on the version read", got)
		}
	})
}

// The used names: lost or garbled, the pool waits; with two UIDs for a name
// it counts as used; one that never had the name is not closed for ever.
func TestRemovePoolsNames(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*removalRig)
		want   string
	}{
		"lost": {func(g *removalRig) {
			g.annotate(vap, AnnotationUsedPoolNames, nil)
			g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
		}, "The list of used pool names cannot be read"},
		"garbled": {func(g *removalRig) {
			g.annotate(vap, AnnotationUsedPoolNames, ptr("{"))
			g.annotate(vapBinding, AnnotationUsedPoolNames, ptr("{"))
		}, "The list of used pool names cannot be read"},
		"never noted": {func(g *removalRig) { g.note("b") }, "does not say that it had this name. Check the pool, then change its spec.reviewed"},
		"on one only": {func(g *removalRig) { g.annotate(vapBinding, AnnotationUsedPoolNames, nil) }, "that keep the used names. Check the pool, then change its spec.reviewed"},
	} {
		g := newRemovalRig(t, "a")
		tc.change(g)
		g.wantText(name, g.steps(time.Hour, "a"), tc.want)
		if !g.there("a") {
			t.Errorf("%s: released", name)
		}
		g.note("a")
		g.steps(10*time.Minute, "a")
		if g.there("a") {
			t.Errorf("%s: it does not go on", name)
		}
	}
	g := newRemovalRig(t, "a")
	text, err := pools.UsedPoolNamesText([]UsedPoolName{{Name: "a", UID: "uid-a"}, {Name: "a", UID: "uid-x"}})
	if err != nil {
		t.Fatal(err)
	}
	g.annotate(vap, AnnotationUsedPoolNames, &text)
	g.annotate(vapBinding, AnnotationUsedPoolNames, &text)
	g.steps(10*time.Minute, "a")
	if g.there("a") {
		t.Error("two UIDs: it does not go on")
	}
}

// A kind the cluster does not serve has no objects; any other failure waits.
func TestRemovePoolsKindMissing(t *testing.T) {
	t.Parallel()
	missing := func(g *removalRig) {
		g.before = func(request string) error {
			if request == "list GPUReservation" {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Kind: "GPUReservation"}}
			}
			return nil
		}
	}
	served := v1alpha1.GroupVersion.WithKind("GPUPoolClass")
	for name, tc := range map[string]struct {
		discovery Discovery
		released  bool
	}{
		"not served":       {kindsServed(served), true},
		"no such group":    {kindsServed(), true},
		"served after all": {kindsServed(served, v1alpha1.GroupVersion.WithKind("GPUReservation")), false},
		"cannot be told":   {brokenDiscovery{}, false},
	} {
		g := newRemovalRig(t, "a")
		g.r.Discovery = tc.discovery
		missing(g)
		for range 60 {
			out, err := g.step()
			if (err == nil) != tc.released {
				t.Fatalf("%s: %v", name, err)
			}
			g.later(max(out.next, time.Second))
		}
		if g.there("a") == tc.released {
			t.Errorf("%s: the class is there: %v", name, g.there("a"))
		}
	}
	// No kind GPUPoolClass and a policy to make: there is no managed pool.
	g := namesRig(t, "gone")
	g.r.Discovery = kindsServed()
	g.before = func(request string) error {
		if request == "list GPUPoolClass" {
			return apierrors.NewNotFound(schema.GroupResource{}, "")
		}
		return nil
	}
	if err := g.r.applyNamed(t.Context(), embeddedPolicy(t, reservationPolicy, nil)); err != nil {
		t.Fatal(err)
	}
	g.wantIn("made", reservationPolicy, "gone")
}

// A name that was missing in a policy at the first look of a process, or that
// went missing under it, is put back and said, with the claims that name it
// outside a reservation. A new name, and a new policy, are nothing to say.
func TestPoolNamesPutBack(t *testing.T) {
	t.Parallel()
	const line = "a pool name was missing in the policy and is back"
	count := func(g *removalRig) int { return strings.Count(g.said.String(), line) }
	look := func(g *removalRig) {
		g.t.Helper()
		if err := g.r.writePoolNames(g.ctx); err != nil {
			g.t.Fatal(err)
		}
		g.r.countNamesBack(g.ctx)
	}
	g := newRemovalRig(t, "a")
	g.claim("a", "outside")
	look(g)
	if n := count(g); n != len(namePolicies) || !strings.Contains(g.said.String(), "claimsOutsideReservations=1") {
		t.Errorf("the first look: said %d times:\n%s", n, g.said)
	}
	g.said.Reset()
	look(g)
	g.note("a", "new")
	look(g)
	g.wantIn("a new name", userPolicy, "a", "new")
	if count(g) != 0 {
		t.Errorf("nothing was missing:\n%s", g.said)
	}
	g.setVariable(userPolicy, managedNamesList, "[]")
	look(g)
	if count(g) != 2 {
		t.Errorf("taken out under the operator:\n%s", g.said)
	}
	g.said.Reset()

	// The install pass is often the first after a start.
	g.restart()
	g.setVariable(userPolicy, managedNamesList, "[]")
	if err := g.r.applyNamed(g.ctx, embeddedPolicy(t, userPolicy, nil)); err != nil {
		t.Fatal(err)
	}
	g.r.countNamesBack(g.ctx)
	if count(g) != 2 {
		t.Errorf("an apply after a start:\n%s", g.said)
	}
	g.said.Reset()
	g.restart()
	delete(g.objs, vap+"/"+userPolicy)
	if err := g.r.applyNamed(g.ctx, embeddedPolicy(t, userPolicy, nil)); err != nil {
		t.Fatal(err)
	}
	g.r.countNamesBack(g.ctx)
	if count(g) != 0 {
		t.Errorf("a new policy:\n%s", g.said)
	}
	g.setVariable(userPolicy, managedNamesList, "[]")
	g.failOn("list ResourceClaim")
	look(g)
	g.wantIn("not counted", userPolicy, "a", "new")
	if !strings.Contains(g.said.String(), "could not be counted") {
		t.Errorf("the claims were not counted, and:\n%s", g.said)
	}
}

// Random lives: whatever happens, a class is released only when the process
// saw no use of the pool, no DeviceClass of it and whole rules for the whole
// time before.
func TestRemovePoolsRandom(t *testing.T) {
	t.Parallel()
	for seed := range uint64(40) {
		rnd := rand.New(rand.NewPCG(seed, 4)) //nolint:gosec // G404: a repeatable test
		g := newRemovalRig(t, "a")
		if rnd.IntN(2) == 0 {
			g.deviceClass("a", "uid-a")
		}
		uses := func() bool {
			for key := range g.objs {
				if strings.HasPrefix(key, "ResourceClaim/") || strings.HasPrefix(key, "GPUReservation/") || key == "DeviceClass/a" {
					return true
				}
			}
			return false
		}
		denial := func() string {
			if g.objs[bindingKey] == nil || !slices.Contains(g.names(reservationPolicy), "a") {
				return ""
			}
			return fmt.Sprint(g.objs[bindingKey].GetUID(), g.objs[closingKey].GetGeneration())
		}
		used, denied, last := g.now, g.now, ""
		for i := 0; i < 400 && g.there("a"); i++ {
			if i < 200 && rnd.IntN(12) == 0 {
				switch rnd.IntN(7) {
				case 0:
					g.restart()
					used, last = g.now, ""
				case 1:
					g.claim("a", fmt.Sprint("c", i))
				case 2:
					g.deviceClass("a", "uid-a")
				case 3:
					g.setVariable(reservationPolicy, closedNamesList, "[]")
				case 4:
					delete(g.objs, bindingKey)
				case 5:
					n, seen := rnd.IntN(12), 0
					g.before = func(string) error {
						if seen++; seen == n {
							return errors.New("fails")
						}
						return nil
					}
				case 6:
					g.reservation("a", fmt.Sprint("r", i))
				}
			}
			if rnd.IntN(4) == 0 {
				for key := range g.objs {
					if strings.HasPrefix(key, "ResourceClaim/") || strings.HasPrefix(key, "GPUReservation/") {
						delete(g.objs, key)
					}
				}
				g.policiesBack()
			}
			if uses() {
				used = g.now
			}
			if d := denial(); d == "" || d != last {
				denied, last = g.now, d
			}
			out, _ := g.step()
			if !g.there("a") {
				if took := g.now.Sub(used); took < removalLearn {
					t.Errorf("seed %d: released %s after it was used", seed, took)
				}
				if took := g.now.Sub(denied); took < removalDenied {
					t.Errorf("seed %d: released %s after the denial was in place", seed, took)
				}
				if g.objs["DeviceClass/a"] != nil {
					t.Errorf("seed %d: released with its DeviceClass", seed)
				}
			}
			g.later(max(out.next, time.Second))
		}
		if g.there("a") {
			t.Errorf("seed %d: never released", seed)
		}
	}
}

// A DeviceClass whose class is gone, or has no finalizer of ours, is all that
// tells of the pool, so it goes last: after both times under whole rules, those
// for the users' claims too, an empty count and the confirmation. A stop at any
// moment then forgets nothing.
func TestOrphanGoesLast(t *testing.T) {
	t.Parallel()
	orphan := func(t *testing.T) *removalRig {
		g := newRemovalRig(t, "a")
		delete(g.objs, "GPUPoolClass/a")
		g.deviceClass("a", "uid-a")
		return g
	}
	there := func(g *removalRig) bool { return g.objs["DeviceClass/a"] != nil }
	for policy := range namePolicies {
		for what, breakIt := range map[string]func(g *removalRig){
			"no policy":  func(g *removalRig) { delete(g.objs, vap+"/"+policy) },
			"no binding": func(g *removalRig) { delete(g.objs, vapBinding+"/"+policy) },
			"a narrower binding": func(g *removalRig) {
				g.changeSpec(vapBinding+"/"+policy, func(s map[string]any) {
					s["matchResources"] = map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"a": "b"}}}
				})
			},
			"a condition": func(g *removalRig) {
				g.changeSpec(vap+"/"+policy, func(s map[string]any) {
					s["matchConditions"] = []any{map[string]any{"name": "x", "expression": "false"}}
				})
			},
		} {
			g := orphan(t)
			breakIt(g)
			g.steps(20*time.Minute, "a")
			if !there(g) {
				t.Errorf("%s, %s: deleted", policy, what)
			}
			for _, kind := range []string{vap, vapBinding} {
				delete(g.objs, kind+"/"+policy)
			}
			g.policiesBack()
			g.steps(removalDenied-20*time.Second, "a")
			if !there(g) {
				t.Errorf("%s, %s: deleted before the whole time after it was put back", policy, what)
			}
			if g.steps(2*time.Minute, "a"); there(g) || len(g.r.removals) != 0 {
				t.Errorf("%s, %s: it does not go on: there %v, %v", policy, what, there(g), g.r.removals)
			}
		}
	}

	t.Run("a late claim", func(t *testing.T) {
		g := orphan(t)
		g.steps(removalDenied-20*time.Second, "a")
		g.claim("a", "late")
		g.steps(time.Hour, "a")
		if !there(g) {
			t.Fatal("deleted under a claim")
		}
		delete(g.objs, "ResourceClaim/late")
		g.steps(removalLearn-20*time.Second, "a")
		if !there(g) {
			t.Error("the time before the claim went counts")
		}
		if g.steps(time.Minute, "a"); there(g) {
			t.Error("not deleted")
		}
	})
	t.Run("one copy of its name is lost at the end", func(t *testing.T) {
		g := orphan(t)
		g.steps(removalDenied-20*time.Second, "a")
		g.annotate(vapBinding, AnnotationUsedPoolNames, ptr("[]"))
		if g.steps(10*time.Minute, "a"); !there(g) {
			t.Error("deleted")
		}
	})
	t.Run("a stop just before and just after the delete", func(t *testing.T) {
		g := orphan(t)
		g.steps(removalDenied-20*time.Second, "a")
		g.restart()
		g.steps(removalDenied-20*time.Second, "a")
		if !there(g) {
			t.Fatal("deleted by a process that did not wait")
		}
		for i := 0; there(g) && i < 50; i++ {
			out, err := g.step()
			if err != nil {
				t.Fatal(err)
			}
			g.later(max(out.next, time.Second))
		}
		g.restart()
		if out, err := g.step(); err != nil || out.next != 0 || there(g) {
			t.Errorf("something is left: %+v, %v, there %v", out, err, there(g))
		}
	})
}

// The DeviceClass of a pool whose class has our finalizer goes first: then a
// claim admitted before the names were closed finds no card, and the class holds
// the removal until that claim is gone, also over a restart.
func TestLateClaimAtARemoval(t *testing.T) {
	t.Parallel()
	g := newRemovalRig(t, "a")
	g.deviceClass("a", "uid-a")
	g.steps(30*time.Second, "a")
	if g.objs["DeviceClass/a"] != nil {
		t.Fatal("the DeviceClass is still there for a late claim")
	}
	g.claim("a", "late")
	g.restart()
	g.wantText("after a restart", g.steps(time.Hour, "a"), "1 claim outside a reservation")
	if !g.there("a") {
		t.Fatal("released with a claim left")
	}
	delete(g.objs, "ResourceClaim/late")
	g.steps(removalLearn-20*time.Second, "a")
	if !g.there("a") {
		t.Error("released before the final count")
	}
	if g.steps(time.Minute, "a"); g.there("a") {
		t.Error("it does not go on")
	}
}
