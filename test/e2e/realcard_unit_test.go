//go:build !e2e

package e2e

// Without the e2e tag only, as carderrors_unit_test.go: make test-unit checks
// the settings of the card (realcard_test.go) without a cluster.

import (
	"cmp"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

const (
	thisCluster = "6a1f0c52-8a3e-4c1b-9d27-0b5e3f4a7c11"
	readerUID   = "0c2b7a5e-1d34-4f6a-8b90-3e5d7c9a1b22"
)

// realEnv is the environment of a run on one real A100 cut in seven slices.
func realEnv(change map[string]string) func(string) string {
	env := map[string]string{
		realCardEnv: "1", sliceSizeEnv: "9728Mi", cardLayoutEnv: strings.TrimSuffix(strings.Repeat("9728Mi,", 7), ","),
		gpuPoolEnv: "nvidia-a100-sxm4-80gb.gpu.nvidia.com", gpuDriverEnv: "gpu.nvidia.com", gpuModelEnv: "NVIDIA A100-SXM4-80GB",
		driverVersionEnv: "595.91.7", cudaVersionEnv: "13.2.0", clusterUIDEnv: thisCluster,
		exporterReaderEnv: "session/reader", exporterReaderUIDEnv: readerUID,
	}
	maps.Copy(env, change)
	return func(name string) string { return env[name] }
}

// TestCardSettingsDefaults pins today's values: with nothing set, the suite
// asks the simulated driver for what it always asked.
func TestCardSettingsDefaults(t *testing.T) {
	got, err := readCardSettings(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	want := cardSettings{
		first: testPool{
			name: "gpu-a.example.com", driver: "gpu-a.example.com", model: "SIM-A-80GB", driverVersion: "580.65.6", cudaVersion: "13.0.0",
			cards: 2, slice: "20Gi", slices: 8, sizes: "20Gi", layout: "20Gi,20Gi,20Gi,20Gi", cardMemory: "80Gi",
		},
		second: testPool{
			name: "gpu-b.example.com", driver: "gpu-b.example.com", model: "SIM-B-80GB", driverVersion: "580.65.6", cudaVersion: "13.0.0",
			cards: 2, slice: "40Gi", slices: 2, sizes: "40Gi,80Gi", cardMemory: "80Gi",
		},
		third: testPool{
			name: "gpu-c.example.com", driver: "gpu-c.example.com", model: "SIM-C-80GB", driverVersion: "570.172.8", cudaVersion: "12.8.0",
			cards: 2, slice: "80Gi", slices: 2, sizes: "80Gi", cardMemory: "80Gi",
		},
		productAttribute: "model", cardAttribute: "uuid",
	}
	if got != want {
		t.Errorf("defaults:\n got %+v\nwant %+v", got, want)
	}
	if n := got.parallel(); n != 4 {
		t.Errorf("parallel() = %d, want 4", n)
	}
	if names := poolNames(got.pools()); names != "gpu-a.example.com gpu-b.example.com gpu-c.example.com" {
		t.Errorf("pools() = %s, want the three simulated pools", names)
	}
}

func poolNames(pools []testPool) string {
	var names []string
	for _, p := range pools {
		names = append(names, p.name)
	}
	return strings.Join(names, " ")
}

// TestCardSettingsRealCard: one real card is one pool, which plays all three.
func TestCardSettingsRealCard(t *testing.T) {
	tests := []struct {
		name            string
		slice, layout   string
		slices, atOnce  int
		sizes, cardSize string
		sorted          string
	}{
		{name: "seven small slices", slice: "9728Mi", layout: "9728Mi,9728Mi,9728Mi,9728Mi,9728Mi,9728Mi,9728Mi", slices: 7, atOnce: 3, sizes: "9728Mi", cardSize: "66.5Gi", sorted: "9728Mi,9728Mi,9728Mi,9728Mi,9728Mi,9728Mi,9728Mi"},
		{name: "mixed cut in any order", slice: "9728Mi", layout: "40192Mi,9728Mi,19968Mi,9728Mi", slices: 2, atOnce: 1, sizes: "9728Mi,19968Mi,40192Mi", cardSize: "77.75Gi", sorted: "9728Mi,9728Mi,19968Mi,40192Mi"},
		{name: "one whole card", slice: "80Gi", layout: "80Gi", slices: 1, atOnce: 1, sizes: "80Gi", cardSize: "80Gi", sorted: "80Gi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readCardSettings(realEnv(map[string]string{sliceSizeEnv: tt.slice, cardLayoutEnv: tt.layout}))
			if err != nil {
				t.Fatal(err)
			}
			pool := testPool{
				name: "nvidia-a100-sxm4-80gb.gpu.nvidia.com", driver: "gpu.nvidia.com", model: "NVIDIA A100-SXM4-80GB",
				driverVersion: "595.91.7", cudaVersion: "13.2.0",
				cards: 1, slice: tt.slice, slices: tt.slices, sizes: tt.sizes, layout: tt.sorted, cardMemory: quantityText(tt.cardSize),
			}
			want := cardSettings{real: true, first: pool, second: pool, third: pool, productAttribute: "productName", cardAttribute: "parentUUID", cluster: thisCluster, idle: ownIdle(),
				reader: "session/reader", readerUID: readerUID}
			if got != want {
				t.Errorf("settings:\n got %+v\nwant %+v", got, want)
			}
			if n := got.parallel(); n != tt.atOnce {
				t.Errorf("parallel() = %d, want %d", n, tt.atOnce)
			}
			if names := poolNames(got.pools()); names != pool.name {
				t.Errorf("pools() = %s, want the one pool %s", names, pool.name)
			}
		})
	}
}

// TestCardSettingsRefused: a setting that is wrong, or that another one
// contradicts, is an error that names it, never a default.
func TestCardSettingsRefused(t *testing.T) {
	fake := func(change map[string]string) func(string) string {
		return func(name string) string { return change[name] }
	}
	tests := []struct {
		name string
		env  func(string) string
		want []string
	}{
		{name: "switch neither 0 nor 1", env: realEnv(map[string]string{realCardEnv: "yes"}), want: []string{realCardEnv, `"yes"`}},
		{name: "size not a quantity", env: realEnv(map[string]string{sliceSizeEnv: "20 GB"}), want: []string{sliceSizeEnv, `"20 GB"`}},
		{name: "size zero", env: realEnv(map[string]string{sliceSizeEnv: "0"}), want: []string{sliceSizeEnv}},
		{name: "layout with an empty slice", env: realEnv(map[string]string{cardLayoutEnv: "9728Mi,"}), want: []string{cardLayoutEnv}},
		{name: "layout with a negative slice", env: realEnv(map[string]string{cardLayoutEnv: "9728Mi,-1Gi"}), want: []string{cardLayoutEnv, "-1Gi"}},
		{name: "no slice of the size", env: realEnv(map[string]string{sliceSizeEnv: "20Gi"}), want: []string{sliceSizeEnv, "20Gi", cardLayoutEnv}},
		{name: "real card on the defaults of the simulated one", env: fake(map[string]string{realCardEnv: "1"}), want: []string{sliceSizeEnv, cardLayoutEnv, gpuPoolEnv, gpuDriverEnv, gpuModelEnv, driverVersionEnv, cudaVersionEnv, clusterUIDEnv, exporterReaderEnv}},
		{name: "real card, one setting missing", env: realEnv(map[string]string{cudaVersionEnv: ""}), want: []string{cudaVersionEnv}},
		{name: "real card on a cluster that is not named", env: realEnv(map[string]string{clusterUIDEnv: ""}), want: []string{clusterUIDEnv}},
		{name: "real card on a cluster named in another way", env: realEnv(map[string]string{clusterUIDEnv: "lab"}), want: []string{clusterUIDEnv, "lab"}},
		{name: "no reader, in any group", env: realEnv(map[string]string{exporterReaderEnv: "", exporterReaderUIDEnv: ""}), want: []string{exporterReaderEnv, exporterReaderUIDEnv}},
		{name: "a reader without its uid", env: realEnv(map[string]string{exporterReaderUIDEnv: ""}), want: []string{exporterReaderUIDEnv}},
		{name: "one idle time alone", env: realEnv(map[string]string{idleThresholdEnv: "2m"}), want: []string{idleReleaseDelayEnv}},
		{name: "a reader that is no account", env: realEnv(map[string]string{idleThresholdEnv: "2m", idleReleaseDelayEnv: "5m", exporterReaderEnv: "reader", exporterReaderUIDEnv: readerUID}), want: []string{exporterReaderEnv, `"reader"`}},
		{name: "an idle time that is none", env: realEnv(map[string]string{idleThresholdEnv: "two", idleReleaseDelayEnv: "5m", exporterReaderEnv: "a/b", exporterReaderUIDEnv: readerUID}), want: []string{idleThresholdEnv}},
		{name: "a right to change settings that is none", env: realEnv(map[string]string{changeSettingsEnv: "1"}), want: []string{changeSettingsEnv, `"1"`}},
		{name: "a right to change settings, switch off", env: fake(map[string]string{changeSettingsEnv: settingsGroup}), want: []string{changeSettingsEnv, realCardEnv}},
		{name: "changed idle settings without times", env: realEnv(map[string]string{changeSettingsEnv: idleGroup}), want: []string{idleThresholdEnv, idleReleaseDelayEnv}},
		{name: "real card with a simulated pool", env: realEnv(map[string]string{gpuPoolEnv: "gpu-a.example.com"}), want: []string{gpuPoolEnv, "simulated"}},
		{name: "real card with the simulated driver", env: realEnv(map[string]string{gpuDriverEnv: "gpu-a.example.com"}), want: []string{gpuDriverEnv, "simulated"}},
		{name: "real card with a simulated model", env: realEnv(map[string]string{gpuModelEnv: "SIM-A-80GB"}), want: []string{gpuModelEnv, "simulated"}},
		{name: "name of a real card, switch off", env: fake(map[string]string{gpuModelEnv: "NVIDIA A100-SXM4-80GB"}), want: []string{gpuModelEnv, realCardEnv}},
		{name: "name of a real card, switch 0", env: realEnv(map[string]string{realCardEnv: "0"}), want: []string{gpuPoolEnv, realCardEnv}},
		{name: "a re-cut of the simulated card", env: fake(map[string]string{recutCommandEnv: "recut.sh", recutLayoutEnv: "40192Mi"}), want: []string{recutCommandEnv, realCardEnv}},
		{name: "a re-cut with no layout", env: realEnv(map[string]string{recutCommandEnv: "recut.sh"}), want: []string{recutLayoutEnv}},
		{name: "a re-cut with no command", env: realEnv(map[string]string{recutLayoutEnv: "40192Mi"}), want: []string{recutCommandEnv}},
		{name: "a re-cut layout that is no layout", env: realEnv(map[string]string{recutCommandEnv: "recut.sh", recutLayoutEnv: "half"}), want: []string{recutLayoutEnv, "half"}},
		{name: "a re-cut that keeps the asked size", env: realEnv(map[string]string{recutCommandEnv: "recut.sh", recutLayoutEnv: "40192Mi,9728Mi"}), want: []string{recutLayoutEnv, "9728Mi"}},
		{name: "another size on the simulated cut", env: fake(map[string]string{sliceSizeEnv: "9728Mi"}), want: []string{sliceSizeEnv, cardLayoutEnv}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readCardSettings(tt.env)
			if err == nil {
				t.Fatalf("accepted as %+v, want an error", got)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not name %s", err, w)
				}
			}
		})
	}
}

