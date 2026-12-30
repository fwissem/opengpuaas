package operator

import (
	"bytes"
	_ "embed"
	"fmt"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// baseYAML is deploy/base rendered by kustomize (make operator-manifests).
// The operator renders the application from it, so the Kustomize install
// and the operator install come from the same manifests;
// TestEmbeddedBaseIsCurrent fails when it no longer equals
// `kubectl kustomize deploy/base`.
//
//go:embed manifests/base.yaml
var baseYAML []byte

// openShiftAIYAML is deploy/components/openshift-ai rendered by kustomize
// (make operator-manifests): the objects of the OpenShift AI option
// (decision 101), the one list of them that the render, the rights, turning
// the option off and the uninstall share.
//
//go:embed manifests/openshift-ai.yaml
var openShiftAIYAML []byte

// Part is a group of objects applied, and reported, together.
type Part string

// The parts, in install order.
const (
	// PartNamespace is the namespace and the ServiceAccounts.
	PartNamespace     Part = "Namespace"
	PartPolicies      Part = "Policies"
	PartRBAC          Part = "RBAC"
	PartConfiguration Part = "Configuration"
	PartNetwork       Part = "Network"
	PartMonitoring    Part = "Monitoring"
	PartRoute         Part = "Route"
	PartOAuthClient   Part = "OAuthClient"
	PartDeployments   Part = "Deployments"
	// PartOpenShiftAI is every object of the OpenShift AI option, whatever
	// its kind; empty while the option is off. It is applied after the
	// application is ready, by its own stage (openShiftAI).
	PartOpenShiftAI Part = "OpenShiftAI"
)

// InstallOrder lists the parts in the order they are applied on install:
// the namespace and the ServiceAccounts, then the admission policies and
// their bindings, and only then the Roles, ClusterRoles and their bindings,
// so that no identity of the application holds a right before the policies
// that fence it are in place; the Deployments come last, and after them the
// OpenShift AI option.
var InstallOrder = []Part{
	PartNamespace, PartPolicies, PartRBAC, PartConfiguration, PartNetwork,
	PartMonitoring, PartRoute, PartOAuthClient, PartDeployments, PartOpenShiftAI,
}

// Fixed names of deploy/base the operator works with.
const (
	baseNamespace         = "opengpuaas"
	ControllerDeployment  = "opengpuaas-controller"
	PortalDeployment      = "opengpuaas-portal"
	ProxyDeployment       = "opengpuaas-proxy"
	ControllerSA          = "opengpuaas-controller"
	PortalSA              = "opengpuaas-portal"
	PortalRole            = "opengpuaas-portal"
	PolicyParamsConfigMap = "opengpuaas-policy-params"
	PublicURLConfigMap    = "opengpuaas-portal-config"
	OAuthClientName       = "opengpuaas"
	RouteName             = "opengpuaas"
	AdminsBinding         = "opengpuaas-admins"
	AdminRole             = "opengpuaas-admin"
	PublicURLAnnotation   = "opengpuaas.io/public-url"
	// MaintenanceWebhookVolume mounts spec.maintenanceWebhook.secret into
	// the controller at MaintenanceWebhookDir (decision 87); the same in
	// deploy/components/maintenance-webhook.
	MaintenanceWebhookVolume = "maintenance-webhook"
	MaintenanceWebhookDir    = "/etc/opengpuaas/maintenance-webhook"
	policyParamsProtection   = "policy-params-protection"
	paramsPolicyBinding      = ParamsPolicy
	// paramsUpdatesBinding binds ParamsPolicy for updates (decision 79).
	paramsUpdatesBinding = ParamsPolicy + "-updates"
	// ParamsPolicy is the policy that reads the parameter ConfigMap.
	ParamsPolicy = "gpureservation-policy"
	// ReservationQuotaName is the ResourceQuota the controller keeps in
	// every namespace with a team (controller.ReservationQuotaName,
	// decision 70).
	ReservationQuotaName = "opengpuaas-reservations"
)

// The user workload monitoring mode (decision 84): the names of
// deploy/components/user-workload-monitoring, which the operator renders
// with spec.monitoring.mode UserWorkload (TestRenderMonitoringUserWorkload
// keeps the two equal).
const (
	MetricsScraperSA     = "opengpuaas-metrics-scraper"
	MetricsScraperSecret = "opengpuaas-metrics-scraper-token" //nolint:gosec // G101: the Secret's name, not a credential
	// MonitoringAnnotation marks a namespace scraped by user workload
	// monitoring; install.sh and the preflight read it.
	MonitoringAnnotation = "opengpuaas.io/monitoring"
	// PlatformMonitoringLabel is reserved for platform namespaces.
	PlatformMonitoringLabel = "openshift.io/cluster-monitoring"
	// PlatformPrometheusRole is the Role and RoleBinding of the platform
	// Prometheus, left out (and deleted) in UserWorkload mode.
	PlatformPrometheusRole = "prometheus-k8s"
	metricsReaderBinding   = "opengpuaas-metrics-reader"
	uwmNamespace           = "openshift-user-workload-monitoring"
)

// partOf maps each kind of deploy/base to its part. A kind that is not
// listed fails the render, so a new kind in the base needs a decision here.
// The CRD is left out: OLM installs and upgrades it from the bundle.
var partOf = map[string]Part{
	"Namespace":                        PartNamespace,
	"ServiceAccount":                   PartNamespace,
	"Role":                             PartRBAC,
	"RoleBinding":                      PartRBAC,
	"ClusterRole":                      PartRBAC,
	"ClusterRoleBinding":               PartRBAC,
	"ValidatingAdmissionPolicy":        PartPolicies,
	"ValidatingAdmissionPolicyBinding": PartPolicies,
	"ConfigMap":                        PartConfiguration,
	"Service":                          PartNetwork,
	"NetworkPolicy":                    PartNetwork,
	"ServiceMonitor":                   PartMonitoring,
	"Route":                            PartRoute,
	"OAuthClient":                      PartOAuthClient,
	"Deployment":                       PartDeployments,
	"CustomResourceDefinition":         "",
}

// clusterScoped lists the cluster-scoped kinds of deploy/base. kustomize
// writes the namespace on those it does not know (the policies, the
// OAuthClient); the operator removes it.
var clusterScoped = map[string]bool{
	"Namespace": true, "ClusterRole": true, "ClusterRoleBinding": true,
	"ValidatingAdmissionPolicy": true, "ValidatingAdmissionPolicyBinding": true,
	"OAuthClient": true, "CustomResourceDefinition": true,
	"MutatingWebhookConfiguration": true, // the OpenShift AI option's; deploy/base has none
}

// Rendered holds the objects of each part.
type Rendered map[Part][]*unstructured.Unstructured

// decodedBase is the embedded render of deploy/base, decoded once: a pool being
// removed is compared with it every 30 seconds.
var decodedBase = sync.OnceValues(func() ([]*unstructured.Unstructured, error) { return embeddedObjects("base", baseYAML) })

// baseObjects are copies of the objects of the embedded render of deploy/base.
func baseObjects() ([]*unstructured.Unstructured, error) {
	objs, err := decodedBase()
	out := make([]*unstructured.Unstructured, 0, len(objs))
	for _, u := range objs {
		out = append(out, u.DeepCopy())
	}
	return out, err
}

func embeddedObjects(name string, data []byte) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for i, doc := range bytes.Split(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), []byte("\n---\n")) {
		var m map[string]any
		if err := yaml.Unmarshal(doc, &m); err != nil {
			return nil, fmt.Errorf("embedded %s, document %d: %w", name, i, err)
		}
		if len(m) == 0 {
			continue
		}
		out = append(out, &unstructured.Unstructured{Object: m})
	}
	return out, nil
}

