package operator

import (
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

// The sole runtime additions are the controller's reads and status updates.
func TestGPUNodeLayoutRights(t *testing.T) {
	roles := grantedRules(t)
	for _, role := range []string{"opengpuaas-controller", "opengpuaas-portal", "opengpuaas-admin"} {
		rules, ok := roles["ClusterRole/"+role]
		if !ok {
			t.Fatalf("missing role %s", role)
		}
		for _, resource := range []string{"gpunodelayouts", "gpunodelayouts/status"} {
			for _, verb := range []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"} {
				want := role == "opengpuaas-controller" && (resource == "gpunodelayouts" && slices.Contains([]string{"get", "list", "watch"}, verb) || resource == "gpunodelayouts/status" && slices.Contains([]string{"update", "patch"}, verb))
				got := slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool {
					return covers(r, atom{group: opengpuaasGroup, resource: resource, verb: verb})
				})
				if got != want {
					t.Errorf("%s %s %s allowed %v want %v", role, verb, resource, got, want)
				}
			}
		}
	}
}
