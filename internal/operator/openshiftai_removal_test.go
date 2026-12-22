package operator

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/openshiftai/removaltest"
)

// removalKube is an aiKube with the application's namespace, for the
// uninstall.
type removalKube struct {
	*aiKube
	namespace *corev1.Namespace // nil: gone
}

func (k *removalKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	switch o := obj.(type) {
	case *corev1.Namespace:
		if k.namespace == nil {
			return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
		}
		k.namespace.DeepCopyInto(o)
		return nil
	case *rbacv1.ClusterRoleBinding: // the portal administrators'
		return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	case *unstructured.Unstructured:
		if o.GetKind() == "OpenGPUaaS" {
			o.SetName(key.Name)
			o.SetUID(testCRUID)
			o.SetFinalizers([]string{Finalizer})
			return nil
		}
	}
	return k.aiKube.Get(ctx, key, obj)
}

func (k *removalKube) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return nil
}

func (k *removalKube) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*corev1.Namespace); ok {
		now := metav1.Now()
		k.namespace.DeletionTimestamp = &now
		return nil
	}
	return k.aiKube.Delete(ctx, obj, opts...)
}

func objectKey(u *unstructured.Unstructured) string { return u.GetKind() + "/" + u.GetName() }

// setState gives a rendered object of the option a state of the table.
func setState(t *testing.T, u *unstructured.Unstructured, s removaltest.State) {
	t.Helper()
	if !s.Ours {
		u.SetLabels(nil)
	}
	set := func(value any, path ...string) {
		if err := unstructured.SetNestedField(u.Object, value, path...); err != nil {
			t.Fatal(err)
		}
	}
	var items []any
	for _, target := range s.Targets {
		ns := map[string]string{"here": "gpu-apps", "else": "elsewhere"}[target]
		switch u.GetKind() {
		case "MutatingWebhookConfiguration":
			hooks, _, _ := unstructured.NestedSlice(u.Object, "webhooks")
			hook := runtime.DeepCopyJSONValue(hooks[0]).(map[string]any)
			switch target {
			case "?":
				hook["clientConfig"] = map[string]any{"url": "https://x.example.com/"}
			case "?service":
				hook["clientConfig"] = map[string]any{"service": map[string]any{"name": "s"}}
			default:
				hook["clientConfig"] = service(ns)
			}
			items = append(items, hook)
		case "ClusterRoleBinding":
			subject := map[string]any{"kind": "Group", "name": "s"}
			if ns != "" {
				subject = map[string]any{"kind": "ServiceAccount", "name": "s", "namespace": ns}
			}
			items = append(items, subject)
		default:
			t.Fatalf("%s has no targets", objectKey(u))
		}
	}
	if len(items) > 0 {
		set(items, map[string]string{"MutatingWebhookConfiguration": "webhooks", "ClusterRoleBinding": "subjects"}[u.GetKind()])
	}
	if s.Bound == "" {
		return
	}
	switch u.GetKind() {
	case "ClusterRoleBinding":
		set(s.Bound, "roleRef", "name")
	case "ValidatingAdmissionPolicyBinding":
		set(s.Bound, "spec", "policyName")
	default:
		t.Fatalf("%s binds nothing", objectKey(u))
	}
}