// Render renders deploy/base with the settings. It does not validate them
// (Validate does); it fails when the base no longer has a field it sets.
func Render(s Settings) (Rendered, error) {
	objs, err := baseObjects()
	if err != nil {
		return nil, err
	}
	r := Rendered{}
	userWorkload := s.MonitoringMode == v1alpha1.MonitoringUserWorkload
	for _, u := range objs {
		kind := u.GetKind()
		part, known := partOf[kind]
		if !known {
			return nil, fmt.Errorf("deploy/base has a %s (%s) the operator does not know", kind, u.GetName())
		}
		if part == "" {
			continue
		}
		if userWorkload && (kind == "Role" || kind == "RoleBinding") && u.GetName() == PlatformPrometheusRole {
			continue
		}
		if err := transform(u, s); err != nil {
			return nil, fmt.Errorf("%s %s: %w", kind, u.GetName(), err)
		}
		r[part] = append(r[part], u)
	}
	if userWorkload {
		// The ServiceAccount with the others; its token Secret before the
		// ServiceMonitors that name it.
		r[PartNamespace] = append(r[PartNamespace], scraperObject("ServiceAccount", s.Namespace))
		r[PartMonitoring] = append([]*unstructured.Unstructured{scraperObject("Secret", s.Namespace)}, r[PartMonitoring]...)
	}
	if s.OpenShiftAI {
		if r[PartOpenShiftAI], err = openShiftAIObjects(s); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// scraperObject returns the scraper ServiceAccount or its token Secret, as
// deploy/components/user-workload-monitoring/scraper.yaml has them. The
// Secret carries no data: the token controller fills it, and the operator
// never reads it.
func scraperObject(kind, ns string) *unstructured.Unstructured {
	labels := map[string]any{
		"app.kubernetes.io/name":      "opengpuaas",
		"app.kubernetes.io/part-of":   "opengpuaas",
		"app.kubernetes.io/component": "monitoring",
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       kind,
		"metadata":   map[string]any{"name": MetricsScraperSA, "namespace": ns, "labels": labels},
	}}
	if kind == "ServiceAccount" {
		u.Object["automountServiceAccountToken"] = false
	} else {
		u.SetName(MetricsScraperSecret)
		u.Object["type"] = string(corev1.SecretTypeServiceAccountToken)
		u.SetAnnotations(map[string]string{corev1.ServiceAccountNameKey: MetricsScraperSA})
	}
	setManaged(u)
	return u
}

// Find returns the object of a kind and name, or nil.
func (r Rendered) Find(kind, name string) *unstructured.Unstructured {
	for _, objs := range r {
		for _, u := range objs {
			if u.GetKind() == kind && u.GetName() == name {
				return u
			}
		}
	}
	return nil
}

// Names returns the names of the objects of a kind, in render order.
func (r Rendered) Names(kind string) []string {
	var names []string
	for _, p := range InstallOrder {
		for _, u := range r[p] {
			if u.GetKind() == kind {
				names = append(names, u.GetName())
			}
		}
	}
	return names
}

// PublicURLConfig returns the ConfigMap holding the portal's public URL,
// which install.sh writes and deploy/base leaves out.
func PublicURLConfig(namespace, publicURL string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      PublicURLConfigMap,
			"namespace": namespace,
			"labels": map[string]any{
				"app.kubernetes.io/component": "portal",
				"app.kubernetes.io/name":      "opengpuaas",
				"app.kubernetes.io/part-of":   "opengpuaas",
			},
		},
		"data": map[string]any{"publicURL": publicURL},
	}}
	setManaged(u)
	return u
}

