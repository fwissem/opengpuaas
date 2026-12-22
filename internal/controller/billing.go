package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
// past retention and closes the orphans. A billing fault never holds a GPU
// past its end (design 1.4: the finalizer is the guarantee): the release
// waits for the record at most billingGrace, then publishes the end anyway.

const (
	// eventBillingSplitsExhausted: the record has no room for another
	// interval, so it stops following attribute changes.
	eventBillingSplitsExhausted = "BillingSplitsExhausted"
	// eventBillingOrphaned: a record found open after its reservation went
	// without its finalizer, closed at the time it was found (an estimate).
	eventBillingOrphaned = "BillingRecordOrphaned"
	// eventBillingHoldNotRecorded: a reservation held a GPU and its hold is
	// not in the billing record; the reason label of
	// metricBillingHoldNotRecorded says why.
	eventBillingHoldNotRecorded = "BillingHoldNotRecorded"

	// billingKeeperFirst and billingKeeperEvery pace the retention run.
	billingKeeperFirst = 10 * time.Minute
	billingKeeperEvery = 24 * time.Hour
	// ledgerRetryMax bounds the wait between two rebuilds of the ledger. A
	// rebuild itself is not bounded: until it is done the reconciles read
	// the records by name, so a large store only delays the keeper.
	ledgerRetryMax = time.Minute
	// billingGrace bounds the wait of a release for its hold to be recorded
	// (a store that refuses writes, attributes not read yet): past the later
	// of the deletion and the stop date by this much, the end is published
	// anyway with a BillingHoldNotRecorded Warning. billingRetry paces the
	// retries until then.
	billingGrace = 5 * time.Minute
	billingRetry = 15 * time.Second
	// pendingTrimRequeue is how soon a reconcile drops from the status the
	// pending closes the record has just written.
	pendingTrimRequeue = time.Second
	// pricingTimeout bounds each call made under SizesPublisher.pricing: the
	// read of a pool's prices for a record, and the write of its status. A
	// release waits for the lock at most about that long. Not shorter: a write
	// given up on may still land (livePrices).
	pricingTimeout = 10 * time.Second
)

// The values of the reason label of metricBillingHoldNotRecorded: why a
// hold is not in the billing record.
const (
	holdNoTeam            = "no_team"             // the namespace has no team
	holdNamespaceGone     = "namespace_gone"      // the namespace does not exist
	holdCardMemoryUnknown = "card_memory_unknown" // whole cards whose card memory is unknown
	holdRecordFull        = "record_full"         // the record holds its maximum of intervals
	holdStoreUnwritable   = "store_unwritable"    // the store failed until the grace ran out
	holdAttrsUnknown      = "attributes_unknown"  // the keys, the namespace or the pool unread until then
	holdRecordDeleted     = "record_deleted"      // a cluster administrator deleted the open record
	holdNoRecord          = "no_record"           // a hold ended (allocation lost) with no record
	holdPendingFull       = "pending_full"        // the end found status.pendingCloses full (decision 86)
	holdUnknown           = "unknown"             // none of the above: the record does not open
)

// holdReasons are the values of the reason label of
// metricBillingHoldNotRecorded, each served from zero.
var holdReasons = []string{
	holdNoTeam, holdNamespaceGone, holdCardMemoryUnknown, holdRecordFull, holdStoreUnwritable,
	holdAttrsUnknown, holdRecordDeleted, holdNoRecord, holdPendingFull, holdUnknown,
}

// billingBackend is the store of the records and the leader's ledger of it.
type billingBackend struct {
	store  billing.Store
	ledger *billing.Ledger
	// grace replaces billingGrace when set (tests).
	grace time.Duration
}

// record is the stored record of uid: the ledger's copy once the ledger is
// rebuilt, else a read of the store by name (cheap, and authoritative), so
// that no reservation waits for a rebuild.
func (be *billingBackend) record(ctx context.Context, uid types.UID) (billing.Record, bool, error) {
	if be.ledger.Ready() {
		rec, found := be.ledger.Get(uid)
		return rec, found, nil
	}
	rec, found, err := be.store.Get(ctx, uid)
	if err != nil {
		billingStoreUnwritable.WithLabelValues().Set(1)
		return rec, found, fmt.Errorf("read the billing record %s: %w", uid, err)
	}
	return rec, found, nil
}

// releaseDeadline is when a release stops waiting for the hold of ga to be
// recorded: the grace past the later of its deletion and its stop date.
func (be *billingBackend) releaseDeadline(ga *v1alpha1.GPUReservation) time.Time {
	at := time.Now()
	if ga.DeletionTimestamp != nil {
		at = ga.DeletionTimestamp.Time
	}
	if d := ga.Status.DeleteAfter; d != nil && d.After(at) {
		at = d.Time
	}
	grace := be.grace
	if grace <= 0 {
		grace = billingGrace
	}
	return at.Add(grace)
}

// backend is the billing backend, nil when billing is off (no application
// namespace: no --policy-params).
func (r *GPUReservationReconciler) backend() *billingBackend {
	if r.billing == nil {
		return nil
	}
	return r.billing.Load()
}

