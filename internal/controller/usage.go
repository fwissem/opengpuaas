package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/history"
	"github.com/fwissem/opengpuaas/internal/usage"
)

const (
	// usagePollTimeout bounds one poll: the cache reads and the source's read.
	usagePollTimeout = 20 * time.Second
	// usageWritePeriod is how stale status.usage may get before the figures
	// are written again; a change of the idle state, a peak or the hint is
	// written at once.
	usageWritePeriod = 5 * time.Minute
	// usageBackfillCap bounds the first window after a start or a leader
	// change, which covers the time since the oldest sample in the statuses.
	// Beyond it the idle clock restarts.
	usageBackfillCap = 6 * time.Hour
)

// usagePoller reads the activity source every interval, folds the readings
// into each measured reservation's figures and signals the reservations whose
// status.usage or Idle condition is due for a write. The reconciler is the
// only writer of the status (applyUsage). Each poll costs four cache lists
// and one read of the source, whatever the number of reservations.
type usagePoller struct {
	reader   client.Reader // the manager's cache
	source   usage.Source
	attrs    usage.Attributes
	interval time.Duration
	settings func() usage.Settings // the live idle settings
	changed  chan<- event.GenericEvent
	now      func() time.Time
	// clock is the clock of the turns of a reservation; nil: this node's.
	clock func(context.Context, client.ObjectKey) *turnClock
	// history receives each poll's samples (the usage histories, decision
	// 38); nil: none.
	history *historyWriter

	// ready tells whether the copy can be counted on (freshCopy.passed); nil:
	// always. A claim it lacks would make the use of a running reservation
	// unknown.
	ready func() bool

	// mu guards figures and lastPoll; it is never held across I/O.
	mu sync.Mutex
	// figures are the measured reservations' figures, seeded from their
	// status at the first poll that sees them.
	figures  map[types.UID]usage.Figures
	lastPoll time.Time

	// Used by poll alone. poolGens are each resource pool's last generation
	// and when it changed (zero: seen so since the first poll); unknownLogged
	// the reason last logged for a reservation whose usage is unknown.
	poolGens      map[usage.PoolRef]poolGeneration
	unknownLogged map[types.UID]string
}

// poolGeneration is a resource pool's generation and when a poll saw it
// change.
type poolGeneration struct {
	gen     int64
	changed time.Time
}

func newUsagePoller(reader client.Reader, src usage.Source, attrs usage.Attributes, interval time.Duration,
	settings func() usage.Settings, changed chan<- event.GenericEvent) *usagePoller {
	return &usagePoller{
		reader: reader, source: src, attrs: attrs, interval: interval, settings: settings, changed: changed,
		now: time.Now, figures: map[types.UID]usage.Figures{},
		poolGens: map[usage.PoolRef]poolGeneration{}, unknownLogged: map[types.UID]string{},
	}
}

// unsettledPools records the pools' generations seen at now and returns
// those whose generation changed less than the window (and the source's
// scrape slack) ago: the read may still hold series of the layout before,
// so their slices are not matched by profile (decision 59). A pool seen for
// the first time counts as settled.
func (p *usagePoller) unsettledPools(gens map[usage.PoolRef]int64, now time.Time, window time.Duration) map[usage.PoolRef]bool {
	out := map[usage.PoolRef]bool{}
	next := make(map[usage.PoolRef]poolGeneration, len(gens))
	for ref, g := range gens {
		pg, known := p.poolGens[ref]
		switch {
		case !known:
			pg = poolGeneration{gen: g}
		case pg.gen != g:
			pg = poolGeneration{gen: g, changed: now}
		}
		next[ref] = pg
		if !pg.changed.IsZero() && now.Sub(pg.changed) < window+usage.ScrapeSlack {
			out[ref] = true
		}
	}
	p.poolGens = next
	return out
}

// NeedLeaderElection makes the poller run on the leader only, with the
// reconciler that writes what it signals.
func (p *usagePoller) NeedLeaderElection() bool { return true }

