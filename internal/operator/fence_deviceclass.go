package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// DeviceClassProtectionPolicy names the ValidatingAdmissionPolicy and binding
// that keep everybody but the operator off the DeviceClasses of managed pools,
// and the operator off all others. It stops other people's writes and the
// operator's own mistakes, not somebody with the operator's token, nor a
// cluster administrator who deletes the binding on purpose, which is the way
// out for a person: a rule that let a cluster administrator pass would let a
// Git tool pass that runs as one.
const DeviceClassProtectionPolicy = "managed-deviceclass-protection"

// What a refused writer reads: everybody, and the operator only.
const (
	deviceClassManaged = "This DeviceClass belongs to a pool that OpenGPUaaS manages. Do not write it. " +
		"To remove the pool, delete its GPUPoolClass. If a Git tool writes it, take the file out of Git."
	deviceClassOfPool = "The OpenGPUaaS operator makes only the DeviceClass of a pool it manages, exactly as the pool says, and deletes only one it made for that pool."
)

// DeviceClassFence is what the rules are written from. Nothing in it is read
// from the cluster when a request is judged.
type DeviceClassFence struct {
	// Names are the names of all managed pools, those used once too.
	Names []string
	// Pools are the pools whose DeviceClass the operator may make and delete.
	Pools []pools.ManagedPool
	// Removing are the pools whose DeviceClass, with this UID of the
	// GPUPoolClass, may only be deleted: those being removed, and those whose
	// selector cannot be written.
	Removing map[string]types.UID
}

