package portal

import (
	"cmp"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// The GPU use of a reservation (design step 8, section 4). The portal reads
// what the controller published on the reservation and the idle settings in
// the policy parameters; it measures nothing and reads no monitoring system.

// The states of UsageView, from the condition Idle.
const (
	usageActive  = "Active"
	usageIdle    = "Idle"
	usageUnknown = "Unknown"
)

// neverReleased is the note of an idle active Lifetime reservation.
const neverReleased = "Lifetime reservations are never released for inactivity."

// UsageView is the GPU use of a reservation as the controller published it
// (status.usage and the condition Idle).
type UsageView struct {
	// State is Active, Idle or Unknown (condition Idle); "" when the
	// controller published no Idle condition.
	State             string     `json:"state,omitempty"`
	PeakGPUPercent    *int32     `json:"peakGPUPercent,omitempty"`
	AverageGPUPercent *int32     `json:"averageGPUPercent,omitempty"`
	PeakMemory        string     `json:"peakMemory,omitempty"`
	SuggestedSize     string     `json:"suggestedSize,omitempty"`
	LastActivity      *time.Time `json:"lastActivity,omitempty"`
	IdleSince         *time.Time `json:"idleSince,omitempty"`
	UnknownSince      *time.Time `json:"unknownSince,omitempty"`
	// ReleaseAt is when the reservation is released for inactivity unless
	// its GPU is used; set only while that release is scheduled.
	ReleaseAt *time.Time `json:"releaseAt,omitempty"`

	// For My reservations (F9 wording: numbers in chips): Figures the chips
	// of the reserved size and the peak, Hint the line after them (a smaller
	// slice that would fit, or no GPU use yet), Use the chips of the GPU use;
	// Activity the last activity, the idle or unknown label (LabelClass its
	// colour), the release warning and the Lifetime note.
	Figures, Use      []string `json:"-"`
	Hint, Activity    string   `json:"-"`
	Label, LabelClass string   `json:"-"`
	Banner, ReleaseIn string   `json:"-"`
	Note              string   `json:"-"`
	// For the Admin table's Usage cell and detail panel: the state's words
	// ("Active", "Idle since", "Release at", "Unknown since", "Not
	// measured"), its time when it has one, its colour and a note.
	PeakOfReserved, UseShort, Ago    string     `json:"-"`
	StateWord, StateClass, StateNote string     `json:"-"`
	StateAt                          *time.Time `json:"-"`
	Suggested                        string     `json:"-"`
}

// noPodText is the one sentence of a reservation no pod uses yet.
const noPodText = "No pod uses this reservation yet, so there is nothing to measure."

// nothingToMeasure tells that no pod uses ga and nothing was ever measured
// on it (no activity, no peak): there is nothing to measure yet.
func nothingToMeasure(ga *v1alpha1.GPUReservation) bool {
	st := ga.Status.Usage
	return len(ga.Status.Consumers) == 0 && (st == nil || (st.LastActivity == nil && st.PeakMemory == nil))
}

// usageOf is the usage view of a, nil when the controller published neither
// figures nor an Idle condition (no activity source). v is the row built so
// far: an expired row, or one being released, gets no release warning.
func usageOf(a *v1alpha1.GPUReservation, v *AssignmentView, now time.Time) *UsageView {
	st := a.Status.Usage
	idle := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionIdle)
	if st == nil && idle == nil {
		return nil
	}
	if st == nil {
		st = &v1alpha1.GPUReservationUsage{}
	}
	u := &UsageView{
		PeakGPUPercent: st.PeakGPUPercent, AverageGPUPercent: st.AverageGPUPercent,
		LastActivity: utcTime(st.LastActivity), IdleSince: utcTime(st.IdleSince),
		UnknownSince: utcTime(st.UnknownSince), ReleaseAt: utcTime(st.ReleaseAt),
	}
	if st.PeakMemory != nil {
		u.PeakMemory = st.PeakMemory.String()
	}
	if st.SuggestedSize != nil {
		u.SuggestedSize = st.SuggestedSize.String()
	}
	if idle != nil {
		u.State = map[metav1.ConditionStatus]string{
			metav1.ConditionTrue: usageIdle, metav1.ConditionFalse: usageActive, metav1.ConditionUnknown: usageUnknown,
		}[idle.Status]
	}
	u.figures(a, st)
	u.state(reservation.LifetimeActive(a), v.Expired || v.Deleting, now)
	// Unknown with nothing ever measured is not an unknown usage (decision
	// 42): no chip; the charts' empty sentence says what is known. The Admin
	// cell says whether a pod runs.
	if u.State == usageUnknown && u.LastActivity == nil && u.PeakMemory == "" {
		u.Label, u.StateAt = "", nil
		u.StateWord, u.StateNote = "No figures yet", "nothing measured yet"
		if len(a.Status.Consumers) == 0 {
			u.StateWord, u.StateNote = "No pod yet", "nothing to measure"
		}
	}
	return u
}