// Start polls every interval until ctx ends. The first poll waits one
// interval, so the live settings have been read. A source outage is logged
// when it starts and when it ends, not at every poll: the gauge
// opengpuaas_activity_source_up carries the state.
func (p *usagePoller) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("usage")
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	down := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		err := p.poll(ctx)
		if ctx.Err() != nil {
			return nil
		}
		var se *sourceError
		isDown := errors.As(err, &se)
		switch {
		case isDown && !down:
			log.Error(se.err, "the activity source cannot be read; the usage of every measured reservation is unknown until it can")
		case !isDown && down:
			log.Info("the activity source can be read again")
		}
		down = isDown
		switch {
		case errors.Is(err, errSignal):
			log.Error(err, "signal the reservations whose usage is due for a write; the next poll signals them again")
		case err != nil && !isDown:
			log.Error(err, "poll the activity source")
		}
	}
}

// sourceError is a failed read of the activity source.
type sourceError struct{ err error }

func (e *sourceError) Error() string { return "read the activity source: " + e.err.Error() }
func (e *sourceError) Unwrap() error { return e.err }

// errSignal marks a poll that read the source but could not hand every
// reservation due for a write to the reconciler before its deadline.
var errSignal = errors.New("signal the reservations due for a status write")

// get returns the figures of a measured reservation.
func (p *usagePoller) get(uid types.UID) (usage.Figures, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, ok := p.figures[uid]
	return f, ok
}

// measured reports whether a reservation's usage is measured: it holds a
// device (Reserved, or Expired and not yet deleted).
func measured(ga *v1alpha1.GPUReservation) bool {
	return ga.DeletionTimestamp.IsZero() &&
		(ga.Status.Phase == v1alpha1.PhaseReserved || ga.Status.Phase == v1alpha1.PhaseExpired)
}

