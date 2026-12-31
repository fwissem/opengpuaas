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
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The publisher also keeps one GPUPool per listed pool: it creates the
// missing ones and writes the status of all of them from the inventories it
// has just built (Rule 2: the figures come only from inventory.Build). It
// never writes a spec; a deleted object is recreated with the defaults, its
// default taken from the newPoolsDefault setting. That of a managed pool (one
// with a GPUPoolClass) is created closed, whatever that setting says.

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
// driver has shown nothing yet, and for a managed pool whose DeviceClass the
// operator is making (a nil pool): the names, generation and the DeviceClassFound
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
	missing, why := v1alpha1.PoolReasonDeviceClassNotFound, "the DeviceClass does not exist"
	if keepFigures {
		missing, why = v1alpha1.PoolReasonDeviceClassPreparing, "OpenGPUaaS is making the DeviceClass of the pool"
	}
	conds := []metav1.Condition{
		poolCondition(v1alpha1.PoolConditionDeviceClassFound, inv != nil, v1alpha1.PoolReasonDeviceClassFound, missing, why, gen),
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
	// The setting is read once per pass, and only when a pool that is not
	// managed is missing.
	var newDefault, known, read bool
	for _, name := range p.pools {
		obj := have[name]
		if obj == nil {
			managed := slices.Contains(p.managed, name)
			if !managed && !read {
				read = true
				newDefault, known = true, true
				if p.newPoolsDefault != nil {
					newDefault, known = p.newPoolsDefault(ctx)
				}
			}
			if !managed && !known {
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
				Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(newDefault)},
			}
			if managed {
				spec, err := pools.EffectivePoolSpec(name, nil, pools.PoolSettingsManagedNew, false)
				if err != nil {
					errs = append(errs, fmt.Errorf("settings of the new pool %s: %w", name, err))
					continue
				}
				obj.Spec = spec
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
// The prices are seen by this node's clock, and by the API server's too while
// the two differ: one of them is right, so an hour costs the lower of the two
// (PoolTariff), and nobody pays more than with right clocks.
func (p *SizesPublisher) writePricedStatus(ctx context.Context, obj *v1alpha1.GPUPool, want v1alpha1.GPUPoolStatus) error {
	p.pricing.Lock()
	defer p.pricing.Unlock()
	ctx, cancel := context.WithTimeout(ctx, pricingTimeout)
	defer cancel()
	now := p.now()
	taken := p.takenAt(obj.Name)
	var date time.Time // of the answer that brought the currency
	var site pricingSite
	if p.currency != nil {
		site.currency = sync.OnceValues(func() (string, bool) { return p.currency(context.WithValue(ctx, dateKey{}, &date)) })
	}
	if p.levels != nil {
		site.levels = p.levels()
	}
	waits := applyPricing(obj, &want, latest(now, taken), site) > 0
	want.PricingByServerClock = nil
	if other := obj.Status.PricingByServerClock; p.serverDate != nil && (other != nil ||
		!equality.Semantic.DeepEqual(obj.Status.AppliedPricing, want.AppliedPricing) ||
		len(want.AppliedPricing) > 0 && unjudged(obj.Status.Conditions, v1alpha1.PoolConditionPricingApplied, obj.Generation)) {
		if date.IsZero() {
			var err error
			if date, err = p.serverDate(ctx); err != nil {
				logf.FromContext(ctx).Error(err, "the prices by the API server's clock wait for its time", "pool", obj.Name)
			}
		}
		if other != nil || now.Round(0).Sub(date).Abs() > clockTolerance { // no date: the year 1
			byServer := obj.DeepCopy()
			if other != nil {
				byServer.Status.AppliedPricing = other.Applied
			}
			st := v1alpha1.GPUPoolStatus{AppliedPricing: byServer.Status.AppliedPricing}
			if date.IsZero() {
				waits = true // no event says when it is known: the publisher tries again
			} else {
				waits = applyPricing(byServer, &st, latest(date, taken), site) > 0 || waits
			}
			twoLists(&want, st, obj)
		}
	}
	p.setOpen(obj, &want, now)
	err := p.writePoolStatus(ctx, obj, want)
	if err != nil && !refused(err) && (!equality.Semantic.DeepEqual(obj.Status.AppliedPricing, want.AppliedPricing) ||
		!equality.Semantic.DeepEqual(obj.Status.PricingByServerClock, want.PricingByServerClock)) {
		p.uncertain(obj.Name, obj.ResourceVersion)
	}
	if err == nil && waits { // no event says when a read would work, or the clocks agree: the publisher tries again
		return fmt.Errorf("%w: pool %s", errPricesWait, obj.Name)
	}
	return err
}

// setOpen sets condition Open of a managed pool, from the prices that want has;
// as it was while the teams are not known. A pool made by hand has none.
func (p *SizesPublisher) setOpen(obj *v1alpha1.GPUPool, want *v1alpha1.GPUPoolStatus, now time.Time) {
	class, managed := p.classes[obj.Name]
	if !managed {
		return
	}
	stored := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.PoolConditionOpen)
	if !p.teamsKnown {
		if stored != nil {
			want.Conditions = withCondition(obj.Status.Conditions, want.Conditions, *stored)
		}
		return
	}
	next := obj.DeepCopy()
	next.Status = *want
	var levels teams.Levels
	if p.levels != nil {
		levels = p.levels()
	}
	why, price := pools.PoolClosed(next, p.gpuTeams, class, levels, now)
	c := poolCondition(v1alpha1.PoolConditionOpen, true, v1alpha1.PoolReasonOpen, "", "", obj.Generation)
	if len(why) > 0 {
		c = poolCondition(v1alpha1.PoolConditionOpen, false, "", why[0], pools.ClosedText(why, price), obj.Generation)
	}
	want.Conditions = withCondition(obj.Status.Conditions, want.Conditions, c)
}

// errPricesWait is a status that was written, with everything but changed
// prices whose currency is not known, or their time by the API server.
var errPricesWait = errors.New("changed prices wait for the currency or the API server's time")

// latest is the later of two times: a price that a record took at taken is in
// force, whatever a clock says.
func latest(now, taken time.Time) time.Time {
	if taken.After(now) {
		return taken
	}
	return now
}

// twoLists sets the prices by the API server's clock (byServer) beside those of
// want, unless they are the same, and says so in the condition. An edit that is
// ignored, or waits, by one of the clocks is said to.
func twoLists(want *v1alpha1.GPUPoolStatus, byServer v1alpha1.GPUPoolStatus, obj *v1alpha1.GPUPool) {
	c := meta.FindStatusCondition(want.Conditions, v1alpha1.PoolConditionPricingApplied)
	if other := meta.FindStatusCondition(byServer.Conditions, v1alpha1.PoolConditionPricingApplied); c == nil || other != nil &&
		(c.Status == metav1.ConditionTrue || other.Reason == v1alpha1.PoolReasonCurrencyUnread) {
		c = other
	}
	if c == nil {
		return // no price by either clock
	}
	said := *c
	if !equality.Semantic.DeepEqual(byServer.AppliedPricing, want.AppliedPricing) {
		want.PricingByServerClock = &v1alpha1.PricingByClock{Applied: byServer.AppliedPricing}
		said.Message = strings.TrimPrefix(said.Message+"; "+lowerOfTwo, "; ")
	}
	setPricingApplied(obj, want, said)
}

// lowerOfTwo is what the condition says of two lists.
const lowerOfTwo = "the clocks of the controller's node and of the API server differed, or the second was not known, when the prices were changed: " +
	"an hour costs the lower of the prices by the two (two currencies are not compared: the older price stays)"

// unjudged tells whether the condition typ is not of this generation, or says
// that something waits: a clock far ahead can take an announced entry for one
// in force, or for one superseded since, and see nothing to do in an edit.
func unjudged(conds []metav1.Condition, typ string, generation int64) bool {
	c := meta.FindStatusCondition(conds, typ)
	return c == nil || c.ObservedGeneration != generation || c.Reason == v1alpha1.PoolReasonCurrencyUnread
}

// latestTime is now by the later of this node's clock and the API server's;
// zero while the second is not known.
func (p *SizesPublisher) latestTime(ctx context.Context) time.Time {
	date := p.now()
	if p.serverDate != nil {
		date, _ = p.serverDate(ctx) // asked again at the next look
	}
	if now := p.now(); !date.IsZero() && now.After(date) {
		return now
	}
	return date
}

// takenAt is when the latest price, or discount, that a billing record took of
// key (a pool, or a team: teamPriceKey) came into force: it is, whatever a
// clock says (latest).
func (p *SizesPublisher) takenAt(key string) time.Time {
	taken := p.took.last(key)
	if p.lastPrice != nil {
		if at := p.lastPrice(key); at.After(taken) {
			return at
		}
	}
	return taken
}

// uncertain keeps the version of key on which a write without an answer may
// still land; the caller holds the lock. It is never removed: the object
// does not come back to that version.
func (p *SizesPublisher) uncertain(key, version string) {
	if p.unsettled == nil {
		p.unsettled = map[string]string{}
	}
	p.unsettled[key] = version
}

// mayStillLand tells whether a write on that version of key may still land;
// the caller holds the lock.
func (p *SizesPublisher) mayStillLand(key, version string) bool {
	v, ok := p.unsettled[key]
	return ok && v == version
}

// refused tells whether err is the API server's answer that it did not do
// what was asked (a 4xx status). Any other error, a timeout, a lost
// connection or a 5xx, leaves open whether the write was, or will be, done.
func refused(err error) bool {
	var status apierrors.APIStatus
	return errors.As(err, &status) && status.Status().Code >= 400 && status.Status().Code < 500
}

// pricesTaken is, by pool or team (teamPriceKey), when the latest price or
// discount read for a billing record came into force. Its zero value is ready.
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

// datedPrices are the prices of obj's spec and those stored as applied.
func datedPrices(obj *v1alpha1.GPUPool) (spec, stored []datedEntry[v1alpha1.AppliedPriceWeight]) {
	for _, p := range obj.Spec.Pricing {
		spec = append(spec, datedEntry[v1alpha1.AppliedPriceWeight]{from: p.From.Time, value: v1alpha1.AppliedPriceWeight{PriceWeight: p}})
	}
	for _, a := range obj.Status.AppliedPricing {
		stored = append(stored, datedEntry[v1alpha1.AppliedPriceWeight]{from: a.From.Time, effective: a.EffectiveFrom.Time, unread: a.CurrencyUnread, value: a})
	}
	return spec, stored
}

// pricesOf are entries as the status has them.
func pricesOf(entries []datedEntry[v1alpha1.AppliedPriceWeight]) []v1alpha1.AppliedPriceWeight {
	var out []v1alpha1.AppliedPriceWeight
	for _, d := range entries {
		d.value.From, d.value.EffectiveFrom = metav1.NewTime(d.from), metav1.NewTime(d.effective)
		d.value.CurrencyUnread = d.unread
		out = append(out, d.value)
	}
	return out
}

// sameEntry tells whether two entries of one date price the same.
func sameEntry(a, b v1alpha1.AppliedPriceWeight) bool { return samePrice(a.PriceWeight, b.PriceWeight) }

// unit is the currency of the prices added now, unless it is not known.
func (s pricingSite) unit() (currency string, known bool) {
	if s.currency == nil {
		return "", true
	}
	return s.currency()
}

// applyPricing sets st.appliedPricing from obj's spec.pricing and the stored
// applied entries, seen at now (applyDated), and the PricingApplied condition
// (only for a pool that has or had pricing), False when an edit of a price in
// force is ignored.
//
// An entry gets the currency of the site when it is first seen, and again
// when it is edited before it is in force: another currency later never
// renames a number. While the site's currency is not known, a new or edited
// entry is marked currencyUnread, and an hour costs it only where that is less
// than the price before (Tariff.settled); waits counts them. Once it is known
// the entry follows the spec if it is not in force yet; the one in force is
// frozen like any other, and its price counts in full from then on, by an entry
// of the same date. A factor for a level the site does not have prices nothing:
// the condition says so.
func applyPricing(obj *v1alpha1.GPUPool, st *v1alpha1.GPUPoolStatus, now time.Time, site pricingSite) int {
	spec, stored := datedPrices(obj)
	out, ignored, waits := applyDated(spec, stored, now, sameEntry,
		func(p v1alpha1.AppliedPriceWeight, seen *v1alpha1.AppliedPriceWeight) (v1alpha1.AppliedPriceWeight, bool) {
			if seen != nil {
				p.Currency = seen.Currency
				return p, true
			}
			c, known := site.unit()
			if known {
				p.Currency = c
			}
			return p, known
		})
	st.AppliedPricing = pricesOf(out)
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
				"until then an hour costs the lower of the price before and the new one, in the currency of the price before, and hours without a price stay without one", waits), obj.Generation)
	}
	setPricingApplied(obj, st, c)
	return waits
}

