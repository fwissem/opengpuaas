package portal

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/yaml"
)

// alertLabels are the label names of the metrics the alerts select, and the
// values of the labels they match on, as the code defines them (the vectors
// in internal/controller/metrics.go, waitlist.go and portal's signout.go).
var (
	alertLabels = map[string][]string{
		"opengpuaas_namespace_label_fence_present":      {},
		"opengpuaas_policy_params_present":              {},
		"opengpuaas_usage_history_writes_total":         {"kind", "result"},
		"opengpuaas_portal_signouts_refused_total":      {"reason"},
		"opengpuaas_waiting_list_oldest_seconds":        {"pool", "size"},
		"opengpuaas_cards_unhealthy":                    {"pool", "reason"},
		"opengpuaas_pool_nodes_with_device_plugin_gpus": {"driver"},
		"up": {"job"}, // written by Prometheus for each target it scrapes
	}
	// alertLabelValues are keyed by metric and label.
	alertLabelValues = map[string]map[string][]string{
		"opengpuaas_usage_history_writes_total":    {"result": {"written", "skipped", "conflict", "failed", "dropped", "capped"}},
		"opengpuaas_portal_signouts_refused_total": {"reason": {"user", "list", "other"}},
		"up": {"job": scrapeJobs},
	}
	alertSelector = regexp.MustCompile(`([A-Za-z_:][A-Za-z0-9_:]*)\{([^}]*)\}`)
	alertMatcher  = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*(?:=~|!~|!=|=)\s*"([^"]*)"`)
	alertGrouping = regexp.MustCompile(`\b(?:by|without)\s*\(([^)]*)\)`)
)

// checkAlertLabels fails when an expression matches or groups by a label that
// its metrics do not carry, or matches a value the code never sets.
func checkAlertLabels(t *testing.T, alert, expr string, names []string) {
	t.Helper()
	var carried []string
	for _, n := range names {
		labels, ok := alertLabels[n]
		if !ok {
			t.Errorf("%s: %s is not in alertLabels; add its labels", alert, n)
		}
		carried = append(carried, labels...)
	}
	for _, sel := range alertSelector.FindAllStringSubmatch(expr, -1) {
		have := alertLabels[sel[1]]
		for _, m := range alertMatcher.FindAllStringSubmatch(sel[2], -1) {
			if !slices.Contains(have, m[1]) {
				t.Errorf("%s: %q matches the label %s, which %s does not carry (%v)", alert, expr, m[1], sel[1], have)
			}
			if vals, ok := alertLabelValues[sel[1]][m[1]]; ok && !slices.Contains(vals, m[2]) {
				t.Errorf("%s: %q matches %s=%q, a value the code never sets (%v)", alert, expr, m[1], m[2], vals)
			}
		}
	}
	for _, g := range alertGrouping.FindAllStringSubmatch(expr, -1) {
		for _, l := range strings.Split(g[1], ",") {
			if l = strings.TrimSpace(l); l != "" && !slices.Contains(carried, l) {
				t.Errorf("%s: %q groups by %s, which no metric in it carries", alert, expr, l)
			}
		}
	}
}

