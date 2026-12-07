package pools

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// migFixture is a cluster as check 18 of scripts/preflight.sh sees it: per
// driver its slices, in the order oc lists them, and the attribute names the
// controller is given.
type migFixture struct {
	name   string
	slices map[string][]resourcev1.ResourceSlice
	opts   inventory.Options
}

func strAttr(v string) resourcev1.DeviceAttribute {
	return resourcev1.DeviceAttribute{StringValue: ptr.To(v)}
}

// migDev is a pre-cut MIG device of card parent, as NVIDIA publishes it.
func migDev(name, parent string) resourcev1.Device {
	return resourcev1.Device{Name: name, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
		"type": strAttr("mig"), "parentUUID": strAttr(parent), "uuid": strAttr("MIG-" + name),
	}}
}

// gpuDev is a card not in MIG mode.
func gpuDev(name, uuid string) resourcev1.Device {
	return resourcev1.Device{Name: name, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
		"type": strAttr("gpu"), "uuid": strAttr(uuid),
	}}
}

// partDev is a device of a dynamic driver: it consumes its card's counters.
func partDev(name string) resourcev1.Device {
	return resourcev1.Device{Name: name, ConsumesCounters: []resourcev1.DeviceCounterConsumption{{CounterSet: "gpu-0-counters"}}}
}

func counterSlice(pool string, gen, count int64) resourcev1.ResourceSlice {
	s := slice(pool, gen, count)
	s.Spec.SharedCounters = []resourcev1.CounterSet{{Name: "gpu-0-counters"}}
	return s
}

// migFixtures are the cases of internal/inventory TestDetect, and more.
func migFixtures() []migFixture {
	const a, b = "gpu-a.example.com", "gpu-b.example.com"
	intCard := gpuDev("gpu-7", "")
	intCard.Attributes["uuid"] = resourcev1.DeviceAttribute{IntValue: ptr.To(int64(7))}
	qualified := migDev("gpu-0-mig-0", "GPU-0")
	qualified.Attributes = map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{a + "/type": strAttr("mig"), a + "/parentUUID": strAttr("GPU-0")}
	renamed := migDev("gpu-0-mig-0", "GPU-0")
	renamed.Attributes = map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"kind": strAttr("mig"), "parent": strAttr("GPU-0")}
	spaced := gpuDev("gpu-0", "GPU-0")
	spaced.Attributes["model"] = strAttr("NVIDIA A100 80GB PCIe")
	// Card 0 named by integers: a zero must not be lost on the way.
	zeroCard := gpuDev("gpu-0", "")
	zeroCard.Attributes["uuid"] = resourcev1.DeviceAttribute{IntValue: ptr.To(int64(0))}
	zeroMIG := migDev("gpu-0-mig-0", "")
	zeroMIG.Attributes["parentUUID"] = resourcev1.DeviceAttribute{IntValue: ptr.To(int64(0))}
	return []migFixture{
		{name: "a whole gpu beside mig devices of card 0, by integers",
			slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, migDev("gpu-1-mig-0", "GPU-1"), zeroMIG), slice("n2", 1, 1, zeroCard)}},
			opts:   inventory.Options{CardAttribute: "uuid"}},
		{name: "devices consuming counters", slices: map[string][]resourcev1.ResourceSlice{a: {counterSlice("n1", 1, 2), slice("n1", 1, 2, partDev("p-0"), partDev("full"))}}},
		{name: "plain mig devices", slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, migDev("gpu-0-mig-0", "GPU-0"), migDev("gpu-0-mig-1", "GPU-0"))}}},
		{name: "whole gpus only", slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, gpuDev("gpu-0", "GPU-0"), spaced)}}},
		{name: "devices without a type attribute", slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, dev("d-0", nil))}}},
		{name: "no slices", slices: map[string][]resourcev1.ResourceSlice{a: nil}},
		{name: "a whole gpu beside another card's mig devices",
			slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, gpuDev("gpu-9", "GPU-9"), migDev("gpu-0-mig-0", "GPU-0"))}}},
		{name: "mig devices and a counter set", slices: map[string][]resourcev1.ResourceSlice{a: {counterSlice("n1", 1, 2), slice("n1", 1, 2, migDev("gpu-0-mig-0", "GPU-0"))}}},
		{name: "a whole gpu beside its own mig devices",
			slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, gpuDev("gpu-0", "GPU-0"), migDev("gpu-0-mig-0", "GPU-0"))}}},
		{name: "the same in another resource pool is not mixed",
			slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, gpuDev("gpu-0", "GPU-0")), slice("n2", 1, 1, migDev("gpu-0-mig-0", "GPU-0"))}}},
		{name: "a resource pool still being published", slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 2, migDev("gpu-0-mig-0", "GPU-0"))}}},
		{name: "a whole gpu elsewhere whose card attribute is a mig card's parent",
			slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, migDev("gpu-0-mig-0", "7")), slice("n2", 1, 1, intCard)}},
			opts:   inventory.Options{CardAttribute: "uuid"}},
		{name: "counters only in an older generation",
			slices: map[string][]resourcev1.ResourceSlice{a: {counterSlice("n1", 1, 1), slice("n1", 2, 1, migDev("gpu-0-mig-0", "GPU-0"))}}},
		{name: "attributes qualified by the driver", slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, qualified)}}},
		{name: "renamed attributes, default options", slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, renamed)}}},
		{name: "renamed attributes, options naming them", slices: map[string][]resourcev1.ResourceSlice{a: {slice("n1", 1, 1, renamed)}},
			opts: inventory.Options{TypeAttribute: "kind", ParentAttribute: "parent"}},
		{name: "two drivers", slices: map[string][]resourcev1.ResourceSlice{
			a: {slice("n1", 1, 1, migDev("gpu-0-mig-0", "GPU-0"))},
			b: {counterSlice("n1", 1, 2), slice("n1", 1, 2, partDev("p-0"))},
		}},
	}
}

