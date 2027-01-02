package e2e

// No build tag, as realcard_test.go: make test-unit checks this without a
// cluster (realcard_usage_unit_test.go).
//
// What the scenarios of use and idle need on one real card. There nothing
// writes a figure: a pod holds the slice, a real load starts and stops in it,
// and the product reads the NVIDIA exporter through Prometheus. The three
// settings below are required there and have no default: the image must be one
// the site has, and idle times this short release GPUs: the session sets them on
// the cluster on purpose, and the suite only checks them (cardSettings.ready).

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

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
	// later again when it got no answer.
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
	proof            time.Duration // after a release date, until the product can have proved it; 0 with the simulated source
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

// fullNotice is an error unless a release date leaves the whole lead after the
// time the warning was published.
func (s usageSettings) fullNotice(published, releaseAt time.Time) error {
	lead := usage.Settings{Threshold: s.threshold, Release: true, ReleaseDelay: s.delay}.Lead()
	if published.IsZero() || releaseAt.Sub(published) < lead {
		return fmt.Errorf("the warning of %s names the date %s, want at least %s between them", published, releaseAt, lead)
	}
	return nil
}

// sameReservations is an error unless the cluster has exactly the reservations
// with these uids: one that is missing is no better than one more.
func sameReservations(have []v1alpha1.GPUReservation, want ...types.UID) error {
	missing := slices.Clone(want)
	for _, g := range have {
		i := slices.Index(missing, g.UID)
		if i < 0 {
			return fmt.Errorf("the reservation %s/%s is on the cluster too", g.Namespace, g.Name)
		}
		missing = slices.Delete(missing, i, i+1)
	}
	if len(missing) > 0 {
		return fmt.Errorf("the reservations with the uids %v are not on the cluster", missing)
	}
	return nil
}

// releasedInTime is an error when the release came before its date or, on a real
// card, before the product can have proved that the GPU stayed unused.
func (s usageSettings) releasedInTime(releaseAt, released time.Time) error {
	if released.Before(releaseAt.Add(s.proof)) {
		return fmt.Errorf("released at %s, want at least %s after its date %s", released, s.proof, releaseAt)
	}
	return nil
}

// metricFamilies reads the text of a /metrics page.
func metricFamilies(metrics string) (map[string]*dto.MetricFamily, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(metrics))
	if err != nil {
		return nil, fmt.Errorf("the controller's metrics: %w", err)
	}
	return families, nil
}

// oneGauge is the value of a gauge that has one series, -1 for anything else.
func oneGauge(f *dto.MetricFamily) float64 {
	if m := f.GetMetric(); f.GetType() == dto.MetricType_GAUGE && len(m) == 1 {
		return m[0].GetGauge().GetValue()
	}
	return -1
}

// sourceReads is an error unless the controller's own metrics say that its
// last read of the source worked and left at least unmatched devices without a
// figure. Without it a source the controller may not read looks the same in a
// reservation: usage unknown, source unavailable.
func sourceReads(metrics string, unmatched int) error {
	families, err := metricFamilies(metrics)
	if err != nil {
		return err
	}
	up, devices := oneGauge(families["opengpuaas_activity_source_up"]), oneGauge(families["opengpuaas_activity_devices_unmatched"])
	// Written so that a value that is no number is refused.
	if up != 1 || !(devices >= float64(unmatched) && devices <= math.MaxInt32) {
		return fmt.Errorf("the controller's activity source: up %v, %v devices without a figure; want 1 and at least %d", up, devices, unmatched)
	}
	return nil
}

// counterRead is a counter and the start of the process that counts.
type counterRead struct{ value, process float64 }

// readCounter reads the one series of a counter with exactly these labels. A
// series twice, of another type, or with a value no counter has is an error.
func readCounter(metrics, name string, labels map[string]string) (counterRead, error) {
	families, err := metricFamilies(metrics)
	if err != nil {
		return counterRead{}, err
	}
	f := families[name]
	if f != nil && f.GetType() != dto.MetricType_COUNTER {
		return counterRead{}, fmt.Errorf("%s is a %s, want a counter", name, f.GetType())
	}
	var values []float64
	for _, m := range f.GetMetric() {
		has := map[string]string{}
		for _, l := range m.GetLabel() {
			has[l.GetName()] = l.GetValue()
		}
		if maps.Equal(has, labels) {
			values = append(values, m.GetCounter().GetValue())
		}
	}
	if len(values) != 1 || !(values[0] >= 0 && values[0] <= math.MaxInt32) { // so also NaN
		return counterRead{}, fmt.Errorf("%s%v has the values %v, want one number from 0", name, labels, values)
	}
	return counterRead{value: values[0], process: oneGauge(families["process_start_time_seconds"])}, nil
}