// sourceDownText is the sentence of a reservation whose usage is unknown
// while no device of the cluster has a reading since t (decision 42). The
// portal cannot tell a failing source from one that returns no reading, so
// it says what it knows (round 5).
func sourceDownText(t time.Time) string {
	return "No usage reading since " + t.Format(timeFormat) + ". Nothing is released meanwhile."
}

// sayActivitySourceDown replaces, on every reservation of views whose usage
// became unknown, the "unknown since" chip with the reason when the
// activity source itself is unavailable, as every reservation of the
// cluster (the cached inventory's) shows it: activitySource's rule.
func sayActivitySourceDown(views []NamespaceView, every []v1alpha1.GPUReservation) {
	since, down := sourceDownSince(every)
	if !down {
		return
	}
	for i := range views {
		for j := range views[i].Assignments {
			a := &views[i].Assignments[j]
			if u := a.Usage; u != nil && u.State == usageUnknown && u.Label != "" {
				for k := range a.Timeline {
					if a.Timeline[k].Detail == u.Label {
						a.Timeline[k].Detail = ""
					}
				}
				u.Label, u.Note = "", sourceDownText(since)
			}
		}
	}
}

// figures writes the lines and columns of the figures: the reserved size
// and the peak, the hint (only for a slice, only after some activity: O9,
// O10), the GPU use and the last activity.
func (u *UsageView) figures(a *v1alpha1.GPUReservation, st *v1alpha1.GPUReservationUsage) {
	reserved := ""
	if a.Spec.Memory != nil {
		reserved = pools.MemoryLabel(*a.Spec.Memory)
	} else if n, whole := a.Spec.WholeCards(); whole {
		reserved = strconv.Itoa(int(n)) + " whole cards"
		if n == 1 {
			reserved = "1 whole card"
		}
	}
	active := !st.LastActivity.IsZero()
	hint := a.Spec.Memory != nil && active && st.SuggestedSize != nil
	// The peak shows whenever it is known: memory held without compute is
	// not activity (O3), so only the hint waits for activity (O9).
	u.Figures = []string{"Reserved " + reserved}
	if st.PeakMemory != nil {
		peak := pools.MemoryLabel(*st.PeakMemory)
		chip := "Peak " + peak
		u.PeakOfReserved = peak + " / " + reserved
		if a.Spec.Memory == nil {
			chip += " across the cards"
		}
		u.Figures = append(u.Figures, chip)
	}
	switch {
	case !active:
		u.Hint = "No GPU use yet."
	case hint:
		u.Hint = "A " + pools.MemoryLabel(*st.SuggestedSize) + " slice would fit."
	}
	if st.PeakGPUPercent != nil && st.AverageGPUPercent != nil {
		peak, avg := strconv.Itoa(int(*st.PeakGPUPercent)), strconv.Itoa(int(*st.AverageGPUPercent))
		u.Use = []string{"Peak use " + peak + " %", "Average use " + avg + " %"}
		u.UseShort = avg + " % / " + peak + " %"
	}
	switch {
	case a.Spec.Memory == nil:
		u.Suggested = "Whole cards: not resized"
	case !active && u.State == usageUnknown:
		u.Suggested = "unknown" // nothing measured: no claim of a hint (decision 42)
	case !active:
		u.Suggested = "No hint before any activity"
	case hint:
		u.Suggested = "A " + pools.MemoryLabel(*st.SuggestedSize) + " slice"
	default:
		u.Suggested = "Size fits"
	}
}

