package portal

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// These tests read the raw files of deploy/base, which are the source of
// truth: no kustomize library is vendored to render them, so
// TestBaseKustomizationsHaveNoPatches makes sure kustomize changes nothing in
// them but labels and the namespace (overlays may patch; the example overlay
// patches images only).

// baseDir is deploy/base.
var baseDir = filepath.Join("..", "..", "deploy", "base")

const (
	portalContainer = "portal"
	proxyContainer  = "oauth-proxy"
	servingCertKey  = "service.beta.openshift.io/serving-cert-secret-name"
	oauthClientName = "dra-gpu-portal"
	portalSA        = "dra-gpu-portal-portal"
	saMountPath     = "/var/run/secrets/kubernetes.io/serviceaccount"
)

// manifestDocs returns the YAML documents of a file under deploy/base that
// hold an object (comment-only documents are skipped).
func manifestDocs(t *testing.T, name string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(baseDir, name))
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

func portalDeployment(t *testing.T) appsv1.Deployment {
	t.Helper()
	var dep appsv1.Deployment
	decodeOne(t, "portal/deployment.yaml", &dep)
	return dep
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

// parseArgs normalises command-line flags as Go's flag package reads them:
// one or two leading dashes, the value after the first "=", a bare flag
// meaning "true". A flag given twice, or an argument that is not a flag, is
// an error, so a later copy cannot override an asserted value.
func parseArgs(t *testing.T, who string, args []string) map[string]string {
	t.Helper()
	flags := map[string]string{}
	for _, a := range args {
		name, ok := strings.CutPrefix(a, "-")
		if !ok {
			t.Errorf("%s: argument %q is not a flag", who, a)
			continue
		}
		name = strings.TrimPrefix(name, "-")
		name, value, hasValue := strings.Cut(name, "=")
		if !hasValue {
			value = "true"
		}
		if _, dup := flags[name]; dup {
			t.Errorf("%s: flag %s is given more than once", who, name)
		}
		flags[name] = value
	}
	return flags
}

// boolFlag reports the value of a boolean flag, and whether it is set.
func boolFlag(t *testing.T, flags map[string]string, name string) (value, set bool) {
	t.Helper()
	v, set := flags[name]
	if !set {
		return false, false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		t.Errorf("flag %s=%q is not a boolean", name, v)
	}
	return b, true
}

// TestPortalDeployment checks the authentication path of
// deploy/base/portal/deployment.yaml: the portal listens on loopback and
// takes the identity only from the token the proxy forwards; the proxy
// authenticates every path as its own OAuth client and forwards the token.
func TestPortalDeployment(t *testing.T) {
	dep := portalDeployment(t)
	spec := dep.Spec.Template.Spec
	if len(spec.Containers) != 2 || len(spec.InitContainers) != 0 || len(spec.EphemeralContainers) != 0 {
		t.Fatalf("want exactly the containers %s and %s, got %d containers and %d init containers",
			portalContainer, proxyContainer, len(spec.Containers), len(spec.InitContainers))
	}
	if spec.ServiceAccountName != portalSA {
		t.Errorf("serviceAccountName %q, want %s", spec.ServiceAccountName, portalSA)
	}
	if spec.HostNetwork || spec.HostPID || spec.HostIPC {
		t.Error("the portal pod must not use host namespaces")
	}

	portal := container(t, &dep, portalContainer)
	pf := parseArgs(t, portalContainer, portal.Args)
	for k, want := range map[string]string{
		"listen":               "127.0.0.1:8080",
		"metrics-bind-address": "127.0.0.1:8082",
		"token-header":         "X-Forwarded-Access-Token",
		"user-header":          "X-Forwarded-User",
	} {
		if pf[k] != want {
			t.Errorf("portal --%s=%q, want %q", k, pf[k], want)
		}
	}
	for _, banned := range []string{"accept-bearer", "allow-non-loopback"} {
		if _, set := pf[banned]; set {
			t.Errorf("portal args set --%s", banned)
		}
	}
	// The args must make a valid configuration with loopback listeners.
	cfg := DefaultConfig()
	for k, v := range pf {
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
		default:
			t.Errorf("portal flag --%s is not checked here; add it to the test", k)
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
	xf := parseArgs(t, proxyContainer, proxy.Args)
	for k, want := range map[string]string{
		"provider":           "openshift",
		"https-address":      ":8443",
		"http-address":       "",
		"upstream":           "http://127.0.0.1:8080",
		"client-id":          oauthClientName,
		"client-secret-file": "/etc/proxy/secrets/client_secret",
		"cookie-secret-file": "/etc/proxy/secrets/session_secret",
		"tls-cert":           "/etc/tls/private/tls.crt",
		"tls-key":            "/etc/tls/private/tls.key",
		"scope":              "user:info user:check-access",
		"email-domain":       "*",
		"cookie-name":        "__Host-dra-gpu-portal",
		"cookie-samesite":    "lax",
	} {
		if v, set := xf[k]; !set || v != want {
			t.Errorf("oauth-proxy --%s=%q (set %v), want %q", k, v, set, want)
		}
	}
	for name, want := range map[string]bool{
		"pass-access-token": true,
		"pass-user-headers": true,
		"pass-basic-auth":   false,
	} {
		if v, set := boolFlag(t, xf, name); !set || v != want {
			t.Errorf("oauth-proxy --%s=%v (set %v), want %v explicitly", name, v, set, want)
		}
	}
	// Defaults that must not be weakened.
	for _, name := range []string{"cookie-secure", "cookie-httponly"} {
		if v, set := boolFlag(t, xf, name); set && !v {
			t.Errorf("oauth-proxy --%s=false weakens the session cookie", name)
		}
	}
	for _, banned := range []string{
		// Other ways in than the OpenShift login.
		"htpasswd-file", "display-htpasswd-form", "basic-auth-password",
		"skip-auth-regex", "skip-auth-preflight", "bypass-auth-for", "bypass-auth-except-for",
		// Bearer tokens from the client, or login gates that belong to the
		// portal.
		"openshift-delegate-urls", "openshift-sar", "openshift-sar-by-host", "pass-user-bearer-token",
		// The proxy is not the ServiceAccount's OAuth client.
		"openshift-service-account",
		// Secrets inline in the args.
		"cookie-secret", "client-secret",
		// A cookie shared with other hosts, or TLS without verification.
		"cookie-domain", "ssl-insecure-skip-verify", "ssl-upstream-insecure-skip-verify",
	} {
		if _, set := xf[banned]; set {
			t.Errorf("oauth-proxy args set --%s", banned)
		}
	}
	if strings.EqualFold(xf["cookie-samesite"], "none") {
		t.Error("oauth-proxy --cookie-samesite=none")
	}

	// No ServiceAccount token for the pod; the portal container alone
	// mounts one.
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Error("the pod must set automountServiceAccountToken: false")
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range spec.Volumes {
		volumes[v.Name] = v
		if v.HostPath != nil {
			t.Errorf("volume %s is a hostPath", v.Name)
		}
	}
	checkServiceAccountVolume(t, volumes)
	mounts := map[string][]string{} // volume -> containers
	for _, c := range spec.Containers {
		for _, m := range c.VolumeMounts {
			mounts[m.Name] = append(mounts[m.Name], c.Name)
			if m.MountPath == saMountPath && c.Name != portalContainer {
				t.Errorf("container %s mounts a ServiceAccount token path", c.Name)
			}
		}
	}
	if !slices.Equal(mounts["serviceaccount"], []string{portalContainer}) {
		t.Errorf("volume serviceaccount is mounted by %v, want the portal container only", mounts["serviceaccount"])
	}
	var saMount bool
	for _, m := range portal.VolumeMounts {
		saMount = saMount || (m.Name == "serviceaccount" && m.MountPath == saMountPath && m.ReadOnly)
	}
	if !saMount {
		t.Errorf("the portal container must mount volume serviceaccount read-only at %s", saMountPath)
	}
	for _, name := range []string{"tls", "proxy-secrets", "cluster-ca"} {
		if !slices.Equal(mounts[name], []string{proxyContainer}) {
			t.Errorf("volume %s is mounted by %v, want the proxy only", name, mounts[name])
		}
	}
	if v := volumes["tls"]; v.Secret == nil || v.Secret.SecretName != "dra-gpu-portal-portal-tls" {
		t.Errorf("volume tls %+v, want Secret dra-gpu-portal-portal-tls", v.VolumeSource)
	}
	var secretSources []string
	if v := volumes["proxy-secrets"]; v.Projected != nil {
		for _, src := range v.Projected.Sources {
			switch {
			case src.Secret != nil && len(src.Secret.Items) == 1:
				secretSources = append(secretSources, src.Secret.Name+"/"+src.Secret.Items[0].Key+"->"+src.Secret.Items[0].Path)
			default:
				t.Errorf("volume proxy-secrets has an unexpected source %+v", src)
			}
		}
	}
	slices.Sort(secretSources)
	if want := []string{
		"dra-gpu-portal-portal-oauth-client/client_secret->client_secret",
		"dra-gpu-portal-portal-session/session_secret->session_secret",
	}; !slices.Equal(secretSources, want) {
		t.Errorf("volume proxy-secrets projects %v, want %v", secretSources, want)
	}
	// One emptyDir per container.
	for name, v := range volumes {
		if v.EmptyDir != nil && len(mounts[name]) != 1 {
			t.Errorf("emptyDir %s is mounted by %v, want exactly one container", name, mounts[name])
		}
	}
	for _, c := range spec.Containers {
		var own int
		for _, m := range c.VolumeMounts {
			if volumes[m.Name].EmptyDir != nil {
				own++
			}
		}
		if own != 1 {
			t.Errorf("container %s mounts %d emptyDirs, want 1", c.Name, own)
		}
	}
}

// checkServiceAccountVolume checks the portal's projected token volume:
// a token for the default audience, at most an hour, the cluster's root CA
// and the namespace, as client-go's in-cluster configuration expects.
func checkServiceAccountVolume(t *testing.T, volumes map[string]corev1.Volume) {
	t.Helper()
	v, ok := volumes["serviceaccount"]
	if !ok || v.Projected == nil {
		t.Fatal("no projected volume serviceaccount")
	}
	var token, ca, ns bool
	for _, src := range v.Projected.Sources {
		switch {
		case src.ServiceAccountToken != nil:
			s := src.ServiceAccountToken
			token = s.Path == "token" && s.Audience == "" && s.ExpirationSeconds != nil && *s.ExpirationSeconds == 3600
		case src.ConfigMap != nil:
			ca = src.ConfigMap.Name == "kube-root-ca.crt" && len(src.ConfigMap.Items) == 1 &&
				src.ConfigMap.Items[0].Key == "ca.crt" && src.ConfigMap.Items[0].Path == "ca.crt"
		case src.DownwardAPI != nil:
			ns = len(src.DownwardAPI.Items) == 1 && src.DownwardAPI.Items[0].Path == "namespace" &&
				src.DownwardAPI.Items[0].FieldRef != nil && src.DownwardAPI.Items[0].FieldRef.FieldPath == "metadata.namespace"
		default:
			t.Errorf("volume serviceaccount has an unexpected source %+v", src)
		}
	}
	if !token || !ca || !ns || len(v.Projected.Sources) != 3 {
		t.Errorf("volume serviceaccount: token %v (path token, default audience, 3600s), CA %v, namespace %v; want all three and nothing else", token, ca, ns)
	}
}

// TestPortalSecurityContext checks the restricted-v2 settings, resources
// and probes of both containers.
func TestPortalSecurityContext(t *testing.T) {
	dep := portalDeployment(t)
	for _, c := range dep.Spec.Template.Spec.Containers {
		sc := c.SecurityContext
		if sc == nil {
			t.Errorf("container %s has no security context", c.Name)
			continue
		}
		if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
			t.Errorf("container %s: allowPrivilegeEscalation must be false", c.Name)
		}
		if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
			t.Errorf("container %s: runAsNonRoot must be true", c.Name)
		}
		if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
			t.Errorf("container %s: readOnlyRootFilesystem must be true", c.Name)
		}
		if sc.Privileged != nil && *sc.Privileged {
			t.Errorf("container %s is privileged", c.Name)
		}
		if sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(sc.Capabilities.Add) > 0 {
			t.Errorf("container %s must drop ALL capabilities and add none", c.Name)
		}
		if sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
			t.Errorf("container %s: seccomp profile must be RuntimeDefault", c.Name)
		}
		if sc.RunAsUser != nil {
			t.Errorf("container %s sets runAsUser; OpenShift assigns the uid", c.Name)
		}
		if c.Resources.Requests.Cpu().IsZero() || c.Resources.Requests.Memory().IsZero() ||
			c.Resources.Limits.Cpu().IsZero() || c.Resources.Limits.Memory().IsZero() {
			t.Errorf("container %s lacks CPU or memory requests or limits", c.Name)
		}
		if c.LivenessProbe == nil || c.ReadinessProbe == nil {
			t.Errorf("container %s lacks a liveness or readiness probe", c.Name)
		}
		if !strings.HasPrefix(c.Image, "example.invalid/") {
			t.Errorf("container %s image %q: deploy/base uses example.invalid placeholders, the overlay sets the image", c.Name, c.Image)
		}
	}
}

