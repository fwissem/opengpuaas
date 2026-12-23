package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The publisher also keeps one GPUPool per listed pool: it creates the
// missing ones and writes the status of all of them from the inventories it
// has just built (Rule 2: the figures come only from inventory.Build). It
// never writes a spec; a deleted object is recreated with the defaults, its
// default taken from the newPoolsDefault setting.

// maxReadableLength bounds status.readableName and the info metric's name.
const maxReadableLength = 128

// catalogOf is the one-pool catalog of a GPUPool object and its inventory
// (nil when its DeviceClass is missing), which names the pool and its devices.
// The object exists, so the new-pools default does not apply.
func catalogOf(obj *v1alpha1.GPUPool, inv *inventory.Pool) *pools.Catalog {
	invs := map[string]*inventory.Pool{obj.Name: inv}
	return pools.NewCatalog([]string{obj.Name}, []v1alpha1.GPUPool{*obj}, invs, pools.CatalogOptions{})
}

// poolCondition is a status condition of a GPUPool at the object's generation.
func poolCondition(typ string, ok bool, reasonTrue, reasonFalse, message string, generation int64) metav1.Condition {
	c := metav1.Condition{Type: typ, Status: metav1.ConditionTrue, Reason: reasonTrue, ObservedGeneration: generation}
	if !ok {
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, reasonFalse, message
	}
	return c
}

// withConditions returns the conditions of the types in set, each one set, so
// that a condition whose status is unchanged keeps its transition time. Any
// other type in old is dropped: the status holds the known conditions only.
func withConditions(old []metav1.Condition, set ...metav1.Condition) []metav1.Condition {
	out := slices.DeleteFunc(slices.Clone(old), func(c metav1.Condition) bool {
		return !slices.ContainsFunc(set, func(s metav1.Condition) bool { return s.Type == c.Type })
	})
	for _, c := range set {
		meta.SetStatusCondition(&out, c)
	}
	return out
}

// listedStatus is the status a listed pool's GPUPool must hold. pool is the
// pool's inventory, nil when its DeviceClass does not exist.
func listedStatus(obj *v1alpha1.GPUPool, pool *inventory.Pool) v1alpha1.GPUPoolStatus {
	return buildListedStatus(obj, pool, false)
}

// protectedStatus is listedStatus for a pool inside the start-up grace, whose
// driver has shown nothing yet: the names, generation and the DeviceClassFound
// and Listed conditions are current, the figures and SlicesSeen keep what is
// stored, as the ConfigMap keys do.
func protectedStatus(obj *v1alpha1.GPUPool, pool *inventory.Pool) v1alpha1.GPUPoolStatus {
	return buildListedStatus(obj, pool, true)
}