// state writes the label, the warning and the State column. An active
// Lifetime is never released (decision 25); every other reservation,
// a Lifetime request awaiting approval included (decision 28), shows the
// release the controller scheduled. ended tells an expired reservation or
// one being released, whose own banner says what happens.
func (u *UsageView) state(lifetime, ended bool, now time.Time) {
	switch {
	case u.LastActivity != nil:
		u.Ago = spanText(now.Sub(*u.LastActivity)) + " ago"
		u.Activity = "last activity " + u.Ago
	case u.State == usageUnknown:
		u.Ago = "unknown" // not "never": nothing is measured (decision 42)
	default:
		u.Ago = "never"
	}
	switch u.State {
	case usageActive:
		u.StateWord, u.StateClass = "Active", "label-green"
	case usageUnknown:
		since := ""
		if u.UnknownSince != nil {
			since = " since " + u.UnknownSince.Format(timeFormat)
		}
		// Grey: the plain label.
		u.Label = "Usage unknown" + since
		u.StateWord, u.StateAt = sinceWord("Unknown", u.UnknownSince), u.UnknownSince
	case usageIdle:
		idleFor := ""
		if u.IdleSince != nil {
			idleFor = " for " + spanText(now.Sub(*u.IdleSince))
		}
		u.Label, u.LabelClass = "Idle"+idleFor, "label-yellow"
		u.StateWord, u.StateAt, u.StateClass, u.StateNote = sinceWord("Idle", u.IdleSince), u.IdleSince, "label-yellow", u.Label
		if lifetime {
			u.Note, u.StateNote = neverReleased, u.Label+". Never released"
		}
	default:
		u.StateWord = "Not measured"
	}
	if u.ReleaseAt == nil || lifetime || ended {
		return
	}
	u.ReleaseIn = spanText(u.ReleaseAt.Sub(now))
	since := "No GPU use."
	if u.IdleSince != nil {
		since = "No GPU use since " + u.IdleSince.Format(timeFormat) + "."
	}
	// The time left is the chip "In <d>" after it (F9 wording M5).
	u.Banner = since + " Your reservation will be released at " + u.ReleaseAt.Format(timeFormat) + " unless a pod uses the GPU."
	u.StateNote = u.Label + ", in " + u.ReleaseIn
	u.StateWord, u.StateAt, u.StateClass = "Release at", u.ReleaseAt, "label-red"
}

// sinceWord is "<state> since", followed on the page by the time, or the
// state alone without one.
func sinceWord(state string, at *time.Time) string {
	if at == nil {
		return state
	}
	return state + " since"
}

// utcTime is t in UTC, nil when unset or zero (only a hand-written status
// has a zero time).
func utcTime(t *metav1.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// spanText writes a span as the usage lines and the charts do: "30 s",
// "35 min", "6 h", "3 d".
func spanText(d time.Duration) string {
	switch {
	case d < time.Second:
		return "less than 1 s"
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + " s"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + " min"
	case d < 2*day:
		return strconv.Itoa(int(d/time.Hour)) + " h"
	}
	return strconv.Itoa(int(d/day)) + " d"
}

// The sorts of the Admin table's usage columns (query parameter sort; a
// leading "-" reverses).
const (
	querySort     = "sort"
	sortPeak      = "peak"
	sortUse       = "use"
	sortActivity  = "activity"
	sortState     = "state"
	sortSuggested = "suggested"
)

// usageSortKey is the key of ga for the sort by column: ok is false for a
// reservation without that figure, which sorts last either way.
func usageSortKey(ga *v1alpha1.GPUReservation, column string) (key float64, ok bool) {
	u := ga.Status.Usage
	switch column {
	case sortState:
		return stateSortKey(ga)
	case sortPeak:
		if u == nil || u.PeakMemory == nil || ga.Spec.Memory == nil || ga.Spec.Memory.IsZero() {
			return 0, false
		}
		return float64(u.PeakMemory.Value()) / float64(ga.Spec.Memory.Value()), true
	case sortUse:
		if u == nil || u.AverageGPUPercent == nil {
			return 0, false
		}
		return float64(*u.AverageGPUPercent), true
	case sortActivity:
		if u == nil || u.LastActivity.IsZero() {
			return 0, false
		}
		return float64(u.LastActivity.Unix()), true
	case sortSuggested:
		if u == nil || u.SuggestedSize == nil || u.LastActivity.IsZero() || ga.Spec.Memory == nil {
			return 0, false
		}
		return float64(u.SuggestedSize.Value()), true
	}
	return 0, false
}

// stateSortKey orders Active, Idle (longest first), Release at (soonest
// first), Unknown: the rank, then a time within it.
func stateSortKey(ga *v1alpha1.GPUReservation) (float64, bool) {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle)
	if c == nil {
		return 0, false
	}
	const rank = 1e11 // above any Unix time in seconds
	u := ga.Status.Usage
	// As the row shows it: no release for an ended reservation.
	running := ga.DeletionTimestamp.IsZero() && ga.Status.Phase != v1alpha1.PhaseExpired
	switch {
	case c.Status == metav1.ConditionFalse:
		return 0, true
	case c.Status != metav1.ConditionTrue:
		return 3 * rank, true
	case u != nil && !u.ReleaseAt.IsZero() && running && !reservation.LifetimeActive(ga):
		return 2*rank + float64(u.ReleaseAt.Unix()), true
	case u != nil && !u.IdleSince.IsZero():
		return rank + float64(u.IdleSince.Unix()), true
	}
	return rank, true
}

