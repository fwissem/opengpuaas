package portal

import (
	"context"
	"html/template"
	"net/http"
	"strconv"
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

// The usage charts of My namespaces (decision 38). The portal reads, with
// its own ServiceAccount, the GPUUsageHistory of each reservation the page
// already shows, so only where the user may list reservations
// (canListAssignments): one Get each, in page order, at most historyGetMax
// per page; never a list of histories, no cache. It draws them on the
// server (package charts): nothing needs a script.

const (
	// historyGetMax bounds the usage histories one page reads: 32 Gets of
	// about 18 KiB at most each, held for the request only.
	historyGetMax = 32
	// queryRange is My namespaces' chart window, one of range24h (the
	// default) and range14d, page-wide.
	queryRange = "range"
	range24h   = "24h"
	range14d   = "14d"
	// activityInterval is the controller's default activity interval: a
	// slot's reading is written at most this long after the slot closes.
	activityInterval = time.Minute
)

// UsageCharts is what My namespaces draws of a reservation's usage history.
type UsageCharts struct {
	// Range is the window shown, range24h or range14d.
	Range string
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

// chartRange is the window ?range= asks for, range24h without one; ok is
// false for anything but one of the two values.
func chartRange(r *http.Request) (string, bool) {
	v, has := r.URL.Query()[queryRange]
	if !has {
		return range24h, true
	}
	if len(v) == 1 && (v[0] == range24h || v[0] == range14d) {
		return v[0], true
	}
	return "", false
}

// refuseRange answers 400 for a window that is not one of the two.
func (s *Server) refuseRange(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusBadRequest, plain: "bad request: range is 24h or 14d", title: "Not a usage window",
		text: "The usage charts show the last 24 hours (range=24h) or the last 14 days (range=14d)."})
}

// historyReads reads and draws the usage histories of one page.
type historyReads struct {
	s         *Server
	ctx       context.Context
	rng       string
	now       time.Time
	threshold time.Duration
	cat       *pools.Catalog
	// gets counts the Gets made, skipped the rows past historyGetMax.
	gets, skipped int
}

// addCharts sets the charts and the sparkline of the reservations of views
// that hold a GPU, in page order, from the reservations reads holds. params
// are the policy parameters (the idle threshold), nil when unread.
func (s *Server) addCharts(ctx context.Context, views []NamespaceView, reads *namespaceReads, rng string, params map[string]string, cat *pools.Catalog) {
	threshold, err := usage.ParseThreshold(params[usage.ParamIdleThreshold])
	if err != nil {
		threshold = usage.DefaultThreshold
	}
	h := historyReads{s: s, ctx: ctx, rng: rng, now: s.now(), threshold: threshold, cat: cat}
	for i := range views {
		list := reads.reservations[views[i].Name]
		byName := make(map[string]*v1alpha1.GPUReservation, len(list))
		for j := range list {
			byName[list[j].Name] = &list[j]
		}
		for j := range views[i].Assignments {
			a := &views[i].Assignments[j]
			if ga := byName[a.Name]; ga != nil {
				h.add(a, ga)
			}
		}
	}
	if h.skipped > 0 {
		s.log.Info("the page reads at most this many usage histories; the other reservations show no chart",
			"bound", historyGetMax, "skipped", h.skipped)
	}
}

// add reads the history of ga, a reservation that holds a GPU (Reserved or
// Expired), and draws it on a.
func (h *historyReads) add(a *AssignmentView, ga *v1alpha1.GPUReservation) {
	if ga.Status.Phase != v1alpha1.PhaseReserved && ga.Status.Phase != v1alpha1.PhaseExpired {
		return
	}
	if h.gets == historyGetMax {
		h.skipped++
		return
	}
	h.gets++
	var hist v1alpha1.GPUUsageHistory
	err := h.s.kube.Get(h.ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ga.Name}, &hist)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		h.s.log.Warn("reading a usage history failed; its charts are not shown", "namespace", ga.Namespace, "error", err)
		a.Charts = &UsageCharts{Range: h.rng, Empty: "The usage history cannot be read now."}
		return
	case hist.Spec.Reservation == nil || hist.Spec.Reservation.UID != ga.UID:
		// An earlier reservation's of the same name, not yet collected.
		hist = v1alpha1.GPUUsageHistory{}
	}
	a.Charts, a.Spark = h.draw(a, ga, &hist.Spec)
}