// DeviceClassProtection returns the policy and the binding. Every pool must be
// among the names, as only these are judged: a pool that is not would have no
// protection at all.
//
// One condition decides which writes are judged, by the name alone, so that a
// rule that fails cannot refuse the write of another product. A condition
// cannot use variables: the names and the operator are written out in it. The
// operator is there because its right covers every DeviceClass. The rules ask
// the same again (judged): without its condition, taken out by hand, the policy
// would else refuse every DeviceClass of the cluster.
//
// The rules name each field of a DeviceClass (TestFenceKnowsTheWholeSpec). One
// that a later Kubernetes adds passes here; pools.DeviceClassDifference finds it
// after the write, and the pool is then not used.
func DeviceClassProtection(id Identity, f DeviceClassFence) ([]*unstructured.Unstructured, error) {
	if id.User == "" || id.UID == "" {
		return nil, errors.New("the protection of the DeviceClasses needs the operator's name and UID")
	}
	names := slices.Clone(f.Names)
	slices.Sort(names)
	names = slices.Compact(names)
	if slices.Contains(names, "") {
		return nil, errors.New("a managed pool has no name")
	}
	entries := map[string]string{} // name to its text in the policy
	add := func(name, entry string) error {
		if !slices.Contains(names, name) {
			return fmt.Errorf("pool %s is not among the names of the managed pools: its DeviceClass would have no protection", name)
		}
		if _, ok := entries[name]; ok {
			return fmt.Errorf("pool %s is there twice", name)
		}
		entries[name] = celString(name) + ": {" + entry + "}"
		return nil
	}
	for _, p := range f.Pools {
		class, err := p.DeviceClass()
		if err != nil {
			return nil, err
		}
		if err := add(p.Name, fmt.Sprintf(`"uid": %s, "selector": %s`, celString(string(p.UID)), celString(class.Spec.Selectors[0].CEL.Expression))); err != nil {
			return nil, err
		}
	}
	for name, uid := range f.Removing {
		if uid == "" {
			return nil, fmt.Errorf("pool %s, being removed, has no UID", name)
		}
		if err := add(name, `"uid": `+celString(string(uid))); err != nil {
			return nil, err
		}
	}
	poolClasses := make([]string, 0, len(entries))
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		poolClasses = append(poolClasses, entries[name])
	}

	variable := func(name, expression string) any { return map[string]any{"name": name, "expression": expression} }
	validation := func(expression, message string) any {
		return map[string]any{"expression": expression, "message": message, "reason": "Forbidden"}
	}
	const name = "(object != null ? object : oldObject).metadata.name"
	variables := []any{
		variable("operatorServiceAccount", celString(id.User)),
		variable("operatorServiceAccountUID", celString(id.UID)),
		variable("isOperator", isOperatorExpression),
		variable("name", name),
		variable(managedNamesList, celList(names)),
		variable("judged", "variables.name in variables."+managedNamesList+" || variables.isOperator"),
		variable("poolClasses", "{"+strings.Join(poolClasses, ", ")+"}"),
	}
	for _, m := range []struct{ name, field, empty string }{
		{"Labels", "labels", "{}"}, {"Annotations", "annotations", "{}"}, {"Finalizers", "finalizers", "[]"}, {"Owners", "ownerReferences", "[]"},
	} {
		field := func(object string) string {
			return fmt.Sprintf("%[1]s != null && has(%[1]s.metadata.%[2]s) ? %[1]s.metadata.%[2]s : %[3]s", object, m.field, m.empty)
		}
		variables = append(variables, variable("new"+m.name, field("object")), variable("old"+m.name, field("oldObject")))
	}
	// ours: with our label, for the pool of this name and UID.
	ours := func(when string) string {
		return fmt.Sprintf(`(%[1]q in variables.%[2]sLabels && variables.%[2]sLabels[%[1]q] == %[3]q && `+
			`variables.name in variables.poolClasses && %[4]q in variables.%[2]sAnnotations && `+
			`variables.%[2]sAnnotations[%[4]q] == variables.poolClasses[variables.name].uid)`,
			ManagedByLabel, when, ManagedByValue, pools.AnnotationPoolClassUID)
	}
	variables = append(variables,
		variable("newIsOurs", ours("new")),
		variable("oldIsOurs", ours("old")),
		// The same object again, as when the storage is migrated, or only
		// finalizers taken off a class being deleted, which would stay for ever.
		variable("nothingWritten", `object.spec == oldObject.spec && variables.newLabels == variables.oldLabels && `+
			`variables.newAnnotations == variables.oldAnnotations && variables.newOwners == variables.oldOwners && `+
			`(variables.newFinalizers == variables.oldFinalizers || (has(oldObject.metadata.deletionTimestamp) && `+
			`variables.newFinalizers == variables.oldFinalizers.filter(f, f in variables.newFinalizers)))`),
	)
	asThePoolSays := `variables.newIsOurs && "selector" in variables.poolClasses[variables.name] && ` +
		`has(object.spec.selectors) && object.spec.selectors.size() == 1 && has(object.spec.selectors[0].cel) && ` +
		`object.spec.selectors[0].cel.expression == variables.poolClasses[variables.name].selector && ` +
		`!has(object.spec.config) && !has(object.spec.extendedResourceName) && ` +
		`variables.newFinalizers.size() == 0 && variables.newOwners.size() == 0`

	return []*unstructured.Unstructured{
		{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicy",
			"metadata":   map[string]any{"name": DeviceClassProtectionPolicy, "labels": managedLabels("operator")},
			"spec": map[string]any{
				"failurePolicy": "Fail",
				"matchConstraints": map[string]any{
					"matchPolicy": "Equivalent",
					"resourceRules": []any{map[string]any{
						"apiGroups":   []any{"resource.k8s.io"},
						"apiVersions": []any{"v1"},
						"operations":  []any{"CREATE", "UPDATE", "DELETE"},
						"resources":   []any{"deviceclasses"},
					}},
				},
				"matchConditions": []any{map[string]any{
					"name": "managed-name-or-operator",
					"expression": fmt.Sprintf("%s in %s || (request.userInfo.username == %s && request.userInfo.uid == %s)",
						name, celList(names), celString(id.User), celString(id.UID)),
				}},
				"variables": variables,
				"validations": []any{
					validation(`!variables.judged || (request.operation == "UPDATE" ? variables.nothingWritten : `+
						`(variables.isOperator || (request.operation == "DELETE" && !variables.oldIsOurs)))`, deviceClassManaged),
					validation(`!variables.isOperator || request.operation == "UPDATE" || `+
						`(request.operation == "DELETE" ? variables.oldIsOurs : (`+asThePoolSays+`))`, deviceClassOfPool),
				},
			},
		}},
		{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicyBinding",
			"metadata":   map[string]any{"name": DeviceClassProtectionPolicy, "labels": managedLabels("operator")},
			"spec":       map[string]any{"policyName": DeviceClassProtectionPolicy, "validationActions": []any{"Deny"}},
		}},
	}, nil
}