// TestPortalOAuthClient checks the proxy's OAuth client: scope-restricted,
// granted without a prompt, and without a secret or redirect URIs in the
// repository.
func TestPortalOAuthClient(t *testing.T) {
	docs := manifestDocs(t, "portal/oauthclient.yaml")
	if len(docs) != 1 {
		t.Fatalf("oauthclient.yaml holds %d objects, want 1", len(docs))
	}
	var obj map[string]any
	if err := yaml.Unmarshal(docs[0], &obj); err != nil {
		t.Fatal(err)
	}
	var client struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		GrantMethod       string `json:"grantMethod"`
		ScopeRestrictions []struct {
			Literals []string `json:"literals"`
		} `json:"scopeRestrictions"`
	}
	if err := yaml.Unmarshal(docs[0], &client); err != nil {
		t.Fatal(err)
	}
	if client.APIVersion != "oauth.openshift.io/v1" || client.Kind != "OAuthClient" || client.Metadata.Name != oauthClientName || client.Metadata.Namespace != "" {
		t.Errorf("got %s %s %q (namespace %q), want the cluster-scoped OAuthClient %s", client.APIVersion, client.Kind, client.Metadata.Name, client.Metadata.Namespace, oauthClientName)
	}
	if client.GrantMethod != "auto" {
		t.Errorf("grantMethod %q, want auto", client.GrantMethod)
	}
	if len(client.ScopeRestrictions) != 1 || !slices.Equal(client.ScopeRestrictions[0].Literals, []string{"user:info", "user:check-access"}) {
		t.Errorf("scopeRestrictions %+v, want exactly the literals user:info and user:check-access", client.ScopeRestrictions)
	}
	for _, field := range []string{"secret", "additionalSecrets", "redirectURIs", "respondWithChallenges"} {
		if _, set := obj[field]; set {
			t.Errorf("the OAuthClient sets %s; the install step sets the secret and the redirect URI, nothing else may", field)
		}
	}
	// The proxy requests what the client allows.
	dep := portalDeployment(t)
	proxy := container(t, &dep, proxyContainer)
	if xf := parseArgs(t, proxyContainer, proxy.Args); xf["client-id"] != client.Metadata.Name {
		t.Errorf("the proxy's --client-id=%q, want %s", xf["client-id"], client.Metadata.Name)
	}
}