// readPricedPool is a pool as reader shows it, for its applied prices. One
// that does not exist is empty: its hours are unpriced. A failed read is an
// error, never taken for a pool without prices.
func readPricedPool(ctx context.Context, reader client.Reader, name string) (*v1alpha1.GPUPool, error) {
	pool := &v1alpha1.GPUPool{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, pool); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("%w: pool %s: %w", errPricesUnread, name, err)
	}
	return pool, nil
}

// errPricesUnread is a pool whose prices, or a team whose discounts, are not
// known now: a billing record waits for them.
var errPricesUnread = errors.New("the prices cannot be read")

// livePrices is the applied prices of a pool from the API server, for a
// write of a billing record: a closed interval is final, and the cache may
// be behind a price already applied, or a pool already there. The lock puts
// the read before or after a whole pass of the publisher over the prices,
// never between the time it gives a first sighting and its write: every
// price it does not show takes effect at the second of the read or later,
// after what the caller observed. While a write of the publisher that got no
// answer may still land it is an error. Only another version of the pool ends
// that (the publisher's next write, or any other change): no time does, since
// nothing says how long the API server may still work on the write. The price
// in force at latest, the latest time the record can take one
// (Observation.Latest), is noted before the lock goes, so that no pass takes
// it back while the record is written, nor when the answer of that write is
// lost. The discounts of the teams are read, waited for and noted the same
// way.
func (r *GPUReservationReconciler) livePrices(ctx context.Context, name string, latest time.Time, teamNames ...string) (*billing.Tariff, error) {
	p := r.sizesPublisher
	p.pricing.RLock()
	defer p.pricing.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, pricingTimeout) // from here: the wait for the lock takes none of it
	defer cancel()
	pool, err := readPricedPool(ctx, r.apiReader, name)
	if err != nil {
		return nil, err
	}
	if p.mayStillLand(name, pool.ResourceVersion) {
		return nil, fmt.Errorf("%w: pool %s: their last write got no answer and may still arrive, until the pool changes", errPricesUnread, name)
	}
	tariff := billing.NewTariff(pool.Status.AppliedPricing)
	inForce, _ := tariff.At(latest, billing.Attrs{})
	p.took.note(name, inForce.From)
	if err := p.readDiscounts(ctx, r.apiReader, tariff, latest, true, teamNames...); err != nil {
		return nil, err
	}
	return tariff, nil
}

// observe is the reservation as stored, seen at now. ns is the namespace as
// read by the reconcile, nil when it could not be: then nothing opens and no
// label splits (AttrsKnown false), as while the keys are unknown or the
// namespace has no team. The prices are the cache's: they tell when to look
// again and whether there is something to write; applyBilling writes at the
// live ones. They hold the discounts of the namespace's team and of billed,
// the team of the record's last interval, whose dates it follows until now.
// When they cannot be read the error says so and the record takes nothing
// from the observation (its Tariff is nil).
// A Lifetime that is no longer active splits back to Timed at now (no time
// is stored for that turn).
func (r *GPUReservationReconciler) observe(ctx context.Context, ga *v1alpha1.GPUReservation, ns *corev1.Namespace,
	now time.Time, billed string) (billing.Observation, error) {
	o := billing.Observation{Now: now, Attrs: billing.Attrs{Kind: v1alpha1.KindTimed}, PendingCloses: pendingHolds(ga),
		ClaimCreated: timeOf(ga.Status.ClaimCreated), HeldFrom: timeOf(ga.Status.HeldFrom)}
	held, since, afterPause := billedHold(ga)
	o.Holding, o.HeldSince = held, since.Time
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		o.Released = c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonWaitingForClaimDeletion
		o.Retaken = held && !afterPause && c.Reason == v1alpha1.ReasonClaimInUse
	}
	if e := ga.Status.HoldEndedAt; e != nil {
		o.HoldEndedAt = e.Time
	}
	// The pause is the end of the stretch before (decision 85); a hold that
	// ended while paused keeps it as holdEndedAt (setCondition).
	if p := ga.Status.BillingPausedAt; p != nil && (afterPause || !held && o.HoldEndedAt.Equal(p.Time)) {
		o.HoldEndedAt, o.Unhealthy = p.Time, true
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
		o.Attrs.Team = s.Keys.TeamOf(ns.Labels)
		o.Attrs.Organisation, o.Attrs.Level = s.Keys.OrgOf(ns.Labels), s.levelOf(ns.Labels)
	}
	o.AttrsKnown = o.Attrs.Team != ""
	pool, err := readPricedPool(ctx, r.client, ga.Spec.Pool)
	if err != nil {
		return o, err
	}
	tariff := billing.NewTariff(pool.Status.AppliedPricing)
	if err := r.sizesPublisher.readDiscounts(ctx, r.client, tariff, now, false, billed, o.Attrs.Team); err != nil {
		return o, err
	}
	o.Tariff = tariff
	return o, nil
}