// deviceClassFence says which DeviceClasses the operator may make and delete:
// those of the pools in use, whose class has the operator's finalizer and one
// entry on the list of the used names, and, to delete only, those of a pool
// that is being removed or whose selector cannot be written, and one that such
// a pool, now gone, has left behind.
func deviceClassFence(used []UsedPoolName, classes []v1alpha1.GPUPoolClass, deviceClasses []resourcev1.DeviceClass, attribute string) DeviceClassFence {
	f := DeviceClassFence{Names: pools.ManagedNames(used), Removing: map[string]types.UID{}}
	for i := range classes {
		c := &classes[i]
		if c.UID == "" || !controllerutil.ContainsFinalizer(c, PoolClassFinalizer) || !pools.Noted(used, c.Name, c.UID) {
			continue
		}
		p := pools.ManagedPool{Name: c.Name, UID: c.UID, Attribute: attribute}
		entries := 0
		for _, u := range used {
			if u.Name == c.Name && u.UID == c.UID {
				entries++
				p.Driver, p.Model = u.Driver, u.Model
			}
		}
		if _, err := p.DeviceClass(); err != nil || entries != 1 || c.DeletionTimestamp != nil {
			f.Removing[c.Name] = c.UID
			continue
		}
		f.Pools = append(f.Pools, p)
	}
	for i := range deviceClasses {
		dc := &deviceClasses[i]
		uid := pools.MadeFor(dc)
		if uid == "" || !pools.Noted(used, dc.Name, uid) || slices.ContainsFunc(f.Pools, func(p pools.ManagedPool) bool { return p.Name == dc.Name }) {
			continue
		}
		f.Removing[dc.Name] = uid
	}
	return f
}

// keepDeviceClassFence makes the protection of the DeviceClasses, or puts back
// what somebody changed, and writes nothing when it is in place. It is called
// at each look while there is a managed pool and the application is installed.
//
// The rules come from what the API server says now, read after the policy, and
// the write holds only for the version read. If anything cannot be read,
// nothing is written. A name of before stays, as when the used names were lost
// and confirmed, and one that every other list has comes back; one that only the
// fence has came by hand, may be another product's, and goes (oldFenceNames). So
// does the name of a pool made by hand. With no name left a fence that is there
// refuses nobody, and none is made. The policy is written in one step, never first without its condition,
// and before its binding.
func (r *Reconciler) keepDeviceClassFence(ctx context.Context) error {
	return retryNamed(func() error {
		live, err := r.livePolicyAndBinding(ctx, DeviceClassProtectionPolicy)
		if err != nil {
			return err
		}
		used, classes, err := r.readUsedPoolNames(ctx)
		if err != nil {
			return err
		}
		cr, err := r.installObject(ctx)
		if err != nil {
			return fmt.Errorf("get the OpenGPUaaS: %w", err)
		}
		var deviceClasses resourcev1.DeviceClassList
		if err := r.Kube.List(ctx, &deviceClasses); err != nil {
			return fmt.Errorf("list DeviceClasses: %w", err)
		}
		var handMade []string
		if cr != nil && cr.Status.AppliedSpec != nil {
			// The class of a pool made by hand stays its administrators'.
			handMade = cr.Status.AppliedSpec.Pools
			used = slices.DeleteFunc(used, func(u UsedPoolName) bool { return slices.Contains(handMade, u.Name) })
		}
		fence := deviceClassFence(used, classes, deviceClasses.Items, pools.ProductAttribute(cr))
		policies, readErr := r.readNamePolicies(ctx)
		notNew := func(name string) bool {
			return name == "" || slices.Contains(fence.Names, name) || slices.Contains(handMade, name)
		}
		fence.Names = append(fence.Names, slices.DeleteFunc(liveManagedNames(policies), notNew)...)
		if policy := live[vapGVK.Kind]; policy != nil {
			names, understood := policyNames(policy, managedNamesList)
			if !understood {
				return fmt.Errorf("the names in %s %s cannot be understood: delete it, and it is made again", vapGVK.Kind, DeviceClassProtectionPolicy)
			}
			if names = slices.DeleteFunc(names, notNew); len(names) > 0 {
				if readErr != nil {
					return readErr
				}
				if names, err = oldFenceNames(ctx, names, policies); err != nil {
					return err
				}
				fence.Names = append(fence.Names, names...)
			}
		} else if len(fence.Names) == 0 {
			return readErr
		}
		wanted, err := DeviceClassProtection(r.identity(), fence)
		if err != nil {
			return err
		}
		for _, want := range wanted {
			if err := r.putFence(ctx, want, live[want.GetKind()]); err != nil {
				return fmt.Errorf("write %s %s: %w", want.GetKind(), want.GetName(), err)
			}
		}
		return readErr
	})
}

// livePolicyAndBinding reads the policy and the binding of that name, by kind;
// one that is not there is left out.
func (r *Reconciler) livePolicyAndBinding(ctx context.Context, name string) (map[string]*unstructured.Unstructured, error) {
	live := map[string]*unstructured.Unstructured{}
	for _, kind := range []string{vapGVK.Kind, vapGVK.Kind + "Binding"} {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(vapGVK.GroupVersion().WithKind(kind))
		err := r.Kube.Get(ctx, client.ObjectKey{Name: name}, u)
		switch {
		case err == nil:
			live[kind] = u
		case !apierrors.IsNotFound(err):
			return nil, fmt.Errorf("get %s %s: %w", kind, name, err)
		}
	}
	return live, nil
}

