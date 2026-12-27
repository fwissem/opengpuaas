//go:build envtest

package openshiftai_test

import (
	"context"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
)

const controllerUser = "system:serviceaccount:opengpuaas:opengpuaas-controller"

func as(t *testing.T, user string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(restConfig)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:serviceaccounts", "system:authenticated"}}
	c, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestControllerProfiles: the controller's code writes its profiles with the
// right and the policy of the component, on a real API server, and nothing
// but them.
func TestControllerProfiles(t *testing.T) {
	ctx := t.Context()
	controller, someone := as(t, controllerUser), as(t, "system:serviceaccount:site:pipeline")
	size := resource.MustParse("20Gi")
	for ns, team := range map[string]bool{"profiles": true, "profiles-no-team": false} {
		if err := namespace(ctx, ns, team); err != nil {
			t.Fatal(err)
		}
	}
	// The scripts' removal (TestScriptsRemoveOnlyOurs) looks at every profile
	// of a reservation that is offered.
	t.Cleanup(func() {
		all := &unstructured.Unstructured{}
		all.SetGroupVersionKind(hwprofile.GroupVersionKind)
		if err := kube.DeleteAllOf(context.Background(), all, client.InNamespace("profiles")); err != nil {
			t.Error(err)
		}
	})
	reserved := func(name string) *v1alpha1.GPUReservation {
		r := &v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "profiles"},
			Spec: v1alpha1.GPUReservationSpec{
				Pool: "gpu-a.example.com", Memory: &size, Duration: &metav1.Duration{Duration: time.Hour}, OpenShiftAI: true,
			},
		}
		if err := kube.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
		r.Status.Phase, r.Status.ClaimName = v1alpha1.PhaseReserved, "gpur-"+name
		return r
	}
	keys := []string{"nvidia.com/gpu"}
	pass := func(r *v1alpha1.GPUReservation, on bool) error {
		_, err := hwprofile.Keep(ctx, controller, r, r.Status.OpenShiftAIProfile,
			hwprofile.Offer{On: on, PoolOpen: ptr.To(true), Kueue: ptr.To(false)}, keys)
		return err
	}
	r := reserved("one")
	if err := pass(r, true); err != nil {
		t.Fatal(err)
	}

	// Without the right the profile is not written, and it is told.
	if err := pass(r, true); !apierrors.IsForbidden(err) {
		t.Fatalf("without the right: %v, want forbidden", err)
	}
	if c := meta.FindStatusCondition(r.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady); c == nil || c.Reason != v1alpha1.ReasonProfileWriteFailed {
		t.Errorf("condition %+v", c)
	}

	docs, err := documents("controller-profiles.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range docs {
		if u.GetKind() == "ValidatingAdmissionPolicy" {
			vars, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
			if v := vars[2].(map[string]any); v["name"] != "allocationPodTolerationKeys" {
				t.Fatalf("the third variable is %v", v["name"])
			}
			vars[2].(map[string]any)["expression"] = `["nvidia.com/gpu"]`
			if err := unstructured.SetNestedSlice(u.Object, vars, "spec", "variables"); err != nil {
				t.Fatal(err)
			}
		}
		if err := kube.Create(ctx, u); err != nil {
			t.Fatalf("%s: %v", u.GetKind(), err)
		}
		t.Cleanup(func() { _ = kube.Delete(context.Background(), u) })
	}
	// The other ServiceAccount has the same right, and no policy judges it.
	if err := kube.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "profiles-someone"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "opengpuaas-controller-openshift-ai"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "pipeline", Namespace: "site"}},
	}); err != nil {
		t.Fatal(err)
	}
	bad := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
	bad.SetGroupVersionKind(hwprofile.GroupVersionKind)
	bad.SetNamespace("profiles")
	bad.SetName("anything")
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		err := controller.Create(wait, bad.DeepCopy(), client.DryRunAll)
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), "may write only the hardware profiles of reservations") {
			break
		}
		if wait.Err() != nil {
			t.Fatalf("the policy never judged: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := someone.Create(ctx, bad.DeepCopy(), client.DryRunAll); err != nil {
		t.Errorf("somebody else's profile: %v", err)
	}

	// The life of a profile, by the controller's own code.
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(hwprofile.GroupVersionKind)
	key := client.ObjectKey{Namespace: "profiles", Name: "gpur-one"}
	disabled := func(want string) {
		t.Helper()
		if err := kube.Get(ctx, key, live); err != nil {
			t.Fatal(err)
		}
		if got := live.GetAnnotations()[hwprofile.DisabledAnnotation]; got != want {
			t.Errorf("disabled %q, want %q", got, want)
		}
	}
	if err := pass(r, true); err != nil {
		t.Fatalf("create: %v", err)
	}
	disabled("false")
	before := live.GetResourceVersion()
	if err := pass(r, true); err != nil {
		t.Fatal(err)
	}
	disabled("false")
	if live.GetResourceVersion() != before {
		t.Error("a second pass wrote again: the profile read back is not the one written")
	}
	if err := pass(r, false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	disabled("true")
	for range 2 {
		if err := pass(r, true); err != nil {
			t.Fatalf("enable: %v", err)
		}
	}
	disabled("false")

	// The allocation pod gets another toleration: the controller restarts with
	// it before the policy knows it. The repair is refused until then, the
	// profile stays offered, and it can be disabled all the same: with the
	// option turned off in the same change, the policy never learns the key.
	keys = append(keys, "example.com/new")
	if err := pass(r, true); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "tolerations of the allocation pod") {
		t.Errorf("a toleration the policy does not know: %v, want refused", err)
	}
	if !meta.IsStatusConditionTrue(r.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady) {
		t.Errorf("a refused repair took the offer back: %+v", r.Status.Conditions)
	}
	disabled("false")
	if err := pass(r, false); err != nil {
		t.Errorf("disable with a toleration the policy does not know: %v", err)
	}
	disabled("true")
	keys = keys[:1]
	for range 2 {
		if err := pass(r, true); err != nil {
			t.Fatalf("enable: %v", err)
		}
	}
	disabled("false")

	// The policy closed, as a removal of the option does first: whoever asks
	// with the probe reads it, a cluster administrator too; the controller
	// offers nothing any more, and disables as before; everybody else's
	// profiles are none of its business.
	mayOffer := func(value string) {
		t.Helper()
		if err := kube.Patch(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "controller-restrictions-profiles"}},
			client.RawPatch("application/json-patch+json", []byte(`[{"op":"test","path":"/spec/variables/3/name","value":"mayOffer"},`+
				`{"op":"replace","path":"/spec/variables/3/expression","value":"`+value+`"}]`))); err != nil {
			t.Fatal(err)
		}
		for {
			err := kube.Create(wait, hwprofile.Probe(), client.DryRunAll)
			if value == "true" && err == nil || value == "false" && apierrors.IsForbidden(err) && strings.Contains(err.Error(), hwprofile.OffRefusal) {
				return
			}
			if wait.Err() != nil {
				t.Fatalf("mayOffer %s: the probe is answered %v", value, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	mayOffer("true")
	mayOffer("false")
	other := reserved("other")
	if err := pass(other, true); err != nil { // its name, no profile yet
		t.Fatal(err)
	}
	if err := pass(other, true); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), hwprofile.OffRefusal) {
		t.Errorf("a new offer with the policy closed: %v", err)
	}
	if err := pass(r, false); err != nil {
		t.Errorf("disable with the policy closed: %v", err)
	}
	disabled("true")
	_ = pass(r, true)
	if err := pass(r, true); !apierrors.IsForbidden(err) {
		t.Errorf("an offer again with the policy closed: %v", err)
	}
	disabled("true")
	for who, c := range map[string]client.Client{"a ServiceAccount": someone, "an administrator": kube} {
		if err := c.Create(ctx, bad.DeepCopy(), client.DryRunAll); err != nil {
			t.Errorf("the profile of %s with the policy closed: %v", who, err)
		}
	}
	mayOffer("true")
	if err := pass(r, true); err != nil {
		t.Errorf("an offer with the policy open again: %v", err)
	}
	disabled("false")

	// A namespace that lost its team: nothing new, and the profile there can
	// still be disabled.
	label := func(value string) {
		t.Helper()
		if err := kube.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "profiles"}},
			client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"`+teamLabel+`":`+value+`}}}`))); err != nil {
			t.Fatal(err)
		}
	}
	good := live.DeepCopy()
	fresh := func(change func(u *unstructured.Unstructured)) *unstructured.Unstructured {
		u := good.DeepCopy()
		u.SetName("gpur-new")
		u.SetResourceVersion("")
		u.SetUID("")
		change(u)
		return u
	}
	set := func(value any, path ...string) func(u *unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(u.Object, value, path...); err != nil {
				t.Fatal(err)
			}
		}
	}
	identifiers := func(change func(ids []any) []any) func(u *unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			ids, _, _ := unstructured.NestedSlice(u.Object, "spec", "identifiers")
			set(change(ids), "spec", "identifiers")(u)
		}
	}
	owner := func(change func(o *metav1.OwnerReference)) func(u *unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			o := u.GetOwnerReferences()
			change(&o[0])
			u.SetOwnerReferences(o)
		}
	}
	gpu := map[string]any{"displayName": "GPU", "identifier": "nvidia.com/gpu", "minCount": int64(1), "defaultCount": int64(1)}
	const (
		belong  = "must belong to one GPUReservation"
		content = "may hold only CPU, memory and the tolerations"
	)
	if err := controller.Create(ctx, fresh(func(*unstructured.Unstructured) {}), client.DryRunAll); err != nil {
		t.Errorf("a good profile: %v", err)
	}
	if err := controller.Create(ctx, fresh(func(u *unstructured.Unstructured) { unstructured.RemoveNestedField(u.Object, "spec", "scheduling") }), client.DryRunAll); err != nil {
		t.Errorf("a good profile without tolerations: %v", err)
	}
	for _, c := range []struct {
		what, message string
		change        func(u *unstructured.Unstructured)
	}{
		{"another name", "named gpur-...", func(u *unstructured.Unstructured) { u.SetName("default-profile") }},
		{"no name yet", "", func(u *unstructured.Unstructured) { u.SetName(""); u.SetGenerateName("x-") }},
		{"a namespace without a team", "only in a namespace with a team", func(u *unstructured.Unstructured) { u.SetNamespace("profiles-no-team") }},
		{"no owner", belong, func(u *unstructured.Unstructured) { u.SetOwnerReferences(nil) }},
		{"two owners", belong, func(u *unstructured.Unstructured) {
			u.SetOwnerReferences(append(u.GetOwnerReferences(), metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: "p", UID: "u"}))
		}},
		{"an owner of another kind", belong, owner(func(o *metav1.OwnerReference) { o.Kind = "Pod" })},
		{"an owner of another group", belong, owner(func(o *metav1.OwnerReference) { o.APIVersion = "example.com/v1" })},
		{"an owner that is not the controller", belong, owner(func(o *metav1.OwnerReference) { o.Controller = nil })},
		{"no label", belong, func(u *unstructured.Unstructured) { u.SetLabels(nil) }},
		{"a finalizer", belong, func(u *unstructured.Unstructured) { u.SetFinalizers([]string{"example.com/hold"}) }},
		{"a device count", content, identifiers(func(ids []any) []any { return append(ids, gpu) })},
		{"a device count for the memory", content, identifiers(func(ids []any) []any { return []any{ids[0], gpu} })},
		{"an accelerator called cpu", content, identifiers(func(ids []any) []any {
			ids[0].(map[string]any)["resourceType"] = "Accelerator"
			return ids
		})},
		{"no identifiers", content, func(u *unstructured.Unstructured) { unstructured.RemoveNestedField(u.Object, "spec", "identifiers") }},
		{"a claim template", content, set("t", "spec", "dra", "resourceClaimTemplateName")},
		{"a queue", content, set(map[string]any{"type": "Queue", "kueue": map[string]any{"localQueueName": "q"}}, "spec", "scheduling")},
		{"a node selector", content, set("a", "spec", "scheduling", "node", "nodeSelector", "zone")},
		{"another toleration", content, set([]any{map[string]any{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists"}}, "spec", "scheduling", "node", "tolerations")},
		{"every toleration", content, set([]any{map[string]any{"operator": "Exists"}}, "spec", "scheduling", "node", "tolerations")},
	} {
		if err := controller.Create(ctx, fresh(c.change), client.DryRunAll); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), c.message) {
			t.Errorf("create with %s: %v, want refused: %s", c.what, err, c.message)
		}
	}

	// Updates: its own profile only, and only as it may create it.
	change := func(what, message string, name string, f func(u *unstructured.Unstructured)) {
		t.Helper()
		u := live.DeepCopy()
		if err := kube.Get(ctx, client.ObjectKey{Namespace: "profiles", Name: name}, u); err != nil {
			t.Fatal(err)
		}
		f(u)
		err := controller.Update(ctx, u, client.DryRunAll)
		if message == "" && err != nil || message != "" && (!apierrors.IsForbidden(err) || !strings.Contains(err.Error(), message)) {
			t.Errorf("update %s: %v, want %q", what, err, message)
		}
	}
	const notOurs = "may change only a hardware profile it made for the same reservation"
	change("nothing", "", "gpur-one", func(*unstructured.Unstructured) {})
	change("a device count", content, "gpur-one", identifiers(func(ids []any) []any { return append(ids, gpu) }))
	change("the owner", notOurs, "gpur-one", owner(func(o *metav1.OwnerReference) { o.UID = "another" }))
	for name, theirs := range map[string]func(u *unstructured.Unstructured){
		"gpur-by-hand":      func(u *unstructured.Unstructured) { u.SetOwnerReferences(nil) },
		"gpur-unlabelled":   func(u *unstructured.Unstructured) { u.SetLabels(nil) },
		"gpur-of-a-machine": owner(func(o *metav1.OwnerReference) { o.UID = "another" }),
	} {
		u := fresh(theirs)
		u.SetName(name)
		if err := kube.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
		change("a profile taken over: "+name, notOurs, name, func(u *unstructured.Unstructured) {
			u.SetLabels(good.GetLabels())
			u.SetOwnerReferences(good.GetOwnerReferences())
		})
	}

	// One that an administrator touched can still be disabled, and nothing else
	// can be done to it: the option could never go otherwise.
	annotate := func(value string) func(u *unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			a := u.GetAnnotations()
			a[hwprofile.DisabledAnnotation] = value
			u.SetAnnotations(a)
		}
	}
	addOwner := func(u *unstructured.Unstructured) {
		u.SetOwnerReferences(append(u.GetOwnerReferences(), metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: "p", UID: "u"}))
	}
	for name, touch := range map[string]func(u *unstructured.Unstructured){
		"gpur-held":       func(u *unstructured.Unstructured) { u.SetFinalizers([]string{"example.com/hold"}) },
		"gpur-two-owners": addOwner,
		"gpur-label-gone": func(u *unstructured.Unstructured) { u.SetLabels(map[string]string{"site": "x"}) },
	} {
		u := fresh(touch)
		u.SetName(name)
		if err := kube.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { // the clean-up of the namespace runs after this one
			if err := kube.Patch(context.Background(), u, client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
				t.Error(err)
			}
		})
		change("disable "+name, "", name, annotate("true"))
		change("offer "+name, belong, name, annotate("false"))
		for what, more := range map[string]func(u *unstructured.Unstructured){
			"a finalizer": func(u *unstructured.Unstructured) {
				u.SetFinalizers(append(u.GetFinalizers(), "example.com/more"))
			},
			"an owner": func(u *unstructured.Unstructured) {
				addOwner(u)
				o := u.GetOwnerReferences()
				o[len(o)-1].UID = "v"
				u.SetOwnerReferences(o)
			},
			"a label": func(u *unstructured.Unstructured) { u.SetLabels(map[string]string{"site": "y"}) },
			"content": identifiers(func(ids []any) []any { return ids[:1] }),
		} {
			change("disable "+name+" and change "+what, belong, name, func(u *unstructured.Unstructured) {
				annotate("true")(u)
				more(u)
			})
		}
	}
	change("disable a profile made by hand", belong, "gpur-by-hand", annotate("true"))
	// Owned by something else, by its kind, by its group, or by a reservation
	// that is not its controller: none of the controller's business.
	for name, theirs := range map[string]func(u *unstructured.Unstructured){
		"gpur-of-a-pod":      owner(func(o *metav1.OwnerReference) { o.APIVersion, o.Kind = "v1", "Pod" }),
		"gpur-other-kind":    owner(func(o *metav1.OwnerReference) { o.Kind = "GPUPool" }),
		"gpur-other-group":   owner(func(o *metav1.OwnerReference) { o.APIVersion = "example.com/v1" }),
		"gpur-no-controller": owner(func(o *metav1.OwnerReference) { o.Controller = nil }),
	} {
		u := fresh(theirs)
		u.SetName(name)
		if err := kube.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
		change("disable "+name, belong, name, annotate("true"))
	}

	label("null")
	defer label(`"red"`)
	for {
		err := controller.Create(wait, fresh(func(*unstructured.Unstructured) {}), client.DryRunAll)
		if apierrors.IsForbidden(err) {
			break
		}
		if wait.Err() != nil {
			t.Fatalf("a create in a namespace that lost its team: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := pass(r, false); err != nil {
		t.Errorf("disable in a namespace that lost its team: %v", err)
	}
	disabled("true")

	// RBAC: no delete, no list.
	if err := controller.Delete(ctx, live.DeepCopy()); !apierrors.IsForbidden(err) {
		t.Errorf("delete: %v, want forbidden", err)
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(hwprofile.GroupVersionKind.GroupVersion().WithKind("HardwareProfileList"))
	if err := controller.List(ctx, list); !apierrors.IsForbidden(err) {
		t.Errorf("list: %v, want forbidden", err)
	}
}