// billedHold is the hold the billing record follows: condition Reserved
// True, less a pause of the current hold for an unhealthy card (decision 85,
// status.billingPausedAt): from the pause until condition CardHealthy turns
// True again. since is its start while held, else its end. afterPause is
// true when the current hold paused: billingPausedAt is then the end of its
// previous stretch. While the hold goes on, a pause is its own (setCondition
// drops the last hold's), and a card that is healthy recovered from it: no
// date is compared, since the clock can change during a hold (decision 103).
// Without a pause the billed hold is condition Reserved, as before decision
// 85.
func billedHold(ga *v1alpha1.GPUReservation) (held bool, since metav1.Time, afterPause bool) {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if c == nil {
		return false, metav1.Time{}, false
	}
	p := ga.Status.BillingPausedAt
	if c.Status != metav1.ConditionTrue || p == nil {
		return c.Status == metav1.ConditionTrue, c.LastTransitionTime, false
	}
	if h := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionCardHealthy); h != nil && h.Status == metav1.ConditionTrue {
		since = h.LastTransitionTime
		if toSecond(since.Time).Equal(toSecond(c.LastTransitionTime.Time)) {
			since = metav1.NewTime(since.Add(time.Second)) // the start names a stretch: it cannot be that of the one before
		}
		return true, since, true
	}
	return false, *p, true
}

// toSecond is t to the second, the precision the API stores.
func toSecond(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

// pauseBilling ends the billed hold of ga at the turn of its CardHealthy
// condition to False, just set (decision 85): in status.billingPausedAt and,
// for the billing record, in status.pendingCloses with close reason
// CardUnhealthy (finish warns when the list is full). It acts when the
// setting is on, or when the hold paused already (a hold that paused once
// pauses at every fault, whatever the setting now). turned: the condition
// turned now, so the fault is of this hold whatever its date, the second of
// the start included. One that was False already pauses only when dated after
// the start (the setting turned on during the fault): another is of before the
// hold, on a card that was unhealthy when it was given. held and since are the
// billed hold before the condition changed.
func pauseBilling(ga *v1alpha1.GPUReservation, on, turned, held bool, since metav1.Time, afterPause bool) {
	r := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	h := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionCardHealthy)
	if !held || !(on || afterPause) || r == nil || h == nil || h.Status != metav1.ConditionFalse {
		return
	}
	at := h.LastTransitionTime
	if !turned && !toSecond(at.Time).After(toSecond(r.LastTransitionTime.Time)) {
		return
	}
	ga.Status.BillingPausedAt = &at
	if len(ga.Status.PendingCloses) < v1alpha1.MaxPendingCloses {
		ga.Status.PendingCloses = append(ga.Status.PendingCloses,
			v1alpha1.PendingClose{Start: since, End: at, Reason: string(v1alpha1.UsageCloseCardUnhealthy), ClaimCreated: ga.Status.ClaimCreated,
				HeldFrom: ga.Status.HeldFrom})
	}
}

// bill brings the reservation's record up to date from its stored status.
// It is called once the status is written (or needed no write). It returns
// when to look again: at the pool's next price, or after billingRetry when
// the prices could not be read (the record waits for them, no event says
// when they can be).
func (r *GPUReservationReconciler) bill(ctx context.Context, ga *v1alpha1.GPUReservation,
	ns *corev1.Namespace) (time.Duration, error) {
	be := r.backend()
	if be == nil {
		return 0, nil
	}
	now := time.Now()
	var wait time.Duration
	rec, found, recErr := be.record(ctx, ga.UID)
	o, err := r.observe(ctx, ga, ns, now, rec.Team())
	if err != nil {
		logf.FromContext(ctx).Error(err, "the billing record waits for the prices of its pool", "assignment", ga.Name,
			"namespace", ga.Namespace, "retryIn", billingRetry.String())
		wait = billingRetry
	} else {
		billed := o.Attrs
		if !o.AttrsKnown {
			billed.Team = rec.Team()
		}
		if _, next := o.Tariff.At(now, billed); !next.IsZero() {
			wait = next.Sub(now)
		}
	}
	if recErr != nil {
		return wait, recErr
	}
	if found {
		// A record deleted outside the controller comes back empty: while
		// the hold goes on, a new one opens at its stored start.
		if rec, err = r.applyBilling(ctx, be, ga, rec, o); err != nil {
			return wait, err
		}
	}
	if rec.Version == "" && o.Holding {
		if rec, err = r.openRecord(ctx, be, ga, o); err != nil || rec.Version == "" {
			return wait, err
		}
		if rec, err = r.applyBilling(ctx, be, ga, rec, o); err != nil {
			return wait, err
		}
	}
	// The record now shows a pending close: the next reconcile drops it
	// from the status (trimPending).
	if rec.Version != "" && slices.ContainsFunc(o.PendingCloses, func(h billing.Hold) bool { return billing.Settled(rec, o, h) }) &&
		(wait == 0 || wait > pendingTrimRequeue) {
		wait = pendingTrimRequeue
	}
	return wait, nil
}

