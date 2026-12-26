package operatorenvtest

import (
	"context"
	"errors"
	"fmt"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	fencedName   = "fenced-pool"
	fencedOther  = "fenced-other"
	fencedOnce   = "fenced-once"
	fencedFreely = "not-fenced"
	fenceDenial  = "This DeviceClass belongs to a pool that OpenGPUaaS manages. Do not write it."
	fenceOfPool  = "The OpenGPUaaS operator makes only the DeviceClass of a pool it manages"
)

func fencedPool(name string) pools.ManagedPool {
	return pools.ManagedPool{Name: name, UID: types.UID("uid-of-" + name), Driver: "gpu.nvidia.com", Attribute: "productName", Model: realModel}
}

func fencedClass(t *testing.T, name string, change ...func(*resourcev1.DeviceClass)) *resourcev1.DeviceClass {
	t.Helper()
	c, err := fencedPool(name).DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range change {
		f(c)
	}
	return c
}

// fenceDeviceClasses puts the fence in place, as nothing does yet but this
// test, with a rule more that always fails when broken, and waits until it is
// enforced; at the end it waits until it no longer is. The operator has no
// right on DeviceClasses yet: it gets one here, for the test only, so that
// nothing but the policy stands between it and the write.
func fenceDeviceClasses(t *testing.T, broken bool) {
	t.Helper()
	objs, err := operator.DeviceClassProtection(operator.OperatorIdentity(rec.OperatorNamespace, rec.OperatorUID), operator.DeviceClassFence{
		Names: []string{fencedName, fencedOther, fencedOnce}, Pools: []pools.ManagedPool{fencedPool(fencedName), fencedPool(fencedOther)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if broken {
		rules, _, _ := unstructured.NestedSlice(objs[0].Object, "spec", "validations")
		rules = append(rules, map[string]any{"expression": "object.metadata.annotations['nothing-of-the-kind'] == ''", "message": "always fails"})
		if err := unstructured.SetNestedSlice(objs[0].Object, rules, "spec", "validations"); err != nil {
			t.Fatal(err)
		}
	}
	const right = "envtest-operator-deviceclasses"
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: right}, Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{resourcev1.GroupName}, Resources: []string{"deviceclasses"}, Verbs: []string{"*"}}}}
	bound := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: right}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: right},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorUser}}}
	enforced := func() error {
		return refusedWith(admin.Create(ctx, fencedClass(t, fencedOnce), client.DryRunAll), fenceDenial)
	}
	t.Cleanup(func() {
		for _, o := range []client.Object{bound, role, objs[1], objs[0]} {
			_ = admin.Delete(context.Background(), o)
		}
		eventually(t, "the fence is gone", func() error {
			if enforced() == nil {
				return errors.New("still enforced")
			}
			return nil
		})
		for _, name := range []string{fencedName, fencedOther, fencedOnce, fencedFreely} {
			_ = admin.Delete(context.Background(), &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name}})
		}
	})
	for _, o := range []client.Object{role, bound, objs[0], objs[1]} {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatalf("create %T %s: %v", o, o.GetName(), err)
		}
	}
	eventually(t, "the fence is enforced", enforced)
	eventually(t, "the operator may write DeviceClasses", func() error {
		return refusedWith(opClient.Create(ctx, fencedClass(t, fencedOnce), client.DryRunAll), fenceOfPool)
	})
}

