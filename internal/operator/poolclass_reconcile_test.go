package operator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	vap        = "ValidatingAdmissionPolicy"
	vapBinding = "ValidatingAdmissionPolicyBinding"
)

// poolAPI is a small API server in memory: UIDs, generations, resource
// versions and merge patches as the real one has them. Kube and the status
// writer of the client are both it.
type poolAPI struct {
	client.Client
	objs map[string]*unstructured.Unstructured
	last int
	now  time.Time
	// writes are the changes asked for, "<verb> <kind>/<name>".
	writes []string
	// before runs before each request; an error is the answer to it.
	before func(request string) error
	// noCards: the ResourceSlices cannot be read.
	noCards bool
}

func (a *poolAPI) request(verb, key string) error {
	if a.noCards && verb+" "+key == "list ResourceSlice" {
		return apierrors.NewServiceUnavailable("injected")
	}
	if a.before == nil {
		return nil
	}
	return a.before(verb + " " + key)
}

// send is a request that changes something: as in SendWriteLimit, the time is
// looked at last.
func (a *poolAPI) send(ctx context.Context, verb, key string) error {
	if err := a.request(verb, key); err != nil {
		return err
	}
	_, _, err := writeTimeLeft(ctx)
	return err
}

func kindOf(obj any) string {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return u.GetKind()
	}
	return strings.TrimSuffix(reflect.TypeOf(obj).Elem().Name(), "List")
}

// put stores an object as somebody else writes it.
func (a *poolAPI) put(obj client.Object) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(err)
	}
	u := &unstructured.Unstructured{Object: content}
	u.SetKind(kindOf(obj))
	a.store(kindOf(obj)+"/"+obj.GetName(), u)
}

func (a *poolAPI) store(key string, u *unstructured.Unstructured) {
	old := a.objs[key]
	a.last++
	switch {
	case old == nil:
		if u.GetUID() == "" {
			u.SetUID(types.UID(fmt.Sprintf("uid-%d", a.last)))
		}
		if u.GetGeneration() == 0 {
			u.SetGeneration(1)
		}
		if at := u.GetCreationTimestamp(); at.IsZero() {
			u.SetCreationTimestamp(metav1.NewTime(a.now))
		}
	case !reflect.DeepEqual(old.Object["spec"], u.Object["spec"]):
		u.SetGeneration(old.GetGeneration() + 1)
	}
	if old != nil {
		// Whoever writes an object does not change these.
		u.SetUID(cmp.Or(u.GetUID(), old.GetUID()))
		u.SetGeneration(cmp.Or(u.GetGeneration(), old.GetGeneration()))
		if at := u.GetCreationTimestamp(); at.IsZero() {
			u.SetCreationTimestamp(old.GetCreationTimestamp())
		}
	}
	u.SetResourceVersion(fmt.Sprint(a.last))
	a.objs[key] = u
}

func (a *poolAPI) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	k := kindOf(obj) + "/" + key.Name
	if err := a.request("get", k); err != nil {
		return err
	}
	live, ok := a.objs[k]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: kindOf(obj)}, key.Name)
	}
	if u, ok := obj.(*unstructured.Unstructured); ok {
		live.DeepCopyInto(u)
		return nil
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(live.DeepCopy().Object, obj)
}

func (a *poolAPI) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	kind := kindOf(list)
	if err := a.request("list", kind); err != nil {
		return err
	}
	var items []any
	for _, k := range slices.Sorted(maps.Keys(a.objs)) {
		if strings.HasPrefix(k, kind+"/") {
			items = append(items, a.objs[k].DeepCopy().Object)
		}
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(map[string]any{"items": items}, list)
}

// apply keeps the annotations that the applied object does not say. That the
// real server does the same is what the API server tests prove.
func (a *poolAPI) apply(obj *unstructured.Unstructured) error {
	key := obj.GetKind() + "/" + obj.GetName()
	if err := a.request("apply", key); err != nil {
		return err
	}
	old := a.objs[key]
	if rv := obj.GetResourceVersion(); rv != "" && (old == nil || rv != old.GetResourceVersion()) {
		return apierrors.NewConflict(schema.GroupResource{Resource: obj.GetKind()}, obj.GetName(), errors.New("changed meanwhile"))
	}
	a.writes = append(a.writes, "apply "+key)
	u := obj.DeepCopy()
	if old != nil {
		u = old.DeepCopy()
		u.Object["spec"] = obj.DeepCopy().Object["spec"]
		notes := u.GetAnnotations()
		if notes == nil {
			notes = map[string]string{}
		}
		maps.Copy(notes, obj.GetAnnotations())
		if len(notes) > 0 {
			u.SetAnnotations(notes)
		}
		if reflect.DeepEqual(old.Object, u.Object) {
			return nil
		}
	}
	a.store(key, u)
	return nil
}

func (a *poolAPI) merge(ctx context.Context, verb, key string, obj client.Object, patch client.Patch) error {
	if err := a.send(ctx, verb, key); err != nil {
		return err
	}
	live, ok := a.objs[key]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: kindOf(obj)}, obj.GetName())
	}
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	var body map[string]any
	if err := utiljson.Unmarshal(data, &body); err != nil { // whole numbers as int64
		return err
	}
	if rv, found, _ := unstructured.NestedString(body, "metadata", "resourceVersion"); found && rv != live.GetResourceVersion() {
		return apierrors.NewConflict(schema.GroupResource{Resource: kindOf(obj)}, obj.GetName(), errors.New("changed meanwhile"))
	}
	u := live.DeepCopy()
	mergeInto(u.Object, body)
	if !reflect.DeepEqual(live.Object, u.Object) {
		a.writes = append(a.writes, verb+" "+key)
		a.store(key, u)
		if len(live.GetFinalizers()) > 0 && len(u.GetFinalizers()) == 0 && u.GetDeletionTimestamp() != nil {
			delete(a.objs, key)
		}
	}
	if out, ok := obj.(*unstructured.Unstructured); ok {
		u.DeepCopyInto(out)
		return nil
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(u.DeepCopy().Object, obj)
}

func mergeInto(into, patch map[string]any) {
	for k, v := range patch {
		m, isMap := v.(map[string]any)
		switch {
		case v == nil:
			delete(into, k)
		case isMap:
			old, _ := into[k].(map[string]any)
			if old == nil {
				old = map[string]any{}
				into[k] = old
			}
			mergeInto(old, m)
			if len(old) == 0 {
				delete(into, k)
			}
		default:
			into[k] = v
		}
	}
}

// poolKube is the API server as Kube: its Patch has no options.
type poolKube struct{ *poolAPI }

