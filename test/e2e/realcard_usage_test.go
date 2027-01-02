package e2e

// No build tag, as realcard_test.go: make test-unit checks this without a
// cluster (realcard_usage_unit_test.go).
//
// What the scenarios of use and idle need on one real card. There nothing
// writes a figure: a pod holds the slice, a real load starts and stops in it,
// and the product reads the NVIDIA exporter through Prometheus. The three
// settings below are required there and have no default: the image must be one
// the site has, and idle times this short release GPUs: set them on purpose.

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

const (
	// loadImageEnv is an image with a shell and loadProgram: NVIDIA's CUDA
	// sample (nvcr.io/nvidia/k8s/cuda-sample, a vectoradd tag), which the
	// earlier real-card checks used. A disconnected site names its mirror.
	loadImageEnv        = "E2E_LOAD_IMAGE"
	idleThresholdEnv    = "E2E_IDLE_THRESHOLD"     // idle after this long without use, as 2m
	idleReleaseDelayEnv = "E2E_IDLE_RELEASE_DELAY" // released after this long without use, as 5m

	loadProgram = "/cuda-samples/vectorAdd"
	// loadLoops run side by side: one alone stays at the product's limit of
	// 1 %, 24 gave 3 % on a 20 GB slice of an A100 (14 December 2026).
	loadLoops = 24
	// loadPodDeadline ends the load when the test that started it cannot, as
	// after go test -timeout. No scenario holds its pod that long.
	loadPodDeadline = time.Hour

	// productWrites is how old the product lets the figures of a status get
	// when nothing else changes (usageWritePeriod, internal/controller).
	productWrites = 5 * time.Minute

	// On a real card the product may release only after it asked Prometheus for
	// the raw samples: proofAfter a release date at the earliest, and proofPause
	// later again when it got no answer. A product that asks nothing is earlier.
	proofAfter = 150 * time.Second
	proofPause = 5 * time.Minute
	// sampleAge is how long before its end a load can have its last sample of
	// use: an exporter that refreshes each minute, read each half minute.
	sampleAge = 90 * time.Second
)

// usageSettings are the load and the times of these scenarios.
type usageSettings struct {
	loadImage        string        // "" with the simulated source
	threshold, delay time.Duration // the idle threshold and the delay of the idle release
	wait             time.Duration // until a change of use is in the status
	judged           time.Duration // as wait, for what the product must prove first: Idle True, a release date
	slack            time.Duration // after a date, until what happens at it has happened
	lookback         time.Duration // longer than the time one read of the product covers
	early            time.Duration // how long before the end of a load the idle time may begin
}

// writtenLately reports whether a last activity in the status, read at now,
// is as young as a product makes it that still sees the use.
func (s usageSettings) writtenLately(last, now time.Time) bool {
	return now.Sub(last) <= productWrites+s.wait
}

// idleAfterLoad is an error when the idle time began before the load (both
// times are the cluster's, cut to the second) or too long before its end.
func (s usageSettings) idleAfterLoad(since, started, stopped time.Time) error {
	if since.Before(started.Add(-2*time.Second)) || since.Before(stopped.Add(-s.early)) {
		return fmt.Errorf("idle since %s: the load ran from %s to %s, want at most %s before its end", since, started, stopped, s.early)
	}
	return nil
}

// releaseLeftOn is an error when the policy parameters release idle
// reservations after less than an hour: no site asks for that, a run that could
// not put its settings back leaves it, and the next one would keep it for good.
// The release itself is On by default, after 48h.
func releaseLeftOn(params map[string]string) error {
	on, err := usage.ParseRelease(params[usage.ParamIdleRelease])
	if err != nil {
		return err
	}
	delay, err := usage.ParseReleaseDelay(params[usage.ParamIdleReleaseDelay])
	if err != nil {
		return err
	}
	if on && delay < time.Hour {
		return fmt.Errorf("the idle release is On after %s, left by an interrupted run: put %s, %s and %s of the policy parameters back first",
			delay, usage.ParamIdleRelease, usage.ParamIdleReleaseDelay, usage.ParamIdleThreshold)
	}
	return nil
}

// sourceReads is an error unless the controller's own metrics say that its
// last read of the source worked and left at least unmatched devices without a
// figure. Without it a source the controller may not read looks the same in a
// reservation: usage unknown, source unavailable.
func sourceReads(metrics string, unmatched int) error {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(metrics))
	if err != nil {
		return fmt.Errorf("the controller's metrics: %w", err)
	}
	gauge := func(name string) float64 {
		if m := families[name].GetMetric(); len(m) == 1 {
			return m[0].GetGauge().GetValue()
		}
		return -1 // not there
	}
	up, devices := gauge("opengpuaas_activity_source_up"), gauge("opengpuaas_activity_devices_unmatched")
	if up != 1 || devices < float64(unmatched) {
		return fmt.Errorf("the controller's activity source: up %v, %v devices without a figure; want 1 and at least %d", up, devices, unmatched)
	}
	return nil
}