// TestCardSettingsSimulatedCut: the simulated first pool can be cut another
// way without the switch, for a rehearsal; its names and the two other pools
// stay.
func TestCardSettingsSimulatedCut(t *testing.T) {
	got, err := readCardSettings(func(name string) string {
		return map[string]string{sliceSizeEnv: "9728Mi", cardLayoutEnv: "9728Mi,9728Mi,9728Mi"}[name]
	})
	if err != nil {
		t.Fatal(err)
	}
	if f := got.first; got.real || f.name != "gpu-a.example.com" || f.slice != "9728Mi" || f.slices != 6 || f.cardMemory != "29184Mi" {
		t.Errorf("first pool %+v (real %v), want gpu-a with six slices of 9728Mi", f, got.real)
	}
	if got.second.slice != "40Gi" || got.third.slice != "80Gi" {
		t.Errorf("the other pools changed: %+v, %+v", got.second, got.third)
	}
}

func TestCardSettingsRecut(t *testing.T) {
	got, err := readCardSettings(realEnv(map[string]string{recutCommandEnv: "recut.sh", recutLayoutEnv: "40192Mi,19968Mi,19968Mi"}))
	if err != nil {
		t.Fatal(err)
	}
	if got.recutCommand != "recut.sh" || got.recutSizes != "19968Mi,40192Mi" {
		t.Errorf("re-cut by %q to sizes %q, want recut.sh and 19968Mi,40192Mi", got.recutCommand, got.recutSizes)
	}
}

