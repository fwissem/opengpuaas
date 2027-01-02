//go:build e2e

package e2e

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// These scenarios need deploy/base installed as shipped: the metrics
// Services, their serving certificates, the ClusterRole
// opengpuaas-metrics-reader and the ServiceMonitors. They reach each
// metrics Service through "oc port-forward" (E2E_OC, default oc from PATH;
// skipped when missing), which enters the pod's network namespace and is
// therefore not subject to the NetworkPolicies, so the token check is what
// is tested; the TLS certificate is verified against the service CA for the
// Service's DNS name. The last scenario asks the platform Thanos querier,
// read-only, with the kubeconfig's bearer token (a cluster administrator's)
// or, when the kubeconfig authenticates by certificate, a short-lived token
// of a test ServiceAccount bound to cluster-monitoring-view, and skips when
// the querier cannot be reached.

const (
	metricsReaderRole = "opengpuaas-metrics-reader"
	// monitoringViewRole lets a ServiceAccount query the platform
	// monitoring through the Thanos querier.
	monitoringViewRole = "cluster-monitoring-view"
	metricsWait        = 5 * time.Minute
)

// metricsEndpoint is one component's metrics Service and the metric names
// that show the component's own metrics are served.
type metricsEndpoint struct {
	service string
	port    int
	names   []string // at least one must appear
}

var metricsEndpoints = []metricsEndpoint{
	{"opengpuaas-controller-metrics", 8443, []string{"opengpuaas_", "controller_runtime_reconcile_total"}},
	{"opengpuaas-portal-metrics", 8444, []string{"portal_sar_total", "portal_http_requests_total"}},
}

