package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestPolicyGPUNodeLayoutWrites(t *testing.T) {
	ctx := testCtx(t)
	role := "envtest-gpunodelayout-writes"
	// Deliberately grant broad RBAC to prove admission is the independent
	// boundary, even if a portal or user receives a widened role.
	cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: role}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpunodelayouts", "gpunodelayouts/status"}, Verbs: []string{"*"}}}}
	if err := adminClient.Create(ctx, cr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), cr) })
	user := "layout-editor"
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}, Subjects: []rbacv1.Subject{userSubject(user), portalSubject, {Kind: rbacv1.ServiceAccountKind, Name: "opengpuaas-controller", Namespace: "opengpuaas"}}}
	if err := adminClient.Create(ctx, binding); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), binding) })
	for _, who := range []string{user, portalSA, controllerSA} {
		waitForAccess(t, who, "", "create", v1alpha1.GroupVersion.Group, "gpunodelayouts")
	}
	layout := func(name string) *v1alpha1.GPUNodeLayout {
		return &v1alpha1.GPUNodeLayout{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	dry := client.DryRunAll
	existing := layout("layout-test-" + randomSuffix(t))
	if err := adminClient.Create(ctx, existing); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), existing) })
	const mainDenied = "only cluster administrators may write GPUNodeLayout requests"
	const statusDenied = "only the controller may write GPUNodeLayout status"
	for _, who := range []string{user, portalSA, controllerSA} {
		c := clientAs(t, rest.ImpersonationConfig{UserName: who, Groups: []string{"system:authenticated"}})
		wantDeniedWith(t, who+" creates layout", c.Create(ctx, layout("new-layout"), dry), mainDenied)
		request := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"cards":[{"index":0,"uuid":"GPU-test","mode":"Whole"}]}}`))
		wantDeniedWith(t, who+" edits layout", c.Patch(ctx, existing.DeepCopy(), request, dry), mainDenied)
		wantDeniedWith(t, who+" deletes layout", c.Delete(ctx, existing.DeepCopy(), dry), mainDenied)
		status := client.RawPatch(types.MergePatchType, []byte(`{"status":{"phase":"Refused","reason":"No fresh evidence"}}`))
		if who == controllerSA {
			wantAllowed(t, "controller writes status", c.Status().Patch(ctx, existing.DeepCopy(), status, dry))
		} else {
			wantDeniedWith(t, who+" forges status", c.Status().Patch(ctx, existing.DeepCopy(), status, dry), statusDenied)
		}
	}
	request := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"cards":[{"index":0,"uuid":"GPU-test","mode":"Whole"}]}}`))
	wantAllowed(t, "admin edits the request", adminClient.Patch(ctx, existing.DeepCopy(), request, dry))
	status := client.RawPatch(types.MergePatchType, []byte(`{"status":{"phase":"Ready"}}`))
	wantDeniedWith(t, "admin cannot set observed status", adminClient.Status().Patch(ctx, existing.DeepCopy(), status, dry), statusDenied)
	wantAllowed(t, "admin removes the request", adminClient.Delete(ctx, existing.DeepCopy(), dry))
}