// PriceFrozen tells whether the applied price a stays whatever the settings say from
// now on, by the rule of the publisher: for the portal, which offers no removal of it.
func PriceFrozen(a v1alpha1.AppliedPriceWeight, now time.Time) bool {
	return frozen(a.From.Time, a.EffectiveFrom.Time, now)
}

// WithPricesApplied is a copy of gp with the prices of its settings applied as
// the publisher applies them at now, to the list by either clock: for the
// portal, which says what a save does before the publisher has seen it. known
// false: the currency of the site cannot be read.
func WithPricesApplied(gp *v1alpha1.GPUPool, now time.Time, currency string, known bool) *v1alpha1.GPUPool {
	site := pricingSite{currency: func() (string, bool) { return currency, known }}
	out := gp.DeepCopy()
	applyPricing(gp, &out.Status, now, site)
	if other := gp.Status.PricingByServerClock; other != nil {
		byServer, st := gp.DeepCopy(), v1alpha1.GPUPoolStatus{}
		byServer.Status.AppliedPricing = other.Applied
		applyPricing(byServer, &st, now, site)
		out.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: st.AppliedPricing}
	}
	return out
}

// setPricingApplied sets the PricingApplied condition of st to c.
func setPricingApplied(obj *v1alpha1.GPUPool, st *v1alpha1.GPUPoolStatus, c metav1.Condition) {
	st.Conditions = withCondition(obj.Status.Conditions, st.Conditions, c)
}

// withCondition is conds with c, which keeps the transition time it has in
// stored while its status is the same.
func withCondition(stored, conds []metav1.Condition, c metav1.Condition) []metav1.Condition {
	conds = slices.DeleteFunc(slices.Clone(conds), func(o metav1.Condition) bool { return o.Type == c.Type })
	if old := meta.FindStatusCondition(stored, c.Type); old != nil {
		conds = append(conds, *old)
	}
	meta.SetStatusCondition(&conds, c)
	return conds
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
		!equality.Semantic.DeepEqual(obj.Status.PricingByServerClock, want.PricingByServerClock) ||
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
