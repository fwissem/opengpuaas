package operator

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Labels the operator sets.
const (
	// ManagedByLabel marks every object the operator renders. Uninstall
	// deletes only objects that carry it with ManagedByValue.
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "dra-gpu-portal-operator"
	// ApplicationNamespaceLabel, set to "true" by a cluster administrator,
	// lets the operator install into a namespace that exists already. The
	// operator sets it on the namespace it creates.
	ApplicationNamespaceLabel = "gaas.dra-gpu-portal.io/application-namespace"
)

// OperatorServiceAccountName is the operator's ServiceAccount in its own
// namespace, as the ClusterServiceVersion names it.
const OperatorServiceAccountName = "dra-gpu-portal-operator"

// OperatorUser is the user name of the operator's ServiceAccount.
func OperatorUser(operatorNamespace string) string {
	return serviceAccount(operatorNamespace, OperatorServiceAccountName)
}

// WriteProtectionPolicy names the ValidatingAdmissionPolicy and binding
// that guard the DRAGPUPortal. Writing the DRAGPUPortal is equivalent to
// cluster administration: it chooses the images run with the controller's
// cluster-wide rights, the allocation pod image the policies admit, the
// tolerations, the Route host that becomes the OAuth redirect URI, and its
// deletion removes the admission policies. Classic OLM aggregates roles for
// every owned CRD into the cluster's admin and edit roles
// (dragpuportals.gaas.dra-gpu-portal.io-v1alpha1-admin and -edit), so RBAC
// alone would let every holder of a cluster-wide admin or edit binding write
// it; this policy admits only cluster administrators and the operator.
const WriteProtectionPolicy = "dragpuportal-write-protection"

// writeProtectionValidation admits a write of a DRAGPUPortal (any operation,
// main resource or subresource) from a cluster administrator, recognised as
// whoever may escalate ClusterRoles (holding that right already grants every
// other), and from the operator's ServiceAccount for what the operator
// itself writes: the status, and updates of the main resource that leave the
// spec unchanged (its finalizer).
const writeProtectionValidation = `variables.isClusterAdmin || (variables.isOperator && (variables.subResource == "status" || (variables.subResource == "" && request.operation == "UPDATE" && object.spec == oldObject.spec)))`

const writeProtectionMessage = "the DRAGPUPortal may be written only by cluster administrators (who may escalate ClusterRoles) and by the DRA GPU Portal operator"

func managedLabels(component string) map[string]any {
	return map[string]any{
		ManagedByLabel:                ManagedByValue,
		"app.kubernetes.io/name":      "dra-gpu-portal",
		"app.kubernetes.io/part-of":   "dra-gpu-portal",
		"app.kubernetes.io/component": component,
	}
}

// WriteProtection returns the policy and the binding that guard the
// DRAGPUPortal, for the operator's user name. Every default the API server
// would fill in is written out, so that the live objects can be compared
// with these field by field.
func WriteProtection(operatorUser string) []*unstructured.Unstructured {
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata": map[string]any{
			"name":   WriteProtectionPolicy,
			"labels": managedLabels("operator"),
		},
		"spec": map[string]any{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]any{
				"matchPolicy":       "Equivalent",
				"namespaceSelector": map[string]any{},
				"objectSelector":    map[string]any{},
				"resourceRules": []any{map[string]any{
					"apiGroups":   []any{"gaas.dra-gpu-portal.io"},
					"apiVersions": []any{"*"},
					"operations":  []any{"CREATE", "UPDATE", "DELETE"},
					"resources":   []any{"dragpuportals", "dragpuportals/*"},
					"scope":       "*",
				}},
			},
			"variables": []any{
				map[string]any{"name": "operatorServiceAccount", "expression": celString(operatorUser)},
				map[string]any{"name": "isOperator", "expression": "request.userInfo.username == variables.operatorServiceAccount"},
				map[string]any{"name": "isClusterAdmin", "expression": `authorizer.group("rbac.authorization.k8s.io").resource("clusterroles").check("escalate").allowed()`},
				// The request of the main resource carries no subResource.
				map[string]any{"name": "subResource", "expression": `has(request.subResource) ? request.subResource : ""`},
			},
			"validations": []any{map[string]any{
				"expression": writeProtectionValidation,
				"message":    writeProtectionMessage,
				"reason":     "Forbidden",
			}},
		},
	}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicyBinding",
		"metadata": map[string]any{
			"name":   WriteProtectionPolicy,
			"labels": managedLabels("operator"),
		},
		"spec": map[string]any{
			"policyName":        WriteProtectionPolicy,
			"validationActions": []any{"Deny"},
		},
	}}
	return []*unstructured.Unstructured{policy, binding}
}

