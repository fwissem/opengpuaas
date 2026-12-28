package operator

import (
	"os"
	"path/filepath"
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
	r, err := Render(FromSpec(optionOn(customSpec()), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]rbacv1.PolicyRule{}
	for _, u := range append(r[PartRBAC], r[PartOpenShiftAI]...) {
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
	// The check is not vacuous: without the verb * on gpureservations,
	// opengpuaas-admin is not covered.
	var without []rbacv1.PolicyRule
	for _, r := range rules {
		if !slices.Contains(r.Resources, "gpureservations") {
			without = append(without, r)
		}
	}
	if missing := Uncovered(without, grantedRules(t)["ClusterRole/opengpuaas-admin"]); !slices.Contains(missing, "* opengpuaas.io/gpureservations ") {
		t.Errorf("opengpuaas-admin covered without the gpureservations rule: %v", missing)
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
		{all, atom{group: "oauth.openshift.io", resource: "oauthaccesstokens", verb: "get"}, true},  // the portal's
		{all, atom{group: opengpuaasGroup, resource: "gpureservations/status", verb: "list"}, true}, // opengpuaas-admin's
		{all, atom{group: "coordination.k8s.io", resource: "leases", verb: "update"}, true},         // leader election
		// Decision 35: the labeler role (a scope target) grants it, so the
		// operator holds it to render that role; the write protection still
		// admits the operator only for its status and finalizer.
		{all, atom{group: opengpuaasGroup, resource: "opengpuaas", name: "cluster", verb: "patch"}, true},
		{all, atom{group: opengpuaasGroup, resource: "opengpuaas", name: "other", verb: "patch"}, false},
		{all, atom{group: opengpuaasGroup, resource: "opengpuaas/status", name: "cluster", verb: "patch"}, false},
		{all, atom{group: opengpuaasGroup, resource: "opengpuaas/finalizers", name: "cluster", verb: "update"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", verb: "update"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", name: ParamsPolicy, verb: "update"}, true},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", name: WriteProtectionPolicy, verb: "delete"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicybindings", name: WriteProtectionPolicy, verb: "patch"}, true},
		{all, atom{group: "config.openshift.io", resource: "ingresses", name: IngressConfigName, verb: "get"}, true},
		// The operator judges the GPUPoolClasses and puts its finalizer on
		// them (TestOperatorPatchesOnlyItsFinalizer); nothing more.
		{all, atom{group: opengpuaasGroup, resource: "gpupoolclasses", verb: "patch"}, true},
		{all, atom{group: opengpuaasGroup, resource: "gpupoolclasses", verb: "create"}, false},
		{all, atom{group: opengpuaasGroup, resource: "gpupoolclasses", verb: "delete"}, false},
		{all, atom{group: opengpuaasGroup, resource: "gpupoolclasses", verb: "update"}, false},
		{all, atom{group: opengpuaasGroup, resource: "gpupoolclasses/status", verb: "update"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", name: PoolClassProtectionPolicy, verb: "delete"}, false},
		{all, atom{group: "resource.k8s.io", resource: "deviceclasses", verb: "delete"}, true},
		{all, atom{group: "resource.k8s.io", resource: "deviceclasses", verb: "patch"}, false},
		{all, atom{group: "resource.k8s.io", resource: "deviceclasses", verb: "update"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies", name: DeviceClassProtectionPolicy, verb: "delete"}, false},
		{all, atom{group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicybindings", name: DeviceClassProtectionPolicy, verb: "delete"}, false},
	} {
		held := slices.ContainsFunc(a.rules, func(r rbacv1.PolicyRule) bool { return covers(r, a.atom) })
		if held != a.held {
			t.Errorf("%s %s/%s %s: held %v, want %v", a.atom.verb, a.atom.group, a.atom.resource, a.atom.name, held, a.held)
		}
	}
}

// TestOperatorRulesAreNarrow pins what the operator may not hold: no
// wildcard but the verb * on gpureservations, no escalate, bind or
// impersonate, no read of a Secret but the OAuth client's (by name), no CRD rights (OLM owns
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
		if slices.Contains(r.Verbs, "*") && !slices.Equal(r.Resources, []string{"gpureservations"}) {
			t.Errorf("verb * outside gpureservations: %+v", r)
		}
		for _, v := range []string{"escalate", "bind", "impersonate", "deletecollection"} {
			if slices.Contains(r.Verbs, v) {
				t.Errorf("verb %s in %+v", v, r)
			}
		}
		if slices.Contains(r.APIGroups, "apiextensions.k8s.io") {
			t.Errorf("CRD rights in %+v", r)
		}
		// Secrets: get on the OAuth client Secret by name; create, which RBAC
		// cannot narrow, and delete by name of the scraper's token Secret
		// (decision 84), never read.
		if slices.Contains(r.Resources, "secrets") {
			getOAuth := slices.Equal(r.Verbs, []string{"get"}) && slices.Equal(r.ResourceNames, []string{DefaultOAuthClientSecret})
			create := slices.Equal(r.Verbs, []string{"create"}) && len(r.ResourceNames) == 0
			deleteToken := slices.Equal(r.Verbs, []string{"delete"}) && slices.Equal(r.ResourceNames, []string{MetricsScraperSecret})
			if !slices.Equal(r.Resources, []string{"secrets"}) || !(getOAuth || create || deleteToken) {
				t.Errorf("Secrets rule %+v, want get on %s, create, or delete on %s only", r, DefaultOAuthClientSecret, MetricsScraperSecret)
			}
		}
		for _, v := range r.Verbs {
			// routes/custom-host: OpenShift's check when a Route sets its
			// host, which is not documented to carry the Route's name.
			// gpupoolclasses: the administrators choose the
			// names; gpupoolclass-write-protection narrows the write.
			// deviceclasses: likewise; managed-deviceclass-protection.
			if (v == "delete" || v == "patch" || v == "update") && len(r.ResourceNames) == 0 && !grantedVerb(r) &&
				!slices.Equal(r.Resources, []string{"routes/custom-host"}) && !(v == "patch" && slices.Equal(r.Resources, []string{"gpupoolclasses"})) &&
				!(v == "delete" && slices.Equal(r.Resources, []string{"deviceclasses"})) {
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
		case "gpureservations", "gpureservations/status", "resourceclaims", "resourceclaims/status", "resourceclaims/binding",
			"gpureservations/finalizers", "gpupools", "gpupools/status", "gpunodelayouts/status", "gpupoolclasses/status", "gputeams", "gputeams/status", "pods", "namespaces", "events", "leases",
			"gpuusagerecords", "gpuusagehistories", "gpupoolhistories",
			// The controller's GPU stack switch (decision 90).
			"nodes",
			// The controller's hardware profiles (decision 102).
			"hardwareprofiles":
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
	policies := strs("allocation-pod-write-protection", "chosen-node-claims", "claim-label-protection", "controller-restrictions-assignments", "controller-restrictions-claims", "controller-restrictions-pods",
		"controller-restrictions-profiles", "controller-restrictions-quotas", "gpu-claim-template-write-protection", "gpu-claim-write-protection", "gpu-extended-resource-protection", "gpu-stack-node-writes", "gpunodelayout-write-protection", "gpupool-write-protection", "gpureservation-ended-claim", "gpureservation-orphan-delete", "gpureservation-policy", "gpureservation-pool-policy", "gpureservation-static-policy", "gpureservation-team-policy", "gputeam-write-protection",
		"gpuusagehistory-write-protection", "gpuusagerecord-write-protection", "managed-label-protection", "managed-node-delete-protection", "namespace-label-fence", "openshift-ai-llm-services", "openshift-ai-model-servers", "openshift-ai-workbenches", "pod-access-protection", "policy-params-protection",
		"unmanaged-node-claims")
	// The bindings: one per policy, and the second of gpureservation-policy (decision 79).
	bindings := append(slices.Clone(policies), "gpureservation-policy-updates")
	slices.Sort(bindings)
	want := []rbacv1.PolicyRule{
		rule("opengpuaas.io", strs("opengpuaas"), strs("list", "watch")),
		rule("opengpuaas.io", strs("opengpuaas"), strs("get", "update"), "cluster"),
		rule("opengpuaas.io", strs("opengpuaas/status"), strs("update"), "cluster"),
		rule("", strs("namespaces", "serviceaccounts", "services", "configmaps"), strs("create")),
		rule("", strs("namespaces"), strs("delete"), "opengpuaas"),
		rule("", strs("namespaces"), strs("patch")),
		rule("", strs("serviceaccounts"), strs("get", "patch"), "opengpuaas-controller", "opengpuaas-metrics-scraper", "opengpuaas-openshift-ai", "opengpuaas-portal", "opengpuaas-proxy"),
		// Decision 84: the user workload monitoring mode and its switch.
		rule("", strs("secrets"), strs("create")),
		rule("", strs("secrets"), strs("delete"), "opengpuaas-metrics-scraper-token"),
		rule("", strs("serviceaccounts"), strs("delete"), "opengpuaas-metrics-scraper"),
		rule("rbac.authorization.k8s.io", strs("roles", "rolebindings"), strs("delete"), "prometheus-k8s"),
		rule("", strs("services"), strs("patch"), "opengpuaas", "opengpuaas-controller-metrics", "opengpuaas-openshift-ai", "opengpuaas-portal", "opengpuaas-portal-metrics"),
		rule("", strs("configmaps"), strs("patch"), "opengpuaas-policy-params", "opengpuaas-portal-config"),
		rule("", strs("configmaps"), strs("get")),
		rule("", strs("secrets"), strs("get"), "opengpuaas-portal-oauth-client"),
		rule("rbac.authorization.k8s.io", strs("rolebindings"), strs("list")),
		rule("", strs("replicationcontrollers"), strs("list")),
		rule("apps", strs("deployments", "replicasets", "statefulsets", "daemonsets"), strs("list")),
		rule("batch", strs("jobs", "cronjobs"), strs("list")),
		rule("apps.openshift.io", strs("deploymentconfigs"), strs("list")),
		rule("operator.openshift.io", strs("ingresscontrollers"), strs("get")),
		rule("authorization.k8s.io", strs("selfsubjectaccessreviews"), strs("create")),
		rule("config.openshift.io", strs("ingresses"), strs("get"), "cluster"),
		rule("apps", strs("deployments"), strs("create")),
		rule("apps", strs("deployments"), strs("get", "patch"), "opengpuaas-controller", "opengpuaas-openshift-ai", "opengpuaas-portal", "opengpuaas-proxy"),
		rule("networking.k8s.io", strs("networkpolicies"), strs("create")),
		rule("networking.k8s.io", strs("networkpolicies"), strs("patch"), "opengpuaas-controller-metrics", "opengpuaas-default-deny", "opengpuaas-openshift-ai", "opengpuaas-openshift-ai-metrics", "opengpuaas-portal", "opengpuaas-portal-metrics", "opengpuaas-proxy"),
		rule("monitoring.coreos.com", strs("servicemonitors"), strs("create")),
		rule("monitoring.coreos.com", strs("servicemonitors"), strs("patch"), "opengpuaas-controller", "opengpuaas-openshift-ai", "opengpuaas-portal"),
		rule("route.openshift.io", strs("routes"), strs("create")),
		rule("route.openshift.io", strs("routes"), strs("get", "patch"), "opengpuaas"),
		rule("route.openshift.io", strs("routes/custom-host"), strs("create", "update")),
		rule("rbac.authorization.k8s.io", strs("roles", "rolebindings", "clusterroles", "clusterrolebindings"), strs("create")),
		rule("rbac.authorization.k8s.io", strs("roles"), strs("patch"), "opengpuaas-controller-billing", "opengpuaas-controller-leader-election", "opengpuaas-controller-policy-params", "opengpuaas-portal-billing", "opengpuaas-portal-params", "prometheus-k8s"),
		rule("rbac.authorization.k8s.io", strs("rolebindings"), strs("patch"), "opengpuaas-controller-billing", "opengpuaas-controller-leader-election", "opengpuaas-controller-policy-params", "opengpuaas-portal-billing", "opengpuaas-portal-params", "prometheus-k8s"),
		rule("rbac.authorization.k8s.io", strs("clusterroles"), strs("get", "patch", "delete"), "opengpuaas-admin", "opengpuaas-controller", "opengpuaas-controller-openshift-ai", "opengpuaas-gpureservations-edit", "opengpuaas-gpureservations-view", "opengpuaas-metrics-reader", "opengpuaas-namespace-labeler", "opengpuaas-openshift-ai", "opengpuaas-portal"),
		rule("rbac.authorization.k8s.io", strs("clusterrolebindings"), strs("get", "patch", "delete"), "opengpuaas-admins", "opengpuaas-controller", "opengpuaas-controller-openshift-ai", "opengpuaas-metrics-reader", "opengpuaas-openshift-ai", "opengpuaas-portal"),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("create")),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("get", "patch", "delete"), policies...),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicybindings"), strs("get", "patch", "delete"), bindings...),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("update"), "gpureservation-policy"),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), "opengpuaas-write-protection"),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("patch"), "operator-restrictions-secrets"),
		// Decision 115: the guard of the GPUPoolClasses, and the finalizer.
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), "gpupoolclass-write-protection"),
		rule("opengpuaas.io", strs("gpupoolclasses"), strs("patch")),
		// Part 4c: the DeviceClass of a managed pool, and the policy that holds
		// the operator to those.
		rule("resource.k8s.io", strs("deviceclasses"), strs("create", "delete")),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), "managed-deviceclass-protection"),
		// Decision 123: the role that limits a portal token, its bindings, and
		// the guard against them.
		rule("rbac.authorization.k8s.io", strs("clusterroles"), strs("get"), "opengpuaas-pool-editor"),
		rule("rbac.authorization.k8s.io", strs("clusterrolebindings"), strs("list")),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), "pool-editor-binding-guard"),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "delete"), "portal-namespace-protection", "portal-quota-protection"),
		rule("oauth.openshift.io", strs("oauthclients"), strs("create")),
		rule("oauth.openshift.io", strs("oauthclients"), strs("get", "patch", "delete"), "opengpuaas"),
		// Decision 101: the OpenShift AI option.
		rule("admissionregistration.k8s.io", strs("mutatingwebhookconfigurations"), strs("create")),
		rule("admissionregistration.k8s.io", strs("mutatingwebhookconfigurations"), strs("get", "patch", "delete"), "opengpuaas-openshift-ai"),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), "operator-restrictions-webhook"),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("get", "patch", "delete"), "controller-restrictions-profiles-typecheck", "openshift-ai-llm-services-typecheck", "openshift-ai-model-servers-typecheck", "openshift-ai-workbenches-typecheck"),
		rule("datasciencecluster.opendatahub.io", strs("datascienceclusters"), strs("list")),
		rule("", strs("serviceaccounts", "services"), strs("delete"), "opengpuaas-openshift-ai"),
		rule("apps", strs("deployments"), strs("delete"), "opengpuaas-openshift-ai"),
		rule("networking.k8s.io", strs("networkpolicies"), strs("get", "delete"), "opengpuaas-openshift-ai", "opengpuaas-openshift-ai-metrics"),
		rule("monitoring.coreos.com", strs("servicemonitors"), strs("get", "delete"), "opengpuaas-openshift-ai"),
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