// billOrRetry is bill for a reconcile that must go on whatever the record:
// an error is logged and counted (metricBillingUpdateErrors) and retried at
// billingRetry, instead of failing the reconcile, whose backoff would delay
// the expiry, the idle release and the release deadline.
func (r *GPUReservationReconciler) billOrRetry(ctx context.Context, ga *v1alpha1.GPUReservation, ns *corev1.Namespace) time.Duration {
	wait, err := r.bill(ctx, ga, ns)
	logUndated(ctx, r.dateHolds(ctx, ga))
	if err != nil {
		billingUpdateErrors.Inc()
		logf.FromContext(ctx).Error(err, "the billing record is not brought up to date; retrying", "assignment", ga.Name,
			"namespace", ga.Namespace, "retryIn", billingRetry.String())
		return billingRetry
	}
	return wait
}

// dateHolds dates by the API server's clock the turns of ga that the billing
// record does not show (decision 103): on each ended hold, by when its end was
// stored; on one that began, the earliest it can have (dateStart). The date is
// that of the last status write, which is the turn's own while nothing was
// written since. So it runs before a reconcile writes anything, for a
// controller that stopped after the turn, and after the billing, for a record
// that could not be written: it can be written days later, and its own time
// then says nothing about a wrong turn. While the record takes each turn at
// once nothing is read or written here. The caller at the start of a reconcile
// stops at an error, or the date would be lost.
func (r *GPUReservationReconciler) dateHolds(ctx context.Context, ga *v1alpha1.GPUReservation) error {
	be := r.backend()
	undated := func(p v1alpha1.PendingClose) bool { return p.StoredAt == nil }
	held, since, _ := billedHold(ga)
	if be == nil || !(held && ga.Status.StartUndated) && !slices.ContainsFunc(ga.Status.PendingCloses, undated) {
		return nil
	}
	rec, _, err := be.record(ctx, ga.UID)
	o := billing.Observation{PendingCloses: pendingHolds(ga), ClaimCreated: timeOf(ga.Status.ClaimCreated), Holding: held, HeldSince: since.Time}
	var ended []int
	for i, h := range o.PendingCloses {
		if undated(ga.Status.PendingCloses[i]) && (err != nil || !billing.Settled(rec, o, h)) {
			ended = append(ended, i)
		}
	}
	began := held && ga.Status.StartUndated && (err != nil || !rec.HoldOpen(since.Time))
	if len(ended) == 0 && !began {
		return nil
	}
	at := statusWritten(ga)
	if at == nil { // from the cache, which does not keep it
		live := &v1alpha1.GPUReservation{}
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(ga), live); err != nil {
			return fmt.Errorf("read when the status of %s/%s was written: %w", ga.Namespace, ga.Name, err)
		}
		if live.ResourceVersion != ga.ResourceVersion {
			return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("gpureservations").GroupResource(), ga.Name, errors.New("changed since read"))
		}
		if at = statusWritten(live); at == nil {
			return nil // the API server does not say
		}
	}
	orig := ga.DeepCopy()
	for _, i := range ended {
		ga.Status.PendingCloses[i].StoredAt = at.DeepCopy()
	}
	if behind := began && dateStart(ga, at.Time); len(ended) == 0 && !behind {
		return nil
	}
	return r.storeDates(ctx, orig, ga)
}

// dateStart sets the earliest time the billed hold of ga can have begun, when
// the controller's clock was behind: the status write at at began it, so it
// began within the reconcile before. Its start is then too early, and a claim
// that waited for a GPU does not show it. It tells whether the clock was.
func dateStart(ga *v1alpha1.GPUReservation, at time.Time) bool {
	_, since, _ := billedHold(ga)
	from := metav1.NewTime(at.Add(-reconcileTimeout))
	if !from.After(since.Add(time.Minute)) {
		return false
	}
	ga.Status.HeldFrom = &from
	return true
}

// storeDates writes the dates set on ga since orig. The write is a later one,
// so its own date no longer tells the start (status.startUndated). When it
// fails ga keeps them: the billing of this reconcile takes them all the same.
func (r *GPUReservationReconciler) storeDates(ctx context.Context, orig, ga *v1alpha1.GPUReservation) error {
	ga.Status.StartUndated = false
	stored := ga.DeepCopy()
	if err := r.client.Status().Patch(ctx, stored, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("store the API server's dates of the holds of %s/%s: %w", ga.Namespace, ga.Name, err)
	}
	stored.DeepCopyInto(ga)
	return nil
}

// logUndated logs a dateHolds that failed after the billing: the next
// reconcile tries again.
func logUndated(ctx context.Context, err error) {
	if err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
		logf.FromContext(ctx).Error(err, "the holds the billing record does not show are not dated; retrying")
	}
}

// stretchStarted tells whether a billed hold (billedHold) began between orig
// and ga: a GPU was given, or its card recovered from a pause.
func stretchStarted(orig, ga *v1alpha1.GPUReservation) bool {
	wasHeld, was, _ := billedHold(orig)
	held, since, _ := billedHold(ga)
	return held && (!wasHeld || !since.Equal(&was))
}

