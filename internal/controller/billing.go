package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The billing record (decision 16): each reservation's GPUUsageRecord follows
// its status as stored, never the time a reconcile runs. bill brings it up
// to date after the status is written; endBilling closes it before the
// finalizer goes, so a write error keeps the reservation and nothing is
// lost; billingKeeper rebuilds the ledger at election, retires the records
// past retention and closes the orphans.

const (
	// eventBillingSplitsExhausted: the record has no room for another
	// interval, so it stops following attribute changes.
	eventBillingSplitsExhausted = "BillingSplitsExhausted"
	// eventBillingOrphaned: a record found open after its reservation went
	// without its finalizer, closed at the time it was found (an estimate).
	eventBillingOrphaned = "BillingRecordOrphaned"

	// reasonIdleReleased is the reason of condition Expired for a reservation
	// released for inactivity (8b-1, #102: v1alpha1.ReasonIdleReleased).
	reasonIdleReleased = "IdleReleased"

	// billingKeeperFirst and billingKeeperEvery pace the retention run.
	billingKeeperFirst = 10 * time.Minute
	billingKeeperEvery = 24 * time.Hour
	// ledgerRetryMax bounds the wait between two rebuilds of the ledger.
	ledgerRetryMax = time.Minute
	// ledgerWait is the requeue of a reconcile while the ledger is rebuilt.
	ledgerWait = time.Second
)

// billingBackend is the store of the records and the leader's ledger of it.
type billingBackend struct {
	store  billing.Store
	ledger *billing.Ledger
}

// backend is the billing backend, nil when billing is off (no application
// namespace: no --policy-params).
func (r *GPUReservationReconciler) backend() *billingBackend {
	if r.billing == nil {
		return nil
	}
	return r.billing.Load()
}

// observe is the reservation as stored, seen at now, and its pool's applied
// pricing. ns is the namespace as read by the reconcile, nil when it could
// not be: then nothing opens or splits (AttrsKnown false), as while the keys
// are unknown, the namespace has no team or the pool cannot be read.
func (r *GPUReservationReconciler) observe(ctx context.Context, ga *v1alpha1.GPUReservation, ns *corev1.Namespace,
	now time.Time) (billing.Observation, []v1alpha1.AppliedPriceWeight) {
	o := billing.Observation{Now: now, Attrs: billing.Attrs{Kind: v1alpha1.KindTimed}}
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		o.Holding = c.Status == metav1.ConditionTrue
		o.HeldSince = c.LastTransitionTime.Time
		o.Released = c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonWaitingForClaimDeletion
	}
	if u := ga.Status.Usage; u != nil {
		s := u.GPUSeconds
		o.GPUSeconds = &s
	}
	if reservation.LifetimeActive(ga) {
		o.Attrs.Kind = v1alpha1.KindLifetime
		o.KindSince = meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionLifetime).LastTransitionTime.Time
	}
	s, keysKnown := r.teamPublisher.inForce()
	if ns != nil && keysKnown {
		o.Attrs.Team, o.Attrs.Organisation, o.Attrs.Level = s.Keys.TeamOf(ns.Labels), s.Keys.OrgOf(ns.Labels), s.levelOf(ns.Labels)
	}
	var pool v1alpha1.GPUPool
	err := r.client.Get(ctx, client.ObjectKey{Name: ga.Spec.Pool}, &pool)
	if err != nil && !apierrors.IsNotFound(err) {
		logf.FromContext(ctx).Error(err, "read the pool's pricing for the billing record; the record is not split meanwhile", "pool", ga.Spec.Pool)
		return o, nil
	}
	o.Attrs.Weights, _ = weightsAt(pool.Status.AppliedPricing, now)
	o.AttrsKnown = o.Attrs.Team != ""
	return o, pool.Status.AppliedPricing
}

// bill brings the reservation's record up to date from its stored status.
// It is called once the status is written (or needed no write). It returns
// when to look again: at the pool's next weight, or soon while the ledger is
// being rebuilt.
func (r *GPUReservationReconciler) bill(ctx context.Context, ga *v1alpha1.GPUReservation, ns *corev1.Namespace) (time.Duration, error) {
	be := r.backend()
	if be == nil {
		return 0, nil
	}
	if !be.ledger.Ready() {
		return ledgerWait, nil
	}
	now := time.Now()
	o, applied := r.observe(ctx, ga, ns, now)
	var wait time.Duration
	if _, next := weightsAt(applied, now); !next.IsZero() {
		wait = next.Sub(now)
	}
	rec, found := be.ledger.Get(ga.UID)
	if !found {
		if !o.Holding {
			return wait, nil
		}
		// A new record opens with the weights in force at its stored start;
		// a later weight then splits it.
		rec = r.newRecord(ctx, ga)
		open := o
		open.Attrs.Weights, _ = weightsAt(applied, o.HeldSince)
		var err error
		if rec, err = r.applyBilling(ctx, be, ga, rec, open); err != nil {
			return 0, err
		}
	}
	_, err := r.applyBilling(ctx, be, ga, rec, o)
	return wait, err
}