// poll reads the source once and folds the readings into the figures of
// every measured reservation. A failed read makes them all unknown and is
// returned as a *sourceError; a failed cache read changes nothing; a signal
// that misses the deadline is returned as errSignal. While the copy is behind
// it does nothing.
func (p *usagePoller) poll(ctx context.Context) (err error) {
	if p.ready != nil && !p.ready() {
		return nil
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(ctx, usagePollTimeout)
	defer cancel()
	defer func() {
		activityPollDuration.Observe(time.Since(began).Seconds())
		var se *sourceError
		result := pollOK
		switch {
		case err == nil:
		case errors.Is(err, errSignal) && !errors.As(err, &se):
			result = pollSignalError
		default:
			result = pollError
		}
		activityPolls.WithLabelValues(result).Inc()
	}()

	var gas v1alpha1.GPUReservationList
	if err := p.reader.List(ctx, &gas); err != nil {
		return fmt.Errorf("list GPUReservations: %w", err)
	}
	var claims resourcev1.ResourceClaimList
	if err := p.reader.List(ctx, &claims, client.MatchingLabels{LabelPartOf: PartOfValue}); err != nil {
		return fmt.Errorf("list claims: %w", err)
	}
	var slices resourcev1.ResourceSliceList
	if err := p.reader.List(ctx, &slices); err != nil {
		return fmt.Errorf("list resource slices: %w", err)
	}
	var gps v1alpha1.GPUPoolList
	if err := p.reader.List(ctx, &gps); err != nil {
		return fmt.Errorf("list GPUPools: %w", err)
	}

	// The first window can be hours long: the start of a hold bounds it, which
	// can be by another clock than now. The later ones are short.
	var clock *turnClock
	known := true
	if p.clock != nil && p.lastPoll.IsZero() && len(gas.Items) > 0 {
		clock = p.clock(ctx, client.ObjectKeyFromObject(&gas.Items[0]))
		_, known, _ = clock.at(false) // not known without an answer
	}

	now := p.now()
	p.mu.Lock()
	window := p.window(gas.Items, now)
	p.mu.Unlock()
	readings, readErr := p.source.Read(ctx, window)
	up := 1.0
	if readErr != nil {
		up = 0
	}
	activitySourceUp.WithLabelValues().Set(up)

	results := map[types.NamespacedName][]resourcev1.DeviceRequestAllocationResult{}
	for _, c := range claims.Items {
		if c.Status.Allocation != nil {
			results[types.NamespacedName{Namespace: c.Namespace, Name: c.Name}] = c.Status.Allocation.Devices.Results
		}
	}
	devices := usage.IndexDevices(slices.Items)
	unsettled := p.unsettledPools(devices.Generations(), now, window)
	if readErr == nil {
		devices.MatchProfiles(readings, p.attrs, unsettled)
	}
	sizes := map[string][]resource.Quantity{}
	for _, gp := range gps.Items {
		sizes[gp.Name] = gp.Status.Sizes
	}
	settings := p.settings()

	var due []*v1alpha1.GPUReservation
	var turnedUnknown []unknownUsage
	unmatched := 0
	// The history's hand-off: one key and at most one sample per measured
	// reservation, numbers only.
	measuredKeys := map[reservationKey]bool{}
	samples := map[reservationKey]history.Sample{}
	p.mu.Lock()
	seen := map[types.UID]bool{}
	for i := range gas.Items {
		ga := &gas.Items[i]
		if !measured(ga) {
			continue
		}
		seen[ga.UID] = true
		key := reservationKey{Namespace: ga.Namespace, Name: ga.Name, Pool: ga.Spec.Pool, UID: ga.UID}
		measuredKeys[key] = true
		f, had := p.figures[ga.UID]
		if !had {
			f = figuresOf(ga.Status.Usage)
		}
		var rs []usage.Reading
		ok := false
		if readErr == nil {
			allocated := results[types.NamespacedName{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}]
			var devs []usage.Device
			devs, ok = usage.DevicesOf(allocated, devices, p.attrs)
			why := whyNotNamed
			if ok {
				rs, ok = usage.Lookup(readings, devs)
				why = whyNotRead
			}
			if len(allocated) == 0 {
				why = whyNoAllocation
			}
			if !ok {
				unmatched += len(allocated)
				if p.unknownLogged[ga.UID] != why {
					p.unknownLogged[ga.UID] = why
					turnedUnknown = append(turnedUnknown, unknownUsage{ga: ga, why: why, devices: allocated})
				}
			} else {
				samples[key] = reservationSample(rs, devs)
				delete(p.unknownLogged, ga.UID)
			}
		}
		start := clock.startOnThisNode(reservedAt(ga), now)
		if (!known || ga.Status.Undated) && f.SampledAt.IsZero() {
			start = now // nothing says how far it is off: idle later, never too soon
		}
		f = f.Fold(rs, ok, window, now, start)
		p.figures[ga.UID] = f
		want, cond := desiredUsage(ga, f, sizes[ga.Spec.Pool], settings)
		if usageDue(ga, want, cond, now) {
			due = append(due, ga)
		}
	}
	for uid := range p.figures {
		if !seen[uid] {
			delete(p.figures, uid)
		}
	}
	for uid := range p.unknownLogged {
		if !seen[uid] {
			delete(p.unknownLogged, uid)
		}
	}
	p.lastPoll = now
	p.mu.Unlock()
	if readErr == nil {
		activityDevicesUnmatched.WithLabelValues().Set(float64(unmatched))
	}
	logTurnedUnknown(ctx, turnedUnknown)
	if p.history != nil {
		p.history.observe(now, window, measuredKeys, samples, readings, devices, p.attrs)
	}

	var srcErr error
	if readErr != nil {
		srcErr = &sourceError{err: readErr}
	}
	for i, ga := range due {
		select {
		case p.changed <- event.GenericEvent{Object: ga}:
		case <-ctx.Done():
			return errors.Join(srcErr, fmt.Errorf("%w (%d of %d): %w", errSignal, len(due)-i, len(due), ctx.Err()))
		}
	}
	return srcErr
}

// Why a reservation's usage is unknown with the source up.
const (
	whyNoAllocation = "its claim has no allocation in the cache yet"
	whyNotNamed     = "a device cannot be named: it is in no published slice, or it is a MIG slice whose GPU instance " +
		"no attribute gives and whose profile is not the only one of its kind on the card in both the slices and the readings " +
		"(or whose pool republished less than a poll window ago)"
	whyNotRead = "the activity source reports no reading for a device"
)

// unknownUsage is a reservation whose usage turned unknown in a poll that
// read the source.
type unknownUsage struct {
	ga      *v1alpha1.GPUReservation
	why     string
	devices []resourcev1.DeviceRequestAllocationResult
}

// logTurnedUnknown logs at info level each reservation whose usage is
// unknown while the source could be read, with why: once per reservation and
// reason, whenever its unknown began (an outage, a restart), not at every
// poll (the gauge opengpuaas_activity_devices_unmatched counts them).
func logTurnedUnknown(ctx context.Context, list []unknownUsage) {
	log := logf.FromContext(ctx).WithName("usage")
	for _, u := range list {
		names := make([]string, 0, len(u.devices))
		for _, d := range u.devices {
			names = append(names, d.Driver+"/"+d.Pool+"/"+d.Device)
		}
		log.Info("the usage is unknown: "+u.why, "reservation", u.ga.Name, "namespace", u.ga.Namespace,
			"devices", truncatedList(names, maxLoggedIDs))
	}
}

// window is the time the next read covers: since the last poll; at the
// first poll, since the oldest sample the statuses hold (at least the
// interval), so a restart does not restart the idle clocks. Either way at
// most usageBackfillCap: beyond it, Fold restarts the clocks. p.mu must be
// held.
func (p *usagePoller) window(gas []v1alpha1.GPUReservation, now time.Time) time.Duration {
	if !p.lastPoll.IsZero() {
		if d := now.Sub(p.lastPoll); d > 0 {
			return min(d, usageBackfillCap)
		}
		return p.interval
	}
	var oldest time.Time
	for i := range gas {
		if u := gas[i].Status.Usage; measured(&gas[i]) && u != nil && u.SampledAt != nil && (oldest.IsZero() || u.SampledAt.Time.Before(oldest)) {
			oldest = u.SampledAt.Time
		}
	}
	if oldest.IsZero() {
		return p.interval
	}
	return min(max(now.Sub(oldest), p.interval), usageBackfillCap)
}

// reservedAt is when the reservation got its device: when its Reserved
// condition turned true, else its creation.
func reservedAt(ga *v1alpha1.GPUReservation) time.Time {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil && c.Status == metav1.ConditionTrue {
		return c.LastTransitionTime.Time
	}
	return ga.CreationTimestamp.Time
}

// figuresOf seeds the figures from a status written before (by this replica
// or another one).
func figuresOf(u *v1alpha1.GPUReservationUsage) usage.Figures {
	if u == nil {
		return usage.Figures{}
	}
	f := usage.Figures{
		PeakPercent:     ptr.Deref(u.PeakGPUPercent, 0),
		AvgPercent:      ptr.Deref(u.AverageGPUPercent, 0),
		GPUSeconds:      float64(u.GPUSeconds),
		ObservedSeconds: float64(u.ObservedSeconds),
		LastActivity:    timeOf(u.LastActivity),
		IdleSince:       timeOf(u.IdleSince),
		SampledAt:       timeOf(u.SampledAt),
		UnknownSince:    timeOf(u.UnknownSince),
	}
	if u.PeakMemory != nil {
		f.PeakMemory = u.PeakMemory.Value()
	}
	return f
}

func timeOf(t *metav1.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.Time
}

// statusTime is a time as the status keeps it: to the second, none when zero.
func statusTime(t time.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	m := metav1.NewTime(t.UTC().Truncate(time.Second))
	return &m
}

// desiredUsage is the status.usage and the Idle condition the figures give
// under the live settings s. The hint is the pool's
// published size that holds the peak (sizes, from GPUPool status.sizes).
func desiredUsage(ga *v1alpha1.GPUReservation, f usage.Figures, sizes []resource.Quantity,
	s usage.Settings) (*v1alpha1.GPUReservationUsage, metav1.Condition) {
	threshold := s.Threshold
	u := &v1alpha1.GPUReservationUsage{
		GPUSeconds:      int64(math.Round(f.GPUSeconds)),
		ObservedSeconds: int64(math.Round(f.ObservedSeconds)),
		LastActivity:    statusTime(f.LastActivity),
		IdleSince:       statusTime(f.IdleSince),
		SampledAt:       statusTime(f.SampledAt),
		UnknownSince:    statusTime(f.UnknownSince),
	}
	if !f.SampledAt.IsZero() {
		u.PeakGPUPercent, u.AverageGPUPercent = ptr.To(f.PeakPercent), ptr.To(f.AvgPercent)
		u.PeakMemory = resource.NewQuantity(f.PeakMemory, resource.BinarySI)
	}
	// A whole-card reservation (no spec.memory) gets no hint (O10).
	if ga.Spec.Memory != nil {
		if s, ok := f.Suggest(*ga.Spec.Memory, sizes); ok {
			u.SuggestedSize = &s
		}
	}
	text := func(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }
	c := metav1.Condition{Type: v1alpha1.ConditionIdle}
	switch f.State(threshold) {
	case usage.StateIdle:
		c.Status, c.Reason = metav1.ConditionTrue, v1alpha1.ReasonNoActivity
		c.Message = "no GPU activity since " + text(f.IdleSince)
	case usage.StateActive:
		c.Status, c.Reason = metav1.ConditionFalse, v1alpha1.ReasonActive
		c.Message = "the GPU is in use"
		if !f.IdleSince.IsZero() {
			c.Message = fmt.Sprintf("no GPU activity since %s; flagged idle after %s", text(f.IdleSince), threshold)
		}
	default:
		c.Status, c.Reason = metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable
		c.Message = "usage not measured yet"
		if !f.UnknownSince.IsZero() {
			c.Message = "usage unknown since " + text(f.UnknownSince)
		}
	}
	return u, c
}

// eventGPUIdle is the event reason of an unused GPU.
const eventGPUIdle = "GPUIdle"

// warnedIdle starts the marker in status.notified of the last warning
// (warnIdle); the start of the idle time it told of follows.
const warnedIdle = "idle_told@"

// idlePeriod is when the present unused time of a held GPU began at the
// earliest: its last use, or the hold. An outage of the source starts the idle
// clock (status.usage.idleSince) again, not the period.
func idlePeriod(ga *v1alpha1.GPUReservation) time.Time {
	period := reservedAt(ga)
	if u := ga.Status.Usage; u != nil && timeOf(u.LastActivity).After(period) {
		period = u.LastActivity.Time
	}
	return period.UTC().Truncate(time.Second)
}

// warnIdle tells the users of a reservation that is flagged idle so, once per
// idle period (idlePeriod) and never at or after its end: with a Warning event
// and, when that notice is on, the webhook's. Flagged past its end, it is told
// when it is renewed. The marker in status.notified alone says whether the
// period was told, so both are told or neither.
func (r *GPUReservationReconciler) warnIdle(ga *v1alpha1.GPUReservation, now time.Time) {
	st := &ga.Status
	if st.Phase != v1alpha1.PhaseReserved || isExpired(ga, now) || !meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionIdle) ||
		st.Usage == nil || st.Usage.IdleSince.IsZero() {
		return
	}
	period := idlePeriod(ga)
	isTold := func(m string) bool { return strings.HasPrefix(m, warnedIdle) }
	if i := slices.IndexFunc(st.Notified, isTold); i >= 0 {
		told, err := time.Parse(time.RFC3339, strings.TrimPrefix(st.Notified[i], warnedIdle))
		if err == nil && !told.Before(period) {
			return
		}
	}
	from := st.Usage.IdleSince.Time
	if from.Before(period) { // by another clock: it must count as told
		from = period
	}
	since := from.UTC().Format(time.RFC3339)
	st.Notified = slices.DeleteFunc(slices.Clone(st.Notified), isTold)
	rememberReservationNotice(st, warnedIdle+since)
	if slices.Contains(r.teamPublisher.Settings().NotificationEvents, "idle_warning") {
		rememberReservationNotice(st, "idle@"+since)
	}
	r.recorder.Eventf(ga, corev1.EventTypeWarning, eventGPUIdle,
		"no GPU use seen since %s; release the reservation if it is no longer needed", since)
}

