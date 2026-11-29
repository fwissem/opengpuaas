package operator

import (
	"fmt"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// OperatorClusterRoleName is the ClusterRole the bundle's
// ClusterServiceVersion asks OLM to grant the operator.
const OperatorClusterRoleName = "dra-gpu-portal-operator"

// OperatorRules are the operator's rights, written into the
// ClusterServiceVersion as they are. Kubernetes lets the operator create a
// ClusterRole or Role only if it holds every right in it (RBAC escalation
// prevention; the operator has neither escalate nor bind), so the rules
// below are the union of what the application's roles grant
// (TestOperatorHoldsEveryGrantedRight) plus what the operator needs to
// create and remove the application.
//
// Create cannot be narrowed by name in RBAC; get, patch and delete are,
// where the names are fixed. The only wildcard is the verb * on
// gpuassignments, because the ClusterRole gaas-admin grants it.
func OperatorRules() ([]rbacv1.PolicyRule, error) {
	r, err := Render(FromSpec(baseSpec(), Images{}))
	if err != nil {
		return nil, err
	}
	names := func(kind string, extra ...string) []string {
		n := append(r.Names(kind), extra...)
		slices.Sort(n)
		return slices.Compact(n)
	}
	rule := func(group string, resources []string, verbs []string, resourceNames ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: resources, Verbs: verbs, ResourceNames: resourceNames}
	}
	res := func(r ...string) []string { return r }
	verbs := res
	const gaas = "gaas.dra-gpu-portal.io"

	rules := []rbacv1.PolicyRule{
		// The operator's own configuration.
		rule(gaas, res("dragpuportals"), verbs("list", "watch")),
		rule(gaas, res("dragpuportals"), verbs("get", "update", "patch"), v1alpha1.DRAGPUPortalName),
		rule(gaas, res("dragpuportals/status"), verbs("get", "update", "patch"), v1alpha1.DRAGPUPortalName),
		rule(gaas, res("dragpuportals/finalizers"), verbs("update"), v1alpha1.DRAGPUPortalName),

		// Held because the application's roles grant them. gaas-admin grants
		// the verb * on gpuassignments; the operator also lists them to
		// refuse an uninstall while any exists.
		rule(gaas, res("gpuassignments"), verbs("*")),
		rule(gaas, res("gpuassignments/status"), verbs("get", "list", "watch", "patch")),
		rule(gaas, res("gpuassignments/finalizers"), verbs("update")),
		rule(gaas, res("gpuassignments/admin"), verbs("administer")),
		rule("resource.k8s.io", res("resourceclaims"), verbs("get", "list", "watch", "create", "delete")),
		rule("resource.k8s.io", res("resourceclaims/status"), verbs("get", "patch")),
		rule("resource.k8s.io", res("resourceclaims/binding"), verbs("patch")),
		rule("resource.k8s.io", res("deviceclasses", "resourceslices"), verbs("get", "list", "watch")),
		rule("", res("pods"), verbs("get", "list", "watch", "create", "delete")),
		rule("", res("services", "endpoints"), verbs("get", "list", "watch")),
		rule("discovery.k8s.io", res("endpointslices"), verbs("get", "list", "watch")),
		rule("", res("namespaces"), verbs("get", "list", "watch", "patch")),
		rule("", res("resourcequotas"), verbs("get", "list", "watch", "create", "patch", "delete")),
		rule("", res("events"), verbs("list", "create", "patch")),
		rule("authentication.k8s.io", res("tokenreviews"), verbs("create")),
		rule("authorization.k8s.io", res("subjectaccessreviews"), verbs("create")),
		rule("oauth.openshift.io", res("oauthaccesstokens"), verbs("get")),
		rule("coordination.k8s.io", res("leases"), verbs("get", "create", "update")),
		{NonResourceURLs: []string{"/metrics"}, Verbs: []string{"get"}},

		// To create the application. Server-side apply needs create for a
		// new object and patch for an existing one.
		rule("", res("namespaces", "serviceaccounts", "services", "configmaps"), verbs("create")),
		rule("", res("namespaces"), verbs("delete"), DefaultNamespace),
		rule("", res("serviceaccounts"), verbs("get", "patch"), names("ServiceAccount")...),
		rule("", res("services"), verbs("patch"), names("Service")...),
		rule("", res("configmaps"), verbs("patch"), names("ConfigMap", PublicURLConfigMap)...),
		// A ValidatingAdmissionPolicy with a paramKind (gpuassignment-policy
		// reads ConfigMaps) may be written only by whoever may get every
		// object of that kind: the API server checks it, so this cannot be
		// narrowed by name or namespace.
		rule("", res("configmaps"), verbs("get")),
		// The OAuth client secret, copied into the OAuthClient (never the
		// session secret). Named, read without a cache: no list or watch.
		rule("", res("secrets"), verbs("get"), DefaultOAuthClientSecret),
		rule("apps", res("deployments"), verbs("create")),
		rule("apps", res("deployments"), verbs("get", "patch"), names("Deployment")...),
		rule("networking.k8s.io", res("networkpolicies"), verbs("create")),
		rule("networking.k8s.io", res("networkpolicies"), verbs("get", "patch"), names("NetworkPolicy")...),
		rule("monitoring.coreos.com", res("servicemonitors"), verbs("create")),
		rule("monitoring.coreos.com", res("servicemonitors"), verbs("get", "patch"), names("ServiceMonitor")...),
		rule("route.openshift.io", res("routes"), verbs("create")),
		rule("route.openshift.io", res("routes"), verbs("get", "patch"), names("Route")...),
		// Setting spec.host of a Route needs these on OpenShift.
		rule("route.openshift.io", res("routes/custom-host"), verbs("create", "update")),
		rule("rbac.authorization.k8s.io", res("roles", "rolebindings", "clusterroles", "clusterrolebindings"), verbs("create")),
		rule("rbac.authorization.k8s.io", res("roles"), verbs("get", "patch"), names("Role")...),
		rule("rbac.authorization.k8s.io", res("rolebindings"), verbs("get", "patch"), names("RoleBinding")...),
		rule("rbac.authorization.k8s.io", res("clusterroles"), verbs("get", "patch", "delete"), names("ClusterRole")...),
		rule("rbac.authorization.k8s.io", res("clusterrolebindings"), verbs("get", "patch", "delete"), names("ClusterRoleBinding", AdminsBinding)...),
		rule("admissionregistration.k8s.io", res("validatingadmissionpolicies", "validatingadmissionpolicybindings"), verbs("create")),
		rule("admissionregistration.k8s.io", res("validatingadmissionpolicies"), verbs("get", "patch", "delete"), names("ValidatingAdmissionPolicy")...),
		// policy-params-protection lets only those who may update every
		// policy change the parameter ConfigMap; the check names no policy,
		// so this right cannot be narrowed by name.
		rule("admissionregistration.k8s.io", res("validatingadmissionpolicies"), verbs("update")),
		rule("admissionregistration.k8s.io", res("validatingadmissionpolicybindings"), verbs("get", "patch", "delete"), names("ValidatingAdmissionPolicyBinding")...),
		rule("oauth.openshift.io", res("oauthclients"), verbs("create")),
		rule("oauth.openshift.io", res("oauthclients"), verbs("get", "patch", "delete"), names("OAuthClient")...),
	}
	return rules, nil
}