// usageSorts are the sorts of the Admin table. Its Usage header sorts by
// peak (decision 33); the others are reached by their URL.
var usageSorts = []string{sortPeak, sortUse, sortActivity, sortState, sortSuggested}

// parseSort reads the sort parameter: the column and whether reversed.
func parseSort(s string) (column string, desc bool, err error) {
	column, desc = strings.CutPrefix(s, "-")
	for _, c := range usageSorts {
		if c == column {
			return column, desc, nil
		}
	}
	return "", false, errors.New("the sort is not a column")
}

// compareUsage orders a and b by column (reversed when desc); a reservation
// without the figure comes last, then the namespace and the name.
func compareUsage(a, b *v1alpha1.GPUReservation, column string, desc bool) int {
	ka, oka := usageSortKey(a, column)
	kb, okb := usageSortKey(b, column)
	by := 0
	switch {
	case oka && okb:
		by = cmp.Compare(ka, kb)
		if desc {
			by = -by
		}
	case oka != okb:
		by = map[bool]int{true: -1, false: 1}[oka]
	}
	return cmp.Or(by, strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
}

// SortURL is the link of a column header: the filters kept, the column's
// sort, reversed when the table is sorted by it already.
func (p *adminAssignmentsPage) SortURL(column string) string {
	q := url.Values{}
	if p.Namespace != "" {
		q.Set(queryNamespace, p.Namespace)
	}
	if p.Phase != "" {
		q.Set(queryPhase, p.Phase)
	}
	s := column
	if p.Sort == column {
		s = "-" + column
	}
	q.Set(querySort, s)
	return routeAdmin + "?" + q.Encode()
}

// SortState is the aria-sort of a column header: "" when not sorted by it.
func (p *adminAssignmentsPage) SortState(column string) string { return ariaSort(p.Sort, column) }

// ariaSort is the aria-sort of column for the sort parameter sort.
func ariaSort(sort, column string) string {
	switch sort {
	case column:
		return "ascending"
	case "-" + column:
		return "descending"
	}
	return ""
}

// idleSettingsView is the read-only idle block of the Settings page
// (decision 19): the settings in force, each with the command that changes
// it, and the activity source as the reservations show it.
type idleSettingsView struct {
	// Known is false when the policy parameters cannot be read; Problem
	// says which values are not valid.
	Known   bool
	Problem string
	// Threshold, Release and Delay are the lines; ThresholdPatch and
	// ReleasePatch their commands.
	Threshold, Release           string
	ReleaseOn                    bool
	ThresholdPatch, ReleasePatch string
	// Source is the activity source line, SourceClass its label colour.
	Source, SourceClass string
}

// idlePatch is the command that sets spec.idle to the JSON object fields.
func idlePatch(fields string) string {
	return `oc patch opengpuaas cluster --type merge -p '{"spec":{"idle":{` + fields + `}}}'`
}

// idleSettingsOf parses the idle settings of the policy parameters as the
// controller does: the defaults, each valid value, and the errors of the
// invalid ones (the controller keeps its last valid value, which the portal
// cannot see).
func idleSettingsOf(params map[string]string) (usage.Settings, []string) {
	s := usage.DefaultSettings()
	var errs []string
	if d, err := usage.ParseThreshold(params[usage.ParamIdleThreshold]); err != nil {
		errs = append(errs, err.Error())
	} else {
		s.Threshold = d
	}
	if on, err := usage.ParseRelease(params[usage.ParamIdleRelease]); err != nil {
		errs = append(errs, err.Error())
	} else {
		s.Release = on
	}
	if d, err := usage.ParseReleaseDelay(params[usage.ParamIdleReleaseDelay]); err != nil {
		errs = append(errs, err.Error())
	} else {
		s.ReleaseDelay = d
	}
	return s, errs
}

// expectedRelease says on an idle Timed row when its release is expected
// while the controller has not published the date (it does so a lead
// before, usage.Figures.Decide): idle since plus the delay (round 8).
func expectedRelease(a *AssignmentView, idle usage.Settings, known bool) {
	u := a.Usage
	if !known || !idle.Release || a.Lifetime || a.Expired || a.Deleting || u == nil || u.State != usageIdle || u.ReleaseAt != nil || u.IdleSince == nil || u.Note != "" {
		return
	}
	u.Note = "Release expected at " + u.IdleSince.Add(idle.Delay()).Format(timeFormat) + " unless the GPU is used."
}

// idleSettings reads the idle settings from the policy parameters as the
// controller does; an invalid value is reported (the controller keeps its
// last valid one, which the portal cannot see) and its line shows the
// default.
func idleSettings(params map[string]string, reservations []v1alpha1.GPUReservation) idleSettingsView {
	v := idleSettingsView{Known: params != nil}
	v.Source, v.SourceClass = activitySource(reservations)
	if !v.Known {
		return v
	}
	s, errs := idleSettingsOf(params)
	if len(errs) > 0 {
		v.Problem = strings.Join(errs, "; ") + ": the controller keeps its last valid value; the lines below show the default for it."
	}
	v.Threshold = "Idle after " + formatDuration(s.Threshold) + " without GPU activity"
	v.ThresholdPatch = idlePatch(`"threshold":"` + formatDuration(s.Threshold) + `"`)
	v.ReleaseOn = s.Release
	v.Release = "Automatic release of idle Timed reservations: Off"
	if s.Release {
		v.Release = "Automatic release of idle Timed reservations: On, after " + formatDuration(s.Delay()) +
			", warning " + formatDuration(s.Lead()) + " before"
	}
	// The values in force, as the threshold's command (round 6): a reader
	// edits them, the portal proposes no toggle.
	v.ReleasePatch = idlePatch(`"release":"` + usage.FormatRelease(s.Release) + `","releaseDelay":"` + formatDuration(s.ReleaseDelay) + `"`)
	return v
}

// activitySource judges the controller's activity source from what it
// published on the reservations that hold a GPU: the source itself (its
// kind, address and interval) is a controller flag the portal cannot read.
// None when they carry no Idle condition; unavailable when every one that
// does is Unknown, since the earliest of their unknownSince.
func activitySource(list []v1alpha1.GPUReservation) (text, class string) {
	holding, measured, unknown, since := sourceCounts(list)
	switch {
	case holding == 0:
		return "Not known yet: no reservation holds a GPU, so the controller has published no usage", ""
	case measured == 0:
		return "None: nothing is measured, so nothing is flagged or released", ""
	case unknown == measured:
		// Every reading stopped: a failing source or one without a series
		// for any device look the same from here (round 5).
		at := ""
		if !since.IsZero() {
			at = " since " + since.Format(timeFormat) + " (the oldest reservation without one)"
		}
		return "Configured on the controller; no device has had a reading" + at, "label-red"
	}
	return "Configured on the controller: available", "label-green"
}

// sourceCounts are activitySource's counts over list: the reservations
// holding a GPU, those with an Idle condition, those Unknown, and the
// earliest unknownSince of the Unknown ones.
func sourceCounts(list []v1alpha1.GPUReservation) (holding, measured, unknown int, since time.Time) {
	for i := range list {
		ga := &list[i]
		if ga.Status.Phase != v1alpha1.PhaseReserved {
			continue
		}
		holding++
		c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle)
		if c == nil {
			continue
		}
		measured++
		if c.Status != metav1.ConditionUnknown {
			continue
		}
		unknown++
		if u := ga.Status.Usage; u != nil && u.UnknownSince != nil && (since.IsZero() || u.UnknownSince.Time.Before(since)) {
			since = u.UnknownSince.UTC()
		}
	}
	return holding, measured, unknown, since
}

// sourceDownSince tells that the activity source is unavailable, as
// activitySource judges it (every measured reservation Unknown), and since
// when.
func sourceDownSince(list []v1alpha1.GPUReservation) (time.Time, bool) {
	_, measured, unknown, since := sourceCounts(list)
	return since, measured > 0 && unknown == measured
}
