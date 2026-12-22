package operator

import (
	"context"
	"errors"
	"log/slog"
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

// removalCell is one state an object of the option can be in, and what
// becomes of it.
type removalCell struct {
	name   string
	change func(u *unstructured.Unstructured)
	want   verdict
}

func unlabelled(u *unstructured.Unstructured) { u.SetLabels(nil) }

// removalCells are the states of an object of the kind. A kind that is not
// here fails the test: whose its objects are must be decided first.
func removalCells(t *testing.T, kind string) []removalCell {
	t.Helper()
	set := func(field string, items ...map[string]any) func(*unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			old, _, _ := unstructured.NestedSlice(u.Object, field)
			var list []any
			for _, item := range items {
				next := item
				if field == "webhooks" {
					next = runtime.DeepCopyJSONValue(old[0]).(map[string]any)
					next["clientConfig"] = item
				}
				list = append(list, next)
			}
			if err := unstructured.SetNestedSlice(u.Object, list, field); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Each combination of targets, with and without our label; alone is what
	// becomes of an object that serves another namespace only.
	combined := func(field string, alone verdict, here, elsewhere, unclear map[string]any) []removalCell {
		var cells []removalCell
		for _, c := range []struct {
			name          string
			items         []map[string]any
			ours, foreign verdict
		}{
			{"here", []map[string]any{here}, verdictRemove, verdictHold},
			{"here twice", []map[string]any{here, here}, verdictRemove, verdictHold},
			{"elsewhere", []map[string]any{elsewhere}, alone, alone},
			{"here and elsewhere", []map[string]any{here, elsewhere}, verdictHold, verdictHold},
			{"elsewhere and here", []map[string]any{elsewhere, here}, verdictHold, verdictHold},
			{"here and unclear", []map[string]any{here, unclear}, verdictHold, verdictHold},
			{"unclear", []map[string]any{unclear}, verdictHold, verdictHold},
			{"unclear and elsewhere", []map[string]any{unclear, elsewhere}, verdictHold, verdictHold},
		} {
			change := set(field, c.items...)
			cells = append(cells,
				removalCell{"our label, " + c.name, change, c.ours},
				removalCell{"no label, " + c.name, func(u *unstructured.Unstructured) { change(u); unlabelled(u) }, c.foreign})
		}
		return cells
	}
	other := func(foreign verdict, path ...string) []removalCell {
		change := func(u *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(u.Object, "somebody-elses", path...); err != nil {
				t.Fatal(err)
			}
		}
		return []removalCell{
			{"our label, of another " + path[0], change, verdictHold},
			{"no label, of another " + path[0], func(u *unstructured.Unstructured) { change(u); unlabelled(u) }, foreign},
		}
	}
	plain := []removalCell{
		{"our label", func(*unstructured.Unstructured) {}, verdictRemove},
		{"no label", unlabelled, verdictLeave},
	}
	subject := func(kind, ns string) map[string]any {
		s := map[string]any{"kind": kind, "name": "s"}
		if ns != "" {
			s["namespace"] = ns
		}
		return s
	}
	switch kind {
	case "MutatingWebhookConfiguration":
		cells := combined("webhooks", verdictLeave, service("gpu-apps"), service("elsewhere"), map[string]any{"url": "https://x.example.com/"})
		return append(cells, removalCell{"our label, a service of no namespace", set("webhooks", map[string]any{"service": map[string]any{"name": "s"}}), verdictHold})
	case "ClusterRoleBinding":
		// Held also for a subject elsewhere, which has its rights from our role.
		return append(combined("subjects", verdictHold, subject("ServiceAccount", "gpu-apps"), subject("ServiceAccount", "elsewhere"), subject("Group", "")),
			other(verdictHold, "roleRef", "name")...) // its subject is ours
	case "ValidatingAdmissionPolicyBinding":
		plain[1].want = verdictHold // it binds our policy
		return append(plain, other(verdictLeave, "spec", "policyName")...)
	case "ValidatingAdmissionPolicy", "ClusterRole", // named by bindings, naming nothing
		"ServiceAccount", "Service", "Deployment", "NetworkPolicy", "ServiceMonitor": // in the application's namespace
		return plain
	}
	t.Fatalf("no cells for the kind %s: decide whose its objects are", kind)
	return nil
}

// TestOptionRemovalCells: every object that the removal of the option can
// delete, in every state of ownership, in every way the option goes: turned
// off, uninstalled, and uninstalled with the namespace going or gone. What is
// held keeps everything while there is something to keep; once the namespace
// goes it is named and stays, and the rest goes.
func TestOptionRemovalCells(t *testing.T) {
	spec := optionOn(customSpec())
	option := mustRender(t, spec)[PartOpenShiftAI]
	option = append(option, typeCheckCopies(option)[0])
	for _, subject := range option {
		t.Run(subject.GetKind()+"/"+subject.GetName(), func(t *testing.T) {
			t.Parallel()
			testRemovalCells(t, spec, option, subject)
		})
	}
}

// testRemovalCells is one row of the table: every state of the object
// subject, with the others of the option as they were installed.
func testRemovalCells(t *testing.T, spec v1alpha1.OpenGPUaaSSpec, option []*unstructured.Unstructured, subject *unstructured.Unstructured) {
	key := func(u *unstructured.Unstructured) string { return u.GetKind() + "/" + u.GetName() }
	for _, cell := range removalCells(t, subject.GetKind()) {
		for _, way := range []string{"off", "uninstall", "going", "gone"} {
			name := key(subject) + ", " + cell.name + ", " + way
			k := &removalKube{aiKube: newAIKube(), namespace: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: "gpu-apps", UID: "ns", Labels: map[string]string{ManagedByLabel: ManagedByValue}, Annotations: map[string]string{InstallMarkerAnnotation: testCRUID},
			}}}
			for _, u := range option {
				live := u.DeepCopy()
				live.SetUID("uid")
				live.SetResourceVersion("1")
				if key(u) == key(subject) {
					cell.change(live)
				}
				k.objs[key(u)] = live
			}
			all := len(k.objs)
			var logged strings.Builder
			ctx := logr.NewContext(context.Background(), logr.FromSlogHandler(slog.NewTextHandler(&logged, nil)))
			r := &Reconciler{Client: &crClient{}, Kube: k}

			held := "" // what the condition says while everything is kept
			if way == "off" {
				var err error
				if held, _, err = r.removeOpenShiftAI(ctx, FromSpec(spec, Images{}), false); err != nil {
					t.Fatalf("%s: %v", name, err)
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
						t.Fatalf("%s: pass %d: %v", name, pass, err)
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

			keeps := cell.want == verdictHold && (way == "off" || way == "uninstall")
			if keeps != (held != "") || (keeps && !strings.Contains(held, key(subject))) {
				t.Errorf("%s: held %q, want held: %v", name, held, keeps)
			}
			if keeps {
				if len(k.objs) != all || k.namespace == nil || k.namespace.DeletionTimestamp != nil {
					t.Errorf("%s: something was deleted: %v", name, k.order)
				}
				continue
			}
			var left []string
			for name, u := range k.objs {
				if way == "off" || clusterScoped[u.GetKind()] { // the others go with the namespace
					left = append(left, name)
				}
			}
			var want []string
			if cell.want != verdictRemove && (way == "off" || clusterScoped[subject.GetKind()]) {
				want = []string{key(subject)}
			}
			if !slices.Equal(left, want) {
				t.Errorf("%s: left %v, want %v", name, left, want)
			}
			if len(want) > 0 && !strings.Contains(logged.String(), key(subject)) {
				t.Errorf("%s: what stays is not named:\n%s", name, logged.String())
			}
		}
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
		live.SetLabels(nil)
		switch u.GetKind() {
		case "MutatingWebhookConfiguration":
			hooks, _, _ := unstructured.NestedSlice(live.Object, "webhooks")
			hooks[0].(map[string]any)["clientConfig"] = service("elsewhere")
			_ = unstructured.SetNestedSlice(live.Object, hooks, "webhooks")
		case "ClusterRoleBinding":
			_ = unstructured.SetNestedSlice(live.Object, []any{map[string]any{"kind": "ServiceAccount", "name": "s", "namespace": "elsewhere"}}, "subjects")
		}
		k.objs[u.GetKind()+"/"+u.GetName()] = live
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
		path := map[string][]string{"ClusterRoleBinding": {"roleRef", "name"}, "ValidatingAdmissionPolicyBinding": {"spec", "policyName"}}[u.GetKind()]
		if path == nil {
			continue
		}
		if of, _, _ := unstructured.NestedString(u.Object, path...); of != u.GetName() {
			t.Errorf("%s %s binds %q: judge would hold it", u.GetKind(), u.GetName(), of)
		}
	}
}