// TestGPUPoolRights pins who may do what with GPUPool (docs/architecture.md,
// steps 4 and 6): the controller creates the objects and writes their status,
// never their spec; the portal writes the spec (update, never patch) after a fresh
// administrator check and never creates, deletes or writes the status; the
// administrators' role only reads; and the operator may get any GPUPool,
// which the API server asks of whoever writes a policy that reads them. It
// holds the union of the roles it renders, so it also holds update and patch.
func TestGPUPoolRights(t *testing.T) {
	roles := grantedRules(t)
	holds := func(rules []rbacv1.PolicyRule, res, verb string) bool {
		return slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool {
			return covers(r, atom{group: opengpuaasGroup, resource: res, verb: verb})
		})
	}
	for _, c := range []struct {
		role, resource, verb string
		want                 bool
	}{
		{"opengpuaas-controller", "gpupools", "create", true},
		{"opengpuaas-controller", "gpupools", "get", true},
		{"opengpuaas-controller", "gpupools", "list", true},
		{"opengpuaas-controller", "gpupools", "watch", true},
		{"opengpuaas-controller", "gpupools", "update", false},
		{"opengpuaas-controller", "gpupools", "patch", false},
		{"opengpuaas-controller", "gpupools", "delete", false},
		{"opengpuaas-controller", "gpupools/status", "update", true},
		{"opengpuaas-controller", "gpupools/status", "patch", true},
		{"opengpuaas-portal", "gpupools", "get", true},
		{"opengpuaas-portal", "gpupools", "list", true},
		{"opengpuaas-portal", "gpupools", "watch", true},
		{"opengpuaas-portal", "gpupools", "create", false},
		{"opengpuaas-portal", "gpupools", "update", true},
		{"opengpuaas-portal", "gpupools", "patch", false},
		{"opengpuaas-portal", "gpupools", "delete", false},
		{"opengpuaas-portal", "gpupools", "deletecollection", false},
		{"opengpuaas-portal", "gpupools/status", "update", false},
		{"opengpuaas-portal", "gpupools/status", "patch", false},
		{"opengpuaas-admin", "gpupools", "get", true},
		{"opengpuaas-admin", "gpupools", "list", true},
		{"opengpuaas-admin", "gpupools", "watch", true},
		{"opengpuaas-admin", "gpupools", "update", false},
		{"opengpuaas-admin", "gpupools", "patch", false},
		{"opengpuaas-admin", "gpupools", "create", false},
		{"opengpuaas-admin", "gpupools", "delete", false},
	} {
		rules, ok := roles["ClusterRole/"+c.role]
		if !ok {
			t.Fatalf("no ClusterRole %s in the render", c.role)
		}
		if got := holds(rules, c.resource, c.verb); got != c.want {
			t.Errorf("%s: %s %s held %v, want %v", c.role, c.verb, c.resource, got, c.want)
		}
	}
	all, err := OperatorRules()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"get", "list", "watch", "create"} {
		if !holds(all, "gpupools", v) {
			t.Errorf("the operator lacks %s on gpupools", v)
		}
	}
	for _, v := range []string{"update", "patch"} {
		if !holds(all, "gpupools/status", v) {
			t.Errorf("the operator lacks %s on gpupools/status", v)
		}
	}
	// The union: the portal's role grants update, so the operator must hold it; nobody grants patch or delete.
	if !holds(all, "gpupools", "update") {
		t.Error("the operator lacks update on gpupools, which the portal's role grants")
	}
	for _, v := range []string{"patch", "delete"} {
		if holds(all, "gpupools", v) {
			t.Errorf("the operator holds %s on gpupools", v)
		}
	}
	// A named rule would not do: the API server checks get on every object.
	if !slices.ContainsFunc(all, func(r rbacv1.PolicyRule) bool {
		return len(r.ResourceNames) == 0 && slices.Contains(r.Resources, "gpupools") && slices.Contains(r.Verbs, "get")
	}) {
		t.Error("the operator has no unnamed get on gpupools")
	}
}