// setManaged adds the operator's managed-by label.
func setManaged(u *unstructured.Unstructured) {
	labels := u.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[ManagedByLabel] = ManagedByValue
	u.SetLabels(labels)
}

// IsManaged tells whether an object carries the operator's managed-by label.
func IsManaged(labels map[string]string) bool { return labels[ManagedByLabel] == ManagedByValue }

func serviceAccount(ns, name string) string { return "system:serviceaccount:" + ns + ":" + name }

func celString(s string) string { return strconv.Quote(s) }

func celList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

func transform(u *unstructured.Unstructured, s Settings) error {
	kind := u.GetKind()
	if clusterScoped[kind] {
		unstructured.RemoveNestedField(u.Object, "metadata", "namespace")
	} else {
		u.SetNamespace(s.Namespace)
	}
	setManaged(u)
	userWorkload := s.MonitoringMode == v1alpha1.MonitoringUserWorkload
	switch kind {
	case "Namespace":
		u.SetName(s.Namespace)
		labels := u.GetLabels()
		labels[ApplicationNamespaceLabel] = "true"
		if userWorkload {
			if labels[PlatformMonitoringLabel] != "true" {
				return fmt.Errorf("the base no longer sets %s=true", PlatformMonitoringLabel)
			}
			delete(labels, PlatformMonitoringLabel)
			u.SetAnnotations(map[string]string{MonitoringAnnotation: "user-workload"})
		}
		u.SetLabels(labels)
	case "ClusterRole":
		if u.GetName() == PortalRole {
			return addPoolGuardRead(u)
		}
	case "RoleBinding", "ClusterRoleBinding":
		if userWorkload && kind == "ClusterRoleBinding" && u.GetName() == metricsReaderBinding {
			return unstructured.SetNestedSlice(u.Object, []any{map[string]any{
				"kind": "ServiceAccount", "name": MetricsScraperSA, "namespace": s.Namespace,
			}}, "subjects")
		}
		return setSubjects(u, s.Namespace)
	case "NetworkPolicy":
		if userWorkload && strings.HasSuffix(u.GetName(), "-metrics") {
			return setUserWorkloadPeer(u)
		}
	case "ConfigMap":
		if u.GetName() == PolicyParamsConfigMap {
			return setParams(u, s)
		}
	case "ValidatingAdmissionPolicy":
		return setPolicy(u, s)
	case "ValidatingAdmissionPolicyBinding":
		// Every binding that reads the parameter ConfigMap: both of
		// gpureservation-policy (decision 79).
		if _, has, _ := unstructured.NestedString(u.Object, "spec", "paramRef", "namespace"); has {
			return unstructured.SetNestedField(u.Object, s.Namespace, "spec", "paramRef", "namespace")
		}
	case "ServiceMonitor":
		return setServerName(u, s.Namespace, userWorkload)
	case "Route":
		if s.RouteHost != "" {
			return unstructured.SetNestedField(u.Object, s.RouteHost, "spec", "host")
		}
	case "OAuthClient":
		if err := addPoolRole(u); err != nil {
			return err
		}
		if s.RouteHost != "" {
			return unstructured.SetNestedStringSlice(u.Object, []string{"https://" + s.RouteHost + "/oauth/callback"}, "redirectURIs")
		}
	case "Deployment":
		return setDeployment(u, s)
	}
	return nil
}