// ocBinary returns the oc to run; the metrics scenarios reach the Services
// through oc port-forward, so a missing oc fails the test.
func ocBinary(t *testing.T) string {
	t.Helper()
	p, err := lookTool(ocEnv, "oc")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

var forwardingLine = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:(\d+) -> \d+`)

// portForward runs "oc port-forward" to the Service's port and returns the
// local address; the process stops when the test ends.
func portForward(t *testing.T, service string, port int) string {
	t.Helper()
	oc := ocBinary(t)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, oc, "-n", portalNamespace, "port-forward", "--address=127.0.0.1",
		"service/"+service, fmt.Sprintf(":%d", port))
	// oc reads KUBECONFIG from the environment, as the test's client does.
	cmd.Env = os.Environ()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start oc port-forward: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if m := forwardingLine.FindStringSubmatch(sc.Text()); m != nil {
				select {
				case found <- "127.0.0.1:" + m[1]:
				default:
				}
			}
		}
	}()
	select {
	case addr := <-found:
		return addr
	case <-time.After(30 * time.Second):
		t.Fatalf("oc port-forward to service/%s:%d did not start in 30 s", service, port)
		return ""
	}
}

// serviceCA returns the service CA from the ConfigMap OpenShift injects in
// every namespace.
func serviceCA(t *testing.T) *x509.CertPool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cm corev1.ConfigMap
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: portalNamespace, Name: "openshift-service-ca.crt"}, &cm); err != nil {
		t.Fatalf("read the service CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(cm.Data["service-ca.crt"])) {
		t.Fatal("openshift-service-ca.crt holds no PEM certificate under service-ca.crt")
	}
	return pool
}

// serviceAccountToken creates a ServiceAccount in ns and returns a
// short-lived token for it. Never on a real card: there the session's reader reads
// the metrics (metricsToken).
func serviceAccountToken(t *testing.T, ns, name string) string {
	t.Helper()
	noGrantOnRealCard(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cs := clientset(t)
	if _, err := cs.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create ServiceAccount %s/%s: %v", ns, name, err)
	}
	exp := int64(900)
	tr, err := cs.CoreV1().ServiceAccounts(ns).CreateToken(ctx, name, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &exp},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("token for %s/%s: %v", ns, name, err)
	}
	return tr.Status.Token
}

// noGrantOnRealCard fails a test that is about to make a reader of metrics of its
// own on a real card.
func noGrantOnRealCard(t *testing.T) {
	t.Helper()
	if card.real {
		t.Fatalf("on a real card the metrics are read as %s only: the suite gives no account a right there", exporterReaderEnv)
	}
}

// metricsToken returns a token that may read the controller's /metrics: of the
// account name, made in ns and bound to the reader role, and on a real card of the
// session's reader, where the suite grants nothing.
func metricsToken(t *testing.T, ns, name string) string {
	t.Helper()
	if card.real {
		return readerToken(t)
	}
	token := serviceAccountToken(t, ns, name)
	bindMetricsReader(t, ns, name)
	return token
}

// bindMetricsReader binds the reader role to the ServiceAccount and waits
// until the authorizer says it may get /metrics, so that no scrape is
// refused (and the refusal cached) before the binding takes effect.
func bindMetricsReader(t *testing.T, ns, sa string) {
	t.Helper()
	bindClusterRole(t, ns, sa, metricsReaderRole, authorizationv1.SubjectAccessReviewSpec{
		NonResourceAttributes: &authorizationv1.NonResourceAttributes{Path: "/metrics", Verb: "get"},
	})
}

// bindClusterRole binds the ClusterRole to the ServiceAccount, removing the
// binding when the test ends, and waits until the authorizer allows the
// ServiceAccount what access asks for.
func bindClusterRole(t *testing.T, ns, sa, role string, access authorizationv1.SubjectAccessReviewSpec) {
	t.Helper()
	noGrantOnRealCard(t)
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-" + strings.TrimPrefix(role, "opengpuaas-") + "-" + ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: sa, Namespace: ns}},
	}
	own(t, crb)
	user := "system:serviceaccount:" + ns + ":" + sa
	what := user + " may get /metrics"
	if access.ResourceAttributes != nil {
		what = fmt.Sprintf("%s may %s %s", user, access.ResourceAttributes.Verb, access.ResourceAttributes.Resource)
	}
	poll(t, time.Minute, what, func(ctx context.Context) (bool, string) {
		spec := access
		spec.User = user
		spec.Groups = []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"}
		sar := &authorizationv1.SubjectAccessReview{Spec: spec}
		if err := k8sClient.Create(ctx, sar); err != nil {
			return false, err.Error()
		}
		return sar.Status.Allowed, sar.Status.Reason
	})
}

// metricsGet sends GET /metrics to addr over TLS verified for the
// Service's DNS name, with token unless empty.
func metricsGet(t *testing.T, pool *x509.CertPool, service, addr, token string) (int, string) {
	t.Helper()
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: service + "." + portalNamespace + ".svc", MinVersion: tls.VersionTLS12},
		Proxy:           nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
		},
	}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	req, err := http.NewRequest(http.MethodGet, "https://"+service+"."+portalNamespace+".svc/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET /metrics of %s: %v", service, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	return res.StatusCode, string(b)
}

// TestMetricsEndpointsRequireAuthorization reads /metrics of both
// components: 401 without a token, 403 with the token of a ServiceAccount
// not bound to the reader role, 200 with the project's metrics for one that
// is.
func TestMetricsEndpointsRequireAuthorization(t *testing.T) {
	t.Parallel()
	ns := newTestNamespace(t, "e2e-metrics")
	reader := serviceAccountToken(t, ns, "metrics-reader")
	nobody := serviceAccountToken(t, ns, "metrics-nobody")
	bindMetricsReader(t, ns, "metrics-reader")
	pool := serviceCA(t)

	for _, ep := range metricsEndpoints {
		t.Run(ep.service, func(t *testing.T) {
			addr := portForward(t, ep.service, ep.port)
			start := time.Now()

			if code, body := metricsGet(t, pool, ep.service, addr, ""); code != http.StatusUnauthorized || strings.Contains(body, "# HELP") {
				t.Errorf("no token: status %d, want 401 without metrics", code)
			}
			if code, body := metricsGet(t, pool, ep.service, addr, nobody); code != http.StatusForbidden || strings.Contains(body, "# HELP") {
				t.Errorf("unbound ServiceAccount: status %d, want 403 without metrics", code)
			}
			code, body := metricsGet(t, pool, ep.service, addr, reader)
			if code != http.StatusOK {
				t.Fatalf("reader: status %d, want 200", code)
			}
			found := false
			for _, n := range ep.names {
				found = found || strings.Contains(body, n)
			}
			if !found {
				t.Errorf("reader: none of %v in the metrics of %s", ep.names, ep.service)
			}
			t.Logf("%s: 401, 403 and 200 in %s", ep.service, time.Since(start).Round(time.Millisecond))
		})
	}
}

// thanosResult is the part of a Prometheus query answer the test reads.
type thanosResult struct {
	Status string `json:"status"`
	Data   struct {
		Result []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// thanosHost is the host of the platform Thanos querier's route.
func thanosHost() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(schema.GroupVersionKind{Group: "route.openshift.io", Version: "v1", Kind: "Route"})
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "openshift-monitoring", Name: "thanos-querier"}, route); err != nil {
		return "", fmt.Errorf("the Route openshift-monitoring/thanos-querier: %w", err)
	}
	host, _, err := unstructured.NestedString(route.Object, "spec", "host")
	if err != nil || host == "" {
		return "", fmt.Errorf("the Route openshift-monitoring/thanos-querier has no host: %w", cmp.Or(err, errors.New("it is empty")))
	}
	return host, nil
}

// thanosQuery returns what asks the platform Thanos querier query. It skips
// the test where the platform monitoring is absent or out of reach; on a real card
// it asks as the session's reader and never skips.
func thanosQuery(t *testing.T, query string) func() (thanosResult, error) {
	t.Helper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	host, err := thanosHost()
	if err != nil {
		if card.real {
			t.Fatalf("the platform monitoring of a real card's cluster: %v", err)
		}
		// Skips here stay: platform monitoring is a platform capability, not the gate's environment (0.3 targets plain Kubernetes).
		t.Skipf("platform monitoring absent or not readable: %v", err)
	}
	// A kubeconfig that authenticates by certificate has no token for the
	// querier: a test ServiceAccount allowed to read the platform metrics
	// gets a short-lived one.
	token := cfg.BearerToken
	if card.real {
		token = readerToken(t)
	}
	if !card.real && token == "" {
		ns := newTestNamespace(t, "e2e-thanos")
		token = serviceAccountToken(t, ns, "monitoring-viewer")
		bindClusterRole(t, ns, "monitoring-viewer", monitoringViewRole, authorizationv1.SubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "get", Resource: "namespaces"},
		})
	}
	hc := &http.Client{Timeout: 30 * time.Second, Transport: ingressTransport(t, host, discoverOAuth(t))}
	u := "https://" + host + "/api/v1/query?query=" + url.QueryEscape(query)
	ask := func() (thanosResult, error) {
		var r thanosResult
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			return r, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := hc.Do(req)
		if err != nil {
			return r, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return r, fmt.Errorf("status %d", res.StatusCode)
		}
		return r, json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&r)
	}
	if _, err := ask(); err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && !card.real {
			// Platform capability, see the skip above.
			t.Skipf("the Thanos querier at %s is not reachable from here: %v", host, err)
		}
	}
	return ask
}

// TestPlatformPrometheusScrapes asks the platform Thanos querier whether
// both targets are up, waiting a few minutes for the first scrapes.
func TestPlatformPrometheusScrapes(t *testing.T) {
	t.Parallel()
	query := `up{job=~".*opengpuaas.*"}`
	ask := thanosQuery(t, query)
	want := map[string]bool{}
	for _, ep := range metricsEndpoints {
		want[ep.service] = true
	}
	start := time.Now()
	poll(t, metricsWait, query+" = 1 for "+strings.Join(keys(want), " and "), func(context.Context) (bool, string) {
		r, err := ask()
		if err != nil {
			return false, err.Error()
		}
		up := map[string]bool{}
		var seen []string
		for _, s := range r.Data.Result {
			job := s.Metric["job"]
			v := ""
			if len(s.Value) == 2 {
				v, _ = s.Value[1].(string)
			}
			seen = append(seen, job+"="+v)
			if v == "1" && s.Metric["namespace"] == portalNamespace {
				up[job] = true
			}
		}
		for j := range want {
			if !up[j] {
				return false, "series: " + strings.Join(seen, ", ")
			}
		}
		return true, ""
	})
	t.Logf("both targets up in Thanos after %s", time.Since(start).Round(time.Second))
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestControllerMetricsShowAssignments reads /metrics of the controller, as
// a ServiceAccount bound to the reader role, once an assignment of a test
// namespace is reserved: the assignment gauge counts it under its phase,
// pool, published size and namespace, the expiry gauges have the namespace's
// series, the team quota gauge shows what its team holds, and the time to
// reserved of its pool has at least one observation.
func TestControllerMetricsShowAssignments(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "e2e-metrics-state")
	joinTeam(t, ns)
	reader := metricsToken(t, ns, "metrics-reader")
	pool := serviceCA(t)

	ga := newAssignment(ns, "e2e-metrics")
	createAssignment(t, ga)
	waitForAssignment(t, ga, 3*time.Minute, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	gpuPool, size := ga.Spec.Pool, ga.Spec.Memory.String()

	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	want := []struct {
		name   string
		labels map[string]string
	}{
		{"opengpuaas_assignments", map[string]string{"phase": "Reserved", "pool": gpuPool, "size": size, "namespace": ns}},
		{"opengpuaas_assignments_expiring", map[string]string{"pool": gpuPool, "namespace": ns}},
		{"opengpuaas_assignments_expired", map[string]string{"pool": gpuPool, "namespace": ns}},
		// joinTeam's team is the namespace's name; no limit is set, so the
		// usage series is there and the limit series is not.
		{"opengpuaas_team_quota_used_bytes", map[string]string{"team": ns, "pool": gpuPool}},
		// The readable name of the first pool, for joins.
		{"opengpuaas_pool_info", map[string]string{"pool": card.first.name, "name": card.first.title(), "model": card.first.model}},
	}
	// One series per listed pool.
	for _, p := range deployedPools(t) {
		want = append(want, struct {
			name   string
			labels map[string]string
		}{"opengpuaas_pool_info", map[string]string{"pool": p}})
	}
	start := time.Now()
	poll(t, 2*time.Minute, "the assignment and quota series of "+ns, func(context.Context) (bool, string) {
		code, body := metricsGet(t, pool, ep.service, addr, reader)
		if code != http.StatusOK {
			return false, fmt.Sprintf("status %d", code)
		}
		parser := expfmt.NewTextParser(model.UTF8Validation)
		families, err := parser.TextToMetricFamilies(strings.NewReader(body))
		if err != nil {
			return false, "parse: " + err.Error()
		}
		for _, w := range want {
			m := findSeries(families[w.name], w.labels)
			if m == nil {
				return false, fmt.Sprintf("no %s%v", w.name, w.labels)
			}
			if (w.name == "opengpuaas_assignments" || w.name == "opengpuaas_pool_info") && m.GetGauge().GetValue() != 1 {
				return false, fmt.Sprintf("%s%v = %g, want 1", w.name, w.labels, m.GetGauge().GetValue())
			}
		}
		h := findSeries(families["opengpuaas_time_to_reserved_seconds"], map[string]string{"pool": gpuPool})
		if h == nil || h.GetHistogram().GetSampleCount() < 1 {
			return false, "no observation of opengpuaas_time_to_reserved_seconds for pool " + gpuPool
		}
		return true, ""
	})
	t.Logf("the series of %s served after %s", ns, time.Since(start).Round(time.Millisecond))
}

// findSeries returns the series of the family that has all the labels.
func findSeries(f *dto.MetricFamily, labels map[string]string) *dto.Metric {
	for _, m := range f.GetMetric() {
		n := 0
		for _, l := range m.GetLabel() {
			if v, ok := labels[l.GetName()]; ok && v == l.GetValue() {
				n++
			}
		}
		if n == len(labels) {
			return m
		}
	}
	return nil
}