// isExpired reports whether the reservation is expired at now: its expiry
// has passed.
func isExpired(ga *v1alpha1.GPUReservation, now time.Time) bool {
	return ga.Status.ExpiresAt != nil && !now.Before(ga.Status.ExpiresAt.Time)
}

// usageDue reports whether the reservation's status.usage and Idle condition
// must be written: the idle state changed, a peak or the hint changed, the GPU
// was used since and is unused again (a new period to tell, warnIdle), or the
// stored figures are older than usageWritePeriod and differ. Otherwise the
// figures wait in the poller: at most one write per reservation per period.
func usageDue(ga *v1alpha1.GPUReservation, want *v1alpha1.GPUReservationUsage, cond metav1.Condition, now time.Time) bool {
	stored := ga.Status.Usage
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle)
	if stored == nil || c == nil || c.Status != cond.Status || c.Reason != cond.Reason {
		return true
	}
	if equality.Semantic.DeepEqual(stored, want) {
		return false
	}
	changed := cond.Status == metav1.ConditionTrue && timeOf(want.LastActivity).After(timeOf(stored.LastActivity)) ||
		!equality.Semantic.DeepEqual(stored.PeakGPUPercent, want.PeakGPUPercent) ||
		!equality.Semantic.DeepEqual(stored.PeakMemory, want.PeakMemory) ||
		!equality.Semantic.DeepEqual(stored.SuggestedSize, want.SuggestedSize)
	return changed || stored.SampledAt == nil || now.Sub(stored.SampledAt.Time) >= usageWritePeriod
}

