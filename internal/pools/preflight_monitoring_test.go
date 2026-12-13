package pools

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// monitoringStub is fullRunStub with the namespace present, its monitoring
// labels ($STUB_NS_LABELS, "platform=<v> user=<v>"), the cluster monitoring
// configuration ($STUB_UWM_CONFIG, its config.yaml), the user-workload
// Prometheus ($STUB_UWM_PROM=1 when it exists) and the scraper's token
// ($STUB_TOKEN, base64; empty for none, "MISSING" for no Secret).
const monitoringStub = `case "$*" in
"get namespace opengpuaas") exit 0 ;;
"get namespace opengpuaas -o jsonpath="*) printf '%s' "$STUB_NS_LABELS"; exit 0 ;;
"-n openshift-monitoring get configmap cluster-monitoring-config -o jsonpath="*) printf '%s\n' "$STUB_UWM_CONFIG"; exit 0 ;;
"-n openshift-user-workload-monitoring get prometheus user-workload -o name") [ "$STUB_UWM_PROM" = 1 ] && { echo prometheus.monitoring.coreos.com/user-workload; exit 0; }; exit 1 ;;
"-n opengpuaas get secret opengpuaas-metrics-scraper-token -o "*) [ "$STUB_TOKEN" = MISSING ] && exit 1; printf '%s' "$STUB_TOKEN"; exit 0 ;;
esac
` + fullRunStub

// TestPreflightUserWorkloadMonitoring runs the whole preflight on the user
// workload test overlay (decision 84): user workload monitoring off, or on
// without its Prometheus, FAILs with the administrator's command; a
// namespace with the platform label, or excluded by
// openshift.io/user-monitoring=false, FAILs (the platform label only WARNs
// under install.sh, which removes it); the scraper's token Secret is
// checked by its length, its value never printed. On the example overlay
// none of these checks run.
func TestPreflightUserWorkloadMonitoring(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	kustomize, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatalf("kubectl is needed to render the overlay: %v", err)
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	uwm, _ := filepath.Abs(filepath.Join("testdata", "overlay-user-workload"))
	// The base64 the stub serves, built at run time (not a real token); never printed.
	token := base64.StdEncoding.EncodeToString([]byte("not-a-real-scraper-token"))
	const (
		enabled     = "enableUserWorkload: true"
		failOff     = "FAIL  user workload monitoring is not enabled"
		passOn      = "PASS  user workload monitoring enabled"
		failLabel   = "FAIL  namespace opengpuaas carries openshift.io/cluster-monitoring=true"
		warnLabel   = "WARN  namespace opengpuaas carries openshift.io/cluster-monitoring=true"
		failOptOut  = "FAIL  namespace opengpuaas carries openshift.io/user-monitoring=false"
		passNS      = "PASS  namespace opengpuaas is scraped by user workload monitoring"
		passToken   = "PASS  the scraper's token Secret opengpuaas/opengpuaas-metrics-scraper-token holds a token"
		failToken   = "FAIL  the scraper's token Secret opengpuaas/opengpuaas-metrics-scraper-token holds no token"
		warnMissing = "WARN  the scraper's token Secret opengpuaas/opengpuaas-metrics-scraper-token does not exist yet"
		platform    = "platform monitoring present"
	)
	for _, c := range []struct {
		name, overlay, labels, config, prom, tok, installing string
		want, notWant                                        []string
	}{
		{
			name: "off, labelled and opted out", overlay: uwm, labels: "platform=true user=false", config: "", tok: "MISSING",
			want:    []string{failOff, "oc -n openshift-monitoring edit configmap cluster-monitoring-config", failLabel, failOptOut, warnMissing},
			notWant: []string{passOn, passNS, platform},
		},
		{
			name: "on, no Prometheus yet, clean namespace, no token", overlay: uwm, labels: "platform= user=", config: enabled, tok: "",
			want:    []string{failOff, passNS, failToken},
			notWant: []string{"FAIL  namespace opengpuaas carries"},
		},
		{
			name: "on, labelled, under install.sh", overlay: uwm, labels: "platform=true user=", config: "prometheus:\n  retention: 1d\n" + enabled, prom: "1", tok: token, installing: "1",
			want:    []string{passOn, warnLabel, passToken},
			notWant: []string{failLabel, "FAIL  user workload"},
		},
		{
			name: "platform overlay", overlay: exampleOverlay(t), labels: "platform=true user=", config: "", tok: "MISSING",
			notWant: []string{"user workload monitoring", "scraper's token"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for name, body := range map[string]string{"oc": monitoringStub, "sleep": "exit 0\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--skip-pull-check", filepath.ToSlash(c.overlay))
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize), "STUB_UNKNOWN=0",
				"PREFLIGHT_MIG_SETTLE_SECONDS=0", "STUB_NS_LABELS="+c.labels, "STUB_UWM_CONFIG="+c.config,
				"STUB_UWM_PROM="+c.prom, "STUB_TOKEN="+c.tok, "PREFLIGHT_INSTALLING="+c.installing)
			b, _ := cmd.CombinedOutput() // other checks fail against the stub by design
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
			for _, nw := range append(c.notWant, token, "not-a-real-scraper-token") {
				if strings.Contains(out, nw) {
					t.Errorf("%q in:\n%s", nw, out)
				}
			}
		})
	}
}
