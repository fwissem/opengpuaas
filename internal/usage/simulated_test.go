package usage

import (
	"context"
	"errors"
	"math"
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
		_, any := got[Device{}]
		if any != tc.wantAny {
			t.Errorf("unlisted %q: reading for every other device = %v, want %v", tc.unlisted, any, tc.wantAny)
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
