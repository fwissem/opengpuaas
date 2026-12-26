package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
)

// PoolClassFinalizer holds a GPUPoolClass being deleted until the operator
// has removed what it made for the pool. Only the operator may add it or take
// it off.
const PoolClassFinalizer = "opengpuaas.io/pool"

// PoolClassProtectionPolicy names the ValidatingAdmissionPolicy and binding
// that guard the GPUPoolClasses. A GPUPoolClass decides which cards users can
// reserve, and OLM gives every verb on an owned kind to whoever holds the
// cluster's admin or edit role cluster-wide, so RBAC alone would let them
// write it. Its limits are those of WriteProtectionPolicy: defence in depth,
// not a boundary against such a holder, nor against the operator, which may
// change this policy.
const PoolClassProtectionPolicy = poolguard.Policy

// poolClassWriters says who may write a GPUPoolClass:
//   - a request with the portal's role scope, whoever its user is, meets only
//     the first branch: the user must hold the marker administer on
//     gpupoolclasses/admin, and may change the spec and the trail annotation,
//     and delete. The scope hides the right to escalate, which tells a cluster
//     administrator elsewhere; the marker takes its place: OLM's roles name
//     the main resource only, and the one role that holds it, PoolEditorRole,
//     is the limit of these tokens and bound to nobody. Somebody it is bound to
//     by mistake passes here with a portal token: PoolEditorBindingGuard
//     refuses such a binding;
//   - the status: the operator, but for the allocation, which is the
//     controller's alone: one writer per field, and the controller's slot
//     cannot be freed by anybody else;
//   - the main resource: a cluster administrator. The operator changes only
//     its own finalizer. Anybody may write what changes nothing, or take the
//     garbage collector's finalizers off a class being deleted: without that
//     a delete in the foreground would never end.
const poolClassWriters = `variables.isPortalToken ? (variables.subResource == "" && ` +
	`authorizer.group("opengpuaas.io").resource("gpupoolclasses").subresource("admin").check("administer").allowed() && ` +
	`(request.operation == "DELETE" || (variables.labelsKept && variables.finalizersKept && variables.trailOnly))) : (` +
	`variables.subResource != "" ? ((variables.isOperator && variables.allocationKept) || (variables.isController && variables.reportKept)) : (variables.isClusterAdmin || (` +
	`request.operation == "UPDATE" && object.spec == oldObject.spec && variables.labelsKept && variables.newAnnotations == variables.oldAnnotations && ` +
	`(variables.finalizersKept || variables.collectorDone || (variables.isOperator && variables.othersKept)))))`

// poolClassReport are the status fields the operator writes, and
// poolClassAllocation the one the controller writes. Each may not change the
// other's (TestPoolClassStatusHasOneWriterPerField keeps the two lists whole).
var (
	poolClassReport     = []string{"observedGeneration", "conditions", "accepted"}
	poolClassAllocation = []string{"allocation"}
)

// statusKept: an update that leaves the status fields as they were.
func statusKept(fields []string) string {
	parts := make([]string, len(fields))
	for i, f := range fields {
		has := func(object string) string {
			return fmt.Sprintf("(has(%[1]s.status) && has(%[1]s.status.%[2]s))", object, f)
		}
		parts[i] = fmt.Sprintf("%[1]s == %[2]s && (!%[1]s || object.status.%[3]s == oldObject.status.%[3]s)", has("object"), has("oldObject"), f)
	}
	return strings.Join(parts, " && ")
}