func (k poolKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	return k.poolAPI.Get(ctx, key, obj)
}
func (k poolKube) Apply(_ context.Context, obj *unstructured.Unstructured) error { return k.apply(obj) }
func (k poolKube) Create(ctx context.Context, obj client.Object) error {
	key := kindOf(obj) + "/" + obj.GetName()
	if err := k.send(ctx, "create", key); err != nil {
		return err
	}
	if k.objs[key] != nil {
		return apierrors.NewAlreadyExists(schema.GroupResource{Resource: kindOf(obj)}, obj.GetName())
	}
	k.writes = append(k.writes, "create "+key)
	k.put(obj)
	return nil
}
func (k poolKube) TryCreate(context.Context, client.Object) error { return nil }
func (k poolKube) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	key := kindOf(obj) + "/" + obj.GetName()
	if err := k.send(ctx, "delete", key); err != nil {
		return err
	}
	live := k.objs[key]
	if live == nil {
		return nil
	}
	var o client.DeleteOptions
	o.ApplyOptions(opts)
	if p := o.Preconditions; p == nil || p.UID == nil || *p.UID != live.GetUID() || p.ResourceVersion == nil || *p.ResourceVersion != live.GetResourceVersion() {
		return apierrors.NewConflict(schema.GroupResource{Resource: kindOf(obj)}, obj.GetName(), errors.New("not the object that was read"))
	}
	k.writes = append(k.writes, "delete "+key)
	delete(k.objs, key)
	return nil
}
func (k poolKube) Patch(ctx context.Context, obj client.Object, patch client.Patch) error {
	return k.merge(ctx, "patch", kindOf(obj)+"/"+obj.GetName(), obj, patch)
}

func (a *poolAPI) Status() client.SubResourceWriter { return poolStatus{api: a} }

type poolStatus struct {
	client.SubResourceWriter
	api *poolAPI
}

func (s poolStatus) Update(ctx context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
	if err := s.api.send(ctx, "status", kindOf(obj)+"/"+obj.GetName()); err != nil {
		return err
	}
	s.api.put(obj)
	return nil
}

func (s poolStatus) Patch(ctx context.Context, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
	return s.api.merge(ctx, "status", kindOf(obj)+"/"+obj.GetName(), obj, patch)
}

// poolRig is an operator beside that API server, its protection in place and
// settled, with a driver that publishes both models on n1.
type poolRig struct {
	*poolAPI
	t *testing.T
	r *Reconciler
}

func newPoolRig(t *testing.T) *poolRig {
	t.Helper()
	g := bareRig(t)
	g.look()
	g.later(time.Minute)
	g.look()
	g.later(time.Minute)
	g.writes = nil
	return g
}

func bareRig(t *testing.T) *poolRig {
	t.Helper()
	api := &poolAPI{objs: map[string]*unstructured.Unstructured{}, now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	r := &Reconciler{Client: api, Kube: poolKube{api}, OperatorNamespace: "opengpuaas-operator", OperatorUID: "uid-operator", Now: func() time.Time { return api.now }}
	api.put(publishing("n1", 1, cardA, cardB))
	g := &poolRig{poolAPI: api, t: t, r: r}
	g.install()
	return g
}

func publishing(node string, count int64, models ...string) *resourcev1.ResourceSlice {
	s := &resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "gpu-" + node}}
	s.Spec = resourcev1.ResourceSliceSpec{Driver: "gpu.example.com", NodeName: ptr(node), Pool: resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: count}}
	for i, m := range models {
		s.Spec.Devices = append(s.Spec.Devices, resourcev1.Device{Name: fmt.Sprintf("gpu-%d", i),
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"model": {StringValue: ptr(m)}}})
	}
	return s
}

func (g *poolRig) later(d time.Duration) { g.now = g.now.Add(d) }

// look is one reconcile that must succeed.
func (g *poolRig) look() {
	g.t.Helper()
	if _, err := g.r.ReconcilePoolClasses(g.t.Context()); err != nil {
		g.t.Fatalf("look: %v", err)
	}
}

// fails is one reconcile that must not.
func (g *poolRig) fails(why string) {
	g.t.Helper()
	if _, err := g.r.ReconcilePoolClasses(g.t.Context()); err == nil {
		g.t.Errorf("%s: no error", why)
	}
}

func (g *poolRig) add(name, model string) {
	g.later(time.Second)
	c := &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c.Spec.Model, c.Spec.AllNodes = model, true
	g.put(c)
}

func (g *poolRig) class(name string) *v1alpha1.GPUPoolClass {
	g.t.Helper()
	var c v1alpha1.GPUPoolClass
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(g.objs["GPUPoolClass/"+name].DeepCopy().Object, &c); err != nil {
		g.t.Fatal(err)
	}
	return &c
}

// change writes a class as an administrator or a forger does.
func (g *poolRig) change(name string, f func(*v1alpha1.GPUPoolClass)) {
	c := g.class(name)
	f(c)
	g.put(c)
}

func (g *poolRig) review(name string) {
	g.change(name, func(c *v1alpha1.GPUPoolClass) { c.Spec.Reviewed = fmt.Sprint(c.Generation) })
}

// want compares the verdict. This cluster has no installation behind it, so
// no pool gets its DeviceClass: one that nothing else speaks against is being
// prepared. TestSwitch and those after it are about the rest.
func (g *poolRig) want(when, name string, accepted bool, reason string) {
	g.t.Helper()
	if accepted {
		accepted, reason = false, ReasonPoolPreparing
	}
	g.wantVerdict(when, name, accepted, reason)
}

func (g *poolRig) wantVerdict(when, name string, accepted bool, reason string) {
	g.t.Helper()
	c := g.class(name)
	cond := meta.FindStatusCondition(c.Status.Conditions, ConditionPoolAccepted)
	if cond == nil {
		g.t.Errorf("%s: %s has no verdict, want %s", when, name, reason)
		return
	}
	if (cond.Status == metav1.ConditionTrue) != accepted || cond.Reason != reason || cond.Message == "" {
		g.t.Errorf("%s: %s is %s, %s (%s), want %v, %s", when, name, cond.Status, cond.Reason, cond.Message, accepted, reason)
	}
	if cond.ObservedGeneration != c.Generation || c.Status.ObservedGeneration != c.Generation {
		g.t.Errorf("%s: %s: verdict on generation %d and %d, the class has %d", when, name, cond.ObservedGeneration, c.Status.ObservedGeneration, c.Generation)
	}
}

func (g *poolRig) annotation(kind, key string) (string, bool) {
	g.t.Helper()
	o := g.objs[kind+"/"+PoolClassProtectionPolicy]
	if o == nil {
		return "", false
	}
	v, ok := o.GetAnnotations()[key]
	return v, ok
}