// statusWritten is when the status of ga was last written, by the API
// server's clock; nil when ga does not say.
func statusWritten(ga *v1alpha1.GPUReservation) *metav1.Time {
	var last *metav1.Time
	for _, f := range ga.ManagedFields {
		if f.Subresource == "status" && f.Time != nil && (last == nil || last.Before(f.Time)) {
			last = f.Time
		}
	}
	return last
}

// openRecord writes the new record of the reservation, opened at the stored
// start. Nothing is written (Version stays "") while the attributes or the
// prices are not known, or the memory held is not: whole cards whose card
// memory is unknown.
func (r *GPUReservationReconciler) openRecord(ctx context.Context, be *billingBackend, ga *v1alpha1.GPUReservation,
	o billing.Observation) (billing.Record, error) {
	rec := r.newRecord(ctx, ga)
	if rec.Memory == 0 {
		return rec, nil
	}
	open := o
	open.Ending, open.EndReason = false, ""
	return r.applyBilling(ctx, be, ga, rec, open)
}

// billBeforeRelease brings the record up to date, opening it at the stored
// start if no reconcile did, before the release publishes the end of the
// hold: once Reserved is False the start is stored nowhere. It returns how
// long to wait before publishing: 0 to publish now. A store that refuses
// writes while the record can be read does not make it wait: the release's
// pending close keeps the hold (decision 86). Only a fault that may pass (a
// store error with no record, or none readable; the keys, the namespace or
// the pool not read) makes it wait, and never past the release deadline:
// then, as for a hold that
// cannot be recorded (no team, unknown card memory, a full record), the end
// is published with a BillingHoldNotRecorded Warning. A GPU is never held
// for its billing.
func (r *GPUReservationReconciler) billBeforeRelease(ctx context.Context, ga *v1alpha1.GPUReservation) time.Duration {
	be := r.backend()
	billed, since, _ := billedHold(ga)
	if be == nil || !billed {
		return 0 // nothing held, or paused for an unhealthy card (decision 85): nothing to bill
	}
	log := logf.FromContext(ctx)
	ns, nsErr := r.readNamespace(ctx, ga.Namespace)
	// Its wait is for the next weight: not a gate here.
	_, billErr := r.bill(ctx, ga, ns)
	rec, found, readErr := be.record(ctx, ga.UID)
	// An open interval of another hold is an earlier one's, whose close was
	// missed (decision 78), not this one's.
	if readErr == nil && found && rec.HoldOpen(since.Time) {
		if billErr != nil {
			log.Error(billErr, "the billing record could not be brought up to date before the release; its hold is open in it, "+
				"so the release goes on and the close follows at the stored end", "assignment", ga.Name, "namespace", ga.Namespace)
		}
		return 0
	}
	reason, passing := r.unrecordedReason(ctx, ga, ns, nsErr, rec, found, errors.Join(billErr, readErr))
	if billErr != nil && readErr == nil && found && !rec.Full() {
		// No wait (owner, 13 Dec 2026): the end goes to status.pendingCloses
		// with the release (finish warns if the list is full), and the record
		// writes this hold once the store answers (decision 86).
		log.Info("the end is published before the billing record shows the hold; the record writes it once the store answers",
			"assignment", ga.Name, "namespace", ga.Namespace, "error", billErr)
		return 0
	}
	if passing {
		if left := time.Until(be.releaseDeadline(ga)); left > 0 {
			log.Info("the release waits for the hold to be recorded in the billing record", "assignment", ga.Name,
				"namespace", ga.Namespace, "reason", reason, "error", errors.Join(billErr, readErr, nsErr), "publishedIn", left.String())
			return min(max(left, time.Second), billingRetry)
		}
	}
	r.holdNotRecorded(ctx, ga, reason)
	return 0
}

// unrecordedReason says why the hold of ga did not open in its record, and
// whether the fault may pass (a retry may record it). ns and nsErr are the
// namespace as read (nil and nil: it does not exist), writeErr the error of
// bringing the record up to date.
func (r *GPUReservationReconciler) unrecordedReason(ctx context.Context, ga *v1alpha1.GPUReservation, ns *corev1.Namespace,
	nsErr error, rec billing.Record, found bool, writeErr error) (reason string, passing bool) {
	s, keysKnown := r.teamPublisher.inForce()
	var pool v1alpha1.GPUPool
	poolErr := r.client.Get(ctx, client.ObjectKey{Name: ga.Spec.Pool}, &pool)
	switch {
	case errors.Is(writeErr, errPricesUnread):
		return holdAttrsUnknown, true
	case writeErr != nil:
		return holdStoreUnwritable, true
	case nsErr != nil || !keysKnown || (poolErr != nil && !apierrors.IsNotFound(poolErr)):
		return holdAttrsUnknown, true
	case found && rec.Full():
		return holdRecordFull, false
	case ns == nil:
		return holdNamespaceGone, false
	case s.Keys.TeamOf(ns.Labels) == "":
		return holdNoTeam, false
	case r.newRecord(ctx, ga).Memory == 0:
		return holdCardMemoryUnknown, false
	}
	return holdUnknown, false
}