// TestMayChange: on a real card a policy parameter is changed only in the group
// for it: in idle the release alone, which starts there Off.
func TestMayChange(t *testing.T) {
	session := map[string]string{idleThresholdEnv: "2m", idleReleaseDelayEnv: "5m", exporterReaderEnv: "a/b", exporterReaderUIDEnv: readerUID}
	idle, outage := maps.Clone(session), maps.Clone(session)
	idle[changeSettingsEnv], outage[changeSettingsEnv] = idleGroup, outageGroup
	for _, tt := range []struct {
		name             string
		env              func(string) string
		migMode, release bool
		start            idleParams
	}{
		{"the simulated driver", func(string) string { return "" }, true, true, idleParams{}},
		{"small, use, history, whole", realEnv(session), false, false, idleParams{2 * time.Minute, 5 * time.Minute, true}},
		{"journeys, mixed, recut", realEnv(nil), false, false, ownIdle()},
		{settingsGroup, realEnv(map[string]string{changeSettingsEnv: settingsGroup}), true, false, ownIdle()},
		{idleGroup, realEnv(idle), false, true, idleParams{2 * time.Minute, 5 * time.Minute, false}},
		{outageGroup, realEnv(outage), false, false, idleParams{2 * time.Minute, 5 * time.Minute, true}},
	} {
		c, err := readCardSettings(tt.env)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if c.mayChange("migMode") != tt.migMode || c.mayChange(usage.ParamIdleRelease) != tt.release || c.mayChange(usage.ParamIdleThreshold) == c.real || c.mayChange("minimumDuration") == c.real {
			t.Errorf("%s: may change migMode %v, the idle release %v, the idle threshold %v, the minimum duration %v", tt.name,
				c.mayChange("migMode"), c.mayChange(usage.ParamIdleRelease), c.mayChange(usage.ParamIdleThreshold), c.mayChange("minimumDuration"))
		}
		if c.idle != tt.start {
			t.Errorf("%s: starts with the idle settings %+v, want %+v", tt.name, c.idle, tt.start)
		}
	}
}

