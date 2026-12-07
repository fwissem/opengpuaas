package pools

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreflightDevicePlugin runs check 23 alone against a stub oc (C3-1): a
// node that publishes a DRA ResourceSlice and advertises GPUs through the
// GPU Operator's device plugin (nvidia.com/gpu, nvidia.com/mig-*, in capacity
// or allocatable, not 0) is a FAIL that names it and says how to turn the
// device plugin off; a resource left at 0 by a device plugin turned off, a
// GPU node without a ResourceSlice and other resources pass.
func TestPreflightDevicePlugin(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const slices = `gpu.nvidia.com\tn1\ngpu.nvidia.com\tn2\n`
	tests := []struct {
		name   string
		slices string // what the stub prints for oc get resourceslices
		nodes  string // and for oc get nodes
		want   string
		failed bool
	}{
		{"device plugin off", slices, `n1\tcpu=8\tnvidia.com/gpu=0\nn2\tcpu=8\n`, "PASS  device-plugin GPUs: no pool node advertises", false},
		{"whole GPUs on a pool node", slices, `n1\tcpu=8\tnvidia.com/gpu=2\tnvidia.com/gpu=2\nn2\tcpu=8\n`,
			"FAIL  device-plugin GPUs: n1 (nvidia.com/gpu=2) advertise", true},
		{"MIG devices on a pool node", slices, `n1\tcpu=8\nn2\tnvidia.com/mig-1g.10gb=7\tnvidia.com/mig-3g.40gb=1\n`,
			"FAIL  device-plugin GPUs: n2 (nvidia.com/mig-1g.10gb=7 nvidia.com/mig-3g.40gb=1) advertise", true},
		{"shared GPUs on a pool node", slices, `n1\tnvidia.com/gpu.shared=8\nn2\tcpu=8\n`,
			"FAIL  device-plugin GPUs: n1 (nvidia.com/gpu.shared=8) advertise", true},
		{"a GPU node outside the pools", slices, `n1\tcpu=8\nn2\tcpu=8\nn3\tnvidia.com/gpu=4\n`, "PASS  device-plugin GPUs: no pool node advertises", false},
		{"another resource", slices, `n1\tnvidia.com/gpu-x=1\nn2\tcpu=8\n`, "PASS  device-plugin GPUs: no pool node advertises", false},
		{"no ResourceSlice", "", `n3\tnvidia.com/gpu=4\n`, "PASS  device-plugin GPUs: no pool node advertises", false},
		{"the nodes cannot be read", slices, "FAIL", "WARN  device-plugin GPUs: cannot list the nodes", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := `printf '` + tt.nodes + `'`
			if tt.nodes == "FAIL" {
				nodes = "exit 1"
			}
			stub := `case "$1 $2" in
"whoami "*) echo admin ;;
"get resourceslices.resource.k8s.io") printf '` + tt.slices + `' ;;
"get nodes") ` + nodes + ` ;;
*) exit 1 ;;
esac
`
			cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--check", "device-plugin")
			cmd.Dir = t.TempDir()
			cmd.Env = stubOC(t, stub)
			b, err := cmd.CombinedOutput()
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			if tt.failed != (err != nil) {
				t.Errorf("exit error %v, want failed=%v:\n%s", err, tt.failed, out)
			}
			if !strings.Contains(out, tt.want) {
				t.Errorf("want %q in:\n%s", tt.want, out)
			}
			if tt.failed && !strings.Contains(out, "nvidia.com/gpu.deploy.device-plugin=false") {
				t.Errorf("the FAIL line does not say how to turn the device plugin off:\n%s", out)
			}
		})
	}
}