// TestDeviceClassFenceEnforced: the fence as the API server applies it, for
// the operator, for a Git tool that runs as cluster administrator and for an
// administrator (rows 12a and 12b).
func TestDeviceClassFenceEnforced(t *testing.T) {
	fenceDeviceClasses(t, false)
	git := asMaster(t, "system:serviceaccount:gitops:sync-cluster")
	apply := func(c client.Client, o *resourcev1.DeviceClass, opts ...client.PatchOption) error {
		o.TypeMeta = metav1.TypeMeta{APIVersion: "resource.k8s.io/v1", Kind: "DeviceClass"}
		return c.Patch(ctx, o, client.Apply, append(opts, client.FieldOwner("git"), client.ForceOwnership)...) //nolint:staticcheck // the typed Apply needs generated types
	}
	refused := func(what string, err error, text string) {
		t.Helper()
		if err := refusedWith(err, text); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	allowed := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}

	refused("Git makes the class", apply(git, fencedClass(t, fencedName)), fenceDenial)
	refused("a class of another UID", opClient.Create(ctx, fencedClass(t, fencedName, func(c *resourcev1.DeviceClass) {
		c.Annotations[pools.AnnotationPoolClassUID] = "uid-of-" + fencedOther
	})), fenceOfPool)
	refused("a class with an extended resource", opClient.Create(ctx, fencedClass(t, fencedName, func(c *resourcev1.DeviceClass) {
		c.Spec.ExtendedResourceName = new("example.com/gpu")
	})), fenceOfPool)
	refused("the operator's name with another UID", sameName.Create(ctx, fencedClass(t, fencedName)), fenceDenial)
	refused("a class of a name that is not managed", opClient.Create(ctx, fencedClass(t, fencedFreely)), fenceOfPool)
	refused("another pool's class", opClient.Delete(ctx, poolClass(poolA), client.DryRunAll), fenceOfPool)

	allowed("the operator makes the class", opClient.Create(ctx, fencedClass(t, fencedName)))
	key := client.ObjectKey{Name: fencedName}
	var live resourcev1.DeviceClass
	if err := admin.Get(ctx, key, &live); err != nil {
		t.Fatal(err)
	}
	// What the API server fills in is no difference: else each pool would be
	// repaired for ever.
	if diff := pools.DeviceClassDifference(&live, fencedClass(t, fencedName)); diff != "" {
		t.Errorf("the class just made differs in %s", diff)
	}
	allowed("the storage is migrated", git.Update(ctx, live.DeepCopy()))
	refused("Git writes its file over the class", apply(git, fencedClass(t, fencedName, func(c *resourcev1.DeviceClass) { c.Labels["team"] = "x" })), fenceDenial)
	for _, c := range []client.Client{git, opClient} {
		refused("the selector is changed", c.Patch(ctx, live.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"selectors":null}}`))), fenceDenial)
		refused("a finalizer is added", c.Patch(ctx, live.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":["example.com/hold"]}}`))), fenceDenial)
	}
	for how, opts := range map[string][]client.DeleteOption{
		"background": nil, "foreground": {client.PropagationPolicy(metav1.DeletePropagationForeground)}, "at once": {client.GracePeriodSeconds(0)},
	} {
		refused("Git deletes the class, "+how, git.Delete(ctx, live.DeepCopy(), opts...), fenceDenial)
	}
	var after resourcev1.DeviceClass
	if err := admin.Get(ctx, key, &after); err != nil || after.UID != live.UID || after.ResourceVersion != live.ResourceVersion {
		t.Errorf("the class was written: %v, version %s, was %s", err, after.ResourceVersion, live.ResourceVersion)
	}
	allowed("the operator deletes the class", opClient.Delete(ctx, live.DeepCopy(), client.Preconditions{UID: &live.UID, ResourceVersion: &live.ResourceVersion}))
	if err := admin.Get(ctx, key, &after); !apierrors.IsNotFound(err) {
		t.Errorf("after the delete: %v", err)
	}
}

// TestDeviceClassFenceLeavesOthersAlone: with a rule that always fails, every
// write of a class of another name passes, as the name decides first; also of
// one whose name the API server makes.
func TestDeviceClassFenceLeavesOthersAlone(t *testing.T) {
	fenceDeviceClasses(t, true)
	driver := asMaster(t, "system:serviceaccount:gpu-operator:gpu-operator")
	free := func() *resourcev1.DeviceClass {
		c := poolClass(fencedFreely)
		c.Annotations = map[string]string{"note": "x"}
		return c
	}
	c := free()
	if err := driver.Create(ctx, c); err != nil {
		t.Fatal(err)
	}
	c.Labels = map[string]string{"release": "2"}
	if err := driver.Update(ctx, c); err != nil {
		t.Errorf("update: %v", err)
	}
	if err := driver.Delete(ctx, c); err != nil {
		t.Errorf("delete: %v", err)
	}
	for i := range 3 {
		named := free()
		named.Name, named.GenerateName = "", fmt.Sprintf("%s-%d-", fencedName, i)
		if err := driver.Create(ctx, named); err != nil {
			t.Errorf("a class whose name the API server makes: %v", err)
			continue
		}
		if err := driver.Delete(ctx, named); err != nil {
			t.Errorf("delete %s: %v", named.Name, err)
		}
	}
	if err := refusedWith(driver.Create(ctx, poolClass(fencedOnce)), fenceDenial); err != nil {
		t.Errorf("a managed name: %v", err)
	}
}