// cardDevice is a slice of a card as the real driver publishes it; without a
// profile it is a whole card.
func cardDevice(model, card, profile, memory string) resourcev1.Device {
	attrs := map[string]string{"productName": model, "uuid": card}
	if profile != "" {
		attrs = map[string]string{"productName": model, "uuid": "MIG-" + profile, "parentUUID": card, "profile": profile}
	}
	d := textDevice(attrs)
	d.Name = "gpu-0-" + strings.ToLower(memory)
	if memory != "" {
		d.Capacity = map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse(memory)}}
	}
	return d
}

// publishedBy is a pool of one slice on the node, in its second generation.
func publishedBy(driver string, devices ...resourcev1.Device) resourcev1.ResourceSlice {
	return resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{Driver: driver, Devices: devices, NodeName: ptr.To("node"),
		Pool: resourcev1.ResourcePool{Name: "node", Generation: 2, ResourceSliceCount: 1}}}
}

// inTwo makes one pool of the slices.
func inTwo(slices ...resourcev1.ResourceSlice) []resourcev1.ResourceSlice {
	for i := range slices {
		slices[i].Spec.Pool.ResourceSliceCount = int64(len(slices))
	}
	return slices
}

// TestCheckPublished: the run starts only on the card that the settings
// describe, as its driver publishes it.
func TestCheckPublished(t *testing.T) {
	const driver, model, card = "gpu.nvidia.com", "NVIDIA A100-SXM4-80GB", "GPU-1"
	small, large := cardDevice(model, card, "1g.10gb", "9728Mi"), cardDevice(model, card, "3g.40gb", "40192Mi")
	other := publishedBy("gpu-a.example.com", cardDevice("SIM-A-80GB", "GPU-9", "", "20Gi"))
	settings := realCard(t, "9728Mi", "40192Mi,9728Mi")
	whole := realCard(t, "81920Mi", "81920Mi")
	nameless := cardDevice(model, "", "1g.10gb", "9728Mi")
	renamed := cardDevice(model, card, "1g.10gb", "9728Mi")
	renamed.Name = "another"
	older := publishedBy(driver, small)
	older.Spec.Pool.Generation = 1
	for _, tt := range []struct {
		name   string
		c      cardSettings
		pools  string
		slices []resourcev1.ResourceSlice
		want   string // in the error; "" for none
	}{
		{"as set, in two slices beside another driver", settings, "", append(inTwo(publishedBy(driver, large), publishedBy(driver, small)), other), ""},
		{"a card that is not cut", whole, "", []resourcev1.ResourceSlice{publishedBy(driver, cardDevice(model, card, "", "81920Mi"))}, ""},
		{"another cut", settings, "", []resourcev1.ResourceSlice{publishedBy(driver, small)}, cardLayoutEnv},
		{"parts of two cards that add up to it", settings, "", inTwo(publishedBy(driver, large), publishedBy(driver, cardDevice(model, "GPU-2", "1g.10gb", "9728Mi"))), "the cards GPU-1 and GPU-2"},
		{"a device twice", settings, "", []resourcev1.ResourceSlice{publishedBy(driver, large, small, small)}, "twice"},
		{"a device under two names", settings, "", []resourcev1.ResourceSlice{publishedBy(driver, large, small, renamed)}, "twice"},
		{"one slice of two", settings, "", inTwo(publishedBy(driver, large, small), publishedBy(driver))[:1], "1 of its 2"},
		{"parts of two generations that add up to it", settings, "", inTwo(publishedBy(driver, large), older), "generations"},
		{"a slice that names no card", settings, "", []resourcev1.ResourceSlice{publishedBy(driver, large, nameless)}, "which card"},
		{"another model", settings, "", []resourcev1.ResourceSlice{publishedBy(driver, cardDevice("NVIDIA H100", card, "1g.10gb", "9728Mi"), large)}, "NVIDIA H100"},
		{"a device without memory", settings, "", []resourcev1.ResourceSlice{publishedBy(driver, cardDevice(model, card, "1g.10gb", ""))}, "memory"},
		{"nothing of the driver", settings, "", []resourcev1.ResourceSlice{other}, "publishes no device"},
		{"another pool", settings, "gpu-a.example.com", []resourcev1.ResourceSlice{publishedBy(driver, large, small)}, "gpu-a.example.com"},
		{"a second pool", settings, settings.first.name + ",gpu-a.example.com", []resourcev1.ResourceSlice{publishedBy(driver, large, small)}, "gpu-a.example.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := tt.c.checkPublished(cmp.Or(tt.pools, tt.c.first.name), tt.slices)
			if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("checkPublished = %v, want an error with %q", err, tt.want)
			}
		})
	}
}

