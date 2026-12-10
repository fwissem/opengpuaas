package pools

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestPreflightPolicyParams runs check 24 alone (decision 67, audit R-2)
// against a stub oc: once gpureservation-policy is bound, a missing
// parameter ConfigMap fails (every reservation is refused), and so does a
// missing binding of policy-params-protection (the parameters unguarded);
// both only warn when install.sh runs the preflight, since that install
// re-creates them. The break-glass label left on the ConfigMap warns.
// Before the install, and with everything there, it passes; a read that
// fails warns.
func TestPreflightPolicyParams(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		bound   = "echo opengpuaas/opengpuaas-policy-params"
		present = "echo 'opengpuaas-policy-params '"
		armed   = "echo 'opengpuaas-policy-params true'"
		guarded = "echo validatingadmissionpolicybinding.admissionregistration.k8s.io/policy-params-protection"
	)
	tests := []struct {
		name       string
		binding    string // what the stub does for the binding of gpureservation-policy
		configMap  string // for the ConfigMap
		guard      string // for the binding of policy-params-protection
		installing bool
		want       string
		fails      int
	}{
		{"before the install", ":", "exit 1", "exit 1", false, "PASS  policy parameters: gpureservation-policy is not bound yet", 0},
		{"present", bound, present, guarded, false, "PASS  policy parameters: ConfigMap opengpuaas/opengpuaas-policy-params is there, guarded by policy-params-protection", 0},
		{"missing", bound, ":", guarded, false, "FAIL  policy parameters: ConfigMap opengpuaas/opengpuaas-policy-params is missing: gpureservation-policy refuses every GPUReservation create and update", 1},
		{"missing while install.sh runs", bound, ":", guarded, true, "WARN  policy parameters: ConfigMap opengpuaas/opengpuaas-policy-params is missing: every GPUReservation create and update is refused until this install re-creates it", 0},
		{"unguarded", bound, present, ":", false, "FAIL  policy parameters: the binding policy-params-protection is missing", 1},
		{"unguarded while install.sh runs", bound, present, ":", true, "WARN  policy parameters: the binding policy-params-protection is missing: this install re-creates it", 0},
		{"the break-glass label left", bound, armed, guarded, false, "WARN  policy parameters: ConfigMap opengpuaas/opengpuaas-policy-params carries opengpuaas.io/allow-delete=true", 0},
		{"the binding cannot be read", "exit 1", "exit 1", "exit 1", false, "WARN  policy parameters: cannot read the binding gpureservation-policy", 0},
		{"the ConfigMap cannot be read", bound, "exit 1", guarded, false, "WARN  policy parameters: cannot read the ConfigMap opengpuaas/opengpuaas-policy-params", 0},
		{"the guard cannot be read", bound, present, "exit 1", false, "WARN  policy parameters: cannot read the binding policy-params-protection", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := `case "$*" in
whoami) echo admin ;;
"get validatingadmissionpolicybinding gpureservation-policy "*) ` + tt.binding + ` ;;
"get validatingadmissionpolicybinding policy-params-protection "*) ` + tt.guard + ` ;;
"-n opengpuaas get configmap opengpuaas-policy-params "*) ` + tt.configMap + ` ;;
*) exit 1 ;;
esac
`
			cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--check", "policy-params")
			cmd.Dir = t.TempDir()
			cmd.Env = stubOC(t, stub)
			if tt.installing {
				cmd.Env = append(cmd.Env, "PREFLIGHT_INSTALLING=1")
			}
			b, err := cmd.CombinedOutput()
			if (err != nil) != (tt.fails > 0) {
				t.Fatalf("preflight: %v\n%s", err, b)
			}
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			if !strings.Contains(out, tt.want) || !strings.Contains(out, "Result: "+strconv.Itoa(tt.fails)+" failed") {
				t.Errorf("want %q and %d failed in:\n%s", tt.want, tt.fails, out)
			}
		})
	}
}