// holdNotRecorded says, in the log, with a Warning event and in
// metricBillingHoldNotRecorded, that the reservation held a GPU that its
// billing record does not show, and why.
func (r *GPUReservationReconciler) holdNotRecorded(ctx context.Context, ga *v1alpha1.GPUReservation, reason string) {
	msg := "the GPU this reservation held is not in its billing record: " + holdReasonText(reason)
	logf.FromContext(ctx).Error(errors.New("billing hold not recorded"), msg,
		"assignment", ga.Name, "namespace", ga.Namespace, "reason", reason)
	r.recorder.Event(ga, corev1.EventTypeWarning, eventBillingHoldNotRecorded, msg)
	billingHoldNotRecorded.WithLabelValues(reason).Inc()
}

// trimPending drops from status.pendingCloses the holds the billing record
// needs nothing more from (billing.Settled): written, stale, or that the
// record cannot take. It runs before the reconcile changes the status, so a
// settled hold never takes the room of a new end. A record that cannot be
// read trims nothing. A record never written keeps the holds while a hold
// goes on (its record opens with them), and drops them otherwise: nothing
// would write them, and the release said so (billBeforeRelease). Without
// billing the list is cleared.
func (r *GPUReservationReconciler) trimPending(ctx context.Context, ga *v1alpha1.GPUReservation) {
	if len(ga.Status.PendingCloses) == 0 {
		return
	}
	be := r.backend()
	if be == nil {
		ga.Status.PendingCloses = nil
		return
	}
	rec, found, err := be.record(ctx, ga.UID)
	if err != nil {
		return
	}
	o := billing.Observation{PendingCloses: pendingHolds(ga), ClaimCreated: timeOf(ga.Status.ClaimCreated)}
	held, since, _ := billedHold(ga)
	o.Holding, o.HeldSince = held, since.Time
	if !found {
		if !o.Holding {
			ga.Status.PendingCloses = nil
		}
		return
	}
	var keep []v1alpha1.PendingClose
	for i, h := range o.PendingCloses {
		if !billing.Settled(rec, o, h) {
			keep = append(keep, ga.Status.PendingCloses[i])
		}
	}
	ga.Status.PendingCloses = keep
}

// pendingHolds is status.pendingCloses for the billing record.
func pendingHolds(ga *v1alpha1.GPUReservation) []billing.Hold {
	holds := make([]billing.Hold, 0, len(ga.Status.PendingCloses))
	for _, p := range ga.Status.PendingCloses {
		holds = append(holds, billing.Hold{Start: p.Start.Time, End: p.End.Time, Reason: v1alpha1.UsageCloseReason(p.Reason),
			ClaimCreated: timeOf(p.ClaimCreated), StoredAt: timeOf(p.StoredAt), HeldFrom: timeOf(p.HeldFrom)})
	}
	return holds
}

// endNotKept tells whether a billed hold (billedHold) ended between orig and
// ga without its end being added to status.pendingCloses: the list was full.
func endNotKept(orig, ga *v1alpha1.GPUReservation) bool {
	wasHeld, start, _ := billedHold(orig)
	held, end, _ := billedHold(ga)
	return wasHeld && !held && !slices.ContainsFunc(ga.Status.PendingCloses, func(p v1alpha1.PendingClose) bool {
		return p.Start.Equal(&start) && p.End.Equal(&end)
	})
}

// holdReasonText is the reason of metricBillingHoldNotRecorded in words.
func holdReasonText(reason string) string {
	switch reason {
	case holdNoTeam:
		return "its namespace has no team"
	case holdNamespaceGone:
		return "its namespace does not exist"
	case holdCardMemoryUnknown:
		return "the card memory of its whole cards is unknown"
	case holdRecordFull:
		return "the record holds its maximum of intervals"
	case holdStoreUnwritable:
		return "the record could not be written before the release deadline"
	case holdAttrsUnknown:
		return "its team, namespace or pool could not be read before the release deadline"
	case holdRecordDeleted:
		return "its record was deleted outside the controller while the hold was open"
	case holdNoRecord:
		return "it has no record"
	case holdPendingFull:
		return fmt.Sprintf("the billing store failed for %d holds in a row, the most whose ends are kept until it answers",
			v1alpha1.MaxPendingCloses)
	}
	return "the record did not open"
}

// readNamespace is the namespace from the cache: nil and no error when it
// does not exist, an error when it could not be read.
func (r *GPUReservationReconciler) readNamespace(ctx context.Context, name string) (*corev1.Namespace, error) {
	ns := &corev1.Namespace{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read namespace %s: %w", name, err)
	}
	return ns, nil
}

// namespaceOrNil is the namespace from the cache, nil when it cannot be
// read: then the record neither opens nor splits.
func (r *GPUReservationReconciler) namespaceOrNil(ctx context.Context, name string) *corev1.Namespace {
	ns, _ := r.readNamespace(ctx, name)
	return ns
}

