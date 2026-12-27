package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/history"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// The usage histories of decision 38 (docs/architecture.md, section 5,
// "Usage history store"): the poller and the sizes publisher fold what they
// already read into in-memory slots (internal/history), and one leader-only
// writer stores the closed slots, at most one write per object per slot,
// none when nothing changed. Histories are read by name with the API reader
// and never cached (ClientOptions, F3, F8).

// The values of the kind label of the history metrics.
const (
	historyReservation = "reservation"
	historyCard        = "card"
	historyPool        = "pool"
)

// The values of the result label of opengpuaas_usage_history_writes_total.
const (
	historyWritten  = "written"
	historySkipped  = "skipped"
	historyConflict = "conflict"
	historyFailed   = "failed"
	historyDropped  = "dropped"
	historyCapped   = "capped"
)

const (
	// historySlack is added to the activity interval for the wake after a
	// slot's end (historySchedule): the time a poll takes.
	historySlack = 5 * time.Second
	// historyWriteTimeout bounds the reads and writes of one history.
	historyWriteTimeout = 10 * time.Second
	// cardHistoryAbsence is how long a card may be absent from the slices
	// before its history is deleted.
	cardHistoryAbsence = 24 * time.Hour
	// MaxCardHistories bounds the cards the writer keeps a history of: the
	// first ones, by the order of --pools and in a pool by the card's identity.
	// The portal goes by the same rule to say which cards have none.
	MaxCardHistories = 512
	// poolHistorySlots is the pool history's step in fine steps: an hour
	// at the default step.
	poolHistorySlots = 12
	// LabelPoolHash selects the card histories of one pool: a hash, as a
	// pool name may be longer than a label value.
	LabelPoolHash = "opengpuaas.io/pool-hash"
)

// historyDays are the pools' refusals and waits by day, counted by the
// reconciler and added to the pool histories by the writer. Building the
// reconciler starts them empty for its pools.
var historyDays atomic.Pointer[history.Days]

func init() {
	historyDays.Store(history.NewDays(nil, nil))
}

// reservationKey is a reservation's history: its object and what the object
// must say.
type reservationKey struct {
	Namespace, Name, Pool string
	UID                   types.UID
}

// cardKey is a card's history.
type cardKey struct {
	Name, Pool, ID, Node string
}

// cardRef is a card as the sizes publisher last saw it, with one of its
// devices to find its monitoring UUID.
type cardRef struct {
	driver, resourcePool, device string
	state                        int32
}

// historyWriter is the one writer of the usage histories.
type historyWriter struct {
	client       client.Client // writes, and reads of the cached GPUPools
	reader       client.Reader // uncached reads of the histories
	appNamespace string        // the cards' histories; "": none
	pools        []string
	step         time.Duration
	interval     time.Duration // the activity interval: the wake waits for its poll
	hasSource    bool          // an activity source is configured
	now          func() time.Time

	reservations *history.Accumulator[reservationKey]
	cards        *history.Accumulator[cardKey]
	poolSamples  *history.PoolSampler

	// mu guards what follows; it is never held across I/O.
	mu sync.Mutex
	// known are the cards of the last publish; seen when each card was last
	// published (at most MaxCardHistories).
	known map[cardKey]cardRef
	seen  map[cardKey]time.Time
	// live are the reservations measured at the last poll; sizes the size of
	// each history as this leader last wrote it, by kind.
	live         map[reservationKey]bool
	sizes        map[string]map[any]int
	cappedLogged bool
	// polled is set by the first poll since the election: live means
	// something only then.
	polled bool

	// ecc are the cards' counters of uncorrected ECC errors at the last poll
	// that read them, kept as long as seen keeps the card. Used by observe
	// alone (the poller's goroutine).
	ecc map[cardKey]eccCounter
}

// eccCounter is the counter of the card uuid.
type eccCounter struct {
	uuid  string
	count float64
}

