package operator

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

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
	// Removing are the pools being removed: their DeviceClass, with this UID of
	// the GPUPoolClass, may only be deleted.
	Removing map[string]types.UID
}

// DeviceClassProtection returns the policy and the binding. Every pool must be
// among the names, as only these are judged: a pool that is not would have no
// protection at all.
//
// One condition decides which writes are judged, by the name alone, so that a
// rule that fails cannot refuse the write of another product. A condition
// cannot use variables: the names and the operator are written out in it. The
// operator is there because its right covers every DeviceClass.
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
					validation(`request.operation == "UPDATE" ? variables.nothingWritten : `+
						`(variables.isOperator || (request.operation == "DELETE" && !variables.oldIsOurs))`, deviceClassManaged),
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