// TestGPUTeamRights pins who may do what with GPUTeam (docs/architecture.md,
// step 6): the controller writes only the status; the portal creates the
// object on an administrator's first save and updates its spec, and never
// deletes it or writes its status; the administrators' role only reads. The
// operator holds the union.
func TestGPUTeamRights(t *testing.T) {
	roles := grantedRules(t)
	holds := func(rules []rbacv1.PolicyRule, res, verb string) bool {
		return slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool {
			return covers(r, atom{group: opengpuaasGroup, resource: res, verb: verb})
		})
	}
	for _, c := range []struct {
		role, resource, verb string
		want                 bool
	}{
		{"opengpuaas-portal", "gputeams", "get", true},
		{"opengpuaas-portal", "gputeams", "list", true},
		{"opengpuaas-portal", "gputeams", "watch", true},
		{"opengpuaas-portal", "gputeams", "create", true},
		{"opengpuaas-portal", "gputeams", "update", true},
		{"opengpuaas-portal", "gputeams", "patch", false},
		{"opengpuaas-portal", "gputeams", "delete", false},
		{"opengpuaas-portal", "gputeams", "deletecollection", false},
		{"opengpuaas-portal", "gputeams/status", "update", false},
		{"opengpuaas-portal", "gputeams/status", "patch", false},
		{"opengpuaas-controller", "gputeams", "create", false},
		{"opengpuaas-controller", "gputeams", "update", false},
		{"opengpuaas-controller", "gputeams/status", "update", true},
		{"opengpuaas-admin", "gputeams", "get", true},
		{"opengpuaas-admin", "gputeams", "create", false},
		{"opengpuaas-admin", "gputeams", "update", false},
		{"opengpuaas-admin", "gputeams", "patch", false},
		{"opengpuaas-admin", "gputeams", "delete", false},
	} {
		rules, ok := roles["ClusterRole/"+c.role]
		if !ok {
			t.Fatalf("no ClusterRole %s in the render", c.role)
		}
		if got := holds(rules, c.resource, c.verb); got != c.want {
			t.Errorf("%s: %s %s held %v, want %v", c.role, c.verb, c.resource, got, c.want)
		}
	}
	all, err := OperatorRules()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"get", "list", "watch", "create", "update"} {
		if !holds(all, "gputeams", v) {
			t.Errorf("the operator lacks %s on gputeams", v)
		}
	}
	for _, v := range []string{"patch", "delete"} {
		if holds(all, "gputeams", v) {
			t.Errorf("the operator holds %s on gputeams", v)
		}
	}
}

