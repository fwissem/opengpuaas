package pools

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// renderedPolicy is gpu-extended-resource-protection as oc kustomize prints
// it, with the literal devicePluginResourceNames set to names.
func renderedPolicy(names string) string {
	return `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: gpu-extended-resource-protection
spec:
  failurePolicy: Fail
  variables:
  - expression: '["gpu-a.example.com"]'
    name: pools
  - expression: '` + names + `'
    name: devicePluginResourceNames
  - expression: '"opengpuaas.io/team"'
    name: teamLabel
`
}

// TestPreflightDevicePlugin runs check 23 alone against a stub oc (C3-1): a
// node that publishes a DRA ResourceSlice and advertises GPUs through a
// device plugin (in capacity or allocatable, not 0) is a FAIL that names it
// and says how to keep the device plugin off; a resource left at 0 by a
// device plugin turned off, a GPU node without a ResourceSlice and other
// resources pass. Without an overlay the names are the NVIDIA defaults;
// with one, the policy's devicePluginResourceNames literal, which must be
// valid names or prefixes (L1, L2). No pool node at all is a warning (L3).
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
	const pass = "PASS  device-plugin GPUs: no pool node advertises"
	tests := []struct {
		name   string
		names  string // the policy literal of the rendered overlay; "" runs without an overlay
		slices string // what the stub prints for oc get resourceslices
		nodes  string // and for oc get nodes
		want   string
		failed bool
		howTo  bool // the FAIL line says how to keep the device plugin off
	}{
		{"device plugin off", "", slices, `n1\tcpu=8\tnvidia.com/gpu=0\nn2\tcpu=8\n`, pass, false, false},
		{"whole GPUs on a pool node", "", slices, `n1\tcpu=8\tnvidia.com/gpu=2\tnvidia.com/gpu=2\nn2\tcpu=8\n`,
			"FAIL  device-plugin GPUs: n1 (nvidia.com/gpu=2) advertise", true, true},
		{"MIG devices on a pool node", "", slices, `n1\tcpu=8\nn2\tnvidia.com/mig-1g.10gb=7\tnvidia.com/mig-3g.40gb=1\n`,
			"FAIL  device-plugin GPUs: n2 (nvidia.com/mig-1g.10gb=7 nvidia.com/mig-3g.40gb=1) advertise", true, true},
		{"shared GPUs on a pool node", "", slices, `n1\tnvidia.com/gpu.shared=8\nn2\tcpu=8\n`,
			"FAIL  device-plugin GPUs: n1 (nvidia.com/gpu.shared=8) advertise", true, true},
		{"a GPU node outside the pools", "", slices, `n1\tcpu=8\nn2\tcpu=8\nn3\tnvidia.com/gpu=4\n`, pass, false, false},
		{"another resource", "", slices, `n1\tnvidia.com/gpu-x=1\nn2\tcpu=8\n`, pass, false, false},
		{"no pool node", "", "", `n3\tnvidia.com/gpu=4\n`, "WARN  device-plugin GPUs: no node publishes a ResourceSlice", false, false},
		{"the nodes cannot be read", "", slices, "FAIL", "WARN  device-plugin GPUs: cannot list the nodes", false, false},
		// L1: the overlay's names, not the NVIDIA defaults.
		{"the overlay's prefix", `["example.com/gpu", "example.com/vgpu-*"]`, slices, `n1\texample.com/vgpu-a=1\nn2\tnvidia.com/gpu=1\n`,
			"FAIL  device-plugin GPUs: n1 (example.com/vgpu-a=1) advertise", true, true},
		{"a name the overlay does not list", `["example.com/gpu"]`, slices, `n1\tnvidia.com/gpu=1\nn2\tcpu=8\n`, pass, false, false},
		{"the rule turned off", `[]`, slices, `n1\tnvidia.com/gpu=1\nn2\tcpu=8\n`,
			"WARN  device-plugin GPUs not checked: devicePluginResourceNames is []", false, false},
		// L2: names the operator refuses.
		{"a star alone", `["*"]`, slices, `n1\tcpu=8\n`,
			`FAIL  device-plugin GPUs: devicePluginResourceNames of gpu-extended-resource-protection lists "*"`, true, false},
		{"a prefix without a slash", `["nvidia.com*"]`, slices, `n1\tcpu=8\n`, `lists "nvidia.com*"`, true, false},
		{"a star inside", `["nvidia.com/gpu", "nvidia.com/mig-*.shared"]`, slices, `n1\tcpu=8\n`, `lists "nvidia.com/mig-*.shared"`, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := `printf '` + tt.nodes + `'`
			if tt.nodes == "FAIL" {
				nodes = "exit 1"
			}
			stub := `case "$1 $2" in
"whoami "*) echo admin ;;
"kustomize "*) cat "$2/rendered.yaml" ;;
"get resourceslices.resource.k8s.io") printf '` + tt.slices + `' ;;
"get nodes") ` + nodes + ` ;;
"-n opengpuaas") ;; # nothing installed (the GPU stack switch)
*) exit 1 ;;
esac
`
			args := []string{filepath.ToSlash(script), "--check", "device-plugin"}
			if tt.names != "" {
				overlay := t.TempDir()
				if err := os.WriteFile(filepath.Join(overlay, "rendered.yaml"), []byte(renderedPolicy(tt.names)), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, filepath.ToSlash(overlay))
			}
			cmd := exec.CommandContext(t.Context(), bash, args...)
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
			if tt.howTo && (!strings.Contains(out, "nvidia.com/gpu.deploy.device-plugin=false") || !strings.Contains(out, "MachineSet")) {
				t.Errorf("the FAIL line does not say how to keep the device plugin off:\n%s", out)
			}
		})
	}
}