// endBilling closes the reservation's record at the stored end and sets its
// end reason. It is called before the finalizer goes, once the GPU is
// released: an error keeps the finalizer. An ended record never changes, so
// it waits for the prices when they cannot be read. A reservation that never
// held a GPU has nothing to write.
func (r *GPUReservationReconciler) endBilling(ctx context.Context, ga *v1alpha1.GPUReservation) error {
	be := r.backend()
	if be == nil {
		return nil
	}
	rec, found, err := be.record(ctx, ga.UID)
	if err == nil && !found && be.ledger.Ready() {
		rec, found, err = be.store.Get(ctx, ga.UID) // the ledger may miss it (a record older than its months)
	}
	if err != nil {
		return fmt.Errorf("read the billing record of %s/%s: %w", ga.Namespace, ga.Name, err)
	}
	// The namespace is only needed to open a record never written.
	o, priceErr := r.observe(ctx, ga, r.namespaceOrNil(ctx, ga.Namespace), time.Now(), rec.Team())
	o.Ending, o.EndReason = true, endReason(ga)
	if !found && !o.Holding {
		// A published release already said so (billBeforeRelease): one
		// Warning per hold.
		if heldAGPU(ga) && !o.Released {
			r.holdNotRecorded(ctx, ga, holdNoRecord)
		}
		return nil
	}
	if priceErr != nil && !rec.Ended() {
		return fmt.Errorf("end the billing record of %s/%s: %w", ga.Namespace, ga.Name, priceErr)
	}
	if !found {
		// Held but never recorded: open at the stored start, then close.
		if rec, err = r.openRecord(ctx, be, ga, o); err != nil {
			return err
		}
		if rec.Version == "" {
			r.holdNotRecorded(ctx, ga, holdUnknown)
			return nil
		}
	}
	// A pending hold that must open while the attributes are unknown is not
	// written, and the record ends without it.
	blocked := billing.Blocked(rec, o)
	if _, err = r.applyBilling(ctx, be, ga, rec, o); err == nil && blocked {
		r.holdNotRecorded(ctx, ga, holdAttrsUnknown)
	}
	return err
}

// applyBilling writes the record after observing o, when it changed, and
// keeps the ledger in step. A write takes the live prices (livePrices): one
// read of the pool and of the GPUTeam of each team per write of a record,
// none for a record that needs none.
func (r *GPUReservationReconciler) applyBilling(ctx context.Context, be *billingBackend, ga *v1alpha1.GPUReservation,
	rec billing.Record, o billing.Observation) (billing.Record, error) {
	if _, changed := billing.Next(rec, o); changed {
		live, err := r.livePrices(ctx, rec.Pool, o.Latest(), rec.Team(), o.Attrs.Team)
		if err != nil {
			return rec, fmt.Errorf("write the billing record of %s/%s: %w", ga.Namespace, ga.Name, err)
		}
		o.Tariff = live
	}
	out, err := billing.Apply(ctx, be.store, rec, o)
	if errors.Is(err, billing.ErrGone) {
		// Deleted by a cluster administrator since it was stored: its
		// history is not written again from the ledger and no finalizer
		// waits for it. While the reservation still holds a GPU, bill opens
		// a new record at the stored start of the hold; when the write was
		// to close the hold (its end is stored), the hold is not recorded
		// again, and the Warning says so once: the record is forgotten.
		be.ledger.Forget(rec.UID)
		logf.FromContext(ctx).Info("the billing record was deleted outside the controller; its history is not written again",
			"assignment", ga.Name, "namespace", ga.Namespace, "record", rec.UID)
		if n := len(rec.Intervals); (o.Ending || !o.Holding) && n > 0 && rec.Intervals[n-1].Open() {
			r.holdNotRecorded(ctx, ga, holdRecordDeleted)
		}
		return billing.Record{}, nil
	}
	if err != nil {
		if !errors.Is(err, billing.ErrConflict) {
			billingStoreUnwritable.WithLabelValues().Set(1)
		}
		return rec, fmt.Errorf("write the billing record of %s/%s: %w", ga.Namespace, ga.Name, err)
	}
	if out.Version != rec.Version {
		billingStoreUnwritable.WithLabelValues().Set(0)
	}
	if out.Version == rec.Version {
		if o.Holding && !o.Ending && out.Full() {
			r.recorder.Eventf(ga, corev1.EventTypeWarning, eventBillingSplitsExhausted,
				"the billing record has %d intervals, its maximum: this hold is not recorded", len(out.Intervals))
		}
		return out, nil
	}
	be.ledger.Set(out)
	if !exhausted(rec) && exhausted(out) {
		billingSplitsExhausted.Inc()
		r.recorder.Eventf(ga, corev1.EventTypeWarning, eventBillingSplitsExhausted,
			"the billing record has %d intervals: it records no further change of team, organisation, level, kind or price "+
				"until this hold ends", len(out.Intervals))
	}
	return out, nil
}

// exhausted tells whether the record's last interval ran out of splits.
func exhausted(r billing.Record) bool {
	n := len(r.Intervals)
	return n > 0 && r.Intervals[n-1].CloseReason == v1alpha1.UsageCloseSplitsExhausted
}