// idleSettings are the live idle settings; settings stored without a
// threshold have the default.
func (r *GPUReservationReconciler) idleSettings() usage.Settings {
	s := r.teamPublisher.Settings().Idle
	if s.Threshold <= 0 {
		s.Threshold = usage.DefaultThreshold
	}
	return s
}

// withdrawIdleRelease takes back a stored release for inactivity, whichever
// part of it is there: nothing is released for inactivity. An end that the
// expiry did not write (applyExpiry) goes with its deletion and stop dates,
// unless the release of a deleted reservation has published its own since.
func withdrawIdleRelease(ga *v1alpha1.GPUReservation) {
	const why = "no reservation is released for inactivity"
	st := &ga.Status
	if st.Usage != nil {
		st.Usage.ReleaseAt = nil
	}
	if meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionIdleReleaseScheduled) {
		setCondition(ga, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled, why)
	}
	if _, told := toldExpiry(ga); told || !meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionExpired) {
		return
	}
	setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled, why)
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionReleased)
	if st.PodsStopAt != nil && c != nil && slices.Contains([]string{v1alpha1.ReasonClaimInUse, v1alpha1.ReasonReclaimed, v1alpha1.ReasonStoppingPods}, c.Reason) {
		return
	}
	st.DeleteAfter = nil
	clearPodsStop(ga)
}