// addPoolGuardRead lets the portal read, by name, the policy that protects the
// GPUPoolClasses and its binding: they hold the names that were used before, and
// tell whether the protection is in place. An installation with Kustomize has
// neither, so deploy/base does not give the right.
func addPoolGuardRead(role *unstructured.Unstructured) error {
	rules, _, err := unstructured.NestedSlice(role.Object, "rules")
	if err != nil {
		return err
	}
	return unstructured.SetNestedSlice(role.Object, append(rules, map[string]any{
		"apiGroups":     []any{"admissionregistration.k8s.io"},
		"resources":     []any{"validatingadmissionpolicies", "validatingadmissionpolicybindings"},
		"resourceNames": []any{PoolClassProtectionPolicy},
		"verbs":         []any{"get"},
	}), "rules")
}

func setSubjects(u *unstructured.Unstructured, ns string) error {
	subjects, _, err := unstructured.NestedSlice(u.Object, "subjects")
	if err != nil {
		return err
	}
	for _, sub := range subjects {
		m := sub.(map[string]any)
		if m["kind"] == "ServiceAccount" && m["namespace"] == baseNamespace {
			m["namespace"] = ns
		}
	}
	return unstructured.SetNestedSlice(u.Object, subjects, "subjects")
}

const (
	paramNotificationEvents = "notificationEvents"
	paramExpiryNoticeHours  = "expiryNoticeHours"
)

// paramsData is the parameter ConfigMap's data the operator owns.
func paramsData(s Settings) map[string]any {
	data := map[string]any{
		"pools":                      strings.Join(s.allPools(), ","),
		"protectedDeviceClasses":     strings.Join(s.ProtectedDeviceClasses, ","),
		"teamLabel":                  s.TeamLabel,
		"organisationLabel":          s.OrganisationLabel,
		"newPoolsDefault":            strconv.FormatBool(s.NewPoolsDefault),
		"idleThreshold":              formatDuration(s.IdleThreshold),
		usage.ParamIdleRelease:       usage.FormatRelease(s.IdleRelease),
		usage.ParamIdleReleaseDelay:  formatDuration(s.IdleReleaseDelay),
		"controllerServiceAccount":   serviceAccount(s.Namespace, ControllerSA),
		"portalServiceAccount":       serviceAccount(s.Namespace, PortalSA),
		teams.ParamLevelLabel:        s.LevelLabel,
		teams.ParamLevels:            strings.Join(s.Levels, ","),
		billing.ParamRetentionMonths: strconv.Itoa(int(s.BillingRetentionMonths)),
		billing.ParamCurrency:        s.BillingCurrency,
		// The churn limit (decision 32), read live by the controller.
		reservation.ParamCreationsPerHour: strconv.Itoa(int(s.CreationsPerHour)),
		// The minimum duration (decision 66), read by gpureservation-policy
		// and the controller.
		reservation.ParamMinimumDuration: formatDuration(s.MinimumDuration),
		// The billing pause on a sick card and the start of the durations
		// (decision 85), read live by the controller.
		billing.ParamPauseWhileCardUnhealthy: strconv.FormatBool(s.PauseWhileCardUnhealthy),
		reservation.ParamDurationFrom:        s.DurationFrom,
		// The MIG mode (decision 26), read live by the controller.
		inventory.ParamMIGMode:                          s.MIGMode,
		inventory.ParamMIGTechnologyPreviewAcknowledged: strconv.FormatBool(s.MIGAcknowledged),
		// The GPU stack switch of the nodes outside OpenGPUaaS (decision
		// 90), read live by the controller.
		pools.ParamSwitchGPUStack: strconv.FormatBool(s.SwitchGPUStack),
		// The hardware profiles of the OpenShift AI option (decision 102),
		// read live by the controller.
		hwprofile.ParamProfiles: strconv.FormatBool(s.OpenShiftAIProfiles),
	}
	// Keep the legacy parameter map unchanged until a site configures notices.
	if len(s.NotificationEvents) != 0 {
		data[paramNotificationEvents] = strings.Join(s.NotificationEvents, ",")
	}
	if len(s.NotificationEvents) != 0 || s.ExpiryNoticeHours != DefaultExpiryNoticeHours {
		data[paramExpiryNoticeHours] = strconv.Itoa(int(s.ExpiryNoticeHours))
	}
	for _, l := range s.Levels {
		t := s.Reservation.Timed[l]
		data[reservation.DefaultKeyPrefix+l] = formatDuration(t.Default)
		data[reservation.MaximumKeyPrefix+l] = formatDuration(t.Maximum)
	}
	return data
}

