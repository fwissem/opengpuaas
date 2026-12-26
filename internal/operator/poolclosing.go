package operator

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// PoolClosingPolicy names the ValidatingAdmissionPolicy and binding that close
// a managed pool to new reservations and longer ones from the moment its
// GPUPoolClass is deleted, in the portal, with oc or by Git alike.
const PoolClosingPolicy = "gpureservation-pool-closing"

// durationPattern is the pattern of a duration in gpureservation-pool-policy.
const durationPattern = `r'^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$'`

// PoolClosing returns that policy and its binding. It tells people at once;
// it is not what keeps a claim out: the API server may see a deletion a
// moment late, so the controller's slot decides that (internal/controller,
// poolslot.go).
//
// It also refuses to make a reservation longer whose GPU is on a node that is
// not among the accepted ones of the pool. A request that holds no GPU may
// still get one on another node.
//
// The policy is evaluated once for every GPUPoolClass, and only the one of
// the reservation's pool counts; with none everything passes. It refuses the
// creation of a reservation and a longer spec.duration. A release, a shorter
// duration and every other change pass, so nothing hangs on a pool being
// removed.
//
// It is applied only where there is a managed pool: its parameter kind is
// not installed by the Kustomize install, and a policy whose parameter kind
// is missing would refuse every reservation. So does, for a moment, one that
// was just created: until the API server has read the classes, it answers "not
// yet synced". Hence it is installed before the first pool, not at each change.
func PoolClosing() []*unstructured.Unstructured {
	variable := func(name, expression string) any { return map[string]any{"name": name, "expression": expression} }
	return []*unstructured.Unstructured{
		{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicy",
			"metadata":   map[string]any{"name": PoolClosingPolicy, "labels": managedLabels("operator")},
			"spec": map[string]any{
				"failurePolicy": "Fail",
				"paramKind":     map[string]any{"apiVersion": v1alpha1.GroupVersion.String(), "kind": "GPUPoolClass"},
				"matchConstraints": map[string]any{
					"resourceRules": []any{map[string]any{
						"apiGroups":   []any{opengpuaasGroup},
						"apiVersions": []any{"*"},
						"operations":  []any{"CREATE", "UPDATE"},
						"resources":   []any{"gpureservations"},
					}},
				},
				"variables": []any{
					variable("closing", "has(object.spec.pool) && params.metadata.name == object.spec.pool && has(params.metadata.deletionTimestamp)"),
					variable("nodeLeft", "has(object.spec.pool) && params.metadata.name == object.spec.pool && "+
						`request.operation != "CREATE" && has(oldObject.status) && has(oldObject.status.device) && oldObject.status.device != "" && `+
						"has(params.status) && has(params.status.accepted) && !(has(params.status.accepted.allNodes) && params.status.accepted.allNodes) && "+
						"!(has(oldObject.status.node) && has(params.status.accepted.nodes) && oldObject.status.node in params.status.accepted.nodes)"),
					variable("isCreate", `request.operation == "CREATE"`),
					// Both durations are checked before duration() reads them,
					// as in gpureservation-pool-policy.
					variable("longer", "!variables.isCreate && has(object.spec.duration) && object.spec.duration.matches("+durationPattern+") && "+
						"has(oldObject.spec.duration) && oldObject.spec.duration.matches("+durationPattern+") && "+
						"duration(object.spec.duration) > duration(oldObject.spec.duration)"),
				},
				"validations": []any{
					map[string]any{
						"expression":        "!variables.closing || !variables.isCreate",
						"message":           "the pool is being removed: choose another pool",
						"messageExpression": `"pool " + object.spec.pool + " is being removed: choose another pool"`,
						"reason":            "Forbidden",
					},
					map[string]any{
						"expression":        "!variables.closing || !variables.longer",
						"message":           "the pool is being removed: the reservation runs to its end and cannot be made longer",
						"messageExpression": `"pool " + object.spec.pool + " is being removed: the reservation runs to its end and cannot be made longer"`,
						"reason":            "Forbidden",
					},
					map[string]any{
						"expression": "!variables.longer || !variables.nodeLeft",
						"message":    "its GPU is on a node that is not in the pool any more: the reservation runs to its end and cannot be made longer",
						"reason":     "Forbidden",
					},
				},
			},
		}},
		{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicyBinding",
			"metadata":   map[string]any{"name": PoolClosingPolicy, "labels": managedLabels("operator")},
			"spec": map[string]any{
				"policyName":        PoolClosingPolicy,
				"paramRef":          map[string]any{"selector": map[string]any{}, "parameterNotFoundAction": "Allow"},
				"validationActions": []any{"Deny"},
			},
		}},
	}
}