func buildListedStatus(obj *v1alpha1.GPUPool, inv *inventory.Pool, keepFigures bool) v1alpha1.GPUPoolStatus {
	gen := obj.Generation
	st := v1alpha1.GPUPoolStatus{ObservedGeneration: gen}
	if keepFigures {
		old := obj.Status
		st.Model, st.Cards, st.CardMemory, st.Sizes = old.Model, old.Cards, old.CardMemory, old.Sizes
		st.CardsPerNode = old.CardsPerNode
		st.DriverVersion, st.CUDAVersion = old.DriverVersion, old.CUDAVersion
		st.ReadableName = pools.Title(obj.Spec.DisplayName, obj.Name, st.Model, st.CardMemory)
	} else {
		p, _ := catalogOf(obj, inv).Pool(obj.Name)
		st.ReadableName = p.Title
		if inv != nil {
			st.Model = p.Model
			// At most inventory.MaxVersionsLength, what the CRD allows.
			st.DriverVersion, st.CUDAVersion = inv.DriverVersion, inv.CUDAVersion
			st.Cards = int32(p.Cards) //nolint:gosec // G115: the cards of one pool, far below MaxInt32
			for _, s := range p.Sizes {
				st.Sizes = append(st.Sizes, s.DeepCopy())
			}
			if !p.CardMemory.IsZero() {
				m := p.CardMemory.DeepCopy()
				st.CardMemory = &m
			}
			_, most := inv.WholeCards()
			st.CardsPerNode = int32(most) //nolint:gosec // G115: the cards of one node, far below MaxInt32
		}
	}
	// The status holds what its CRD allows: the driver supplies the model.
	st.Model, st.ReadableName = truncate(st.Model, maxDisplayLength), truncate(st.ReadableName, maxReadableLength)
	conds := []metav1.Condition{
		poolCondition(v1alpha1.PoolConditionDeviceClassFound, inv != nil,
			v1alpha1.PoolReasonDeviceClassFound, v1alpha1.PoolReasonDeviceClassNotFound, "the DeviceClass does not exist", gen),
		poolCondition(v1alpha1.PoolConditionSlicesSeen, len(st.Sizes) > 0,
			v1alpha1.PoolReasonSlicesSeen, v1alpha1.PoolReasonNoDevices, "the driver publishes no device with a size for the pool", gen),
		poolCondition(v1alpha1.PoolConditionListed, true, v1alpha1.PoolReasonInPoolList, "", "", gen),
	}
	switch stored := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.PoolConditionSharingSafe); {
	case keepFigures:
		// The driver has shown nothing yet: its devices are unknown, so an
		// empty inventory must not turn a stored False into True.
		if stored != nil {
			conds = append(conds, *stored)
		}
	case inv != nil:
		conds = append(conds, sharingCondition(obj.Name, inv, gen))
	}
	// Card health as the driver reports it now; kept as stored, like
	// SharingSafe, while the driver has shown nothing yet.
	switch stored := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.PoolConditionCardsHealthy); {
	case keepFigures:
		st.UnhealthyCards = obj.Status.UnhealthyCards
		if stored != nil {
			conds = append(conds, *stored)
		}
	case inv != nil:
		var healthy metav1.Condition
		healthy, st.UnhealthyCards = cardsHealthyCondition(inv, gen)
		conds = append(conds, healthy)
	}
	st.Conditions = withConditions(obj.Status.Conditions, conds...)
	return st
}

// sharingCondition is SharingSafe (decision 15): False DriverConfig when the
// pool's DeviceClass carries a device configuration, else False SharedDevices
// when devices of its driver allow several allocations. The message names the
// class or counts devices; it never names a node or a device. Nothing is
// refused at run time: the condition and preflight check 17 are the signal.
func sharingCondition(class string, inv *inventory.Pool, gen int64) metav1.Condition {
	var reason, msg string
	switch {
	case inv.ClassHasConfig && inv.SharedDevices > 0:
		reason = v1alpha1.PoolReasonDriverConfig
		msg = fmt.Sprintf("the DeviceClass %s carries a device configuration, and %s of its driver allow multiple allocations", class, devicesText(inv.SharedDevices))
	case inv.ClassHasConfig:
		reason = v1alpha1.PoolReasonDriverConfig
		msg = fmt.Sprintf("the DeviceClass %s carries a device configuration (time-slicing or MPS, for instance)", class)
	case inv.SharedDevices > 0:
		reason = v1alpha1.PoolReasonSharedDevices
		msg = fmt.Sprintf("%s of the driver allow multiple allocations, so one device could be shared by claims of different teams", devicesText(inv.SharedDevices))
	}
	return poolCondition(v1alpha1.PoolConditionSharingSafe, msg == "", v1alpha1.PoolReasonSharingSafe, reason, msg, gen)
}

func devicesText(n int) string {
	if n == 1 {
		return "1 device"
	}
	return fmt.Sprintf("%d devices", n)
}

// unlistedStatus is the status of a GPUPool whose pool is not in the install
// list: no figures, only the condition that says why.
func unlistedStatus(obj *v1alpha1.GPUPool) v1alpha1.GPUPoolStatus {
	cond := poolCondition(v1alpha1.PoolConditionListed, false, "", v1alpha1.PoolReasonNotInPoolList,
		"the pool is not in the install pool list; the object is ignored", obj.Generation)
	return v1alpha1.GPUPoolStatus{ObservedGeneration: obj.Generation, Conditions: withConditions(obj.Status.Conditions, cond)}
}

