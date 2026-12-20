package portal

import (
	"context"
	"html/template"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/portal/charts"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// The usage charts of My reservations (decision 38). The portal reads, with
// its own ServiceAccount, the GPUUsageHistory of each reservation the page
// already shows, so only where the user may list reservations
// (canListAssignments): one Get each, the first historyGetMax in page order,
// historyGetConcurrency at a time; never a list of histories, no cache. It
// draws them on the server (package charts): nothing needs a script.

const (
	// historyGetMax bounds the usage histories one page reads: 32 Gets of
	// about 18 KiB at most each, held for the request only.
	historyGetMax = 32
	// historyGetConcurrency is how many of them are read at once.
	historyGetConcurrency = 4
	// queryRange is My reservations' chart window, one of range24h (the
	// default) and range14d, page-wide.
	queryRange = "range"
	range24h   = "24h"
	range14d   = "14d"
	// chartStep is the slot of the 24-hour window: the fine step at its
	// longest, so a shorter configured step is rolled up to it.
	chartStep = v1alpha1.HistoryFineStep
	// historyWriteLag is how long after a slot closes the controller's
	// writer stores it (its historyWake).
	historyWriteLag = 30 * time.Second
	// maxActivityInterval is the controller's longest activity interval
	// (--activity-interval): a reservation that has held its GPU longer
	// without usage figures is measured by nobody.
	maxActivityInterval = 10 * time.Minute
)

// UsageCharts is what My reservations draws of a reservation's usage history.
type UsageCharts struct {
	// Range is the window shown, range24h or range14d; Asked tells that the
	// page was loaded with ?range=, from a window link: the History fold
	// that holds the charts is then open (review M2 of F9 PR 2).
	Range string
	Asked bool
	// Empty is said instead of the charts: no reading yet (with the time of
	// the first expected one), not measured, or not readable now.
	Empty string
	// The charts (Power only for whole cards, when the source gives it),
	// their figures as a table, and the figures beside them.
	Memory, Use, Power, Table template.HTML
	Figures                   []usageFigure
}

// usageFigure is a figure beside the charts: a label, a value and a note
// after it, or a time instead of the value.
type usageFigure struct {
	Label, Value, Note string
	At                 *time.Time
}

// chartRange is the window ?range= asks for, range24h without one; asked
// tells that one was given; ok is false for anything but one of the two
// values.
func chartRange(r *http.Request) (rng string, asked, ok bool) {
	v, has := r.URL.Query()[queryRange]
	if !has {
		return range24h, false, true
	}
	if len(v) == 1 && (v[0] == range24h || v[0] == range14d) {
		return v[0], true, true
	}
	return "", true, false
}

// refuseRange answers 400 for a window that is not one of the two.
func (s *Server) refuseRange(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusBadRequest, plain: "bad request: range is 24h or 14d", title: "Not a usage window",
		text: "The usage charts show the last 24 hours (range=24h) or the last 14 days (range=14d)."})
}

// historyReads draws the usage histories of one page.
type historyReads struct {
	s         *Server
	rng       string
	asked     bool // ?range= was given (UsageCharts.Asked)
	now       time.Time
	threshold time.Duration
	cat       *pools.Catalog
	// notMeasured tells that the cluster measures no usage (notMeasured).
	notMeasured bool
}

// historyRead is one reservation shown that holds a GPU, and the Get of its
// history.
type historyRead struct {
	a    *AssignmentView
	ga   *v1alpha1.GPUReservation
	hist v1alpha1.GPUUsageHistory
	err  error
}

