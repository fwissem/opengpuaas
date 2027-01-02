package e2e

// No build tag, as realcard_test.go (realcard_exporter_unit_test.go).
//
// What the NVIDIA exporter says of a real card, read beside the product from the
// raw samples in Prometheus. An answer counts only when all of it is right: one
// sample that cannot be, a warning or a device too many makes it an error, never
// a figure.

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/internal/usage"
)

// The exporter's series of use (a ratio) and of memory (bytes), versions 4.9
// on. A test that finds neither fails, it takes no other series instead.
const (
	seriesUse    = "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"
	seriesMemory = "DCGM_FI_DEV_FB_USED_BYTES"

	// sampleOld is how old the newest sample of a device may be.
	sampleOld = 150 * time.Second
)

// exporterTarget is the devices that are asked for: a slice by its card and
// profile (the driver gives no instance), or a whole card.
type exporterTarget struct {
	namespace     string // the exporter's, as the controller has it
	uuid, profile string // profile "": the whole card
	memory        int64  // what the device has, in bytes
}

// deviceTarget is the target of a published device. The profile, not the
// instance, names a slice.
func deviceTarget(d resourcev1.Device, driver, namespace, size string) (exporterTarget, error) {
	memory, err := resource.ParseQuantity(size)
	if err != nil {
		return exporterTarget{}, fmt.Errorf("the size of device %s: %w", d.Name, err)
	}
	to := exporterTarget{namespace: namespace, memory: memory.Value(), profile: deviceText(d, driver, "profile")}
	if to.profile == "" {
		to.uuid = deviceText(d, driver, "uuid")
	} else {
		to.uuid = deviceText(d, driver, "parentUUID")
	}
	if to.uuid == "" || namespace == "" {
		return exporterTarget{}, fmt.Errorf("device %s of %s has neither parentUUID and profile nor uuid, or the exporter no namespace (%q)", d.Name, driver, namespace)
	}
	return to, nil
}

// query asks for every sample of both series over the last time.
func (e exporterTarget) query(over time.Duration) string {
	device := `GPU_I_ID=""`
	if e.profile != "" {
		device = fmt.Sprintf("GPU_I_PROFILE=~%q", "(MIG )?"+regexp.QuoteMeta(e.profile))
	}
	return fmt.Sprintf(`{__name__=~"%s|%s",namespace=%q,UUID=%q,%s}[%ds]`, seriesUse, seriesMemory, e.namespace, e.uuid, device,
		int(math.Ceil(over.Seconds())))
}

// exporterDevice is one device as the exporter names it, its profile always
// without the "MIG " that some versions write before it: one device has one key.
type exporterDevice struct{ uuid, instance, profile string }

// exporterRead is what the exporter said of one device over a time.
type exporterRead struct {
	samples int       // of the use
	percent float64   // the highest use
	bytes   int64     // the highest memory
	oldest  time.Time // both series have samples from here
	newest  time.Time // to here

	use map[time.Time]float64 // the use in percent, by the time of its sample
}

// String leaves the single samples out.
func (r exporterRead) String() string {
	return fmt.Sprintf("{%d samples, at most %.2f %% and %d bytes, %s to %s}", r.samples, r.percent, r.bytes, r.oldest, r.newest)
}

// quietFor reports whether the device was seen without use for at least d.
func (r exporterRead) quietFor(d time.Duration) bool {
	return r.samples >= 2 && r.percent < usage.ActivePercent && r.newest.Sub(r.oldest) >= d
}

// quietBeside reports whether the device had a sample without use at a moment at
// which o had one with use, both series of both being there then. Prometheus gives
// all that it reads of the exporter at once the same time.
func (r exporterRead) quietBeside(o exporterRead) bool {
	for at, percent := range o.use {
		seen := func(d exporterRead) bool { return !at.Before(d.oldest) && !at.After(d.newest) }
		if quiet, ok := r.use[at]; ok && percent >= usage.ActivePercent && quiet < usage.ActivePercent && seen(r) && seen(o) {
			return true
		}
	}
	return false
}