// migDump is the dump check 18 reads, written as the script writes it from
// the cluster (the go-template lists attributes by key, sorted).
func (f migFixture) migDump(mode, ack, version, gates string) string {
	var b strings.Builder
	or := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	drivers := slices.Sorted(maps.Keys(f.slices))
	fmt.Fprintf(&b, "@@drivers %s\n@@mig %s %s\n@@attributes %s %s %s\n@@version %s\n@@featuregates %s\n@@slices\n",
		strings.Join(drivers, ","), mode, ack, or(f.opts.TypeAttribute), or(f.opts.ParentAttribute), or(f.opts.CardAttribute), version, gates)
	for _, d := range drivers {
		for _, s := range f.slices[d] {
			fmt.Fprintf(&b, "@@slice %s %s %d %d\n", d, s.Spec.Pool.Name, s.Spec.Pool.Generation, s.Spec.Pool.ResourceSliceCount)
			if len(s.Spec.SharedCounters) > 0 {
				b.WriteString("@@counters\n")
			}
			for _, dv := range s.Spec.Devices {
				b.WriteString("@@dev " + dv.Name + "\n")
				if len(dv.ConsumesCounters) > 0 {
					b.WriteString("@@consumes\n")
				}
				for _, k := range slices.Sorted(maps.Keys(dv.Attributes)) {
					switch a := dv.Attributes[k]; {
					case a.StringValue != nil:
						fmt.Fprintf(&b, "@@attr s %s %s\n", k, *a.StringValue)
					case a.IntValue != nil:
						fmt.Fprintf(&b, "@@attr i %s %d\n", k, *a.IntValue)
					}
				}
			}
		}
	}
	return b.String()
}