// addCharts sets the charts and the sparkline of the reservations of views
// that hold a GPU (Reserved or Expired), the first historyGetMax in page
// order, from the reservations reads holds. params are the policy
// parameters (the idle threshold), nil when unread; asked tells that the
// page was loaded with ?range=.
func (s *Server) addCharts(ctx context.Context, views []NamespaceView, reads *namespaceReads, rng string, asked bool, params map[string]string, cat *pools.Catalog) {
	threshold, err := usage.ParseThreshold(params[usage.ParamIdleThreshold])
	if err != nil {
		threshold = usage.DefaultThreshold
	}
	h := historyReads{s: s, rng: rng, asked: asked, now: s.now(), threshold: threshold, cat: cat, notMeasured: notMeasured(reads, s.now())}
	var list []*historyRead
	skipped := 0
	for i := range views {
		held := reads.reservations[views[i].Name]
		byName := make(map[string]*v1alpha1.GPUReservation, len(held))
		for j := range held {
			byName[held[j].Name] = &held[j]
		}
		for j := range views[i].Assignments {
			ga := byName[views[i].Assignments[j].Name]
			switch {
			case ga == nil || (ga.Status.Phase != v1alpha1.PhaseReserved && ga.Status.Phase != v1alpha1.PhaseExpired):
			case len(list) == historyGetMax:
				skipped++
			default:
				list = append(list, &historyRead{a: &views[i].Assignments[j], ga: ga})
			}
		}
	}
	s.readHistories(ctx, list)
	for i, r := range list {
		h.add(i, r)
	}
	if skipped > 0 {
		s.log.Info("the page reads at most this many usage histories; the other reservations show no chart",
			"bound", historyGetMax, "skipped", skipped)
	}
}

// readHistories gets the history of each of list, historyGetConcurrency at
// a time; each Get ends with ctx, so every goroutine returns.
func (s *Server) readHistories(ctx context.Context, list []*historyRead) {
	sem := make(chan struct{}, historyGetConcurrency)
	var wg sync.WaitGroup
	for _, r := range list {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			r.err = s.kube.Get(ctx, client.ObjectKey{Namespace: r.ga.Namespace, Name: r.ga.Name}, &r.hist)
		})
	}
	wg.Wait()
}

// notMeasured tells that the cluster measures no usage: no reservation the
// page read carries usage figures or an Idle condition although one has
// held its GPU longer than the longest activity interval. A younger one is
// no evidence: the controller may not have polled it yet.
func notMeasured(reads *namespaceReads, now time.Time) bool {
	old := false
	for _, list := range reads.reservations {
		for i := range list {
			ga := &list[i]
			if ga.Status.Usage != nil || meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle) != nil {
				return false
			}
			c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
			if ga.Status.Phase == v1alpha1.PhaseReserved && c != nil && c.Status == metav1.ConditionTrue &&
				now.Sub(c.LastTransitionTime.Time) > maxActivityInterval {
				old = true
			}
		}
	}
	return old
}

// add draws the history r read, the i-th of the page.
func (h *historyReads) add(i int, r *historyRead) {
	spec := &r.hist.Spec
	switch {
	case apierrors.IsNotFound(r.err):
		spec = nil
	case r.err != nil:
		h.s.log.Warn("reading a usage history failed; its charts are not shown", "namespace", r.ga.Namespace, "error", r.err)
		r.a.Charts = &UsageCharts{Range: h.rng, Asked: h.asked, Empty: "The usage history cannot be read now."}
		return
	case spec.Reservation == nil || spec.Reservation.UID != r.ga.UID:
		// An earlier reservation's of the same name, not yet collected.
		spec = nil
	}
	r.a.Charts, r.a.Spark = h.draw(i, r.a, r.ga, spec)
}