// setMIGStatus writes status.migMode, the mode the pool's driver publishes
// (inv.Mode, detected from all the driver's slices), and the condition
// MIGModeMismatch against the setting. With no inventory (the DeviceClass is
// missing, so the driver is unknown) or inside the start-up grace (keep) the
// stored values stay; with no setting (ModeUnknown: a publisher given no
// source of it) the stored condition stays, so that it never writes a guess
// that the publisher reading the setting would write back. The status is
// informational: placement detects the mode again from the slices (migGate)
// and never reads it.
func setMIGStatus(
	st *v1alpha1.GPUPoolStatus,
	obj *v1alpha1.GPUPool,
	inv *inventory.Pool,
	setting inventory.Mode,
	keep bool,
) {
	stored := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.ConditionMIGModeMismatch)
	if stored != nil {
		st.Conditions = append(st.Conditions, *stored)
	}
	if keep || inv == nil || inv.Mode == inventory.ModeUnknown {
		st.MIGMode = obj.Status.MIGMode
		return
	}
	st.MIGMode = string(inv.Mode)
	if setting == inventory.ModeUnknown {
		return
	}
	c := metav1.Condition{Type: v1alpha1.ConditionMIGModeMismatch, Status: metav1.ConditionFalse,
		Reason: migMismatchReason(setting, inv.Mode), ObservedGeneration: obj.Generation,
		Message: fmt.Sprintf("the cluster is set to %s MIG; the pool's driver publishes %s",
			cmp.Or(setting, inventory.ModeStatic), publishes(inv.Mode))}
	if why := migGate(setting, inv.Mode); why != "" {
		c.Status, c.Message = metav1.ConditionTrue, migMismatchMessage(obj.Name, why)
	}
	meta.SetStatusCondition(&st.Conditions, c)
}

// publishes says what a driver of the detected mode publishes.
func publishes(m inventory.Mode) string {
	switch m {
	case inventory.ModeNone:
		return "whole GPUs only, which fits either setting"
	case inventory.ModeMixed:
		return "static and dynamic MIG devices at once"
	}
	return strings.ToLower(string(m)) + " MIG devices"
}

// syncGPUPools creates the missing GPUPool of each listed pool and writes the
// status of every GPUPool in list (the one list of this pass). A listed pool
// in protected (its class exists but the driver has shown nothing yet, inside
// the start-up grace) keeps its figures. Failures are joined; one object
// failing does not stop the others.
func (p *SizesPublisher) syncGPUPools(ctx context.Context, list []v1alpha1.GPUPool, invs map[string]*inventory.Pool, protected map[string]bool) error {
	have := make(map[string]*v1alpha1.GPUPool, len(list))
	for i := range list {
		have[list[i].Name] = &list[i]
	}
	var errs []error
	// The pods of a node coming back, read once per pass for every pool.
	podsOn := map[string][]string{}
	gpuPods := func(node string) ([]string, error) {
		if pods, ok := podsOn[node]; ok {
			return pods, nil
		}
		pods, err := gpuPodsOn(ctx, p.nodeReader, node)
		if err == nil {
			podsOn[node] = pods
		}
		return pods, err
	}
	// The nodes outside OpenGPUaaS of every pool first: the GPU stack switch
	// acts on a node only when every pool agrees (decision 90).
	entries := map[string][]v1alpha1.UnmanagedNodeStatus{}
	stored := map[string][]v1alpha1.UnmanagedNodeStatus{}
	for _, name := range p.pools {
		if obj := have[name]; obj != nil {
			entries[name] = p.unmanagedNodeStatus(ctx, obj, invs[name], gpuPods)
			stored[name] = obj.Status.UnmanagedNodes
		}
	}
	stacks := p.switchGPUStacks(ctx, entries, stored, invs, gpuPods)
	// The setting is read once per pass, and only when a pool is missing.
	var newDefault, known, read bool
	for _, name := range p.pools {
		obj := have[name]
		if obj == nil {
			if !read {
				read = true
				newDefault, known = true, true
				if p.newPoolsDefault != nil {
					newDefault, known = p.newPoolsDefault(ctx)
				}
			}
			if !known {
				// Created with a guessed default it would never be rewritten.
				if !p.waitingLogged[name] {
					if p.waitingLogged == nil {
						p.waitingLogged = map[string]bool{}
					}
					p.waitingLogged[name] = true
					logf.FromContext(ctx).Info("waiting for the policy parameters before creating GPUPool " + name)
				}
				continue
			}
			delete(p.waitingLogged, name)
			obj = &v1alpha1.GPUPool{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: true, Default: newDefault},
			}
			if err := p.writer.Create(ctx, obj); err != nil {
				// AlreadyExists: the cache is behind; its event triggers the next run.
				if !apierrors.IsAlreadyExists(err) {
					errs = append(errs, fmt.Errorf("create GPUPool %s: %w", name, err))
				}
				continue
			}
			logf.FromContext(ctx).Info("GPUPool created", "pool", name)
		}
		want := listedStatus
		if protected[name] {
			want = protectedStatus
		}
		st := want(obj, invs[name])
		// The teams to warn (Part B, maintenance); kept as stored while the
		// driver has shown nothing yet or the reservations are not known.
		st.Maintenance = obj.Status.Maintenance
		computed := !protected[name] && p.reservationsKnown
		if computed {
			st.Maintenance = maintenanceStatus(obj, invs[name], p.reservations, p.now())
		}
		list, ok := entries[name]
		if !ok { // created in this pass
			list = p.unmanagedNodeStatus(ctx, obj, invs[name], gpuPods)
		}
		st.UnmanagedNodes = withGPUStack(list, obj.Status.UnmanagedNodes, stacks)
		setting := inventory.ModeUnknown // no source: the condition is left as stored
		if p.migMode != nil {
			setting = p.migMode()
		}
		setMIGStatus(&st, obj, invs[name], setting, protected[name])
		st.Demand = obj.Status.Demand // kept as stored inside the grace, as the figures are
		if !protected[name] {
			st.Demand = demandFigures.Load().Status(name)
		}
		recordPoolInfo(name, st.ReadableName, st.Model)
		err := p.writePricedStatus(ctx, obj, st)
		// After the write only (a failed one is computed again), and only for
		// a computed list: one kept as stored may be the cache's stale copy,
		// which would reset what the webhook was told (M2 review). A price that
		// waits does not concern it: the status is written.
		if (err == nil || errors.Is(err, errPricesWait)) && computed {
			p.notifyMaintenance(obj, st.Maintenance)
		}
		errs = append(errs, err)
	}
	for name, obj := range have {
		if !slices.Contains(p.pools, name) {
			errs = append(errs, p.writePricedStatus(ctx, obj, unlistedStatus(obj)))
		}
	}
	return errors.Join(errs...)
}