func newHistoryWriter(c client.Client, reader client.Reader, cfg Config) *historyWriter {
	return &historyWriter{
		client: c, reader: reader, appNamespace: cfg.PolicyParams.Namespace, pools: cfg.Pools, step: cfg.HistoryStep,
		interval: cfg.Activity.Interval, hasSource: cfg.Activity.Source != ActivityNone, now: time.Now,
		reservations: history.NewAccumulator[reservationKey](cfg.HistoryStep, MaxActivityInterval),
		cards:        history.NewAccumulator[cardKey](cfg.HistoryStep, MaxActivityInterval),
		poolSamples:  history.NewPoolSampler(poolHistorySlots * cfg.HistoryStep),
		known:        map[cardKey]cardRef{}, seen: map[cardKey]time.Time{}, live: map[reservationKey]bool{},
		sizes: map[string]map[any]int{historyReservation: {}, historyCard: {}, historyPool: {}},
		ecc:   map[cardKey]eccCounter{},
	}
}

// NeedLeaderElection: the leader alone writes, as it alone polls.
func (w *historyWriter) NeedLeaderElection() bool { return true }

// Start wakes after each slot's end (historySchedule) and writes the closed
// slots until the next slot's end. A new leader starts from the stored
// objects: nothing is kept between processes.
func (w *historyWriter) Start(ctx context.Context) error {
	for _, k := range []string{historyReservation, historyCard, historyPool} {
		historyBytes.WithLabelValues(k).Set(0)
	}
	for {
		wake, deadline := historySchedule(w.now(), w.step, w.interval)
		t := time.NewTimer(time.Until(wake))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
		w.flush(ctx, deadline)
	}
}

// historySchedule is the next wake of the writer after now and the deadline
// of its writes. The wake is one activity interval (and historySlack) after
// the next slot's end, so the poll covering the slot's last seconds is in
// before the slot is written, but at most half a step after it; the
// deadline is the slot after's end, always after the wake.
func historySchedule(now time.Time, step, interval time.Duration) (wake, deadline time.Time) {
	boundary := now.Truncate(step).Add(step)
	return boundary.Add(min(interval+historySlack, step/2)), boundary.Add(step)
}

// flush writes every closed slot, one history at a time, until deadline;
// what is left waits for the next wake (under the pending bound).
func (w *historyWriter) flush(ctx context.Context, deadline time.Time) {
	now := w.now()
	w.count(historyReservation, historyDropped, w.reservations.Close(now, nil))
	w.count(historyCard, historyDropped, w.cards.Close(now, nil))
	w.poolSamples.Close(now)
	w.forgetAbsentCards(ctx, now)
	failed := 0
	late := func() bool { return w.now().After(deadline) || ctx.Err() != nil }

	// A reservation no longer measured (released, deleted, its namespace
	// gone) or a card no longer published gets no write, and its slots are
	// not kept: they could never be written, or only for the garbage
	// collector to delete again.
	w.mu.Lock()
	live := w.live
	known := make(map[cardKey]bool, len(w.known))
	for k := range w.known {
		known[k] = true
	}
	w.mu.Unlock()
	for k, pts := range w.reservations.Take() {
		switch {
		case !live[k]:
			w.count(historyReservation, historyDropped, len(pts))
		case late():
			w.count(historyReservation, historyDropped, w.reservations.Requeue(k, pts))
		case !w.writeReservation(ctx, k, pts):
			failed++
		}
	}
	for k, pts := range w.cards.Take() {
		switch {
		case !known[k]:
			w.count(historyCard, historyDropped, len(pts))
		case late():
			w.count(historyCard, historyDropped, w.cards.Requeue(k, pts))
		case !w.writeCard(ctx, k, pts):
			failed++
		}
	}
	hours := w.poolSamples.Take()
	days := historyDays.Load()
	for _, pool := range w.pools {
		// One write per pool per hour, at the hour's end: the day's counts
		// wait for it.
		pts := hours[pool]
		if len(pts) == 0 {
			continue
		}
		deltas := days.Take(pool)
		if late() || !w.writePool(ctx, pool, pts, deltas) {
			w.poolSamples.Requeue(pool, pts)
			days.Requeue(pool, deltas)
			if !late() {
				failed++
			}
		}
	}
	w.count(historyPool, historyDropped, days.TakeDropped())
	w.publishSizes()
	if failed > 0 {
		logf.FromContext(ctx).Info("some usage histories could not be written; their slots are retried at the next wake",
			"failed", failed, "metric", metricUsageHistoryWrites)
	}
}

