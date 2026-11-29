package operator

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// fakeKube records deletes and serves the few reads uninstall makes.
type fakeKube struct {
	assignments     int
	namespaceExists bool
	// keepNamespace makes the namespace outlive its delete (terminating).
	keepNamespace bool
	adminsRoleRef string
	deleted       []string
}

func (f *fakeKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	switch o := obj.(type) {
	case *corev1.Namespace:
		if f.namespaceExists {
			o.Name = key.Name
			return nil
		}
	case *rbacv1.ClusterRoleBinding:
		if f.adminsRoleRef != "" {
			o.Name = key.Name
			o.RoleRef = rbacv1.RoleRef{Kind: "ClusterRole", Name: f.adminsRoleRef}
			return nil
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}

func (f *fakeKube) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if l, ok := list.(*metav1.PartialObjectMetadataList); ok {
		l.Items = make([]metav1.PartialObjectMetadata, f.assignments)
	}
	return nil
}

func (f *fakeKube) Apply(context.Context, *unstructured.Unstructured) error { return nil }

func (f *fakeKube) Delete(_ context.Context, obj client.Object) error {
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	switch obj.(type) {
	case *corev1.Namespace:
		kind = "Namespace"
		if !f.keepNamespace {
			f.namespaceExists = false
		}
	case *rbacv1.ClusterRoleBinding:
		kind = "ClusterRoleBinding"
		f.adminsRoleRef = ""
	}
	f.deleted = append(f.deleted, kind+"/"+obj.GetName())
	return nil
}

// crClient stands in for the manager's client: uninstall only updates the
// DRAGPUPortal to remove its finalizer.
type crClient struct {
	client.Client
	updates int
}

func (c *crClient) Update(context.Context, client.Object, ...client.UpdateOption) error {
	c.updates++
	return nil
}

func deletingCR() *v1alpha1.DRAGPUPortal {
	now := metav1.Now()
	return &v1alpha1.DRAGPUPortal{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.DRAGPUPortalName, DeletionTimestamp: &now, Finalizers: []string{Finalizer}},
		Spec:       v1alpha1.DRAGPUPortalSpec{Pools: []string{"gpu-a.example.com"}},
		Status:     v1alpha1.DRAGPUPortalStatus{Namespace: "gpu-apps"},
	}
}

func TestUninstallRefusedWhileAssignmentsExist(t *testing.T) {
	kube := &fakeKube{assignments: 3, namespaceExists: true}
	c := &crClient{}
	r := &Reconciler{Client: c, Kube: kube}
	cr := deletingCR()
	res, err := r.uninstall(context.Background(), cr)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("uninstall = %v, %v; want a requeue", res, err)
	}
	if len(kube.deleted) > 0 || c.updates > 0 {
		t.Fatalf("deleted %v and updated %d times while assignments exist", kube.deleted, c.updates)
	}
	cond := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting)
	if cond == nil || cond.Reason != ReasonAssignmentsExist || !strings.Contains(cond.Message, "3 GPUAssignment") || cr.Status.RemainingAssignments != 3 {
		t.Fatalf("condition %+v, remaining %d", cond, cr.Status.RemainingAssignments)
	}
}

func TestUninstallOrder(t *testing.T) {
	kube := &fakeKube{namespaceExists: true, keepNamespace: true, adminsRoleRef: AdminRole}
	c := &crClient{}
	r := &Reconciler{Client: c, Kube: kube}
	cr := deletingCR()
	ctx := context.Background()

	// First pass: bindings, then the namespace, which is still terminating.
	res, err := r.uninstall(ctx, cr)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("first pass = %v, %v; want a requeue while the namespace terminates", res, err)
	}
	if cond := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting); cond == nil || cond.Reason != ReasonNamespaceTerminating {
		t.Fatalf("condition %+v", cond)
	}
	for _, d := range kube.deleted {
		if strings.HasPrefix(d, "ValidatingAdmissionPolicy/") || strings.HasPrefix(d, "ClusterRole/") || strings.HasPrefix(d, "OAuthClient/") {
			t.Fatalf("%s deleted before the namespace is gone", d)
		}
	}

	// A GPUAssignment created meanwhile does not stop a removal under way.
	kube.assignments = 1
	kube.keepNamespace, kube.namespaceExists = false, false
	if _, err := r.uninstall(ctx, cr); err != errFinalizerRemoved {
		t.Fatalf("second pass = %v, want the finalizer removed", err)
	}
	if c.updates != 1 || slices.Contains(cr.Finalizers, Finalizer) {
		t.Fatalf("finalizer not removed: %d updates, %v", c.updates, cr.Finalizers)
	}

	step := func(entry string) int {
		kind, _, _ := strings.Cut(entry, "/")
		for i, kinds := range UninstallSteps {
			if slices.Contains(kinds, kind) {
				return i
			}
		}
		t.Fatalf("deleted a %s, which no step removes", kind)
		return -1
	}
	last := 0
	for _, d := range kube.deleted {
		s := step(d)
		if s < last {
			t.Errorf("%s deleted after a later step (order %v)", d, kube.deleted)
		}
		last = max(last, s)
	}
	r2, _ := Render(FromSpec(baseSpec(), Images{}))
	for _, kind := range []string{"ValidatingAdmissionPolicyBinding", "ClusterRoleBinding", "ValidatingAdmissionPolicy", "OAuthClient", "ClusterRole"} {
		for _, n := range r2.Names(kind) {
			if !slices.Contains(kube.deleted, kind+"/"+n) {
				t.Errorf("%s %s not deleted", kind, n)
			}
		}
	}
	for _, want := range []string{"ClusterRoleBinding/" + AdminsBinding, "Namespace/gpu-apps"} {
		if !slices.Contains(kube.deleted, want) {
			t.Errorf("%s not deleted (deleted %v)", want, kube.deleted)
		}
	}
	for _, d := range kube.deleted {
		if strings.HasPrefix(d, "CustomResourceDefinition/") {
			t.Errorf("%s deleted: OLM owns the CRDs", d)
		}
	}
}

func TestUninstallKeepsForeignAdminsBinding(t *testing.T) {
	kube := &fakeKube{adminsRoleRef: "cluster-admin"}
	r := &Reconciler{Client: &crClient{}, Kube: kube}
	if _, err := r.uninstall(context.Background(), deletingCR()); err != errFinalizerRemoved {
		t.Fatal(err)
	}
	if slices.Contains(kube.deleted, "ClusterRoleBinding/"+AdminsBinding) {
		t.Error("deleted a dra-gpu-portal-admins binding that does not bind gaas-admin")
	}
}
