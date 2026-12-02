package usage

import (
	"context"
	"fmt"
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

// The DCGM series the sources read, with the labels that name a device.
const (
	// metricEngineActive is the graphics engine activity, a 0-1 ratio, per
	// GPU instance on MIG.
	metricEngineActive = "DCGM_FI_PROF_GR_ENGINE_ACTIVE"
	// metricGPUUtil is the GPU utilisation in percent, per whole GPU.
	metricGPUUtil = "DCGM_FI_DEV_GPU_UTIL"
	// metricFBUsed is the framebuffer used, in MiB.
	metricFBUsed  = "DCGM_FI_DEV_FB_USED"
	labelUUID     = "UUID"
	labelInstance = "GPU_I_ID"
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
		out[Device{}] = Reading{At: now}
	default:
		return nil, fmt.Errorf("the simulated activity %s: unlisted is %q, want unknown or idle", s.key, cm.Data["unlisted"])
	}
	return out, nil
}

// parseSeries reads DCGM series in Prometheus text format. A device has a
// reading when it has an activity series: the engine activity (a ratio, as a
// percent), else the GPU utilisation; its memory is the framebuffer used
// (MiB, as bytes, saturating), 0 when absent. Other series are ignored; of a
// series given twice, the last value counts.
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
	for _, name := range []string{metricEngineActive, metricGPUUtil, metricFBUsed} {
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
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case labelUUID:
					d.UUID = l.GetValue()
				case labelInstance:
					d.Instance = l.GetValue()
				}
			}
			if d.UUID != "" {
				values[name][d] = v
			}
		}
	}
	out := map[Device]Reading{}
	for d, v := range values[metricGPUUtil] {
		out[d] = Reading{At: at, PeakPercent: min(v, 100), AvgPercent: min(v, 100)}
	}
	for d, v := range values[metricEngineActive] {
		out[d] = Reading{At: at, PeakPercent: min(100*v, 100), AvgPercent: min(100*v, 100)}
	}
	for d, mib := range values[metricFBUsed] {
		if r, ok := out[d]; ok {
			r.PeakMemory = BytesOfMiB(mib)
			out[d] = r
		}
	}
	return out, nil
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