// readUsageSettings reads the settings. interval is the controller's time
// between two reads of a real source.
func readUsageSettings(getenv func(string) string, onCard bool, interval time.Duration) (usageSettings, error) {
	// As deploy/components/sim-activity has it: a read every 10s, and the
	// shortest delay the product takes.
	set := usageSettings{threshold: time.Minute, delay: usage.MinReleaseDelay, wait: 2 * time.Minute, judged: 2 * time.Minute, slack: 40 * time.Second, early: 2 * time.Second}
	envs := []string{loadImageEnv, idleThresholdEnv, idleReleaseDelayEnv}
	if !onCard {
		for _, env := range envs {
			if getenv(env) != "" {
				return usageSettings{}, fmt.Errorf("%s is set but %s is not 1: it is for a real card", env, realCardEnv)
			}
		}
		return set, nil
	}
	var errs []error
	for _, env := range envs {
		if getenv(env) == "" {
			errs = append(errs, fmt.Errorf("%s is not set: %s=1 needs it", env, realCardEnv))
		}
	}
	if len(errs) > 0 {
		return usageSettings{}, errors.Join(errs...)
	}
	set.loadImage = getenv(loadImageEnv)
	for _, d := range []struct {
		env  string
		into *time.Duration
	}{{idleThresholdEnv, &set.threshold}, {idleReleaseDelayEnv, &set.delay}} {
		v, err := time.ParseDuration(getenv(d.env))
		if err != nil {
			return usageSettings{}, fmt.Errorf("%s: %w", d.env, err)
		}
		*d.into = v
	}
	// Two reads, and the exporter's and Prometheus' own half minutes.
	set.wait, set.lookback = 2*interval+90*time.Second, interval+time.Minute
	set.judged, set.slack, set.early = set.wait+proofPause, proofAfter+proofPause+interval, sampleAge
	if set.threshold < time.Minute || set.threshold > set.delay {
		return usageSettings{}, fmt.Errorf("%s=%s: want from 1m to %s=%s", idleThresholdEnv, set.threshold, idleReleaseDelayEnv, set.delay)
	}
	// The warning comes half the delay before the release (usage.Settings.Lead). A load
	// that starts at the warning must be read before the date.
	if least := 2 * (interval + 90*time.Second); set.delay < least {
		return usageSettings{}, fmt.Errorf("%s=%s: with a read every %s a load that starts at the warning could be seen too late, want at least %s", idleReleaseDelayEnv, set.delay, interval, least)
	}
	return set, nil
}

// measured is an error unless the product can measure the asked slice of a
// real card: the driver names no GPU instance, so the product knows a slice by
// its profile, and only when the card has one slice of it. Without this check
// a scenario would wait for a figure that never comes.
func (p testPool) measured() error {
	if p.slices != 1 {
		return fmt.Errorf("the card has %d slices of %s=%s: the product measures a slice only when it is the one of its size, cut the card with one", p.slices, sliceSizeEnv, p.slice)
	}
	return nil
}

// loadScript is the pod's main program: it runs the load while /tmp/load
// exists. /tmp/load-on is there from the first loop to the end of the last, so
// a stop is seen, not assumed; /tmp/load-failed holds what a loop failed with.
func loadScript() string {
	return fmt.Sprintf(`trap 'exit 0' TERM
nvidia-smi -L
while :; do
  if [ -e /tmp/load ]; then
    : > /tmp/load-on
    i=0
    while [ $i -lt %d ]; do
      while [ -e /tmp/load ]; do %s > /tmp/out-$i 2>&1 || { cp /tmp/out-$i /tmp/load-failed; break; }; done &
      i=$((i+1))
    done
    wait
    rm -f /tmp/load-on
  fi
  sleep 1
done`, loadLoops, loadProgram)
}

// makeLoadPod has a consumer pod run the load when asked. It has no limits,
// the load needs more than a consumer pod, and it ends by itself.
func makeLoadPod(pod *corev1.Pod, image string) {
	deadline := int64(loadPodDeadline.Seconds())
	pod.Spec.ActiveDeadlineSeconds = &deadline
	c := &pod.Spec.Containers[0]
	c.Image, c.Command, c.Resources.Limits = image, []string{"sh", "-c", loadScript()}, nil
}

// deviceSeries are the labels that name one device in the exporter's series.
// The profile, not the instance, names a slice: the driver gives no instance.
func deviceSeries(d resourcev1.Device, driver string) (string, error) {
	if card, profile := deviceText(d, driver, "parentUUID"), deviceText(d, driver, "profile"); card != "" && profile != "" {
		return fmt.Sprintf("UUID=%q,GPU_I_PROFILE=~%q", card, "(MIG )?"+regexp.QuoteMeta(profile)), nil
	}
	if card := deviceText(d, driver, "uuid"); card != "" && deviceText(d, driver, "profile") == "" {
		return fmt.Sprintf(`UUID=%q,GPU_I_ID=""`, card), nil
	}
	return "", fmt.Errorf("device %s of %s has neither parentUUID and profile nor uuid", d.Name, driver)
}