// draw is the charts of the history spec of ga for the page's window, and
// the sparkline of the fine series' use.
func (h *historyReads) draw(a *AssignmentView, ga *v1alpha1.GPUReservation, spec *v1alpha1.GPUUsageHistorySpec) (*UsageCharts, template.HTML) {
	c := &UsageCharts{Range: h.rng}
	var spark template.HTML
	if spec.Fine != nil {
		spark = charts.Sparkline(spec.Fine.UtilizationPercent, 100)
	}
	window, series, words := 24*time.Hour, spec.Fine, "last 24 hours"
	if h.rng == range14d {
		window, series, words = 14*day, spec.Coarse, "last 14 days"
	}
	from := h.now.Add(-window)
	if series == nil || !hasReading(series, from, h.now) {
		c.Empty = h.empty(a, ga, spec, window)
		return c, spark
	}
	step := time.Duration(series.StepSeconds) * time.Second
	start := series.End.Add(-time.Duration(len(series.MemoryMiB)-1) * step)
	data := func(v []int32) charts.Series { return charts.Series{Start: start, Step: step, Values: v} }
	cms, to := h.marks(a, window)
	marks := make([]charts.Mark, len(cms))
	for i, m := range cms {
		marks[i] = m.Mark
	}
	reservedGB, reserved := h.reserved(ga)
	who := ga.Namespace + "/" + ga.Name
	id := "usage-" + strconv.Itoa(h.gets)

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
	if hasAny(series.PowerWatts) {
		power := charts.Line{ID: id + "-power", Caption: "GPU power draw, W, " + words + " (UTC)", Title: "GPU power draw of " + who,
			Name: "GPU power draw", Unit: "W", From: from, To: to, Now: h.now, Data: data(series.PowerWatts), Marks: marks}
		c.Power = power.HTML()
		cols = append(cols, charts.Column{Name: "GPU power draw", Unit: "W", Values: series.PowerWatts})
	}
	note := "One row per span of equal readings, a reading every " + stepText(step) + "; – is no reading."
	for _, m := range cms {
		note += " " + m.word + " at " + m.At.UTC().Format(timeFormat) + "."
	}
	c.Table = charts.Table{Start: start, Step: step, From: from, To: to, Columns: cols, Time: localTime, Note: withLocalTimes(note)}.HTML()
	c.Figures = usageFigures(ga.Status.Usage, reserved)
	return c, spark
}

// hasReading tells whether series has a reading in a slot that starts in
// [from, to).
func hasReading(series *v1alpha1.UsageSeries, from, to time.Time) bool {
	step := time.Duration(series.StepSeconds) * time.Second
	n := len(series.MemoryMiB)
	for i := range n {
		at := series.End.Add(-time.Duration(n-1-i) * step)
		if at.Before(from) || !at.Before(to) {
			continue
		}
		if series.MemoryMiB[i] != v1alpha1.NoReading || (i < len(series.UtilizationPercent) && series.UtilizationPercent[i] != v1alpha1.NoReading) {
			return true
		}
	}
	return false
}

// hasAny tells whether values hold a reading.
func hasAny(values []int32) bool {
	for _, v := range values {
		if v != v1alpha1.NoReading {
			return true
		}
	}
	return false
}

// empty is the sentence of a reservation without a reading in the window:
// not measured without an activity source (no usage published); else the
// time of the first expected reading, the close of the slot after the later
// of its Reserved time and now, plus the activity interval.
func (h *historyReads) empty(a *AssignmentView, ga *v1alpha1.GPUReservation, spec *v1alpha1.GPUUsageHistorySpec, window time.Duration) string {
	if a.Usage == nil {
		return "Usage is not measured on this cluster."
	}
	step := v1alpha1.HistoryFineStep
	switch {
	case window > 24*time.Hour:
		step = v1alpha1.HistoryCoarseStep
	case spec.Fine != nil && spec.Fine.StepSeconds > 0:
		step = time.Duration(spec.Fine.StepSeconds) * time.Second
	}
	from := h.now
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue && c.LastTransitionTime.After(from) {
		from = c.LastTransitionTime.Time
	}
	next := from.Truncate(step)
	if next.Before(from) {
		next = next.Add(step)
	}
	return "No measurements yet. The first is expected at " + next.Add(activityInterval).UTC().Format(timeFormat) + "."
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

// stepText is a sample period in words: "5 min", "1 h", "30 s".
func stepText(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + " h"
	case d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + " min"
	}
	return strconv.Itoa(int(d/time.Second)) + " s"
}
