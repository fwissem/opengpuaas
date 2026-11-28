package portal

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// portalManifests is the portal's component of deploy/base.
var portalManifests = filepath.Join("..", "..", "deploy", "base", "portal")

const (
	portalContainer = "portal"
	proxyContainer  = "oauth-proxy"
	servingCertKey  = "service.beta.openshift.io/serving-cert-secret-name"
)

// manifestDocs returns the YAML documents of a file under deploy/base/portal
// that hold an object (comment-only documents are skipped).
func manifestDocs(t *testing.T, name string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(portalManifests, name))
	if err != nil {
		t.Fatal(err)
	}
	var docs [][]byte
	for _, doc := range bytes.Split(data, []byte("\n---")) {
		var obj map[string]any
		if err := yaml.Unmarshal(doc, &obj); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(obj) > 0 {
			docs = append(docs, doc)
		}
	}
	return docs
}

// decodeOne decodes the single object of a manifest file into out.
func decodeOne(t *testing.T, name string, out any) {
	t.Helper()
	docs := manifestDocs(t, name)
	if len(docs) != 1 {
		t.Fatalf("%s holds %d objects, want 1", name, len(docs))
	}
	if err := yaml.UnmarshalStrict(docs[0], out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func container(t *testing.T, dep *appsv1.Deployment, name string) corev1.Container {
	t.Helper()
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("Deployment %s has no container %s", dep.Name, name)
	return corev1.Container{}
}

// hasFlag reports whether args set the flag, as --flag or --flag=value.
func hasFlag(args []string, flag string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		return a == flag || strings.HasPrefix(a, flag+"=")
	})
}