func (w *historyWriter) count(kind, result string, n int) {
	if n > 0 {
		historyWrites.WithLabelValues(kind, result).Add(float64(n))
	}
}

// record counts a write's result and keeps the size written.
func (w *historyWriter) record(kind string, key any, result string, size int) {
	historyWrites.WithLabelValues(kind, result).Inc()
	if result == historyWritten {
		w.mu.Lock()
		w.sizes[kind][key] = size
		w.mu.Unlock()
	}
}

// publishSizes sets the bytes gauge, forgetting the reservations no longer
// measured.
func (w *historyWriter) publishSizes() {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Until a poll has run since the election, live says nothing: keep.
	for k := range w.sizes[historyReservation] {
		if rk, ok := k.(reservationKey); ok && w.polled && !w.live[rk] {
			delete(w.sizes[historyReservation], k)
		}
	}
	for kind, sizes := range w.sizes {
		total := 0
		for _, n := range sizes {
			total += n
		}
		historyBytes.WithLabelValues(kind).Set(float64(total))
	}
}

// writeReservation stores the slots of a reservation's history. It reports
// false on a failure, after giving the slots back.
// liveReservation tells whether a reservation of uid was measured at the
// last poll.
func (w *historyWriter) liveReservation(uid types.UID) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for k := range w.live {
		if k.UID == uid {
			return true
		}
	}
	return false
}

func (w *historyWriter) writeReservation(ctx context.Context, k reservationKey, pts []history.Closed) bool {
	ctx, cancel := context.WithTimeout(ctx, historyWriteTimeout)
	defer cancel()
	result, size, err := storeHistory(ctx, w, client.ObjectKey{Namespace: k.Namespace, Name: k.Name},
		func(h *v1alpha1.GPUUsageHistory) bool {
			return h.Spec.Reservation != nil && h.Spec.Reservation.UID == k.UID && h.Spec.Pool == k.Pool
		},
		// Another subject's history is replaced only by a live key, and
		// never when it is a live reservation's (one re-created under the
		// name): a dead key's slots are dropped instead.
		func(h *v1alpha1.GPUUsageHistory) bool {
			return w.liveReservation(k.UID) && (h.Spec.Reservation == nil || !w.liveReservation(h.Spec.Reservation.UID))
		},
		func(h *v1alpha1.GPUUsageHistory) {
			h.Namespace, h.Name = k.Namespace, k.Name
			h.Labels = map[string]string{LabelPartOf: PartOfValue}
			h.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation",
				Name: k.Name, UID: k.UID, Controller: ptr.To(true)}}
			h.Spec = v1alpha1.GPUUsageHistorySpec{Reservation: &v1alpha1.HistoryReservationRef{Name: k.Name, UID: k.UID}, Pool: k.Pool}
		},
		func(h *v1alpha1.GPUUsageHistory) bool { return w.put(&h.Spec, pts) })
	return w.done(ctx, historyReservation, k, result, size, err, func() int { return w.reservations.Requeue(k, pts) })
}

// writeCard stores the slots of a card's history, in the application
// namespace.
func (w *historyWriter) writeCard(ctx context.Context, k cardKey, pts []history.Closed) bool {
	ctx, cancel := context.WithTimeout(ctx, historyWriteTimeout)
	defer cancel()
	result, size, err := storeHistory(ctx, w, client.ObjectKey{Namespace: w.appNamespace, Name: k.Name},
		func(h *v1alpha1.GPUUsageHistory) bool {
			return h.Spec.Card != nil && h.Spec.Card.ID == k.ID && h.Spec.Card.Node == k.Node && h.Spec.Pool == k.Pool
		},
		nil, // the card moved: its history follows it
		func(h *v1alpha1.GPUUsageHistory) {
			h.Namespace, h.Name = w.appNamespace, k.Name
			h.Labels = map[string]string{LabelPartOf: PartOfValue, LabelPoolHash: shortHash(k.Pool)}
			h.Spec = v1alpha1.GPUUsageHistorySpec{Card: &v1alpha1.HistoryCardRef{ID: k.ID, Node: k.Node}, Pool: k.Pool}
		},
		func(h *v1alpha1.GPUUsageHistory) bool { return w.put(&h.Spec, pts) })
	return w.done(ctx, historyCard, k, result, size, err, func() int { return w.cards.Requeue(k, pts) })
}