// writePricedStatus is writePoolStatus of want with the applied prices seen
// now. The lock is held from the time given to a first sighting until it is
// written, so that no billing record closes an hour in between at the old
// price (livePrices). A price that a billing record took is in force
// whatever the clock says now: one set back must not let an edit change it.
// A write of prices without an answer may still land, on the version of obj
// only (the optimistic lock): that version is kept for livePrices.
//
// Nothing new is applied while this node's clock and the API server's differ:
// dated by a clock that is behind, a price would count for hours before it was
// written. All is seen once they agree, as after a controller that was away.
// Until then an announced price that the change takes back starts only when
// nobody can pay more by it (heldBack).
func (p *SizesPublisher) writePricedStatus(ctx context.Context, obj *v1alpha1.GPUPool, want v1alpha1.GPUPoolStatus) error {
	p.pricing.Lock()
	defer p.pricing.Unlock()
	ctx, cancel := context.WithTimeout(ctx, pricingTimeout)
	defer cancel()
	now := p.now()
	began := now
	taken := p.took.last(obj.Name)
	if p.lastPrice != nil {
		if at := p.lastPrice(obj.Name); at.After(taken) {
			taken = at
		}
	}
	if taken.After(now) {
		now = taken
	}
	var date time.Time // of the answer that brought the currency
	var site pricingSite
	if p.currency != nil {
		site.currency = sync.OnceValues(func() (string, bool) { return p.currency(context.WithValue(ctx, dateKey{}, &date)) })
	}
	if p.levels != nil {
		site.levels = p.levels()
	}
	waits := applyPricing(obj, &want, now, site) > 0
	changed := !equality.Semantic.DeepEqual(obj.Status.AppliedPricing, want.AppliedPricing)
	if changed || len(want.AppliedPricing) > 0 && unjudged(obj.Status.Conditions, v1alpha1.PoolConditionPricingApplied, obj.Generation) {
		if agree, come := p.clocks(ctx, began, date); !agree {
			held, left := heldBack(obj, come)
			if waits || left || !equality.Semantic.DeepEqual(held, want.AppliedPricing) || saysIgnored(want.Conditions, v1alpha1.PoolReasonAppliedWeightChanged) {
				waits = true
				setPricingApplied(obj, &want, poolCondition(v1alpha1.PoolConditionPricingApplied, false, "", v1alpha1.PoolReasonClocksDiffer,
					"the change of spec.pricing waits: "+clocksDiffer+"; until then the prices stay as applied, "+announcedStays+"; hours without a price stay without one",
					obj.Generation))
			}
			want.AppliedPricing = held
		}
	}
	err := p.writePoolStatus(ctx, obj, want)
	if err != nil && !refused(err) && !equality.Semantic.DeepEqual(obj.Status.AppliedPricing, want.AppliedPricing) {
		if p.unsettled == nil {
			p.unsettled = map[string]string{}
		}
		p.unsettled[obj.Name] = obj.ResourceVersion // never removed: the pool does not come back to that version
	}
	if err == nil && waits { // no event says when a read would work, or the clocks agree: the publisher tries again
		return fmt.Errorf("%w: pool %s", errPricesWait, obj.Name)
	}
	return err
}