// TestResourceQuotaRights: the controller's ClusterRole alone names
// resourcequotas, with create (which RBAC cannot narrow by name; the policy
// controller-restrictions-quotas does) and every other verb on the
// reservation quota only (decision 70); the portal writes no quota (step
// 6c), and the operator holds the two rules only to grant them.
func TestResourceQuotaRights(t *testing.T) {
	rules, err := OperatorRules()
	if err != nil {
		t.Fatal(err)
	}
	want := []rbacv1.PolicyRule{
		rule("", strs("resourcequotas"), strs("create")),
		rule("", strs("resourcequotas"), strs("get", "list", "watch", "update", "delete"), "opengpuaas-reservations"),
	}
	all := map[string][]rbacv1.PolicyRule{"operator": rules}
	for name, r := range grantedRules(t) {
		all[name] = r
	}
	for role, rs := range all {
		var got []rbacv1.PolicyRule
		for _, r := range rs {
			if slices.Contains(r.Resources, "resourcequotas") {
				got = append(got, rbacv1.PolicyRule{APIGroups: r.APIGroups, Resources: r.Resources, Verbs: r.Verbs, ResourceNames: r.ResourceNames})
			}
		}
		switch role {
		case "operator", "ClusterRole/opengpuaas-controller":
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s has %+v on resourcequotas, want %+v", role, got, want)
			}
		default:
			if len(got) > 0 {
				t.Errorf("%s has %+v on resourcequotas", role, got)
			}
		}
	}
}