func (w *historyWriter) put(spec *v1alpha1.GPUUsageHistorySpec, pts []history.Closed) bool {
	changed := false
	for _, p := range pts {
		changed = history.Put(spec, w.step, p.Slot, p.Point) || changed
	}
	return changed
}

// writePool stores a pool's hours and days in its GPUPoolHistory, owned by
// the pool's GPUPool. The caller gives everything back on false.
func (w *historyWriter) writePool(ctx context.Context, pool string, pts []history.PoolPoint, deltas []*history.DayDelta) bool {
	ctx, cancel := context.WithTimeout(ctx, historyWriteTimeout)
	defer cancel()
	var gp v1alpha1.GPUPool
	if err := w.client.Get(ctx, client.ObjectKey{Name: pool}, &gp); err != nil {
		return w.done(ctx, historyPool, pool, historyFailed, 0, fmt.Errorf("get GPUPool %s: %w", pool, err), nil)
	}
	step := poolHistorySlots * w.step
	result, size, err := storeHistory(ctx, w, client.ObjectKey{Name: pool},
		func(h *v1alpha1.GPUPoolHistory) bool {
			return len(h.OwnerReferences) == 1 && h.OwnerReferences[0].UID == gp.UID
		},
		nil, // the GPUPool re-created: its history starts again
		func(h *v1alpha1.GPUPoolHistory) {
			h.Name = pool
			h.Labels = map[string]string{LabelPartOf: PartOfValue}
			h.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUPool",
				Name: pool, UID: gp.UID, Controller: ptr.To(true)}}
		},
		func(h *v1alpha1.GPUPoolHistory) bool {
			changed := false
			for _, p := range pts {
				changed = history.PutHourly(&h.Spec.Hourly, step, p.Slot, p.Values) || changed
			}
			for _, d := range deltas {
				changed = history.AddDay(&h.Spec.Daily, d) || changed
			}
			return changed
		})
	return w.done(ctx, historyPool, pool, result, size, err, nil)
}

// done counts a store's result; a failed or conflicting one gives the slots
// back (requeue, nil when the caller does) and reports false.
func (w *historyWriter) done(ctx context.Context, kind string, key any, result string, size int, err error, requeue func() int) bool {
	w.record(kind, key, result, size)
	if result != historyFailed && result != historyConflict {
		return true
	}
	if requeue != nil {
		w.count(kind, historyDropped, requeue())
	}
	if err != nil {
		logf.FromContext(ctx).V(1).Info("write a usage history", "kind", kind, "history", fmt.Sprint(key), "error", err.Error())
	}
	return false
}

// storeHistory reads the stored object (uncached), replaces it when it is
// another subject's (a reservation or pool re-created under the name: the
// history is derived data) and replaceable allows it (nil: always; else the
// slots are dropped), merges the slots and writes only when they changed:
// create, or a merge patch under optimistic locking. A conflict reads and
// merges again, once; the merge rules make that safe.
func storeHistory[T any, PT interface {
	*T
	client.Object
}](ctx context.Context, w *historyWriter, key client.ObjectKey, current, replaceable func(PT) bool, fresh func(PT), merge func(PT) bool) (string, int, error) {
	for range 2 {
		obj := PT(new(T))
		exists := true
		if err := w.reader.Get(ctx, key, obj); apierrors.IsNotFound(err) {
			exists = false
		} else if err != nil {
			return historyFailed, 0, fmt.Errorf("get: %w", err)
		}
		if exists && !current(obj) {
			if replaceable != nil && !replaceable(obj) {
				return historyDropped, 0, nil
			}
			uid := obj.GetUID()
			if err := w.client.Delete(ctx, obj, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
				if apierrors.IsConflict(err) {
					continue
				}
				return historyFailed, 0, fmt.Errorf("delete the history of another subject: %w", err)
			}
			obj, exists = PT(new(T)), false
		}
		if !exists {
			fresh(obj)
		}
		before := obj.DeepCopyObject().(client.Object)
		if !merge(obj) && exists {
			return historySkipped, 0, nil
		}
		var err error
		if exists {
			err = w.client.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		} else {
			err = w.client.Create(ctx, obj)
		}
		switch {
		case err == nil:
			b, _ := json.Marshal(obj)
			return historyWritten, len(b), nil
		case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err):
			continue
		}
		return historyFailed, 0, err
	}
	return historyConflict, 0, nil
}