// errPricesWait is a status that was written, with everything but changed
// prices whose currency, or whose time, is not known.
var errPricesWait = errors.New("changed prices wait for the currency or the right time")

// clocksDiffer is what the conditions say of a change that waits.
const clocksDiffer = "the clocks of the controller's node and of the API server differ by more than a minute, or the API server's is not known"

// announcedStays is what the conditions say of a price announced for a date
// that a change that waits edits or removes.
const announcedStays = "and one announced for a date that the change edits or removes still starts on it, unless somebody would pay more"

// heldBack is what applies of obj's prices while the change of its spec waits:
// those stored, less each one announced for later than come that the spec no
// longer has so and by which somebody would pay more than by the price before.
// So nobody pays more than before the change, nor than after it. left tells
// that one the spec no longer has stays.
func heldBack(obj *v1alpha1.GPUPool, come time.Time) (held []v1alpha1.AppliedPriceWeight, left bool) {
	takenBack := func(a v1alpha1.AppliedPriceWeight) bool {
		return a.EffectiveFrom.After(come) && !slices.ContainsFunc(obj.Spec.Pricing, func(p v1alpha1.PriceWeight) bool {
			return toSecond(p.From.Time).Equal(toSecond(a.From.Time)) && samePrice(p, a.PriceWeight)
		})
	}
	held = withoutDearer(obj.Status.AppliedPricing, takenBack)
	return held, slices.ContainsFunc(held, takenBack)
}

// withoutDearer is applied, in time order, less those of which takenBack is
// true and by which somebody would pay more than by the one before.
func withoutDearer(applied []v1alpha1.AppliedPriceWeight, takenBack func(v1alpha1.AppliedPriceWeight) bool) []v1alpha1.AppliedPriceWeight {
	var out []v1alpha1.AppliedPriceWeight
	for _, a := range applied {
		var before v1alpha1.AppliedPriceWeight
		if n := len(out); n > 0 {
			before = out[n-1]
		}
		if !takenBack(a) || !billing.Dearer(a, before) {
			out = append(out, a)
		}
	}
	return out
}

// unjudged tells whether the condition typ is not of this generation, or says
// that a change waits: a clock far ahead can take an announced entry for one
// in force, or for one superseded since, and see nothing to do in an edit.
func unjudged(conds []metav1.Condition, typ string, generation int64) bool {
	c := meta.FindStatusCondition(conds, typ)
	return c == nil || c.ObservedGeneration != generation || c.Reason == v1alpha1.PoolReasonClocksDiffer
}

// saysIgnored tells whether a condition has the reason of an edit that is
// ignored.
func saysIgnored(conds []metav1.Condition, reason string) bool {
	return slices.ContainsFunc(conds, func(c metav1.Condition) bool { return c.Reason == reason })
}

