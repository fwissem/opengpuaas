// Package usage measures what reservations do with their GPUs: it reads
// GPU activity and memory from a monitoring source (Source), joins them to
// the reservation's devices (DevicesOf), keeps a reservation's figures over
// its life (Figures.Fold), tells whether it is idle (Figures.State) and
// proposes a smaller size that would fit (Figures.Suggest).
//
// The derivations are pure: no API call, no clock of their own. The rule the
// whole package keeps is that a missing reading means unknown, never idle,
// and that a gap in the readings restarts the idle clock.
package usage

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Device is a GPU as the monitoring names it: the card's UUID and, for a
// slice of a card (a MIG instance), the GPU instance id ("" for a whole card).
type Device struct {
	UUID     string
	Instance string
}

// Reading is what one device did during a window ending at At.
type Reading struct {
	At time.Time
	// PeakPercent is the highest activity in the window, 0 to 100.
	PeakPercent float64
	// AvgPercent is the mean activity over the window, 0 to 100.
	AvgPercent float64
	// PeakMemory is the highest framebuffer use in the window, in bytes.
	PeakMemory int64
	// PowerWatts is the card's mean power draw over the window and
	// TemperatureC its highest temperature; NaN when the source has none (0
	// is a real reading, so a Reading built by hand must set NaN). They are
	// the card's, carried by every reading of the card, a slice's included:
	// the consumer decides (decision 38: never shown for a slice). Fold
	// ignores both.
	PowerWatts, TemperatureC float64
	// XidCode is the card's last Xid code and ECCUncorrected its lifetime
	// counter of uncorrected ECC errors, both as the source gives them at At;
	// NaN when it gives none. The card's, as PowerWatts; Fold ignores both.
	XidCode, ECCUncorrected float64
	// Profiles are the MIG profiles the source names for a GPU instance in
	// the window, as the driver writes them (1g.10gb): one, or more after a
	// re-cut reused the id; none for a whole card. MatchProfiles reads them.
	Profiles []string
}

// HasActivity tells whether the reading holds the device's activity. One
// without it carries a card's errors alone: the device's use is unknown.
func (r Reading) HasActivity() bool { return finite(r.PeakPercent) && finite(r.AvgPercent) }

// Source reads the monitoring once for every device it knows. It takes no
// device list and no text from users: what it reads is fixed by
// configuration, and the caller joins the result (Lookup). A device absent
// from the result is unknown, not idle; a reading under the zero Device
// stands for every device not listed. An error means the whole source is
// unavailable for this window.
type Source interface {
	Read(ctx context.Context, window time.Duration) (map[Device]Reading, error)
}

// The DCGM series both sources read, with the labels that name a device.
// dcgm-exporter 4.9 (GPU Operator 26.7.3) renamed two of them; both names
// are read, the newer one first for a device that has both (decision 59).
const (
	// metricEngineRatio (4.9) and metricEngineActive (before) are the
	// graphics engine activity, a 0-1 ratio, per GPU instance on MIG.
	metricEngineRatio  = "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"
	metricEngineActive = "DCGM_FI_PROF_GR_ENGINE_ACTIVE"
	// metricGPUUtil is the GPU utilisation in percent, per whole GPU.
	metricGPUUtil = "DCGM_FI_DEV_GPU_UTIL"
	// metricFBUsedBytes (4.9) is the framebuffer used in bytes,
	// metricFBUsed (before) in MiB.
	metricFBUsedBytes = "DCGM_FI_DEV_FB_USED_BYTES"
	metricFBUsed      = "DCGM_FI_DEV_FB_USED"
	// metricPowerWatts (4.9, as the lab's exporters publish it on a MIG card:
	// S14, S14c) and metricPower (before) are the card's power draw in watts,
	// metricTempCelsius (4.9) and metricTemp (before) its temperature in
	// degrees Celsius: the same units under both names. Per card, not per
	// slice; absent on some cards.
	metricPowerWatts  = "DCGM_FI_DEV_BOARD_POWER_WATTS"
	metricPower       = "DCGM_FI_DEV_POWER_USAGE"
	metricTempCelsius = "DCGM_FI_DEV_GPU_TEMP_CELSIUS"
	metricTemp        = "DCGM_FI_DEV_GPU_TEMP"
	// metricXid (4.9) and metricXidOld (before) are the code of the last Xid
	// error, a gauge and no count, per compute instance on a MIG card. Until
	// an Xid occurs some exporters publish 0 (no error), others no series.
	// metricECC is the lifetime counter of
	// uncorrected (double-bit) ECC errors, one name in every release, per
	// card; the exporter's default list leaves it out.
	metricXid     = "DCGM_FI_DEV_XID_ERROR"
	metricXidOld  = "DCGM_FI_DEV_XID_ERRORS"
	metricECC     = "DCGM_FI_DEV_ECC_DBE_AGG_TOTAL"
	labelUUID     = "UUID"
	labelInstance = "GPU_I_ID"
	// labelProfile is a GPU instance's MIG profile, as "MIG 1g.10gb".
	labelProfile = "GPU_I_PROFILE"
	// labelSeries is no label of the exporter: the last query puts the name
	// of an error series in it.
	labelSeries = "series"
)

