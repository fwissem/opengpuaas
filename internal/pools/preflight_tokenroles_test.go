package pools

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreflightTokenRoles: a ClusterRoleBinding of one of the two roles that
// limit a portal token fails check 16, whoever it names. The stub has no role
// at all: a binding outlives its role and works again after the next install.
func TestPreflightTokenRoles(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const other = `ClusterRole\tedit\tothers\t User/a\nClusterRole\topengpuaas-pool-editor-2\tlike\t User/a\nRole\topengpuaas-pool-editor\todd\t User/a\n`
	for _, tt := range []struct{ name, bindings, want string }{
		{"none", other, "PASS  portal token roles: no ClusterRoleBinding"},
		{"no binding at all", "", "PASS  portal token roles: no ClusterRoleBinding"},
		{"a person", other + `ClusterRole\topengpuaas-pool-editor\tmistake\t User/a\n`, "FAIL  portal token roles: mistake binds opengpuaas-pool-editor to User/a."},
		{"a group, and the other role", `ClusterRole\topengpuaas-pool-editor\tmistake\t Group/g User/b\nClusterRole\topengpuaas-namespace-labeler\tolder\t ServiceAccount/s\n`,
			"FAIL  portal token roles: mistake binds opengpuaas-pool-editor to Group/g User/b; older binds opengpuaas-namespace-labeler to ServiceAccount/s."},
		{"no subject", `ClusterRole\topengpuaas-pool-editor\tempty\t\n`, "FAIL  portal token roles: empty binds opengpuaas-pool-editor to nobody yet."},
		{"unreadable", "FAIL", "FAIL  portal token roles: cannot list the ClusterRoleBindings"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			list := `printf '` + tt.bindings + `'`
			if tt.bindings == "FAIL" {
				list = "echo forbidden >&2; exit 1"
			}
			cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--check", "namespace-writers")
			cmd.Dir = t.TempDir()
			cmd.Env = stubOC(t, `case "$1 $2" in
"whoami "*) echo admin ;;
"get clusterrolebindings") `+list+` ;;
*) exit 1 ;;
esac
`)
			b, err := cmd.CombinedOutput()
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			var lines []string
			for line := range strings.Lines(out) {
				if strings.Contains(line, "portal token roles") {
					lines = append(lines, line)
				}
			}
			if len(lines) != 1 || !strings.HasPrefix(lines[0], tt.want) {
				t.Errorf("%q, want one line %q; all:\n%s", lines, tt.want, out)
			}
			if err == nil {
				t.Error("the stub answers no other question, and the check passes")
			}
		})
	}
}