// clocks tells whether this node's clock can date what is seen now: at began,
// before the API server was asked, and now it is at most clockTolerance from
// date, the time in the answer just had, or in one it asks for when there is
// none. When it cannot, come is the time that has come by both clocks: the
// earlier; without a date the last one that the API server gave a reservation.
func (p *SizesPublisher) clocks(ctx context.Context, began, date time.Time) (agree bool, come time.Time) {
	if p.serverDate == nil {
		return true, began
	}
	if date.IsZero() {
		var err error
		if date, err = p.serverDate(ctx); err != nil {
			logf.FromContext(ctx).Error(err, "changed prices wait: the clocks cannot be compared")
		}
	}
	now := p.now()
	off := func(at time.Time) bool { return at.Round(0).Sub(date).Abs() > clockTolerance } // no date: the year 1
	if !off(began) && !off(now) {
		return true, now
	}
	if date.IsZero() {
		var all v1alpha1.GPUReservationList
		if err := p.reader.List(ctx, &all); err != nil {
			logf.FromContext(ctx).Error(err, "every price of a date counts as still to come: no time of the API server is known")
		}
		for _, ga := range all.Items {
			if at := ga.CreationTimestamp.Time; at.After(date) {
				date = at
			}
		}
	}
	return false, slices.MinFunc([]time.Time{began, now, date}, time.Time.Compare)
}

// refused tells whether err is the API server's answer that it did not do
// what was asked (a 4xx status). Any other error, a timeout, a lost
// connection or a 5xx, leaves open whether the write was, or will be, done.
func refused(err error) bool {
	var status apierrors.APIStatus
	return errors.As(err, &status) && status.Status().Code >= 400 && status.Status().Code < 500
}

// pricesTaken is, by pool, when the latest price read for a billing record
// came into force. Its zero value is ready.
type pricesTaken struct {
	mu sync.Mutex
	at map[string]time.Time
}

func (t *pricesTaken) note(pool string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.at == nil {
		t.at = map[string]time.Time{}
	}
	if at.After(t.at[pool]) {
		t.at[pool] = at
	}
}

func (t *pricesTaken) last(pool string) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.at[pool]
}

// pricingSite is what the prices take from the settings of the site.
type pricingSite struct {
	// currency gives the currency of the prices added now; known false: not
	// read yet. Nil: cost units.
	currency func() (currency string, known bool)
	// levels are the configured service levels; nil: not known.
	levels teams.Levels
}