// draw is the charts of the history spec of ga (nil: none yet) for the
// page's window, the i-th of the page, and the sparkline of the use of the
// last 24 hours (none without a reading in them).
func (h *historyReads) draw(i int, a *AssignmentView, ga *v1alpha1.GPUReservation, spec *v1alpha1.GPUUsageHistorySpec) (*UsageCharts, template.HTML) {
	c := &UsageCharts{Range: h.rng, Asked: h.asked}
	if spec == nil {
		c.Empty = h.empty(ga, nil)
		return c, ""
	}
	last, hourlyBefore := lastDay(spec, h.now)
	var spark template.HTML
	if last != nil {
		spark = charts.Sparkline(last.UtilizationPercent, 100)
	}
	window, series, words := 24*time.Hour, last, "last 24 hours"
	if h.rng == range14d {
		window, series, words = 14*day, spec.Coarse, "last 14 days"
	}
	from := h.now.Add(-window)
	if series == nil || !hasReading(series, from, h.now) {
		c.Empty = h.empty(ga, spec)
		if hasAnyReading(spec) {
			c.Empty = "No measurement in the " + words + "."
		}
		return c, spark
	}
	step := time.Duration(series.StepSeconds) * time.Second
	start := series.End.Add(-time.Duration(len(series.MemoryMiB)-1) * step)
	data := func(v []int32) charts.Series { return charts.Series{Start: start, Step: step, Values: v} }
	cms, to := h.marks(a, window)
	marks := make([]charts.Mark, len(cms))
	for j, m := range cms {
		marks[j] = m.Mark
	}
	reservedGB, reserved := h.reserved(ga)
	who := ga.Namespace + "/" + ga.Name
	id := "usage-" + strconv.Itoa(i+1)

	mem := charts.Line{ID: id + "-mem", Caption: "GPU memory used, GB, " + words + " (UTC)", Title: "GPU memory used by " + who,
		Name: "GPU memory used", Unit: "GB", Scale: 1024, Top: reservedGB, From: from, To: to, Now: h.now,
		Data: data(series.MemoryMiB), Marks: marks}
	if reserved != "" {
		mem.Title += ", against its reserved " + reserved
		mem.Rules = []charts.Rule{{Value: reservedGB, Label: "Reserved " + reserved}}
	}
	use := charts.Line{ID: id + "-use", Caption: "GPU use, %, " + words + " (UTC)", Title: "GPU use of " + who,
		Name: "GPU use", Unit: "%", Top: 100, From: from, To: to, Now: h.now, Data: data(series.UtilizationPercent), Marks: marks,
		Rules: []charts.Rule{{Value: usage.ActivePercent, Label: "Below 1 % counts as no activity"}}}
	c.Memory, c.Use = mem.HTML(), use.HTML()
	cols := []charts.Column{
		{Name: "GPU memory used", Unit: "GB", Scale: 1024, Values: series.MemoryMiB},
		{Name: "GPU use", Unit: "%", Values: series.UtilizationPercent},
	}
	// Watts only where the source gives them (whole cards), never estimated.
	if readingIn(series.PowerWatts, start, step, from, h.now) {
		power := charts.Line{ID: id + "-power", Caption: "GPU power draw, W, " + words + " (UTC)", Title: "GPU power draw of " + who,
			Name: "GPU power draw", Unit: "W", From: from, To: to, Now: h.now, Data: data(series.PowerWatts), Marks: marks}
		c.Power = power.HTML()
		cols = append(cols, charts.Column{Name: "GPU power draw", Unit: "W", Values: series.PowerWatts})
	}
	note := "One row per span of equal readings, in slots of " + spanText(step)
	if h.rng == range24h && !hourlyBefore.IsZero() {
		note += " (hourly figures before " + hourlyBefore.UTC().Format(timeFormat) + ")"
	}
	note += "; – is no reading."
	for _, m := range cms {
		note += " " + m.word + " at " + m.At.UTC().Format(timeFormat) + "."
	}
	c.Table = charts.Table{Start: start, Step: step, From: from, To: to, Columns: cols, Time: localTime, Note: withLocalTimes(note)}.HTML()
	c.Figures = usageFigures(ga.Status.Usage, reserved)
	return c, spark
}

// seriesStart is the start of a series' first slot, and its step.
func seriesStart(s *v1alpha1.UsageSeries) (time.Time, time.Duration) {
	step := time.Duration(s.StepSeconds) * time.Second
	return s.End.Add(-time.Duration(len(s.MemoryMiB)-1) * step), step
}

// readingIn tells whether values (slot i at start + i*step) hold a reading
// in a slot that overlaps [from, to): the chart's own rule.
func readingIn(values []int32, start time.Time, step time.Duration, from, to time.Time) bool {
	for i, v := range values {
		at := start.Add(time.Duration(i) * step)
		if v != v1alpha1.NoReading && at.Add(step).After(from) && at.Before(to) {
			return true
		}
	}
	return false
}

// hasReading tells whether series has a memory or use reading in a slot
// that overlaps [from, to).
func hasReading(series *v1alpha1.UsageSeries, from, to time.Time) bool {
	start, step := seriesStart(series)
	return readingIn(series.MemoryMiB, start, step, from, to) || readingIn(series.UtilizationPercent, start, step, from, to)
}

// hasAnyReading tells whether a history holds any reading at all.
func hasAnyReading(spec *v1alpha1.GPUUsageHistorySpec) bool {
	for _, s := range []*v1alpha1.UsageSeries{spec.Fine, spec.Coarse} {
		if s == nil {
			continue
		}
		for _, v := range slices.Concat(s.MemoryMiB, s.UtilizationPercent) {
			if v != v1alpha1.NoReading {
				return true
			}
		}
	}
	return false
}

