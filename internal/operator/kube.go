package operator

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// FieldManager is the server-side apply field manager of the operator. It
// owns only the fields the operator renders; fields other managers set (any
// other key of the parameter ConfigMap) stay theirs.
const FieldManager = "opengpuaas-operator"

// Kube is what the operator needs from the API server. Reads go to the API
// server directly, not through a cache: a cache would need list and watch
// on every kind the operator manages, Secrets included.
type Kube interface {
	Get(ctx context.Context, key client.ObjectKey, obj client.Object) error
	List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
	// Apply applies the object with server-side apply as FieldManager,
	// taking over the fields it sets from any other manager.
	Apply(ctx context.Context, obj *unstructured.Unstructured) error
	// Create creates the object (a namespace that must not exist yet, a
	// SelfSubjectAccessReview).
	Create(ctx context.Context, obj client.Object) error
	// TryCreate asks the API server whether it would create the object (a dry
	// run): admission answers, nothing is stored.
	TryCreate(ctx context.Context, obj client.Object) error
	// Delete deletes the object; an object or kind that does not exist is
	// not an error.
	Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error
	// Patch patches the object as FieldManager: for a field another manager
	// owns, which apply cannot remove (the platform monitoring label).
	Patch(ctx context.Context, obj client.Object, patch client.Patch) error
}

// NewKube returns a Kube that writes with c and reads with reader (the
// manager's API reader).
func NewKube(c client.Client, reader client.Reader) Kube {
	return &kube{c: c, r: reader}
}

type kube struct {
	c client.Client
	r client.Reader
}

func (k *kube) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	return k.r.Get(ctx, key, obj)
}

func (k *kube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return k.r.List(ctx, list, opts...)
}

func (k *kube) Apply(ctx context.Context, obj *unstructured.Unstructured) error {
	// Apply writes the server's answer into the object it is given; a copy
	// keeps the rendered object fit to be applied again.
	return k.c.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj.DeepCopy()), client.FieldOwner(FieldManager), client.ForceOwnership)
}

func (k *kube) Create(ctx context.Context, obj client.Object) error {
	return k.c.Create(ctx, obj, client.FieldOwner(FieldManager))
}

func (k *kube) TryCreate(ctx context.Context, obj client.Object) error {
	return k.c.Create(ctx, obj, client.FieldOwner(FieldManager), client.DryRunAll)
}

func (k *kube) Patch(ctx context.Context, obj client.Object, patch client.Patch) error {
	return k.c.Patch(ctx, obj, patch, client.FieldOwner(FieldManager))
}

func (k *kube) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	err := k.c.Delete(ctx, obj, append([]client.DeleteOption{client.PropagationPolicy("Background")}, opts...)...)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	return err
}