// TestPortalDeployment checks the authentication path and the security
// context of deploy/base/portal/deployment.yaml: the portal listens on
// loopback and takes the identity only from the token the proxy forwards;
// the proxy authenticates every path and forwards the token.
func TestPortalDeployment(t *testing.T) {
	var dep appsv1.Deployment
	decodeOne(t, "deployment.yaml", &dep)
	spec := dep.Spec.Template.Spec
	if len(spec.Containers) != 2 || len(spec.InitContainers) != 0 {
		t.Fatalf("want exactly the containers %s and %s, got %d containers and %d init containers",
			portalContainer, proxyContainer, len(spec.Containers), len(spec.InitContainers))
	}
	if spec.ServiceAccountName != "dra-gpu-portal-portal" {
		t.Errorf("serviceAccountName %q, want dra-gpu-portal-portal", spec.ServiceAccountName)
	}
	if spec.HostNetwork || spec.HostPID || spec.HostIPC {
		t.Error("the portal pod must not use host namespaces")
	}

	portal := container(t, &dep, portalContainer)
	for _, want := range []string{
		"--listen=127.0.0.1:8080",
		"--metrics-bind-address=127.0.0.1:8082",
		"--token-header=X-Forwarded-Access-Token",
		"--user-header=X-Forwarded-User",
	} {
		if !slices.Contains(portal.Args, want) {
			t.Errorf("portal args %v lack %s", portal.Args, want)
		}
	}
	for _, banned := range []string{"--accept-bearer", "--allow-non-loopback"} {
		if hasFlag(portal.Args, banned) {
			t.Errorf("portal args %v set %s", portal.Args, banned)
		}
	}
	// The args must make a valid configuration with a loopback listener.
	cfg := DefaultConfig()
	for _, a := range portal.Args {
		k, v, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		switch k {
		case "listen":
			cfg.Listen = v
		case "health-probe-bind-address":
			cfg.ProbeAddr = v
		case "metrics-bind-address":
			cfg.MetricsAddr = v
		case "opt-in-label":
			cfg.OptInLabel = v
		case "token-header":
			cfg.TokenHeader = v
		case "user-header":
			cfg.UserHeader = v
		}
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("portal args: %v", err)
	}
	if !IsLoopback(cfg.Listen) || !IsLoopback(cfg.MetricsAddr) {
		t.Errorf("user listener %s and metrics listener %s must be loopback", cfg.Listen, cfg.MetricsAddr)
	}
	for _, p := range portal.Ports {
		if p.ContainerPort == 8080 || p.ContainerPort == 8082 {
			t.Errorf("portal exposes loopback port %d", p.ContainerPort)
		}
	}

	proxy := container(t, &dep, proxyContainer)
	for _, want := range []string{
		"--provider=openshift",
		"--https-address=:8443",
		"--http-address=",
		"--upstream=http://127.0.0.1:8080",
		"--openshift-service-account=dra-gpu-portal-portal",
		"--cookie-secret-file=/etc/proxy/secrets/session_secret",
		"--tls-cert=/etc/tls/private/tls.crt",
		"--tls-key=/etc/tls/private/tls.key",
		"--pass-access-token",
		"--pass-user-headers",
	} {
		if !slices.Contains(proxy.Args, want) {
			t.Errorf("oauth-proxy args %v lack %s", proxy.Args, want)
		}
	}
	for _, banned := range []string{
		"--skip-auth-regex", "--skip-auth-preflight", "--openshift-delegate-urls",
		"--bypass-auth-for", "--bypass-auth-except-for", "--pass-user-bearer-token",
		"--cookie-secret", "--client-secret",
	} {
		if hasFlag(proxy.Args, banned) {
			t.Errorf("oauth-proxy args %v set %s", proxy.Args, banned)
		}
	}
	if slices.Contains(proxy.Args, "--cookie-secure=false") || slices.Contains(proxy.Args, "--cookie-httponly=false") {
		t.Errorf("oauth-proxy args %v weaken the session cookie", proxy.Args)
	}
	// The scopes the proxy requests are those the portal requires.
	if !slices.Contains(proxy.Args, "--scope=user:info user:check-access") {
		t.Errorf("oauth-proxy args %v do not request exactly the scopes user:info user:check-access", proxy.Args)
	}

	for _, c := range spec.Containers {
		sc := c.SecurityContext
		switch {
		case sc == nil:
			t.Errorf("container %s has no security context", c.Name)
			continue
		case sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation:
			t.Errorf("container %s: allowPrivilegeEscalation must be false", c.Name)
		case sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot:
			t.Errorf("container %s: runAsNonRoot must be true", c.Name)
		case sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem:
			t.Errorf("container %s: readOnlyRootFilesystem must be true", c.Name)
		case sc.Privileged != nil && *sc.Privileged:
			t.Errorf("container %s is privileged", c.Name)
		case sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(sc.Capabilities.Add) > 0:
			t.Errorf("container %s must drop ALL capabilities and add none", c.Name)
		case sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault:
			t.Errorf("container %s: seccomp profile must be RuntimeDefault", c.Name)
		case sc.RunAsUser != nil:
			t.Errorf("container %s sets runAsUser; OpenShift assigns the uid", c.Name)
		}
		if c.Resources.Requests.Cpu().IsZero() || c.Resources.Requests.Memory().IsZero() ||
			c.Resources.Limits.Cpu().IsZero() || c.Resources.Limits.Memory().IsZero() {
			t.Errorf("container %s lacks CPU or memory requests or limits", c.Name)
		}
		if c.LivenessProbe == nil || c.ReadinessProbe == nil {
			t.Errorf("container %s lacks a liveness or readiness probe", c.Name)
		}
	}

	secrets := map[string]string{}
	for _, v := range spec.Volumes {
		if v.Secret != nil {
			secrets[v.Name] = v.Secret.SecretName
		}
		if v.HostPath != nil {
			t.Errorf("volume %s is a hostPath", v.Name)
		}
	}
	if secrets["tls"] != "dra-gpu-portal-portal-tls" || secrets["session"] != "dra-gpu-portal-portal-session" {
		t.Errorf("secret volumes %v, want tls from dra-gpu-portal-portal-tls and session from dra-gpu-portal-portal-session", secrets)
	}
	for _, m := range portal.VolumeMounts {
		if m.Name == "tls" || m.Name == "session" {
			t.Errorf("the portal container mounts the proxy's secret volume %s", m.Name)
		}
	}
}

