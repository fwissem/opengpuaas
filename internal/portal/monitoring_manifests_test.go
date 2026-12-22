package portal

import (
	"bytes"
	"net"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// These tests check how the platform Prometheus scrapes the controller and
// the portal (deploy/base/monitoring and the two metrics Services): HTTPS
// with service-serving certificates, a bearer token checked against
// opengpuaas-metrics-reader, and network access from the platform
// Prometheus pods to the metrics ports only.

const (
	appNamespace        = "opengpuaas"
	monitoringNamespace = "openshift-monitoring"
	prometheusSA        = "prometheus-k8s"
	metricsReaderRole   = "opengpuaas-metrics-reader"
	saTokenFile         = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	serviceCAConfigMap  = "openshift-service-ca.crt"
	serviceCAKey        = "service-ca.crt"
)

// serviceMonitor holds the ServiceMonitor fields the manifests use; decoding
// is strict, so any other field fails the test until it is checked here.
type serviceMonitor struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		Endpoints []struct {
			Port            string `json:"port"`
			Path            string `json:"path"`
			Scheme          string `json:"scheme"`
			Interval        string `json:"interval"`
			BearerTokenFile string `json:"bearerTokenFile"`
			TLSConfig       *struct {
				CA *struct {
					ConfigMap *struct {
						Name string `json:"name"`
						Key  string `json:"key"`
					} `json:"configMap"`
				} `json:"ca"`
				ServerName string `json:"serverName"`
			} `json:"tlsConfig"`
		} `json:"endpoints"`
	} `json:"spec"`
}

// metricsTarget is one scraped component: its Deployment, metrics Service,
// ServiceMonitor, NetworkPolicy, port and certificate Secret.
type metricsTarget struct {
	who        string
	deployment func(t *testing.T) appsv1.Deployment
	service    string // file under deploy/base
	svcName    string
	monitor    string
	policy     string
	port       int32
	secret     string
}

func controllerDeployment(t *testing.T) appsv1.Deployment {
	t.Helper()
	var dep appsv1.Deployment
	decodeOne(t, "controller/deployment.yaml", &dep)
	return dep
}

var metricsTargets = []metricsTarget{
	{"controller", controllerDeployment, "controller/service.yaml", "opengpuaas-controller-metrics",
		"opengpuaas-controller", "opengpuaas-controller-metrics", 8443, "opengpuaas-controller-metrics-tls"},
	{"portal", portalDeployment, "portal/metrics-service.yaml", "opengpuaas-portal-metrics",
		"opengpuaas-portal", "opengpuaas-portal-metrics", 8444, "opengpuaas-portal-metrics-tls"},
}

// allServices returns every Service under deploy/base.
func allServices(t *testing.T) []corev1.Service {
	t.Helper()
	var out []corev1.Service
	for _, f := range []string{"controller/service.yaml", "portal/service.yaml", "portal/portal-service.yaml", "portal/metrics-service.yaml"} {
		var svc corev1.Service
		decodeOne(t, f, &svc)
		out = append(out, svc)
	}
	return out
}

