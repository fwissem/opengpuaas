package usage

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// cmReader serves one ConfigMap, or NotFound when data is nil.
type cmReader struct{ data map[string]string }

func (r cmReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || r.data == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
	}
	cm.Name, cm.Namespace, cm.Data = key.Name, key.Namespace, r.data
	return nil
}

func (cmReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("not supported")
}

var simKey = types.NamespacedName{Namespace: "opengpuaas", Name: SimulatedConfigMap}

func TestSimulatedParse(t *testing.T) {
	s := NewSimulated(cmReader{map[string]string{"series": `
# Comments and types are allowed.
# TYPE DCGM_FI_PROF_GR_ENGINE_ACTIVE gauge
DCGM_FI_PROF_GR_ENGINE_ACTIVE{UUID="GPU-A-0",GPU_I_ID="2"} 0.35
DCGM_FI_DEV_FB_USED{UUID="GPU-A-0",GPU_I_ID="2"} 9216
DCGM_FI_DEV_GPU_UTIL{UUID="GPU-B-0"} 50
DCGM_FI_DEV_GPU_UTIL{UUID="GPU-C-0",GPU_I_ID=""} 250
DCGM_FI_DEV_FB_USED{UUID="GPU-D-0"} 1024
DCGM_FI_DEV_POWER_USAGE{UUID="GPU-B-0"} 300
`}}, simKey)
	got, err := s.Read(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	a := got[Device{UUID: "GPU-A-0", Instance: "2"}]
	if a.PeakPercent != 35 || a.AvgPercent != 35 || a.PeakMemory != 9*gi || a.At.IsZero() {
		t.Errorf("GPU-A-0/2 = %+v; want 35 %% (ratio as percent), 9Gi (MiB as bytes) and the read time", a)
	}
	if b := got[Device{UUID: "GPU-B-0"}]; b.PeakPercent != 50 || b.PeakMemory != 0 {
		t.Errorf("GPU-B-0 = %+v; want 50 %% from GPU_UTIL and no memory", b)
	}
	if c := got[Device{UUID: "GPU-C-0"}]; c.PeakPercent != 100 {
		t.Errorf("GPU-C-0 = %+v; want the percent capped at 100", c)
	}
	// Memory alone is no reading: the device stays unknown.
	if _, ok := got[Device{UUID: "GPU-D-0"}]; ok {
		t.Error("GPU-D-0 has memory but no activity series: want no reading")
	}
	if len(got) != 3 {
		t.Errorf("readings = %v, want three devices", got)
	}
}

// TestSimulatedExporter49: the series of dcgm-exporter 4.9 as a real A100
// served them (testdata): the engine ratio under its new name, the
// framebuffer in bytes, and the MIG profile of each GPU instance.
func TestSimulatedExporter49(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "dcgm-exporter-4.9-a100-mig.prom"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := NewSimulated(cmReader{map[string]string{"series": string(raw)}}, simKey).Read(t.Context(), time.Minute)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	const card = "GPU-d27f47e7-e7f6-8719-4a4f-94de4adc7f2e"
	if r := got[Device{UUID: card, Instance: "1"}]; r.PeakMemory != 111542272 || !slices.Equal(r.Profiles, []string{"3g.40gb"}) {
		t.Errorf("GPU instance 1 = %+v; want 111542272 bytes and profile 3g.40gb", r)
	}
	if len(got) != 4 {
		t.Errorf("readings = %v, want the four GPU instances", got)
	}
}

// TestSimulatedBothNames: a device served under both the 4.9 names and the
// older ones is read from the 4.9 series alone, never twice; a device served
// only under the older names still reads.
func TestSimulatedBothNames(t *testing.T) {
	s := NewSimulated(cmReader{map[string]string{"series": `
DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID="GPU-A",GPU_I_ID="1"} 0.1
DCGM_FI_PROF_GR_ENGINE_ACTIVE{UUID="GPU-A",GPU_I_ID="1"} 0.9
DCGM_FI_DEV_FB_USED_BYTES{UUID="GPU-A",GPU_I_ID="1"} 1048576
DCGM_FI_DEV_FB_USED{UUID="GPU-A",GPU_I_ID="1"} 9216
DCGM_FI_PROF_GR_ENGINE_ACTIVE{UUID="GPU-B",GPU_I_ID="2"} 0.5
DCGM_FI_DEV_FB_USED{UUID="GPU-B",GPU_I_ID="2"} 2
`}}, simKey)
	got, err := s.Read(t.Context(), time.Minute)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if a := got[Device{UUID: "GPU-A", Instance: "1"}]; a.PeakPercent != 10 || a.PeakMemory != 1<<20 {
		t.Errorf("GPU-A/1 = %+v; want 10 %% and 1 MiB, from the 4.9 series only", a)
	}
	if b := got[Device{UUID: "GPU-B", Instance: "2"}]; b.PeakPercent != 50 || b.PeakMemory != 2<<20 {
		t.Errorf("GPU-B/2 = %+v; want 50 %% and 2 MiB, from the older series", b)
	}
}

// TestSimulatedPowerAndTemperature: the simulated series give power and
// temperature per card, on every reading of the card; a card without them
// has none (NaN), never 0.
func TestSimulatedPowerAndTemperature(t *testing.T) {
	s := NewSimulated(cmReader{map[string]string{"series": `
DCGM_FI_DEV_GPU_UTIL{UUID="GPU-W"} 35
DCGM_FI_DEV_POWER_USAGE{UUID="GPU-W"} 300
DCGM_FI_DEV_GPU_TEMP{UUID="GPU-W"} 55
DCGM_FI_PROF_GR_ENGINE_ACTIVE{UUID="GPU-M",GPU_I_ID="1"} 0.2
DCGM_FI_DEV_POWER_USAGE{UUID="GPU-M"} 120
DCGM_FI_DEV_GPU_UTIL{UUID="GPU-N"} 10
`}}, simKey)
	got, err := s.Read(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if w := got[Device{UUID: "GPU-W"}]; w.PowerWatts != 300 || w.TemperatureC != 55 {
		t.Errorf("GPU-W = %+v; want 300 W and 55 °C", w)
	}
	if m := got[Device{UUID: "GPU-M", Instance: "1"}]; m.PowerWatts != 120 || !math.IsNaN(m.TemperatureC) {
		t.Errorf("GPU-M/1 = %+v; want its card's 120 W and no temperature", m)
	}
	if n := got[Device{UUID: "GPU-N"}]; !math.IsNaN(n.PowerWatts) || !math.IsNaN(n.TemperatureC) {
		t.Errorf("GPU-N = %+v; want no power and no temperature", n)
	}
}

// TestSimulatedCardSeriesBothNames: a MIG card as the lab's exporters
// publish it (S14, S14c): per slice the framebuffer and engine ratio, per
// card only the power and temperature, under the names of dcgm-exporter 4.9
// (BOARD_POWER_WATTS, GPU_TEMP_CELSIUS) or the older ones (POWER_USAGE,
// GPU_TEMP). Both give the card's figures on every slice's reading; of a
// card given under both, the 4.9 series counts.
func TestSimulatedCardSeriesBothNames(t *testing.T) {
	slices := `
DCGM_FI_DEV_FB_USED_BYTES{UUID="GPU-M",GPU_I_ID="2",GPU_I_PROFILE="MIG 3g.40gb"} 111542272
DCGM_FI_DEV_FB_USED_BYTES{UUID="GPU-M",GPU_I_ID="3",GPU_I_PROFILE="MIG 2g.20gb"} 74383360
DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID="GPU-M",GPU_I_ID="2",GPU_I_PROFILE="MIG 3g.40gb"} 0.035216
DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID="GPU-M",GPU_I_ID="3",GPU_I_PROFILE="MIG 2g.20gb"} 0
`
	for _, tc := range []struct {
		name, card   string
		wantW, wantC float64
	}{
		{"4.9 names (S14, S14c)", "DCGM_FI_DEV_BOARD_POWER_WATTS{UUID=\"GPU-M\"} 116.268\nDCGM_FI_DEV_GPU_TEMP_CELSIUS{UUID=\"GPU-M\"} 41\n", 116.268, 41},
		{"older names", "DCGM_FI_DEV_POWER_USAGE{UUID=\"GPU-M\"} 120\nDCGM_FI_DEV_GPU_TEMP{UUID=\"GPU-M\"} 55\n", 120, 55},
		{"both: the 4.9 one counts", "DCGM_FI_DEV_POWER_USAGE{UUID=\"GPU-M\"} 120\nDCGM_FI_DEV_BOARD_POWER_WATTS{UUID=\"GPU-M\"} 116.268\n" +
			"DCGM_FI_DEV_GPU_TEMP{UUID=\"GPU-M\"} 55\nDCGM_FI_DEV_GPU_TEMP_CELSIUS{UUID=\"GPU-M\"} 41\n", 116.268, 41},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewSimulated(cmReader{map[string]string{"series": slices + tc.card}}, simKey).Read(context.Background(), time.Minute)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			for _, gi := range []string{"2", "3"} {
				if r := got[Device{UUID: "GPU-M", Instance: gi}]; r.PowerWatts != tc.wantW || r.TemperatureC != tc.wantC {
					t.Errorf("slice %s = %.3f W, %.0f °C; want its card's %.3f W, %.0f °C", gi, r.PowerWatts, r.TemperatureC, tc.wantW, tc.wantC)
				}
			}
		})
	}
}