// EnsureWriteProtection applies the policy and binding that guard the
// DRAGPUPortal, then checks the live objects. The operator calls it at
// start-up, before its first reconcile, and on every reconcile.
func EnsureWriteProtection(ctx context.Context, kube Kube, operatorUser string) error {
	var errs []error
	for _, u := range WriteProtection(operatorUser) {
		if err := kube.Apply(ctx, u); err != nil {
			errs = append(errs, fmt.Errorf("apply %s %s: %w", u.GetKind(), u.GetName(), err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return CheckWriteProtection(ctx, kube, operatorUser)
}

// CheckWriteProtection returns why the live policy or binding does not guard
// the DRAGPUPortal as WriteProtection renders it, or nil. Every field the
// operator sets must hold its value; fields that could narrow what the
// policy applies to (match conditions, exclusions, selectors, parameters)
// must be absent, so that another field manager cannot loosen it.
func CheckWriteProtection(ctx context.Context, kube Kube, operatorUser string) error {
	var problems []string
	for _, want := range WriteProtection(operatorUser) {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(want.GroupVersionKind())
		if err := kube.Get(ctx, client.ObjectKey{Name: want.GetName()}, live); err != nil {
			if apierrors.IsNotFound(err) {
				problems = append(problems, fmt.Sprintf("%s %s is missing", want.GetKind(), want.GetName()))
				continue
			}
			return fmt.Errorf("get %s %s: %w", want.GetKind(), want.GetName(), err)
		}
		if !live.GetDeletionTimestamp().IsZero() {
			problems = append(problems, fmt.Sprintf("%s %s is being deleted", want.GetKind(), want.GetName()))
			continue
		}
		wantSpec, _, _ := unstructured.NestedMap(want.Object, "spec")
		liveSpec, _, _ := unstructured.NestedMap(live.Object, "spec")
		if !fieldsMatch(wantSpec, liveSpec) {
			problems = append(problems, fmt.Sprintf("%s %s differs from what the operator applies", want.GetKind(), want.GetName()))
		}
		var mustBeEmpty [][]string
		if want.GetKind() == "ValidatingAdmissionPolicy" {
			mustBeEmpty = [][]string{{"matchConditions"}, {"paramKind"}, {"matchConstraints", "excludeResourceRules"}}
		} else {
			mustBeEmpty = [][]string{{"paramRef"}, {"matchResources", "resourceRules"}, {"matchResources", "excludeResourceRules"},
				{"matchResources", "namespaceSelector", "matchLabels"}, {"matchResources", "namespaceSelector", "matchExpressions"},
				{"matchResources", "objectSelector", "matchLabels"}, {"matchResources", "objectSelector", "matchExpressions"}}
		}
		for _, path := range mustBeEmpty {
			if !emptyAt(liveSpec, path...) {
				problems = append(problems, fmt.Sprintf("%s %s sets spec.%s", want.GetKind(), want.GetName(), strings.Join(path, ".")))
			}
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// fieldsMatch tells whether every field of want is in got with the same
// value; lists must have the same length and match element by element.
func fieldsMatch(want, got any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return len(w) == 0 && got == nil
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok {
				if m, isMap := wv.(map[string]any); isMap && len(m) == 0 {
					continue // an empty selector may be left out
				}
				return false
			}
			if !fieldsMatch(wv, gv) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !fieldsMatch(w[i], g[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(want, got)
	}
}

// emptyAt tells whether the field at path is absent, null or empty.
func emptyAt(obj map[string]any, path ...string) bool {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return cur == nil
		}
		cur, ok = m[p]
		if !ok {
			return true
		}
	}
	switch v := cur.(type) {
	case nil:
		return true
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	case string:
		return v == ""
	default:
		return false
	}
}