// annotate writes an annotation by hand; nil takes it off.
func (g *poolRig) annotate(kind, key string, value *string) {
	u := g.objs[kind+"/"+PoolClassProtectionPolicy].DeepCopy()
	notes := u.GetAnnotations()
	if notes == nil {
		notes = map[string]string{}
	}
	if value == nil {
		delete(notes, key)
	} else {
		notes[key] = *value
	}
	u.SetAnnotations(notes)
	g.store(kind+"/"+PoolClassProtectionPolicy, u)
}

func (g *poolRig) wantNames(when string, names ...string) {
	g.t.Helper()
	for _, kind := range []string{vap, vapBinding} {
		text, ok := g.annotation(kind, AnnotationUsedPoolNames)
		if !ok {
			g.t.Errorf("%s: no list on the %s", when, kind)
			continue
		}
		list, err := parseUsedPoolNames(text)
		if err != nil {
			g.t.Errorf("%s: the list on the %s: %v", when, kind, err)
		}
		got := []string{}
		for _, u := range list {
			got = append(got, u.Name)
		}
		if !slices.Equal(got, names) {
			g.t.Errorf("%s: the %s has the names %q, want %q", when, kind, got, names)
		}
	}
}

func (g *poolRig) wantNoWrite(when string) {
	g.t.Helper()
	if w := slices.DeleteFunc(slices.Clone(g.writes), func(w string) bool { return strings.HasPrefix(w, "apply ") }); len(w) > 0 {
		g.t.Errorf("%s: written %q, want nothing", when, w)
	}
}

// lose deletes the policy and its binding by hand.
func (g *poolRig) lose() {
	delete(g.objs, vap+"/"+PoolClassProtectionPolicy)
	delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
}

// settle is the time after which a class is written under the protection
// again, with a look at both ends.
func (g *poolRig) settle() {
	g.t.Helper()
	g.look()
	g.later(time.Minute)
	g.look()
	g.later(time.Minute)
}

// install adds a trusted install object with these hand-made pools.
func (g *poolRig) install(pools ...string) {
	g.t.Helper()
	if _, err := g.r.Protect(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
	g.later(time.Minute)
	if _, err := g.r.Protect(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
	g.later(time.Minute)
	cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName}}
	cr.Spec.Pools = pools
	cr.Status.AppliedSpec = cr.Spec.DeepCopy()
	g.put(cr)
	g.later(time.Minute)
	g.writes = nil
}

func labelledClass(name, cel string, labels map[string]string) *resourcev1.DeviceClass {
	c := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	c.Spec.Selectors = []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: cel}}}
	return c
}

// TestPoolClassesAccepted is the ordinary life: a list first, then the
// verdicts, then nothing more to write.
func TestPoolClassesAccepted(t *testing.T) {
	g := newPoolRig(t)
	g.wantNames("before the first pool")
	g.add("a", cardA)
	g.look()
	g.want("first look", "a", true, ReasonPoolAccepted)
	g.wantNames("first look", "a")
	if c := g.class("a"); c.Status.Accepted == nil || !c.Status.Accepted.AllNodes {
		t.Errorf("accepted nodes %+v, want every node", c.Status.Accepted)
	}
	want := []string{"patch " + vap + "/" + PoolClassProtectionPolicy, "patch " + vapBinding + "/" + PoolClassProtectionPolicy, "patch GPUPoolClass/a", "status GPUPoolClass/a"}
	if !slices.Equal(g.writes, append([]string{"apply " + vap + "/" + PoolClassProtectionPolicy, "apply " + vapBinding + "/" + PoolClassProtectionPolicy}, want...)) {
		t.Errorf("written %q, want the list on both, the finalizer and then the verdict", g.writes)
	}
	g.writes = nil
	g.look()
	g.wantNoWrite("nothing changed")

	// The same model again, and a name that was given to a pool now gone.
	g.add("b", cardA)
	delete(g.objs, "GPUPoolClass/a")
	g.add("a", cardB)
	g.look()
	g.want("a is gone", "b", true, ReasonPoolAccepted)
	g.want("the name again", "a", false, ReasonPoolNameUsedBefore)
	if c := g.class("a"); c.Status.Accepted != nil {
		t.Errorf("the refused pool has nodes: %+v", c.Status.Accepted)
	}
}

// TestPoolClassesKeepOtherStatus: the allocation is the controller's. The
// conditions are the operator's alone, so one it does not know was forged.
func TestPoolClassesKeepOtherStatus(t *testing.T) {
	g := newPoolRig(t)
	g.add("a", cardA)
	g.change("a", func(c *v1alpha1.GPUPoolClass) {
		c.Status.Allocation = &v1alpha1.PoolAllocation{Controller: "one"}
		c.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "R", LastTransitionTime: metav1.NewTime(g.now)}}
	})
	bodies := 0
	g.before = func(request string) error {
		if request == "status GPUPoolClass/a" {
			bodies++
			// The controller writes between the look and the verdict.
			if bodies == 1 {
				g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Status.Allocation.Controller = "two" })
			}
		}
		return nil
	}
	if res, err := g.r.ReconcilePoolClasses(t.Context()); err != nil || res.RequeueAfter == 0 || res.RequeueAfter > waitShort {
		t.Errorf("a conflict: %+v, %v, want another look soon", res, err)
	}
	if meta.FindStatusCondition(g.class("a").Status.Conditions, ConditionPoolAccepted) != nil {
		t.Error("a verdict was written on another version than the one read")
	}
	g.look()
	g.want("second look", "a", true, ReasonPoolAccepted)
	c := g.class("a")
	if c.Status.Allocation == nil || c.Status.Allocation.Controller != "two" || len(c.Status.Conditions) != 1 {
		t.Errorf("status %+v: want the controller's allocation and the operator's condition only", c.Status)
	}
}

// TestPoolClassesUnreadable: with any part unread, nothing is judged and
// nothing noted.
func TestPoolClassesUnreadable(t *testing.T) {
	for _, request := range []string{
		"get " + vap + "/" + PoolClassProtectionPolicy, "get " + vapBinding + "/" + PoolClassProtectionPolicy, "get OpenGPUaaS/cluster",
		"get " + vap + "/" + WriteProtectionPolicy, "list GPUPoolClass", "list DeviceClass", "list ResourceSlice",
	} {
		t.Run(request, func(t *testing.T) {
			g := newPoolRig(t)
			g.install("hand")
			g.add("a", cardA)
			g.before = func(r string) error {
				if r == request {
					return apierrors.NewServiceUnavailable("injected")
				}
				return nil
			}
			g.fails(request)
			g.wantNoWrite(request)
			g.before = nil
			g.look()
			g.want("readable again", "a", true, ReasonPoolAccepted)
		})
	}
}