// lastDay is the last 24 hours of a history as slots of chartStep, those
// that start in [now-24h, now): from the fine ring where it reaches, rolled
// up to chartStep when its step is shorter (memory and a card's temperature
// the highest, use and power the mean of the readings, a card's state bits
// combined), and from the hourly ring before the fine
// ring's first slot (each hour over its slots). hourlyBefore is that first
// slot when an hourly figure is used, else zero. Nil without either ring.
func lastDay(spec *v1alpha1.GPUUsageHistorySpec, now time.Time) (*v1alpha1.UsageSeries, time.Time) {
	if spec.Fine == nil && spec.Coarse == nil {
		return nil, time.Time{}
	}
	first := now.Add(-24 * time.Hour)
	if t := first.Truncate(chartStep); t.Before(first) {
		first = t.Add(chartStep)
	}
	n := int((now.Sub(first) + chartStep - 1) / chartStep)
	out := &v1alpha1.UsageSeries{StepSeconds: int32(chartStep / time.Second), End: metav1.NewTime(first.Add(time.Duration(n-1) * chartStep)),
		MemoryMiB: noReadings(n), UtilizationPercent: noReadings(n)}
	power := (spec.Fine != nil && spec.Fine.PowerWatts != nil) || (spec.Coarse != nil && spec.Coarse.PowerWatts != nil)
	if power {
		out.PowerWatts = noReadings(n)
	}
	has := func(f func(*v1alpha1.UsageSeries) []int32) bool {
		return (spec.Fine != nil && f(spec.Fine) != nil) || (spec.Coarse != nil && f(spec.Coarse) != nil)
	}
	temp := has(func(s *v1alpha1.UsageSeries) []int32 { return s.TemperatureCelsius })
	state := has(func(s *v1alpha1.UsageSeries) []int32 { return s.State })
	if temp {
		out.TemperatureCelsius = noReadings(n)
	}
	if state {
		out.State = noReadings(n)
	}
	// highest keeps the highest reading; bits combines the state bits.
	highest := func(v []int32, k int, x int32) { v[k] = max(v[k], x) }
	bits := func(v []int32, k int, x int32) {
		if x != v1alpha1.NoReading {
			v[k] = max(v[k], 0) | x
		}
	}
	type sums struct{ util, power, nUtil, nPower int64 }
	acc := make([]sums, n)
	fineFirst := now
	if f := spec.Fine; f != nil && len(f.MemoryMiB) > 0 {
		start, step := seriesStart(f)
		fineFirst = start
		for j := range f.MemoryMiB {
			at := start.Add(time.Duration(j) * step)
			if at.Before(first) || !at.Before(now) {
				continue
			}
			k := int(at.Sub(first) / chartStep)
			out.MemoryMiB[k] = max(out.MemoryMiB[k], f.MemoryMiB[j])
			if j < len(f.UtilizationPercent) && f.UtilizationPercent[j] != v1alpha1.NoReading {
				acc[k].util += int64(f.UtilizationPercent[j])
				acc[k].nUtil++
			}
			if j < len(f.PowerWatts) && f.PowerWatts[j] != v1alpha1.NoReading {
				acc[k].power += int64(f.PowerWatts[j])
				acc[k].nPower++
			}
			if temp && j < len(f.TemperatureCelsius) {
				highest(out.TemperatureCelsius, k, f.TemperatureCelsius[j])
			}
			if state && j < len(f.State) {
				bits(out.State, k, f.State[j])
			}
		}
	}
	mean := func(sum, n int64) int32 { return int32(math.Round(float64(sum) / float64(n))) }
	var hourlyBefore time.Time
	for k := range n {
		if acc[k].nUtil > 0 {
			out.UtilizationPercent[k] = mean(acc[k].util, acc[k].nUtil)
		}
		if acc[k].nPower > 0 {
			out.PowerWatts[k] = mean(acc[k].power, acc[k].nPower)
		}
		at := first.Add(time.Duration(k) * chartStep)
		c := spec.Coarse
		if c == nil || !at.Before(fineFirst) || out.MemoryMiB[k] != v1alpha1.NoReading || out.UtilizationPercent[k] != v1alpha1.NoReading {
			continue
		}
		start, step := seriesStart(c)
		h := int(at.Truncate(time.Hour).Sub(start) / step)
		if h < 0 || h >= len(c.MemoryMiB) {
			continue
		}
		out.MemoryMiB[k] = c.MemoryMiB[h]
		if h < len(c.UtilizationPercent) {
			out.UtilizationPercent[k] = c.UtilizationPercent[h]
		}
		if power && h < len(c.PowerWatts) {
			out.PowerWatts[k] = c.PowerWatts[h]
		}
		if temp && h < len(c.TemperatureCelsius) {
			out.TemperatureCelsius[k] = c.TemperatureCelsius[h]
		}
		if state && h < len(c.State) {
			out.State[k] = c.State[h]
		}
		if out.MemoryMiB[k] != v1alpha1.NoReading || out.UtilizationPercent[k] != v1alpha1.NoReading {
			hourlyBefore = fineFirst
		}
	}
	return out, hourlyBefore
}