// TestPreflightStackSwitch: with switchGPUStack on in the overlay, every
// device-plugin name must be one the switch counts pods by, as the operator
// requires (Settings.Validate): the check and inventory.IsDevicePluginGPU, the
// count itself, must agree. Off, any list passes and nothing is said.
func TestPreflightStackSwitch(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// No pool node: check 23 only warns.
	const stub = `case "$1 $2" in
"whoami "*) echo admin ;;
"kustomize "*) cat "$2/rendered.yaml" ;;
"get resourceslices.resource.k8s.io"|"get nodes") ;;
"-n opengpuaas") ;; # nothing installed
*) exit 1 ;;
esac
`
	const other = "apiVersion: v1\ndata:\n  switchGPUStack: \"false\"\nkind: ConfigMap\nmetadata:\n  name: another\n---\n"
	for name, tt := range map[string]struct {
		on     string
		names  []string
		noList bool
		before string // another document of the overlay
	}{
		"single quotes, off": {on: `'false'`, names: []string{"example.com/gpu"}},
		"empty":              {on: `""`, names: []string{"example.com/gpu"}},
		"off, a comment":     {on: `"false" # not here`, names: []string{"example.com/gpu"}},
		// Anything but false and empty may be on: the controller keeps its last
		// value for one it cannot read.
		"a space after":             {on: `"false "`, names: []string{"example.com/gpu"}},
		"a space before":            {on: `" false"`, names: []string{"example.com/gpu"}},
		"two words":                 {on: `"false x"`, names: []string{"example.com/gpu"}},
		"a space":                   {on: `" "`, names: []string{"example.com/gpu"}},
		"a capital":                 {on: `"True"`, names: []string{"example.com/gpu"}},
		"a block":                   {on: "|\n    false", names: []string{"example.com/gpu"}},
		"a folded block":            {on: ">-\n    true", names: []string{"example.com/gpu"}},
		"an escape":                 {on: `"fals\x65"`, names: []string{"example.com/gpu"}},
		"no value":                  {on: ``, names: []string{"example.com/gpu"}},
		"a space, counted":          {on: `"false "`, names: inventory.DevicePluginGPUNames},
		"a space after, no list":    {on: `"false "`, noList: true},
		"defaults":                  {on: `"true"`, names: inventory.DevicePluginGPUNames},
		"MIG profiles":              {on: `"true"`, names: []string{"nvidia.com/mig-1g.10gb", "nvidia.com/mig-3g*"}},
		"the rule off":              {on: `"true"`},
		"renamed, among others":     {on: `"true"`, names: []string{"nvidia.com/gpu", "example.com/gpu", "nvidia.com/gpu*", "nvidia.com/mi*"}},
		"renamed, switch off":       {on: `"false"`, names: []string{"example.com/gpu"}},
		"no list":                   {on: `"true"`, noList: true},
		"no list, switch off":       {on: `"false"`, noList: true},
		"the key in another object": {on: `"true"`, names: []string{"example.com/gpu"}, before: other},
	} {
		t.Run(name, func(t *testing.T) {
			var quoted, uncounted []string
			for _, n := range tt.names {
				quoted = append(quoted, `"`+n+`"`)
				if !inventory.IsDevicePluginGPU(corev1.ResourceName(n)) {
					uncounted = append(uncounted, `"`+n+`"`)
				}
			}
			slices.Sort(uncounted) // as the records are
			overlay := t.TempDir()
			rendered := tt.before + "apiVersion: v1\ndata:\n  switchGPUStack: " + tt.on + "\nkind: ConfigMap\nmetadata:\n  name: opengpuaas-policy-params\n"
			if !tt.noList {
				rendered += "---\n" + renderedPolicy("["+strings.Join(quoted, ", ")+"]")
			}
			if err := os.WriteFile(filepath.Join(overlay, "rendered.yaml"), []byte(rendered), 0o600); err != nil {
				t.Fatal(err)
			}
			off := slices.Contains([]string{`"false"`, `'false'`, `""`, `"false" # not here`}, tt.on)
			is := "is true"
			if tt.on != `"true"` {
				is = "may be on (its value is not exactly true or false)"
			}
			want := "PASS  GPU stack switch: switchGPUStack " + is
			failed := !off && (tt.noList || len(uncounted) > 0)
			if failed && tt.noList {
				want = "FAIL  GPU stack switch: switchGPUStack " + is + " and "
			} else if failed {
				want = "FAIL  GPU stack switch: switchGPUStack " + is + " while devicePluginResourceNames lists " + strings.Join(uncounted, ", ") + ":"
			}
			// The whole preflight fails on this stub for other reasons.
			for _, args := range [][]string{{"--check", "device-plugin"}, nil} {
				cmd := exec.CommandContext(t.Context(), bash, append(append([]string{filepath.ToSlash(script)}, args...), filepath.ToSlash(overlay))...)
				cmd.Dir = t.TempDir()
				cmd.Env = stubOC(t, stub)
				b, err := cmd.CombinedOutput()
				out := strings.ReplaceAll(string(b), "\r\n", "\n")
				if args != nil && failed != (err != nil) {
					t.Errorf("exit error %v, want failed=%v:\n%s", err, failed, out)
				}
				if off == strings.Contains(out, "GPU stack switch") || !off && !strings.Contains(out, want) {
					t.Errorf("%v: want %q (only when the switch may be on) in:\n%s", args, want, out)
				}
			}
		})
	}
}