// profileOf is a GPU_I_PROFILE value as the driver writes the profile:
// "MIG 1g.10gb" is 1g.10gb.
func profileOf(label string) string { return strings.TrimPrefix(label, "MIG ") }

// ActivePercent is the peak activity in a window from which the GPU counts as
// used. Memory alone (a model loaded, no compute) is not activity.
const ActivePercent = 1.0

// MaxGapSlack bounds how much older than a window's start a reservation's
// last sample may be before the window counts as leaving a gap. The slack is
// half the window, which in steady running is the poll interval (polls cover
// the time since the previous one), and at most half the longest interval
// (10m): a long window, such as the backfill after a restart, gets no more.
const MaxGapSlack = 5 * time.Minute

// The idle threshold: the params key idleThreshold, read live.
const (
	ParamIdleThreshold = "idleThreshold"
	DefaultThreshold   = 4 * time.Hour
	MinThreshold       = time.Minute
	MaxThreshold       = 720 * time.Hour
)

// ParseThreshold reads the idleThreshold setting: empty is the default, else
// a Go duration from MinThreshold to MaxThreshold.
func ParseThreshold(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return DefaultThreshold, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < MinThreshold || d > MaxThreshold {
		return 0, fmt.Errorf("%s is %q, want a duration from %s to %s", ParamIdleThreshold, s, MinThreshold, MaxThreshold)
	}
	return d, nil
}

// Lookup returns the readings of a reservation's devices, in order. ok is
// false when there is no device or one of them has no reading, or one without
// activity (a card's errors alone): the reservation is then unknown.
func Lookup(m map[Device]Reading, devs []Device) ([]Reading, bool) {
	if len(devs) == 0 {
		return nil, false
	}
	out := make([]Reading, 0, len(devs))
	for _, d := range devs {
		r, ok := m[d]
		if !ok || !r.HasActivity() {
			r, ok = m[Device{}]
		}
		if !ok {
			return nil, false
		}
		out = append(out, r)
	}
	return out, true
}

// Figures are a reservation's usage over its life, as status.usage keeps
// them. Zero times mean none.
type Figures struct {
	PeakPercent, AvgPercent int32
	PeakMemory              int64
	// GPUSeconds is the activity-weighted time measured (mean percent times
	// the window, over 100); ObservedSeconds the time measured. The average
	// is GPUSeconds over ObservedSeconds.
	GPUSeconds, ObservedSeconds float64

	LastActivity time.Time
	// IdleSince is when the current stretch without activity began; zero
	// while the GPU is active.
	IdleSince time.Time
	// SampledAt is the end of the last window with readings.
	SampledAt time.Time
	// UnknownSince is when the readings stopped; zero while they come.
	UnknownSince time.Time
}