func matches(sel, labels map[string]string) bool {
	if len(sel) == 0 {
		return false
	}
	for k, v := range sel {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// TestMetricsServices checks each metrics Service and the Deployment
// behind it: the Service's one port reaches the container's metrics port,
// which is the port of --metrics-bind-address; the service CA signs a
// certificate into a Secret the container mounts and serves; metrics are
// served securely.
func TestMetricsServices(t *testing.T) {
	t.Parallel()
	for _, mt := range metricsTargets {
		dep := mt.deployment(t)
		c := dep.Spec.Template.Spec.Containers[0]
		var svc corev1.Service
		decodeOne(t, mt.service, &svc)
		if svc.Name != mt.svcName {
			t.Errorf("%s: Service %s, want %s", mt.who, svc.Name, mt.svcName)
		}
		if svc.Annotations[servingCertKey] != mt.secret {
			t.Errorf("%s: Service annotation %s = %q, want %s", mt.who, servingCertKey, svc.Annotations[servingCertKey], mt.secret)
		}
		if svc.Spec.Type != "" && svc.Spec.Type != corev1.ServiceTypeClusterIP {
			t.Errorf("%s: Service type %s, want ClusterIP", mt.who, svc.Spec.Type)
		}
		if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Name != "metrics" || svc.Spec.Ports[0].Port != mt.port ||
			svc.Spec.Ports[0].TargetPort.String() != "metrics" || svc.Spec.Ports[0].Protocol != corev1.ProtocolTCP {
			t.Errorf("%s: Service ports %+v, want only metrics %d to the metrics port", mt.who, svc.Spec.Ports, mt.port)
		}
		if !matches(svc.Spec.Selector, dep.Spec.Template.Labels) && !matches(svc.Spec.Selector, mergeLabels(dep.Spec.Template.Labels, "app.kubernetes.io/name", "opengpuaas")) {
			t.Errorf("%s: Service selector %v does not select the pods of %s", mt.who, svc.Spec.Selector, dep.Name)
		}

		var containerPort int32
		for _, p := range c.Ports {
			if p.Name == "metrics" {
				containerPort = p.ContainerPort
			}
		}
		if containerPort != mt.port {
			t.Errorf("%s: container port metrics %d, want %d", mt.who, containerPort, mt.port)
		}
		args := parseArgs(t, c.Name, c.Args)
		host, port, err := net.SplitHostPort(args["metrics-bind-address"])
		if err != nil || host != "" || port != strconv.Itoa(int(mt.port)) {
			t.Errorf("%s: --metrics-bind-address=%q, want :%d (every interface, the metrics port)", mt.who, args["metrics-bind-address"], mt.port)
		}
		mounts := mountsOf(t, &dep, c)
		m, ok := mounts["metrics-tls"]
		if !ok || m.MountPath != "/etc/metrics/tls" || !m.ReadOnly {
			t.Errorf("%s: metrics-tls mount %+v, want /etc/metrics/tls read-only", mt.who, m)
		}
		if v := volume(&dep, "metrics-tls"); v.Secret == nil || v.Secret.SecretName != mt.secret {
			t.Errorf("%s: volume metrics-tls %+v, want Secret %s", mt.who, v.VolumeSource, mt.secret)
		}
		switch mt.who {
		case "controller":
			if v, set := args["metrics-secure"]; set && v != "true" {
				t.Errorf("controller --metrics-secure=%s: metrics must be served securely", v)
			}
			if args["metrics-cert-dir"] != "/etc/metrics/tls" {
				t.Errorf("controller --metrics-cert-dir=%q, want /etc/metrics/tls", args["metrics-cert-dir"])
			}
		case "portal":
			if args["metrics-tls-cert-file"] != "/etc/metrics/tls/tls.crt" || args["metrics-tls-key-file"] != "/etc/metrics/tls/tls.key" {
				t.Errorf("portal metrics TLS files %q %q, want /etc/metrics/tls/tls.crt and tls.key", args["metrics-tls-cert-file"], args["metrics-tls-key-file"])
			}
		}
	}
}

func mergeLabels(l map[string]string, k, v string) map[string]string {
	out := map[string]string{k: v}
	for a, b := range l {
		out[a] = b
	}
	return out
}

// TestServiceMonitors checks that each ServiceMonitor selects its metrics
// Service and no other, and scrapes it over verified HTTPS with the
// scraper's own token.
func TestServiceMonitors(t *testing.T) {
	t.Parallel()
	monitors := map[string]serviceMonitor{}
	for _, doc := range manifestDocs(t, "monitoring/servicemonitors.yaml") {
		var sm serviceMonitor
		if err := yaml.UnmarshalStrict(doc, &sm); err != nil {
			t.Fatal(err)
		}
		if sm.APIVersion != "monitoring.coreos.com/v1" || sm.Kind != "ServiceMonitor" {
			t.Errorf("%s: %s %s, want monitoring.coreos.com/v1 ServiceMonitor", sm.Metadata.Name, sm.APIVersion, sm.Kind)
		}
		monitors[sm.Metadata.Name] = sm
	}
	if len(monitors) != len(metricsTargets) {
		t.Fatalf("%d ServiceMonitors, want %d", len(monitors), len(metricsTargets))
	}
	services := allServices(t)
	for _, mt := range metricsTargets {
		sm, ok := monitors[mt.monitor]
		if !ok {
			t.Fatalf("no ServiceMonitor %s", mt.monitor)
		}
		// The kustomization adds app.kubernetes.io/name and part-of to
		// every object's labels.
		var selected []string
		for _, svc := range services {
			labels := mergeLabels(svc.Labels, "app.kubernetes.io/name", "opengpuaas")
			if matches(sm.Spec.Selector.MatchLabels, labels) {
				selected = append(selected, svc.Name)
			}
		}
		if !slices.Equal(selected, []string{mt.svcName}) {
			t.Errorf("%s selects the Services %v, want only %s", mt.monitor, selected, mt.svcName)
		}
		if len(sm.Spec.Endpoints) != 1 {
			t.Fatalf("%s: %d endpoints, want 1", mt.monitor, len(sm.Spec.Endpoints))
		}
		e := sm.Spec.Endpoints[0]
		if e.Port != "metrics" || e.Path != "/metrics" || e.Scheme != "https" || e.Interval == "" {
			t.Errorf("%s: endpoint port %q path %q scheme %q interval %q, want metrics, /metrics, https and an interval", mt.monitor, e.Port, e.Path, e.Scheme, e.Interval)
		}
		if e.BearerTokenFile != saTokenFile {
			t.Errorf("%s: bearerTokenFile %q, want the scraper's own ServiceAccount token %s", mt.monitor, e.BearerTokenFile, saTokenFile)
		}
		want := mt.svcName + "." + appNamespace + ".svc"
		if e.TLSConfig == nil || e.TLSConfig.CA == nil || e.TLSConfig.CA.ConfigMap == nil ||
			e.TLSConfig.CA.ConfigMap.Name != serviceCAConfigMap || e.TLSConfig.CA.ConfigMap.Key != serviceCAKey || e.TLSConfig.ServerName != want {
			t.Errorf("%s: tlsConfig %+v, want the service CA (ConfigMap %s key %s) and serverName %s", mt.monitor, e.TLSConfig, serviceCAConfigMap, serviceCAKey, want)
		}
	}
}

// basePolicies returns every NetworkPolicy under deploy/base.
func basePolicies(t *testing.T) []networkingv1.NetworkPolicy {
	t.Helper()
	var out []networkingv1.NetworkPolicy
	for _, f := range []string{"network/default-deny.yaml", "portal/networkpolicy.yaml", "monitoring/networkpolicy.yaml"} {
		for _, doc := range manifestDocs(t, f) {
			var np networkingv1.NetworkPolicy
			if err := yaml.UnmarshalStrict(doc, &np); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			out = append(out, np)
		}
	}
	return out
}

// TestMetricsNetworkPolicies checks that each metrics port admits only the
// platform Prometheus pods, and that the portal's user listener still
// admits only the proxy whatever the other policies say.
func TestMetricsNetworkPolicies(t *testing.T) {
	t.Parallel()
	policies := map[string]networkingv1.NetworkPolicy{}
	for _, doc := range manifestDocs(t, "monitoring/networkpolicy.yaml") {
		var np networkingv1.NetworkPolicy
		if err := yaml.UnmarshalStrict(doc, &np); err != nil {
			t.Fatal(err)
		}
		policies[np.Name] = np
	}
	if len(policies) != len(metricsTargets) {
		t.Fatalf("monitoring/networkpolicy.yaml holds %d policies, want %d", len(policies), len(metricsTargets))
	}
	wantPeer := networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": monitoringNamespace}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "prometheus", "app.kubernetes.io/instance": "k8s"}},
	}
	for _, mt := range metricsTargets {
		np, ok := policies[mt.policy]
		if !ok {
			t.Fatalf("no NetworkPolicy %s", mt.policy)
		}
		dep := mt.deployment(t)
		labels := mergeLabels(dep.Spec.Template.Labels, "app.kubernetes.io/name", "opengpuaas")
		if len(np.Spec.PodSelector.MatchExpressions) > 0 || !matches(np.Spec.PodSelector.MatchLabels, labels) {
			t.Errorf("%s selects %v, not the pods of %s", mt.policy, np.Spec.PodSelector, dep.Name)
		}
		if !slices.Equal(np.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) || len(np.Spec.Egress) > 0 {
			t.Errorf("%s policy types %v, want Ingress only", mt.policy, np.Spec.PolicyTypes)
		}
		if len(np.Spec.Ingress) != 1 {
			t.Fatalf("%s: %d ingress rules, want 1", mt.policy, len(np.Spec.Ingress))
		}
		r := np.Spec.Ingress[0]
		if len(r.From) != 1 || !reflect.DeepEqual(r.From[0], wantPeer) {
			t.Errorf("%s peers %+v, want only pods app.kubernetes.io/name=prometheus,app.kubernetes.io/instance=k8s (prometheus-k8s) in the namespace %s (one peer)", mt.policy, r.From, monitoringNamespace)
		}
		if len(r.Ports) != 1 || r.Ports[0].Port == nil || r.Ports[0].Port.IntValue() != int(mt.port) || r.Ports[0].EndPort != nil ||
			r.Ports[0].Protocol == nil || *r.Ports[0].Protocol != corev1.ProtocolTCP {
			t.Errorf("%s ports %+v, want only TCP %d", mt.policy, r.Ports, mt.port)
		}
	}

	// The user listener 8443 of the portal: across every policy selecting
	// the portal's pods, only the proxy's pods are admitted to it.
	portal := portalDeployment(t)
	portalLabels := portal.Spec.Template.Labels
	proxyOnly := &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "opengpuaas", "app.kubernetes.io/component": "proxy"}}
	for _, np := range basePolicies(t) {
		if len(np.Spec.PodSelector.MatchLabels) > 0 && !matches(np.Spec.PodSelector.MatchLabels, portalLabels) {
			continue
		}
		for _, r := range np.Spec.Ingress {
			reaches := len(r.Ports) == 0
			for _, p := range r.Ports {
				if p.Port == nil || p.Port.IntValue() == 8443 || (p.EndPort != nil && p.Port.IntValue() <= 8443 && 8443 <= int(*p.EndPort)) {
					reaches = true
				}
			}
			if !reaches {
				continue
			}
			for _, peer := range r.From {
				if peer.NamespaceSelector != nil || peer.IPBlock != nil || !reflect.DeepEqual(peer.PodSelector, proxyOnly) {
					t.Errorf("NetworkPolicy %s admits %+v to the portal's user listener 8443; only the proxy may reach it", np.Name, peer)
				}
			}
			if len(r.From) == 0 {
				t.Errorf("NetworkPolicy %s admits every peer to the portal's user listener 8443", np.Name)
			}
		}
	}
}