// isLevelKey tells whether a parameter key belongs to the families of the
// levels' durations, which the operator owns whatever the level names.
func isLevelKey(k string) bool {
	return strings.HasPrefix(k, reservation.DefaultKeyPrefix) || strings.HasPrefix(k, reservation.MaximumKeyPrefix)
}

// setParams writes the keys the operator owns into the parameter
// ConfigMap. Its other keys (whatever else is there, such as the
// fullCardOnly.* an older release read, now ignored) are never in the applied
// object, so server-side apply leaves them to whoever set them. The base
// must carry exactly those keys, each level family counting as one, except
// minimumDuration (which follows the installed levels, decision 66) and
// the optional reservation notice settings (off in the base).
func setParams(u *unstructured.Unstructured, s Settings) error {
	data := paramsData(s)
	old, _, _ := unstructured.NestedMap(u.Object, "data")
	for k := range old {
		if _, ok := data[k]; !ok && !isLevelKey(k) {
			return fmt.Errorf("deploy/base sets the key %s, which the operator does not own", k)
		}
	}
	for k := range data {
		switch k {
		case reservation.ParamMinimumDuration, paramNotificationEvents, paramExpiryNoticeHours:
			continue
		}
		if _, ok := old[k]; !ok && !isLevelKey(k) {
			return fmt.Errorf("deploy/base no longer sets the key %s", k)
		}
	}
	return unstructured.SetNestedMap(u.Object, data, "data")
}

// setPolicy sets the literal variables of a policy by name.
func setPolicy(u *unstructured.Unstructured, s Settings) error {
	literals := map[string]string{
		"controllerServiceAccount":    celString(serviceAccount(s.Namespace, ControllerSA)),
		"portalServiceAccount":        celString(serviceAccount(s.Namespace, PortalSA)),
		"teamLabel":                   celString(s.TeamLabel),
		"organisationLabel":           celString(s.OrganisationLabel), // namespace-label-fence only (decision 24)
		"levelLabel":                  celString(s.LevelLabel),        // namespace-label-fence only (decision 24)
		"pools":                       celList(s.allPools()),
		"managedPools":                celList(s.managedPoolNames()),     // gpupool-write-protection (decision 116)
		"protectedDeviceClasses":      celList(s.ProtectedDeviceClasses), // the three user-side policies (decision 48)
		"allocationPodImage":          celString(s.AllocationPodImage),
		"extendedResourceNames":       celList(s.ExtendedResourceNames),
		"devicePluginResourceNames":   celList(s.DevicePluginResourceNames), // gpu-extended-resource-protection (decision 55)
		"allocationPodTolerationKeys": celList(s.AllocationPodTolerationKeys),
		"applicationNamespace":        celString(s.Namespace), // gpuusagerecord-write-protection
	}
	vars, hasVars, err := unstructured.NestedSlice(u.Object, "spec", "variables")
	if err != nil {
		return err
	}
	for _, v := range vars {
		m := v.(map[string]any)
		name, _ := m["name"].(string)
		expr, _ := m["expression"].(string)
		lit, ok := literals[name]
		if !ok {
			continue
		}
		// pools in gpureservation-policy is computed from the parameters; only
		// a literal is replaced.
		if !isLiteral(expr) {
			continue
		}
		m["expression"] = lit
	}
	if hasVars {
		if err := unstructured.SetNestedSlice(u.Object, vars, "spec", "variables"); err != nil {
			return err
		}
	}
	if u.GetName() == policyParamsProtection {
		conds, _, err := unstructured.NestedSlice(u.Object, "spec", "matchConditions")
		if err != nil {
			return err
		}
		old := `request.namespace == ` + celString(baseNamespace)
		found := false
		for _, c := range conds {
			m := c.(map[string]any)
			expr, _ := m["expression"].(string)
			if strings.Contains(expr, old) {
				m["expression"] = strings.Replace(expr, old, `request.namespace == `+celString(s.Namespace), 1)
				found = true
			}
		}
		if !found {
			return fmt.Errorf("no match condition compares request.namespace with %q", baseNamespace)
		}
		return unstructured.SetNestedSlice(u.Object, conds, "spec", "matchConditions")
	}
	return nil
}