// applyUsage writes the poller's figures of a measured reservation into its
// status, with the Idle condition and its warning (warnIdle), when they are
// due (usageDue). Without a source, or for a reservation that holds no device,
// it removes the figures and the condition; before the first poll that saw the
// reservation it changes nothing.
func (r *GPUReservationReconciler) applyUsage(ctx context.Context, ga *v1alpha1.GPUReservation) {
	var p *usagePoller
	if r.usage != nil {
		p = r.usage.Load()
	}
	if p == nil || !measured(ga) {
		// No source (any more), or no device: nothing is measured, so no
		// figure or Idle condition left from before may stand.
		ga.Status.Usage = nil
		meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionIdle)
		return
	}
	f, ok := p.get(ga.UID)
	if !ok {
		return
	}
	// A missing or unreadable GPUPool gives no hint: the hint is display data.
	var gp v1alpha1.GPUPool
	var sizes []resource.Quantity
	if err := r.client.Get(ctx, client.ObjectKey{Name: ga.Spec.Pool}, &gp); err == nil {
		sizes = gp.Status.Sizes
	}
	if want, cond := desiredUsage(ga, f, sizes, p.settings()); usageDue(ga, want, cond, p.now()) {
		ga.Status.Usage = want
		setCondition(ga, cond.Type, cond.Status, cond.Reason, cond.Message)
	}
	r.warnIdle(ga, time.Now()) // read again: its end may have passed since
}