// TestSimulatedErrors49AndOlder: the simulated series give the card's last Xid
// code, under either name of the exporter (the 4.9 one counts), and its
// counter of uncorrected ECC errors, on every slice; none is NaN, also for
// the devices "unlisted: idle" stands for.
func TestSimulatedErrors49AndOlder(t *testing.T) {
	s := NewSimulated(cmReader{map[string]string{"unlisted": "idle", "series": `
DCGM_FI_DEV_GPU_UTIL{UUID="GPU-W"} 35
DCGM_FI_DEV_XID_ERRORS{UUID="GPU-W",err_code="13",err_msg="Graphics Engine Exception"} 13
DCGM_FI_DEV_XID_ERROR{UUID="GPU-W",err_code="79",err_msg="GPU has fallen off the bus"} 79
DCGM_FI_DEV_ECC_DBE_AGG_TOTAL{UUID="GPU-W"} 0
DCGM_FI_PROF_GR_ENGINE_ACTIVE{UUID="GPU-M",GPU_I_ID="1"} 0.2
DCGM_FI_DEV_XID_ERRORS{UUID="GPU-M",GPU_I_ID="1",GPU_CI_ID="0"} 31
DCGM_FI_DEV_GPU_UTIL{UUID="GPU-N"} 10
`}}, simKey)
	got, err := s.Read(t.Context(), time.Minute)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if w := got[Device{UUID: "GPU-W"}]; w.XidCode != 79 || w.ECCUncorrected != 0 {
		t.Errorf("GPU-W = %+v; want Xid 79 and an ECC counter of 0", w)
	}
	if m := got[Device{UUID: "GPU-M", Instance: "1"}]; m.XidCode != 31 || !math.IsNaN(m.ECCUncorrected) {
		t.Errorf("GPU-M/1 = %+v; want its card's Xid 31 and no ECC counter", m)
	}
	for _, d := range []Device{{UUID: "GPU-N"}, {}} {
		if r, ok := got[d]; !ok || !math.IsNaN(r.XidCode) || !math.IsNaN(r.ECCUncorrected) {
			t.Errorf("%+v = %+v, %v; want no Xid and no ECC counter", d, r, ok)
		}
	}
}