// parseExporter reads the answer to query, asked at now over the time from on:
// the figures of each device. It is an error unless every device has samples of
// both series, none outside that time, and the newest of each young enough.
func (e exporterTarget) parseExporter(body []byte, from, now time.Time) (map[exporterDevice]exporterRead, error) {
	var answer struct {
		Status   string   `json:"status"`
		Error    string   `json:"error"`
		Warnings []string `json:"warnings"`
		Infos    []string `json:"infos"`
		Data     struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string   `json:"metric"`
				Values [][]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("the answer: %w", err)
	}
	switch {
	case answer.Status != "success":
		return nil, fmt.Errorf("the answer has the status %q: %s", answer.Status, answer.Error)
	case len(answer.Warnings)+len(answer.Infos) > 0:
		return nil, fmt.Errorf("the answer may be partial: %q %q", answer.Warnings, answer.Infos)
	case answer.Data.ResultType != "matrix":
		return nil, fmt.Errorf("the answer is a %q, want the samples", answer.Data.ResultType)
	case len(answer.Data.Result) == 0:
		return nil, errors.New("the exporter has no series of the device")
	}
	// By device and series. Two series of one device are one: a new exporter
	// pod, or a label of the pod that uses the device, gives another one.
	samples := map[exporterDevice]map[string]map[time.Time]float64{}
	for _, r := range answer.Data.Result {
		m := r.Metric
		d, name := exporterDevice{m["UUID"], m["GPU_I_ID"], strings.TrimPrefix(m["GPU_I_PROFILE"], "MIG ")}, m["__name__"]
		if m["namespace"] != e.namespace || d.uuid != e.uuid || d.profile != e.profile || (e.profile == "") != (d.instance == "") {
			return nil, fmt.Errorf("the answer names %+v of the namespace %q, not what was asked for", d, m["namespace"])
		}
		limit := 1.0
		switch name {
		case seriesUse:
		case seriesMemory:
			limit = float64(e.memory)
		default:
			return nil, fmt.Errorf("the answer has the series %q", name)
		}
		if samples[d] == nil {
			samples[d] = map[string]map[time.Time]float64{seriesUse: {}, seriesMemory: {}}
		}
		for _, v := range r.Values {
			at, value, err := exporterSample(v)
			if err != nil {
				return nil, fmt.Errorf("%s of %+v: %w", name, d, err)
			}
			if !(value >= 0 && value <= limit) { // so also NaN
				return nil, fmt.Errorf("%s of %+v is %v at %s, want from 0 to %v", name, d, value, at, limit)
			}
			if at.Before(from) || at.After(now) { // the query asks for none
				return nil, fmt.Errorf("%s of %+v has a sample of %s, outside %s to %s", name, d, at, from, now)
			}
			if old, twice := samples[d][name][at]; twice && old != value {
				return nil, fmt.Errorf("%s of %+v is %v and %v at %s", name, d, old, value, at)
			}
			samples[d][name][at] = value
		}
	}
	out := map[exporterDevice]exporterRead{}
	for d, of := range samples {
		if len(of[seriesUse]) == 0 || len(of[seriesMemory]) == 0 {
			return nil, fmt.Errorf("%+v has %d samples of use and %d of memory since %s, want both", d, len(of[seriesUse]), len(of[seriesMemory]), from)
		}
		r := exporterRead{samples: len(of[seriesUse]), use: map[time.Time]float64{}}
		for at, ratio := range of[seriesUse] {
			r.use[at] = 100 * ratio
		}
		r.percent = 100 * slices.Max(slices.Collect(maps.Values(of[seriesUse])))
		r.bytes = int64(slices.Max(slices.Collect(maps.Values(of[seriesMemory]))))
		for _, name := range []string{seriesUse, seriesMemory} {
			times := slices.SortedFunc(maps.Keys(of[name]), time.Time.Compare)
			first, last := times[0], times[len(times)-1]
			if last.Before(now.Add(-sampleOld)) {
				return nil, fmt.Errorf("the last %s of %+v is of %s, and it is %s: the exporter does not read the device any more", name, d, last, now)
			}
			if r.newest.IsZero() || last.Before(r.newest) {
				r.newest = last
			}
			if first.After(r.oldest) {
				r.oldest = first
			}
		}
		if r.newest.Before(r.oldest) {
			return nil, fmt.Errorf("%+v has no time with both use and memory: %s", d, r)
		}
		out[d] = r
	}
	return out, nil
}

// exporterSample is one sample: [time, "value"].
func exporterSample(v []json.RawMessage) (time.Time, float64, error) {
	if len(v) != 2 {
		return time.Time{}, 0, fmt.Errorf("the sample %s has %d parts, want 2", v, len(v))
	}
	var at float64
	var text string
	if err := errors.Join(json.Unmarshal(v[0], &at), json.Unmarshal(v[1], &text)); err != nil {
		return time.Time{}, 0, fmt.Errorf("the sample %s: %w", v, err)
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("the sample %s: %w", v, err)
	}
	if !(at > 0 && at < 1e11) {
		return time.Time{}, 0, fmt.Errorf("the sample %s has no time", v)
	}
	return time.UnixMilli(int64(math.Round(at * 1000))).UTC(), value, nil
}

// thanosResult is the part of a Prometheus query answer the test reads.
type thanosResult struct {
	Status   string   `json:"status"`
	Warnings []string `json:"warnings"`
	Infos    []string `json:"infos"`
	Data     struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string   `json:"metric"`
			Value  []any               `json:"value"`
			Values [][]json.RawMessage `json:"values"` // of a range
		} `json:"result"`
	} `json:"data"`
}

// oneDevice are the figures when there is one device: two are never added up, and
// neither may stand for the other.
func oneDevice(read map[exporterDevice]exporterRead) (exporterRead, error) {
	if len(read) != 1 {
		return exporterRead{}, fmt.Errorf("%d devices match, want the one of the reservation: %v", len(read), read)
	}
	for _, r := range read {
		return r, nil
	}
	return exporterRead{}, nil
}

// busyAndQuiet is an error unless exactly one slice was in use and another one, of
// another instance, had none at one and the same moment. It does not say whose
// the quiet one is: the driver names no instance.
func busyAndQuiet(read map[exporterDevice]exporterRead) error {
	var busy []exporterDevice
	for d, r := range read {
		if r.percent >= usage.ActivePercent {
			busy = append(busy, d)
		}
	}
	if len(busy) == 1 {
		for d, r := range read {
			if d.instance != busy[0].instance && r.quietBeside(read[busy[0]]) {
				return nil
			}
		}
	}
	return fmt.Errorf("%d of %d slices in use, want one in use and another one not, at one time: %v", len(busy), len(read), read)
}