// oldFenceNames are those of the names in the fence that stay: all of them,
// but for one that no policy with a list of pool names has while every such list
// is there. One that is missing is made again soon, and then tells; one that
// cannot be understood is an error.
func oldFenceNames(ctx context.Context, names []string, policies []*unstructured.Unstructured) ([]string, error) {
	var others []string
	complete := true
	for policy, list := range namePolicies {
		i := slices.IndexFunc(policies, func(u *unstructured.Unstructured) bool { return u.GetName() == policy })
		if i < 0 || errors.Is(setNames(policies[i].DeepCopy(), list, nil), errNoNameList) {
			complete = false
			continue
		}
		held, understood := policyNames(policies[i], list)
		if !understood {
			return nil, fmt.Errorf("the names in %s %s cannot be understood", vapGVK.Kind, policy)
		}
		others = append(others, held...)
	}
	return slices.DeleteFunc(names, func(name string) bool {
		if !complete || slices.Contains(others, name) {
			return false
		}
		ctrl.LoggerFrom(ctx).Info("a name that no other list has is taken out of the protection of the DeviceClasses", "name", name)
		return true
	}), nil
}

// sameGuard tells whether a live policy or binding has the whole spec of the
// wanted one and nothing else, but for what the API server fills in. sameRule
// is not enough here: it knows the fields that narrow a rule, and lets pass
// variables, audit annotations, a messageExpression and what a later
// Kubernetes adds.
func sameGuard(want, live *unstructured.Unstructured) bool {
	spec, _, err := unstructured.NestedMap(live.Object, "spec")
	if err != nil {
		return false
	}
	if match, ok := spec["matchConstraints"].(map[string]any); ok {
		for _, selector := range []string{"namespaceSelector", "objectSelector"} {
			if emptyAt(match, selector) {
				delete(match, selector)
			}
		}
		rules, _ := match["resourceRules"].([]any)
		for _, item := range rules {
			if m, ok := item.(map[string]any); ok && m["scope"] == "*" {
				delete(m, "scope")
			}
		}
	}
	return reflect.DeepEqual(spec, want.Object["spec"])
}

// onlyWanted is want with a null for each field of the live spec that it does
// not have. The null of a field that want never has makes it another object than
// the live one for sure.
func onlyWanted(want, live *unstructured.Unstructured) *unstructured.Unstructured {
	var nullOthers func(want, live map[string]any)
	nullOthers = func(want, live map[string]any) {
		for k, v := range live {
			w, wanted := want[k]
			if !wanted {
				want[k] = nil
				continue
			}
			wm, ok := w.(map[string]any)
			lm, isMap := v.(map[string]any)
			if ok && isMap {
				nullOthers(wm, lm)
			}
		}
	}
	out := want.DeepCopy()
	spec, _ := out.Object["spec"].(map[string]any)
	liveSpec, _ := live.Object["spec"].(map[string]any)
	nullOthers(spec, liveSpec)
	never := "paramKind"
	if want.GetKind() != vapGVK.Kind {
		never = "paramRef"
	}
	spec[never] = nil
	return out
}

// putFence creates the object, or, when the live one is not the same guard,
// replaces its spec in one patch on the version read, which also takes out what
// the operator did not write.
func (r *Reconciler) putFence(ctx context.Context, want, live *unstructured.Unstructured) error {
	log := ctrl.LoggerFrom(ctx).WithValues("kind", want.GetKind(), "name", want.GetName())
	if live == nil {
		if err := r.Kube.Create(ctx, want); err != nil {
			return err
		}
		log.Info("made a rule of the operator")
		return nil
	}
	labels := live.GetLabels()
	labelled := true
	for k, v := range want.GetLabels() {
		labelled = labelled && labels[k] == v
	}
	if labelled && sameGuard(want, live) {
		return nil
	}
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": live.GetResourceVersion(), "labels": want.GetLabels()},
		"spec":     onlyWanted(want, live).Object["spec"],
	})
	if err != nil {
		return err
	}
	if err := r.Kube.Patch(ctx, live, client.RawPatch(types.MergePatchType, body)); err != nil {
		return err
	}
	log.Info("wrote a rule of the operator again: it was not as the operator writes it, or the pools changed")
	return nil
}