// TestPoolClassesNoteFirst: a list that cannot be written on both objects
// stops every verdict, and the next look finishes the work.
func TestPoolClassesNoteFirst(t *testing.T) {
	for _, kind := range []string{vap, vapBinding} {
		t.Run(kind, func(t *testing.T) {
			g := newPoolRig(t)
			g.add("a", cardA)
			loose := true // the first patch takes out what narrows; the second is the list
			g.before = func(r string) error {
				if r != "patch "+kind+"/"+PoolClassProtectionPolicy {
					return nil
				}
				if loose {
					loose = false
					return nil
				}
				return apierrors.NewServiceUnavailable("injected")
			}
			g.fails("the list is not written")
			if c := g.class("a"); len(c.Status.Conditions) > 0 || c.Status.Accepted != nil {
				t.Errorf("a verdict without the name noted: %+v", c.Status)
			}
			g.before = nil
			g.look()
			g.want("next look", "a", true, ReasonPoolAccepted)
			g.wantNames("next look", "a")
		})
	}
}

// TestPoolClassesStopAtFailedVerdict: nothing is written behind a verdict
// that failed.
func TestPoolClassesStopAtFailedVerdict(t *testing.T) {
	g := newPoolRig(t)
	g.add("a", cardA)
	g.add("b", cardB)
	g.before = func(r string) error {
		if r == "status GPUPoolClass/a" {
			g.before = nil
			g.review("a") // an edit between the read and the write
		}
		return nil
	}
	g.look()
	if c := g.class("b"); len(c.Status.Conditions) > 0 {
		t.Errorf("b was judged behind a failed write: %+v", c.Status)
	}
	g.look()
	g.want("next look", "a", true, ReasonPoolAccepted)
	g.want("next look", "b", true, ReasonPoolAccepted)
	g.before = func(r string) error {
		if strings.HasPrefix(r, "status ") {
			return apierrors.NewServiceUnavailable("injected")
		}
		return nil
	}
	g.review("a")
	g.fails("the status cannot be written")
}

// TestPoolClassesGoneBeforeVerdict: a class deleted within the look is no
// failure, and holds the others back for a second only.
func TestPoolClassesGoneBeforeVerdict(t *testing.T) {
	g := newPoolRig(t)
	g.add("a", cardA)
	g.add("b", cardB)
	g.before = func(r string) error {
		if r == "status GPUPoolClass/a" {
			delete(g.objs, "GPUPoolClass/a")
		}
		return nil
	}
	if res, err := g.r.ReconcilePoolClasses(t.Context()); err != nil || res.RequeueAfter != time.Second {
		t.Errorf("%+v, %v: want another look in a second", res, err)
	}
	g.look()
	g.want("next look", "b", true, ReasonPoolAccepted)
}

// errorLog keeps the errors that are logged.
type errorLog struct {
	logr.LogSink
	errs []string
}

func (l *errorLog) WithValues(...any) logr.LogSink      { return l }
func (l *errorLog) Init(logr.RuntimeInfo)               {}
func (l *errorLog) Enabled(int) bool                    { return false }
func (l *errorLog) Error(err error, _ string, _ ...any) { l.errs = append(l.errs, err.Error()) }

// TestPoolNamesLostLogged: the log says once for each loss that the list is
// gone. Without any class it is the only place that does.
func TestPoolNamesLostLogged(t *testing.T) {
	g := newPoolRig(t)
	l := &errorLog{}
	looks := func(when string, logged int) {
		t.Helper()
		for range 3 {
			if _, err := g.r.ReconcilePoolClasses(ctrl.LoggerInto(t.Context(), logr.New(l))); err != nil {
				t.Fatal(err)
			}
			g.later(time.Minute)
		}
		if len(l.errs) != logged {
			t.Errorf("%s: logged %q, want %d errors so far", when, l.errs, logged)
		}
	}
	garble := func() {
		for _, kind := range []string{vap, vapBinding} {
			g.annotate(kind, AnnotationUsedPoolNames, ptr("x"))
		}
	}
	looks("a good list", 0)
	garble()
	looks("lost", 1)
	g.annotate(vap, usedPoolNamesConfirmed, ptr("2026-12-25"))
	looks("confirmed", 1)
	garble()
	looks("lost again", 2)
}

// TestPoolClassesHandMade: the hand-made pools keep their names and cards.
func TestPoolClassesHandMade(t *testing.T) {
	g := newPoolRig(t)
	g.install("hand", "other-hand")
	g.look()
	g.wantNames("no class yet", "hand", "other-hand")
	g.put(labelledClass("hand", `device.attributes["gpu.example.com"].model == "`+cardA+`"`, nil))
	g.put(labelledClass("foreign", `device.driver == "x"`, nil))
	g.put(labelledClass("ours", `device.driver == "x"`, map[string]string{ManagedByLabel: ManagedByValue}))
	g.add("hand", cardB)
	g.add("foreign", cardB)
	g.add("a", cardA)
	g.add("ours", cardB)
	g.look()
	g.want("a hand-made name", "hand", false, ReasonPoolNameTaken)
	g.want("somebody else's DeviceClass", "foreign", false, ReasonPoolNameTaken)
	g.want("cards of a hand-made pool", "a", false, ReasonPoolCardsInHandMade)
	if m := g.class("a").Status.Conditions[0].Message; !strings.Contains(m, "node n1") || !strings.Contains(m, "pool hand") {
		t.Errorf("message %q names neither the node nor the pool", m)
	}
	g.want("a DeviceClass with our label only", "ours", false, ReasonPoolNameTaken)

	// Taken off the list in the spec, while the application still runs with it.
	cr := &v1alpha1.OpenGPUaaS{}
	if err := g.Get(t.Context(), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, cr); err != nil {
		t.Fatal(err)
	}
	cr.Spec.Pools = []string{"other-hand"}
	g.put(cr)
	g.look()
	g.want("still applied", "a", false, ReasonPoolCardsInHandMade)
	cr.Status.AppliedSpec = cr.Spec.DeepCopy()
	g.put(cr)
	g.look()
	g.want("no longer a pool", "a", true, ReasonPoolAccepted)
	g.want("its DeviceClass is still there", "hand", false, ReasonPoolNameTaken)
	delete(g.objs, "DeviceClass/hand")
	g.look()
	g.want("the name was used", "hand", false, ReasonPoolNameUsedBefore)
}

// TestPoolClassesProductAttribute: the attribute that holds the model is a
// setting.
func TestPoolClassesProductAttribute(t *testing.T) {
	g := newPoolRig(t)
	g.install("hand")
	cr := &v1alpha1.OpenGPUaaS{}
	if err := g.Get(t.Context(), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, cr); err != nil {
		t.Fatal(err)
	}
	cr.Status.AppliedSpec.Attributes.Product = "productName"
	g.put(cr)
	g.add("a", cardA)
	g.look()
	g.want("no card has the attribute", "a", false, ReasonPoolModelNotPublished)
	s := publishing("n2", 1, cardA)
	s.Spec.Devices[0].Attributes["productName"] = s.Spec.Devices[0].Attributes["model"]
	g.put(s)
	g.look()
	g.want("one has", "a", true, ReasonPoolAccepted)
}

