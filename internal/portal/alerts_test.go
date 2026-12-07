package portal

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestAlertsUseOnlyServedMetrics (C3-15): every expression of the shipped
// PrometheusRule selects only series the controller or the portal serves, so
// no alert watches a name that never exists. The component lists the file and
// the alerts are the five the administrator guide names.
func TestAlertsUseOnlyServedMetrics(t *testing.T) {
	// serial: gathers the package counters
	allowed := registeredNames(t)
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
		}
	}
	want := []string{"OpenGPUaaSLabelFenceMissing", "OpenGPUaaSHistoryWritesFailed", "OpenGPUaaSSignOutListFull", "OpenGPUaaSWaitingListStuck", "OpenGPUaaSCardUnhealthy"}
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