// observe is the poller's hand-off: the samples of the measured
// reservations, and the readings for the cards. It closes the slots that
// ended and drops the open slot of a reservation no longer measured. It
// takes no I/O.
func (w *historyWriter) observe(now time.Time, window time.Duration, measured map[reservationKey]bool,
	samples map[reservationKey]history.Sample, readings map[usage.Device]usage.Reading, devices usage.DeviceIndex, attrs usage.Attributes) {
	for k, s := range samples {
		w.count(historyReservation, historyDropped, w.reservations.Add(k, now, window, s))
	}
	w.count(historyReservation, historyDropped, w.reservations.Close(now, func(k reservationKey) bool { return measured[k] }))

	w.mu.Lock()
	w.live, w.polled = measured, true
	known := make(map[cardKey]cardRef, len(w.known))
	for k, c := range w.known {
		known[k] = c
	}
	for k := range w.ecc {
		if _, ok := w.seen[k]; !ok {
			delete(w.ecc, k)
		}
	}
	w.mu.Unlock()
	for k, s := range cardSamples(known, readings, devices, attrs) {
		c := known[k]
		uuid, _ := devices.CardUUID(c.driver, c.resourcePool, c.device, attrs)
		s.ECCUncorrected = w.newECCErrors(k, uuid, s.ECCUncorrected)
		w.count(historyCard, historyDropped, w.cards.Add(k, now, window, s))
	}
	w.count(historyCard, historyDropped, w.cards.Close(now, func(k cardKey) bool { _, ok := known[k]; return ok }))
}

// newECCErrors is what the counter of card k, the GPU uuid, gained since the
// last poll that read it; NaN when it was not read (the last value is kept,
// so an outage loses none) and at its first reading, which is the baseline:
// errors older than this process, or made while no controller ran, are not
// counted, and those of a slot not yet written are lost with the process. A
// counter lower than before was restarted: it counts from 0.
func (w *historyWriter) newECCErrors(k cardKey, uuid string, count float64) float64 {
	if math.IsNaN(count) {
		return count
	}
	last, ok := w.ecc[k]
	w.ecc[k] = eccCounter{uuid: uuid, count: count}
	switch {
	case !ok || last.uuid != uuid:
		return math.NaN()
	case count < last.count:
		return count
	}
	return count - last.count
}

// sample is the sizes publisher's hand-off: the cards of every pool and the
// pool figures of the hour. reservations is false when they could not be
// listed: the pools are then not sampled.
func (w *historyWriter) sample(now time.Time, pools map[string]*inventory.Pool, items []v1alpha1.GPUReservation, reservations bool) {
	if reservations {
		for _, name := range w.pools {
			if p := pools[name]; p != nil {
				w.poolSamples.Sample(name, now, poolValues(p, items, now, w.hasSource))
			}
		}
	}
	if w.appNamespace == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	known := map[cardKey]cardRef{}
	capped := 0
	for _, name := range w.pools {
		p := pools[name]
		if p == nil {
			continue
		}
		for i := range p.Cards {
			c := &p.Cards[i]
			if len(c.Members) == 0 {
				continue
			}
			k := cardKey{Name: CardHistoryName(name, c.ID), Pool: name, ID: truncate(c.ID, 128), Node: truncate(c.Node, maxNodeLength)}
			// The bound counts this publish's cards, not the absent ones
			// remembered for their deletion.
			if len(known) >= MaxCardHistories {
				capped++
				continue
			}
			w.seen[k] = now
			known[k] = cardRef{driver: p.Driver, resourcePool: c.Members[0].Pool, device: c.Members[0].Name, state: cardState(c)}
		}
	}
	w.known = known
	if capped > 0 {
		historyWrites.WithLabelValues(historyCard, historyCapped).Add(float64(capped))
		if !w.cappedLogged {
			w.cappedLogged = true
			logf.Log.WithName("history").Info("more cards than the card histories kept; the others have none",
				"max", MaxCardHistories, "metric", metricUsageHistoryWrites)
		}
	}
}