// Fold adds one poll, made at now over the window before it, to the figures
// of a reservation reserved since start. rs are the readings of its devices
// and ok tells whether every device had one (Lookup); with several devices
// (whole cards) the activity is the highest and the memory the sum. A missing
// reading sets UnknownSince and changes nothing else. The idle clock starts at
// the last activity, but never before the time covered by readings: on the
// first poll, after unknown readings, and after a gap (the last sample older
// than the window's start by more than half the window, at most MaxGapSlack),
// it restarts at the start of the window. So an outage, or a window capped shorter than the time since
// the last sample, delays idleness and never hastens it. A reading with a
// non-finite activity counts as missing; negative memory counts as none and
// the sum saturates. The time added is the window, cut to the time since the
// last sample and since the reservation's start, never negative.
func (f Figures) Fold(rs []Reading, ok bool, window time.Duration, now, start time.Time) Figures {
	for _, r := range rs {
		ok = ok && finite(r.PeakPercent) && finite(r.AvgPercent)
	}
	if !ok {
		if f.UnknownSince.IsZero() {
			f.UnknownSince = now
		}
		return f
	}
	from := now.Add(-window)
	slack := min(window/2, MaxGapSlack)
	restart := f.SampledAt.IsZero() || !f.UnknownSince.IsZero() || f.SampledAt.Before(from.Add(-slack))
	span := window
	if !f.SampledAt.IsZero() && f.SampledAt.After(from) {
		span = now.Sub(f.SampledAt)
	}
	if !start.IsZero() && start.After(now.Add(-span)) {
		span = now.Sub(start)
	}
	span = max(span, 0)

	var peak, avg float64
	var mem int64
	for _, r := range rs {
		peak, avg = max(peak, r.PeakPercent), max(avg, r.AvgPercent)
		if r.PeakMemory > 0 {
			mem = addSaturating(mem, r.PeakMemory)
		}
	}
	f.PeakPercent = max(f.PeakPercent, percent(peak))
	f.PeakMemory = max(f.PeakMemory, mem)
	f.ObservedSeconds += span.Seconds()
	f.GPUSeconds += min(max(avg, 0), 100) * span.Seconds() / 100
	if f.ObservedSeconds > 0 {
		f.AvgPercent = percent(100 * f.GPUSeconds / f.ObservedSeconds)
	}
	f.SampledAt, f.UnknownSince = now, time.Time{}

	if peak >= ActivePercent {
		f.LastActivity, f.IdleSince = now, time.Time{}
		return f
	}
	if f.IdleSince.IsZero() {
		f.IdleSince = latest(start, f.LastActivity)
	}
	if restart {
		f.IdleSince = latest(f.IdleSince, from)
	}
	return f
}

// State is the idle state of a reservation.
type State int

// The states. The zero State is unknown.
const (
	StateUnknown State = iota
	StateActive
	StateIdle
)

func (s State) String() string {
	switch s {
	case StateActive:
		return "active"
	case StateIdle:
		return "idle"
	}
	return "unknown"
}

// State tells whether the last reading found the reservation idle: no activity
// for at least threshold up to that reading, never for time that passed since.
// Unknown while the readings are missing, and before the first one.
func (f Figures) State(threshold time.Duration) State {
	switch {
	case !f.UnknownSince.IsZero() || f.SampledAt.IsZero():
		return StateUnknown
	case !f.IdleSince.IsZero() && f.SampledAt.Sub(f.IdleSince) >= threshold:
		return StateIdle
	}
	return StateActive
}

// Suggest is the right-sizing hint: the smallest of the pool's sizes that
// holds the peak memory, when it is smaller than the reserved size. sizes are
// the pool's published sizes (GPUPool status.sizes, read from the driver's
// ResourceSlices): no size is computed here. None before any activity, and
// none without a memory reading.
func (f Figures) Suggest(reserved resource.Quantity, sizes []resource.Quantity) (resource.Quantity, bool) {
	if f.LastActivity.IsZero() || f.PeakMemory <= 0 {
		return resource.Quantity{}, false
	}
	peak := resource.NewQuantity(f.PeakMemory, resource.BinarySI)
	var best *resource.Quantity
	for i := range sizes {
		s := &sizes[i]
		if s.Cmp(*peak) >= 0 && s.Cmp(reserved) < 0 && (best == nil || s.Cmp(*best) < 0) {
			best = s
		}
	}
	if best == nil {
		return resource.Quantity{}, false
	}
	return best.DeepCopy(), true
}