// noReadings is n slots without a reading.
func noReadings(n int) []int32 {
	out := make([]int32, n)
	for i := range out {
		out[i] = v1alpha1.NoReading
	}
	return out
}

// empty is the sentence of a reservation without any reading: "not
// measured" when the cluster measures no usage (notMeasured) and there is
// no history; else when the first reading is expected. Without a history
// object yet, within the longest fine step plus the writer's lag (the
// object is written at the first slot that closes with a reading); with
// one, at the close of the object's slot that holds the later of the
// Reserved time and now (hourly for the 14 days), plus the writer's lag, to
// the minute.
func (h *historyReads) empty(ga *v1alpha1.GPUReservation, spec *v1alpha1.GPUUsageHistorySpec) string {
	switch {
	case spec == nil && h.notMeasured:
		return "Usage is not measured on this cluster."
	case spec == nil && nothingToMeasure(ga):
		return noPodText
	case spec == nil && ga.Status.Usage != nil && ga.Status.Usage.LastActivity != nil:
		// Figures exist (the status) but no history object yet.
		return "No usage history yet."
	case spec == nil:
		// The first fine slot to close, then its write (the first hour for
		// the 14 days); once that time has passed, the promise is not
		// repeated (decision 42).
		wait := v1alpha1.HistoryFineStep + time.Minute
		if h.rng == range14d {
			wait = 2 * v1alpha1.HistoryCoarseStep
		}
		if h.now.Sub(reservedSince(ga)) > wait {
			return "Nothing has been measured yet; while usage cannot be measured, nothing is flagged or released."
		}
		return "No measurements yet. The first is expected within " + spanText(wait) + "."
	}
	step := v1alpha1.HistoryCoarseStep
	if h.rng == range24h {
		step = v1alpha1.HistoryFineStep
		if spec.Fine != nil && spec.Fine.StepSeconds > 0 {
			step = time.Duration(spec.Fine.StepSeconds) * time.Second
		}
	}
	from := h.now
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue && c.LastTransitionTime.After(from) {
		from = c.LastTransitionTime.Time
	}
	return firstExpected(from, step)
}

// firstExpected says when the first reading is expected: at the close of
// the slot of step that holds from, plus the writer's lag, to the minute.
func firstExpected(from time.Time, step time.Duration) string {
	at := from.Truncate(step).Add(step).Add(historyWriteLag)
	if t := at.Truncate(time.Minute); t.Before(at) {
		at = t.Add(time.Minute)
	}
	return "No measurements yet. The first is expected at " + at.UTC().Format(timeFormat) + "."
}

// reservedSince is when ga came to hold its GPU: the Reserved condition's
// last transition, else its creation.
func reservedSince(ga *v1alpha1.GPUReservation) time.Time {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue && !c.LastTransitionTime.IsZero() {
		return c.LastTransitionTime.Time
	}
	return ga.CreationTimestamp.Time
}

// noHistoryYet says when the first reading of a history not yet written
// is expected: within the longest fine step plus the writer's lag.
func noHistoryYet() string {
	return "No measurements yet. The first is expected within " + spanText(v1alpha1.HistoryFineStep+time.Minute) + "."
}