// wantModes is what check 18 must print: Detect's answer per driver.
func (f migFixture) wantModes(t *testing.T) []string {
	t.Helper()
	var all []resourcev1.ResourceSlice
	for dr, sl := range f.slices {
		for j, s := range sl {
			s = *s.DeepCopy()
			s.Name, s.Spec.Driver = dr+"-"+strconv.Itoa(j), dr
			all = append(all, s)
		}
	}
	var out []string
	for _, d := range slices.Sorted(maps.Keys(f.slices)) {
		m, err := inventory.Detect(all, d, f.opts)
		name := string(m)
		if err != nil || m == inventory.ModeUnknown {
			name = "Unknown"
		}
		out = append(out, "@@mode "+d+" "+name)
	}
	return out
}

// goTemplate returns check 18's go-template (mm_tpl) from scripts/preflight.sh.
func goTemplate(t *testing.T) *template.Template {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(strings.ReplaceAll(string(script), "\r\n", "\n"), "    mm_tpl='")
	if !ok {
		t.Fatal("scripts/preflight.sh has no mm_tpl='")
	}
	text, _, ok := strings.Cut(rest, "'\n")
	if !ok {
		t.Fatal("mm_tpl does not end with a quote")
	}
	return template.Must(template.New("mm_tpl").Parse(text))
}