// TestPreflightStackSwitchLive: the overlay has the switch off and a name the
// switch does not count. install.sh writes the policies before the parameters,
// so the switch must be off in the cluster already.
func TestPreflightStackSwitchLive(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const order = "set the switch off and install, wait a minute, then add the name"
	value := func(v string) string { return "printf '%s' 'opengpuaas-policy-params=" + v + ".'" }
	for name, tt := range map[string]struct {
		params     string // what the stub does for the ConfigMap
		controller string // and for the Deployment of the controller
		names      string
		namespace  string
		want       string // "": nothing is said of the switch
	}{
		"off":                       {params: value("false")},
		"empty, or no such key":     {params: value("")},
		"on":                        {params: value("true"), want: "is not off"},
		"a space after":             {params: value("false "), want: "is not off"},
		"a line behind":             {params: "printf 'opengpuaas-policy-params=false\\n.'", want: "is not off"},
		"not readable":              {params: "exit 1", want: "cannot read"},
		"a first install":           {params: ":"},
		"installed, no parameters":  {params: ":", controller: "echo deployment.apps/opengpuaas-controller", want: "is missing"},
		"controller not readable":   {params: ":", controller: "exit 1", want: "cannot read"},
		"on, only counted names":    {params: value("true"), names: `["nvidia.com/gpu", "nvidia.com/mig-*"]`},
		"on, a list nobody reads":   {params: value("true"), names: `["a" + "b"]`, want: "is not off"},
		"on, in the namespace used": {params: value("true"), namespace: "elsewhere", want: "elsewhere/opengpuaas-policy-params is not off"},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.controller == "" {
				tt.controller = ":"
			}
			if tt.names == "" {
				tt.names = `["nvidia.com/gpu", "example.com/gpu"]`
			}
			if tt.namespace == "" {
				tt.namespace = "opengpuaas"
			}
			stub := `case "$1 $2" in
"whoami "*) echo admin ;;
"kustomize "*) cat "$2/rendered.yaml" ;;
"get resourceslices.resource.k8s.io"|"get nodes") ;;
"-n ` + tt.namespace + `") case "$3 $4 $5" in
  "get configmap opengpuaas-policy-params") ` + tt.params + ` ;;
  "get deployment opengpuaas-controller") ` + tt.controller + ` ;;
  *) exit 1 ;;
  esac ;;
*) exit 1 ;;
esac
`
			overlay := t.TempDir()
			rendered := "apiVersion: v1\ndata:\n  switchGPUStack: \"false\"\nkind: ConfigMap\nmetadata:\n  name: opengpuaas-policy-params\n  namespace: " +
				tt.namespace + "\n---\n" + renderedPolicy(tt.names)
			if err := os.WriteFile(filepath.Join(overlay, "rendered.yaml"), []byte(rendered), 0o600); err != nil {
				t.Fatal(err)
			}
			// The whole preflight fails on this stub for other reasons.
			for _, args := range [][]string{{"--check", "device-plugin"}, nil} {
				cmd := exec.CommandContext(t.Context(), bash, append(append([]string{filepath.ToSlash(script)}, args...), filepath.ToSlash(overlay))...)
				cmd.Dir = t.TempDir()
				cmd.Env = stubOC(t, stub)
				b, err := cmd.CombinedOutput()
				out := strings.ReplaceAll(string(b), "\r\n", "\n")
				if args != nil && (tt.want != "") != (err != nil) && !strings.Contains(tt.names, "+") {
					t.Errorf("exit error %v:\n%s", err, out)
				}
				var said string
				for line := range strings.Lines(out) {
					if strings.Contains(line, "GPU stack switch") {
						said += line
					}
				}
				if tt.want == "" && said != "" || tt.want != "" && !(strings.HasPrefix(said, "FAIL  GPU stack switch: ") && strings.Contains(said, tt.want) && strings.Contains(said, order) && strings.Contains(said, "then wait a minute and bring no node back meanwhile")) {
					t.Errorf("%v: want %q, said %q", args, tt.want, said)
				}
			}
		})
	}
}

