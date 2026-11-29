package operator

import (
	"reflect"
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

// TestOwnRulesGolden pins OwnRules: a right added to the operator, or
// widened, fails here and must be reviewed (and the list updated) on
// purpose. The names are written out, not taken from the render.
func TestOwnRulesGolden(t *testing.T) {
	policies := strs("allocation-pod-write-protection", "controller-restrictions-assignments", "controller-restrictions-claims", "controller-restrictions-pods",
		"gpu-claim-template-write-protection", "gpu-claim-write-protection", "gpu-extended-resource-protection", "gpuassignment-policy",
		"pod-access-protection", "policy-params-protection", "portal-namespace-protection", "portal-quota-protection")
	want := []rbacv1.PolicyRule{
		rule("gaas.dra-gpu-portal.io", strs("dragpuportals"), strs("list", "watch")),
		rule("gaas.dra-gpu-portal.io", strs("dragpuportals"), strs("get", "update"), "cluster"),
		rule("gaas.dra-gpu-portal.io", strs("dragpuportals/status"), strs("update"), "cluster"),
		rule("", strs("namespaces", "serviceaccounts", "services", "configmaps"), strs("create")),
		rule("", strs("namespaces"), strs("delete"), "dra-gpu-portal"),
		rule("", strs("serviceaccounts"), strs("get", "patch"), "dra-gpu-portal-controller", "dra-gpu-portal-portal", "dra-gpu-portal-proxy"),
		rule("", strs("services"), strs("patch"), "dra-gpu-portal", "dra-gpu-portal-controller-metrics", "dra-gpu-portal-portal", "dra-gpu-portal-portal-metrics"),
		rule("", strs("configmaps"), strs("patch"), "dra-gpu-portal-portal-config"),
		rule("", strs("configmaps"), strs("get")),
		rule("", strs("secrets"), strs("get"), "dra-gpu-portal-portal-oauth-client"),
		rule("rbac.authorization.k8s.io", strs("rolebindings"), strs("list")),
		rule("", strs("replicationcontrollers"), strs("list")),
		rule("apps", strs("deployments", "replicasets", "statefulsets", "daemonsets"), strs("list")),
		rule("batch", strs("jobs", "cronjobs"), strs("list")),
		rule("apps.openshift.io", strs("deploymentconfigs"), strs("list")),
		rule("operator.openshift.io", strs("ingresscontrollers"), strs("get")),
		rule("authorization.k8s.io", strs("selfsubjectaccessreviews"), strs("create")),
		rule("config.openshift.io", strs("ingresses"), strs("get"), "cluster"),
		rule("apps", strs("deployments"), strs("create")),
		rule("apps", strs("deployments"), strs("get", "patch"), "dra-gpu-portal-controller", "dra-gpu-portal-portal", "dra-gpu-portal-proxy"),
		rule("networking.k8s.io", strs("networkpolicies"), strs("create")),
		rule("networking.k8s.io", strs("networkpolicies"), strs("patch"), "dra-gpu-portal-controller-metrics", "dra-gpu-portal-default-deny", "dra-gpu-portal-portal", "dra-gpu-portal-portal-metrics", "dra-gpu-portal-proxy"),
		rule("monitoring.coreos.com", strs("servicemonitors"), strs("create")),
		rule("monitoring.coreos.com", strs("servicemonitors"), strs("patch"), "dra-gpu-portal-controller", "dra-gpu-portal-portal"),
		rule("route.openshift.io", strs("routes"), strs("create")),
		rule("route.openshift.io", strs("routes"), strs("get", "patch"), "dra-gpu-portal"),
		rule("route.openshift.io", strs("routes/custom-host"), strs("create", "update")),
		rule("rbac.authorization.k8s.io", strs("roles", "rolebindings", "clusterroles", "clusterrolebindings"), strs("create")),
		rule("rbac.authorization.k8s.io", strs("roles"), strs("patch"), "dra-gpu-portal-controller-leader-election", "dra-gpu-portal-controller-policy-params", "dra-gpu-portal-portal-params", "prometheus-k8s"),
		rule("rbac.authorization.k8s.io", strs("rolebindings"), strs("patch"), "dra-gpu-portal-controller-leader-election", "dra-gpu-portal-controller-policy-params", "dra-gpu-portal-portal-params", "prometheus-k8s"),
		rule("rbac.authorization.k8s.io", strs("clusterroles"), strs("get", "patch", "delete"), "dra-gpu-portal-controller", "dra-gpu-portal-gpuassignments-edit", "dra-gpu-portal-gpuassignments-view", "dra-gpu-portal-metrics-reader", "dra-gpu-portal-portal", "gaas-admin"),
		rule("rbac.authorization.k8s.io", strs("clusterrolebindings"), strs("get", "patch", "delete"), "dra-gpu-portal-admins", "dra-gpu-portal-controller", "dra-gpu-portal-metrics-reader", "dra-gpu-portal-portal"),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("create")),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("get", "patch", "delete"), policies...),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicybindings"), strs("get", "patch", "delete"), policies...),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("update"), "gpuassignment-policy"),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), "dragpuportal-write-protection"),
		rule("oauth.openshift.io", strs("oauthclients"), strs("create")),
		rule("oauth.openshift.io", strs("oauthclients"), strs("get", "patch", "delete"), "dra-gpu-portal"),
	}
	got, err := OwnRules()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Errorf("OwnRules has %d rules, the golden list %d", len(got), len(want))
	}
	for i := range min(len(got), len(want)) {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("OwnRules[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	for i := len(want); i < len(got); i++ {
		t.Errorf("OwnRules[%d] = %+v is not in the golden list", i, got[i])
	}
	if ns := OperatorNamespaceRules(); !reflect.DeepEqual(ns, []rbacv1.PolicyRule{rule("", strs("serviceaccounts"), strs("get"), OperatorServiceAccountName)}) {
		t.Errorf("OperatorNamespaceRules = %+v", ns)
	}
}
