package operator

import (
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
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
	// taking over the fields it sets from any other manager. Of a policy
	// binding nothing else in the spec stays, whoever wrote it.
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
	if obj.GetKind() == vapGVK.Kind+"Binding" {
		if err := k.replaceSpec(ctx, obj); err != nil {
			return err
		}
	}
	// Apply writes the server's answer into the object it is given; a copy
	// keeps the rendered object fit to be applied again.
	return k.c.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj.DeepCopy()), client.FieldOwner(FieldManager), client.ForceOwnership)
}

// replaceSpec gives a live binding the rendered spec and nothing else.
// validationActions is a set to server-side apply: a Warn or an Audit that
// somebody else wrote would stay beside the Deny, and Kubernetes refuses Warn
// with Deny, so that the apply would fail for as long as it is there. The API
// server writes nothing when the spec is right already. It is not read first:
// the operator may not read every binding it applies.
func (k *kube) replaceSpec(ctx context.Context, binding *unstructured.Unstructured) error {
	patch, err := json.Marshal([]map[string]any{{"op": "replace", "path": "/spec", "value": binding.Object["spec"]}})
	if err != nil {
		return err
	}
	// A missing one is made by the apply.
	if err := k.Patch(ctx, binding.DeepCopy(), client.RawPatch(types.JSONPatchType, patch)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("take out what somebody else wrote: %w", err)
	}
	return nil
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