// percent rounds a percentage to an integer from 0 to 100; not a number is 0.
func percent(v float64) int32 {
	if !finite(v) {
		return 0
	}
	return int32(math.Round(min(max(v, 0), 100)))
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// addSaturating adds two non-negative int64 values, stopping at MaxInt64.
func addSaturating(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// toReadings builds the readings of both sources from their values per
// device: the peak and the mean activity in percent and the peak
// framebuffer used in MiB. A device has a reading when it has a UUID and
// both activity values, each a non-negative number (capped at 100); else it
// is unknown. Its memory is 0 when absent, as bytes, saturating. Power and
// temperature, and the Xid code and ECC counter of errs (by series name), are
// by card (the UUID, no instance): NaN when the card has none or the value is
// not a non-negative number. Its profiles are those of profiles, sorted. A
// card with an error value and no activity on it or its slices (a GPU fallen
// off the bus) has a reading of its errors alone (HasActivity is false).
func toReadings(peak, avg, fbMiB, power, temp map[Device]float64, errs map[string]map[Device]float64,
	profiles map[Device]map[string]bool, at time.Time) map[Device]Reading {
	cardErrors := func(card Device) (xid, ecc float64) {
		xid = cardValue(errs[metricXid], card)
		if math.IsNaN(xid) {
			xid = cardValue(errs[metricXidOld], card)
		}
		return xid, cardValue(errs[metricECC], card)
	}
	out := make(map[Device]Reading, len(peak))
	active := map[string]bool{} // the cards with a reading
	for d, p := range peak {
		a, ok := avg[d]
		if !ok || d.UUID == "" || !finite(p) || !finite(a) || p < 0 || a < 0 {
			continue
		}
		card := Device{UUID: d.UUID}
		active[d.UUID] = true
		xid, ecc := cardErrors(card)
		out[d] = Reading{At: at, PeakPercent: min(p, 100), AvgPercent: min(a, 100), PeakMemory: BytesOfMiB(fbMiB[d]),
			PowerWatts: cardValue(power, card), TemperatureC: cardValue(temp, card),
			XidCode: xid, ECCUncorrected: ecc,
			Profiles: slices.Sorted(maps.Keys(profiles[d]))}
	}
	for _, name := range []string{metricXid, metricXidOld, metricECC} {
		for d := range errs[name] {
			card := Device{UUID: d.UUID}
			xid, ecc := cardErrors(card)
			if active[d.UUID] || math.IsNaN(xid) && math.IsNaN(ecc) {
				continue
			}
			nan := math.NaN()
			out[card] = Reading{At: at, PeakPercent: nan, AvgPercent: nan, PowerWatts: nan, TemperatureC: nan,
				XidCode: xid, ECCUncorrected: ecc}
		}
	}
	return out
}

// addProfile records a GPU instance's profile label, if any.
func addProfile(profiles map[Device]map[string]bool, d Device, label string) {
	if label == "" || d.Instance == "" {
		return
	}
	if profiles[d] == nil {
		profiles[d] = map[string]bool{}
	}
	profiles[d][profileOf(label)] = true
}

// cardValue is a card's non-negative value, else NaN.
func cardValue(m map[Device]float64, card Device) float64 {
	if v, ok := m[card]; ok && finite(v) && v >= 0 {
		return v
	}
	return math.NaN()
}

// BytesOfMiB converts a MiB figure to bytes: 0 for a negative or non-finite
// value, MaxInt64 above what int64 holds.
func BytesOfMiB(mib float64) int64 {
	b := mib * (1 << 20)
	switch {
	case !finite(b) && b > 0, b >= math.MaxInt64:
		return math.MaxInt64
	case !finite(b) || b <= 0:
		return 0
	}
	return int64(b)
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
