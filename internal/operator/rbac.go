package operator

import (
	"fmt"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
)

// OperatorClusterRoleName is the ClusterRole the bundle's
// ClusterServiceVersion asks OLM to grant the operator.
const OperatorClusterRoleName = "opengpuaas-operator"

// OperatorRules are the operator's rights, written into the
// ClusterServiceVersion as they are: GrantedRules followed by OwnRules.
// Kubernetes lets the operator create a ClusterRole or Role only if it holds
// every right in it (RBAC escalation prevention; the operator has neither
// escalate nor bind), so it holds the union of what the application's roles
// grant (TestOperatorHoldsEveryGrantedRight), and each of those rights is
// granted by a rendered role (TestGrantedRulesAreGranted); everything else
// is in OwnRules, each rule with the reason the operator needs it.
func OperatorRules() ([]rbacv1.PolicyRule, error) {
	own, err := OwnRules()
	if err != nil {
		return nil, err
	}
	return append(GrantedRules(), own...), nil
}

func rule(group string, resources []string, verbs []string, resourceNames ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: resources, Verbs: verbs, ResourceNames: resourceNames}
}

func strs(v ...string) []string { return v }

const opengpuaasGroup = "opengpuaas.io"

// GrantedRules are the rights the operator holds because the roles it
// renders grant them (the controller's and the portal's ClusterRoles,
// opengpuaas-admin, the aggregated edit and view roles, the metrics reader, and
// the Roles of the application namespace). Some also serve the operator
// itself, as noted.
func GrantedRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		// opengpuaas-admin grants the verb * on gpureservations, the only wildcard;
		// the operator also lists them to refuse an uninstall while any
		// exists.
		rule(opengpuaasGroup, strs("gpureservations"), strs("*")),
		// opengpuaas-admin: get, list, watch; the controller: get, patch.
		rule(opengpuaasGroup, strs("gpureservations/status"), strs("get", "list", "watch", "patch")),
		rule(opengpuaasGroup, strs("gpureservations/finalizers"), strs("update")),
		rule(opengpuaasGroup, strs("gpureservations/admin"), strs("administer")),
		// The controller creates GPUPools and writes their status, never
		// their spec; the portal writes their spec (update: the Pools
		// page) and never creates or deletes one: for a managed pool it
		// writes the GPUPoolClass, with the administrator's token.
		// opengpuaas-admin reads them.
		// get also serves a policy that reads GPUPools (paramKind): whoever
		// writes it must get every GPUPool, which the API server checks.
		rule(opengpuaasGroup, strs("gpupools"), strs("get", "list", "watch", "create", "update")),
		rule(opengpuaasGroup, strs("gpupools/status"), strs("update", "patch")),
		// The operator grants these rights only to the controller; admission fences status.
		rule(opengpuaasGroup, strs("gpunodelayouts"), strs("get", "list", "watch")),
		rule(opengpuaasGroup, strs("gpunodelayouts/status"), strs("update", "patch")),
		// The controller reads the pools the operator manages and patches
		// their status, where gpupoolclass-write-protection leaves it the
		// allocation only; the portal gets one by name. The operator reads
		// them too, and patches its own part of the status (decision 115).
		rule(opengpuaasGroup, strs("gpupoolclasses"), strs("get", "list", "watch")),
		rule(opengpuaasGroup, strs("gpupoolclasses/status"), strs("patch")),
		// The controller, the portal and opengpuaas-admin read GPUTeams (the
		// operator also needs get on all of them: they are the paramKind of
		// gpureservation-team-policy); the portal creates one on the first
		// save for a team and updates its spec, never deletes it; the
		// controller writes their status.
		rule(opengpuaasGroup, strs("gputeams"), strs("get", "list", "watch", "create", "update")),
		rule(opengpuaasGroup, strs("gputeams/status"), strs("update", "patch")),
		// The billing records: the controller's Role in the application
		// namespace (get, list, create, update, delete), the portal's Role
		// (get, list), opengpuaas-admin (get, list, watch). The operator also
		// lists them to refuse an uninstall while any exists.
		rule(opengpuaasGroup, strs("gpuusagerecords"), strs("get", "list", "watch", "create", "update", "delete")),
		// The usage histories (decision 38): the controller (get, create,
		// patch, delete; no list or watch), opengpuaas-admin and the view
		// aggregate (get, list, watch).
		rule(opengpuaasGroup, strs("gpuusagehistories", "gpupoolhistories"), strs("get", "list", "watch", "create", "patch", "delete")),
		rule("resource.k8s.io", strs("resourceclaims"), strs("get", "list", "watch", "create", "delete")),
		rule("resource.k8s.io", strs("resourceclaims/status"), strs("get", "patch")),
		rule("resource.k8s.io", strs("resourceclaims/binding"), strs("patch")),
		// The operator also lists DeviceClasses to report missing pools.
		rule("resource.k8s.io", strs("deviceclasses", "resourceslices"), strs("get", "list", "watch")),
		rule("", strs("pods"), strs("get", "list", "watch", "create", "delete")),
		// The Role prometheus-k8s.
		rule("", strs("services", "endpoints"), strs("get", "list", "watch")),
		rule("discovery.k8s.io", strs("endpointslices"), strs("get", "list", "watch")),
		// The operator also reads namespaces.
		rule("", strs("namespaces"), strs("get", "list", "watch")),
		// The controller: whether a reserved device's node still exists
		// (decision 49). The controller and the portal list the nodes
		// outside OpenGPUaaS (F13), which unmanaged-node-claims also takes
		// as its parameters; the controller watches them (decision 89) and
		// patches their GPU stack labels (decision 90, fenced by
		// gpu-stack-node-writes).
		rule("", strs("nodes"), strs("get", "list", "watch", "patch")),
		// The controller keeps the reservation quota of every namespace with
		// a team (decision 70): create, which RBAC cannot narrow by name
		// (controller-restrictions-quotas does), and the rest by that name.
		rule("", strs("resourcequotas"), strs("create")),
		rule("", strs("resourcequotas"), strs("get", "list", "watch", "update", "delete"), ReservationQuotaName),
		// The controller's right on the hardware profiles of the OpenShift AI
		// option, bound only while the option is on (decision 102) and
		// narrowed by controller-restrictions-profiles. The operator holds it
		// at all times, to grant it, and uses it only while it removes the
		// option: a dry run, and a look at the reservations' own profiles.
		rule(hwprofile.GroupVersionKind.Group, strs("hardwareprofiles"), strs("get", "create", "update")),
		// The portal's token scope (opengpuaas-namespace-labeler, decision
		// 35): the install object by its only name. The write protection
		// admits the operator's own patches only for what it writes itself.
		rule(opengpuaasGroup, strs("opengpuaas"), strs("get", "patch"), v1alpha1.OpenGPUaaSName),
		// The operator's leader election also records events.
		rule("", strs("events"), strs("list", "create", "patch")),
		rule("authentication.k8s.io", strs("tokenreviews"), strs("create")),
		rule("authorization.k8s.io", strs("subjectaccessreviews"), strs("create")),
		// The portal resolves the user's OAuth token.
		rule("oauth.openshift.io", strs("oauthaccesstokens"), strs("get")),
		// The controller's leader election Role; the operator's own leader
		// election uses the same verbs in its namespace.
		rule("coordination.k8s.io", strs("leases"), strs("get", "create", "update")),
		// The Roles of the controller and the portal on the parameters.
		rule("", strs("configmaps"), strs("get", "list", "watch"), PolicyParamsConfigMap),
		{NonResourceURLs: []string{"/metrics"}, Verbs: []string{"get"}},
	}
}