// baseSpec is the spec that renders deploy/base unchanged but for its images.
func baseSpec() v1alpha1.DRAGPUPortalSpec {
	return v1alpha1.DRAGPUPortalSpec{Pools: []string{"gpu-a.example.com", "gpu-b.example.com"}}
}

// atom is one right: a verb on a resource of a group, possibly of one name,
// or a verb on a non-resource URL.
type atom struct {
	group, resource, name, url, verb string
}

func atoms(r rbacv1.PolicyRule) []atom {
	var out []atom
	for _, v := range r.Verbs {
		for _, u := range r.NonResourceURLs {
			out = append(out, atom{url: u, verb: v})
		}
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				if len(r.ResourceNames) == 0 {
					out = append(out, atom{group: g, resource: res, verb: v})
				}
				for _, n := range r.ResourceNames {
					out = append(out, atom{group: g, resource: res, name: n, verb: v})
				}
			}
		}
	}
	return out
}

func has(list []string, v string) bool { return slices.Contains(list, v) || slices.Contains(list, "*") }

// covers tells whether a rule of the holder allows the right a, the way
// RBAC escalation prevention compares them: a rule restricted to names
// covers only rights restricted to one of those names.
func covers(r rbacv1.PolicyRule, a atom) bool {
	if !has(r.Verbs, a.verb) {
		return false
	}
	if a.url != "" {
		return has(r.NonResourceURLs, a.url)
	}
	if !has(r.APIGroups, a.group) || !has(r.Resources, a.resource) {
		return false
	}
	return len(r.ResourceNames) == 0 || (a.name != "" && slices.Contains(r.ResourceNames, a.name))
}

// Uncovered returns the rights of granted that no rule of holder allows.
func Uncovered(holder []rbacv1.PolicyRule, granted []rbacv1.PolicyRule) []string {
	var missing []string
	for _, g := range granted {
		for _, a := range atoms(g) {
			if !slices.ContainsFunc(holder, func(r rbacv1.PolicyRule) bool { return covers(r, a) }) {
				if a.url != "" {
					missing = append(missing, fmt.Sprintf("%s %s", a.verb, a.url))
				} else {
					missing = append(missing, fmt.Sprintf("%s %s/%s %s", a.verb, a.group, a.resource, a.name))
				}
			}
		}
	}
	return missing
}
