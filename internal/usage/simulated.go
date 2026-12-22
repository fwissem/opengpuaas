package usage

import (
	"context"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SimulatedConfigMap is the ConfigMap the simulated source reads, in the
// controller's namespace. Its key series holds DCGM series in Prometheus text
// format, each value the current one; its key unlisted says what a device not
// listed reads: unknown (the default) or idle (0 % and no memory).
const SimulatedConfigMap = "opengpuaas-sim-activity"

// Simulated is the development source: it reads SimulatedConfigMap, which a
// cluster administrator (or the e2e suite) writes. Its Role ships only in a
// development overlay component, never in the base.
type Simulated struct {
	reader client.Reader
	key    types.NamespacedName
}

var _ Source = (*Simulated)(nil)

// NewSimulated returns the source that reads the ConfigMap key through
// reader.
func NewSimulated(reader client.Reader, key types.NamespacedName) *Simulated {
	return &Simulated{reader: reader, key: key}
}

// Read implements Source. Each value is both the peak and the mean of the
// window, at the time of the read.
func (s *Simulated) Read(ctx context.Context, _ time.Duration) (map[Device]Reading, error) {
	var cm corev1.ConfigMap
	if err := s.reader.Get(ctx, s.key, &cm); err != nil {
		return nil, fmt.Errorf("read the simulated activity %s: %w", s.key, err)
	}
	now := time.Now()
	out, err := parseSeries(cm.Data["series"], now)
	if err != nil {
		return nil, fmt.Errorf("the simulated activity %s: %w", s.key, err)
	}
	switch cm.Data["unlisted"] {
	case "", "unknown":
	case "idle":
		out[Device{}] = Reading{At: now, PowerWatts: math.NaN(), TemperatureC: math.NaN(), XidCode: math.NaN(), ECCUncorrected: math.NaN()}
	default:
		return nil, fmt.Errorf("the simulated activity %s: unlisted is %q, want unknown or idle", s.key, cm.Data["unlisted"])
	}
	return out, nil
}

// parseSeries reads DCGM series in Prometheus text format. A device has a
// reading when it has an activity series: the engine activity (a ratio, as a
// percent), else the GPU utilisation; its memory is the framebuffer used
// (bytes, or MiB under the older name), 0 when absent; its power,
// temperature, last Xid code and ECC counter those of its card (by UUID, any instance label ignored), none
// when absent; its profiles those of its GPU_I_PROFILE labels. Of a device
// given under both a dcgm-exporter 4.9 name and the older one, the 4.9
// series counts, as in the Prometheus source's queries. Other series are
// ignored; of a series given twice, the last value counts, but of a card's
// error series the highest.
func parseSeries(text string, at time.Time) (map[Device]Reading, error) {
	// The parser needs a final newline, which --from-literal does not write.
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	p := expfmt.NewTextParser(model.UTF8Validation)
	families, err := p.TextToMetricFamilies(strings.NewReader(text))
	if err != nil {
		return nil, err
	}
	values := map[string]map[Device]float64{}
	profiles := map[Device]map[string]bool{}
	for _, name := range []string{metricEngineRatio, metricEngineActive, metricGPUUtil, metricFBUsedBytes, metricFBUsed,
		metricPowerWatts, metricPower, metricTempCelsius, metricTemp, metricXid, metricXidOld, metricECC} {
		f, ok := families[name]
		if !ok {
			continue
		}
		values[name] = map[Device]float64{}
		for _, m := range f.GetMetric() {
			v := value(m)
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return nil, fmt.Errorf("%s: value %v is not a non-negative number", name, v)
			}
			var d Device
			var profile string
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case labelUUID:
					d.UUID = l.GetValue()
				case labelInstance:
					d.Instance = l.GetValue()
				case labelProfile:
					profile = l.GetValue()
				}
			}
			switch name {
			case metricPowerWatts, metricPower, metricTempCelsius, metricTemp, metricXid, metricXidOld, metricECC:
				d.Instance, profile = "", "" // the card's
			}
			switch name {
			case metricXid, metricXidOld, metricECC:
				v = max(v, values[name][d]) // the highest of the card, as the query reads it
			}
			if d.UUID != "" {
				values[name][d] = v
				addProfile(profiles, d, profile)
			}
		}
	}
	// The 4.9 engine ratio where present, else the older engine activity,
	// else the GPU utilisation; the 4.9 bytes where present, else the older
	// MiB: the ors of the Prometheus source's queries.
	activity := map[Device]float64{}
	for _, name := range []string{metricGPUUtil, metricEngineActive, metricEngineRatio} {
		scale := 100.0
		if name == metricGPUUtil {
			scale = 1
		}
		for d, v := range values[name] {
			activity[d] = scale * v
		}
	}
	fbMiB := map[Device]float64{}
	maps.Copy(fbMiB, values[metricFBUsed])
	for d, v := range values[metricFBUsedBytes] {
		fbMiB[d] = v / (1 << 20)
	}
	// The card's power and temperature likewise: the 4.9 name, else the older.
	newer := func(newName, oldName string) map[Device]float64 {
		out := map[Device]float64{}
		maps.Copy(out, values[oldName])
		maps.Copy(out, values[newName])
		return out
	}
	return toReadings(activity, activity, fbMiB, newer(metricPowerWatts, metricPower), newer(metricTempCelsius, metricTemp), values, profiles, at), nil
}

// value is the sample of a gauge, counter or untyped series.
func value(m *dto.Metric) float64 {
	switch {
	case m.GetGauge() != nil:
		return m.GetGauge().GetValue()
	case m.GetCounter() != nil:
		return m.GetCounter().GetValue()
	}
	return m.GetUntyped().GetValue()
}
