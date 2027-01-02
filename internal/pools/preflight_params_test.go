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
// parameter ConfigMap fails (every reservation create is refused), and so
// does a missing binding of policy-params-protection (the parameters
// unguarded); both only warn when install.sh runs the preflight, since that
// install re-creates them. The break-glass label left on the ConfigMap
// warns. Decision 79 (review R2): the creates binding must be Deny on
// CREATE, the updates binding must read the same ConfigMap with Allow on
// UPDATE (one that reads another turns the update rules off for good), and
// the binding of gpureservation-static-policy must be there; each fault
// fails, or warns while install.sh runs. Before the install, and with
// everything there, it passes; a read that fails warns.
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
		bound   = "echo 'opengpuaas/opengpuaas-policy-params Deny CREATE'"
		present = "echo 'opengpuaas-policy-params '"
		armed   = "echo 'opengpuaas-policy-params true'"
		guarded = "echo validatingadmissionpolicybinding.admissionregistration.k8s.io/policy-params-protection"
		// The defaults of updates and static.
		updated = "echo 'opengpuaas/opengpuaas-policy-params Allow UPDATE'"
		static  = "echo validatingadmissionpolicybinding.admissionregistration.k8s.io/gpureservation-static-policy"
	)
	tests := []struct {
		name       string
		binding    string // what the stub does for the binding gpureservation-policy
		configMap  string // for the ConfigMap
		guard      string // for the binding of policy-params-protection
		updates    string // for the binding gpureservation-policy-updates; "" is updated
		static     string // for the binding of gpureservation-static-policy; "" is static
		installing bool
		want       string
		fails      int
	}{
		{"before the install", ":", "exit 1", "exit 1", "exit 1", "exit 1", false, "PASS  policy parameters: gpureservation-policy is not bound yet", 0},
		{"present", bound, present, guarded, "", "", false, "PASS  policy parameters: ConfigMap opengpuaas/opengpuaas-policy-params is there, guarded by policy-params-protection", 0},
		{"bindings in place", bound, present, guarded, "", "", false,
			"PASS  policy parameters: gpureservation-policy judges creates (Deny) and updates (Allow) with opengpuaas/opengpuaas-policy-params, beside gpureservation-static-policy", 0},
		{"missing", bound, ":", guarded, "", "", false, "FAIL  policy parameters: ConfigMap opengpuaas/opengpuaas-policy-params is missing: gpureservation-policy refuses every GPUReservation create (parameterNotFoundAction: Deny) and judges no update", 1},
		{"missing while install.sh runs", bound, ":", guarded, "", "", true, "WARN  policy parameters: ConfigMap opengpuaas/opengpuaas-policy-params is missing: every GPUReservation create is refused until this install re-creates it", 0},
		{"unguarded", bound, present, ":", "", "", false, "FAIL  policy parameters: the binding policy-params-protection is missing", 1},
		{"unguarded while install.sh runs", bound, present, ":", "", "", true, "WARN  policy parameters: the binding policy-params-protection is missing: this install re-creates it", 0},
		{"the break-glass label left", bound, armed, guarded, "", "", false, "WARN  policy parameters: ConfigMap opengpuaas/opengpuaas-policy-params carries opengpuaas.io/allow-delete=true", 0},
		{"the binding cannot be read", "exit 1", "exit 1", "exit 1", "exit 1", "exit 1", false, "WARN  policy parameters: cannot read the binding gpureservation-policy", 0},
		{"the ConfigMap cannot be read", bound, "exit 1", guarded, "", "", false, "WARN  policy parameters: cannot read the ConfigMap opengpuaas/opengpuaas-policy-params", 0},
		{"the guard cannot be read", bound, present, "exit 1", "", "", false, "WARN  policy parameters: cannot read the binding policy-params-protection", 0},
		// Decision 79.
		{"creates binding of an older version", "echo 'opengpuaas/opengpuaas-policy-params Deny '", present, guarded, ":", ":", false,
			"FAIL  policy parameters: the binding gpureservation-policy has parameterNotFoundAction and operations 'Deny ', want 'Deny CREATE' (decision 79)", 3},
		{"an upgrade while install.sh runs", "echo 'opengpuaas/opengpuaas-policy-params Deny '", present, guarded, ":", ":", true,
			"WARN  policy parameters: the binding gpureservation-policy-updates is missing: gpureservation-policy no longer judges GPUReservation updates (renewals within the level maximum, team and level): this install re-applies it", 0},
		{"updates binding missing", bound, present, guarded, ":", "", false,
			"FAIL  policy parameters: the binding gpureservation-policy-updates is missing", 1},
		{"updates binding reads another ConfigMap", bound, present, guarded, "echo 'opengpuaas/other Allow UPDATE'", "", false,
			"FAIL  policy parameters: the binding gpureservation-policy-updates is 'opengpuaas/other Allow UPDATE', want 'opengpuaas/opengpuaas-policy-params Allow UPDATE'", 1},
		{"updates binding denies", bound, present, guarded, "echo 'opengpuaas/opengpuaas-policy-params Deny UPDATE'", "", false,
			"FAIL  policy parameters: the binding gpureservation-policy-updates is 'opengpuaas/opengpuaas-policy-params Deny UPDATE'", 1},
		{"updates binding cannot be read", bound, present, guarded, "exit 1", "", false,
			"WARN  policy parameters: cannot read the binding gpureservation-policy-updates", 0},
		{"static binding missing", bound, present, guarded, "", ":", false,
			"FAIL  policy parameters: the binding gpureservation-static-policy is missing: nothing judges who removes or adds the finalizers", 1},
		{"static binding missing while install.sh runs", bound, present, guarded, "", ":", true,
			"WARN  policy parameters: the binding gpureservation-static-policy is missing: nothing judges who removes or adds the finalizers of a GPUReservation, decides a Lifetime request, sets Reclaim now or changes the requester: this install re-applies it", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.updates == "" {
				tt.updates = updated
			}
			if tt.static == "" {
				tt.static = static
			}
			stub := `case "$*" in
whoami) echo admin ;;
"get validatingadmissionpolicybinding gpureservation-policy "*) ` + tt.binding + ` ;;
"get validatingadmissionpolicybinding gpureservation-policy-updates "*) ` + tt.updates + ` ;;
"get validatingadmissionpolicybinding gpureservation-static-policy "*) ` + tt.static + ` ;;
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