// endBilling closes the reservation's record at the stored end and sets its
// end reason. It is called before the finalizer goes: an error, or a ledger
// still being rebuilt (wait > 0), keeps the finalizer. A reservation that
// never held a GPU has nothing to write.
func (r *GPUReservationReconciler) endBilling(ctx context.Context, ga *v1alpha1.GPUReservation) (time.Duration, error) {
	be := r.backend()
	if be == nil {
		return 0, nil
	}
	if !be.ledger.Ready() {
		return ledgerWait, nil
	}
	ns := &corev1.Namespace{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: ga.Namespace}, ns); err != nil {
		ns = nil // only needed to open a record never written: then nothing opens
	}
	o, applied := r.observe(ctx, ga, ns, time.Now())
	o.Ending, o.EndReason = true, endReason(ga)
	rec, found := be.ledger.Get(ga.UID)
	if !found {
		var err error
		if rec, found, err = be.store.Get(ctx, ga.UID); err != nil {
			return 0, fmt.Errorf("read the billing record of %s/%s: %w", ga.Namespace, ga.Name, err)
		}
	}
	if !found {
		if !o.Holding {
			return 0, nil
		}
		// Held but never recorded (the ledger was not ready all along): open
		// at the stored start, then close.
		open := o
		open.Ending, open.EndReason = false, ""
		open.Attrs.Weights, _ = weightsAt(applied, o.HeldSince)
		var err error
		if rec, err = r.applyBilling(ctx, be, ga, r.newRecord(ctx, ga), open); err != nil {
			return 0, err
		}
		if rec.Version == "" {
			return 0, nil
		}
	}
	_, err := r.applyBilling(ctx, be, ga, rec, o)
	return 0, err
}

// applyBilling writes the record after observing o, when it changed, and
// keeps the ledger in step.
func (r *GPUReservationReconciler) applyBilling(ctx context.Context, be *billingBackend, ga *v1alpha1.GPUReservation,
	rec billing.Record, o billing.Observation) (billing.Record, error) {
	out, err := billing.Apply(ctx, be.store, rec, o)
	if errors.Is(err, billing.ErrConflict) && rec.Version != "" {
		// Deleted by a cluster administrator since it was stored: not
		// written again from the ledger, and no finalizer waits for it.
		if _, found, gerr := be.store.Get(ctx, rec.UID); gerr == nil && !found {
			be.ledger.Forget(rec.UID)
			logf.FromContext(ctx).Info("the billing record was deleted outside the controller; its history is not written again",
				"assignment", ga.Name, "namespace", ga.Namespace, "record", rec.UID)
			return billing.Record{}, nil
		}
	}
	if err != nil {
		return rec, fmt.Errorf("write the billing record of %s/%s: %w", ga.Namespace, ga.Name, err)
	}
	if out.Version == rec.Version {
		if o.Holding && !o.Ending && full(out) {
			r.recorder.Eventf(ga, corev1.EventTypeWarning, eventBillingSplitsExhausted,
				"the billing record has %d intervals, its maximum: this hold is not recorded", len(out.Intervals))
		}
		return out, nil
	}
	be.ledger.Set(out)
	if !exhausted(rec) && exhausted(out) {
		r.recorder.Eventf(ga, corev1.EventTypeWarning, eventBillingSplitsExhausted,
			"the billing record has %d intervals: it records no further change of team, organisation, level, kind or price until this hold ends",
			len(out.Intervals))
	}
	return out, nil
}

// exhausted tells whether the record's last interval ran out of splits.
func exhausted(r billing.Record) bool {
	n := len(r.Intervals)
	return n > 0 && r.Intervals[n-1].CloseReason == v1alpha1.UsageCloseSplitsExhausted
}

// full tells whether the record holds as many intervals as it may and none
// is open: a new hold cannot be recorded.
func full(r billing.Record) bool {
	n := len(r.Intervals)
	return n >= billing.MaxIntervals && !r.Intervals[n-1].Open()
}

// endReason is how the reservation ended: released for inactivity, expired,
// or deleted (by a user or an administrator: the object cannot tell, N9).
func endReason(ga *v1alpha1.GPUReservation) string {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
	switch {
	case c == nil || c.Status != metav1.ConditionTrue:
		return v1alpha1.UsageEndDeleted
	case c.Reason == reasonIdleReleased:
		return v1alpha1.UsageEndIdleReleased
	case c.Reason == v1alpha1.ReasonDurationElapsed:
		return v1alpha1.UsageEndExpired
	}
	return v1alpha1.UsageEndDeleted
}