// forgetAbsentCards deletes the history of a card absent from the slices
// for cardHistoryAbsence.
func (w *historyWriter) forgetAbsentCards(ctx context.Context, now time.Time) {
	w.mu.Lock()
	var gone []cardKey
	for k, t := range w.seen {
		if now.Sub(t) > cardHistoryAbsence {
			gone = append(gone, k)
		}
	}
	w.mu.Unlock()
	for _, k := range gone {
		if err := w.deleteCardHistory(ctx, k); err != nil {
			continue // tried again at the next wake
		}
		w.mu.Lock()
		delete(w.seen, k)
		delete(w.sizes[historyCard], k)
		w.mu.Unlock()
	}
}

// deleteCardHistory deletes the history of the absent card k, only when the
// stored object still describes k: the same card on another node has the
// same name, and its live history is kept. The delete is conditioned on the
// UID read, so a history written again in between is kept too.
func (w *historyWriter) deleteCardHistory(ctx context.Context, k cardKey) error {
	ctx, cancel := context.WithTimeout(ctx, historyWriteTimeout)
	defer cancel()
	var h v1alpha1.GPUUsageHistory
	if err := w.reader.Get(ctx, client.ObjectKey{Namespace: w.appNamespace, Name: k.Name}, &h); err != nil {
		return client.IgnoreNotFound(err)
	}
	if c := h.Spec.Card; c == nil || c.ID != k.ID || c.Node != k.Node || h.Spec.Pool != k.Pool {
		return nil
	}
	uid := h.UID
	return client.IgnoreNotFound(w.client.Delete(ctx, &h, client.Preconditions{UID: &uid}))
}

// cardState is a card's state bits: unhealthy, withdrawn for maintenance.
func cardState(c *inventory.Card) int32 {
	s := v1alpha1.CardStateOK
	if c.Health != inventory.HealthOK {
		s |= v1alpha1.CardStateUnhealthy
	}
	if c.Withdrawn {
		s |= v1alpha1.CardStateMaintenance
	}
	return s
}

// CardHistoryName is the name of a card's history, in the application
// namespace: DNS-safe and bounded, whatever the pool and card identities.
// The portal finds a card's history by it.
func CardHistoryName(pool, id string) string { return "card-" + shortHash(pool+"/"+id) }

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

const mib = 1 << 20

// reservationSample is a reservation's sample from the readings of its
// devices (Lookup order): the memory summed, the utilisation the highest
// (as Fold), and power (summed) and temperature (the highest) only when
// every device is a whole card with the value: never for a slice. The Xid
// code and the ECC errors are the card's history's alone.
func reservationSample(rs []usage.Reading, devs []usage.Device) history.Sample {
	s := history.Sample{Power: math.NaN(), Temperature: math.NaN(), State: v1alpha1.NoReading, XidCode: math.NaN(), ECCUncorrected: math.NaN()}
	whole := len(rs) > 0 && len(devs) == len(rs)
	for _, d := range devs {
		whole = whole && d.Instance == ""
	}
	var mem int64
	power, temp := 0.0, math.NaN()
	for _, r := range rs {
		mem += max(r.PeakMemory, 0)
		s.Utilization = max(s.Utilization, r.AvgPercent)
		power += r.PowerWatts // NaN when one card has none
		if !math.IsNaN(r.TemperatureC) && (math.IsNaN(temp) || r.TemperatureC > temp) {
			temp = r.TemperatureC
		}
	}
	s.MemoryMiB = float64(mem) / mib
	if whole {
		s.Power, s.Temperature = power, temp
	}
	return s
}