// TestGPUPoolClassRights: the controller reads the GPUPoolClasses and patches
// their status, where the policy leaves it the allocation only; the portal
// reads one by name; no other role names them, so no user learns from one the
// nodes of a pool or what the operator says. The operator holds the union
// without a name, as the API server lets it give only what it holds.
func TestGPUPoolClassRights(t *testing.T) {
	const kind, status = "gpupoolclasses", "gpupoolclasses/status"
	rules, err := OperatorRules()
	if err != nil {
		t.Fatal(err)
	}
	all := map[string][]rbacv1.PolicyRule{"operator": rules}
	for name, r := range grantedRules(t) {
		all[name] = r
	}
	want := map[string][]string{
		"operator":                          {"get " + kind, "list " + kind, "patch " + kind, "patch " + status, "watch " + kind},
		"ClusterRole/opengpuaas-controller": {"get " + kind, "list " + kind, "patch " + status, "watch " + kind},
		"ClusterRole/opengpuaas-portal":     {"get " + kind},
	}
	for role, rs := range all {
		var got []string
		for _, r := range rs {
			for _, a := range atoms(r) {
				if a.group == opengpuaasGroup && strings.HasPrefix(a.resource, kind) || a.resource == "*" {
					got = append(got, strings.TrimSpace(a.verb+" "+a.resource+" "+a.name))
				}
			}
		}
		slices.Sort(got)
		if got = slices.Compact(got); !slices.Equal(got, want[role]) {
			t.Errorf("%s has %q on the GPUPoolClasses, want %q", role, got, want[role])
		}
	}
}