// since is how much the counter rose: an error when another process counts now,
// or none says when it started.
func (c counterRead) since(before counterRead) (float64, error) {
	if !(before.process > 0) || math.IsInf(before.process, 0) || c.process != before.process || c.value < before.value {
		return 0, fmt.Errorf("the counter was %+v and is %+v, want the same controller and no less", before, c)
	}
	return c.value - before.value, nil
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
	set.proof = proofAfter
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

// loadScript is the program of the load: it runs the load while the file load is
// in its folder. load-on is there from the first loop to the end of the last, so
// a stop is seen, not assumed. load-failed holds what a loop failed with and
// stays: it ends every loop and lets none start again. load-end ends the script.
// After limit the script and each loop end by themselves, whoever is left to ask
// for it; only a run of the load that never returns could outlast it, and the
// pod's deadline ends that. Every name is a fixed one of the script's folder.
func loadScript(load string, limit time.Duration) string {
	return fmt.Sprintf(`trap 'exit 0' TERM
until=$(($(date +%%s) + %d))
before_end() { [ "$(date +%%s)" -lt "$until" ]; }
wanted() { [ -e load ] && [ ! -e load-failed ] && before_end; }
while [ ! -e load-end ] && before_end; do
  if wanted; then
    : > load-on
    i=0
    while [ $i -lt %d ]; do
      while wanted; do
        %s > "out-$i" 2>&1 || { echo "loop $i failed:"; cat "out-$i"; } > load-failed
      done &
      i=$((i+1))
    done
    wait
    rm -f load-on
  fi
  sleep 1
done`, int(limit.Seconds()), loadLoops, load)
}

// loadPodScript is the pod's main program: loadScript in the folder, or nothing
// when the folder is not there.
func loadPodScript(dir, load string) string {
	return "cd " + dir + " || exit 1\nnvidia-smi -L\n" + loadScript(load, loadPodDeadline)
}

// makeLoadPod has a consumer pod run the load when asked. It has no limits,
// the load needs more than a consumer pod, and it ends by itself.
func makeLoadPod(pod *corev1.Pod, image string) {
	deadline := int64(loadPodDeadline.Seconds())
	pod.Spec.ActiveDeadlineSeconds = &deadline
	c := &pod.Spec.Containers[0]
	c.Image, c.Command, c.Resources.Limits = image, []string{"sh", "-c", loadPodScript("/tmp", loadProgram)}, nil
}

// possible reports whether the figures are finite and in range (false for NaN).
func (r exporterRead) possible() bool {
	return r.samples > 0 && r.percent >= 0 && r.percent <= 100 && r.bytes >= 0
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
	case !during.possible() || !all.possible():
		return fmt.Errorf("the exporter's figures cannot be: %+v, %+v", during, all)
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
// simulated source reports simMiB exactly; on a real card see realSlots.
func loadSlots(f *v1alpha1.UsageSeries, onCard bool, simMiB int32) int {
	if onCard {
		return realSlots(f, time.Time{}, false)
	}
	n := 0
	for _, m := range f.MemoryMiB {
		if m == simMiB {
			n++
		}
	}
	return n
}

// realSlots counts the slots that began at or after from and show a real load:
// use of at least the product's 1 % and memory in the same slot, and of a whole
// card its power and temperature in that slot too.
func realSlots(f *v1alpha1.UsageSeries, from time.Time, whole bool) int {
	n, last := 0, len(f.MemoryMiB)-1
	for i := range f.MemoryMiB {
		began := f.End.Add(-time.Duration(last-i) * time.Duration(f.StepSeconds) * time.Second)
		least := func(column []int32, v int32) bool { return i < len(column) && column[i] >= v }
		if !began.Before(from) && least(f.MemoryMiB, 1) && least(f.UtilizationPercent, usage.ActivePercent) &&
			(!whole || least(f.PowerWatts, 1) && least(f.TemperatureCelsius, 1)) {
			n++
		}
	}
	return n
}