// OwnRules are the rights the operator needs for its own work, which no
// rendered role grants. Create cannot be narrowed by name in RBAC; get,
// patch and delete are, where the names are fixed.
//
// The names are those of a render with the OpenShift AI option on: OLM grants
// the rights once, whatever the setting says later.
func OwnRules() ([]rbacv1.PolicyRule, error) {
	spec := baseSpec()
	spec.OpenShiftAI.Enabled = true
	r, err := Render(FromSpec(spec, Images{}))
	if err != nil {
		return nil, err
	}
	names := func(kind string, extra ...string) []string {
		n := append(r.Names(kind), extra...)
		slices.Sort(n)
		return slices.Compact(n)
	}
	var copies []string
	for _, u := range typeCheckCopies(r[PartOpenShiftAI]) {
		copies = append(copies, u.GetName())
	}
	slices.Sort(copies)
	return []rbacv1.PolicyRule{
		// Its configuration: list and watch for the cache, get for direct
		// reads, update to add and remove its finalizer, and its status.
		// The finalizer is written through the main resource and the
		// operator sets no owner reference, so opengpuaas/finalizers is
		// not needed; nor is patch.
		rule(opengpuaasGroup, strs("opengpuaas"), strs("list", "watch")),
		rule(opengpuaasGroup, strs("opengpuaas"), strs("get", "update"), v1alpha1.OpenGPUaaSName),
		rule(opengpuaasGroup, strs("opengpuaas/status"), strs("update"), v1alpha1.OpenGPUaaSName),

		// To create the application. Server-side apply needs create for a
		// new object and patch for an existing one; get only where the
		// operator reads the object.
		rule("", strs("namespaces", "serviceaccounts", "services", "configmaps"), strs("create")),
		rule("", strs("namespaces"), strs("delete"), DefaultNamespace),
		// The operator's own ClusterRole grants this, no other role does: it
		// applies its own namespace and writes the install marker on it. The
		// name is a setting, so the rule cannot be pinned by name; delete is
		// pinned to the default name.
		rule("", strs("namespaces"), strs("patch")),
		// get: in an existing namespace, a ServiceAccount with one of these
		// names that the operator did not create stops the install.
		rule("", strs("serviceaccounts"), strs("get", "patch"), names("ServiceAccount", MetricsScraperSA)...),
		// The user workload monitoring mode (decision 84): the scraper's
		// token Secret is created when missing, never applied or read (the
		// token controller fills it; create cannot be narrowed by name); the
		// other mode's objects are deleted on a switch: the scraper's in
		// Platform mode, the platform Prometheus' Role and binding in
		// UserWorkload mode.
		rule("", strs("secrets"), strs("create")),
		rule("", strs("secrets"), strs("delete"), MetricsScraperSecret),
		rule("", strs("serviceaccounts"), strs("delete"), MetricsScraperSA),
		rule("rbac.authorization.k8s.io", strs("roles", "rolebindings"), strs("delete"), PlatformPrometheusRole),
		rule("", strs("services"), strs("patch"), names("Service")...),
		// The parameters (no role of the application writes them) and the
		// portal's public URL.
		rule("", strs("configmaps"), strs("patch"), PolicyParamsConfigMap, PublicURLConfigMap),
		// A ValidatingAdmissionPolicy with a paramKind (gpureservation-policy
		// reads ConfigMaps) may be written only by whoever may get every
		// object of that kind: the API server checks it, so this cannot be
		// narrowed by name or namespace. The operator thus reads every
		// ConfigMap of the cluster.
		rule("", strs("configmaps"), strs("get")),
		// The OAuth client Secret, copied into the OAuthClient (never the
		// session secret). Named, read without a cache: no list or watch.
		rule("", strs("secrets"), strs("get"), DefaultOAuthClientSecret),
		// The RoleBindings of the application namespace, which must hold
		// only the operator's own and OpenShift's defaults before the
		// operator installs into it. RBAC cannot narrow list by namespace
		// in a ClusterRole.
		rule("rbac.authorization.k8s.io", strs("rolebindings"), strs("list")),
		// The workload controllers of a namespace that exists before the
		// operator installs into it (before it carries the install marker),
		// which must hold none (nor any Pod, whose list is granted above):
		// their Pods would receive tokens of the ServiceAccounts the
		// operator creates. Metadata only; a kind the cluster does not serve
		// is skipped. The install marker is written with the patch on
		// namespaces granted above.
		rule("", strs("replicationcontrollers"), strs("list")),
		rule("apps", strs("deployments", "replicasets", "statefulsets", "daemonsets"), strs("list")),
		rule("batch", strs("jobs", "cronjobs"), strs("list")),
		rule("apps.openshift.io", strs("deploymentconfigs"), strs("list")),
		// The IngressController of each router that admitted the Route, in
		// openshift-ingress-operator: the redirect URI is written only when
		// none lets Routes of other namespaces claim the host. A
		// ClusterServiceVersion grants Roles only in the operator's own
		// namespace, and the routers' names are the site's, so this is a
		// cluster-wide get; IngressControllers hold no secret.
		rule("operator.openshift.io", strs("ingresscontrollers"), strs("get")),
		// Asks the API server, before installing, whether it may delete the
		// namespace and read the Secret that the spec names.
		rule("authorization.k8s.io", strs("selfsubjectaccessreviews"), strs("create")),
		// The cluster ingress domain, which a route host must be under.
		rule("config.openshift.io", strs("ingresses"), strs("get"), IngressConfigName),
		rule("apps", strs("deployments"), strs("create")),
		rule("apps", strs("deployments"), strs("get", "patch"), names("Deployment")...),
		rule("networking.k8s.io", strs("networkpolicies"), strs("create")),
		rule("networking.k8s.io", strs("networkpolicies"), strs("patch"), names("NetworkPolicy")...),
		rule("monitoring.coreos.com", strs("servicemonitors"), strs("create")),
		rule("monitoring.coreos.com", strs("servicemonitors"), strs("patch"), names("ServiceMonitor")...),
		rule("route.openshift.io", strs("routes"), strs("create")),
		rule("route.openshift.io", strs("routes"), strs("get", "patch"), names("Route")...),
		// Setting spec.host of a Route needs these on OpenShift.
		rule("route.openshift.io", strs("routes/custom-host"), strs("create", "update")),
		rule("rbac.authorization.k8s.io", strs("roles", "rolebindings", "clusterroles", "clusterrolebindings"), strs("create")),
		rule("rbac.authorization.k8s.io", strs("roles"), strs("patch"), names("Role")...),
		rule("rbac.authorization.k8s.io", strs("rolebindings"), strs("patch"), names("RoleBinding")...),
		// get: uninstall deletes only what carries the operator's label.
		rule("rbac.authorization.k8s.io", strs("clusterroles"), strs("get", "patch", "delete"), names("ClusterRole")...),
		rule("rbac.authorization.k8s.io", strs("clusterrolebindings"), strs("get", "patch", "delete"), names("ClusterRoleBinding", AdminsBinding)...),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("create")),
		// Never update on these policies: whoever may update
		// gpu-claim-write-protection, gpu-claim-template-write-protection,
		// allocation-pod-write-protection or claim-label-protection passes
		// their break-glass (decisions 48, 69), and the operator must not
		// (TestOperatorHasNoBreakGlass).
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("get", "patch", "delete"), names("ValidatingAdmissionPolicy")...),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicybindings"), strs("get", "patch", "delete"), names("ValidatingAdmissionPolicyBinding")...),
		// policy-params-protection admits a write of the parameter
		// ConfigMap from whoever may update gpureservation-policy, the
		// policy that reads it.
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("update"), ParamsPolicy),
		// The write protection of the OpenGPUaaS, applied and checked at
		// start-up and on every reconcile; never deleted by the operator.
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), WriteProtectionPolicy),
		// The fence of its own create on Secrets (decision 84), applied on
		// every reconcile; never deleted by the operator.
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("patch"), SecretRestrictionPolicy),
		// The write protection of the GPUPoolClasses (decision 110), applied
		// likewise. It also holds, as annotations, the pool names used so far
		// and the record of a gap in the protection, which the operator reads
		// (decision 115).
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), PoolClassProtectionPolicy),
		// The finalizer that keeps a GPUPoolClass until nothing uses the pool
		// any more (decision 119). The administrators choose the names, so
		// RBAC cannot narrow the write; the policy above lets the operator
		// write its own finalizer only. The verdict goes on the status
		// (GrantedRules).
		rule(opengpuaasGroup, strs("gpupoolclasses"), strs("patch")),
		// The DeviceClass of a managed pool, made and deleted, never changed.
		// The administrators choose the names, so RBAC cannot narrow it;
		// managed-deviceclass-protection holds the operator to the DeviceClasses
		// of its own pools. That policy and its binding are applied at each look
		// while there is a managed pool; never deleted by the operator.
		rule("resource.k8s.io", strs("deviceclasses"), strs("create", "delete")),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), DeviceClassProtectionPolicy),
		// The login (askPoolScope, decision 123): whether the role that limits
		// a portal token is there, and that nobody is bound to it, which RBAC
		// cannot narrow by name. The operator writes neither.
		rule("rbac.authorization.k8s.io", strs("clusterroles"), strs("get"), auth.PoolEditorRole),
		rule("rbac.authorization.k8s.io", strs("clusterrolebindings"), strs("list")),
		// The guard against such a binding, never deleted by the operator.
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), PoolEditorGuardPolicy),
		// 0.1's portal-namespace-protection and portal-quota-protection,
		// deleted on upgrade (pruneObsoletePolicies) when they carry the
		// operator's label.
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "delete"), slices.Clone(obsoletePolicies)...),
		rule("oauth.openshift.io", strs("oauthclients"), strs("create")),
		rule("oauth.openshift.io", strs("oauthclients"), strs("get", "patch", "delete"), names("OAuthClient")...),
		// The OpenShift AI option (decision 101). RBAC cannot narrow create by
		// name: operator-restrictions-webhook, applied and type-checked before
		// the first use of it, admits this one configuration with its exact
		// content from the operator (WebhookRestriction).
		rule("admissionregistration.k8s.io", strs("mutatingwebhookconfigurations"), strs("create")),
		rule("admissionregistration.k8s.io", strs("mutatingwebhookconfigurations"), strs("get", "patch", "delete"), names("MutatingWebhookConfiguration")...),
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies", "validatingadmissionpolicybindings"), strs("get", "patch"), WebhookRestrictionPolicy),
		// The copies of the option's policies that are type-checked before a
		// bound policy is written, then deleted.
		rule("admissionregistration.k8s.io", strs("validatingadmissionpolicies"), strs("get", "patch", "delete"), copies...),
		// Whether OpenShift AI is installed, and its version.
		rule("datasciencecluster.opendatahub.io", strs("datascienceclusters"), strs("list")),
		// The option's namespaced objects, deleted when it goes off (the
		// others above are only ever deleted with the namespace).
		rule("", strs("serviceaccounts", "services"), strs("delete"), OpenShiftAIName),
		rule("apps", strs("deployments"), strs("delete"), OpenShiftAIName),
		rule("networking.k8s.io", strs("networkpolicies"), strs("get", "delete"), OpenShiftAIName, OpenShiftAIName+"-metrics"),
		rule("monitoring.coreos.com", strs("servicemonitors"), strs("get", "delete"), OpenShiftAIName),
	}, nil
}

// OperatorNamespaceRules are the operator's rights in its own namespace,
// which the ClusterServiceVersion asks OLM to grant through a Role there
// (install.spec.permissions): its own ServiceAccount, whose UID the write
// protection admits.
func OperatorNamespaceRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		rule("", strs("serviceaccounts"), strs("get"), OperatorServiceAccountName),
	}
}

// baseSpec is the spec that renders deploy/base unchanged but for its images.
func baseSpec() v1alpha1.OpenGPUaaSSpec {
	return v1alpha1.OpenGPUaaSSpec{Pools: slices.Clone(DefaultPools)}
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