// The exporter's series of use (a ratio) and of memory (bytes), versions 4.9
// on. A test that finds neither fails, it takes no other series instead.
const (
	seriesUse    = "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"
	seriesMemory = "DCGM_FI_DEV_FB_USED_BYTES"
)

// exporterRead is what the exporter said of one device over a time, read
// beside the product.
type exporterRead struct {
	samples int     // of the use
	percent float64 // the highest use
	bytes   int64   // the highest memory
}

// deviceMax is a figure per device over a time, grouped as the product does:
// a new exporter pod, or a label of the pod that uses the device, gives more
// series of one device, not more devices.
func deviceMax(fn, series, labels string, over time.Duration) string {
	return fmt.Sprintf(`max by (UUID, GPU_I_ID, GPU_I_PROFILE) (%s(%s{%s}[%ds]))`, fn, series, labels, int(over.Seconds()))
}

// exporterQuery asks for the three figures of exporterRead at once.
func exporterQuery(labels string, over time.Duration) string {
	part := func(what, fn, series string) string {
		return fmt.Sprintf(`label_replace(%s, "what", %q, "", "")`, deviceMax(fn, series, labels, over), what)
	}
	return strings.Join([]string{part("samples", "count_over_time", seriesUse), part("use", "max_over_time", seriesUse), part("memory", "max_over_time", seriesMemory)}, " or ")
}

// exporterFigures reads the answer: figure by name, one of each. Two of one
// name are two devices, which no figure here may stand for.
func exporterFigures(names []string, values [][]any) (exporterRead, error) {
	got := map[string]float64{}
	for i, name := range names {
		if _, twice := got[name]; twice {
			return exporterRead{}, fmt.Errorf("the exporter has two series for %q: more than one device matches", name)
		}
		if len(values[i]) != 2 {
			return exporterRead{}, fmt.Errorf("the answer for %q is %v, want a time and a value", name, values[i])
		}
		v, err := strconv.ParseFloat(fmt.Sprint(values[i][1]), 64)
		if err != nil {
			return exporterRead{}, fmt.Errorf("the answer for %q: %w", name, err)
		}
		got[name] = v
	}
	for _, name := range []string{"samples", "use", "memory"} {
		if _, ok := got[name]; !ok {
			return exporterRead{}, fmt.Errorf("the exporter gives no %s for the device (it has %v)", name, slices.Sorted(maps.Keys(got)))
		}
	}
	return exporterRead{samples: int(got["samples"]), percent: 100 * got["use"], bytes: int64(got["memory"])}, nil
}

// judgeFigures compares a reservation's figures with the exporter's: during,
// the time of the load, which the product must have seen, and all, a longer
// time around it, above which it can have seen nothing. sizes are the pool's.
func judgeFigures(u *v1alpha1.GPUReservationUsage, during, all exporterRead, reserved string, sizes []string) error {
	// The product rounds to whole percents, and may keep memory in MiB.
	const half, mib = 0.5, 1 << 20
	if u == nil || u.PeakGPUPercent == nil || u.AverageGPUPercent == nil || u.PeakMemory == nil {
		return errors.New("no figures yet")
	}
	peak, avg, memory := float64(*u.PeakGPUPercent), float64(*u.AverageGPUPercent), u.PeakMemory.Value()
	switch {
	case during.percent < usage.ActivePercent:
		return fmt.Errorf("the exporter saw %.2f %% during the load: there was no load to measure", during.percent)
	case peak < during.percent-half || peak > all.percent+half:
		return fmt.Errorf("peak %v %%, the exporter saw %.2f during the load and %.2f in all", peak, during.percent, all.percent)
	case avg <= 0 || avg > peak:
		return fmt.Errorf("average %v %% with a peak of %v %%", avg, peak)
	case memory < during.bytes-mib || memory > all.bytes+mib:
		return fmt.Errorf("peak memory %d, the exporter saw %d during the load and %d in all", memory, during.bytes, all.bytes)
	}
	want := ""
	for _, s := range sizes { // smallest first
		if q := resource.MustParse(s); q.Value() >= memory {
			want = s
			break
		}
	}
	if want == reserved {
		want = "" // nothing smaller holds it
	}
	got := ""
	if u.SuggestedSize != nil {
		got = u.SuggestedSize.String()
	}
	if got != want {
		return fmt.Errorf("suggested size %q for a peak of %d bytes, want %q", got, memory, want)
	}
	return nil
}

// loadSlots counts the slots of a history that show the scenario's load. The
// simulated source reports simMiB exactly; on a real card the load is use of
// at least the product's 1 % with memory in the same slot.
func loadSlots(f *v1alpha1.UsageSeries, onCard bool, simMiB int32) int {
	n := 0
	for i, m := range f.MemoryMiB {
		switch {
		case !onCard && m == simMiB,
			onCard && m > 0 && i < len(f.UtilizationPercent) && f.UtilizationPercent[i] >= usage.ActivePercent:
			n++
		}
	}
	return n
}
