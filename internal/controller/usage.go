package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	"github.com/fwissem/opengpuaas/internal/reservation"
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

	// mu guards figures and lastPoll; it is never held across I/O.
	// ready tells whether the copy can be counted on (freshCopy.passed); nil:
	// always. A claim it lacks would make the use of a running reservation
	// unknown.
	ready func() bool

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
		want, cond, rel := desiredUsage(ga, f, sizes[ga.Spec.Pool], settings, now)
		if usageDue(ga, want, cond, now) || rel.Release {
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

// desiredUsage is the status.usage, the Idle condition and the idle release
// the figures give under the live settings s. The hint is the pool's
// published size that holds the peak (sizes, from GPUPool status.sizes).
func desiredUsage(ga *v1alpha1.GPUReservation, f usage.Figures, sizes []resource.Quantity,
	s usage.Settings, now time.Time) (*v1alpha1.GPUReservationUsage, metav1.Condition, usage.Decision) {
	threshold := s.Threshold
	rel := desiredRelease(ga, f, s, now)
	u := &v1alpha1.GPUReservationUsage{
		ReleaseAt:       statusTime(rel.ReleaseAt),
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
	switch f.State(threshold, now) {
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
	return u, c, rel
}

// desiredRelease is the idle release of a measured reservation
// (usage.Decide). One already released for inactivity keeps its date: the
// expiry path deletes it.
func desiredRelease(ga *v1alpha1.GPUReservation, f usage.Figures, s usage.Settings, now time.Time) usage.Decision {
	if isIdleReleased(ga) {
		var at time.Time
		if u := ga.Status.Usage; u != nil {
			at = timeOf(u.ReleaseAt)
		}
		return usage.Decision{ReleaseAt: at}
	}
	return f.Decide(s, releaseCandidate(ga), now)
}

// releaseCandidate is what the idle release judges of a reservation besides
// its figures: why it is exempt, its timed expiry, and its stored release
// date with the time it was first published (when IdleReleaseScheduled
// turned true, as the API stores it).
func releaseCandidate(ga *v1alpha1.GPUReservation) usage.Candidate {
	var c usage.Candidate
	switch {
	case reservation.LifetimeActive(ga):
		c.Exempt = "an active Lifetime reservation is never released for inactivity"
	case ga.Status.Phase == v1alpha1.PhaseExpired:
		c.Exempt = "it has expired, and its deletion date applies"
	case ga.Status.Phase != v1alpha1.PhaseReserved:
		c.Exempt = "it holds no reserved GPU"
	}
	c.ExpiresAt = timeOf(ga.Status.ExpiresAt)
	if u := ga.Status.Usage; u != nil {
		c.ReleaseAt = timeOf(u.ReleaseAt)
	}
	if cond := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled); cond != nil && cond.Status == metav1.ConditionTrue {
		c.PublishedAt = cond.LastTransitionTime.Truncate(time.Second)
	}
	return c
}

// Event reasons of the idle release.
const (
	eventIdleReleaseScheduled = "IdleReleaseScheduled"
	eventIdleReleaseCancelled = "IdleReleaseCancelled"
	eventIdleReleased         = "IdleReleased"
)

// applyIdleRelease sets the IdleReleaseScheduled condition from the
// decision d made at now: True with the date, and a Warning event when it
// turns so, while a release is scheduled; False (IdleReleaseCancelled) with
// why, and a Normal event, when a scheduled one is withdrawn. A reservation
// never scheduled gets no condition. When d says the stored date has passed,
// the reservation is released (releaseForInactivity). One already released
// keeps all as it is.
func (r *GPUReservationReconciler) applyIdleRelease(ctx context.Context, ga *v1alpha1.GPUReservation, d usage.Decision,
	f usage.Figures, now time.Time) {
	if isIdleReleased(ga) {
		return
	}
	text := func(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }
	prev := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled)
	scheduled := prev != nil && prev.Status == metav1.ConditionTrue
	if d.ReleaseAt.IsZero() {
		if !scheduled {
			return
		}
		msg := "the release for inactivity is withdrawn: " + d.Why
		setCondition(ga, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled, msg)
		r.recorder.Event(ga, corev1.EventTypeNormal, eventIdleReleaseCancelled, msg)
		return
	}
	msg := fmt.Sprintf("no GPU activity since %s; it will be released at %s unless its GPU is used",
		text(f.IdleSince), text(d.ReleaseAt))
	if ga.Spec.Kind == v1alpha1.KindLifetime {
		msg += "; a Lifetime request is released like a Timed reservation until it is approved and active"
	}
	// First published now, on the poller's clock: the notice runs from here.
	meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionIdleReleaseScheduled, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonReleaseScheduled,
		Message: msg, ObservedGeneration: ga.Generation, LastTransitionTime: metav1.NewTime(now),
	})
	if !scheduled {
		r.recorder.Event(ga, corev1.EventTypeWarning, eventIdleReleaseScheduled, msg)
	}
	if d.Release {
		r.releaseForInactivity(ctx, ga, d.ReleaseAt, f.IdleSince, d.Delay)
	}
}