// TestAlertsUseOnlyServedMetrics (C3-15): every expression of the shipped
// PrometheusRule selects only series the controller or the portal serves, so
// no alert watches a name that never exists. The component lists the file and
// the alerts are the five the administrator guide names, one for a fence nobody reports,
// two for the parameter ConfigMap (decision 67): missing, and nobody reports it,
// one for a pool node that advertises device-plugin GPUs (decision 69), and one
// each for a stopped controller and a stopped portal, which read up, the series
// Prometheus itself writes for the project's two scrape jobs.
func TestAlertsUseOnlyServedMetrics(t *testing.T) {
	// serial: gathers the package counters
	allowed := append(registeredNames(t), "up")
	dir := filepath.Join("..", "..", "deploy", "components", "alerts")
	data, err := os.ReadFile(filepath.Join(dir, "prometheus-rule.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var rule struct {
		Kind string `json:"kind"`
		Spec struct {
			Groups []struct {
				Rules []struct {
					Alert string `json:"alert"`
					Expr  string `json:"expr"`
				} `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &rule); err != nil {
		t.Fatal(err)
	}
	if rule.Kind != "PrometheusRule" {
		t.Fatalf("kind = %q, want PrometheusRule", rule.Kind)
	}
	var alerts []string
	for _, g := range rule.Spec.Groups {
		for _, r := range g.Rules {
			alerts = append(alerts, r.Alert)
			names := metricNames(r.Expr)
			if len(names) == 0 {
				t.Errorf("%s: %q selects no metric", r.Alert, r.Expr)
			}
			for _, n := range names {
				if !slices.Contains(allowed, n) {
					t.Errorf("%s: %q uses %s, which the code does not register", r.Alert, r.Expr, n)
				}
			}
			checkAlertLabels(t, r.Alert, r.Expr, names)
		}
	}
	want := []string{"OpenGPUaaSLabelFenceMissing", "OpenGPUaaSHistoryWritesFailed", "OpenGPUaaSSignOutListFull", "OpenGPUaaSWaitingListStuck", "OpenGPUaaSCardUnhealthy", "OpenGPUaaSLabelFenceUnknown",
		"OpenGPUaaSPolicyParamsMissing", "OpenGPUaaSPolicyParamsUnknown", "OpenGPUaaSDevicePluginGPUsOnPoolNode",
		"OpenGPUaaSControllerDown", "OpenGPUaaSPortalDown"}
	if !slices.Equal(alerts, want) {
		t.Errorf("alerts = %v, want %v, in this order (the kustomization's patch example counts on it)", alerts, want)
	}
	kust, err := os.ReadFile(filepath.Join(dir, "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		Resources []string `json:"resources"`
	}
	if err := yaml.Unmarshal(kust, &k); err != nil || !slices.Equal(k.Resources, []string{"prometheus-rule.yaml"}) {
		t.Errorf("component resources = %v (%v), want the rule file", k.Resources, err)
	}
}

// TestStoppedAlerts pins the alerts on a stopped controller and portal. The
// first half of the expression is true while no target of the component
// answers (stopped, scaled to 0, refused, never started); the second keeps the
// alert up while a crash loop answers a scrape now and then. Five minutes let
// a rollout, a leader change and an uninstall pass. The numbers come from
// evaluating the expression with the Prometheus engine on synthetic series of
// each case (the engine is no dependency of this module): evaluate it again
// before changing them.
func TestStoppedAlerts(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "components", "alerts", "prometheus-rule.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	type alertRule struct {
		Alert       string            `json:"alert"`
		Expr        string            `json:"expr"`
		For         string            `json:"for"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	}
	var rule struct {
		Spec struct {
			Groups []struct {
				Rules []alertRule `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &rule); err != nil {
		t.Fatal(err)
	}
	rules := map[string]alertRule{}
	for _, g := range rule.Spec.Groups {
		for _, r := range g.Rules {
			rules[r.Alert] = r
		}
	}
	for alert, component := range map[string]string{
		"OpenGPUaaSControllerDown": "controller",
		"OpenGPUaaSPortalDown":     "portal",
	} {
		r := rules[alert]
		// Without a jobLabel the job is the name of the metrics Service.
		job := "opengpuaas-" + component + "-metrics"
		want := `absent(up{job="` + job + `"} == 1) or max(avg_over_time(up{job="` + job + `"}[10m])) < 0.5`
		if r.Expr != want || r.For != "5m" || r.Labels["severity"] != "critical" {
			t.Errorf("%s: expr %q for %q severity %q, want %q for 5m, critical", alert, r.Expr, r.For, r.Labels["severity"], want)
		}
		firstStep := "get pods -l app.kubernetes.io/component=" + component
		if !strings.Contains(r.Annotations["description"], firstStep) {
			t.Errorf("%s: the description %q does not give the first step %q", alert, r.Annotations["description"], firstStep)
		}
	}
}

// TestSignOutRefusalSeriesStartAtZero: increase() over a counter that appears
// at its first increment misses that first refusal, so every reason is
// served at 0 from the start and the label table above matches the vector.
func TestSignOutRefusalSeriesStartAtZero(t *testing.T) {
	// serial: gathers the package counters
	signOutsRefused.Reset()
	reg := prometheus.NewRegistry()
	if err := RegisterMetrics(reg); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, f := range families {
		if f.GetName() != "opengpuaas_portal_signouts_refused_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			var names []string
			for _, l := range m.GetLabel() {
				names = append(names, l.GetName())
				reasons = append(reasons, l.GetValue())
			}
			if !slices.Equal(names, alertLabels[f.GetName()]) || m.GetCounter().GetValue() != 0 {
				t.Errorf("series labels %v value %v, want %v at 0", names, m.GetCounter().GetValue(), alertLabels[f.GetName()])
			}
		}
	}
	slices.Sort(reasons)
	if want := []string{"list", "other", "user"}; !slices.Equal(reasons, want) {
		t.Errorf("reasons served at start = %v, want %v", reasons, want)
	}
}

// TestAlertRuleNamesItsNamespace: applied alone (oc apply -f) the rule must
// land in the application namespace without -n; an overlay's namespace
// transformer overrides it.
func TestAlertRuleNamesItsNamespace(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "components", "alerts", "prometheus-rule.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var rule struct {
		Metadata struct {
			Namespace string `json:"namespace"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(data, &rule); err != nil {
		t.Fatal(err)
	}
	if rule.Metadata.Namespace != "opengpuaas" {
		t.Errorf("metadata.namespace = %q, want opengpuaas", rule.Metadata.Namespace)
	}
}