// applyPricing sets st.appliedPricing from obj's spec.pricing and the stored
// applied entries, seen at now, and the PricingApplied condition (only for a
// pool that has or had pricing). An entry is effective from the later of its
// date and the time it is first seen here, so that a change never rewrites
// the past, and always after the last price applied, whatever this clock
// says. Until then a spec edit or removal applies to it; from then on it is
// frozen: a spec edit is ignored and the condition is False, as is the
// removal of the entry in force. An entry superseded since stays too: an
// hour of its time may still be written late (an outage of the controller or
// of the billing store). When the status is full the superseded entries no
// longer in the spec go, the oldest first; an entry still in the spec is
// never dropped, so it never comes back as a first sighting. Dates are
// compared to the second, as the status stores them.
//
// An entry gets the currency of the site when it is first seen, and again
// when it is edited before it is in force: another currency later never
// renames a number. While the site's currency is not known, a new or edited
// entry is not applied; waits counts them. The entry that an edit replaces then
// stays, unless somebody would pay more by it than by the price before. A
// factor for a level the site does not have prices nothing: the condition says
// so.
func applyPricing(obj *v1alpha1.GPUPool, st *v1alpha1.GPUPoolStatus, now time.Time, site pricingSite) (waits int) {
	now = toSecond(now)
	inSpec := func(a v1alpha1.AppliedPriceWeight) int {
		return slices.IndexFunc(obj.Spec.Pricing, func(p v1alpha1.PriceWeight) bool { return toSecond(p.From.Time).Equal(toSecond(a.From.Time)) })
	}
	byTime := func(a, b v1alpha1.AppliedPriceWeight) int {
		return cmp.Or(a.EffectiveFrom.Compare(b.EffectiveFrom.Time), a.From.Compare(b.From.Time))
	}
	var out []v1alpha1.AppliedPriceWeight
	for _, a := range obj.Status.AppliedPricing {
		// Effective later than its date: a first sighting, which happened
		// even if this clock is behind the one that stored it.
		if !a.EffectiveFrom.After(now) || a.EffectiveFrom.After(toSecond(a.From.Time)) {
			out = append(out, a)
		} // else not in force yet: it follows the spec below
	}
	var replaced []v1alpha1.AppliedPriceWeight // by an edit that waits
	first, ignored := now, false               // first: the earliest a price seen now takes effect
	var inForce v1alpha1.AppliedPriceWeight
	if len(out) > 0 {
		inForce = slices.MaxFunc(out, byTime)
		if after := inForce.EffectiveFrom.Add(time.Second).UTC(); after.After(first) {
			first = after
		}
	}
	superseded := func(a v1alpha1.AppliedPriceWeight) bool { return inSpec(a) < 0 && byTime(a, inForce) < 0 }
	for _, a := range out {
		if j := inSpec(a); j >= 0 {
			ignored = ignored || !samePrice(obj.Spec.Pricing[j], a.PriceWeight)
		} else {
			ignored = ignored || !superseded(a)
		}
	}
	for _, p := range obj.Spec.Pricing {
		p.From = metav1.NewTime(toSecond(p.From.Time))
		if slices.ContainsFunc(out, func(a v1alpha1.AppliedPriceWeight) bool { return toSecond(a.From.Time).Equal(p.From.Time) }) {
			continue
		}
		eff := p.From.Time
		if eff.Before(first) {
			eff = first
		}
		a := v1alpha1.AppliedPriceWeight{PriceWeight: p, EffectiveFrom: metav1.NewTime(eff)}
		i := slices.IndexFunc(obj.Status.AppliedPricing, func(s v1alpha1.AppliedPriceWeight) bool { return toSecond(s.From.Time).Equal(p.From.Time) })
		if i >= 0 && samePrice(obj.Status.AppliedPricing[i].PriceWeight, p) {
			a.Currency = obj.Status.AppliedPricing[i].Currency
		} else if site.currency != nil {
			c, known := site.currency()
			if !known {
				waits++
				if i >= 0 {
					replaced = append(replaced, obj.Status.AppliedPricing[i])
				}
				continue
			}
			a.Currency = c
		}
		out = append(out, a)
	}
	out = append(out, replaced...)
	slices.SortStableFunc(out, byTime)
	out = withoutDearer(out, func(a v1alpha1.AppliedPriceWeight) bool {
		return slices.ContainsFunc(replaced, func(r v1alpha1.AppliedPriceWeight) bool { return r.From.Equal(&a.From) })
	})
	excess := len(out) - maxAppliedPricing
	st.AppliedPricing = slices.DeleteFunc(out, func(a v1alpha1.AppliedPriceWeight) bool {
		drop := excess > 0 && superseded(a)
		if drop {
			excess--
		}
		return drop
	})
	if len(out) == 0 && len(obj.Spec.Pricing) == 0 {
		return waits
	}
	c := poolCondition(v1alpha1.PoolConditionPricingApplied, !ignored, v1alpha1.PoolReasonPricingApplied,
		v1alpha1.PoolReasonAppliedWeightChanged,
		"spec.pricing edits or removes a weight already in force; the change is ignored, the past keeps its price: "+
			"restore the entry, and add one with a later date for a new price",
		obj.Generation)
	if level := unknownLevel(obj.Spec.Pricing, site.levels); level != "" && !ignored {
		c = poolCondition(v1alpha1.PoolConditionPricingApplied, false, "", v1alpha1.PoolReasonPriceOfUnknownLevel,
			fmt.Sprintf("the prices are applied, but the service level %q of a factor is not configured, so the factor prices nothing: "+
				"correct the name in an entry not in force yet, or in a new one", level),
			obj.Generation)
	}
	if waits > 0 {
		c = poolCondition(v1alpha1.PoolConditionPricingApplied, false, "", v1alpha1.PoolReasonCurrencyUnread,
			fmt.Sprintf("%d new or edited weights of spec.pricing wait: billingCurrency cannot be read from the policy parameters, or is no currency; "+
				"until then the prices stay as applied, %s; hours without a price stay without one", waits, announcedStays), obj.Generation)
	}
	setPricingApplied(obj, st, c)
	return waits
}