// TestOptionRemovalTable: what the removal of the option does, by whose its
// objects are (removaltest/removal.txt, which the scripts' test reads too), in
// every way the option goes: turned off, uninstalled, and uninstalled with the
// namespace going or gone.
func TestOptionRemovalTable(t *testing.T) {
	spec := optionOn(customSpec())
	option := mustRender(t, spec)[PartOpenShiftAI]
	option = append(option, typeCheckCopies(option)[0])
	cases, err := removaltest.Cases()
	if err != nil {
		t.Fatal(err)
	}

	// Every object, and every two kinds, are in the table; the objects in the
	// application's namespace, which name nothing, count as one kind.
	class := func(object string) string {
		kind, _, _ := strings.Cut(object, "/")
		if clusterScoped[kind] {
			return kind
		}
		return "Namespaced"
	}
	singles, pairs := map[string]bool{}, map[[2]string]bool{}
	for _, c := range cases {
		if len(c.Objects) == 1 {
			singles[c.Objects[0]] = true
			continue
		}
		a, b := class(c.Objects[0]), class(c.Objects[1])
		pairs[[2]string{a, b}], pairs[[2]string{b, a}] = true, true
	}
	for i, u := range option {
		if !singles[u.GetKind()] {
			t.Errorf("removal.txt has no single for the kind %s: decide whose its objects are", u.GetKind())
		}
		for _, v := range option[i+1:] {
			if a, b := class(objectKey(u)), class(objectKey(v)); !pairs[[2]string{a, b}] {
				t.Errorf("removal.txt has no pair of the kinds %s and %s", a, b)
			}
		}
	}

	for _, c := range cases {
		subjects := [][]string{c.Objects}
		ways := []string{"off", "gone"}
		if len(c.Objects) == 1 {
			subjects, ways = nil, []string{"off", "uninstall", "going", "gone"}
			for _, u := range option {
				if u.GetKind() == c.Objects[0] {
					subjects = append(subjects, []string{objectKey(u)})
				}
			}
		}
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			for _, objects := range subjects {
				for _, way := range ways {
					testRemoval(t, spec, option, c, objects, way)
				}
			}
		})
	}
}

// testRemoval is one case of the table, for these objects and one way in which
// the option goes.
func testRemoval(t *testing.T, spec v1alpha1.OpenGPUaaSSpec, option []*unstructured.Unstructured, c removaltest.Case, objects []string, way string) {
	t.Helper()
	k := &removalKube{aiKube: newAIKube(), namespace: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "gpu-apps", UID: "ns", Labels: map[string]string{ManagedByLabel: ManagedByValue}, Annotations: map[string]string{InstallMarkerAnnotation: testCRUID},
	}}}
	found := 0
	for _, u := range option {
		live := u.DeepCopy()
		live.SetUID("uid")
		live.SetResourceVersion("1")
		if i := slices.Index(objects, objectKey(u)); i >= 0 {
			setState(t, live, c.States[i])
			found++
		}
		k.objs[objectKey(u)] = live
	}
	if found != len(objects) {
		t.Fatalf("the option has not all of %v", objects)
	}
	all := slices.Sorted(maps.Keys(k.objs))
	var logged strings.Builder
	ctx := logr.NewContext(context.Background(), logr.FromSlogHandler(slog.NewTextHandler(&logged, nil)))
	r := &Reconciler{Client: &crClient{}, Kube: k}

	held := "" // what the condition says while everything is kept
	if way == "off" {
		var err error
		if held, _, err = r.removeOpenShiftAI(ctx, FromSpec(spec, Images{}), false); err != nil {
			t.Fatal(err)
		}
	} else {
		now := metav1.Now()
		switch way {
		case "going":
			k.namespace.DeletionTimestamp = &now
		case "gone":
			k.namespace = nil
		}
		cr := deletingCR()
		for pass := 0; ; pass++ {
			_, err := r.uninstall(ctx, cr)
			if errors.Is(err, errFinalizerRemoved) {
				break
			}
			if err != nil || pass > 3 {
				t.Fatalf("%v, %s: pass %d: %v", objects, way, pass, err)
			}
			if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting); c.Reason == ReasonObjectsLeft {
				held = c.Message
				break
			}
			if k.namespace != nil && k.namespace.DeletionTimestamp != nil {
				k.namespace = nil // Kubernetes ends its deletion
			}
		}
	}

	stops := len(c.Want.Holds) > 0 && (way == "off" || way == "uninstall")
	if stops != (held != "") {
		t.Errorf("%v, %s: held %q, want held: %v", objects, way, held, stops)
	}
	if stops && (k.namespace == nil || k.namespace.DeletionTimestamp != nil) {
		t.Errorf("%v, %s: held, and the namespace goes", objects, way)
	}
	// Once the uninstall is through, the namespace takes the others with it.
	there := func(keys []string) []string {
		return slices.DeleteFunc(keys, func(key string) bool {
			kind, _, _ := strings.Cut(key, "/")
			return way != "off" && !stops && !clusterScoped[kind]
		})
	}
	var named []string
	for _, i := range c.Want.Holds {
		named = append(named, objects[i])
	}
	if !stops { // stopped, it names what holds; else, all that stays
		for _, i := range c.Want.Stays {
			named = append(named, objects[i])
		}
	}
	named = there(named)
	want := slices.Sorted(slices.Values(named))
	if stops {
		want = there(all)
	}
	if left := there(slices.Sorted(maps.Keys(k.objs))); !slices.Equal(left, want) {
		t.Errorf("%v, %s: left %v, want %v", objects, way, left, want)
	}
	said := logged.String()
	if stops {
		said = held
	}
	for _, key := range named {
		if !strings.Contains(said, key) {
			t.Errorf("%v, %s: %s stays and is not named:\n%s", objects, way, key, said)
		}
	}
}

