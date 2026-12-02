package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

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
	reader    client.Reader // the manager's cache
	source    usage.Source
	attrs     usage.Attributes
	interval  time.Duration
	threshold func() time.Duration
	changed   chan<- event.GenericEvent
	now       func() time.Time

	// mu guards figures and lastPoll; it is never held across I/O.
	mu sync.Mutex
	// figures are the measured reservations' figures, seeded from their
	// status at the first poll that sees them.
	figures  map[types.UID]usage.Figures
	lastPoll time.Time
}

func newUsagePoller(reader client.Reader, src usage.Source, attrs usage.Attributes, interval time.Duration,
	threshold func() time.Duration, changed chan<- event.GenericEvent) *usagePoller {
	return &usagePoller{
		reader: reader, source: src, attrs: attrs, interval: interval, threshold: threshold, changed: changed,
		now: time.Now, figures: map[types.UID]usage.Figures{},
	}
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
// that misses the deadline is returned as errSignal.
func (p *usagePoller) poll(ctx context.Context) (err error) {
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
	sizes := map[string][]resource.Quantity{}
	for _, gp := range gps.Items {
		sizes[gp.Name] = gp.Status.Sizes
	}
	threshold := p.threshold()

	var due []*v1alpha1.GPUReservation
	unmatched := 0
	p.mu.Lock()
	seen := map[types.UID]bool{}
	for i := range gas.Items {
		ga := &gas.Items[i]
		if !measured(ga) {
			continue
		}
		seen[ga.UID] = true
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
			if ok {
				rs, ok = usage.Lookup(readings, devs)
			}
			if !ok {
				unmatched += len(allocated)
			}
		}
		f = f.Fold(rs, ok, window, now, reservedAt(ga))
		p.figures[ga.UID] = f
		want, cond := desiredUsage(ga, f, sizes[ga.Spec.Pool], threshold, now)
		if usageDue(ga, want, cond, now) {
			due = append(due, ga)
		}
	}
	for uid := range p.figures {
		if !seen[uid] {
			delete(p.figures, uid)
		}
	}
	p.lastPoll = now
	p.mu.Unlock()
	if readErr == nil {
		activityDevicesUnmatched.WithLabelValues().Set(float64(unmatched))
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

// desiredUsage is the status.usage and the Idle condition the figures give.
// The hint is the pool's published size that holds the peak (sizes, from
// GPUPool status.sizes).
func desiredUsage(ga *v1alpha1.GPUReservation, f usage.Figures, sizes []resource.Quantity,
	threshold time.Duration, now time.Time) (*v1alpha1.GPUReservationUsage, metav1.Condition) {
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
	return u, c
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
		!equality.Semantic.DeepEqual(stored.SuggestedSize, want.SuggestedSize)
	return changed || stored.SampledAt == nil || now.Sub(stored.SampledAt.Time) >= usageWritePeriod
}

// idleThreshold is the live setting idleThreshold; settings stored without
// one have the default.
func (r *GPUReservationReconciler) idleThreshold() time.Duration {
	if d := r.teamPublisher.Settings().IdleThreshold; d > 0 {
		return d
	}
	return usage.DefaultThreshold
}

// applyUsage writes the poller's figures of a measured reservation into its
// status, with the Idle condition, when they are due (usageDue). Without a
// source, or for a reservation that holds no device, it removes both; before
// the first poll that saw the reservation it changes nothing.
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
	now := p.now()
	want, cond := desiredUsage(ga, f, sizes, p.threshold(), now)
	if !usageDue(ga, want, cond, now) {
		return
	}
	ga.Status.Usage = want
	setCondition(ga, cond.Type, cond.Status, cond.Reason, cond.Message)
}