// TestReady: a run on a real card starts only on the cluster it is for, with the
// card free and the settings of the run in force; it refuses anything else, and
// what it refuses it says.
func TestReady(t *testing.T) {
	c := realCard(t, "9728Mi", "40192Mi,9728Mi")
	short := c
	short.idle = idleParams{threshold: 2 * time.Minute, delay: 5 * time.Minute, release: true}
	const model = "NVIDIA A100-SXM4-80GB"
	claim := func(driver string) resourcev1.ResourceClaim {
		return resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
			Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: driver, Device: "gpu-0"}}}}}}
	}
	param := func(key, value string) func(*cardState) { return func(s *cardState) { s.params[key] = value } }
	set := func(s *cardState) {
		s.params["idleThreshold"], s.params["idleReleaseDelay"], s.params["idleRelease"] = "2m", "5m0s", "On"
	}
	for _, tt := range []struct {
		name   string
		c      cardSettings
		change func(*cardState)
		want   string
	}{
		{"the product's idle settings", c, func(*cardState) {}, ""},
		{"none set, which is the same", c, func(s *cardState) { s.params = map[string]string{"pools": c.first.name, "minimumDuration": "1s"} }, ""},
		{"a claim of another driver", c, func(s *cardState) { s.claims = []resourcev1.ResourceClaim{claim("net.example.com")} }, ""},
		{"the run's idle settings", short, set, ""},

		{"another cluster", c, func(s *cardState) { s.cluster = "6a1f0c52-8a3e-4c1b-9d27-0b5e3f4a7c12" }, clusterUIDEnv},
		{"no cluster", c, func(s *cardState) { s.cluster = "" }, clusterUIDEnv},
		{"a reader that was made again", c, func(s *cardState) { s.reader = thisCluster }, exporterReaderUIDEnv},
		{"a reservation", c, func(s *cardState) { s.reservations = []string{"team/one"} }, "team/one"},
		{"a claim on the card", c, func(s *cardState) { s.claims = []resourcev1.ResourceClaim{claim(c.first.driver)} }, "card free"},
		{"a claim that waits", c, func(s *cardState) { s.claims = []resourcev1.ResourceClaim{{}} }, "waits for a device"},
		{"the stack switch on", c, param("switchGPUStack", "true"), "stack switch"},
		{"what a run left", c, func(s *cardState) { s.leftovers = []string{"the namespace old"} }, "the namespace old"},
		{"short times where the run has none", c, param("idleReleaseDelay", "5m0s"), `"idleReleaseDelay":"48h0m0s"`},
		{"the product's times where the run has short ones", short, func(*cardState) {}, `"idleReleaseDelay":"5m0s"`},
		{"On where the run has it Off", c, param("idleRelease", "On"), `"idleRelease":"Off"`},
		{"a setting that cannot be read", c, param("idleRelease", "maybe"), "maybe"},
		{"the minimum duration of an install", c, param("minimumDuration", "10m"), `"minimumDuration":"1s"`},
		{"another cut", c, func(s *cardState) { s.published[1].Spec.Devices = nil }, cardLayoutEnv},
		{"another pool", c, func(s *cardState) { s.pools["second"] = "uid" }, "want only"},
		{"no pool", c, func(s *cardState) { s.pools = nil }, "want only"},
		{"the card on two nodes", c, func(s *cardState) { s.published[1].Spec.NodeName = ptr.To("other") }, "on one node"},
		{"its node gone or being deleted", c, func(s *cardState) { s.nodes = map[string]types.UID{"other": "other-uid"} }, "the node node has the uid"},
		{"the controller's Deployment being deleted", c, func(s *cardState) { s.controller = "" }, "Deployment"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := cardState{
				cluster: thisCluster,
				reader:  readerUID,
				params:  map[string]string{"pools": c.first.name, "idleThreshold": "4h", "idleRelease": "Off", "idleReleaseDelay": "48h", "minimumDuration": "1s"},
				pools:   map[string]string{c.first.name: "uid"},
				nodes:   map[string]types.UID{"node": "node-uid", "other": "other-uid"}, controller: "controller-uid",
				published: inTwo(publishedBy(c.first.driver, cardDevice(model, "GPU-1", "3g.40gb", "40192Mi")), publishedBy(c.first.driver, cardDevice(model, "GPU-1", "1g.10gb", "9728Mi"))),
			}
			tt.change(&s)
			if err := tt.c.ready(&s); (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("ready = %v, want an error with %q", err, tt.want)
			} else if err == nil && (s.parent != "GPU-1" || s.node != "node") {
				t.Errorf("the card is %q on %q, want GPU-1 on node", s.parent, s.node)
			}
		})
	}
}

