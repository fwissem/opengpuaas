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
	// and its binding nothing else in the spec stays, whoever wrote it, but
	// for the policy WriteProtectionPolicy.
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
	obj = obj.DeepCopy()
	switch obj.GetKind() {
	case vapGVK.Kind:
		if obj.GetName() == WriteProtectionPolicy {
			break // the operator stops until an administrator puts it right (CheckWriteProtection)
		}
		fallthrough
	case vapGVK.Kind + "Binding":
		if err := k.replaceSpec(ctx, obj); err != nil {
			return err
		}
	}
	return k.c.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(FieldManager), client.ForceOwnership)
}

// replaceSpec gives a live policy or binding the rendered spec and nothing
// else, on the version that obj names, if any; obj then has the new version.
// Two lists keep what somebody else wrote through an apply. validationActions
// of a binding is a set: a Warn or an Audit would stay beside the Deny, and
// Kubernetes refuses Warn with Deny, so that the apply would fail for as long
// as it is there. matchConditions of a policy is a list by name: one that is
// never true would switch the policy off. The API server writes nothing when
// the spec is right already. It is not read first: the operator may not read
// all that it applies.
func (k *kube) replaceSpec(ctx context.Context, obj *unstructured.Unstructured) error {
	var ops []map[string]any
	version := obj.GetResourceVersion()
	if version != "" {
		// Another version than the live one is a conflict, as in an update.
		ops = append(ops, map[string]any{"op": "replace", "path": "/metadata/resourceVersion", "value": version})
	}
	ops = append(ops, map[string]any{"op": "replace", "path": "/spec", "value": obj.Object["spec"]})
	patch, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	live := obj.DeepCopy()
	switch err := k.Patch(ctx, live, client.RawPatch(types.JSONPatchType, patch)); {
	case apierrors.IsNotFound(err):
		return nil // the apply makes it
	case err != nil:
		return fmt.Errorf("take out what somebody else wrote: %w", err)
	case version != "":
		obj.SetResourceVersion(live.GetResourceVersion())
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
