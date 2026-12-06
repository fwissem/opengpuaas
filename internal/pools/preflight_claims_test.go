package pools

import (
	"strings"
	"testing"
)

// TestPreflightExistingClaims runs the program of check 20 of
// scripts/preflight.sh: the ResourceClaimTemplates and ResourceClaims that
// request a pool or a protected class and are not OpenGPUaaS's own (a claim
// labelled app.kubernetes.io/part-of=opengpuaas and owned by a
// GPUReservation) are listed, each class once.
func TestPreflightExistingClaims(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' ec_awk <<'AWK' || true")
	input := strings.Join([]string{
		// The controller's claim: label and owner.
		"claim|team-a/gpu-r1|opengpuaas|GPUReservation|gpu-a.example.com ",
		// The label alone, or the owner alone, is not enough.
		"claim|team-a/forged|opengpuaas||gpu-a.example.com ",
		"claim|team-a/owned|other|GPUReservation| gpu-a.example.com gpu-a.example.com",
		// A pod's claim from a template, on a protected class.
		"claim|nvidia-gpu-operator/dcgm-abc||Pod|gpu.nvidia.com ",
		"template|nvidia-gpu-operator/dcgm|||gpu.nvidia.com ",
		// Another class, or no request.
		"template|team-b/nic|||nic.example.com ",
		"claim|team-b/empty||| ",
		// Both a pool and a protected class, the pool in an alternative.
		"template|team-c/both|||mig.nvidia.com gpu-a.example.com",
		"",
	}, "\n")
	got := runAwk(t, program, input, "classes=gpu-a.example.com,gpu.nvidia.com,mig.nvidia.com")
	want := strings.Join([]string{
		"claim team-a/forged (gpu-a.example.com)",
		"claim team-a/owned (gpu-a.example.com)",
		"claim nvidia-gpu-operator/dcgm-abc (gpu.nvidia.com)",
		"template nvidia-gpu-operator/dcgm (gpu.nvidia.com)",
		"template team-c/both (mig.nvidia.com, gpu-a.example.com)",
		"",
	}, "\n")
	if got != want {
		t.Errorf("check 20 printed\n%s\nwant\n%s", got, want)
	}
	if got := runAwk(t, program, input, "classes="); got != "" {
		t.Errorf("without classes check 20 printed\n%s", got)
	}
}

// TestPreflightProtectedRecords: check 15 reads the protected classes of
// the parameter ConfigMap and the protectedDeviceClasses literals of the
// rendered overlay.
func TestPreflightProtectedRecords(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' ag_awk <<'AWK' || true")
	rendered := `apiVersion: v1
data:
  pools: a100-80gb
  protectedDeviceClasses: mig.nvidia.com, gpu.nvidia.com
kind: ConfigMap
metadata:
  name: opengpuaas-policy-params
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: gpu-claim-write-protection
spec:
  variables:
  - name: protectedDeviceClasses
    expression: '["mig.nvidia.com", "gpu.nvidia.com"]'
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: gpu-extended-resource-protection
spec:
  variables:
  - name: protectedDeviceClasses
    expression: '[]'
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: gpu-claim-template-write-protection
spec:
  variables:
  - name: protectedDeviceClasses
    expression: variables.pools
`
	var got []string
	for _, l := range strings.Split(runAwk(t, program, rendered), "\n") {
		if strings.Contains(l, " protected ") {
			got = append(got, l)
		}
	}
	want := []string{
		"configmap opengpuaas-policy-params protected gpu.nvidia.com,mig.nvidia.com",
		"policy gpu-claim-write-protection protected gpu.nvidia.com,mig.nvidia.com",
		"policy gpu-extended-resource-protection protected -",
		"policy gpu-claim-template-write-protection protected BAD",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("records\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
