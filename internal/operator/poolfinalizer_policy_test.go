package operator

import (
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestOperatorPatchesOnlyItsFinalizer: the operator may patch a GPUPoolClass,
// and what the policy leaves of that right is its own finalizer, alone. What
// anybody may, it may too: take the garbage collector's finalizers off a class
// being deleted, but not in the same write.
func TestOperatorPatchesOnlyItsFinalizer(t *testing.T) {
	id := Identity{User: "system:serviceaccount:opengpuaas-operator:opengpuaas-operator", UID: "uid-operator"}
	policy := newPolicyJudge(t, PoolClassProtection(id, "")[0])
	const other = "example.com/keep"
	foreground := metav1.FinalizerDeleteDependents
	class := func(deleting bool, change func(object), finalizers ...string) object {
		list := []any{}
		for _, f := range finalizers {
			list = append(list, f)
		}
		o := object{"metadata": object{"name": "a.example.com", "finalizers": list}, "spec": object{"model": cardA, "allNodes": true}}
		if deleting {
			o["metadata"].(object)["deletionTimestamp"] = "2026-12-26T00:00:00Z"
		}
		if change != nil {
			change(o)
		}
		return o
	}
	metadata := func(field string, value any) func(object) {
		return func(o object) { o["metadata"].(object)[field] = value }
	}
	for _, tc := range []struct {
		what               string
		before, after      object
		operator, somebody bool // may
	}{
		{"puts ours on", class(false, nil, other), class(false, nil, other, PoolClassFinalizer), true, false},
		{"takes ours off", class(true, nil, PoolClassFinalizer, other), class(true, nil, other), true, false},
		{"takes the collector's off", class(true, nil, PoolClassFinalizer, foreground), class(true, nil, PoolClassFinalizer), true, true},
		{"takes both off", class(true, nil, PoolClassFinalizer, foreground), class(true, nil), false, false},
		{"takes ours and another off", class(true, nil, PoolClassFinalizer, other), class(true, nil), false, false},
		{"puts another on", class(false, nil), class(false, nil, other), false, false},
		{"ours and the nodes", class(false, nil), class(false, func(o object) { o["spec"] = object{"model": cardA, "nodes": []any{"n1"}} }, PoolClassFinalizer), false, false},
		{"ours and the review", class(false, nil), class(false, func(o object) { o["spec"].(object)["reviewed"] = "x" }, PoolClassFinalizer), false, false},
		{"ours and a label", class(false, nil), class(false, metadata("labels", object{"a": "b"}), PoolClassFinalizer), false, false},
		{"ours and an annotation", class(false, nil), class(false, metadata("annotations", object{"a": "b"}), PoolClassFinalizer), false, false},
		{"ours and an owner", class(false, nil), class(false, metadata("ownerReferences", []any{object{"uid": "x"}}), PoolClassFinalizer), false, false},
	} {
		for who, may := range map[string]bool{id.User: tc.operator, "somebody": tc.somebody} {
			request := object{"operation": "UPDATE", "subResource": "", "userInfo": object{"username": who, "uid": "uid-operator", "groups": []any{}}}
			got := policy.judge(object{"request": request, "object": tc.after, "oldObject": tc.before})
			if (len(got.refusals) == 0) != may {
				t.Errorf("%s: %s: refused %q, want admitted: %v", who, tc.what, got.refusals, may)
			}
		}
	}
	for _, operation := range []string{"CREATE", "DELETE"} {
		input := object{"object": class(false, nil), "oldObject": class(false, nil)}
		input[map[string]string{"CREATE": "oldObject", "DELETE": "object"}[operation]] = nil
		input["request"] = object{"operation": operation, "subResource": "", "userInfo": object{"username": id.User, "uid": id.UID, "groups": []any{}}}
		if got := policy.judge(input); !slices.ContainsFunc(got.refusals, func(s string) bool { return s != "" }) {
			t.Errorf("%s by the operator is admitted", operation)
		}
	}
}