// TestPortalServiceAndRoute checks that the Service exposes the proxy only,
// with a service-serving certificate, and that the Route re-encrypts,
// redirects plain HTTP and sets HSTS.
func TestPortalServiceAndRoute(t *testing.T) {
	var svc corev1.Service
	decodeOne(t, "portal/service.yaml", &svc)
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
			Name        string            `json:"name"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Host string `json:"host"`
			To   struct {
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
	docs := manifestDocs(t, "portal/route.yaml")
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
	if h := route.Metadata.Annotations["haproxy.router.openshift.io/hsts_header"]; h != "max-age=31536000;includeSubDomains" {
		t.Errorf("Route HSTS annotation %q, want max-age=31536000;includeSubDomains", h)
	}
	if route.Spec.Host != "" {
		t.Errorf("Route host %q: deploy/base sets no host", route.Spec.Host)
	}

	var sa corev1.ServiceAccount
	decodeOne(t, "portal/serviceaccount.yaml", &sa)
	for k := range sa.Annotations {
		if strings.HasPrefix(k, "serviceaccounts.openshift.io/oauth-redirect") {
			t.Errorf("ServiceAccount annotation %s: the ServiceAccount is no OAuth client", k)
		}
	}
}

// TestNetworkPolicies checks that the namespace denies ingress by default
// and that the portal pod accepts it only from the router, on the proxy
// port.
func TestNetworkPolicies(t *testing.T) {
	var deny networkingv1.NetworkPolicy
	decodeOne(t, "network/default-deny.yaml", &deny)
	if deny.Name != "dra-gpu-portal-default-deny" || len(deny.Spec.PodSelector.MatchLabels) > 0 || len(deny.Spec.PodSelector.MatchExpressions) > 0 ||
		len(deny.Spec.Ingress) > 0 || !slices.Equal(deny.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
		t.Errorf("want a default-deny ingress policy selecting every pod, got %+v", deny)
	}

	var np networkingv1.NetworkPolicy
	decodeOne(t, "portal/networkpolicy.yaml", &np)
	dep := portalDeployment(t)
	if len(np.Spec.PodSelector.MatchLabels) == 0 || len(np.Spec.PodSelector.MatchExpressions) > 0 {
		t.Error("the portal policy must select the portal pod by labels")
	}
	for k, v := range np.Spec.PodSelector.MatchLabels {
		if dep.Spec.Template.Labels[k] != v {
			t.Errorf("the portal policy selects %s=%s, which the portal pod lacks", k, v)
		}
	}
	if len(np.Spec.Ingress) != 1 {
		t.Fatalf("portal policy has %d ingress rules, want 1", len(np.Spec.Ingress))
	}
	rule := np.Spec.Ingress[0]
	if len(rule.From) != 1 || rule.From[0].PodSelector != nil || rule.From[0].IPBlock != nil || rule.From[0].NamespaceSelector == nil ||
		len(rule.From[0].NamespaceSelector.MatchExpressions) > 0 || len(rule.From[0].NamespaceSelector.MatchLabels) != 1 {
		t.Fatalf("portal ingress peers %+v, want only the router namespaces", rule.From)
	}
	if v, ok := rule.From[0].NamespaceSelector.MatchLabels["policy-group.network.openshift.io/ingress"]; !ok || v != "" {
		t.Errorf("portal ingress peers %+v, want only the router namespaces", rule.From)
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != 8443 {
		t.Errorf("portal ingress ports %+v, want only 8443", rule.Ports)
	}
}

// TestBaseKustomizationsHaveNoPatches keeps the raw files of deploy/base the
// source of truth for the tests above: no kustomization under deploy/base
// patches, replaces, generates or rewrites images.
func TestBaseKustomizationsHaveNoPatches(t *testing.T) {
	n := 0
	err := filepath.WalkDir(baseDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "kustomization.yaml" {
			return err
		}
		n++
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var k map[string]any
		if err := yaml.Unmarshal(data, &k); err != nil {
			return err
		}
		for _, field := range []string{
			"patches", "patchesStrategicMerge", "patchesJson6902", "replacements", "images", "replicas",
			"transformers", "generators", "configMapGenerator", "secretGenerator", "components",
			"commonLabels", "commonAnnotations", "namePrefix", "nameSuffix", "helmCharts", "openapi", "configurations",
		} {
			if _, set := k[field]; set {
				t.Errorf("%s sets %s; deploy/base kustomizations may set only resources, labels and the namespace", path, field)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n < 3 {
		t.Fatalf("found %d kustomizations under %s", n, baseDir)
	}
	var base struct {
		Resources []string `json:"resources"`
	}
	data, err := os.ReadFile(filepath.Join(baseDir, "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &base); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"network", "portal"} {
		if !slices.Contains(base.Resources, want) {
			t.Errorf("deploy/base/kustomization.yaml does not list %s", want)
		}
	}
}

// TestPortalRole checks the portal's ClusterRole: exactly the rights of
// docs/architecture.md, section 4, never pods, secrets, configmaps, claims
// or a wildcard.
func TestPortalRole(t *testing.T) {
	var role rbacv1.ClusterRole
	decodeOne(t, "portal/clusterrole.yaml", &role)
	if role.Name != portalSA || role.AggregationRule != nil {
		t.Fatalf("ClusterRole %s (aggregation %v), want %s without aggregation", role.Name, role.AggregationRule, portalSA)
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
		s := slices.Compact(slices.Sorted(slices.Values(verbs)))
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
	decodeOne(t, "portal/clusterrolebinding.yaml", &binding)
	if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != role.Name ||
		len(binding.Subjects) != 1 || binding.Subjects[0].Kind != rbacv1.ServiceAccountKind ||
		binding.Subjects[0].Name != portalSA || binding.Subjects[0].Namespace != "dra-gpu-portal" {
		t.Errorf("ClusterRoleBinding %+v, want %s bound to the ServiceAccount dra-gpu-portal/%s only", binding, role.Name, portalSA)
	}
}
