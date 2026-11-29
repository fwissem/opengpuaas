package operator

import (
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
)

// grantedRules returns the rules of every ClusterRole and Role the operator
// creates.
func grantedRules(t *testing.T) map[string][]rbacv1.PolicyRule {
	t.Helper()
	r, err := Render(FromSpec(customSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]rbacv1.PolicyRule{}
	for _, u := range r[PartRBAC] {
		switch u.GetKind() {
		case "ClusterRole":
			out["ClusterRole/"+u.GetName()] = decode[rbacv1.ClusterRole](t, u).Rules
		case "Role":
			out["Role/"+u.GetName()] = decode[rbacv1.Role](t, u).Rules
		}
	}
	if len(out) < 9 {
		t.Fatalf("found %d roles in the render", len(out))
	}
	return out
}

// TestOperatorHoldsEveryGrantedRight walks the ClusterRoles and Roles the
// operator renders and checks that the operator's own rules cover each of
// their rights: Kubernetes refuses to let it create a role holding a right
// it does not hold itself.
func TestOperatorHoldsEveryGrantedRight(t *testing.T) {
	rules, err := OperatorRules()
	if err != nil {
		t.Fatal(err)
	}
	for role, granted := range grantedRules(t) {
		if missing := Uncovered(rules, granted); len(missing) > 0 {
			t.Errorf("%s grants rights the operator does not hold: %s", role, strings.Join(missing, "; "))
		}
	}
	// The check is not vacuous: without the verb * on gpuassignments,
	// gaas-admin is not covered.
	var without []rbacv1.PolicyRule
	for _, r := range rules {
		if !slices.Contains(r.Resources, "gpuassignments") {
			without = append(without, r)
		}
	}
	if missing := Uncovered(without, grantedRules(t)["ClusterRole/gaas-admin"]); !slices.Contains(missing, "* gaas.dra-gpu-portal.io/gpuassignments ") {
		t.Errorf("gaas-admin covered without the gpuassignments rule: %v", missing)
	}
}

// TestOperatorRulesAreNarrow pins what the operator may not hold: no
// wildcard but the verb * on gpuassignments, no escalate, bind or
// impersonate, Secrets only by name and only get, no CRD rights (OLM owns
// the CRDs), no deletecollection.
func TestOperatorRulesAreNarrow(t *testing.T) {
	rules, err := OperatorRules()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		for _, list := range [][]string{r.APIGroups, r.Resources, r.ResourceNames, r.NonResourceURLs} {
			if slices.Contains(list, "*") {
				t.Errorf("wildcard in %+v", r)
			}
		}
		if slices.Contains(r.Verbs, "*") && !slices.Equal(r.Resources, []string{"gpuassignments"}) {
			t.Errorf("verb * outside gpuassignments: %+v", r)
		}
		for _, v := range []string{"escalate", "bind", "impersonate", "deletecollection"} {
			if slices.Contains(r.Verbs, v) {
				t.Errorf("verb %s in %+v", v, r)
			}
		}
		if slices.Contains(r.APIGroups, "apiextensions.k8s.io") {
			t.Errorf("CRD rights in %+v", r)
		}
		if slices.Contains(r.Resources, "secrets") {
			if !slices.Equal(r.Verbs, []string{"get"}) || !slices.Equal(r.ResourceNames, []string{DefaultOAuthClientSecret}) {
				t.Errorf("Secrets rule %+v, want get on %s only", r, DefaultOAuthClientSecret)
			}
		}
		for _, v := range r.Verbs {
			if (v == "delete" || v == "patch") && len(r.ResourceNames) == 0 && !grantedVerb(r) {
				t.Errorf("%s without names on %v, not needed to grant a role", v, r.Resources)
			}
		}
	}
}

// grantedVerb tells whether an unnamed patch or delete rule is one the
// operator holds only because a role it creates grants it.
func grantedVerb(r rbacv1.PolicyRule) bool {
	for _, res := range r.Resources {
		switch res {
		case "gpuassignments", "gpuassignments/status", "resourceclaims", "resourceclaims/status", "resourceclaims/binding",
			"pods", "namespaces", "resourcequotas", "events", "validatingadmissionpolicies":
		default:
			return false
		}
	}
	return true
}