// releaseForInactivity sets a reservation whose release date at has passed
// Expired for inactivity (IdleReleased), its deletion date at that date with
// no grace added: the expiry path deletes it once the date is read back,
// and its release stops its pods at once. delay is the release delay in
// force, for the log.
func (r *GPUReservationReconciler) releaseForInactivity(ctx context.Context, ga *v1alpha1.GPUReservation, at, idleSince time.Time,
	delay time.Duration) {
	ga.Status.Phase = v1alpha1.PhaseExpired
	ga.Status.DeleteAfter = &metav1.Time{Time: at.Truncate(time.Second)}
	since := idleSince.UTC().Truncate(time.Second).Format(time.RFC3339)
	msg := fmt.Sprintf("released for inactivity: no GPU activity since %s; it is deleted now, and the pods still using claim %s are stopped",
		since, ClaimName(ga.Name))
	setCondition(ga, v1alpha1.ConditionExpired, metav1.ConditionTrue, v1alpha1.ReasonIdleReleased, msg)
	r.recorder.Event(ga, corev1.EventTypeNormal, eventIdleReleased, msg)
	logf.FromContext(ctx).Info("released a reservation for inactivity", "assignment", ga.Name, "namespace", ga.Namespace,
		"idleSince", since, "releaseAt", at.UTC().Format(time.RFC3339), "idleReleaseDelay", delay.String())
}

// isIdleReleased reports whether the reservation was released for
// inactivity (reservation.IdleReleased, which the portal reads too).
func isIdleReleased(ga *v1alpha1.GPUReservation) bool { return reservation.IdleReleased(ga) }

// isExpired reports whether the reservation is expired at now: its expiry
// has passed, or it was released for inactivity.
func isExpired(ga *v1alpha1.GPUReservation, now time.Time) bool {
	st := &ga.Status
	return (st.ExpiresAt != nil && !now.Before(st.ExpiresAt.Time)) || isIdleReleased(ga)
}

// usageDue reports whether the reservation's status.usage and Idle condition
// must be written: the idle state changed, a peak or the hint changed, or the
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
	changed := !equality.Semantic.DeepEqual(stored.PeakGPUPercent, want.PeakGPUPercent) ||
		!equality.Semantic.DeepEqual(stored.PeakMemory, want.PeakMemory) ||
		!equality.Semantic.DeepEqual(stored.SuggestedSize, want.SuggestedSize) ||
		!equality.Semantic.DeepEqual(stored.ReleaseAt, want.ReleaseAt)
	return changed || stored.SampledAt == nil || now.Sub(stored.SampledAt.Time) >= usageWritePeriod
}

// idleSettings are the live idle settings; settings stored without a
// threshold or a delay have the defaults.
func (r *GPUReservationReconciler) idleSettings() usage.Settings {
	s := r.teamPublisher.Settings().Idle
	if s.Threshold <= 0 {
		s.Threshold = usage.DefaultThreshold
	}
	if s.ReleaseDelay <= 0 {
		s.ReleaseDelay = usage.DefaultReleaseDelay
	}
	return s
}

// applyUsage writes the poller's figures of a measured reservation into its
// status, with the Idle condition and the idle release (applyIdleRelease),
// when they are due (usageDue) or the release date has passed. Without a
// source, or for a reservation that holds no device, it removes the figures
// and both conditions; before the first poll that saw the reservation it
// changes nothing.
func (r *GPUReservationReconciler) applyUsage(ctx context.Context, ga *v1alpha1.GPUReservation) {
	var p *usagePoller
	if r.usage != nil {
		p = r.usage.Load()
	}
	if p == nil || !measured(ga) {
		// No source (any more), or no device: nothing is measured, so no
		// figure or Idle condition left from before may stand, and a
		// scheduled release is withdrawn, its user told so.
		why := "it holds no reserved GPU"
		if p == nil {
			why = "the controller has no activity source, so nothing is measured"
		}
		ga.Status.Usage = nil
		meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionIdle)
		r.applyIdleRelease(ctx, ga, usage.Decision{Why: why}, usage.Figures{}, time.Now())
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
	now := p.now()
	want, cond, rel := desiredUsage(ga, f, sizes, p.settings(), now)
	if !usageDue(ga, want, cond, now) && !rel.Release {
		return
	}
	ga.Status.Usage = want
	setCondition(ga, cond.Type, cond.Status, cond.Reason, cond.Message)
	r.applyIdleRelease(ctx, ga, rel, f, now)
}