// newRecord is the empty record of a reservation: its identity and what it
// holds, which never change once written. The memory of whole cards is the
// card memory the claim was made for (its annotation), else the pool's.
func (r *GPUReservationReconciler) newRecord(ctx context.Context, ga *v1alpha1.GPUReservation) billing.Record {
	rec := billing.Record{
		UID: ga.UID, Namespace: ga.Namespace, Name: ga.Name, Pool: ga.Spec.Pool,
		Model: ga.Status.Model, QuotaTeam: ga.Status.Team,
	}
	n, whole := ga.Spec.WholeCards()
	if !whole {
		size := ga.Spec.SliceSize()
		rec.Memory = size.Value()
		return rec
	}
	rec.Cards = int32(n) //nolint:gosec // G115: at most MaxWholeCards
	var cardMemory *resource.Quantity
	var claim resourcev1.ResourceClaim
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}, &claim); err == nil {
		if q, err := resource.ParseQuantity(claim.Annotations[AnnotationCardMemory]); err == nil {
			cardMemory = &q
		}
	}
	if cardMemory == nil {
		var pool v1alpha1.GPUPool
		if err := r.client.Get(ctx, client.ObjectKey{Name: ga.Spec.Pool}, &pool); err == nil {
			cardMemory = pool.Status.CardMemory
		}
	}
	if m, ok := quota.MemoryOf(ga, cardMemory); ok {
		rec.Memory = m.Value()
	}
	return rec
}

// billingKeeper is a leader Runnable: at start it rebuilds the ledger (the
// reconciles skip billing until then), then once a day it deletes the ended
// records past retention and closes the orphans: records left open after
// their reservation went without its finalizer.
type billingKeeper struct {
	r            *GPUReservationReconciler
	first, every time.Duration
	now          func() time.Time
}

// Start rebuilds the ledger, retrying, then runs the retention daily.
func (k *billingKeeper) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("billing-keeper")
	ctx = logf.IntoContext(ctx, log)
	be := k.r.backend()
	for retry := time.Second; ; retry = min(2*retry, ledgerRetryMax) {
		err := be.ledger.Rebuild(ctx, be.store, k.now())
		if err == nil {
			break
		}
		log.Error(err, "billing records are not written until the ledger is rebuilt; retrying", "retryIn", retry.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retry):
		}
	}
	log.Info("billing ledger rebuilt")
	timer := time.NewTimer(k.first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		k.run(ctx)
		timer.Reset(k.every)
	}
}

// run deletes the ended records whose last interval ended before the
// retention, and closes the orphans as Orphaned at the time they are found.
// A failure is logged and retried on the next run.
func (k *billingKeeper) run(ctx context.Context) {
	log := logf.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	be := k.r.backend()
	now := k.now()
	months := k.r.teamPublisher.Settings().RetentionMonths
	cur := billing.MonthOf(now)
	cutoff := billing.MonthOf(cur.Start().AddDate(0, -months, 0))
	var retired, orphans, failed int
	old, err := be.store.List(ctx, billing.Query{EndedBefore: &cutoff})
	if err != nil {
		log.Error(err, "list the billing records past retention")
		failed++
	}
	for _, rec := range old {
		if err := be.store.Delete(ctx, rec); err != nil {
			log.Error(err, "delete a billing record past retention", "record", rec.UID)
			failed++
			continue
		}
		retired++
	}
	notEnded, err := be.store.List(ctx, billing.Query{NotEnded: true})
	if err != nil {
		log.Error(err, "list the billing records not ended")
		failed++
	}
	for _, rec := range notEnded {
		var ga v1alpha1.GPUReservation
		err := k.r.apiReader.Get(ctx, client.ObjectKey{Namespace: rec.Namespace, Name: rec.Name}, &ga)
		if (err == nil && ga.UID == rec.UID) || (err != nil && !apierrors.IsNotFound(err)) {
			continue // its reservation lives, or cannot be read: not an orphan
		}
		closed, err := billing.Apply(ctx, be.store, rec, billing.Observation{Now: now, Ending: true, EndReason: v1alpha1.UsageEndOrphaned})
		if err != nil {
			log.Error(err, "close an orphaned billing record", "record", rec.UID)
			failed++
			continue
		}
		be.ledger.Set(closed)
		orphans++
		k.r.recorder.Eventf(&v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: k.r.cfg.PolicyParams.Namespace, Name: string(rec.UID)}},
			corev1.EventTypeWarning, eventBillingOrphaned,
			"reservation %s/%s is gone without its release: its billing record is closed now, an estimated end", rec.Namespace, rec.Name)
	}
	log.Info("billing retention run", "retentionMonths", months, "retired", retired, "orphansClosed", orphans, "failures", failed)
}
