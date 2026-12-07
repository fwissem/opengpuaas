package pools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreflightExistingClaims runs the program of check 20 of
// scripts/preflight.sh: the ResourceClaimTemplates and ResourceClaims that
// request a pool or a protected class are listed, each class once, but the
// controller's claims: labelled app.kubernetes.io/part-of=opengpuaas, with
// a controller owner reference whose kind, name and UID are those of a
// GPUReservation that exists in the claim's namespace (the "@@gr" lines).
// A label or an owner reference alone can be written by anyone who could
// create the claim (security review of #159, L2): such a claim is listed,
// marked when it carries the label.
func TestPreflightExistingClaims(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' ec_awk <<'AWK' || true")
	input := strings.Join([]string{
		"@@gr team-a r1 uid-1",
		"@@gr team-b r1 uid-2",
		// The controller's claim: label and the controller owner reference
		// of an existing reservation.
		"claim|team-a/gpu-r1|opengpuaas|GPUReservation/r1/uid-1|gpu-a.example.com ",
		// The label alone, the owner alone, a reservation's UID that is not
		// its own, a reservation of another namespace, one that is gone.
		"claim|team-a/forged|opengpuaas||gpu-a.example.com ",
		"claim|team-a/owned|other|GPUReservation/r1/uid-1| gpu-a.example.com gpu-a.example.com",
		"claim|team-a/wrong-uid|opengpuaas|GPUReservation/r1/uid-2|gpu-a.example.com",
		"claim|team-c/elsewhere|opengpuaas|GPUReservation/r1/uid-2|gpu-a.example.com",
		"claim|team-a/gone|opengpuaas|GPUReservation/r9/uid-9|gpu-a.example.com",
		// A pod's claim from a template, on a protected class.
		"claim|nvidia-gpu-operator/dcgm-abc||Pod/dcgm-0/uid-p|gpu.nvidia.com ",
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
		"claim team-a/forged (gpu-a.example.com) labelled OpenGPUaaS",
		"claim team-a/owned (gpu-a.example.com)",
		"claim team-a/wrong-uid (gpu-a.example.com) labelled OpenGPUaaS",
		"claim team-c/elsewhere (gpu-a.example.com) labelled OpenGPUaaS",
		"claim team-a/gone (gpu-a.example.com) labelled OpenGPUaaS",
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

// claimObjects are what check 20 lists, as the API server returns them: the
// GPU Operator's DCGM template and a claim made from it (admin access to a
// protected class only), a template that also asks a protected class
// without admin access, one that asks admin access to a pool, and one with
// a protected class among alternatives (which cannot ask admin access).
const claimObjects = `apiVersion: v1
kind: List
items:
- apiVersion: resource.k8s.io/v1
  kind: ResourceClaimTemplate
  metadata: {name: dcgm, namespace: nvidia-gpu-operator}
  spec: {spec: {devices: {requests: [{name: gpu, exactly: {deviceClassName: gpu.nvidia.com, adminAccess: true}}]}}}
- apiVersion: resource.k8s.io/v1
  kind: ResourceClaimTemplate
  metadata: {name: mixed, namespace: team-d}
  spec: {spec: {devices: {requests: [{name: a, exactly: {deviceClassName: gpu.nvidia.com, adminAccess: true}}, {name: b, exactly: {deviceClassName: mig.nvidia.com}}]}}}
- apiVersion: resource.k8s.io/v1
  kind: ResourceClaimTemplate
  metadata: {name: pool-admin, namespace: team-d}
  spec: {spec: {devices: {requests: [{name: a, exactly: {deviceClassName: gpu-a.example.com, adminAccess: true}}]}}}
- apiVersion: resource.k8s.io/v1
  kind: ResourceClaimTemplate
  metadata: {name: alt, namespace: team-d}
  spec: {spec: {devices: {requests: [{name: a, firstAvailable: [{name: x, deviceClassName: nic.example.com}, {name: y, deviceClassName: gpu.nvidia.com}]}]}}}
- apiVersion: resource.k8s.io/v1
  kind: ResourceClaim
  metadata:
    name: dcgm-abc
    namespace: nvidia-gpu-operator
    ownerReferences: [{apiVersion: v1, kind: Pod, name: dcgm-0, uid: uid-p, controller: true}]
  spec: {devices: {requests: [{name: gpu, exactly: {deviceClassName: gpu.nvidia.com, adminAccess: true}}]}}
- apiVersion: resource.k8s.io/v1
  kind: ResourceClaim
  metadata: {name: stale, namespace: team-e}
  spec: {devices: {requests: [{name: gpu, exactly: {deviceClassName: gpu.nvidia.com, adminAccess: true}}]}}
- apiVersion: resource.k8s.io/v1
  kind: ResourceClaimTemplate
  metadata: {name: inert, namespace: team-e}
  spec: {spec: {devices: {requests: [{name: gpu, exactly: {deviceClassName: gpu.nvidia.com, adminAccess: true}}]}}}
`

// TestPreflightExistingClaimsAdminAccess runs check 20's jsonpath and its
// program on claimObjects (decision 64, audit O-11): a template or claim
// whose every request for a pool or a protected class asks admin access to
// a protected class is expected ("@@expected", not warned about): Kubernetes
// allows it only in the namespaces check 21 lists, and the GPU Operator's
// two templates are of that shape. A claim counts so only while its
// namespace is labelled now (adminns): Kubernetes checks the label when the
// claim is created, so a claim outlives a removed label, while a claim from
// a template there is refused (review of #177 L3). Admin access to a pool,
// or any request without it, is listed as before. The jsonpath runs in
// kubectl offline (label --local), per object: the script's outer range over
// items is cut.
func TestPreflightExistingClaimsAdminAccess(t *testing.T) {
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatalf("kubectl is needed to run check 20's jsonpath: %v", err)
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "objects.yaml")
	if err := os.WriteFile(file, []byte(claimObjects), 0o600); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for _, v := range []string{"ec_tmpl", "ec_claim"} {
		_, rest, ok := strings.Cut(strings.ReplaceAll(string(script), "\r\n", "\n"), "\n  "+v+"='{range .items[*]}")
		inner, _, ok2 := strings.Cut(rest, "{end}'\n")
		if !ok || !ok2 {
			t.Fatalf("scripts/preflight.sh has no line %s='{range .items[*]}...{end}'", v)
		}
		b, err := exec.CommandContext(t.Context(), kubectl, "label", "--local", "-f", file, "checked=yes", "-o", "jsonpath="+inner).Output()
		if err != nil {
			t.Fatalf("kubectl jsonpath of %s: %v", v, err)
		}
		lines.Write(b)
	}
	got := runAwk(t, awkProgram(t, "IFS= read -r -d '' ec_awk <<'AWK' || true"), strings.ReplaceAll(lines.String(), "\r\n", "\n"),
		"classes=gpu-a.example.com,gpu.nvidia.com,mig.nvidia.com", "protected=gpu.nvidia.com,mig.nvidia.com",
		"adminns=other nvidia-gpu-operator")
	want := strings.Join([]string{
		"@@expected template nvidia-gpu-operator/dcgm (gpu.nvidia.com)",
		"template team-d/mixed (mig.nvidia.com)",
		"template team-d/pool-admin (gpu-a.example.com)",
		"template team-d/alt (gpu.nvidia.com)",
		"@@expected template team-e/inert (gpu.nvidia.com)",
		"@@expected claim nvidia-gpu-operator/dcgm-abc (gpu.nvidia.com)",
		"claim team-e/stale (gpu.nvidia.com)",
		"",
	}, "\n")
	if got != want {
		t.Errorf("check 20 printed\n%s\nwant\n%s\nfrom\n%s", got, want, lines.String())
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

// adminAccessStub is fullRunStub with a project request template that labels
// every self-provisioned project for admin access, and one namespace that
// carries the label (security review of #159, M1).
const adminAccessStub = `case "$*" in
"get projects.config.openshift.io cluster "*) echo project-request; exit 0 ;;
"-n openshift-config get templates.template.openshift.io project-request "*)
  printf '{"resource.kubernetes.io/admin-access":"true"}\n'; exit 0 ;;
"get namespaces -l resource.kubernetes.io/admin-access=true "*) echo "monitoring-a team-x"; exit 0 ;;
esac
` + fullRunStub

// TestPreflightAdminAccess: check 16 fails on a project request template
// that labels projects for admin access, and check 21 lists the namespaces
// labelled for it, whose users may claim admin access to every device of a
// protected class.
func TestPreflightAdminAccess(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	kustomize, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatalf("kubectl is needed to render the overlay: %v", err)
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	overlay, _ := filepath.Abs(filepath.Join("..", "..", "deploy", "overlays", "example"))
	dir := t.TempDir()
	for name, body := range map[string]string{"oc": adminAccessStub, "sleep": "exit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--skip-pull-check", filepath.ToSlash(overlay))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize), "STUB_UNKNOWN=0", "PREFLIGHT_MIG_SETTLE_SECONDS=0")
	b, _ := cmd.CombinedOutput() // other checks fail against the stub by design
	out := strings.ReplaceAll(string(b), "\r\n", "\n")
	for _, w := range []string{
		"FAIL  namespace labels: the project request template project-request sets resource.kubernetes.io/admin-access to true",
		"WARN  admin access: the namespaces monitoring-a, team-x are labelled resource.kubernetes.io/admin-access",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q in:\n%s", w, out)
		}
	}
}