// TestSimulatedErrorsOfSeveralInstances: of the error series of one card (a
// MIG card has an Xid per instance) the highest counts, in any order, as in
// the Prometheus source's query.
func TestSimulatedErrorsOfSeveralInstances(t *testing.T) {
	const (
		activity = "DCGM_FI_PROF_GR_ENGINE_ACTIVE{UUID=\"GPU-M\",GPU_I_ID=\"1\"} 0.2\n"
		low      = "DCGM_FI_DEV_XID_ERROR{UUID=\"GPU-M\",GPU_I_ID=\"1\"} 31\nDCGM_FI_DEV_ECC_DBE_AGG_TOTAL{UUID=\"GPU-M\",pod=\"a\"} 2\n"
		high     = "DCGM_FI_DEV_XID_ERROR{UUID=\"GPU-M\",GPU_I_ID=\"2\"} 43\nDCGM_FI_DEV_ECC_DBE_AGG_TOTAL{UUID=\"GPU-M\",pod=\"b\"} 3\n"
	)
	for name, series := range map[string]string{"highest last": activity + low + high, "highest first": activity + high + low} {
		t.Run(name, func(t *testing.T) {
			got, err := NewSimulated(cmReader{map[string]string{"series": series}}, simKey).Read(t.Context(), time.Minute)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if r := got[Device{UUID: "GPU-M", Instance: "1"}]; r.XidCode != 43 || r.ECCUncorrected != 3 {
				t.Errorf("GPU-M/1 = %+v; want the highest, Xid 43 and counter 3", r)
			}
		})
	}
}