// TestPoolClassesUntrustedInstall: names that a stranger may have put on the
// hand-made list refuse a pool, but are not kept for ever.
func TestPoolClassesUntrustedInstall(t *testing.T) {
	g := newPoolRig(t)
	g.install("hand")
	g.look()
	cr := &v1alpha1.OpenGPUaaS{}
	if err := g.Get(t.Context(), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, cr); err != nil {
		t.Fatal(err)
	}
	cr.Spec.Pools = []string{"forged"}
	g.put(cr)
	for _, kind := range []string{vap, vapBinding} {
		delete(g.objs, kind+"/"+WriteProtectionPolicy)
	}
	g.add("forged", cardA)
	g.look()
	g.want("no protection of the install object", "forged", false, ReasonPoolNameTaken)
	g.wantNames("no protection of the install object", "hand")
	if _, err := g.r.Protect(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.look()
	g.wantNames("not reviewed", "hand")
	g.later(time.Minute)
	if _, err := g.r.Protect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := g.Get(t.Context(), client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, cr); err != nil {
		t.Fatal(err)
	}
	cr.Spec.Reviewed = "yes"
	g.put(cr)
	g.look()
	g.wantNames("reviewed", "forged", "hand")
}

// TestPoolClassesNothingWithoutClasses: without any GPUPoolClass the
// application renders to the same bytes, and the operator writes nothing but
// the two objects of the protection, whose content stays the same too.
func TestPoolClassesNothingWithoutClasses(t *testing.T) {
	rendered := func() string {
		t.Helper()
		r, err := Render(FromSpec(customSpec(), Images{}))
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal([]any{r, PoolClassProtection(testID, "c")})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := rendered()
	g := newPoolRig(t)
	g.install("hand")
	kept := maps.Clone(g.objs)
	g.look()
	g.wantNames("one look", "hand")
	if rendered() != before {
		t.Error("the rendered files changed")
	}
	for _, w := range g.writes {
		if !strings.HasSuffix(w, "/"+PoolClassProtectionPolicy) {
			t.Errorf("written: %s", w)
		}
	}
	for key, o := range g.objs {
		if !reflect.DeepEqual(kept[key].Object["spec"], o.Object["spec"]) {
			t.Errorf("the spec of %s changed", key)
		}
	}
	if len(g.objs) != len(kept) {
		t.Errorf("%d objects, there were %d", len(g.objs), len(kept))
	}
	g.writes = nil
	g.look()
	g.wantNoWrite("second look")
}

// TestPoolClassGap: after a time without the protection every class that was
// there waits for a review, whatever its status says; one made later does not.
func TestPoolClassGap(t *testing.T) {
	loosened := map[string]func(*poolRig){
		"binding deleted": func(g *poolRig) { delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy) },
		"policy deleted":  func(g *poolRig) { delete(g.objs, vap+"/"+PoolClassProtectionPolicy) },
		"binding only warns, and set back before the look": func(g *poolRig) {
			for _, action := range []string{"Warn", "Deny"} {
				u := g.objs[vapBinding+"/"+PoolClassProtectionPolicy].DeepCopy()
				u.Object["spec"].(map[string]any)["validationActions"] = []any{action}
				g.store(vapBinding+"/"+PoolClassProtectionPolicy, u)
			}
		},
		"policy loosened": func(g *poolRig) {
			u := g.objs[vap+"/"+PoolClassProtectionPolicy].DeepCopy()
			u.Object["spec"].(map[string]any)["failurePolicy"] = "Ignore"
			g.store(vap+"/"+PoolClassProtectionPolicy, u)
		},
		"record taken off":  func(g *poolRig) { g.annotate(vap, AnnotationPoolClassRecord, nil) },
		"record unreadable": func(g *poolRig) { g.annotate(vap, AnnotationPoolClassRecord, ptr(`{"settled":true}{}`)) },
		"loosened while the operator repairs": func(g *poolRig) {
			first := true
			g.before = func(r string) error {
				if first && r == "patch "+vap+"/"+PoolClassProtectionPolicy {
					first = false
					u := g.objs[vap+"/"+PoolClassProtectionPolicy].DeepCopy()
					u.Object["spec"].(map[string]any)["failurePolicy"] = "Ignore"
					g.store(vap+"/"+PoolClassProtectionPolicy, u)
				}
				return nil
			}
		},
		"binding only warns while the operator repairs": func(g *poolRig) {
			first := true
			g.before = func(r string) error {
				if first && r == "patch "+vapBinding+"/"+PoolClassProtectionPolicy {
					first = false
					u := g.objs[vapBinding+"/"+PoolClassProtectionPolicy].DeepCopy()
					u.Object["spec"].(map[string]any)["validationActions"] = []any{"Warn"}
					g.store(vapBinding+"/"+PoolClassProtectionPolicy, u)
				}
				return nil
			}
		},
		"policy deleted while the operator repairs, and made again by its own apply": func(g *poolRig) {
			first := true
			g.before = func(r string) error {
				if first && r == "apply "+vap+"/"+PoolClassProtectionPolicy {
					first = false
					delete(g.objs, vap+"/"+PoolClassProtectionPolicy)
				}
				return nil
			}
		},
	}
	for name, loosen := range loosened {
		t.Run(name, func(t *testing.T) {
			g := newPoolRig(t)
			g.add("a", cardA)
			g.look()
			loosen(g)
			g.add("late", cardB)
			g.change("late", func(c *v1alpha1.GPUPoolClass) {
				c.Status.Accepted = &v1alpha1.PoolClassNodes{AllNodes: true}
				c.Status.Conditions = []metav1.Condition{{Type: ConditionPoolAccepted, Status: metav1.ConditionTrue, Reason: ReasonPoolAccepted, LastTransitionTime: metav1.NewTime(g.now)}}
			})
			g.look()
			g.before = nil
			g.want("repaired", "a", false, ReasonPoolUnprotectedWrite)
			g.want("repaired", "late", false, ReasonPoolUnprotectedWrite)
			if c := g.class("a"); c.Status.Accepted == nil || !c.Status.Accepted.AllNodes {
				t.Errorf("the pool in use lost its nodes: %+v", c.Status.Accepted)
			}

			// Within the settling time a write may still have slipped in.
			g.later(10 * time.Second)
			g.review("a")
			g.look()
			g.want("changed within the settling time", "a", false, ReasonPoolUnprotectedWrite)
			g.later(time.Minute)
			g.look()
			g.want("settled", "a", false, ReasonPoolUnprotectedWrite)
			g.later(time.Second)
			g.review("a")
			g.look()
			g.want("reviewed", "a", true, ReasonPoolAccepted)
			g.want("not reviewed", "late", false, ReasonPoolUnprotectedWrite)
			delete(g.objs, "GPUPoolClass/late")
			g.add("new", cardB)
			g.look()
			g.want("made under the protection", "new", true, ReasonPoolAccepted)
			g.writes = nil
			g.look()
			g.wantNoWrite("nothing changed")
		})
	}
}

// TestPoolClassGapInterrupted: whatever fails after the repair, the gap is
// not forgotten.
func TestPoolClassGapInterrupted(t *testing.T) {
	for _, tc := range []struct{ name, fails string }{
		{"the read before the repair", "get " + vap + "/" + PoolClassProtectionPolicy},
		{"the repair of the binding", "apply " + vapBinding + "/" + PoolClassProtectionPolicy},
		{"the list of the classes", "list GPUPoolClass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newPoolRig(t)
			g.add("a", cardA)
			g.look()
			delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
			g.before = func(r string) error {
				if r == tc.fails {
					return apierrors.NewServiceUnavailable("injected")
				}
				return nil
			}
			g.fails(tc.name)
			if g.objs[vap+"/"+PoolClassProtectionPolicy] == nil {
				t.Error("the policy was not kept in place")
			}
			g.before = nil
			g.look()
			g.want("next look", "a", false, ReasonPoolUnprotectedWrite)
		})
	}
	t.Run("the record", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		delete(g.objs, vapBinding+"/"+PoolClassProtectionPolicy)
		n := 0
		g.before = func(r string) error {
			if r == "patch "+vap+"/"+PoolClassProtectionPolicy {
				if n++; n == 2 {
					return apierrors.NewServiceUnavailable("injected")
				}
			}
			return nil
		}
		g.fails("the record")
		g.before = nil
		g.look()
		g.want("next look", "a", false, ReasonPoolUnprotectedWrite)
	})
	t.Run("the settling read", func(t *testing.T) {
		// The time passes, but the classes were never read: not settled.
		g := newPoolRig(t)
		g.lose()
		g.before = func(r string) error {
			if r == "list GPUPoolClass" {
				return apierrors.NewServiceUnavailable("injected")
			}
			return nil
		}
		g.fails("the settling read")
		g.add("slipped-in", cardA)
		g.later(time.Hour)
		g.before = nil
		g.look()
		g.want("read at last", "slipped-in", false, ReasonPoolUnprotectedWrite)
	})
}