// chartMark is a mark of the charts and its word in the table's note.
type chartMark struct {
	charts.Mark
	word string
}

// marks are the marks of a's charts and the end of the window: "flagged
// idle" at idle-since plus the threshold, once reached (the threshold is a
// duration, so it is a time, not a level); the scheduled release while one
// is, else the end of a Timed reservation and the deletion of an expired
// one. A release, an end or a deletion ahead within a quarter of the window
// stretches the window to show it.
func (h *historyReads) marks(a *AssignmentView, window time.Duration) ([]chartMark, time.Time) {
	stamp := func(t time.Time) string {
		if window > 24*time.Hour {
			return t.UTC().Format("2 Jan, 15:04 UTC")
		}
		return t.UTC().Format("15:04 UTC")
	}
	var marks []chartMark
	u := a.Usage
	if u != nil && u.IdleSince != nil {
		if at := u.IdleSince.Add(h.threshold); !at.After(h.now) {
			marks = append(marks, chartMark{charts.Mark{At: at, Label: "Flagged idle " + stamp(at)}, "Flagged idle"})
		}
	}
	switch {
	case u != nil && u.ReleaseAt != nil:
		marks = append(marks, chartMark{charts.Mark{At: *u.ReleaseAt, Label: "Release " + stamp(*u.ReleaseAt), Release: true}, "Release for inactivity"})
	default:
		if a.ExpiresAt != nil {
			marks = append(marks, chartMark{charts.Mark{At: *a.ExpiresAt, Label: "Ends " + stamp(*a.ExpiresAt), Release: true}, "Ends"})
		}
		if a.Expired && a.DeleteAfter != nil {
			marks = append(marks, chartMark{charts.Mark{At: *a.DeleteAfter, Label: "Deleted " + stamp(*a.DeleteAfter), Release: true}, "Deleted"})
		}
	}
	to := h.now
	for _, m := range marks {
		if m.Release && m.At.After(h.now) && m.At.Sub(h.now) <= window/4 && m.At.Add(window/24).After(to) {
			to = m.At.Add(window / 24)
		}
	}
	return marks, to
}

// reserved is the memory a reservation holds, in GB and in words: its
// slice, or its whole cards times the pool's card memory as the driver
// publishes it (none when the cards differ or cannot be read).
func (h *historyReads) reserved(ga *v1alpha1.GPUReservation) (float64, string) {
	if ga.Spec.Memory != nil {
		return float64(ga.Spec.Memory.Value()) / (1 << 30), pools.MemoryLabel(*ga.Spec.Memory)
	}
	n, whole := ga.Spec.WholeCards()
	if !whole || h.cat == nil {
		return 0, ""
	}
	p, ok := h.cat.Pool(ga.Spec.Pool)
	if !ok || p.CardMemory.IsZero() {
		return 0, ""
	}
	total := p.CardMemory.DeepCopy()
	total.Mul(int64(n))
	cards := strconv.Itoa(int(n)) + " whole cards, "
	if n == 1 {
		cards = "1 whole card, "
	}
	return float64(total.Value()) / (1 << 30), cards + pools.MemoryLabel(total)
}

// usageFigures are the figures beside the charts, those the controller
// published since the reservation was reserved (never recomputed from the
// series): peak memory against the reserved size, peak and average GPU use,
// last activity.
func usageFigures(st *v1alpha1.GPUReservationUsage, reserved string) []usageFigure {
	if st == nil {
		return nil
	}
	const since = "since reserved"
	var f []usageFigure
	if st.PeakMemory != nil {
		note := since
		if reserved != "" {
			// Short beside the large figure; the use figures say since when.
			note = "of " + reserved
		}
		f = append(f, usageFigure{Label: "Peak memory", Value: pools.MemoryLabel(*st.PeakMemory), Note: note})
	}
	if st.PeakGPUPercent != nil {
		f = append(f, usageFigure{Label: "Peak GPU use", Value: strconv.Itoa(int(*st.PeakGPUPercent)) + " %", Note: since})
	}
	if st.AverageGPUPercent != nil {
		f = append(f, usageFigure{Label: "Average GPU use", Value: strconv.Itoa(int(*st.AverageGPUPercent)) + " %", Note: since})
	}
	return append(f, usageFigure{Label: "Last activity", Value: "none yet", At: utcTime(st.LastActivity)})
}