// TestPortalServiceAndRoute checks that the Service exposes the proxy only,
// with a service-serving certificate, and that the Route re-encrypts and
// redirects plain HTTP.
func TestPortalServiceAndRoute(t *testing.T) {
	var svc corev1.Service
	decodeOne(t, "service.yaml", &svc)
	if svc.Annotations[servingCertKey] != "dra-gpu-portal-portal-tls" {
		t.Errorf("Service annotation %s = %q, want dra-gpu-portal-portal-tls", servingCertKey, svc.Annotations[servingCertKey])
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 443 || svc.Spec.Ports[0].TargetPort.String() != "https" {
		t.Errorf("Service ports %+v, want only 443 to the proxy's https port", svc.Spec.Ports)
	}
	if svc.Spec.Type != "" && svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("Service type %s, want ClusterIP", svc.Spec.Type)
	}

	var route struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			To struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"to"`
			Port struct {
				TargetPort string `json:"targetPort"`
			} `json:"port"`
			TLS *struct {
				Termination                   string `json:"termination"`
				InsecureEdgeTerminationPolicy string `json:"insecureEdgeTerminationPolicy"`
			} `json:"tls"`
		} `json:"spec"`
	}
	docs := manifestDocs(t, "route.yaml")
	if len(docs) != 1 {
		t.Fatalf("route.yaml holds %d objects, want 1", len(docs))
	}
	if err := yaml.Unmarshal(docs[0], &route); err != nil {
		t.Fatal(err)
	}
	if route.Kind != "Route" || route.Spec.To.Kind != "Service" || route.Spec.To.Name != svc.Name || route.Spec.Port.TargetPort != "https" {
		t.Errorf("Route %+v, want a Route to Service %s port https", route, svc.Name)
	}
	if route.Spec.TLS == nil || route.Spec.TLS.Termination != "reencrypt" || route.Spec.TLS.InsecureEdgeTerminationPolicy != "Redirect" {
		t.Errorf("Route TLS %+v, want reencrypt with insecureEdgeTerminationPolicy Redirect", route.Spec.TLS)
	}

	var sa corev1.ServiceAccount
	decodeOne(t, "serviceaccount.yaml", &sa)
	ref := sa.Annotations["serviceaccounts.openshift.io/oauth-redirectreference.portal"]
	if !strings.Contains(ref, `"kind":"Route"`) || !strings.Contains(ref, `"name":"`+route.Metadata.Name+`"`) {
		t.Errorf("ServiceAccount redirect reference %q does not name the Route %s", ref, route.Metadata.Name)
	}
}

// TestPortalNetworkPolicy checks that the portal pod accepts ingress only
// from the router, on the proxy port, and that the namespace denies the rest.
func TestPortalNetworkPolicy(t *testing.T) {
	docs := manifestDocs(t, "networkpolicy.yaml")
	var defaultDeny, portal *networkingv1.NetworkPolicy
	for _, doc := range docs {
		var np networkingv1.NetworkPolicy
		if err := yaml.UnmarshalStrict(doc, &np); err != nil {
			t.Fatal(err)
		}
		switch np.Name {
		case "dra-gpu-portal-default-deny":
			defaultDeny = &np
		case "dra-gpu-portal-portal":
			portal = &np
		default:
			t.Errorf("unexpected NetworkPolicy %s", np.Name)
		}
	}
	if defaultDeny == nil || len(defaultDeny.Spec.PodSelector.MatchLabels) > 0 || len(defaultDeny.Spec.PodSelector.MatchExpressions) > 0 ||
		len(defaultDeny.Spec.Ingress) > 0 || !slices.Contains(defaultDeny.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
		t.Errorf("want a default-deny ingress policy selecting every pod, got %+v", defaultDeny)
	}
	if portal == nil {
		t.Fatal("no NetworkPolicy dra-gpu-portal-portal")
	}
	var dep appsv1.Deployment
	decodeOne(t, "deployment.yaml", &dep)
	for k, v := range portal.Spec.PodSelector.MatchLabels {
		if dep.Spec.Template.Labels[k] != v {
			t.Errorf("the portal policy selects %s=%s, which the portal pod lacks", k, v)
		}
	}
	if len(portal.Spec.PodSelector.MatchLabels) == 0 {
		t.Error("the portal policy selects every pod")
	}
	if len(portal.Spec.Ingress) != 1 {
		t.Fatalf("portal policy has %d ingress rules, want 1", len(portal.Spec.Ingress))
	}
	rule := portal.Spec.Ingress[0]
	if len(rule.From) != 1 || rule.From[0].PodSelector != nil || rule.From[0].IPBlock != nil || rule.From[0].NamespaceSelector == nil ||
		len(rule.From[0].NamespaceSelector.MatchLabels) != 1 || rule.From[0].NamespaceSelector.MatchLabels["policy-group.network.openshift.io/ingress"] != "" {
		t.Errorf("portal ingress peers %+v, want only the router namespaces", rule.From)
	}
	if _, ok := rule.From[0].NamespaceSelector.MatchLabels["policy-group.network.openshift.io/ingress"]; !ok {
		t.Errorf("portal ingress peers %+v, want only the router namespaces", rule.From)
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != 8443 {
		t.Errorf("portal ingress ports %+v, want only 8443", rule.Ports)
	}
}

// TestPortalRole checks the portal's ClusterRole: exactly the rights of
// docs/architecture.md, section 4, never pods, secrets, configmaps, claims
// or a wildcard.
func TestPortalRole(t *testing.T) {
	var role rbacv1.ClusterRole
	decodeOne(t, "clusterrole.yaml", &role)
	if role.Name != "dra-gpu-portal-portal" || role.AggregationRule != nil {
		t.Fatalf("ClusterRole %s (aggregation %v), want dra-gpu-portal-portal without aggregation", role.Name, role.AggregationRule)
	}
	for k := range role.Labels {
		if strings.HasPrefix(k, "rbac.authorization.k8s.io/aggregate-to-") {
			t.Errorf("the portal role is aggregated (%s)", k)
		}
	}
	read := []string{"get", "list", "watch"}
	want := map[string][]string{
		"resource.k8s.io/resourceslices":            read,
		"resource.k8s.io/deviceclasses":             read,
		"/namespaces":                               read,
		"/resourcequotas":                           read,
		"authentication.k8s.io/tokenreviews":        {"create"},
		"authorization.k8s.io/subjectaccessreviews": {"create"},
		"gaas.dra-gpu-portal.io/gpuassignments":     {"get", "list", "watch", "create", "update", "patch", "delete"},
	}
	banned := []string{"pods", "secrets", "configmaps", "resourceclaims", "resourceclaimtemplates"}
	got := map[string][]string{}
	for _, rule := range role.Rules {
		if len(rule.NonResourceURLs) > 0 || len(rule.ResourceNames) > 0 {
			t.Errorf("rule %+v: no non-resource URLs or resource names expected", rule)
		}
		for _, v := range rule.Verbs {
			if strings.Contains(v, "*") {
				t.Errorf("rule %+v has a wildcard verb", rule)
			}
		}
		for _, g := range rule.APIGroups {
			if strings.Contains(g, "*") {
				t.Errorf("rule %+v has a wildcard API group", rule)
			}
			for _, r := range rule.Resources {
				base, _, _ := strings.Cut(r, "/")
				if strings.Contains(r, "*") || slices.Contains(banned, base) {
					t.Errorf("rule %+v grants %q", rule, r)
				}
				key := g + "/" + r
				got[key] = append(got[key], rule.Verbs...)
			}
		}
	}
	for key, verbs := range got {
		w, ok := want[key]
		if !ok {
			t.Errorf("the portal role grants %v on %s, which it must not have", verbs, key)
			continue
		}
		s := slices.Sorted(slices.Values(slices.Compact(slices.Sorted(slices.Values(verbs)))))
		if !slices.Equal(s, slices.Sorted(slices.Values(w))) {
			t.Errorf("the portal role grants %v on %s, want %v", verbs, key, w)
		}
	}
	for key := range want {
		if _, ok := got[key]; !ok {
			t.Errorf("the portal role lacks %s", key)
		}
	}

	var binding rbacv1.ClusterRoleBinding
	decodeOne(t, "clusterrolebinding.yaml", &binding)
	if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != role.Name ||
		len(binding.Subjects) != 1 || binding.Subjects[0].Kind != rbacv1.ServiceAccountKind ||
		binding.Subjects[0].Name != "dra-gpu-portal-portal" || binding.Subjects[0].Namespace != "dra-gpu-portal" {
		t.Errorf("ClusterRoleBinding %+v, want %s bound to the ServiceAccount dra-gpu-portal/dra-gpu-portal-portal only", binding, role.Name)
	}
}