// The planner may refuse a syntactically valid request based on fresh
// evidence. Basic malformed layouts never enter the request store.
func TestGPUNodeLayoutRequestValidation(t *testing.T) {
	ctx := testCtx(t)
	for _, tc := range []struct {
		name  string
		cards []v1alpha1.GPUNodeLayoutCard
		want  string
	}{
		{"observe", nil, ""},
		{"whole", []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-test", Mode: "Whole"}}, ""},
		{"mig", []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-test", Mode: "Mig", Profiles: map[string]int32{"1g.10gb": 2}}}, ""},
		{"empty-mig", []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-test", Mode: "Mig"}}, "MIG requests need profiles"},
		{"whole-with-profile", []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-test", Mode: "Whole", Profiles: map[string]int32{"1g.10gb": 1}}}, "whole cards have no profiles"},
		{"zero-count", []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-test", Mode: "Mig", Profiles: map[string]int32{"1g.10gb": 0}}}, "profile names and counts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &v1alpha1.GPUNodeLayout{ObjectMeta: metav1.ObjectMeta{Name: "layout-" + tc.name}, Spec: v1alpha1.GPUNodeLayoutSpec{Cards: tc.cards}}
			err := adminClient.Create(ctx, obj, client.DryRunAll)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

// Foreground and orphan propagation are API-server-owned finalizers, not
// permission for other writers to modify a layout request.
func TestPolicyGPUNodeLayoutGarbageCollector(t *testing.T) {
	ctx := testCtx(t)
	role := "envtest-gpunodelayout-collector"
	const collector = "system:serviceaccount:kube-system:generic-garbage-collector"
	const user = "layout-collector-editor"
	const denied = "only cluster administrators may write GPUNodeLayout requests"
	cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: role}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpunodelayouts", "gpunodelayouts/status"}, Verbs: []string{"*"}}}}
	if err := adminClient.Create(ctx, cr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), cr) })
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}, Subjects: []rbacv1.Subject{userSubject(collector), userSubject(user)}}
	if err := adminClient.Create(ctx, binding); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(testCtx(t), binding) })
	for _, who := range []string{collector, user} {
		waitForAccess(t, who, "", "patch", v1alpha1.GroupVersion.Group, "gpunodelayouts")
	}
	gc := clientAs(t, rest.ImpersonationConfig{UserName: collector, Groups: []string{"system:authenticated"}})
	editor := clientAs(t, rest.ImpersonationConfig{UserName: user, Groups: []string{"system:authenticated"}})
	patch := func(body string) client.Patch { return client.RawPatch(types.MergePatchType, []byte(body)) }
	for _, tc := range []struct {
		propagation metav1.DeletionPropagation
		finalizer   string
	}{
		{metav1.DeletePropagationForeground, metav1.FinalizerDeleteDependents},
		{metav1.DeletePropagationOrphan, metav1.FinalizerOrphanDependents},
	} {
		t.Run(string(tc.propagation), func(t *testing.T) {
			ctx := testCtx(t)
			layout := &v1alpha1.GPUNodeLayout{ObjectMeta: metav1.ObjectMeta{Name: "collector-" + randomSuffix(t)}, Spec: v1alpha1.GPUNodeLayoutSpec{Cards: []v1alpha1.GPUNodeLayoutCard{{Index: 0, UUID: "GPU-test", Mode: "Whole"}}}}
			if err := adminClient.Create(ctx, layout); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = adminClient.Patch(testCtx(t), layout.DeepCopy(), patch(`{"metadata":{"finalizers":null}}`))
				_ = adminClient.Delete(testCtx(t), layout)
			})
			remove := patch(`{"metadata":{"finalizers":null}}`)
			wantDeniedWith(t, "collector cannot update a live layout", gc.Patch(ctx, layout.DeepCopy(), remove, client.DryRunAll), denied)
			if err := adminClient.Delete(ctx, layout, client.PropagationPolicy(tc.propagation)); err != nil {
				t.Fatal(err)
			}
			stored := &v1alpha1.GPUNodeLayout{}
			if err := adminClient.Get(ctx, client.ObjectKeyFromObject(layout), stored); err != nil {
				t.Fatal(err)
			}
			if stored.DeletionTimestamp == nil || len(stored.Finalizers) != 1 || stored.Finalizers[0] != tc.finalizer {
				t.Fatalf("expected deleting layout with %s", tc.finalizer)
			}
			wantDeniedWith(t, "user cannot remove collector finalizer", editor.Patch(ctx, stored.DeepCopy(), remove, client.DryRunAll), denied)
			for _, body := range []string{
				`{"metadata":{"finalizers":null,"labels":{"extra":"yes"}}}`,
				`{"metadata":{"finalizers":null,"annotations":{"extra":"yes"}}}`,
				`{"metadata":{"finalizers":null},"spec":{"cards":[]}}`,
			} {
				wantDeniedWith(t, "collector cannot change other data", gc.Patch(ctx, stored.DeepCopy(), patch(body), client.DryRunAll), denied)
			}
			// The API server rejects new finalizers before admission on a deleting object.
			if err := gc.Patch(ctx, stored.DeepCopy(), patch(`{"metadata":{"finalizers":["example.com/hold"]}}`), client.DryRunAll); !apierrors.IsInvalid(err) {
				t.Fatalf("expected invalid finalizer replacement, got %v", err)
			}
			wantAllowed(t, "collector removes its deletion finalizer", gc.Patch(ctx, stored.DeepCopy(), remove))
			eventually(t, waitTimeout, "layout deleted after collector removal", func(ctx context.Context) (bool, string) {
				err := adminClient.Get(ctx, client.ObjectKeyFromObject(stored), &v1alpha1.GPUNodeLayout{})
				return apierrors.IsNotFound(err), fmt.Sprint(err)
			})
		})
	}
}