// TestTeamLabelLeft: a change of the team label key that stopped halfway is seen in
// whatever place it is, and a key of the cluster's own is not taken for one.
func TestTeamLabelLeft(t *testing.T) {
	const theirs, candidate = "example.com/team", candidateKeyPrefix + "0a1b2c3d"
	names := []string{"claims", "pods", "team"}
	// Bit 0 is the parameter, the others are the policies.
	for changed := range 1 << (len(names) + 1) {
		key := func(bit int) string {
			if changed&(1<<bit) != 0 {
				return candidate
			}
			return theirs
		}
		literals := map[string]string{}
		for i, name := range names {
			literals[name] = `"` + key(i+1) + `"`
		}
		left := strings.Join(teamLabelLeft(key(0), literals), "; ")
		if (left == "") != (changed == 0) {
			t.Errorf("parameter %s, policies %v: left %q", key(0), literals, left)
		}
		if got := strings.Contains(left, "in the policy parameters"); got != (changed&1 != 0) {
			t.Errorf("parameter %s, policies %v: left %q, names the parameter %v", key(0), literals, left, got)
		}
	}
	// A change to another key of the cluster's own, not finished.
	if left := teamLabelLeft(theirs, map[string]string{"pods": `"` + theirs + `"`, "team": `"example.com/squad"`}); len(left) != 1 || !strings.Contains(left[0], "policy team") {
		t.Errorf("one policy with another key: %v", left)
	}
}

func TestPoolLeft(t *testing.T) {
	if left := poolLeft("pool", v1alpha1.GPUPoolSpec{Mode: v1alpha1.PoolModeSliced}); len(left) > 0 {
		t.Errorf("a pool at its defaults: %v", left)
	}
	for want, spec := range map[string]v1alpha1.GPUPoolSpec{
		"maintenance":    {Maintenance: make([]v1alpha1.CardMaintenance, 1)},
		"a price":        {Pricing: make([]v1alpha1.PriceWeight, 1)},
		"a name":         {DisplayName: "Sim A"},
		"strict order":   {StrictOrder: true},
		"whole use":      {WholeCardOnlyCards: []string{"GPU-1"}},
		"OpenShift AI":   {OpenShiftAI: true},
		"mode WholeCard": {Mode: v1alpha1.PoolModeWholeCard},
	} {
		if left := poolLeft("pool", spec); len(left) != 1 || !strings.Contains(left[0], want) {
			t.Errorf("%s: %v", want, left)
		}
	}
}

// TestSuiteNames: what a run that was killed leaves under these names is the
// suite's, and the names of a cluster's own are not.
func TestSuiteNames(t *testing.T) {
	for name, want := range map[string]bool{"alice": true, "gpu-admin": true, "gpu-admin-4": true, "alice-2": true, "malice": false, "gpu-administrator": false} {
		if suiteUser.MatchString(name) != want {
			t.Errorf("user %s: %v", name, !want)
		}
	}
	for name, want := range map[string]bool{"e2e-ptp-0a1b2c3d": true, "e2e-ptp": false, "vision-0a1b2c3d": false} {
		if suiteTeam.MatchString(name) != want {
			t.Errorf("team %s: %v", name, !want)
		}
	}
}

// TestAsBeforeWantsTheSameNodeAndController: a node or a Deployment that took the name of
// the one of the start, and another node of the card, are seen at the end.
func TestAsBeforeWantsTheSameNodeAndController(t *testing.T) {
	state := func(node, uid, controller types.UID) cardState {
		return cardState{node: string(node), nodes: map[string]types.UID{string(node): uid, "beside": controller}, controller: controller}
	}
	before := state("n", "1", "c")
	for _, tt := range []struct {
		name  string
		after cardState
		want  string
	}{
		{"the same", state("n", "1", "c"), ""},
		{"another node", state("m", "1", "c"), "the node of the card"},
		{"the node made again", state("n", "2", "c"), "the node of the card"},
		{"the controller made again", state("n", "1", "d"), "the controller's Deployment"},
	} {
		if err := tt.after.asBefore(before); (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want an error with %q", tt.name, err, tt.want)
		}
	}
}

// TestIdentify: what the suite changes and did not make is the object of the start of the
// run, by kind and name; one that was not there then, or was being deleted, is refused.
func TestIdentify(t *testing.T) {
	node := func(name, uid string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}}
	}
	going := node("going", "3")
	going.DeletionTimestamp = ptr.To(metav1.Now())
	start := &cardState{}
	start.keep(node("one", "1"))
	start.keep(going)
	for _, tt := range []struct {
		name  string
		start *cardState
		obj   client.Object
		want  types.UID
		err   error
	}{
		{"the one of the start", start, node("one", ""), "1", nil},
		{"read since, another one", start, node("one", "2"), "1", nil},
		{"not there at the start", start, node("two", ""), "", errNotOurs},
		{"being deleted at the start", start, node("going", ""), "", errNotOurs},
		{"another kind of that name", start, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "one"}}, "", errNotOurs},
		{"the simulated driver", nil, node("one", ""), "", nil},
	} {
		if err := tt.start.identify(tt.obj); !errors.Is(err, tt.err) || tt.obj.GetUID() != tt.want {
			t.Errorf("%s: %v, uid %q, want %v, %q", tt.name, err, tt.obj.GetUID(), tt.err, tt.want)
		}
	}
	// What may be made when there was none, as the administrators' binding, is not when
	// there was one that was being deleted.
	if !start.had(node("one", "")) || !start.had(node("going", "")) || start.had(node("two", "")) {
		t.Errorf("there at the start: %v, want one and going", start.uids)
	}
}

