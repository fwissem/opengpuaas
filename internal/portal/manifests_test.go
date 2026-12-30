package portal

import (
	"bytes"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/sysns"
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
	oauthClientName = "opengpuaas"
	portalSA        = "opengpuaas-portal"
	proxySA         = "opengpuaas-proxy"
	// publicURLConfigMap holds the public URL, written by the install step.
	publicURLConfigMap = "opengpuaas-portal-config"
)

// TestBaseShipsNoPublicURL checks that no file under deploy/base holds the
// ConfigMap of the public URL: applying the base again must never overwrite
// the value the install step wrote.
func TestBaseShipsNoPublicURL(t *testing.T) {
	t.Parallel()
	err := filepath.WalkDir(baseDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		rel, _ := filepath.Rel(baseDir, path)
		for _, doc := range manifestDocs(t, rel) {
			var obj struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Data map[string]string `json:"data"`
			}
			if err := yaml.Unmarshal(doc, &obj); err != nil {
				t.Fatalf("%s: %v", rel, err)
			}
			if obj.Kind == "ConfigMap" && obj.Metadata.Name == publicURLConfigMap {
				t.Errorf("%s ships the ConfigMap %s: re-applying the base would overwrite the public URL", rel, publicURLConfigMap)
			}
			if _, ok := obj.Data["publicURL"]; ok {
				t.Errorf("%s: %s %s sets publicURL", rel, obj.Kind, obj.Metadata.Name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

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

func proxyDeployment(t *testing.T) appsv1.Deployment {
	t.Helper()
	var dep appsv1.Deployment
	decodeOne(t, "portal/proxy-deployment.yaml", &dep)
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

// onlyContainer checks that dep's pod has exactly one container, name, no
// init or ephemeral containers and no host namespaces, and runs as sa.
func onlyContainer(t *testing.T, dep *appsv1.Deployment, name, sa string) corev1.Container {
	t.Helper()
	spec := dep.Spec.Template.Spec
	if len(spec.Containers) != 1 || spec.Containers[0].Name != name || len(spec.InitContainers) != 0 || len(spec.EphemeralContainers) != 0 {
		t.Fatalf("Deployment %s: want exactly the container %s", dep.Name, name)
	}
	if spec.ServiceAccountName != sa {
		t.Errorf("Deployment %s: serviceAccountName %q, want %s", dep.Name, spec.ServiceAccountName, sa)
	}
	if spec.HostNetwork || spec.HostPID || spec.HostIPC {
		t.Errorf("Deployment %s must not use host namespaces", dep.Name)
	}
	for _, v := range spec.Volumes {
		if v.HostPath != nil {
			t.Errorf("Deployment %s: volume %s is a hostPath", dep.Name, v.Name)
		}
	}
	return spec.Containers[0]
}

// mountsOf maps each volume mounted by c to its volume and mount.
func mountsOf(t *testing.T, dep *appsv1.Deployment, c corev1.Container) map[string]corev1.VolumeMount {
	t.Helper()
	volumes := map[string]bool{}
	for _, v := range dep.Spec.Template.Spec.Volumes {
		volumes[v.Name] = true
	}
	m := map[string]corev1.VolumeMount{}
	for _, vm := range c.VolumeMounts {
		if !volumes[vm.Name] {
			t.Errorf("container %s mounts the unknown volume %s", c.Name, vm.Name)
		}
		m[vm.Name] = vm
	}
	if len(m) != len(volumes) {
		t.Errorf("Deployment %s has %d volumes but its container mounts %d", dep.Name, len(volumes), len(m))
	}
	return m
}

func volume(dep *appsv1.Deployment, name string) corev1.Volume {
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name == name {
			return v
		}
	}
	return corev1.Volume{}
}

// TestPortalDeployment checks deploy/base/portal/deployment.yaml: the
// portal serves its user listener over TLS with the service-serving
// certificate, takes the identity only from the token the proxy forwards,
// and holds the portal's ServiceAccount.
func TestPortalDeployment(t *testing.T) {
	t.Parallel()
	dep := portalDeployment(t)
	portal := onlyContainer(t, &dep, portalContainer, portalSA)
	if !slices.Equal(portal.Command, []string{"/usr/local/bin/portal"}) {
		t.Errorf("portal command %v, want exactly [/usr/local/bin/portal]", portal.Command)
	}
	// Its configuration is its args, but for the public URL, which the
	// install step writes into a ConfigMap the base does not ship.
	if len(portal.EnvFrom) > 0 {
		t.Error("the portal container sets envFrom; its configuration is its args")
	}
	if len(portal.Env) != 1 {
		t.Errorf("the portal container sets %d environment variables, want only %s", len(portal.Env), PublicURLEnv)
	} else if e := portal.Env[0]; e.Name != PublicURLEnv || e.Value != "" || e.ValueFrom == nil || e.ValueFrom.ConfigMapKeyRef == nil ||
		e.ValueFrom.ConfigMapKeyRef.Name != publicURLConfigMap || e.ValueFrom.ConfigMapKeyRef.Key != "publicURL" ||
		e.ValueFrom.ConfigMapKeyRef.Optional == nil || !*e.ValueFrom.ConfigMapKeyRef.Optional {
		t.Errorf("portal env %+v, want %s from ConfigMap %s key publicURL, optional", e, PublicURLEnv, publicURLConfigMap)
	}
	if dep.Spec.Template.Spec.AutomountServiceAccountToken != nil && !*dep.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Error("the portal needs its ServiceAccount token")
	}
	pf := parseArgs(t, portalContainer, portal.Args)
	for k, want := range map[string]string{
		"listen":                    ":8443",
		"allow-non-loopback":        "true",
		"tls-cert-file":             "/etc/tls/private/tls.crt",
		"tls-key-file":              "/etc/tls/private/tls.key",
		"health-probe-bind-address": ":8081",
		"metrics-bind-address":      ":8444",
		"metrics-tls-cert-file":     "/etc/metrics/tls/tls.crt",
		"metrics-tls-key-file":      "/etc/metrics/tls/tls.key",
		"token-header":              "X-Forwarded-Access-Token",
		"user-header":               "X-Forwarded-User",
		"oauth-client":              oauthClientName,
		"pools":                     "gpu-a.example.com,gpu-b.example.com,gpu-c.example.com",
		"product-attribute":         "model",
		"card-attribute":            "uuid",
		"type-attribute":            "type",
		"parent-attribute":          "parentUUID",
		"driver-version-attribute":  "driverVersion",
		"cuda-version-attribute":    "cudaDriverVersion",
		// The defaults written out, in the slots of --max-duration and
		// --default-duration (the Timed durations are per level since 7k2),
		// so the entries the example overlay patches by position stay.
		"request-timeout": DefaultRequestTimeout.String(),
		"sar-cache-ttl":   DefaultSARCacheTTL.String(),
	} {
		if v, set := pf[k]; !set || v != want {
			t.Errorf("portal --%s=%q (set %v), want %q", k, v, set, want)
		}
	}
	// The overlay patches these three by position: they must be the three
	// entries at 10, 11 and 12, so that a patch cannot overwrite a security
	// flag, and the security flags must all still be there.
	for i, prefix := range map[int]string{10: "--pools=", 11: "--product-attribute=", 12: "--card-attribute="} {
		if len(portal.Args) <= i || !strings.HasPrefix(portal.Args[i], prefix) {
			t.Errorf("portal args[%d] must start with %s", i, prefix)
		}
	}
	for _, prefix := range []string{"--listen=", "--allow-non-loopback", "--tls-cert-file=", "--tls-key-file=", "--token-header=", "--user-header=", "--oauth-client=",
		"--metrics-bind-address=", "--metrics-tls-cert-file=", "--metrics-tls-key-file="} {
		if !slices.ContainsFunc(portal.Args, func(a string) bool { return strings.HasPrefix(a, prefix) }) {
			t.Errorf("portal args lack %s", prefix)
		}
	}
	if _, set := pf["accept-bearer"]; set {
		t.Error("portal args set --accept-bearer")
	}
	// The args must make a valid configuration: TLS on the user listener,
	// and on the metrics listener, which has a port of its own.
	cfg := DefaultConfig()
	for k, v := range pf {
		switch k {
		case "pools":
			cfg.Pools = controller.ParsePools(v)
		case "product-attribute":
			cfg.ProductAttribute = v
		case "card-attribute":
			cfg.CardAttribute = v
		case "type-attribute":
			cfg.TypeAttribute = v
		case "parent-attribute":
			cfg.ParentAttribute = v
		case "driver-version-attribute":
			cfg.DriverVersionAttribute = v
		case "cuda-version-attribute":
			cfg.CUDAVersionAttribute = v
		case "policy-params":
			cfg.PolicyParams, _ = controller.ParsePolicyParams(v)
		case "listen":
			cfg.Listen = v
		case "allow-non-loopback":
			b, _ := boolFlag(t, pf, k)
			cfg.AllowNonLoopback = b
		case "tls-cert-file":
			cfg.TLSCertFile = v
		case "tls-key-file":
			cfg.TLSKeyFile = v
		case "health-probe-bind-address":
			cfg.ProbeAddr = v
		case "metrics-bind-address":
			cfg.MetricsAddr = v
		case "metrics-tls-cert-file":
			cfg.MetricsTLSCertFile = v
		case "metrics-tls-key-file":
			cfg.MetricsTLSKeyFile = v
		case "token-header":
			cfg.TokenHeader = v
		case "user-header":
			cfg.UserHeader = v
		case "oauth-client":
			cfg.OAuthClient = v
		case "request-timeout", "sar-cache-ttl":
			d, err := time.ParseDuration(v)
			if err != nil {
				t.Errorf("portal --%s=%q: %v", k, v, err)
			}
			if k == "request-timeout" {
				cfg.RequestTimeout = d
			} else {
				cfg.SARCacheTTL = d
			}
		default:
			t.Errorf("portal flag --%s is not checked here; add it to the test", k)
		}
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("portal args: %v", err)
	}
	// The operator starts the same portal for managed pools.
	cfg.ManagedPoolsSet = true
	if err := cfg.Validate(); err != nil {
		t.Errorf("portal args with managed pools: %v", err)
	}
	// The metrics listener is never the user listener: its own port, and
	// TLS with its own certificate.
	if samePort(cfg.MetricsAddr, cfg.Listen) || cfg.MetricsTLSCertFile == cfg.TLSCertFile || cfg.MetricsTLSKeyFile == cfg.TLSKeyFile {
		t.Errorf("metrics listener %s (%s) must not share the user listener %s (%s) or its certificate", cfg.MetricsAddr, cfg.MetricsTLSCertFile, cfg.Listen, cfg.TLSCertFile)
	}
	ports := map[string]int32{}
	for _, p := range portal.Ports {
		ports[p.Name] = p.ContainerPort
	}
	if len(ports) != 3 || ports["https"] != 8443 || ports["health"] != 8081 || ports["metrics"] != 8444 {
		t.Errorf("portal ports %v, want https 8443, health 8081 and metrics 8444 only", ports)
	}
	if _, port, _ := net.SplitHostPort(cfg.MetricsAddr); port != strconv.Itoa(int(ports["metrics"])) {
		t.Errorf("portal --metrics-bind-address %s does not listen on the metrics container port %d", cfg.MetricsAddr, ports["metrics"])
	}

	mounts := mountsOf(t, &dep, portal)
	if m := mounts["tls"]; m.MountPath != "/etc/tls/private" || !m.ReadOnly {
		t.Errorf("portal mounts tls at %q (read-only %v), want /etc/tls/private read-only", m.MountPath, m.ReadOnly)
	}
	if v := volume(&dep, "tls"); v.Secret == nil || v.Secret.SecretName != "opengpuaas-portal-tls" {
		t.Errorf("portal volume tls %+v, want Secret opengpuaas-portal-tls", v.VolumeSource)
	}
	if m := mounts["metrics-tls"]; m.MountPath != "/etc/metrics/tls" || !m.ReadOnly {
		t.Errorf("portal mounts metrics-tls at %q (read-only %v), want /etc/metrics/tls read-only", m.MountPath, m.ReadOnly)
	}
	if v := volume(&dep, "metrics-tls"); v.Secret == nil || v.Secret.SecretName != "opengpuaas-portal-metrics-tls" {
		t.Errorf("portal volume metrics-tls %+v, want Secret opengpuaas-portal-metrics-tls", v.VolumeSource)
	}
	if v := volume(&dep, "tmp"); v.EmptyDir == nil {
		t.Error("portal volume tmp must be an emptyDir")
	}
	for name := range mounts {
		if name != "tls" && name != "metrics-tls" && name != "tmp" {
			t.Errorf("portal mounts the unexpected volume %s", name)
		}
	}
}

// TestProxyDeployment checks deploy/base/portal/proxy-deployment.yaml: the
// proxy authenticates every path as its own OAuth client, forwards the token
// over verified TLS to the portal, and runs with a ServiceAccount that holds
// no role.
func TestProxyDeployment(t *testing.T) {
	t.Parallel()
	dep := proxyDeployment(t)
	proxy := onlyContainer(t, &dep, proxyContainer, proxySA)
	xf := parseArgs(t, proxyContainer, proxy.Args)
	if len(proxy.Command) > 0 {
		t.Errorf("proxy command %v, want the image's entrypoint", proxy.Command)
	}
	if len(proxy.Env) > 0 || len(proxy.EnvFrom) > 0 {
		t.Error("the proxy container sets environment variables; its configuration is its args")
	}
	wantValues := map[string]string{
		"provider":           "openshift",
		"https-address":      ":8443",
		"http-address":       "",
		"upstream":           "https://opengpuaas-portal.opengpuaas.svc:8443",
		"upstream-ca":        "/etc/proxy/upstream-ca/service-ca.crt",
		"client-id":          oauthClientName,
		"client-secret-file": "/etc/proxy/secrets/client_secret",
		"cookie-secret-file": "/etc/proxy/secrets/session_secret",
		"tls-cert":           "/etc/tls/private/tls.crt",
		"tls-key":            "/etc/tls/private/tls.key",
		// The scopes the portal requires (decision 24: the labeler role scope
		// too), space-separated.
		"scope":           strings.Join(auth.ParseScopes(auth.DefaultRequiredScopes), " "),
		"email-domain":    "*",
		"cookie-name":     "opengpuaas",
		"cookie-samesite": "lax",
	}
	wantBools := map[string]bool{
		"pass-access-token":    true,
		"pass-user-headers":    true,
		"pass-basic-auth":      false,
		"skip-provider-button": true,
	}
	// Allowlist: every flag the proxy gets is asserted here (cookie-expire
	// is free to tune).
	for k := range xf {
		_, isValue := wantValues[k]
		_, isBool := wantBools[k]
		if !isValue && !isBool && k != "cookie-expire" {
			t.Errorf("oauth-proxy flag --%s is not on the allowlist of this test", k)
		}
	}
	for k, want := range wantValues {
		if v, set := xf[k]; !set || v != want {
			t.Errorf("oauth-proxy --%s=%q (set %v), want %q", k, v, set, want)
		}
	}
	for name, want := range wantBools {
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
	if len(proxy.Ports) != 1 || proxy.Ports[0].Name != "https" || proxy.Ports[0].ContainerPort != 8443 {
		t.Errorf("proxy ports %+v, want https 8443 only", proxy.Ports)
	}

	mounts := mountsOf(t, &dep, proxy)
	for name, path := range map[string]string{
		"tls":           "/etc/tls/private",
		"proxy-secrets": "/etc/proxy/secrets",
		"upstream-ca":   "/etc/proxy/upstream-ca",
		"tmp":           "/tmp",
	} {
		if m, ok := mounts[name]; !ok || m.MountPath != path || (name != "tmp" && !m.ReadOnly) {
			t.Errorf("proxy mount %s = %+v, want %s (read-only unless tmp)", name, m, path)
		}
	}
	if len(mounts) != 4 {
		t.Errorf("proxy mounts %d volumes, want 4", len(mounts))
	}
	if v := volume(&dep, "tls"); v.Secret == nil || v.Secret.SecretName != "opengpuaas-proxy-tls" {
		t.Errorf("proxy volume tls %+v, want Secret opengpuaas-proxy-tls", v.VolumeSource)
	}
	if v := volume(&dep, "upstream-ca"); v.ConfigMap == nil || v.ConfigMap.Name != "openshift-service-ca.crt" ||
		len(v.ConfigMap.Items) != 1 || v.ConfigMap.Items[0].Key != "service-ca.crt" || v.ConfigMap.Items[0].Path != "service-ca.crt" {
		t.Errorf("proxy volume upstream-ca %+v, want service-ca.crt of ConfigMap openshift-service-ca.crt", v.VolumeSource)
	}
	var secretSources []string
	if v := volume(&dep, "proxy-secrets"); v.Projected != nil {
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
		"opengpuaas-portal-oauth-client/client_secret->client_secret",
		"opengpuaas-portal-session/session_secret->session_secret",
	}; !slices.Equal(secretSources, want) {
		t.Errorf("volume proxy-secrets projects %v, want %v", secretSources, want)
	}
	if v := volume(&dep, "tmp"); v.EmptyDir == nil {
		t.Error("proxy volume tmp must be an emptyDir")
	}

	// The upstream is the portal's Service, on its TLS port.
	var svc corev1.Service
	decodeOne(t, "portal/portal-service.yaml", &svc)
	if want := "https://" + svc.Name + ".opengpuaas.svc:8443"; xf["upstream"] != want || len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8443 {
		t.Errorf("proxy --upstream=%s, portal Service %s ports %+v; want %s", xf["upstream"], svc.Name, svc.Spec.Ports, want)
	}
}

// reachesProxy reports whether a binding subject covers the proxy's
// ServiceAccount: the account itself, its user name, or a group it belongs
// to.
func reachesProxy(s rbacv1.Subject) bool {
	switch s.Kind {
	case rbacv1.ServiceAccountKind:
		return s.Name == proxySA && (s.Namespace == "" || s.Namespace == "opengpuaas")
	case rbacv1.UserKind:
		return s.Name == "system:serviceaccount:opengpuaas:"+proxySA
	case rbacv1.GroupKind:
		return slices.Contains([]string{"system:serviceaccounts:opengpuaas", "system:serviceaccounts", "system:authenticated"}, s.Name)
	}
	return false
}

// TestProxyHoldsNoRole checks that no role binding under deploy/ names the
// proxy's ServiceAccount, and that the portal's ClusterRole is bound to the
// portal's ServiceAccount only.
func TestProxyHoldsNoRole(t *testing.T) {
	t.Parallel()
	n := 0
	err := filepath.WalkDir(filepath.Join(baseDir, ".."), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, doc := range bytes.Split(data, []byte("\n---")) {
			var head struct {
				Kind string `json:"kind"`
			}
			if err := yaml.Unmarshal(doc, &head); err != nil || (head.Kind != "RoleBinding" && head.Kind != "ClusterRoleBinding") {
				continue
			}
			n++
			var b rbacv1.ClusterRoleBinding // a RoleBinding has the same fields
			if err := yaml.Unmarshal(doc, &b); err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			for _, s := range b.Subjects {
				if reachesProxy(s) {
					t.Errorf("%s %s (%s) binds %s to %s %s, which covers the proxy's ServiceAccount; it must hold no role", head.Kind, b.Name, path, b.RoleRef.Name, s.Kind, s.Name)
				}
				if b.RoleRef.Name == portalSA && (s.Kind != rbacv1.ServiceAccountKind || s.Name != portalSA || s.Namespace != "opengpuaas") {
					t.Errorf("%s %s binds the portal's ClusterRole to %s %s", head.Kind, b.Name, s.Kind, s.Name)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no role binding found under deploy/")
	}
	var sa corev1.ServiceAccount
	decodeOne(t, "portal/proxy-serviceaccount.yaml", &sa)
	if sa.Name != proxySA {
		t.Errorf("proxy ServiceAccount %q, want %s", sa.Name, proxySA)
	}
}

// TestPortalSecurityContext checks the restricted-v2 settings, resources
// and probes of both Deployments.
func TestPortalSecurityContext(t *testing.T) {
	t.Parallel()
	for _, dep := range []appsv1.Deployment{portalDeployment(t), proxyDeployment(t)} {
		if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
			t.Errorf("Deployment %s: want one replica", dep.Name)
		}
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
}

// TestPortalOAuthClient checks the proxy's OAuth client: scope-restricted,
// granted without a prompt, and without a secret or redirect URIs in the
// repository.
func TestPortalOAuthClient(t *testing.T) {
	t.Parallel()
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
		GrantMethod              string `json:"grantMethod"`
		AccessTokenMaxAgeSeconds *int32 `json:"accessTokenMaxAgeSeconds"`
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
	if client.AccessTokenMaxAgeSeconds == nil || *client.AccessTokenMaxAgeSeconds != 28800 {
		t.Errorf("accessTokenMaxAgeSeconds %v, want 28800 (8 hours)", client.AccessTokenMaxAgeSeconds)
	}
	// Exactly the scopes the portal requires: the two literals and the
	// labeler role scope (decision 24), which cannot escalate. A wider
	// restriction would let the proxy mint wider tokens.
	gotRestrictions, err := yaml.Marshal(obj["scopeRestrictions"])
	if err != nil {
		t.Fatal(err)
	}
	wantRestrictions, err := yaml.Marshal([]any{
		map[string]any{"literals": []string{"user:info", "user:check-access"}},
		map[string]any{"clusterRole": map[string]any{
			"roleNames": []string{auth.LabelerRole}, "namespaces": []string{"*"}, "allowEscalation": false,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotRestrictions, wantRestrictions) {
		t.Errorf("scopeRestrictions\n%s\nwant exactly\n%s", gotRestrictions, wantRestrictions)
	}
	if want := []string{"user:info", "user:check-access", "role:" + auth.LabelerRole + ":*"}; !slices.Equal(auth.ParseScopes(auth.DefaultRequiredScopes), want) {
		t.Errorf("the portal's default required scopes %q, want %v: the proxy asks for them and the OAuthClient allows them", auth.DefaultRequiredScopes, want)
	}
	for _, field := range []string{"secret", "additionalSecrets", "redirectURIs", "respondWithChallenges"} {
		if _, set := obj[field]; set {
			t.Errorf("the OAuthClient sets %s; the install step sets the secret and the redirect URI, nothing else may", field)
		}
	}
	dep := proxyDeployment(t)
	proxy := container(t, &dep, proxyContainer)
	if xf := parseArgs(t, proxyContainer, proxy.Args); xf["client-id"] != client.Metadata.Name {
		t.Errorf("the proxy's --client-id=%q, want %s", xf["client-id"], client.Metadata.Name)
	}
	// The portal accepts only this client's tokens.
	pdep := portalDeployment(t)
	portal := container(t, &pdep, portalContainer)
	if pf := parseArgs(t, portalContainer, portal.Args); pf["oauth-client"] != client.Metadata.Name {
		t.Errorf("the portal's --oauth-client=%q, want %s", pf["oauth-client"], client.Metadata.Name)
	}
}

// checkService checks a Service: one port to the pod's https port, the
// serving-cert annotation, ClusterIP, and a selector matching the pods.
func checkService(t *testing.T, file string, port int32, secret string, dep appsv1.Deployment) corev1.Service {
	t.Helper()
	var svc corev1.Service
	decodeOne(t, file, &svc)
	if svc.Annotations[servingCertKey] != secret {
		t.Errorf("Service %s annotation %s = %q, want %s", svc.Name, servingCertKey, svc.Annotations[servingCertKey], secret)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != port || svc.Spec.Ports[0].TargetPort.String() != "https" {
		t.Errorf("Service %s ports %+v, want only %d to the https port", svc.Name, svc.Spec.Ports, port)
	}
	if svc.Spec.Type != "" && svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("Service %s type %s, want ClusterIP", svc.Name, svc.Spec.Type)
	}
	if len(svc.Spec.Selector) == 0 {
		t.Errorf("Service %s selects nothing", svc.Name)
	}
	for k, v := range svc.Spec.Selector {
		if dep.Spec.Template.Labels[k] != v {
			t.Errorf("Service %s selects %s=%s, which the pods of %s lack", svc.Name, k, v, dep.Name)
		}
	}
	return svc
}

// TestPortalServicesAndRoute checks that the Route targets the proxy's
// Service, re-encrypts, redirects plain HTTP and sets HSTS, and that the
// portal's Service carries its own serving certificate.
func TestPortalServicesAndRoute(t *testing.T) {
	t.Parallel()
	proxySvc := checkService(t, "portal/service.yaml", 443, "opengpuaas-proxy-tls", proxyDeployment(t))
	checkService(t, "portal/portal-service.yaml", 8443, "opengpuaas-portal-tls", portalDeployment(t))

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
	if route.Kind != "Route" || route.Spec.To.Kind != "Service" || route.Spec.To.Name != proxySvc.Name || route.Spec.Port.TargetPort != "https" {
		t.Errorf("Route %+v, want a Route to Service %s port https", route, proxySvc.Name)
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

	for _, file := range []string{"portal/serviceaccount.yaml", "portal/proxy-serviceaccount.yaml"} {
		var sa corev1.ServiceAccount
		decodeOne(t, file, &sa)
		for k := range sa.Annotations {
			if strings.HasPrefix(k, "serviceaccounts.openshift.io/oauth-redirect") {
				t.Errorf("ServiceAccount %s annotation %s: no ServiceAccount is an OAuth client", sa.Name, k)
			}
		}
	}
}

// TestNetworkPolicies checks that the namespace denies ingress by default,
// that the proxy accepts it only from the router and the portal only from
// the proxy, each on port 8443.
func TestNetworkPolicies(t *testing.T) {
	t.Parallel()
	var deny networkingv1.NetworkPolicy
	decodeOne(t, "network/default-deny.yaml", &deny)
	if deny.Name != "opengpuaas-default-deny" || len(deny.Spec.PodSelector.MatchLabels) > 0 || len(deny.Spec.PodSelector.MatchExpressions) > 0 ||
		len(deny.Spec.Ingress) > 0 || !slices.Equal(deny.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
		t.Errorf("want a default-deny ingress policy selecting every pod, got %+v", deny)
	}

	policies := map[string]networkingv1.NetworkPolicy{}
	for _, doc := range manifestDocs(t, "portal/networkpolicy.yaml") {
		var np networkingv1.NetworkPolicy
		if err := yaml.UnmarshalStrict(doc, &np); err != nil {
			t.Fatal(err)
		}
		policies[np.Name] = np
	}
	if len(policies) != 2 {
		t.Fatalf("portal/networkpolicy.yaml holds %d policies, want 2", len(policies))
	}
	proxy, portal := proxyDeployment(t), portalDeployment(t)
	// rule returns the single ingress rule of the policy selecting dep's pods.
	rule := func(name string, dep appsv1.Deployment) networkingv1.NetworkPolicyIngressRule {
		np, ok := policies[name]
		if !ok {
			t.Fatalf("no NetworkPolicy %s", name)
		}
		if len(np.Spec.PodSelector.MatchLabels) == 0 || len(np.Spec.PodSelector.MatchExpressions) > 0 {
			t.Errorf("%s must select pods by labels", name)
		}
		for k, v := range np.Spec.PodSelector.MatchLabels {
			if dep.Spec.Template.Labels[k] != v {
				t.Errorf("%s selects %s=%s, which the pods of %s lack", name, k, v, dep.Name)
			}
		}
		if len(np.Spec.Ingress) != 1 {
			t.Fatalf("%s has %d ingress rules, want 1", name, len(np.Spec.Ingress))
		}
		r := np.Spec.Ingress[0]
		if len(r.Ports) != 1 || r.Ports[0].Port == nil || r.Ports[0].Port.IntValue() != 8443 ||
			r.Ports[0].EndPort != nil || r.Ports[0].Protocol == nil || *r.Ports[0].Protocol != corev1.ProtocolTCP {
			t.Errorf("%s ports %+v, want only TCP 8443, no port range", name, r.Ports)
		}
		if len(r.From) != 1 || r.From[0].IPBlock != nil {
			t.Fatalf("%s peers %+v, want exactly one selector peer", name, r.From)
		}
		return r
	}

	r := rule("opengpuaas-proxy", proxy)
	if p := r.From[0]; p.PodSelector != nil || p.NamespaceSelector == nil || len(p.NamespaceSelector.MatchExpressions) > 0 ||
		len(p.NamespaceSelector.MatchLabels) != 1 {
		t.Errorf("proxy peers %+v, want only the router namespaces", r.From)
	} else if v, ok := p.NamespaceSelector.MatchLabels["policy-group.network.openshift.io/ingress"]; !ok || v != "" {
		t.Errorf("proxy peers %+v, want only the router namespaces", r.From)
	}

	r = rule("opengpuaas-portal", portal)
	p := r.From[0]
	if p.NamespaceSelector != nil || p.PodSelector == nil || len(p.PodSelector.MatchLabels) == 0 || len(p.PodSelector.MatchExpressions) > 0 {
		t.Fatalf("portal peers %+v, want only the proxy's pods in this namespace", r.From)
	}
	for k, v := range p.PodSelector.MatchLabels {
		if proxy.Spec.Template.Labels[k] != v {
			t.Errorf("portal peer selects %s=%s, which the proxy's pods lack", k, v)
		}
	}
	matchesPortal := true
	for k, v := range p.PodSelector.MatchLabels {
		matchesPortal = matchesPortal && portal.Spec.Template.Labels[k] == v
	}
	if matchesPortal {
		t.Error("the portal peer selector also matches the portal's own pods")
	}
}

// TestBaseKustomizationsHaveNoPatches keeps the raw files of deploy/base the
// source of truth for the tests above: no kustomization under deploy/base
// patches, replaces, generates or rewrites images.
func TestBaseKustomizationsHaveNoPatches(t *testing.T) {
	t.Parallel()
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
// or a wildcard; its only namespaced Role reads one named ConfigMap.
func TestPortalRole(t *testing.T) {
	t.Parallel()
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
		"resource.k8s.io/resourceslices": read,
		// Read only: the portal creates no DeviceClass (a pool is created by a
		// cluster administrator with the allowlists).
		"resource.k8s.io/deviceclasses": read,
		// The pools' names, sizes and switches the controller publishes (step 4);
		// the Pools page writes the spec (step 6d): never create, delete or status.
		"opengpuaas.io/gpupools": {"get", "list", "watch", "update"},
		// The portal reads namespaces and writes none (step 5b).
		"/namespaces": read,
		// The nodes outside OpenGPUaaS leave the pools (F13): list by label,
		// metadata only; never get, watch or a write.
		"/nodes": {"list"},
		// Admin view, /admin: the history, and the events of admin writes.
		"/events":                                   {"list", "create"},
		"authentication.k8s.io/tokenreviews":        {"create"},
		"authorization.k8s.io/subjectaccessreviews": {"create"},
		"opengpuaas.io/gpureservations":             {"get", "list", "watch", "create", "update", "patch", "delete"},
		// My reservations reads the usage history of each reservation it shows,
		// by name (decision 38): get only, never list, watch or a write. The
		// Pools page reads each card's the same way, in the application
		// namespace.
		"opengpuaas.io/gpuusagehistories": {"get"},
		// The Overview reads each listed pool's history by name (decision 38).
		"opengpuaas.io/gpupoolhistories": {"get"},
		// The chosen nodes of a pool the operator manages, to count its cards
		// (decision 121): one by name, no list, no write.
		"opengpuaas.io/gpupoolclasses": {"get"},
		// The Teams page creates a team's object on a first save and updates
		// its spec (step 6d): never delete or status.
		"opengpuaas.io/gputeams":               {"get", "list", "watch", "create", "update"},
		"oauth.openshift.io/oauthaccesstokens": {"get"},
		// The Namespaces page reads namespace-label-fence and its binding by
		// name before each label write (decision 24, O2); the only rule with
		// resource names.
		"admissionregistration.k8s.io/validatingadmissionpolicies":       {"get"},
		"admissionregistration.k8s.io/validatingadmissionpolicybindings": {"get"},
	}
	banned := []string{"pods", "secrets", "configmaps", "resourceclaims", "resourceclaimtemplates", "resourcequotas"}
	got := map[string][]string{}
	for _, rule := range role.Rules {
		// The two policies that fence the administrator's token (decisions
		// 24 and 35), get by name only.
		fence := slices.Equal(rule.APIGroups, []string{"admissionregistration.k8s.io"}) &&
			slices.Equal(rule.ResourceNames, []string{fencePolicy, writeProtectionPolicy}) && slices.Equal(rule.Verbs, []string{"get"})
		if len(rule.NonResourceURLs) > 0 || (len(rule.ResourceNames) > 0 && !fence) {
			t.Errorf("rule %+v: no non-resource URLs or resource names expected", rule)
		}
		if slices.Contains(rule.APIGroups, "admissionregistration.k8s.io") && !fence {
			t.Errorf("rule %+v: the portal may get namespace-label-fence and opengpuaas-write-protection only, by name", rule)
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

	// The one namespaced Role: get on the policy parameters ConfigMap by
	// name, nothing else, bound to the portal's ServiceAccount only.
	docs := manifestDocs(t, "portal/params-role.yaml")
	if len(docs) != 2 {
		t.Fatalf("portal/params-role.yaml holds %d objects, want a Role and a RoleBinding", len(docs))
	}
	var pr rbacv1.Role
	var prb rbacv1.RoleBinding
	if err := yaml.UnmarshalStrict(docs[0], &pr); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(docs[1], &prb); err != nil {
		t.Fatal(err)
	}
	if pr.Namespace != "opengpuaas" || prb.Namespace != "opengpuaas" {
		t.Errorf("Role namespace %q, RoleBinding namespace %q, want opengpuaas", pr.Namespace, prb.Namespace)
	}
	// The ConfigMap the Role names is the one --policy-params points at.
	params := controller.DefaultPolicyParams
	for _, a := range portalDeployment(t).Spec.Template.Spec.Containers[0].Args {
		if v, ok := strings.CutPrefix(a, "--policy-params="); ok {
			params = v
		}
	}
	if pn, err := controller.ParsePolicyParams(params); err != nil || pn.Namespace != pr.Namespace ||
		len(pr.Rules) != 1 || !slices.Equal(pr.Rules[0].ResourceNames, []string{pn.Name}) {
		t.Errorf("Role %s/%v does not match --policy-params %q (%v)", pr.Namespace, pr.Rules, params, err)
	}
	if prb.RoleRef.APIGroup != rbacv1.GroupName {
		t.Errorf("RoleBinding roleRef.apiGroup %q, want %s", prb.RoleRef.APIGroup, rbacv1.GroupName)
	}
	if pr.Kind != "Role" || pr.Name != portalSA+"-params" || len(pr.Rules) != 1 {
		t.Fatalf("Role %s %s with %d rules, want %s-params with one rule", pr.Kind, pr.Name, len(pr.Rules), portalSA)
	}
	if r := pr.Rules[0]; !slices.Equal(r.APIGroups, []string{""}) || !slices.Equal(r.Resources, []string{"configmaps"}) ||
		!slices.Equal(r.ResourceNames, []string{"opengpuaas-policy-params"}) || !slices.Equal(r.Verbs, []string{"get"}) || len(r.NonResourceURLs) > 0 {
		t.Errorf("params Role rule %+v, want only get on configmaps named opengpuaas-policy-params", r)
	}
	if prb.RoleRef.Kind != "Role" || prb.RoleRef.Name != pr.Name || len(prb.Subjects) != 1 ||
		prb.Subjects[0].Kind != rbacv1.ServiceAccountKind || prb.Subjects[0].Name != portalSA || prb.Subjects[0].Namespace != "opengpuaas" {
		t.Errorf("RoleBinding %+v, want %s bound to the ServiceAccount %s only", prb, pr.Name, portalSA)
	}

	var binding rbacv1.ClusterRoleBinding
	decodeOne(t, "portal/clusterrolebinding.yaml", &binding)
	if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != role.Name ||
		len(binding.Subjects) != 1 || binding.Subjects[0].Kind != rbacv1.ServiceAccountKind ||
		binding.Subjects[0].Name != portalSA || binding.Subjects[0].Namespace != "opengpuaas" {
		t.Errorf("ClusterRoleBinding %+v, want %s bound to the ServiceAccount opengpuaas/%s only", binding, role.Name, portalSA)
	}
}

// TestPortalRoleAdminAdditions checks the rules the Admin view added, each
// its own rule with exactly its verbs and a comment naming its page: list
// and create on core events (/admin). DeviceClasses stay read only: the portal
// creates no pool. Namespaces stay read only too (step 5b), and the portal has
// no right on resourcequotas at all (step 6c).
func TestPortalRoleAdminAdditions(t *testing.T) {
	t.Parallel()
	var role rbacv1.ClusterRole
	decodeOne(t, "portal/clusterrole.yaml", &role)
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"list", "create"}},
	}
	for _, w := range want {
		if !slices.ContainsFunc(role.Rules, func(r rbacv1.PolicyRule) bool {
			return slices.Equal(r.APIGroups, w.APIGroups) && slices.Equal(r.Resources, w.Resources) && slices.Equal(r.Verbs, w.Verbs) &&
				len(r.ResourceNames) == 0 && len(r.NonResourceURLs) == 0
		}) {
			t.Errorf("the portal role lacks the rule %+v", w)
		}
	}
	for _, r := range role.Rules {
		if slices.Contains(r.Resources, "deviceclasses") && !slices.Equal(r.Verbs, []string{"get", "list", "watch"}) {
			t.Errorf("the portal role grants %v on %v, want read only", r.Verbs, r.Resources)
		}
		if slices.Contains(r.Resources, "namespaces") && !slices.Equal(r.Verbs, []string{"get", "list", "watch"}) {
			t.Errorf("the portal role grants %v on namespaces, want read only", r.Verbs)
		}
	}
	data, err := os.ReadFile(filepath.Join(baseDir, "portal/clusterrole.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range []string{"# Admin view, /admin ("} {
		if !strings.Contains(string(data), page) {
			t.Errorf("no rule comment names the page: %q", page)
		}
	}
}

// TestPoolsLiteralsMatchPolicies checks the overlay patches the pools page
// writes for a new pool: each write-protection policy whose allowlist is a
// literal (a policy without parameters; gpureservation-policy reads the
// pools from the parameters, which the page patches too) has its pools
// variable at the index the page patches, and no
// other policy has one.
func TestPoolsLiteralsMatchPolicies(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join(baseDir, "policies", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, f := range files {
		if filepath.Base(f) == "kustomization.yaml" {
			continue
		}
		for _, doc := range manifestDocs(t, filepath.Join("policies", filepath.Base(f))) {
			var p admissionregistrationv1.ValidatingAdmissionPolicy
			if err := yaml.Unmarshal(doc, &p); err != nil || p.Kind != "ValidatingAdmissionPolicy" || p.Spec.ParamKind != nil {
				continue
			}
			for i, v := range p.Spec.Variables {
				if v.Name == "pools" {
					found[p.Name] = i
				}
			}
		}
	}
	if len(found) != len(poolsLiterals) {
		t.Errorf("policies with a pools literal %v, the pools page patches %v", found, poolsLiterals)
	}
	for _, l := range poolsLiterals {
		if i, ok := found[l.Policy]; !ok || i != l.Index {
			t.Errorf("policy %s: pools variable at %d (found %v), the pools page patches index %d", l.Policy, i, ok, l.Index)
		}
	}
}

// TestPoolsArgIndices checks that the --pools args the pools page patches
// are where it patches them, in the controller and the portal Deployments.
func TestPoolsArgIndices(t *testing.T) {
	t.Parallel()
	var ctrl appsv1.Deployment
	decodeOne(t, "controller/deployment.yaml", &ctrl)
	portal := portalDeployment(t)
	for _, d := range []struct {
		dep   *appsv1.Deployment
		name  string
		index int
	}{{&ctrl, controllerDeploymentName, controllerPoolsArgIndex}, {&portal, portalDeploymentName, portalPoolsArgIndex}} {
		args := d.dep.Spec.Template.Spec.Containers[0].Args
		if d.dep.Name != d.name || d.index >= len(args) || !strings.HasPrefix(args[d.index], "--pools=") {
			t.Errorf("Deployment %s: args[%d] must be --pools=, the pools page patches it (args %v)", d.dep.Name, d.index, args)
		}
	}
}

// TestPortalHasNoResourceQuotaRights: no rule of the portal's ClusterRole names
// resourcequotas, and the policy that fenced the portal's quota writes is gone
// from the base, its kustomization and the overlay example.
func TestPortalHasNoResourceQuotaRights(t *testing.T) {
	t.Parallel()
	var role rbacv1.ClusterRole
	decodeOne(t, "portal/clusterrole.yaml", &role)
	for _, r := range role.Rules {
		if slices.Contains(r.Resources, "resourcequotas") {
			t.Errorf("the portal role has the rule %+v on resourcequotas", r)
		}
	}
	if _, err := os.Stat(filepath.Join(baseDir, "policies/portal-quota-protection.yaml")); err == nil {
		t.Error("policies/portal-quota-protection.yaml still exists")
	}
	for _, f := range []string{"policies/kustomization.yaml", "../overlays/example/kustomization.yaml"} {
		data, err := os.ReadFile(filepath.Join(baseDir, f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "portal-quota-protection") {
			t.Errorf("%s still names portal-quota-protection", f)
		}
	}
}

// TestPortalAdminHasNoNamespaceOrQuotaRights checks that opengpuaas-admin grants
// nothing on namespaces or resource quotas, nor anything in the core group:
// a portal administrator changes them only through the portal, whose writes
// are checked, logged and recorded as events. With oc, only a cluster admin
// labels or annotates a namespace.
func TestPortalAdminHasNoNamespaceOrQuotaRights(t *testing.T) {
	t.Parallel()
	var role rbacv1.ClusterRole
	decodeOne(t, "rbac/opengpuaas-admin.yaml", &role)
	if role.Name != "opengpuaas-admin" || role.AggregationRule != nil {
		t.Fatalf("ClusterRole %s (aggregation %v), want opengpuaas-admin without aggregation", role.Name, role.AggregationRule)
	}
	for _, r := range role.Rules {
		for _, g := range r.APIGroups {
			if g == "" || g == "*" {
				t.Errorf("opengpuaas-admin rule %+v grants in the core group (or every group)", r)
			}
		}
		for _, res := range r.Resources {
			base, _, _ := strings.Cut(res, "/")
			if base == "namespaces" || base == "resourcequotas" || strings.Contains(res, "*") {
				t.Errorf("opengpuaas-admin rule %+v grants %s", r, res)
			}
		}
	}
}

// TestPoliciesGuardUserExtra: request.userInfo.extra is absent for an
// identity without extra (an x509 user such as a break-glass kubeconfig, a
// legacy ServiceAccount token), and reading it then is an evaluation error.
// In a match condition that error falls to the policy's failurePolicy, so
// every expression that reads it must test has(request.userInfo.extra)
// first: namespace-label-fence (failurePolicy Fail) would otherwise refuse
// every namespace update in the cluster.
func TestPoliciesGuardUserExtra(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join(baseDir, "policies", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		for _, d := range manifestDocs(t, filepath.Join("policies", filepath.Base(f))) {
			var p admissionregistrationv1.ValidatingAdmissionPolicy
			if err := yaml.Unmarshal(d, &p); err != nil || p.Kind != "ValidatingAdmissionPolicy" {
				continue
			}
			var exprs []string
			for _, c := range p.Spec.MatchConditions {
				exprs = append(exprs, c.Expression)
			}
			for _, v := range p.Spec.Variables {
				exprs = append(exprs, v.Expression)
			}
			for _, v := range p.Spec.Validations {
				exprs = append(exprs, v.Expression)
			}
			for _, e := range exprs {
				if strings.Contains(e, "request.userInfo.extra") && !strings.Contains(e, "has(request.userInfo.extra)") {
					t.Errorf("policy %s reads request.userInfo.extra without has(request.userInfo.extra): %s", p.Name, e)
				}
			}
		}
	}
}

// TestFenceSystemNamespacesMatchRule pins the system-namespace validation
// of namespace-label-fence to the rule of sysns.IsSystem, which the
// Namespaces page applies too.
func TestFenceSystemNamespacesMatchRule(t *testing.T) {
	t.Parallel()
	var system string
	for _, d := range manifestDocs(t, "policies/namespace-label-fence.yaml") {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		if err := yaml.Unmarshal(d, &p); err != nil || p.Kind != "ValidatingAdmissionPolicy" {
			continue
		}
		for _, v := range p.Spec.Validations {
			if strings.Contains(v.Expression, "object.metadata.name in") {
				system = v.Expression
			}
		}
	}
	if system == "" {
		t.Fatal("namespace-label-fence has no system-namespace validation")
	}
	quoted := make([]string, 0, len(sysns.Names()))
	for _, n := range sysns.Names() {
		quoted = append(quoted, strconv.Quote(n))
	}
	want := []string{"object.metadata.name in [" + strings.Join(quoted, ", ") + "]"}
	for _, pre := range sysns.Prefixes() {
		want = append(want, "object.metadata.name.startsWith("+strconv.Quote(pre)+")")
	}
	for _, w := range want {
		if !strings.Contains(system, w) {
			t.Errorf("the fence's system-namespace rule %q lacks %s, which sysns.IsSystem refuses", system, w)
		}
	}
	if strings.Count(system, "object.metadata.name") != len(want) {
		t.Errorf("the fence's system-namespace rule %q: want exactly the %d rules of sysns.IsSystem", system, len(want))
	}
}

// TestControllerRestrictionsSystemNamespaceMatchesRule pins the
// systemNamespace variable of controller-restrictions-pods to the rule of
// sysns.IsSystem.
func TestControllerRestrictionsSystemNamespaceMatchesRule(t *testing.T) {
	docs := manifestDocs(t, "policies/controller-restrictions-pods.yaml")
	var system string
	for _, d := range docs {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		if err := yaml.Unmarshal(d, &p); err != nil || p.Kind != "ValidatingAdmissionPolicy" {
			continue
		}
		for _, x := range p.Spec.Variables {
			if x.Name == "systemNamespace" {
				system = x.Expression
			}
		}
	}
	if system == "" {
		t.Fatal("controller-restrictions-pods has no systemNamespace variable")
	}
	quoted := make([]string, 0, len(sysns.Names()))
	for _, n := range sysns.Names() {
		quoted = append(quoted, strconv.Quote(n))
	}
	wantRules := []string{"request.namespace in [" + strings.Join(quoted, ", ") + "]"}
	for _, pre := range sysns.Prefixes() {
		wantRules = append(wantRules, "request.namespace.startsWith("+strconv.Quote(pre)+")")
	}
	for _, want := range wantRules {
		if !strings.Contains(system, want) {
			t.Errorf("systemNamespace %q lacks %s, which sysns.IsSystem refuses", system, want)
		}
	}
	if strings.Count(system, "request.namespace") != len(wantRules) {
		t.Errorf("systemNamespace %q: want exactly the %d rules of sysns.IsSystem", system, len(wantRules))
	}
}

// TestPortalHasNoInstallObjectRight: decision 35 gives the portal's
// ServiceAccount no right on the install object; the MIG switch writes it
// with the administrator's own token. Neither the portal's ClusterRole nor
// its Role on the parameters holds a rule on opengpuaas (TestPortalRole pins
// the ClusterRole's exact rules).
func TestPortalHasNoInstallObjectRight(t *testing.T) {
	t.Parallel()
	var role rbacv1.ClusterRole
	decodeOne(t, "portal/clusterrole.yaml", &role)
	rules := role.Rules
	for _, doc := range manifestDocs(t, "portal/params-role.yaml") {
		var r rbacv1.Role
		if err := yaml.Unmarshal(doc, &r); err != nil {
			t.Fatal(err)
		}
		rules = append(rules, r.Rules...)
	}
	installObject := func(res string) bool {
		return res == "*" || res == "opengpuaas" || strings.HasPrefix(res, "opengpuaas/")
	}
	for _, r := range rules {
		if slices.ContainsFunc(r.Resources, installObject) && (slices.Contains(r.APIGroups, "opengpuaas.io") || slices.Contains(r.APIGroups, "*")) {
			t.Errorf("the portal's ServiceAccount holds %+v on the install object", r)
		}
	}
}

// TestLabelerRole checks the role scope target of decisions 24 and 35: the
// ClusterRole opengpuaas-namespace-labeler grants exactly get and patch on
// namespaces and on the install object OpenGPUaaS named cluster, and (decision
// 91) get and patch on nodes and list on pods, and no
// binding anywhere in deploy/base names it. It is the reference of the scope
// role:opengpuaas-namespace-labeler:*, which narrows an administrator's own
// token to what that user may already do; bound to a subject it would be a
// grant.
func TestLabelerRole(t *testing.T) {
	t.Parallel()
	var role rbacv1.ClusterRole
	decodeOne(t, "portal/labeler-clusterrole.yaml", &role)
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "patch"}},
		{APIGroups: []string{"opengpuaas.io"}, Resources: []string{"opengpuaas"}, ResourceNames: []string{"cluster"}, Verbs: []string{"get", "patch"}},
		// The node switch (decision 91): the label, a node's whole GPUs, the
		// pods that use them.
		{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "patch"}},
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list"}},
	}
	if role.Kind != "ClusterRole" || role.Name != auth.LabelerRole || role.AggregationRule != nil || !reflect.DeepEqual(role.Rules, want) {
		t.Errorf("%s %s (aggregation %v) rules %+v, want ClusterRole %s with exactly %+v", role.Kind, role.Name, role.AggregationRule, role.Rules, auth.LabelerRole, want)
	}
	for k := range role.Labels {
		if strings.HasPrefix(k, "rbac.authorization.k8s.io/aggregate-to-") {
			t.Errorf("the labeler role is aggregated (%s)", k)
		}
	}
	err := filepath.WalkDir(baseDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".yaml" {
			return err
		}
		rel, err := filepath.Rel(baseDir, p)
		if err != nil {
			return err
		}
		for _, doc := range manifestDocs(t, rel) {
			var b struct {
				Kind    string         `json:"kind"`
				RoleRef rbacv1.RoleRef `json:"roleRef"`
			}
			if err := yaml.Unmarshal(doc, &b); err != nil {
				return err
			}
			if (b.Kind == "ClusterRoleBinding" || b.Kind == "RoleBinding") && b.RoleRef.Name == auth.LabelerRole {
				t.Errorf("%s binds %s: the role is a scope target and must be bound to nobody", rel, auth.LabelerRole)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(baseDir, "portal", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "- labeler-clusterrole.yaml") {
		t.Error("portal/kustomization.yaml does not list labeler-clusterrole.yaml")
	}
}
