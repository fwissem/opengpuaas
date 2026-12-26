package operator

import (
	"reflect"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/fwissem/opengpuaas/internal/poolguard"
)

// The controller reads the write protection of the GPUPoolClasses, by name, and
// has no other right on admission policies: it cannot list them, watch them, or
// write the one it relies on. Nobody else in the application has a right on it.
func TestControllerReadsThePoolProtectionOnly(t *testing.T) {
	if poolguard.Policy != PoolClassProtectionPolicy {
		t.Fatalf("the controller checks the policy %q, the operator writes %q", poolguard.Policy, PoolClassProtectionPolicy)
	}
	want := []rbacv1.PolicyRule{rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get"), poolguard.Policy)}
	for role, rules := range grantedRules(t) {
		got := slices.DeleteFunc(slices.Clone(rules), func(r rbacv1.PolicyRule) bool {
			return !slices.ContainsFunc(r.APIGroups, func(g string) bool { return g == "*" || g == "admissionregistration.k8s.io" })
		})
		switch {
		case role == "ClusterRole/opengpuaas-controller":
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s has the rights %+v on admission policies, want %+v", role, got, want)
			}
		case slices.ContainsFunc(got, func(r rbacv1.PolicyRule) bool {
			return len(r.ResourceNames) == 0 || slices.Contains(r.ResourceNames, poolguard.Policy)
		}):
			t.Errorf("%s has a right on %s: %+v", role, poolguard.Policy, got)
		}
	}
}