// TestMetricsReaderRole checks the reader role (get on /metrics and
// nothing else), its binding to the platform Prometheus, and the rights the
// two ServiceAccounts need to check the scraper's token.
func TestMetricsReaderRole(t *testing.T) {
	t.Parallel()
	docs := manifestDocs(t, "monitoring/metrics-reader.yaml")
	if len(docs) != 2 {
		t.Fatalf("monitoring/metrics-reader.yaml holds %d objects, want 2", len(docs))
	}
	var role rbacv1.ClusterRole
	if err := yaml.UnmarshalStrict(docs[0], &role); err != nil {
		t.Fatal(err)
	}
	var binding rbacv1.ClusterRoleBinding
	if err := yaml.UnmarshalStrict(docs[1], &binding); err != nil {
		t.Fatal(err)
	}
	if role.Kind != "ClusterRole" || role.Name != metricsReaderRole || role.AggregationRule != nil ||
		!reflect.DeepEqual(role.Rules, []rbacv1.PolicyRule{{NonResourceURLs: []string{"/metrics"}, Verbs: []string{"get"}}}) {
		t.Errorf("ClusterRole %s %+v, want exactly get on the non-resource URL /metrics", role.Name, role.Rules)
	}
	for k := range role.Labels {
		if strings.HasPrefix(k, "rbac.authorization.k8s.io/aggregate-to-") {
			t.Errorf("ClusterRole %s aggregates into %s", role.Name, k)
		}
	}
	if binding.Kind != "ClusterRoleBinding" || binding.Name != metricsReaderRole ||
		binding.RoleRef != (rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: metricsReaderRole}) ||
		!reflect.DeepEqual(binding.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Name: prometheusSA, Namespace: monitoringNamespace}}) {
		t.Errorf("ClusterRoleBinding %+v, want %s bound to ServiceAccount %s/%s only", binding, metricsReaderRole, monitoringNamespace, prometheusSA)
	}

	// Each component's ServiceAccount creates TokenReviews and
	// SubjectAccessReviews, once each, with no other verb.
	for _, file := range []string{"controller/clusterrole.yaml", "portal/clusterrole.yaml"} {
		var cr rbacv1.ClusterRole
		decodeOne(t, file, &cr)
		for _, res := range []struct{ group, resource string }{
			{"authentication.k8s.io", "tokenreviews"}, {"authorization.k8s.io", "subjectaccessreviews"},
		} {
			var rules []rbacv1.PolicyRule
			for _, r := range cr.Rules {
				if slices.Contains(r.Resources, res.resource) || slices.Contains(r.APIGroups, res.group) {
					rules = append(rules, r)
				}
			}
			want := []rbacv1.PolicyRule{{APIGroups: []string{res.group}, Resources: []string{res.resource}, Verbs: []string{"create"}}}
			if !reflect.DeepEqual(rules, want) {
				t.Errorf("%s: rules on %s %+v, want exactly one create", file, res.resource, rules)
			}
		}
		for _, r := range cr.Rules {
			if len(r.NonResourceURLs) > 0 {
				t.Errorf("%s grants non-resource URLs %v; only the reader role does", file, r.NonResourceURLs)
			}
		}
	}
}

