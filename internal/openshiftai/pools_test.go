//go:build envtest

package openshiftai_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestPoolsOpenToOpenShiftAI: gpureservation-pool-policy, as it is shipped,
// refuses a mark that is being set in a pool that is not open, and nothing
// else, on both API servers.
func TestPoolsOpenToOpenShiftAI(t *testing.T) {
	ctx := t.Context()
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := namespace(ctx, "pools", true); err != nil {
		t.Fatal(err)
	}
	const (
		open, closed, unset, missing = "gpu-open.example.com", "gpu-closed.example.com", "gpu-unset.example.com", "gpu-missing.example.com"
		user                         = "system:serviceaccount:site:git"
	)
	install := func(objs ...client.Object) {
		t.Helper()
		for _, o := range objs {
			if err := kube.Create(ctx, o); err != nil {
				t.Fatalf("%s: %v", o.GetName(), err)
			}
			t.Cleanup(func() { _ = kube.Delete(context.Background(), o) })
		}
	}

	// The pools as they are written: one that never heard of the field too.
	for pool, spec := range map[string]map[string]any{
		open:   {"openshiftAI": true},
		closed: {"openshiftAI": false},
		unset:  {},
	} {
		spec["deviceClassName"] = pool
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		u.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUPool"))
		u.SetName(pool)
		install(u)
	}
	docs, err := documents("../../base/policies/gpureservation-pool-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range docs {
		install(u)
	}
	// The right a project's editor has, from the shipped role.
	data, err := os.ReadFile("../../deploy/base/rbac/aggregate-to-edit.yaml")
	if err != nil {
		t.Fatal(err)
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.UnmarshalStrict(data, role); err != nil {
		t.Fatal(err)
	}
	install(role, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: "pools", Name: "git"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "git", Namespace: "site"}},
	})
	editor := as(t, user)

	size := resource.MustParse("20Gi")
	reservation := func(name, pool string, marked bool) *v1alpha1.GPUReservation {
		return &v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Namespace: "pools", Name: name},
			Spec: v1alpha1.GPUReservationSpec{
				Pool: pool, Memory: &size, Duration: &metav1.Duration{Duration: 2 * time.Hour}, OpenShiftAI: marked,
			},
		}
	}
	refused := func(what, pool string, err error) {
		t.Helper()
		want := "pool " + pool + " is not open to OpenShift AI: ask your administrator, or leave spec.openshiftAI out"
		if !apierrors.IsForbidden(err) || !strings.HasSuffix(err.Error(), "denied request: "+want) {
			t.Errorf("%s: %v, want refused with %q", what, err, want)
		}
	}
	// The API server learns of a policy, its pools and a right a moment later.
	for {
		err := editor.Create(wait, reservation("probe", closed, true), client.DryRunAll)
		if err != nil && strings.Contains(err.Error(), "is not open to OpenShift AI") {
			break
		}
		if wait.Err() != nil {
			t.Fatalf("the policy never refused: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Set on create.
	refused("a mark, the field false", closed, editor.Create(ctx, reservation("a", closed, true), client.DryRunAll))
	refused("a mark, the field absent", unset, editor.Create(ctx, reservation("a", unset, true), client.DryRunAll))
	for what, r := range map[string]*v1alpha1.GPUReservation{
		"a mark in an open pool":                        reservation("a", open, true),
		"no mark in a pool that is not open":            reservation("a", closed, false),
		"no mark in a pool without the field":           reservation("a", unset, false),
		"a mark in a pool without an object, by itself": reservation("a", missing, true),
	} {
		if err := editor.Create(ctx, r, client.DryRunAll); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}

	// Set by an update: from absent and from false; true to true passes.
	merge := func(name, body string) error {
		return editor.Patch(ctx, reservation(name, "", false), client.RawPatch("application/merge-patch+json", []byte(body)))
	}
	if err := editor.Create(ctx, reservation("late", closed, false)); err != nil {
		t.Fatal(err)
	}
	refused("marked later, from absent", closed, merge("late", `{"spec":{"openshiftAI":true}}`))
	if err := merge("late", `{"spec":{"openshiftAI":false}}`); err != nil {
		t.Errorf("no mark, written out: %v", err)
	}
	refused("marked later, from false", closed, merge("late", `{"spec":{"openshiftAI":true}}`))

	// A pool taken out: everything but a new mark passes.
	if err := editor.Create(ctx, reservation("kept", open, true)); err != nil {
		t.Fatal(err)
	}
	take := func(isOpen string) {
		t.Helper()
		if err := kube.Patch(ctx, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: open}},
			client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"openshiftAI":`+isOpen+`}}`))); err != nil {
			t.Fatal(err)
		}
	}
	take("null")
	for {
		err := editor.Create(wait, reservation("probe", open, true), client.DryRunAll)
		if apierrors.IsForbidden(err) {
			break
		}
		if wait.Err() != nil {
			t.Fatalf("the pool taken out: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, c := range []struct{ what, body string }{
		{"the mark written again", `{"spec":{"openshiftAI":true}}`},
		{"a renewal", `{"spec":{"duration":"4h"}}`},
		{"a shortening", `{"spec":{"duration":"1h"}}`},
		{"a label", `{"metadata":{"labels":{"example.com/x":"y"}}}`},
		{"the unmark", `{"spec":{"openshiftAI":null}}`},
	} {
		if err := merge("kept", c.body); err != nil {
			t.Errorf("in a pool taken out, %s: %v", c.what, err)
		}
	}
	refused("marked again after the unmark", open, merge("kept", `{"spec":{"openshiftAI":true}}`))

	// The controller's own writes of a marked reservation there: its status,
	// its finalizer on and off, and the delete.
	take("true")
	for {
		err := merge("kept", `{"spec":{"openshiftAI":true}}`)
		if err == nil {
			break
		}
		if wait.Err() != nil {
			t.Fatalf("the pool opened again: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	take("false")
	for {
		if err := editor.Create(wait, reservation("probe", open, true), client.DryRunAll); apierrors.IsForbidden(err) {
			break
		} else if wait.Err() != nil {
			t.Fatalf("the pool taken out again: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	live := &v1alpha1.GPUReservation{}
	key := client.ObjectKey{Namespace: "pools", Name: "kept"}
	step := func(what string, change func()) {
		t.Helper()
		if err := kube.Get(ctx, key, live); err != nil {
			t.Fatal(err)
		}
		change()
		if err := kube.Update(ctx, live); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	const finalizer = "example.com/release"
	step("the finalizer added", func() { controllerutil.AddFinalizer(live, finalizer) })
	live.Status.Phase = v1alpha1.PhaseReserved
	if err := kube.Status().Update(ctx, live); err != nil {
		t.Errorf("the status: %v", err)
	}
	if err := editor.Delete(ctx, live); err != nil {
		t.Errorf("the delete: %v", err)
	}
	step("the finalizer removed", func() { controllerutil.RemoveFinalizer(live, finalizer) })
	if err := kube.Get(ctx, key, live); !apierrors.IsNotFound(err) {
		t.Errorf("the reservation is still there: %v", err)
	}

	// Nobody but the controller says that OpenShift AI offers a reservation:
	// the helper believes the status.
	offered := func(r *v1alpha1.GPUReservation) {
		r.Status.ClaimName, r.Status.Phase, r.Status.OpenShiftAIProfile = "gpur-forged", v1alpha1.PhaseReserved, "gpur-forged"
		meta.SetStatusCondition(&r.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionOpenShiftAIReady, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonProfileReady,
		})
	}
	forged := reservation("forged", closed, false)
	offered(forged)
	if err := editor.Create(ctx, forged); err != nil {
		t.Fatal(err)
	}
	none := func(what string) {
		t.Helper()
		if err := kube.Get(ctx, client.ObjectKeyFromObject(forged), forged); err != nil {
			t.Fatal(err)
		}
		if s := forged.Status; s.OpenShiftAIProfile != "" || s.ClaimName != "" || len(s.Conditions) != 0 {
			t.Errorf("%s: a user wrote the status %+v", what, s)
		}
	}
	none("create")
	offered(forged)
	forged.Labels = map[string]string{"example.com/x": "y"}
	if err := editor.Update(ctx, forged); err != nil {
		t.Fatal(err)
	}
	none("update")
	offered(forged)
	if err := editor.Status().Update(ctx, forged); !apierrors.IsForbidden(err) {
		t.Errorf("a user's write of the status: %v, want forbidden", err)
	}
	none("status")
}
