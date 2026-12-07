package pools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/usage"
)

// TestPreflightActivityRecords: check 19 reads the controller's activity
// arguments from the rendered overlay.
func TestPreflightActivityRecords(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' ag_awk <<'AWK' || true")
	rendered := `apiVersion: apps/v1
kind: Deployment
metadata:
  labels:
    app.kubernetes.io/component: controller
  name: opengpuaas-controller
spec:
  template:
    spec:
      containers:
      - args:
        - --pools=gpu-a
        - --allocation-pod-tolerations=
        - --activity-source=prometheus
        - "--activity-url=https://thanos-querier.openshift-monitoring.svc:9092"
        - --activity-namespace=gpu-operator
`
	out := runAwk(t, program, rendered)
	for _, want := range []string{
		"deploy controller activitysource prometheus",
		"deploy controller activityurl https://thanos-querier.openshift-monitoring.svc:9092",
		"deploy controller activityns gpu-operator",
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("records lack %q:\n%s", want, out)
		}
	}
}

// TestPreflightActivityParity: check 19 judges the activity arguments as
// usage.ValidatePrometheus does, fills in the same defaults, leaves none
// alone and refuses simulated (development only) unless
// PREFLIGHT_ALLOW_SIMULATED=1 (the awk variable allowsim).
func TestPreflightActivityParity(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' ac_awk <<'AWK' || true")
	records := func(source, url, ns string) string {
		r := "deploy controller pools gpu-a\n"
		if source != "" {
			r += "deploy controller activitysource " + source + "\n"
		}
		if url != "" {
			r += "deploy controller activityurl " + url + "\n"
		}
		if ns != "" {
			r += "deploy controller activityns " + ns + "\n"
		}
		return r
	}
	for name, c := range map[string]struct{ source, allow, want string }{
		"no argument":       {"", "", "none"},
		"none":              {"none", "", "none"},
		"simulated":         {"simulated", "", "bad "},
		"simulated, not 1":  {"simulated", "yes", "bad "},
		"simulated allowed": {"simulated", "1", "simulated"},
		"unknown source":    {"dcgm", "1", "bad "},
		"defaults":          {"prometheus", "", "prometheus " + usage.DefaultPrometheusURL + " " + usage.DefaultPrometheusNamespace},
	} {
		got := strings.TrimSpace(runAwk(t, program, records(c.source, "", ""), "allowsim="+c.allow))
		if got != c.want && (c.want != "bad " || !strings.HasPrefix(got, "bad ")) {
			t.Errorf("%s: preflight says %q, want %q", name, got, c.want)
		}
	}
	for _, c := range []struct{ url, ns string }{
		{usage.DefaultPrometheusURL, usage.DefaultPrometheusNamespace},
		{"https://thanos-querier.openshift-monitoring.svc:9091/", "gpu-operator"},
		{"http://127.0.0.1:9090", "a"},
		{"http://localhost:9090", "a"},
		{"http://[::1]:9090", "a"},
		{usage.DefaultPrometheusURL, "GPU"},
		{usage.DefaultPrometheusURL, "gpu.operator"},
		{usage.DefaultPrometheusURL, strings.Repeat("a", 63)},
		{usage.DefaultPrometheusURL, strings.Repeat("a", 64)},
		{usage.DefaultPrometheusURL, "-gpu"},
		{"http://thanos-querier.openshift-monitoring.svc:9091", "a"},
		{"thanos-querier:9092", "a"},
		{"ftp://thanos-querier:9092", "a"},
		{"https:///api", "a"},
		{"https://user:pw@thanos-querier:9092", "a"},
		{"https://thanos-querier:9092/?query=up", "a"},
		{"https://thanos-querier:9092/#x", "a"},
		{"http://127.0.0.1.example.com", "a"},
		{"https://:9092", "a"},
		{"https://thanos-querier:abc", "a"},
		{"https://thanos-querier:", "a"},
		{"https://[fd00::1]:9092", "a"},
		{"https://thanos-querier.openshift-monitoring.svc:9092/prefix/", "a"},
	} {
		err := usage.ValidatePrometheus(c.url, c.ns)
		got := strings.TrimSpace(runAwk(t, program, records("prometheus", c.url, c.ns)))
		want := "prometheus " + c.url + " " + c.ns
		if (err == nil) != (got == want) || (err != nil && !strings.HasPrefix(got, "bad ")) {
			t.Errorf("url %q, namespace %q: preflight says %q, ValidatePrometheus says %v", c.url, c.ns, got, err)
		}
	}
}

// TestPreflightActivityRole: check 19 finds the read Role in the rendered
// overlay only by its kind, its name and the exporter's namespace: a Role
// that a namespace transformer moved, or a RoleBinding of that name, does
// not count.
func TestPreflightActivityRole(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' ar_awk <<'AWK' || true")
	doc := func(kind, ns string) string {
		return "apiVersion: rbac.authorization.k8s.io/v1\nkind: " + kind + "\nmetadata:\n  labels:\n    app.kubernetes.io/component: controller\n" +
			"  name: opengpuaas-activity-reader\n  namespace: " + ns + "\nrules:\n- apiGroups:\n  - metrics.k8s.io\n"
	}
	for name, c := range map[string]struct {
		rendered string
		want     string
	}{
		"the Role in the namespace":        {doc("RoleBinding", "opengpuaas") + "---\n" + doc("Role", "gpu-operator"), "yes"},
		"the Role moved":                   {doc("Role", "opengpuaas"), ""},
		"only a RoleBinding":               {doc("RoleBinding", "gpu-operator"), ""},
		"no Role":                          {"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  namespace: gpu-operator\n", ""},
		"another Role in the namespace":    {strings.Replace(doc("Role", "gpu-operator"), "opengpuaas-activity-reader", "other", 1), ""},
		"namespace before name, then Role": {"apiVersion: v1\nkind: Role\nmetadata:\n  namespace: gpu-operator\n  name: opengpuaas-activity-reader\n", "yes"},
	} {
		if got := strings.TrimSpace(runAwk(t, program, c.rendered, "ns=gpu-operator")); got != c.want {
			t.Errorf("%s: preflight says %q, want %q", name, got, c.want)
		}
	}
}

// TestPreflightActivitySeries: check 19 counts the framebuffer series under
// both names the controller reads (decision 59): dcgm-exporter 4.9 (GPU
// Operator 26.7.3) serves DCGM_FI_DEV_FB_USED_BYTES only, and a check that
// counts the older name alone warns that the exporter is missing.
func TestPreflightActivitySeries(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var query string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "ac_q=") {
			query = line
		}
	}
	for _, want := range []string{`DCGM_FI_DEV_FB_USED_BYTES{namespace=\"$1\"}`, `DCGM_FI_DEV_FB_USED{namespace=\"$1\"}`} {
		if !strings.Contains(query, want) {
			t.Errorf("check 19's query %q does not count %s", query, want)
		}
	}
}