// isLiteral tells whether a CEL expression is a string literal or a list of
// string literals, as the overlay-patched settings are.
func isLiteral(expr string) bool {
	_, ok := celStrings(expr)
	return ok
}

// celStrings returns the strings of a CEL string literal (one) or list of
// string literals, and whether expr is one.
func celStrings(expr string) ([]string, bool) {
	e := strings.TrimSpace(expr)
	if strings.HasPrefix(e, `"`) && strings.HasSuffix(e, `"`) {
		v, err := strconv.Unquote(e)
		return []string{v}, err == nil
	}
	if !strings.HasPrefix(e, "[") || !strings.HasSuffix(e, "]") {
		return nil, false
	}
	inner := strings.TrimSpace(e[1 : len(e)-1])
	if inner == "" {
		return []string{}, true
	}
	var out []string
	for _, item := range strings.Split(inner, ",") {
		v, err := strconv.Unquote(strings.TrimSpace(item))
		if err != nil {
			return nil, false
		}
		out = append(out, v)
	}
	return out, true
}

// setServerName sets the serverName of each endpoint for the namespace; in
// UserWorkload mode the endpoint also sends the scraper's token Secret
// instead of the scraper's own token file, which user workload monitoring
// refuses.
func setServerName(u *unstructured.Unstructured, ns string, userWorkload bool) error {
	eps, _, err := unstructured.NestedSlice(u.Object, "spec", "endpoints")
	if err != nil {
		return err
	}
	suffix := "." + baseNamespace + ".svc"
	for _, ep := range eps {
		m := ep.(map[string]any)
		name, _, _ := unstructured.NestedString(m, "tlsConfig", "serverName")
		if !strings.HasSuffix(name, suffix) {
			return fmt.Errorf("serverName %q does not end in %s", name, suffix)
		}
		if err := unstructured.SetNestedField(m, strings.TrimSuffix(name, suffix)+"."+ns+".svc", "tlsConfig", "serverName"); err != nil {
			return err
		}
		if userWorkload {
			delete(m, "bearerTokenFile")
			m["authorization"] = map[string]any{
				"type":        "Bearer",
				"credentials": map[string]any{"name": MetricsScraperSecret, "key": "token"},
			}
		}
	}
	return unstructured.SetNestedSlice(u.Object, eps, "spec", "endpoints")
}