// PoolClassProtection returns the policy and the binding that guard the
// GPUPoolClasses, for the operator's identity and the user name of the
// application's controller (empty: not installed). Like the write protection of
// the OpenGPUaaS they are the operator's own, not a part of the application:
// the kind is there before the application is installed and after it is
// removed, and an uninstall keeps them.
func PoolClassProtection(id Identity, controller string) []*unstructured.Unstructured {
	variable := func(name, expression string) any { return map[string]any{"name": name, "expression": expression} }
	validation := func(expression, message string) any {
		return map[string]any{"expression": expression, "message": message, "reason": "Forbidden"}
	}
	// field is a metadata field of one of the two objects, empty when it is
	// absent or when the operation has no such object.
	field := func(object, name, absentOn, empty string) string {
		return fmt.Sprintf("request.operation != %q && has(%[2]s.metadata.%[3]s) ? %[2]s.metadata.%[3]s : %[4]s", absentOn, object, name, empty)
	}
	variables := []any{
		variable("operatorServiceAccount", celString(id.User)),
		variable("operatorServiceAccountUID", celString(id.UID)),
		variable("controllerServiceAccount", celString(controller)),
		variable("isOperator", isOperatorExpression),
		variable("isController", `variables.controllerServiceAccount != "" && request.userInfo.username == variables.controllerServiceAccount`),
		variable("isClusterAdmin", isClusterAdminExpression),
		variable("subResource", subResourceExpression),
		variable("isPortalToken", isPortalTokenExpression),
	}
	for _, f := range []struct{ name, field, empty string }{
		{"Labels", "labels", "{}"}, {"Annotations", "annotations", "{}"}, {"Finalizers", "finalizers", "[]"}, {"Owners", "ownerReferences", "[]"},
	} {
		variables = append(variables, variable("new"+f.name, field("object", f.field, "DELETE", f.empty)), variable("old"+f.name, field("oldObject", f.field, "CREATE", f.empty)))
	}
	variables = append(variables,
		variable("labelsKept", "variables.newLabels == variables.oldLabels"),
		variable("finalizersKept", "variables.newFinalizers == variables.oldFinalizers"),
		variable("othersKept", fmt.Sprintf("variables.newFinalizers.filter(f, f != %[1]q) == variables.oldFinalizers.filter(f, f != %[1]q)", PoolClassFinalizer)),
		variable("collectorDone", `has(oldObject.metadata.deletionTimestamp) && variables.newFinalizers == variables.oldFinalizers.filter(f, f in variables.newFinalizers) && `+
			`variables.oldFinalizers.all(f, f in variables.newFinalizers || f in ["foregroundDeletion", "orphan"])`),
		variable("trailOnly", trailOnlyExpression),
		variable("reportKept", statusKept(poolClassReport)),
		variable("allocationKept", statusKept(poolClassAllocation)),
	)
	return []*unstructured.Unstructured{
		{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicy",
			"metadata":   map[string]any{"name": PoolClassProtectionPolicy, "labels": managedLabels("operator")},
			"spec": map[string]any{
				"failurePolicy": "Fail",
				"matchConstraints": map[string]any{
					"matchPolicy": "Equivalent",
					"resourceRules": []any{map[string]any{
						"apiGroups":   []any{opengpuaasGroup},
						"apiVersions": []any{"*"},
						"operations":  []any{"CREATE", "UPDATE", "DELETE"},
						"resources":   []any{"gpupoolclasses", "gpupoolclasses/*"},
					}},
				},
				"variables": variables,
				"validations": []any{
					validation(poolClassWriters,
						"a GPUPoolClass may be written only by cluster administrators (who may escalate ClusterRoles), its status only by the OpenGPUaaS operator and, for the allocation, by the controller; "+
							"a portal token of a cluster administrator may change only the spec and the trail"),
					validation(`variables.isOperator || request.operation == "DELETE" || `+
						`variables.newFinalizers.filter(f, f.startsWith("opengpuaas.io/")) == variables.oldFinalizers.filter(f, f.startsWith("opengpuaas.io/"))`,
						"only the OpenGPUaaS operator adds or removes the finalizer "+PoolClassFinalizer+": it holds the pool until nothing uses it any more"),
					validation(`request.operation == "DELETE" || variables.newOwners.size() == 0 || variables.newOwners == variables.oldOwners`,
						"a GPUPoolClass has no owner: with one, the garbage collector could remove the pool"),
				},
			},
		}},
		{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicyBinding",
			"metadata":   map[string]any{"name": PoolClassProtectionPolicy, "labels": managedLabels("operator")},
			"spec":       map[string]any{"policyName": PoolClassProtectionPolicy, "validationActions": []any{"Deny"}},
		}},
	}
}

// poolClassLoose are the fields that could narrow the policy or the binding
// and that the operator does not set: apply leaves them to whoever wrote
// them, so a patch takes them out, before the apply: a binding set to Warn
// would make the apply itself invalid (looseFields is the same list for the
// write protection of the OpenGPUaaS).
var poolClassLoose = map[string]string{
	"ValidatingAdmissionPolicy": `{"spec":{"matchConditions":null,"paramKind":null,` +
		`"matchConstraints":{"excludeResourceRules":null,"namespaceSelector":null,"objectSelector":null}}}`,
	"ValidatingAdmissionPolicyBinding": `{"spec":{"paramRef":null,"matchResources":null,"validationActions":["Deny"]}}`,
}

// ProtectPoolClasses applies the policy and binding that guard the
// GPUPoolClasses, and takes out what the operator did not write. cmd/operator calls it
// at start and the reconciler on every pass: a policy deleted or loosened by
// hand is back at the next one, within 10 minutes (resyncPeriod), or about 16
// after failed ones (the longest back-off of the queue); ReconcilePoolClasses
// does the same, also while there is no OpenGPUaaS. It records
// which classes may have been written meanwhile (recordPoolClassGap).
func (r *Reconciler) ProtectPoolClasses(ctx context.Context) error {
	// The controller is the one of the installed application.
	var cr v1alpha1.OpenGPUaaS
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: v1alpha1.OpenGPUaaSName}, &cr); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("get the OpenGPUaaS: %w", err)
	}
	controller := ""
	if cr.Status.Namespace != "" {
		controller = serviceAccount(cr.Status.Namespace, ControllerSA)
	}
	return r.ProtectPoolClassesFor(ctx, controller)
}

// ProtectPoolClassesFor is ProtectPoolClasses with the user name of the
// controller given. A failed read holds back no repair: a gap it could not see
// is found at the next look.
func (r *Reconciler) ProtectPoolClassesFor(ctx context.Context, controller string) error {
	want := PoolClassProtection(r.identity(), controller)
	before, readErr := r.readPoolClassGuard(ctx)
	for _, u := range want {
		loose := []byte(poolClassLoose[u.GetKind()])
		live := before.policy
		if u.GetKind() != vapGVK.Kind {
			live = before.binding
		}
		if live != nil && !sameGuard(u, live) {
			// Apply leaves the rest of what others wrote too, as an audit
			// annotation, which refuses every write when it cannot be evaluated.
			var err error
			if loose, err = json.Marshal(map[string]any{"spec": onlyWanted(u, live).Object["spec"]}); err != nil {
				return err
			}
		}
		if err := r.Kube.Patch(ctx, u.DeepCopy(), client.RawPatch(types.MergePatchType, loose)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("take out what narrows %s %s: %w", u.GetKind(), u.GetName(), err)
		}
		if err := r.Kube.Apply(ctx, u); err != nil {
			return fmt.Errorf("apply %s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
	if readErr != nil {
		return readErr
	}
	return r.recordPoolClassGap(ctx, want, before)
}
