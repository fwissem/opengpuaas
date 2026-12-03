package pools

import (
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
// usage.ValidatePrometheus does, fills in the same defaults, and leaves
// none and simulated alone.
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
	for name, c := range map[string]struct{ source, want string }{
		"no argument": {"", "none"},
		"none":        {"none", "none"},
		"simulated":   {"simulated", "simulated"},
		"defaults":    {"prometheus", "prometheus " + usage.DefaultPrometheusURL + " " + usage.DefaultPrometheusNamespace},
	} {
		if got := strings.TrimSpace(runAwk(t, program, records(c.source, "", ""))); got != c.want {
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
	} {
		err := usage.ValidatePrometheus(c.url, c.ns)
		got := strings.TrimSpace(runAwk(t, program, records("prometheus", c.url, c.ns)))
		want := "prometheus " + c.url + " " + c.ns
		if (err == nil) != (got == want) || (err != nil && !strings.HasPrefix(got, "bad ")) {
			t.Errorf("url %q, namespace %q: preflight says %q, ValidatePrometheus says %v", c.url, c.ns, got, err)
		}
	}
}