// setUserWorkloadPeer makes a metrics NetworkPolicy admit the user-workload
// Prometheus pods instead of the platform ones.
func setUserWorkloadPeer(u *unstructured.Unstructured) error {
	ingress, _, err := unstructured.NestedSlice(u.Object, "spec", "ingress")
	if err != nil {
		return err
	}
	for _, rule := range ingress {
		from, _, _ := unstructured.NestedSlice(rule.(map[string]any), "from")
		for _, peer := range from {
			p := peer.(map[string]any)
			nsName, _, _ := unstructured.NestedString(p, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name")
			instance, _, _ := unstructured.NestedString(p, "podSelector", "matchLabels", "app.kubernetes.io/instance")
			if nsName != "openshift-monitoring" || instance != "k8s" {
				return fmt.Errorf("a peer is not the platform Prometheus (namespace %q, instance %q)", nsName, instance)
			}
			if err := unstructured.SetNestedField(p, uwmNamespace, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); err != nil {
				return err
			}
			if err := unstructured.SetNestedField(p, "user-workload", "podSelector", "matchLabels", "app.kubernetes.io/instance"); err != nil {
				return err
			}
		}
		if err := unstructured.SetNestedSlice(rule.(map[string]any), from, "from"); err != nil {
			return err
		}
	}
	return unstructured.SetNestedSlice(u.Object, ingress, "spec", "ingress")
}

func boolArg(b bool) string { return strconv.FormatBool(b) }

func setDeployment(u *unstructured.Unstructured, s Settings) error {
	containers, _, err := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return err
	}
	if len(containers) != 1 {
		return fmt.Errorf("has %d containers, want 1", len(containers))
	}
	c := containers[0].(map[string]any)
	var args map[string]string
	var resources *corev1.ResourceRequirements
	var image string
	switch u.GetName() {
	case ControllerDeployment:
		image, resources = s.ApplicationImage, s.ControllerResources
		args = map[string]string{
			"--pools":                      strings.Join(s.allPools(), ","),
			"--allocation-pod-image":       s.AllocationPodImage,
			"--product-attribute":          s.ProductAttribute,
			"--card-attribute":             s.CardAttribute,
			"--type-attribute":             s.TypeAttribute,
			"--parent-attribute":           s.ParentAttribute,
			"--driver-version-attribute":   s.DriverVersionAttribute,
			"--cuda-version-attribute":     s.CUDAVersionAttribute,
			"--policy-params":              s.Namespace + "/" + PolicyParamsConfigMap,
			"--packing":                    s.Packing,
			"--serialize-per-pool":         boolArg(s.SerializePerPool),
			"--serialize-timeout":          formatDuration(s.SerializeTimeout),
			"--position-attribute":         s.PositionAttribute,
			"--position-preference":        boolArg(s.PositionPreference),
			"--allocation-pod-tolerations": strings.Join(s.AllocationPodTolerationKeys, ","),
		}
	case PortalDeployment:
		image, resources = s.ApplicationImage, s.PortalResources
		args = map[string]string{
			"--pools":                    strings.Join(s.allPools(), ","),
			"--product-attribute":        s.ProductAttribute,
			"--card-attribute":           s.CardAttribute,
			"--type-attribute":           s.TypeAttribute,
			"--parent-attribute":         s.ParentAttribute,
			"--driver-version-attribute": s.DriverVersionAttribute,
			"--cuda-version-attribute":   s.CUDAVersionAttribute,
		}
		if s.PublicURL != "" {
			// The portal reads its public URL at start: a change rolls it.
			if err := unstructured.SetNestedField(u.Object, s.PublicURL, "spec", "template", "metadata", "annotations", PublicURLAnnotation); err != nil {
				return err
			}
		}
	case ProxyDeployment:
		image, resources = s.OAuthProxyImage, s.ProxyResources
		args = map[string]string{
			"--upstream": "https://" + PortalDeployment + "." + s.Namespace + ".svc:8443",
			"--scope":    proxyScope(s.PoolScope),
		}
		if err := setProxySecrets(u, s); err != nil {
			return err
		}
	case OpenShiftAIName:
		image = s.ApplicationImage // its arguments are fixed
	default:
		return fmt.Errorf("unknown Deployment")
	}
	argList, _, _ := unstructured.NestedStringSlice(c, "args")
	for flag, value := range args {
		i := argIndex(argList, flag)
		if i < 0 {
			return fmt.Errorf("deploy/base no longer passes %s", flag)
		}
		argList[i] = flag + "=" + value
	}
	// Arguments the base may not carry: replaced where it does, else added
	// after its arguments.
	setArg := func(flag, value string) {
		if i := argIndex(argList, flag); i >= 0 {
			argList[i] = flag + "=" + value
		} else {
			argList = append(argList, flag+"="+value)
		}
	}
	if u.GetName() == PortalDeployment {
		flag, value, _ := strings.Cut(alsoAcceptedArg, "=")
		setArg(flag, value)
	}
	// The portal gets it also empty: so it knows that this installation can have
	// managed pools before there is one.
	if u.GetName() == PortalDeployment || u.GetName() == ControllerDeployment && len(s.ManagedPools) > 0 {
		setArg("--managed-pools", managedPoolsArg(s.ManagedPools))
	}
	if (u.GetName() == ControllerDeployment || u.GetName() == PortalDeployment) && s.ExpiryGrace != nil {
		setArg("--expiry-grace", formatDuration(*s.ExpiryGrace))
	}
	// The portal gives the release's stop date on its confirmation page
	// (decision 65); it shows the expiry's from the published status.
	if (u.GetName() == ControllerDeployment || u.GetName() == PortalDeployment) && s.ReleaseStopDelay != nil {
		setArg("--release-stop-delay", formatDuration(*s.ReleaseStopDelay))
	}
	if u.GetName() == ControllerDeployment && s.ExpiryStopDelay != nil {
		setArg("--expiry-stop-delay", formatDuration(*s.ExpiryStopDelay))
	}
	// The base measures nothing. The prometheus source's read Role is not
	// rendered (see OpenGPUaaSActivity).
	if u.GetName() == ControllerDeployment && s.ActivitySource == v1alpha1.ActivitySourcePrometheus {
		setArg("--activity-source", string(v1alpha1.ActivitySourcePrometheus))
		setArg("--activity-url", s.ActivityURL)
		setArg("--activity-namespace", s.ActivityNamespace)
	}
	// The maintenance webhook's Secret, mounted read-only and optional (a
	// missing Secret sends nothing); the operator never reads it.
	if u.GetName() == ControllerDeployment && s.MaintenanceWebhookSecret != "" {
		setArg("--maintenance-webhook-dir", MaintenanceWebhookDir)
		mounts, _, _ := unstructured.NestedSlice(c, "volumeMounts")
		mounts = append(mounts, map[string]any{"name": MaintenanceWebhookVolume, "mountPath": MaintenanceWebhookDir, "readOnly": true})
		if err := unstructured.SetNestedSlice(c, mounts, "volumeMounts"); err != nil {
			return err
		}
		vols, _, _ := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "volumes")
		vols = append(vols, map[string]any{"name": MaintenanceWebhookVolume, "secret": map[string]any{
			"secretName": s.MaintenanceWebhookSecret, "optional": true, "defaultMode": int64(0o440),
		}})
		if err := unstructured.SetNestedSlice(u.Object, vols, "spec", "template", "spec", "volumes"); err != nil {
			return err
		}
	}
	if err := unstructured.SetNestedStringSlice(c, argList, "args"); err != nil {
		return err
	}
	c["image"] = image
	if resources != nil {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(resources)
		if err != nil {
			return err
		}
		c["resources"] = m
	}
	containers[0] = c
	if err := unstructured.SetNestedSlice(u.Object, containers, "spec", "template", "spec", "containers"); err != nil {
		return err
	}
	if len(s.NodeSelector) > 0 {
		if err := unstructured.SetNestedStringMap(u.Object, s.NodeSelector, "spec", "template", "spec", "nodeSelector"); err != nil {
			return err
		}
	}
	if len(s.Tolerations) > 0 {
		tols := make([]any, len(s.Tolerations))
		for i := range s.Tolerations {
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&s.Tolerations[i])
			if err != nil {
				return err
			}
			tols[i] = m
		}
		if err := unstructured.SetNestedSlice(u.Object, tols, "spec", "template", "spec", "tolerations"); err != nil {
			return err
		}
	}
	return nil
}