// setPricingApplied sets the PricingApplied condition of st to c.
func setPricingApplied(obj *v1alpha1.GPUPool, st *v1alpha1.GPUPoolStatus, c metav1.Condition) {
	conds := slices.DeleteFunc(slices.Clone(st.Conditions), func(c metav1.Condition) bool { return c.Type == v1alpha1.PoolConditionPricingApplied })
	if old := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.PoolConditionPricingApplied); old != nil {
		conds = append(conds, *old) // keeps its transition time while unchanged
	}
	meta.SetStatusCondition(&conds, c)
	st.Conditions = conds
}

// samePrice tells whether two entries of one date price the same.
func samePrice(a, b v1alpha1.PriceWeight) bool {
	return a.CostPerGBHour == b.CostPerGBHour && a.CostPerCardHour == b.CostPerCardHour && sameFactors(a.LevelFactors, b.LevelFactors)
}

// sameFactors tells whether a and b, one entry per level each, are the same
// factors in any order.
func sameFactors(a, b []v1alpha1.LevelFactor) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(f v1alpha1.LevelFactor) bool { return !slices.Contains(b, f) })
}

// unknownLevel is a level that a factor of pricing names and the site does
// not have; "" when there is none, or the levels are not known.
func unknownLevel(pricing []v1alpha1.PriceWeight, levels teams.Levels) string {
	if levels == nil {
		return ""
	}
	for _, p := range pricing {
		for _, f := range p.LevelFactors {
			if !slices.Contains(levels, f.Level) {
				return f.Level
			}
		}
	}
	return ""
}

// maxAppliedPricing bounds status.appliedPricing (the CRD's MaxItems).
const maxAppliedPricing = 64

// maxUnmanagedNodes bounds status.unmanagedNodes (the CRD's MaxItems).
const maxUnmanagedNodes = 256

// unmanagedNodeStatus is status.unmanagedNodes of obj (F13) from this pass's
// labels, reservations, claims and every pool's cards outside, and the
// pool's inventory (nil: none); see pools.UnmanagedNodes. A node whose pods
// cannot be read keeps its phase, logged.
func (p *SizesPublisher) unmanagedNodeStatus(ctx context.Context, obj *v1alpha1.GPUPool, inv *inventory.Pool,
	gpuPods func(string) ([]string, error)) []v1alpha1.UnmanagedNodeStatus {
	f := pools.NodeFacts{Pool: obj.Name, Stored: obj.Status.UnmanagedNodes, Unmanaged: p.unmanaged,
		PoolCards: p.outsideCards, Claims: p.claimNodes,
		Reservations: p.reservations, ReservationsKnown: p.reservationsKnown, GPUPods: gpuPods}
	if inv != nil {
		f.Cards = inv.Unmanaged
	}
	out, err := pools.UnmanagedNodes(f)
	if err != nil {
		logf.FromContext(ctx).Error(err, "nodes coming back to OpenGPUaaS keep their published phase this time", "pool", obj.Name)
	}
	if len(out) > maxUnmanagedNodes {
		logf.FromContext(ctx).Info("more nodes outside OpenGPUaaS than status.unmanagedNodes holds; the last by name are not published",
			"pool", obj.Name, "nodes", len(out), "published", maxUnmanagedNodes)
		out = out[:maxUnmanagedNodes]
	}
	return out
}

// writePoolStatus patches the status of obj to want, unless it already is.
// A change of the applied pricing is written under the optimistic lock: a
// run from a cache that has not seen the last write must not move a first
// sighting later. So is a change of status.unmanagedNodes, the only memory
// that a node was outside (it decides Returning; review C4, E18).
func (p *SizesPublisher) writePoolStatus(ctx context.Context, obj *v1alpha1.GPUPool, want v1alpha1.GPUPoolStatus) error {
	if equality.Semantic.DeepEqual(obj.Status, want) {
		return nil
	}
	upd := obj.DeepCopy()
	upd.Status = want
	patch := client.MergeFrom(obj)
	if !equality.Semantic.DeepEqual(obj.Status.AppliedPricing, want.AppliedPricing) ||
		!equality.Semantic.DeepEqual(obj.Status.UnmanagedNodes, want.UnmanagedNodes) {
		patch = client.MergeFromWithOptions(obj, client.MergeFromWithOptimisticLock{})
	}
	if err := p.writer.Status().Patch(ctx, upd, patch); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // deleted meanwhile; recreated by the next run
		}
		return fmt.Errorf("write the status of GPUPool %s: %w", obj.Name, err)
	}
	return nil
}