// heldAGPU tells, from the status, whether the reservation held a device
// until its last hold (a lost allocation clears both).
func heldAGPU(ga *v1alpha1.GPUReservation) bool {
	return ga.Status.Device != "" || ga.Status.Model != ""
}

// endReason is how the reservation ended: reclaimed (the controller applied
// Reclaim now: condition Reclaimed, never the annotation alone), released
// for inactivity, expired, or deleted (by a user or an administrator: the
// object cannot tell, N9).
func endReason(ga *v1alpha1.GPUReservation) v1alpha1.UsageEndReason {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionExpired)
	switch {
	case reclaimApplied(ga):
		return v1alpha1.UsageEndReclaimed
	case c == nil || c.Status != metav1.ConditionTrue:
		return v1alpha1.UsageEndDeleted
	case c.Reason == v1alpha1.ReasonIdleReleased:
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
		Model: ga.Status.Model, Node: ga.Status.Node, QuotaTeam: ga.Status.Team, Created: ga.CreationTimestamp.UTC(),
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
// reconciles read the records by name until then), then once a day it
// deletes the ended records past retention and closes the orphans: records
// left open after their reservation went without its finalizer.
type billingKeeper struct {
	r            *GPUReservationReconciler
	first, every time.Duration
	now          func() time.Time
}

// NeedLeaderElection: the keeper and the ledger it rebuilds are the
// leader's only (design 1.4).
func (*billingKeeper) NeedLeaderElection() bool { return true }

// Start rebuilds the ledger, retrying, then runs the retention daily.
func (k *billingKeeper) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("billing-keeper")
	ctx = logf.IntoContext(ctx, log)
	be := k.r.backend()
	billingLedgerReady.WithLabelValues().Set(0)
	for retry := time.Second; ; retry = min(2*retry, ledgerRetryMax) {
		// Not bounded in time: a large store takes as long as its pages do,
		// and the reconciles do not wait for it.
		err := be.ledger.Rebuild(ctx, be.store, k.now())
		if err == nil {
			break
		}
		log.Error(err, "the billing ledger is not rebuilt (the records are read by name meanwhile; no retention run until then); retrying",
			"retryIn", retry.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retry):
		}
	}
	billingLedgerReady.WithLabelValues().Set(1)
	log.Info("billing ledger rebuilt")
	// The churn limit counts the reservations that held a GPU within the
	// hour, deleted before this start included, once the informer has
	// listed the reservations that still exist.
	for !k.r.seedCreations(be.ledger, k.now()) {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	timer := time.NewTimer(k.first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		timer.Reset(k.wait(k.run(ctx)))
	}
}

// wait is the time to the next run after one with that many failures: an
// orphan left open is billed until it is closed, so not a whole day.
func (k *billingKeeper) wait(failed int) time.Duration {
	if failed > 0 {
		return min(k.first, k.every)
	}
	return k.every
}

// run deletes the ended records whose last interval ended before the
// retention, and closes the orphans as Orphaned at the time they are found.
// A failure is logged and counted in the result, for an earlier next run.
func (k *billingKeeper) run(ctx context.Context) (failed int) {
	log := logf.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	be := k.r.backend()
	now := k.now()
	months := k.r.teamPublisher.Settings().RetentionMonths
	cur := billing.MonthOf(now)
	cutoff := billing.MonthOf(cur.Start().AddDate(0, -months, 0))
	var retired, orphans int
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
		be.ledger.Forget(rec.UID)
		retired++
		billingRecordsRetired.Inc()
	}
	// The ledger keeps the current and the previous month only.
	pruned := be.ledger.Prune(cur.Prev().Start())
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
		orphaned := billing.Observation{Now: now, Ending: true, EndReason: v1alpha1.UsageEndOrphaned}
		if orphaned.Tariff, err = k.r.livePrices(ctx, rec.Pool, now, rec.Team()); err != nil {
			log.Error(err, "an orphaned billing record stays open until the next run", "record", rec.UID)
			failed++
			continue
		}
		closed, err := billing.Apply(ctx, be.store, rec, orphaned)
		if err != nil {
			log.Error(err, "close an orphaned billing record", "record", rec.UID)
			failed++
			continue
		}
		be.ledger.Set(closed)
		// A release that raced the list ended the record itself: no orphan.
		if closed.EndReason != v1alpha1.UsageEndOrphaned || closed.Version == rec.Version {
			continue
		}
		orphans++
		billingOrphansClosed.Inc()
		record := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{
			Namespace: k.r.cfg.PolicyParams.Namespace, Name: string(rec.UID)}}
		k.r.recorder.Eventf(record, corev1.EventTypeWarning, eventBillingOrphaned,
			"reservation %s/%s is gone without its release: its billing record is closed now, an estimated end",
			rec.Namespace, rec.Name)
	}
	log.Info("billing retention run", "retentionMonths", months, "retired", retired, "prunedFromLedger", pruned,
		"orphansClosed", orphans, "failures", failed)
	return failed
}