// TestPoolClassOwnChange: the policy names the application's controller, so
// the operator changes it itself when the application is installed. That is
// no gap.
func TestPoolClassOwnChange(t *testing.T) {
	g := newPoolRig(t)
	g.add("a", cardA)
	g.look()
	generation := g.objs[vap+"/"+PoolClassProtectionPolicy].GetGeneration()
	for _, controller := range []string{"system:serviceaccount:ns:controller", "system:serviceaccount:ns:other"} {
		if err := g.r.ProtectPoolClassesFor(t.Context(), controller); err != nil {
			t.Fatal(err)
		}
	}
	if got := g.objs[vap+"/"+PoolClassProtectionPolicy].GetGeneration(); got != generation+2 {
		t.Fatalf("generation %d after %d: the policy did not change as the test needs", got, generation)
	}
	g.look()
	g.want("the operator changed the policy", "a", true, ReasonPoolAccepted)
}

// TestPoolNamesOneCopy: one good list is enough, and both are right again
// after one look.
func TestPoolNamesOneCopy(t *testing.T) {
	for name, damage := range map[string]*string{"lost": nil, "garbled": ptr("x"), "empty": ptr("")} {
		for _, kind := range []string{vap, vapBinding} {
			t.Run(kind+" "+name, func(t *testing.T) {
				g := newPoolRig(t)
				g.add("a", cardA)
				g.look()
				g.annotate(kind, AnnotationUsedPoolNames, damage)
				g.look()
				g.want("repaired", "a", true, ReasonPoolAccepted)
				g.wantNames("repaired", "a")
			})
		}
	}
	t.Run("both, each with a name the other lacks", func(t *testing.T) {
		g := newPoolRig(t)
		g.annotate(vap, AnnotationUsedPoolNames, ptr(`[{"name":"x","uid":"u1","model":"m"},{"name":"z"}]`))
		g.annotate(vapBinding, AnnotationUsedPoolNames, ptr(`[{"name":"y"},{"name":"z"}]`))
		g.look()
		g.wantNames("taken together", "x", "y", "z")
	})
}