// TestAsBefore: a pool that was made again, or is gone, and another card of the
// same model and cut, are seen at the end.
func TestAsBefore(t *testing.T) {
	before := cardState{parent: "GPU-1", pools: map[string]string{"pool": "1"}, params: map[string]string{"a": "1"}}
	for _, tt := range []struct {
		name  string
		after cardState
		want  string
	}{
		{"the same", cardState{parent: "GPU-1", pools: map[string]string{"pool": "1"}, params: map[string]string{"a": "1"}}, ""},
		{"another card", cardState{parent: "GPU-2", pools: before.pools, params: before.params}, "GPU-2"},
		{"a pool made again", cardState{parent: "GPU-1", pools: map[string]string{"pool": "2"}, params: before.params}, "GPUPools"},
		{"no pool", cardState{parent: "GPU-1", params: before.params}, "GPUPools"},
		{"a pool more", cardState{parent: "GPU-1", pools: map[string]string{"pool": "1", "more": "2"}, params: before.params}, "GPUPools"},
		{"a parameter", cardState{parent: "GPU-1", pools: before.pools}, "a was"},
		{"a team more", cardState{parent: "GPU-1", pools: before.pools, params: before.params, teams: map[string]string{"new": "1"}}, "GPUTeams"},
		{"an administrator more", cardState{parent: "GPU-1", pools: before.pools, params: before.params, admins: []string{"User/gpu-admin"}}, "administrators"},
	} {
		if err := tt.after.asBefore(before); (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want an error with %q", tt.name, err, tt.want)
		}
	}
}

// TestOnCard: every device must be of the card of the start, on one node.
func TestOnCard(t *testing.T) {
	const driver = "gpu.example.com"
	slice := func(node, uuid string) resourcev1.ResourceSlice {
		s := publishedBy(driver, cardDevice("A100", uuid, "of-"+node+uuid, "9728Mi"))
		s.Spec.NodeName, s.Spec.Pool.Name = &node, node+uuid
		return s
	}
	other := slice("m", "GPU-2")
	other.Spec.Driver = "net.example.com"
	if node, devices, err := onCard([]resourcev1.ResourceSlice{other, slice("n", "GPU-1")}, driver, "GPU-1"); err != nil || node != "n" || len(devices) != 1 {
		t.Errorf("%q, %v, %v", node, devices, err)
	}
	for name, published := range map[string][]resourcev1.ResourceSlice{
		"none": nil, "no node": {slice("", "GPU-1")}, "another card": {slice("n", "GPU-2")},
		"two cards": {slice("n", "GPU-1"), slice("n", "GPU-2")}, "two nodes": {slice("n", "GPU-1"), slice("m", "GPU-1")},
	} {
		if node, _, err := onCard(published, driver, "GPU-1"); err == nil {
			t.Errorf("%s: %s", name, node)
		}
	}
	if node, _, err := onCard([]resourcev1.ResourceSlice{slice("n", "")}, driver, ""); err == nil {
		t.Errorf("a card without a name: %s", node)
	}
}