// templateDump is the dump as the script writes it from a cluster: the
// header, then the slices rendered by the script's go-template over their
// JSON decoded as oc decodes it (numbers as float64).
func (f migFixture) templateDump(t *testing.T, tpl *template.Template) string {
	t.Helper()
	var list resourcev1.ResourceSliceList
	for _, d := range slices.Sorted(maps.Keys(f.slices)) {
		for j, s := range f.slices[d] {
			s = *s.DeepCopy()
			s.Name, s.Spec.Driver = d+"-"+strconv.Itoa(j), d
			list.Items = append(list.Items, s)
		}
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	var obj any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := tpl.Execute(&b, obj); err != nil {
		t.Fatalf("render the go-template: %v", err)
	}
	header, _, _ := strings.Cut(f.migDump("Static", "false", "- -", "-"), "@@slices\n")
	return header + "@@slices\n" + b.String()
}

// TestPreflightMIGModeParity runs the awk program of check 18 of
// scripts/preflight.sh on Detect's fixtures and requires Detect's answer,
// the rule the controller places by: on the dump written directly, and on
// the dump the script's go-template renders (zeros and empty strings kept).
func TestPreflightMIGModeParity(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' mm_awk <<'AWK' || true")
	tpl := goTemplate(t)
	for _, f := range migFixtures() {
		t.Run(f.name, func(t *testing.T) {
			want := f.wantModes(t)
			for _, d := range []struct{ name, dump string }{
				{"direct dump", f.migDump("Static", "false", "- -", "-")},
				{"go-template dump", f.templateDump(t, tpl)},
			} {
				out := strings.Split(strings.TrimSpace(runAwk(t, program, d.dump)), "\n")
				if !slices.Equal(out, want) {
					t.Errorf("%s: awk printed\n%q\nwant (Detect)\n%q\ndump:\n%s", d.name, out, want, d.dump)
				}
			}
		})
	}
}

// TestPreflightMIGModeFixtures runs check 18 alone (--check mig-mode --dump)
// on dumps: the setting against the drivers, the acknowledgment, and the
// versions Dynamic needs (OpenShift 4.22 with Dynamic fails).
func TestPreflightMIGModeFixtures(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	static := migFixture{slices: map[string][]resourcev1.ResourceSlice{
		"gpu-a.example.com": {slice("n1", 1, 1, migDev("gpu-0-mig-0", "GPU-0"))},
		"gpu-c.example.com": {slice("n1", 1, 1, gpuDev("gpu-0", "GPU-C-0"))},
	}}
	dynamic := migFixture{slices: map[string][]resourcev1.ResourceSlice{
		"gpu-a.example.com": {counterSlice("n1", 1, 2), slice("n1", 1, 2, partDev("p-0"))},
	}}
	settling := migFixture{slices: map[string][]resourcev1.ResourceSlice{
		"gpu-a.example.com": {slice("n1", 2, 2, migDev("gpu-0-mig-0", "GPU-0"))},
	}}
	mixed := migFixture{slices: map[string][]resourcev1.ResourceSlice{
		"gpu-a.example.com": {slice("n1", 1, 1, gpuDev("gpu-0", "GPU-0"), migDev("gpu-0-mig-0", "GPU-0"))},
	}}
	for _, c := range []struct {
		name   string
		dump   string
		failed bool
		want   []string
	}{
		{"static on static drivers", static.migDump("Static", "false", "4.22.1 1.35.2", "-"), false,
			[]string{"PASS  MIG mode: Static, and the pool drivers agree (gpu-a.example.com Static, gpu-c.example.com None)"}},
		{"no setting is static", static.migDump("-", "-", "- -", "-"), false, []string{"PASS  MIG mode: Static"}},
		{"static on a dynamic driver", dynamic.migDump("Static", "false", "4.22.1 1.35.2", "-"), true,
			[]string{"FAIL  MIG mode: the overlay sets migMode Static but the pool drivers gpu-a.example.com publish dynamic MIG devices"}},
		{"dynamic on a static driver", static.migDump("Dynamic", "true", "5.0.0 1.36.1", "DRAPartitionableDevices"), true,
			[]string{"FAIL  MIG mode: the overlay sets migMode Dynamic but the pool drivers gpu-a.example.com publish static MIG devices"}},
		{"a mixed driver", mixed.migDump("Static", "false", "4.22.1 1.35.2", "-"), true,
			[]string{"FAIL  MIG mode: the pool drivers gpu-a.example.com publish static and dynamic MIG devices at once (Mixed)"}},
		{"dynamic without the acknowledgment", dynamic.migDump("Dynamic", "false", "5.0.0 1.36.1", "-"), true,
			[]string{"FAIL  MIG mode: migMode Dynamic without migTechnologyPreviewAcknowledged \"true\""}},
		{"dynamic on OpenShift 4.22", dynamic.migDump("Dynamic", "true", "4.22.1 1.35.2", "-"), true,
			[]string{"FAIL  MIG mode: Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 or later; this cluster runs OpenShift 4.22.1, Kubernetes 1.35.2"}},
		{"dynamic with no readable version", dynamic.migDump("Dynamic", "true", "- -", "-"), true,
			[]string{"FAIL  MIG mode: Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 or later, and neither version can be read here"}},
		{"dynamic on Kubernetes 1.35", dynamic.migDump("Dynamic", "true", "- 1.35.4", "-"), true,
			[]string{"FAIL  MIG mode: Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 or later"}},
		{"dynamic on OpenShift 5.0, the needs listed", dynamic.migDump("Dynamic", "true", "5.0.1 1.36.2", "Foo,DRAPartitionableDevices"), false,
			[]string{"WARN  MIG mode: Dynamic MIG is a Technology Preview, not for production. It needs OpenShift 5.0 or Kubernetes 1.36 or later (OpenShift 5.0.1, Kubernetes 1.36.2: ok), the DRAPartitionableDevices feature (on), and the driver's alpha DynamicMIG gate",
				"PASS  MIG mode: Dynamic, and the pool drivers agree (gpu-a.example.com Dynamic)"}},
		{"an unknown mode", static.migDump("dynamic", "true", "- -", "-"), true, []string{`FAIL  MIG mode: migMode is "dynamic", want Static or Dynamic`}},
		// One slice of two of the newest generation: still being published,
		// as for a minute after the driver's kubelet plugin restarts. A dump
		// is read once (no wait), and the warning says how long to wait.
		{"a pool still being published", settling.migDump("Static", "false", "4.22.1 1.35.2", "-"), false,
			[]string{"WARN  MIG mode: the resource pools of the drivers gpu-a.example.com are still being published, so their mode is not known. " +
				"This happens for up to a minute after a driver's kubelet plugin restarts (a new MIG layout): wait a minute, then run the preflight again"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "dump.txt")
			if err := os.WriteFile(file, []byte(c.dump), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), bash, filepath.Join("..", "..", "scripts", "preflight.sh"), "--check", "mig-mode", "--dump", filepath.ToSlash(file))
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			b, err := cmd.CombinedOutput()
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			if failed := err != nil; failed != c.failed {
				t.Errorf("failed %v (%v), want %v:\n%s", failed, err, c.failed, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
		})
	}
}

// fullRunStub is a stub oc for a whole preflight run on the example overlay:
// the overlay renders with the real kustomize (STUB_KUSTOMIZE), the pools are
// pinned to gpu.example.com, the namespace exists, the ResourceSlices show a
// pool still being published for the first STUB_UNKNOWN reads of check 18
// (its go-template; counted in STUB_DIR/slices), one user may mint ServiceAccount tokens in the namespace,
// the controller's and OpenShift's deployer ServiceAccounts may create pods
// there (expected, decision 52) and exec into them (not expected), so may a
// deployer ServiceAccount of another namespace, three users may change its
// pods (also by patching their ephemeral containers) or watch its Secrets, and the controller has a
// long-lived token Secret. Other who-can questions and ResourceAccessReviews
// name nobody; anything else fails.
const fullRunStub = `args="$*"
case "$args" in
whoami*) echo admin ;;
"kustomize "*) exec "$STUB_KUSTOMIZE" kustomize "$2" ;;
api-resources*) printf 'resourceslices.resource.k8s.io\ndeviceclasses.resource.k8s.io\n' ;;
"get deviceclasses.resource.k8s.io "*)
  for p in gpu-a.example.com gpu-b.example.com gpu-c.example.com; do printf '@@class %s\n@@sel\ndevice.driver == "gpu.example.com"\n' "$p"; done ;;
"get resourceslices.resource.k8s.io -o go-template="*)
  n=$(( $(cat "$STUB_DIR/slices" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$STUB_DIR/slices"
  count=1; [ "$n" -le "$STUB_UNKNOWN" ] && count=2
  printf '@@slice gpu.example.com n1 1 %s\n@@dev gpu-0-mig-0\n@@attr s type mig\n@@attr s parentUUID GPU-0\n' "$count" ;;
"get namespace opengpuaas --ignore-not-found -o name") echo namespace/opengpuaas ;;
"get namespaces "*) echo team-a ;;
"adm policy who-can create serviceaccounts --subresource=token -n opengpuaas -o json") echo '{"users": ["alice"], "groups": []}' ;;
"adm policy who-can create pods -n opengpuaas -o json")
  echo '{"users": ["system:serviceaccount:opengpuaas:opengpuaas-controller", "system:serviceaccount:opengpuaas:deployer", "system:serviceaccount:team-a:deployer"], "groups": []}' ;;
"adm policy who-can patch pods -n opengpuaas -o json") echo '{"users": ["carol"], "groups": []}' ;;
"adm policy who-can update pods -n opengpuaas -o json") echo '{"users": ["erin"], "groups": []}' ;;
"adm policy who-can watch secrets -n opengpuaas -o json") echo '{"users": ["dave"], "groups": []}' ;;
"adm policy who-can patch pods --subresource=ephemeralcontainers -n opengpuaas -o json") echo '{"users": ["frank"], "groups": []}' ;;
"adm policy who-can create pods --subresource=exec -n opengpuaas -o json")
  echo '{"users": ["system:serviceaccount:opengpuaas:opengpuaas-controller", "system:serviceaccount:opengpuaas:deployer"], "groups": []}' ;;
"adm policy who-can escalate "*) echo '{"users": [], "groups": ["system:masters"]}' ;;
"adm policy who-can "*) echo '{"users": [], "groups": []}' ;;
"create -f - -o json") cat >/dev/null; echo '{"users": [], "groups": []}' ;;
"-n opengpuaas get secrets "*) echo "opengpuaas-controller opengpuaas-controller-token-abc" ;;
*) exit 1 ;;
esac
`

// TestPreflightLiveRun runs the whole preflight against fullRunStub: check
// 18's settle loop reads the slices again every 10 seconds (sleep is
// stubbed) up to PREFLIGHT_MIG_SETTLE_SECONDS, stops once the pool is
// published, reads once with 0, and refuses a value that is not a number;
// check 12b reports the token right by name and the long-lived Secret.
func TestPreflightLiveRun(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to test scripts/preflight.sh: %v", err)
	}
	var kustomize string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			kustomize = p
			break
		}
	}
	if kustomize == "" {
		t.Fatal("neither kubectl nor oc on PATH: the overlay cannot be rendered")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "preflight.sh"))
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := filepath.Abs(filepath.Join("..", "..", "deploy", "overlays", "example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, settle string
		unknown      int
		wantReads    int
		want         []string
		notWant      string
	}{
		{"published while waiting", "20", 2, 3, []string{"PASS  MIG mode: Static, and the pool drivers agree (gpu.example.com Static)"}, "still being published"},
		{"still publishing at the bound", "20", 9, 3, []string{"WARN  MIG mode: the resource pools of the drivers gpu.example.com are still being published after 20 seconds, so their mode is not known"}, ""},
		{"no wait", "0", 9, 1, []string{"WARN  MIG mode: the resource pools of the drivers gpu.example.com are still being published, so their mode is not known"}, "after 0 seconds"},
		{"not a number", "1m", 0, 0, []string{"FAIL  PREFLIGHT_MIG_SETTLE_SECONDS (1m) is not a number of seconds"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{"oc": fullRunStub, "sleep": "exit 0\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body), 0o700); err != nil { //nolint:gosec // an executable stub of the test
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), bash, filepath.ToSlash(script), "--skip-pull-check", filepath.ToSlash(overlay))
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"STUB_DIR="+filepath.ToSlash(dir), "STUB_KUSTOMIZE="+filepath.ToSlash(kustomize),
				"STUB_UNKNOWN="+strconv.Itoa(c.unknown), "PREFLIGHT_MIG_SETTLE_SECONDS="+c.settle)
			b, _ := cmd.CombinedOutput() // other checks fail against the stub by design
			out := strings.ReplaceAll(string(b), "\r\n", "\n")
			reads := 0
			if s, err := os.ReadFile(filepath.Join(dir, "slices")); err == nil {
				reads, _ = strconv.Atoi(strings.TrimSpace(string(s)))
			}
			if reads != c.wantReads {
				t.Errorf("%d reads of the ResourceSlices, want %d:\n%s", reads, c.wantReads, out)
			}
			want := append(c.want,
				"WARN  controller token: subjects other than cluster administrators hold rights that give the controller's token in namespace opengpuaas",
				"user alice (create:serviceaccounts/token, namespace opengpuaas)",
				"serviceaccount opengpuaas/opengpuaas-controller (create:pods/exec, namespace opengpuaas)",
				"serviceaccount opengpuaas/deployer (create:pods/exec, namespace opengpuaas)",
				"serviceaccount team-a/deployer (create:pods, namespace opengpuaas)",
				"user carol (patch:pods, namespace opengpuaas)",
				"user erin (update:pods, namespace opengpuaas)",
				"user dave (watch:secrets, namespace opengpuaas)",
				"user frank (patch:pods/ephemeralcontainers, namespace opengpuaas)",
				"WARN  controller token: long-lived token Secrets exist for the product's ServiceAccounts in namespace opengpuaas: opengpuaas-controller-token-abc (opengpuaas-controller)")
			for _, w := range want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
			if c.notWant != "" && strings.Contains(out, c.notWant) {
				t.Errorf("%q in:\n%s", c.notWant, out)
			}
			// The expected rights of decision 52 are not reported.
			for _, nw := range []string{"opengpuaas/opengpuaas-controller (create:pods,", "opengpuaas/deployer (create:pods,"} {
				if strings.Contains(out, nw) {
					t.Errorf("%q in:\n%s", nw, out)
				}
			}
		})
	}
}