// TestRenderHasNoPortalQuotaProtection: the fence of the portal's quota writes
// is no longer rendered, and is among the policies an upgrade deletes.
func TestRenderHasNoPortalQuotaProtection(t *testing.T) {
	r, err := Render(FromSpec(customSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	for part, objs := range r {
		for _, u := range objs {
			if strings.HasPrefix(u.GetName(), "portal-quota-protection") {
				t.Errorf("%s %s is still rendered (part %v)", u.GetKind(), u.GetName(), part)
			}
		}
	}
	if !slices.Contains(obsoletePolicies, "portal-quota-protection") {
		t.Errorf("obsoletePolicies %v lacks portal-quota-protection", obsoletePolicies)
	}
}

// TestInstallScriptDeletesTheObsoletePolicies: scripts/install.sh loops over
// exactly the obsolete policies the operator prunes and, on an upgrade, deletes
// the binding and the policy of each.
func TestInstallScriptDeletesTheObsoletePolicies(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "scripts", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	want := "for obsolete in " + strings.Join(obsoletePolicies, " ") + "; do"
	if !strings.Contains(script, want) {
		t.Errorf("install.sh lacks %q", want)
	}
	for _, kind := range []string{"validatingadmissionpolicybinding", "validatingadmissionpolicy"} {
		if cmd := "oc delete " + kind + ` "$obsolete" --ignore-not-found`; !strings.Contains(script, cmd) {
			t.Errorf("install.sh lacks %q", cmd)
		}
	}
}