// cardSamples are the cards' samples: a card's whole-GPU reading where there
// is one, else (MIG, where the exporter has no card-level memory or activity
// series) the sum of its slices' memory and the busiest slice's activity: the
// slices' mean would hide a card whose one slice is saturated, as the GPU
// utilisation of a whole card counts any work running, and a weight by size
// would need a size the readings do not give (the Pools page says "busiest
// slice"); its power, temperature, Xid code and ECC counter (the counter as
// read: observe makes it new errors), the card's own; its state. A reading
// without activity gives the errors alone. A card without any reading has a
// sample only when it is not in service, for its state.
func cardSamples(cards map[cardKey]cardRef, readings map[usage.Device]usage.Reading, devices usage.DeviceIndex, attrs usage.Attributes) map[cardKey]history.Sample {
	byUUID := map[string][]usage.Reading{}
	whole := map[string]usage.Reading{}
	for d, r := range readings {
		switch {
		case d.UUID == "":
		case d.Instance == "":
			whole[d.UUID] = r
		default:
			byUUID[d.UUID] = append(byUUID[d.UUID], r)
		}
	}
	out := map[cardKey]history.Sample{}
	for k, c := range cards {
		s := history.Sample{MemoryMiB: math.NaN(), Utilization: math.NaN(), Power: math.NaN(), Temperature: math.NaN(), State: c.state,
			XidCode: math.NaN(), ECCUncorrected: math.NaN()}
		// Only the card's UUID is needed: its member may be a slice whose GPU
		// instance no attribute gives (driver 0.5.1), which DevicesOf cannot
		// name, and the card's figure takes every slice read for the UUID.
		uuid, ok := devices.CardUUID(c.driver, c.resourcePool, c.device, attrs)
		var rs []usage.Reading
		card, isWhole := whole[uuid] // a card not named has no UUID, so none
		errorsAlone := isWhole && !card.HasActivity()
		if isWhole && !errorsAlone {
			rs = []usage.Reading{card}
		} else {
			rs = byUUID[uuid]
		}
		if len(rs) == 0 {
			if r, all := readings[usage.Device{}]; all && ok {
				rs = []usage.Reading{r}
			}
		}
		if len(rs) > 0 {
			var mem int64
			util := 0.0
			for _, r := range rs {
				mem += max(r.PeakMemory, 0)
				util = max(util, r.AvgPercent)
			}
			s.MemoryMiB, s.Utilization = float64(mem)/mib, util
			s.Power, s.Temperature = rs[0].PowerWatts, rs[0].TemperatureC
			s.XidCode, s.ECCUncorrected = rs[0].XidCode, rs[0].ECCUncorrected
		}
		switch {
		case errorsAlone:
			s.XidCode, s.ECCUncorrected = card.XidCode, card.ECCUncorrected
		case len(rs) == 0 && c.state == v1alpha1.CardStateOK:
			continue
		}
		out[k] = s
	}
	return out
}

// poolValues are a pool's capacity (its cards' memory), the memory its
// reservations hold, the part of it idle, the free memory of its unhealthy
// and withdrawn cards, and the part of the held memory not measured at now,
// in MiB (Rule 2: from the inventory).
func poolValues(p *inventory.Pool, items []v1alpha1.GPUReservation, now time.Time, hasSource bool) history.PoolValues {
	var v history.PoolValues
	for i := range p.Cards {
		c := &p.Cards[i]
		m, ok := c.Memory()
		if !ok {
			continue
		}
		v[0] += float64(m.Total.Value()) / mib
		if c.Health != inventory.HealthOK || c.Withdrawn {
			v[3] += float64(m.Free.Value()) / mib
		}
	}
	var cardMemory *resource.Quantity
	if q, ok := p.WholeCardMemory(); ok {
		cardMemory = &q
	}
	for i := range items {
		ga := &items[i]
		if ga.Spec.Pool != p.Name || !holdsDevices(ga) {
			continue
		}
		m, ok := quota.MemoryOf(ga, cardMemory)
		if !ok {
			continue
		}
		held := float64(m.Value()) / mib
		v[1] += held
		if meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionIdle) {
			v[2] += held
		}
		if unmeasured(ga, now, hasSource) {
			v[4] += held
		}
	}
	return v
}

// unmeasured tells that a reading the controller should have had for a
// reservation holding a device is missing: nothing found it active or idle. A
// reservation just made may not have been polled yet, unless there is no source
// to poll, and one being released is no longer measured: neither is an outage.
func unmeasured(ga *v1alpha1.GPUReservation, now time.Time, hasSource bool) bool {
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionIdle)
	return (c == nil || c.Status == metav1.ConditionUnknown) && measured(ga) &&
		(!hasSource || now.Sub(reservedAt(ga)) > MaxActivityInterval)
}