// TestPreflightStackSwitchTwoInstallations: with more than one ConfigMap of
// the parameters in the overlay, the live key looked at is the one that the
// controller of the overlay and the policies read, whatever the order of the
// documents; when they do not name one namespace, the check fails.
func TestPreflightStackSwitchTwoInstallations(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	params := func(ns string) string {
		return "apiVersion: v1\ndata:\n  switchGPUStack: \"false\"\nkind: ConfigMap\nmetadata:\n  name: opengpuaas-policy-params\n  namespace: " + ns + "\n"
	}
	controller := func(ns string) string {
		return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: opengpuaas-controller\n  namespace: " + ns + "\nspec:\n  template:\n    metadata:\n      name: opengpuaas-other\n      namespace: other\n"
	}
	binding := func(ns string) string {
		return "apiVersion: admissionregistration.k8s.io/v1\nkind: ValidatingAdmissionPolicyBinding\nmetadata:\n  name: gpureservation-policy\nspec:\n  paramRef:\n    name: opengpuaas-policy-params\n    namespace: " + ns + "\n    parameterNotFoundAction: Deny\n  policyName: gpureservation-policy\n"
	}
	const unclear = "do not name one namespace"
	for name, tt := range map[string]struct {
		docs []string
		live map[string]string // the live key by namespace
		want string            // "": nothing is said of the switch
	}{
		"on where the controller is": {
			docs: []string{params("used"), params("other"), controller("used"), binding("used")},
			live: map[string]string{"used": "true", "other": "false"}, want: "ConfigMap used/opengpuaas-policy-params is not off"},
		"on elsewhere only": {
			docs: []string{params("used"), params("other"), controller("used"), binding("used")},
			live: map[string]string{"used": "false", "other": "true"}},
		"no controller in the overlay": {
			docs: []string{params("used"), params("other")},
			live: map[string]string{"used": "false", "other": "false"}, want: unclear},
		"no controller, a binding": {
			docs: []string{params("used"), params("other"), binding("used")},
			live: map[string]string{"used": "false", "other": "false"}, want: unclear},
		"two controllers": {
			docs: []string{params("used"), params("other"), controller("used"), controller("other")},
			live: map[string]string{"used": "false", "other": "false"}, want: unclear},
		"a binding reads the other": {
			docs: []string{params("used"), params("other"), controller("used"), binding("used"), binding("other")},
			live: map[string]string{"used": "false", "other": "false"}, want: unclear},
		"no parameters beside the controller": {
			docs: []string{params("other"), controller("used"), binding("used")},
			live: map[string]string{"used": "false", "other": "false"}, want: unclear},
		"other parameters without a namespace": {
			docs: []string{params("used"), strings.Replace(params("x"), "  namespace: x\n", "", 1), controller("used")},
			live: map[string]string{"used": "false"}},
		"a controller without a namespace": {
			docs: []string{params("used"), params("other"), strings.Replace(controller("x"), "  namespace: x\n", "", 1)},
			live: map[string]string{"used": "false", "other": "false"}, want: unclear},
	} {
		for _, order := range []string{"first to last", "last to first"} {
			t.Run(name+", "+order, func(t *testing.T) {
				t.Parallel()
				docs := append(slices.Clone(tt.docs), renderedPolicy(`["nvidia.com/gpu", "example.com/gpu"]`))
				if order == "last to first" {
					slices.Reverse(docs)
				}
				stub := "case \"$1 $2 $3 $4 $5\" in\n\"whoami \"*) echo admin ;;\n\"kustomize \"*) cat \"$2/rendered.yaml\" ;;\n\"get resourceslices.resource.k8s.io \"*|\"get nodes \"*) ;;\n"
				for ns, v := range tt.live {
					stub += `"-n ` + ns + ` get configmap opengpuaas-policy-params") printf '%s' 'opengpuaas-policy-params=` + v + ".' ;;\n"
				}
				stub += "*) exit 1 ;;\nesac\n"
				overlay := t.TempDir()
				if err := os.WriteFile(filepath.Join(overlay, "rendered.yaml"), []byte(strings.Join(docs, "---\n")), 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--check", "device-plugin", filepath.ToSlash(overlay))
				cmd.Dir = t.TempDir()
				cmd.Env = stubOC(t, stub)
				b, err := cmd.CombinedOutput()
				out := string(b)
				if (tt.want != "") != (err != nil) {
					t.Errorf("exit error %v:\n%s", err, out)
				}
				if tt.want == "" && strings.Contains(out, "GPU stack switch") || !strings.Contains(out, tt.want) {
					t.Errorf("want %q in:\n%s", tt.want, out)
				}
			})
		}
	}
}