// TestOptionInstallTable: what turning the option on does with a binding that
// is there already (the "install" rows of the table). One of the operator's
// that somebody changed is written over, but not while the role or the policy
// that it binds is missing: written first, that would give the binding its
// effect back, for as long as the install does not reach the binding.
func TestOptionInstallTable(t *testing.T) {
	cases, err := removaltest.Installs()
	if err != nil || len(cases) == 0 {
		t.Fatal(len(cases), err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			k := newAIKube()
			r, cr := aiReconciler(k, kindsServed(notebookGVK, isvcGVK, dscGVK)), readyCR()
			if _, cond := runOption(t, r, cr, true); cond == nil || cond.Reason != "Installed" {
				t.Fatalf("first install: %+v", cond)
			}
			live := k.objs[c.Binding]
			installed := live.DeepCopy()
			setState(t, live, c.State)
			changed := live.DeepCopy()
			if k.objs[c.Bound] == nil {
				t.Fatalf("%s is not installed", c.Bound)
			}
			if c.Missing {
				delete(k.objs, c.Bound)
			}
			k.order = nil
			_, cond := runOption(t, r, cr, true)
			writes := slices.DeleteFunc(k.order, func(s string) bool { return strings.HasSuffix(s, "/"+WebhookRestrictionPolicy) })
			if c.Want == "refuse" {
				if cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, c.Binding) || len(writes) > 0 {
					t.Errorf("condition %+v, writes %v; want a refusal that names the binding", cond, writes)
				}
				if !reflect.DeepEqual(k.objs[c.Binding].Object, changed.Object) {
					t.Error("the binding was written over")
				}
				return
			}
			if cond.Reason != "Installed" || k.objs[c.Bound] == nil {
				t.Errorf("condition %+v, writes %v; want it installed", cond, writes)
			}
			if now := k.objs[c.Binding]; !IsManaged(now.GetLabels()) || !reflect.DeepEqual(now.Object["subjects"], installed.Object["subjects"]) || binds(now) != binds(installed) {
				t.Errorf("the binding is not as the operator ships it: %v", now.Object)
			}
		})
	}
}

// TestOptionRemovalLeavesAnotherInstall: the objects of an install of the
// option by the script, for another namespace, need nothing of ours: they
// stay, all of them, and hold nothing.
func TestOptionRemovalLeavesAnotherInstall(t *testing.T) {
	spec := optionOn(customSpec())
	k := &removalKube{aiKube: newAIKube()}
	for _, u := range mustRender(t, spec)[PartOpenShiftAI] {
		live := u.DeepCopy()
		s := removaltest.State{}
		if kind := u.GetKind(); kind == "MutatingWebhookConfiguration" || kind == "ClusterRoleBinding" {
			s.Targets = []string{"else"}
		}
		setState(t, live, s)
		k.objs[objectKey(u)] = live
	}
	all := len(k.objs)
	r := &Reconciler{Client: &crClient{}, Kube: k}
	if held, _, err := r.removeOpenShiftAI(context.Background(), FromSpec(spec, Images{}), false); held != "" || err != nil || len(k.objs) != all {
		t.Errorf("held %q, %v, %d of %d objects left", held, err, len(k.objs), all)
	}
}

// TestOptionBindingsNameTheirOwn: judge takes a binding for ours only when it
// binds the role, or the policy, of its own name.
func TestOptionBindingsNameTheirOwn(t *testing.T) {
	for _, u := range mustRender(t, optionOn(baseSpec()))[PartOpenShiftAI] {
		if of := binds(u); of != "" && !strings.HasSuffix(of, "/"+u.GetName()) {
			t.Errorf("%s binds %q: judge would hold it", objectKey(u), of)
		}
	}
}
