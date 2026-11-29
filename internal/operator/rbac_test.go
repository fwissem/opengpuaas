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

// TestGrantedRulesAreGranted is the reverse of
// TestOperatorHoldsEveryGrantedRight: every right of GrantedRules is granted
// by a role the operator renders, so the operator holds no right "because
// it grants it" that nothing grants. Its other rights are OwnRules, each
// with the reason it is needed.
func TestGrantedRulesAreGranted(t *testing.T) {
	var rendered []rbacv1.PolicyRule
	for _, rules := range grantedRules(t) {
		rendered = append(rendered, rules...)
	}
	if missing := Uncovered(rendered, GrantedRules()); len(missing) > 0 {
		t.Errorf("GrantedRules holds rights no rendered role grants: %s", strings.Join(missing, "; "))
	}
	own, err := OwnRules()
	if err != nil {
		t.Fatal(err)
	}
	all, err := OperatorRules()
	if err != nil {
		t.Fatal(err)
	}
	if missing := Uncovered(append(rendered, own...), all); len(missing) > 0 {
		t.Errorf("rights neither granted by a rendered role nor listed in OwnRules: %s", strings.Join(missing, "; "))
	}
	// Rights the review asked about.
	for _, a := range []struct {
		rules []rbacv1.PolicyRule
		atom  atom
		held  bool
	}{
		{all, atom{group: "oauth.openshift.io", resource: "oauthaccesstokens", verb: "get"}, true}, // the portal's
		{all, atom{group: gaasGroup, resource: "gpuassignments/status", verb: "list"}, true},       // gaas-admin's
		{all, atom{group: "coordination.k8s.io", resource: "leases", verb: "update"}, true},        // leader election
		{all, atom{group: gaasGroup, resource: "dragpuportals", name: "cluster", verb: "patch"}, false},
		{all, atom{group: gaasGroup, resource: "dragpuportals/status", name: "cluster", verb: "patch"}, false},
		{all, atom{group: gaasGroup, resource: "dragpuportals/finalizers", name: "cluster", verb: "update"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", verb: "update"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", name: ParamsPolicy, verb: "update"}, true},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", name: WriteProtectionPolicy, verb: "delete"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicybindings", name: WriteProtectionPolicy, verb: "patch"}, true},
		{all, atom{group: "config.openshift.io", resource: "ingresses", name: IngressConfigName, verb: "get"}, true},
	} {
		held := slices.ContainsFunc(a.rules, func(r rbacv1.PolicyRule) bool { return covers(r, a.atom) })
		if held != a.held {
			t.Errorf("%s %s/%s %s: held %v, want %v", a.atom.verb, a.atom.group, a.atom.resource, a.atom.name, held, a.held)
		}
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
			// routes/custom-host: OpenShift's check when a Route sets its
			// host, which is not documented to carry the Route's name.
			if (v == "delete" || v == "patch" || v == "update") && len(r.ResourceNames) == 0 && !grantedVerb(r) && !slices.Equal(r.Resources, []string{"routes/custom-host"}) {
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
			"gpuassignments/finalizers", "pods", "namespaces", "resourcequotas", "events", "leases":
		default:
			return false
		}
	}
	return true
}