func TestSameSetting(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{{"2m", "2m0s", true}, {"On", "On", true}, {"2m", "3m", false}, {"", "0s", false}, {"On", "Off", false}} {
		if got := sameSetting(tt.a, tt.b); got != tt.want {
			t.Errorf("sameSetting(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestRestored(t *testing.T) {
	before := map[string]string{"a": "1", "empty": ""}
	for _, tt := range []struct {
		name  string
		after map[string]string
		want  string
	}{
		{"the same", map[string]string{"a": "1", "empty": ""}, ""},
		{"another value", map[string]string{"a": "2", "empty": ""}, `a was "1" and is "2"`},
		{"a key gone", map[string]string{"a": "1"}, `empty was ""`},
		{"a key more", map[string]string{"a": "1", "empty": "", "b": "1s"}, `b was not set and is "1s"`},
	} {
		if err := restored(before, tt.after); (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want an error with %q", tt.name, err, tt.want)
		}
	}
}

// quantityText is a quantity the way the API server writes it back.
func quantityText(text string) string {
	q := resource.MustParse(text)
	return q.String()
}

func TestPoolTitles(t *testing.T) {
	for _, tt := range []struct{ model, cardMemory, title, pageTitle string }{
		{model: "SIM-A-80GB", cardMemory: "80Gi", title: "SIM-A-80GB 80 GB", pageTitle: "SIM-A 80\u00a0GB"},
		{model: "NVIDIA A100-SXM4-80GB", cardMemory: "79616Mi", title: "NVIDIA A100-SXM4-80GB 78 GB", pageTitle: "NVIDIA A100-SXM4-80GB 78\u00a0GB"},
		{model: "NVIDIA A100-SXM4-80GB", cardMemory: "80Gi", title: "NVIDIA A100-SXM4-80GB 80 GB", pageTitle: "NVIDIA A100-SXM4 80\u00a0GB"},
	} {
		p := testPool{model: tt.model, cardMemory: tt.cardMemory}
		if p.title() != tt.title || p.pageTitle() != tt.pageTitle {
			t.Errorf("%s with %s: %q and %q, want %q and %q", tt.model, tt.cardMemory, p.title(), p.pageTitle(), tt.title, tt.pageTitle)
		}
	}
}

func TestPoolSizes(t *testing.T) {
	mixed := testPool{slice: "9728Mi", sizes: "9728Mi,19968Mi,40192Mi"}
	second := testPool{slice: "40Gi", sizes: "40Gi,80Gi"}
	for _, tt := range []struct {
		pool       testPool
		size, want string
	}{
		{second, "30Gi", "40Gi"}, {second, "120Gi", ""}, {second, "10Gi", "40Gi"}, {second, "40Gi", "80Gi"},
		{mixed, "10Gi", "19968Mi"}, {mixed, "30Gi", "40192Mi"}, {mixed, "120Gi", ""},
	} {
		if got := tt.pool.nearestLarger(tt.size); got != tt.want {
			t.Errorf("nearest larger than %s in %s = %q, want %q", tt.size, tt.pool.sizes, got, tt.want)
		}
	}
	if a, b := second.respelled(), mixed.respelled(); a != "40960Mi" || b != "9961472Ki" {
		t.Errorf("respelled sizes %s and %s, want 40960Mi and 9961472Ki", a, b)
	}
}

// TestGPUUUIDs: what a pod on a real card says it sees. The list of nvidia-smi
// -L; nothing of it, or a card without a slice, never passes for a slice.
func TestGPUUUIDs(t *testing.T) {
	const gpu = "GPU 0: NVIDIA A100-SXM4-80GB (UUID: GPU-aaaa-1)\n"
	for _, tt := range []struct{ name, log, want string }{
		{"one slice", gpu + "  MIG 1g.10gb     Device  0: (UUID: MIG-bbbb-2)\r\n", "MIG-bbbb-2"},
		{"two slices", gpu + "  MIG 1g.10gb     Device  0: (UUID: MIG-cccc-3)\n  MIG 1g.10gb     Device  1: (UUID: MIG-bbbb-2)\n", "MIG-bbbb-2 MIG-cccc-3"},
		{"a whole card", gpu, "GPU-aaaa-1"},
		{"two cards", gpu + "GPU 1: NVIDIA A100-SXM4-80GB (UUID: GPU-dddd-4)\n", "GPU-aaaa-1 GPU-dddd-4"},
		{"no driver tool", "sh: line 1: nvidia-smi: command not found\n", ""},
		{"no device", "No devices found.\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(gpuUUIDs(tt.log), " "); got != tt.want {
				t.Errorf("gpuUUIDs = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSliceTexts(t *testing.T) {
	for _, tt := range []struct {
		slice      string
		two        string
		gb, gbTwo  int64
		label      string
		labelOfTwo string
	}{
		{slice: "20Gi", two: "40Gi", gb: 20, gbTwo: 40, label: "20 GB", labelOfTwo: "40 GB"},
		{slice: "9728Mi", two: "19Gi", gb: 10, gbTwo: 19, label: "9.5 GB", labelOfTwo: "19 GB"},
		{slice: "19968Mi", two: "39Gi", gb: 20, gbTwo: 39, label: "20 GB", labelOfTwo: "39 GB"},
		{slice: "40192Mi", two: "78.5Gi", gb: 40, gbTwo: 79, label: "39 GB", labelOfTwo: "79 GB"},
	} {
		p := testPool{slice: tt.slice}
		if got, want := p.times(2), quantityText(tt.two); got != want {
			t.Errorf("two slices of %s = %s, want %s", tt.slice, got, want)
		}
		if one, two := p.wholeGB(1), p.wholeGB(2); one != tt.gb || two != tt.gbTwo {
			t.Errorf("slices of %s need %d and %d whole GB, want %d and %d", tt.slice, one, two, tt.gb, tt.gbTwo)
		}
		if got := gbLabel(tt.slice); got != tt.label {
			t.Errorf("gbLabel(%s) = %q, want %q", tt.slice, got, tt.label)
		}
		if got := gbLabel(p.times(2)); got != tt.labelOfTwo {
			t.Errorf("gbLabel of two slices of %s = %q, want %q", tt.slice, got, tt.labelOfTwo)
		}
	}
}