// TestPrometheusDiscoveryRole checks the Role the platform Prometheus finds
// its targets with in the namespace: exactly get, list and watch on
// Services, Endpoints, Pods and EndpointSlices, bound to its ServiceAccount
// only (Red Hat's pattern for a namespace labelled
// openshift.io/cluster-monitoring=true).
func TestPrometheusDiscoveryRole(t *testing.T) {
	t.Parallel()
	docs := manifestDocs(t, "monitoring/prometheus-rbac.yaml")
	if len(docs) != 2 {
		t.Fatalf("monitoring/prometheus-rbac.yaml holds %d objects, want 2", len(docs))
	}
	var role rbacv1.Role
	if err := yaml.UnmarshalStrict(docs[0], &role); err != nil {
		t.Fatal(err)
	}
	var binding rbacv1.RoleBinding
	if err := yaml.UnmarshalStrict(docs[1], &binding); err != nil {
		t.Fatal(err)
	}
	read := []string{"get", "list", "watch"}
	wantRules := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"services", "endpoints", "pods"}, Verbs: read},
		{APIGroups: []string{"discovery.k8s.io"}, Resources: []string{"endpointslices"}, Verbs: read},
	}
	// No namespace in the file: the kustomization sets the project's.
	if role.Kind != "Role" || role.Name != prometheusSA || role.Namespace != "" || !reflect.DeepEqual(role.Rules, wantRules) {
		t.Errorf("Role %s (namespace %q) rules %+v, want exactly %+v", role.Name, role.Namespace, role.Rules, wantRules)
	}
	if binding.Kind != "RoleBinding" || binding.Name != prometheusSA || binding.Namespace != "" ||
		binding.RoleRef != (rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: prometheusSA}) ||
		!reflect.DeepEqual(binding.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Name: prometheusSA, Namespace: monitoringNamespace}}) {
		t.Errorf("RoleBinding %+v, want Role %s bound to ServiceAccount %s/%s only", binding, prometheusSA, monitoringNamespace, prometheusSA)
	}
}