func argIndex(args []string, flag string) int {
	for i, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return i
		}
	}
	return -1
}

// setProxySecrets names the two Secrets in the proxy's projected volume.
func setProxySecrets(u *unstructured.Unstructured, s Settings) error {
	vols, _, err := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "volumes")
	if err != nil {
		return err
	}
	set := 0
	for _, v := range vols {
		sources, _, _ := unstructured.NestedSlice(v.(map[string]any), "projected", "sources")
		for _, src := range sources {
			sec, ok := src.(map[string]any)["secret"].(map[string]any)
			if !ok {
				continue
			}
			items, _ := sec["items"].([]any)
			if len(items) != 1 {
				continue
			}
			switch items[0].(map[string]any)["key"] {
			case "session_secret":
				sec["name"] = s.SessionSecret
				set++
			case "client_secret":
				sec["name"] = s.OAuthClientSecret
				set++
			}
		}
		if sources == nil {
			continue
		}
		// NestedSlice returns a copy: write the changed sources back.
		if err := unstructured.SetNestedSlice(v.(map[string]any), sources, "projected", "sources"); err != nil {
			return err
		}
	}
	if set != 2 {
		return fmt.Errorf("found %d of the 2 proxy Secrets in the volumes", set)
	}
	return unstructured.SetNestedSlice(u.Object, vols, "spec", "template", "spec", "volumes")
}
