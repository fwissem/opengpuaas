package pools

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreflightEmptySlices runs check 22 alone against a stub oc: a
// ResourceSlice that publishes no device (upstream issue 1575) is a warning
// that names it, a node and the driver; slices that all publish a device pass.
func TestPreflightEmptySlices(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		slice string // what the stub prints for oc get resourceslices
		want  string
	}{
		{"every slice has a device", "a\\tgpu.nvidia.com\\tn1\\tgpu-0 gpu-1\\t\\n", "PASS  empty ResourceSlices: every ResourceSlice publishes a device"},
		{"one slice is empty", "a\\tgpu.nvidia.com\\tn1\\tgpu-0\\t\\nb\\tgpu.nvidia.com\\tn2\\t\\t\\n", "WARN  empty ResourceSlices: b (driver gpu.nvidia.com, node n2) publish no device."},
		// Devices and SharedCounters never share a slice: a counters-only slice is not empty.
		{"a counters-only slice", "a\\tgpu.nvidia.com\\tn1\\tgpu-0\\t\\nc\\tgpu.nvidia.com\\tn1\\t\\tgpu-0-counters\\n", "PASS  empty ResourceSlices: every ResourceSlice publishes a device"},
		{"no slice at all", "", "PASS  empty ResourceSlices: every ResourceSlice publishes a device"},
		{"the list fails", "FAIL", "WARN  empty ResourceSlices: cannot list the ResourceSlices"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := `case "$1" in
whoami) echo admin ;;
get) printf '` + tt.slice + `' ;;
*) exit 1 ;;
esac
`
			if tt.slice == "FAIL" {
				stub = "case \"$1\" in whoami) echo admin ;; *) exit 1 ;; esac\n"
			}
			cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--check", "empty-slices")
			cmd.Dir = t.TempDir()
			cmd.Env = stubOC(t, stub)
			b, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("preflight: %v\n%s", err, b)
			}
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			if !strings.Contains(out, tt.want) || !strings.Contains(out, "Result: 0 failed") {
				t.Errorf("want %q and no failure in:\n%s", tt.want, out)
			}
		})
	}
}