// TestMonitoringWiring checks that deploy/base lists the monitoring
// directory and that the namespace carries the label the platform
// Prometheus selects ServiceMonitors by.
func TestMonitoringWiring(t *testing.T) {
	t.Parallel()
	var base struct {
		Resources []string `json:"resources"`
	}
	decodeKustomization(t, "kustomization.yaml", &base)
	if !slices.Contains(base.Resources, "monitoring") {
		t.Error("deploy/base/kustomization.yaml does not list monitoring")
	}
	var mon struct {
		Resources []string `json:"resources"`
	}
	decodeKustomization(t, "monitoring/kustomization.yaml", &mon)
	if want := []string{"metrics-reader.yaml", "prometheus-rbac.yaml", "servicemonitors.yaml", "networkpolicy.yaml"}; !slices.Equal(mon.Resources, want) {
		t.Errorf("monitoring resources %v, want %v", mon.Resources, want)
	}
	var portalK struct {
		Resources []string `json:"resources"`
	}
	decodeKustomization(t, "portal/kustomization.yaml", &portalK)
	if !slices.Contains(portalK.Resources, "metrics-service.yaml") {
		t.Error("portal/kustomization.yaml does not list metrics-service.yaml")
	}
	var ns corev1.Namespace
	decodeOne(t, "controller/namespace.yaml", &ns)
	if ns.Labels["openshift.io/cluster-monitoring"] != "true" {
		t.Errorf("namespace %s label openshift.io/cluster-monitoring = %q, want \"true\" (the platform Prometheus reads only such namespaces)", ns.Name, ns.Labels["openshift.io/cluster-monitoring"])
	}
}