// TestPoolNamesLost: the loss is a gap too, a forged status starts no new
// list, and only a confirmation does, once.
func TestPoolNamesLost(t *testing.T) {
	g := newPoolRig(t)
	g.install("hand")
	g.add("a", cardA)
	g.add("gone", cardB)
	g.look()
	delete(g.objs, "GPUPoolClass/gone")
	g.lose()
	g.change("a", func(c *v1alpha1.GPUPoolClass) { c.Status.Conditions[0].Status = metav1.ConditionTrue })
	kept := g.class("a").Status.Accepted
	for _, when := range []string{"first look", "second look", "third look"} {
		res, err := g.r.ReconcilePoolClasses(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if res.RequeueAfter == 0 || res.RequeueAfter > waitAssignment {
			t.Errorf("%s: next look after %s: an administrator waits for it", when, res.RequeueAfter)
		}
		g.want(when, "a", false, ReasonPoolNamesLost)
		if !reflect.DeepEqual(g.class("a").Status.Accepted, kept) {
			t.Errorf("%s: accepted changed to %+v", when, g.class("a").Status.Accepted)
		}
		for _, kind := range []string{vap, vapBinding} {
			if text, ok := g.annotation(kind, AnnotationUsedPoolNames); ok {
				t.Errorf("%s: a new list on the %s though nobody confirmed it: %s", when, kind, text)
			}
		}
		g.later(time.Minute)
	}

	// Stopped between the two writes of the new list.
	g.annotate(vap, usedPoolNamesConfirmed, ptr("2026-12-25"))
	n := 0
	g.before = func(r string) error {
		if r == "patch "+vapBinding+"/"+PoolClassProtectionPolicy {
			if n++; n == 2 {
				return apierrors.NewServiceUnavailable("injected")
			}
		}
		return nil
	}
	g.fails("the binding")
	g.before = nil
	if _, still := g.annotation(vap, usedPoolNamesConfirmed); still {
		t.Error("the confirmation outlives the list it started")
	}
	// The new list is there, though not twice yet: what is proven is said.
	g.want("written once", "a", false, ReasonPoolUnprotectedWrite)
	if !reflect.DeepEqual(g.class("a").Status.Accepted, kept) {
		t.Errorf("written once: accepted changed to %+v", g.class("a").Status.Accepted)
	}
	g.look()
	g.wantNames("confirmed", "a", "hand")
	g.want("confirmed, but written in the gap", "a", false, ReasonPoolUnprotectedWrite)
	g.review("a")
	g.look()
	g.want("reviewed", "a", true, ReasonPoolAccepted)

	// Lost again: the old confirmation does not answer for it.
	g.lose()
	g.settle()
	g.want("lost again", "a", false, ReasonPoolNamesLost)
}

// TestPoolNamesGarbled: a list that cannot be understood proves that there
// was one, also without any class.
func TestPoolNamesGarbled(t *testing.T) {
	g := newPoolRig(t)
	g.add("old", cardA)
	g.look()
	delete(g.objs, "GPUPoolClass/old")
	g.annotate(vap, AnnotationUsedPoolNames, ptr(`[{"name":"old"},{}]`))
	g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
	g.writes = nil
	g.look()
	g.look()
	g.wantNoWrite("garbled, no class")
	g.add("old", cardA)
	g.look()
	g.want("an old name", "old", false, ReasonPoolNamesLost)
	g.annotate(vap, usedPoolNamesConfirmed, ptr(""))
	g.look()
	g.want("an empty confirmation", "old", false, ReasonPoolNamesLost)
	g.annotate(vap, usedPoolNamesConfirmed, ptr("me"))
	g.look()
	g.want("confirmed", "old", true, ReasonPoolAccepted)
	g.wantNames("confirmed", "old")
	if _, still := g.annotation(vap, usedPoolNamesConfirmed); still {
		t.Error("the confirmation is still there")
	}
}

// TestPoolNamesNeedlessConfirmation: a confirmation beside a good list is
// taken off, or it would answer for a later loss.
func TestPoolNamesNeedlessConfirmation(t *testing.T) {
	g := newPoolRig(t)
	g.add("a", cardA)
	g.look()
	g.annotate(vap, usedPoolNamesConfirmed, ptr("me"))
	g.look()
	if _, still := g.annotation(vap, usedPoolNamesConfirmed); still {
		t.Error("the confirmation is still there")
	}
	g.wantNames("the list", "a")
	g.annotate(vap, AnnotationUsedPoolNames, nil)
	g.annotate(vapBinding, AnnotationUsedPoolNames, nil)
	g.look()
	g.want("lost later", "a", false, ReasonPoolNamesLost)
}

// TestPoolNamesText: what is written is read back, and one bad entry makes
// the whole list unreadable.
func TestPoolNamesText(t *testing.T) {
	for _, names := range [][]UsedPoolName{nil, {{Name: "hand"}, {Name: "a", UID: "u", Model: "NVIDIA A100-SXM4-80GB", Driver: "gpu.nvidia.com"}, {Name: "b", UID: "v", Model: "m"}}} {
		text, err := usedPoolNamesText(names)
		if err != nil {
			t.Fatal(err)
		}
		if len(names) == 0 && text != "[]" {
			t.Errorf("no names are written as %q, want an explicit empty list", text)
		}
		got, err := parseUsedPoolNames(text)
		if err != nil || len(got) != len(names) {
			t.Errorf("%q: %+v, %v, want %+v", text, got, err, names)
		}
		for _, n := range names {
			if !slices.Contains(got, n) {
				t.Errorf("%q lost %+v", text, n)
			}
		}
	}
	for _, text := range []string{
		"", " ", "x", "null", "{}", `["a"]`, "[", "[]x", "[][]", `[{}]`, `[null]`, `[{"name":""}]`, `[{"name":"a"},{"uid":"u"}]`,
		`[{"name":"a","new":1}]`, `[{"name":"a","driver":1}]`, `[{"name":1}]`, `[{"name":"a"},`, `[{"name":"` + strings.Repeat("a", 254) + `"}]`,
	} {
		if got, err := parseUsedPoolNames(text); err == nil || got != nil {
			t.Errorf("%q is read as %+v, %v", text, got, err)
		}
	}
	// The limit of all annotations of an object is 256 KiB.
	var longest []UsedPoolName
	for i := range maxUsedPoolNames {
		longest = append(longest, UsedPoolName{Name: fmt.Sprintf("%03d", i) + strings.Repeat("a", 250), UID: types.UID(strings.Repeat("u", 36)), Model: strings.Repeat("m", 64), Driver: strings.Repeat("d", 63)})
	}
	if text, err := usedPoolNamesText(longest); err != nil || len(text) > 128<<10 || len(text) < 90<<10 {
		t.Errorf("%d bytes, %v: want less than half the room of an object", len(text), err)
	}
}

// TestUsedNamesJoined: the two copies are joined by name and UID. What only
// one of two entries knows is kept; what they say differently stays as two
// entries, for the reader to see.
func TestUsedNamesJoined(t *testing.T) {
	entry := func(uid, model, driver string) UsedPoolName {
		return UsedPoolName{Name: "a", UID: types.UID(uid), Model: model, Driver: driver}
	}
	type list = []UsedPoolName
	for _, tc := range []struct {
		name                  string
		policy, binding, want list
	}{
		{"the same", list{entry("1", "m", "d")}, list{entry("1", "m", "d")}, list{entry("1", "m", "d")}},
		{"the driver only on the binding", list{entry("1", "m", "")}, list{entry("1", "m", "d")}, list{entry("1", "m", "d")}},
		{"the driver only on the policy", list{entry("1", "m", "d")}, list{entry("1", "m", "")}, list{entry("1", "m", "d")}},
		{"no driver at all", list{entry("1", "m", "")}, list{entry("1", "m", "")}, list{entry("1", "m", "")}},
		{"two drivers", list{entry("1", "m", "d")}, list{entry("1", "m", "e")}, list{entry("1", "m", "d"), entry("1", "m", "e")}},
		{"two drivers and none", list{entry("1", "m", "d"), entry("1", "m", "e")}, list{entry("1", "m", "")}, list{entry("1", "m", "d"), entry("1", "m", "e")}},
		{"two models", list{entry("1", "m", "d")}, list{entry("1", "n", "")}, list{entry("1", "m", "d"), entry("1", "n", "")}},
		{"two UIDs", list{entry("1", "m", "d")}, list{entry("2", "m", "")}, list{entry("1", "m", "d"), entry("2", "m", "")}},
		{"a hand-made entry beside", list{{Name: "a"}}, list{entry("1", "m", "d")}, list{{Name: "a"}, entry("1", "m", "d")}},
		{"another name with the same UID", list{{Name: "b", UID: "1"}}, list{entry("1", "m", "d")}, list{{Name: "b", UID: "1"}, entry("1", "m", "d")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carrier := func(names list) *unstructured.Unstructured {
				text, err := usedPoolNamesText(names)
				if err != nil {
					t.Fatal(err)
				}
				u := &unstructured.Unstructured{Object: map[string]any{}}
				u.SetAnnotations(map[string]string{AnnotationUsedPoolNames: text})
				return u
			}
			got := poolClassGuard{policy: carrier(tc.policy), binding: carrier(tc.binding)}.usedPoolNames()
			if !got.found || got.garbled || !slices.Equal(got.used, tc.want) {
				t.Errorf("%+v, want %+v", got, tc.want)
			}
		})
	}
}

// The look notes the driver of the ResourceSlices with the name.
func TestPoolNameNotedWithItsDriver(t *testing.T) {
	g := newPoolRig(t)
	g.add("a", cardA)
	g.look()
	for _, kind := range []string{vap, vapBinding} {
		if text, _ := g.annotation(kind, AnnotationUsedPoolNames); !strings.Contains(text, `"driver":"gpu.example.com"`) {
			t.Errorf("the list on the %s is %s", kind, text)
		}
	}
}

// TestPoolClassesRequest: the judge has its own request in the queue of the
// install, so the two never run at the same time, and an event of a class
// does not start an install.
func TestPoolClassesRequest(t *testing.T) {
	g := newPoolRig(t)
	g.add("a", cardA)
	if _, err := g.r.Reconcile(t.Context(), poolClassesRequest); err != nil {
		t.Fatal(err)
	}
	g.want("through the queue", "a", true, ReasonPoolAccepted)
	if poolClassesRequest.Name == v1alpha1.OpenGPUaaSName {
		t.Error("the request is the install's")
	}
	if res, err := g.r.ReconcilePoolClasses(t.Context()); err != nil || res.RequeueAfter != classLook {
		t.Errorf("%+v, %v: want a look every %s while the pool is being prepared", res, err, classLook)
	}
	delete(g.objs, "GPUPoolClass/a")
	if res, err := g.r.ReconcilePoolClasses(t.Context()); err != nil || res.RequeueAfter != resyncPeriod {
		t.Errorf("%+v, %v: want a look every %s", res, err, resyncPeriod)
	}
}

// TestPoolClassPolicyStatusWrite: Kubernetes writes the result of its type
// check in the status of a policy just after each change of it, so between
// the operator's read and its record. That is no gap, and holds nothing back.
// An annotation written by somebody else then is not overwritten.
func TestPoolClassPolicyStatusWrite(t *testing.T) {
	policy := vap + "/" + PoolClassProtectionPolicy
	g := newPoolRig(t)
	g.add("a", cardA)
	g.look()
	between := func(times int, write func(u *unstructured.Unstructured)) {
		n := 0
		g.before = func(r string) error {
			// The first patch of a pass takes out what narrows the policy.
			if r == "patch "+policy {
				if n++; n > 1 && n <= times+1 {
					u := g.objs[policy].DeepCopy()
					write(u)
					g.store(policy, u)
				}
			}
			return nil
		}
	}
	checked := func(u *unstructured.Unstructured) {
		u.Object["status"] = map[string]any{"observedGeneration": u.GetGeneration(), "note": fmt.Sprint(g.last)}
	}
	between(2, checked)
	if err := g.r.ProtectPoolClassesFor(t.Context(), "system:serviceaccount:ns:controller"); err != nil {
		t.Fatalf("a status write in between: %v", err)
	}
	g.before = nil
	g.look()
	g.want("the type check was written in between", "a", true, ReasonPoolAccepted)

	between(1000, checked)
	if err := g.r.ProtectPoolClassesFor(t.Context(), "system:serviceaccount:ns:other"); !apierrors.IsConflict(err) {
		t.Errorf("a status that never rests: %v, want a conflict", err)
	}
	between(1, func(u *unstructured.Unstructured) {
		notes := u.GetAnnotations()
		notes[usedPoolNamesConfirmed] = "2026-12-25"
		u.SetAnnotations(notes)
	})
	g.add("b", cardB)
	g.annotate(vap, AnnotationPoolClassRecord, nil)
	g.fails("an annotation written in between")
	if _, ok := g.annotation(vap, usedPoolNamesConfirmed); !ok {
		t.Error("the annotation of the administrator is gone")
	}
}

// TestPoolClassesWithinOneLook: what happens between two requests of one look
// is not taken for what was there before.
func TestPoolClassesWithinOneLook(t *testing.T) {
	// at runs do before the n-th such request, and gives its answer. The
	// removals, which come first, make each of these requests once.
	at := func(g *poolRig, n int, request string, do func() error) {
		g.before = func(r string) error {
			if r != request {
				return nil
			}
			if n--; n != 0 {
				return nil
			}
			return do()
		}
	}
	policy := vap + "/" + PoolClassProtectionPolicy
	t.Run("the policy is loosened after the record", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		done := false
		// For the removals, before the repair, after it, and for the names.
		at(g, 4, "get "+policy, func() error {
			done = true
			u := g.objs[policy].DeepCopy()
			u.Object["spec"].(map[string]any)["failurePolicy"] = "Ignore"
			g.store(policy, u)
			return nil
		})
		g.fails("loosened after the record")
		if c := g.class("a"); !done || len(c.Status.Conditions) > 0 {
			t.Errorf("loosened: %v; verdict %+v, want none", done, c.Status)
		}
		g.before = nil
		g.look()
		g.want("next look", "a", false, ReasonPoolUnprotectedWrite)
	})
	t.Run("a class appears before the record is settled", func(t *testing.T) {
		g := bareRig(t)
		at(g, 3, "list GPUPoolClass", func() error {
			g.add("slipped-in", cardA)
			return nil
		})
		g.look()
		g.want("same look", "slipped-in", false, ReasonPoolUnprotectedWrite)
		g.before = nil
		g.later(time.Minute)
		g.look()
		g.want("settled", "slipped-in", false, ReasonPoolUnprotectedWrite)
	})
	t.Run("a policy that could not be read once is no gap", func(t *testing.T) {
		g := newPoolRig(t)
		g.add("a", cardA)
		g.look()
		at(g, 2, "get "+policy, func() error { return apierrors.NewServiceUnavailable("injected") })
		g.fails("the first read")
		g.look()
		g.want("next look", "a", true, ReasonPoolAccepted)
	})
	t.Run("the install object is unreadable the second time", func(t *testing.T) {
		g := newPoolRig(t)
		g.install("hand")
		g.add("hand", cardA)
		at(g, 3, "get OpenGPUaaS/cluster", func() error { return apierrors.NewServiceUnavailable("injected") })
		g.fails("the second read")
		if c := g.class("hand"); len(c.Status.Conditions) > 0 {
			t.Errorf("judged without the hand-made pools: %+v", c.Status)
		}
	})
}