// TestSimulatedNoFinalNewline: a value written without a final newline (as
// --from-literal writes it) reads like one with it.
func TestSimulatedNoFinalNewline(t *testing.T) {
	s := NewSimulated(cmReader{map[string]string{"series": `DCGM_FI_DEV_GPU_UTIL{UUID="GPU-A"} 5`}}, simKey)
	got, err := s.Read(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if r, ok := got[Device{UUID: "GPU-A"}]; !ok || r.PeakPercent != 5 {
		t.Errorf("GPU-A = %+v, %v; want 5 %%", r, ok)
	}
}

// TestSimulatedDuplicateLastWins: the same series twice is accepted by the
// text format; the last value counts.
func TestSimulatedDuplicateLastWins(t *testing.T) {
	s := NewSimulated(cmReader{map[string]string{"series": "DCGM_FI_DEV_GPU_UTIL{UUID=\"GPU-A\"} 5\nDCGM_FI_DEV_GPU_UTIL{UUID=\"GPU-A\"} 40\n"}}, simKey)
	got, err := s.Read(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if r := got[Device{UUID: "GPU-A"}]; r.PeakPercent != 40 {
		t.Errorf("GPU-A = %+v; want the last value, 40 %%", r)
	}
}

// TestSimulatedHugeMemory: a framebuffer value too large for int64 bytes
// saturates instead of wrapping to a negative size.
func TestSimulatedHugeMemory(t *testing.T) {
	s := NewSimulated(cmReader{map[string]string{"series": "DCGM_FI_DEV_GPU_UTIL{UUID=\"GPU-A\"} 5\nDCGM_FI_DEV_FB_USED{UUID=\"GPU-A\"} 1e300\n"}}, simKey)
	got, err := s.Read(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if r := got[Device{UUID: "GPU-A"}]; r.PeakMemory != math.MaxInt64 {
		t.Errorf("GPU-A memory = %d, want saturated at MaxInt64", r.PeakMemory)
	}
}

func TestSimulatedUnlisted(t *testing.T) {
	for _, tc := range []struct {
		unlisted string
		wantAny  bool
	}{{"", false}, {"unknown", false}, {"idle", true}} {
		s := NewSimulated(cmReader{map[string]string{"unlisted": tc.unlisted}}, simKey)
		got, err := s.Read(context.Background(), time.Minute)
		if err != nil {
			t.Fatalf("unlisted %q: %v", tc.unlisted, err)
		}
		_, found := got[Device{}]
		if found != tc.wantAny {
			t.Errorf("unlisted %q: reading for every other device = %v, want %v", tc.unlisted, found, tc.wantAny)
		}
		if _, ok := Lookup(got, []Device{{UUID: "GPU-X"}}); ok != tc.wantAny {
			t.Errorf("unlisted %q: an unlisted device known = %v, want %v", tc.unlisted, ok, tc.wantAny)
		}
	}
}

func TestSimulatedErrors(t *testing.T) {
	for name, data := range map[string]map[string]string{
		"missing ConfigMap": nil,
		"garbage line":      {"series": "DCGM_FI_DEV_GPU_UTIL{UUID=\"GPU-A\" 12\n"},
		"not a number":      {"series": "DCGM_FI_DEV_GPU_UTIL{UUID=\"GPU-A\"} lots\n"},
		"negative":          {"series": "DCGM_FI_DEV_GPU_UTIL{UUID=\"GPU-A\"} -1\n"},
		"NaN":               {"series": "DCGM_FI_DEV_FB_USED{UUID=\"GPU-A\"} NaN\n"},
		"bad unlisted":      {"unlisted": "busy"},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := NewSimulated(cmReader{data}, simKey).Read(context.Background(), time.Minute); err == nil {
				t.Errorf("Read = %v, want an error (every reservation unknown)", got)
			}
		})
	}
}