// userWorkloadOverlay is the test overlay of decision 84: the example
// overlay with the alerts and the user-workload-monitoring component.
var userWorkloadOverlay = filepath.Join("..", "pools", "testdata", "overlay-user-workload")

// renderOverlay renders an overlay with kubectl (or oc) kustomize and returns
// its objects.
func renderOverlay(t *testing.T, dir string) []map[string]any {
	t.Helper()
	var tool string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			tool = p
			break
		}
	}
	if tool == "" {
		t.Fatal("neither kubectl nor oc on PATH: the overlay cannot be rendered")
	}
	// A test overlay includes a file of the example overlay, outside its own folder.
	out, err := exec.Command(tool, "kustomize", "--load-restrictor=LoadRestrictionsNone", dir).CombinedOutput()
	if err != nil {
		t.Fatalf("kustomize %s: %v: %s", dir, err, out)
	}
	var objs []map[string]any
	for _, doc := range bytes.Split(bytes.ReplaceAll(out, []byte("\r\n"), []byte("\n")), []byte("\n---\n")) {
		var m map[string]any
		if err := yaml.Unmarshal(doc, &m); err != nil {
			t.Fatal(err)
		}
		if len(m) > 0 {
			objs = append(objs, m)
		}
	}
	return objs
}

// nested reads a nested field of a rendered object (nil when absent).
func nested(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

// TestUserWorkloadMonitoringComponent (decision 84): the component
// deploy/components/user-workload-monitoring turns the platform scrape into
// a user workload monitoring scrape. The namespace loses the platform label
// and carries the marker install.sh and the preflight read; the
// ServiceMonitors send the token of a Secret of the render, a
// service-account-token Secret of the scraper ServiceAccount, with no data
// in it; the metrics reader is bound to that ServiceAccount only; the
// platform Prometheus loses its Role; the NetworkPolicies admit the
// user-workload Prometheus only; the user-workload Prometheus evaluates the
// alerts. The scraper's objects carry the product's labels.
func TestUserWorkloadMonitoringComponent(t *testing.T) {
	t.Parallel()
	const (
		scraperSA     = "opengpuaas-metrics-scraper"
		scraperSecret = "opengpuaas-metrics-scraper-token"
		uwmNamespace  = "openshift-user-workload-monitoring"
	)
	objs := renderOverlay(t, userWorkloadOverlay)
	byKind := map[string][]map[string]any{}
	for _, o := range objs {
		k, _ := o["kind"].(string)
		byKind[k] = append(byKind[k], o)
	}
	named := func(kind, name string) map[string]any {
		for _, o := range byKind[kind] {
			if nested(o, "metadata", "name") == name {
				return o
			}
		}
		return nil
	}
	partOf := func(o map[string]any) bool {
		return nested(o, "metadata", "labels", "app.kubernetes.io/part-of") == "opengpuaas"
	}

	if len(byKind["Namespace"]) != 1 {
		t.Fatalf("%d Namespaces rendered, want 1", len(byKind["Namespace"]))
	}
	ns := byKind["Namespace"][0]
	if v := nested(ns, "metadata", "labels", "openshift.io/cluster-monitoring"); v != nil {
		t.Errorf("namespace label openshift.io/cluster-monitoring = %v, want none (reserved for platform namespaces)", v)
	}
	if v := nested(ns, "metadata", "annotations", "opengpuaas.io/monitoring"); v != "user-workload" {
		t.Errorf("namespace annotation opengpuaas.io/monitoring = %v, want user-workload", v)
	}

	sa := named("ServiceAccount", scraperSA)
	if sa == nil {
		t.Fatalf("no ServiceAccount %s", scraperSA)
	}
	if nested(sa, "automountServiceAccountToken") != false || nested(sa, "metadata", "namespace") != appNamespace || !partOf(sa) {
		t.Errorf("ServiceAccount %s: %v, want automountServiceAccountToken false, namespace %s and the product's labels", scraperSA, sa, appNamespace)
	}
	sec := named("Secret", scraperSecret)
	if sec == nil {
		t.Fatalf("no Secret %s", scraperSecret)
	}
	if nested(sec, "type") != "kubernetes.io/service-account-token" ||
		nested(sec, "metadata", "annotations", "kubernetes.io/service-account.name") != scraperSA ||
		nested(sec, "metadata", "namespace") != appNamespace || !partOf(sec) {
		t.Errorf("Secret %s: %v, want a service-account-token Secret of %s in %s with the product's labels", scraperSecret, sec, scraperSA, appNamespace)
	}
	if nested(sec, "data") != nil || nested(sec, "stringData") != nil {
		t.Errorf("Secret %s carries data in the render: the token controller fills it", scraperSecret)
	}

	if len(byKind["ServiceMonitor"]) != len(metricsTargets) {
		t.Fatalf("%d ServiceMonitors, want %d", len(byKind["ServiceMonitor"]), len(metricsTargets))
	}
	for _, sm := range byKind["ServiceMonitor"] {
		eps, _ := nested(sm, "spec", "endpoints").([]any)
		if len(eps) != 1 {
			t.Fatalf("%v: %d endpoints, want 1", nested(sm, "metadata", "name"), len(eps))
		}
		ep := eps[0].(map[string]any)
		if _, ok := ep["bearerTokenFile"]; ok {
			t.Errorf("%v: bearerTokenFile set; user workload monitoring refuses it", nested(sm, "metadata", "name"))
		}
		want := map[string]any{"type": "Bearer", "credentials": map[string]any{"name": scraperSecret, "key": "token"}}
		if !reflect.DeepEqual(ep["authorization"], want) {
			t.Errorf("%v: authorization %v, want %v", nested(sm, "metadata", "name"), ep["authorization"], want)
		}
		if nested(ep, "tlsConfig", "ca", "configMap", "name") != serviceCAConfigMap {
			t.Errorf("%v: tlsConfig %v, want the service CA kept", nested(sm, "metadata", "name"), ep["tlsConfig"])
		}
	}

	if named("Role", prometheusSA) != nil || named("RoleBinding", prometheusSA) != nil {
		t.Errorf("the Role or RoleBinding %s of the platform Prometheus is still rendered", prometheusSA)
	}
	for _, kind := range []string{"RoleBinding", "ClusterRoleBinding"} {
		for _, b := range byKind[kind] {
			subjects, _ := b["subjects"].([]any)
			for _, s := range subjects {
				if nested(s.(map[string]any), "name") == prometheusSA {
					t.Errorf("%s %v still binds %s", kind, nested(b, "metadata", "name"), prometheusSA)
				}
			}
		}
	}
	crb := named("ClusterRoleBinding", metricsReaderRole)
	wantSubjects := []any{map[string]any{"kind": "ServiceAccount", "name": scraperSA, "namespace": appNamespace}}
	if crb == nil || !reflect.DeepEqual(crb["subjects"], wantSubjects) || nested(crb, "roleRef", "name") != metricsReaderRole {
		t.Errorf("ClusterRoleBinding %s: %v, want %s bound to %v only", metricsReaderRole, crb, metricsReaderRole, wantSubjects)
	}

	for _, mt := range metricsTargets {
		np := named("NetworkPolicy", mt.policy)
		if np == nil {
			t.Fatalf("no NetworkPolicy %s", mt.policy)
		}
		ingress, _ := nested(np, "spec", "ingress").([]any)
		if len(ingress) != 1 {
			t.Fatalf("%s: %d ingress rules, want 1", mt.policy, len(ingress))
		}
		from, _ := ingress[0].(map[string]any)["from"].([]any)
		want := []any{map[string]any{
			"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": uwmNamespace}},
			"podSelector": map[string]any{"matchLabels": map[string]any{
				"app.kubernetes.io/name": "prometheus", "app.kubernetes.io/instance": "user-workload",
			}},
		}}
		if !reflect.DeepEqual(from, want) {
			t.Errorf("%s: from %v, want the user-workload Prometheus only %v", mt.policy, from, want)
		}
	}

	rule := named("PrometheusRule", "opengpuaas")
	if rule == nil || nested(rule, "metadata", "labels", "openshift.io/prometheus-rule-evaluation-scope") != "leaf-prometheus" {
		t.Errorf("PrometheusRule opengpuaas: %v, want the label openshift.io/prometheus-rule-evaluation-scope=leaf-prometheus", rule)
	}
}

func decodeKustomization(t *testing.T, name string, out any) {
	t.Helper()
	docs := manifestDocs(t, name)
	if len(docs) != 1 {
		t.Fatalf("%s holds %d documents", name, len(docs))
	}
	if err := yaml.Unmarshal(docs[0], out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}
