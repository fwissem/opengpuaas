package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/notify"
	poolcatalog "github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The sizes each pool offers are published in the status of the pool's
// GPUPool (gpupool.go), which gpureservation-pool-policy reads, so that an
// assignment for a size the pool does not offer is refused at admission
// (docs/architecture.md, section 5). The controller's own UnknownSize check
// stays as the second line of defence. The same GPUPools carry the cards
// reserved for whole-card use (spec.wholeCardOnlyCards).
const (
	// DefaultPolicyParams is the parameter ConfigMap, namespace/name.
	DefaultPolicyParams = "opengpuaas/opengpuaas-policy-params"

	// sizesDebounce is the shortest time between two publications.
	sizesDebounce = 2 * time.Second
	// sizesResync republishes now and then, which repairs a status edited
	// by hand without a slice changing.
	sizesResync = 10 * time.Minute
	// sizesStartupGrace is how long after the first publication a
	// configured pool never seen with sizes keeps its published figures: a
	// pool whose slices vanished while the controller was down still loses
	// them, without waiting for the resync.
	sizesStartupGrace = 2 * time.Minute
	// sizesEmptyConfirmDefault is sizesEmptyConfirm in production.
	sizesEmptyConfirmDefault = time.Minute
	// sizesRetryMax bounds the delay between retries after a failure.
	sizesRetryMax = time.Minute
	// sizesTimeout bounds one publication.
	sizesTimeout = 30 * time.Second
)

// sizesEmptyConfirm is how long a pool seen with sizes keeps its published
// figures after an empty inventory: they are cleared only when an inventory
// this much later is still empty (a driver pod restarting in a DaemonSet
// rollout must not remove and re-add them). A variable for the envtest
// suite, which shortens it before the manager starts.
var sizesEmptyConfirm = sizesEmptyConfirmDefault

// ParsePolicyParams parses "namespace/name". The empty string is the zero
// name: no card is then reserved for whole-card use.
func ParsePolicyParams(s string) (types.NamespacedName, error) {
	if s == "" {
		return types.NamespacedName{}, nil
	}
	ns, name, ok := strings.Cut(s, "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return types.NamespacedName{}, fmt.Errorf("policy parameters %q: want namespace/name", s)
	}
	return types.NamespacedName{Namespace: ns, Name: name}, nil
}

// SizesPublisher writes the sizes each pool offers into the status of its
// GPUPool, with the pool metrics: at start, after a ResourceSlice or DeviceClass changes (at most
// once per debounce interval), and every resync interval. It runs on the
// leader only. Failures are logged and retried; they never stop the
// controller.
type SizesPublisher struct {
	// reader lists the slices, classes and GPUPools (the manager's cache).
	reader client.Reader
	writer client.Client
	cache  cache.Cache
	pools  []string
	// managed are those of pools with a GPUPoolClass: their settings are created
	// closed, and they have the accepted nodes of the class.
	managed []string
	// preparing are the managed pools whose DeviceClass the operator is making,
	// as the last pass saw them: absent, and the pool is not being removed.
	preparing map[string]bool
	// classes are what the GPUPoolClasses of the managed pools said in the last
	// pass, and gpuTeams the teams, whose access opens a pool; teamsKnown false:
	// they could not be read. For condition Open (openCondition).
	classes    map[string]poolcatalog.ClassState
	gpuTeams   []v1alpha1.GPUTeam
	teamsKnown bool
	// pricing is held for writing while the applied prices of a pool are
	// dated and written, for reading while a billing record reads them from
	// the API server (writePricedStatus, livePrices). unsettled, under it, is
	// by pool the version on which a write of prices without an answer may
	// still land. took and lastPrice are when the latest price that a billing
	// record of the pool took came into force: read by this process, and in
	// the ledger (nil: no billing). All of it serves the discounts of the
	// teams too, by teamPriceKey (writeTeamStatus, readDiscounts).
	pricing   sync.RWMutex
	unsettled map[string]string
	took      pricesTaken
	discounts billing.SeenDiscounts // of the teams (readDiscounts)
	lastPrice func(key string) time.Time
	// currency gives the currency a price seen now gets (the TeamPublisher's);
	// known false: not read yet, and a new price
	// is marked so (applyPricing). Nil: cost units.
	currency func(context.Context) (currency string, known bool)
	// levels gives the configured service levels (the TeamPublisher's), which
	// the factors of the prices name; nil, or none: not known.
	levels func() teams.Levels
	// serverDate is the API server's time, zero when its answer had none: while
	// this node's clock differs from it, prices are seen by both (writePricedStatus).
	// Nil: one clock (tests).
	serverDate func(context.Context) (time.Time, error)
	// history receives the cards and the pool figures of each publish (the
	// usage histories, decision 38); nil: none.
	history *historyWriter
	// newPoolsDefault gives the default of a GPUPool created now (the setting
	// newPoolsDefault, read from the TeamPublisher); ok false: the settings
	// are not known yet and no pool is created. Nil: true.
	newPoolsDefault func(context.Context) (value, ok bool)
	// migMode gives the cluster's MIG setting (the TeamPublisher's), against
	// which the GPUPools' MIGModeMismatch is written. Nil: no source, the
	// condition stays as stored (status.migMode is still written).
	migMode func() inventory.Mode
	// waitingLogged holds the pools whose creation is waiting for the
	// settings, so that each is logged once.
	waitingLogged map[string]bool
	opts          inventory.Options

	debounce, resync, retryMax time.Duration
	// informerTimeout bounds the wait for each informer in Watch.
	informerTimeout time.Duration
	trigger         chan struct{}
	// seen holds the configured pools of which this process has computed an
	// inventory with at least one size. Until a pool is seen, and for
	// startupGrace after the first publication, its published figures are
	// kept and its metrics are left alone: the driver may republish its
	// slices after the controller starts, and an empty inventory then does
	// not mean the pool is gone (see protected in publish). now is the clock of the grace.
	seen         map[string]bool
	started      time.Time
	startupGrace time.Duration
	now          func() time.Time
	// armGrace arms the one-shot refresh at the end of the grace and
	// returns its stop function: without it stale figures would wait for the
	// next unrelated event or the resync. A seam for tests.
	armGrace  func(d time.Duration, f func()) (stop func())
	stopGrace func()
	// emptySince is, by seen pool, when its inventories turned empty (see
	// emptyUnconfirmed); stopConfirm, by pool, stops the refresh armed then.
	emptySince  map[string]time.Time
	stopConfirm map[string]func()
	// unknownLogged is, by pool, the reserved card identities matching no
	// card that were last logged (and by "mig/<pool>" those naming a MIG
	// card), so the same list is not logged on every refresh.
	unknownLogged map[string]string
	// poolsUnreadable is set while the GPUPools cannot be listed, so that
	// the failure is logged once, not on every retry.
	poolsUnreadable bool
	// health is, by pool and card ID, the health last published, for the
	// transitions counter; a pool's map exists once its first publish
	// seeded it. Only the publish loop uses it.
	health map[string]map[string]inventory.Health
	// reservations are the GPUReservations of this pass, for
	// status.maintenance, dropped when the pass ends; reservationsKnown is
	// false when they could not be listed, which keeps the stored list.
	reservations      []v1alpha1.GPUReservation
	reservationsKnown bool
	// unmanaged are this pass's nodes outside OpenGPUaaS (unmanagedNodes),
	// nil when unknown; outsideCards every pool's cards on them, by pool;
	// claimNodes the allocated claims of the pools' drivers and their node
	// (gpuClaimNodes). All dropped when the pass ends.
	unmanaged    map[string]bool
	outsideCards map[string][]inventory.Card
	claimNodes   map[string]string
	// passSlices are this pass's ResourceSlices, for the GPU stack switch,
	// dropped when the pass ends.
	passSlices []resourcev1.ResourceSlice
	// gpuStackOn gives the setting switchGPUStack (the TeamPublisher's); nil:
	// off. stackWaits are, by node, the switch's current waits, migWritten
	// when the switch wrote a node's nvidia.com/mig.config, kept until the
	// state is seen leaving success or migSettle passes; stopStackPoll stops
	// the refresh armed while a switch waits (decision 90). stackFacts is, by
	// node, what this run knows of a switch, settle the settle time
	// (pluginSettle). Only the publish loop uses them.
	gpuStackOn    func() bool
	stackWaits    map[string]stackWait
	migWritten    map[string]time.Time
	stopStackPoll func()
	stackFacts    map[string]*stackFacts
	settle        time.Duration
	// stopWake stops the one-shot refresh armed at the earliest future
	// date (wakeAtDates).
	stopWake func()
	// notify enqueues a maintenance webhook event, never waiting (the
	// notifier's Enqueue, decision 87); nil: no webhook. notices turns the
	// status writes into those events.
	notify  func(notify.Event)
	notices maintenanceNotices
	// nodeReader reads a Node by name, uncached: its metadata for the nodes
	// whose slices publish no device (flagUnpublishedNodes), the whole node
	// for its allocatable resources (flagDevicePluginNodes); and lists the
	// nodes outside OpenGPUaaS and the pods on a node coming back
	// (status.unmanagedNodes); nil: no such checks. recorder writes the Warning events on such nodes.
	nodeReader client.Reader
	recorder   record.EventRecorder
	// outside are the nodes outside OpenGPUaaS last read (nodesOutside),
	// kept while they cannot be read. Only the publish loop uses it.
	outside map[string]bool
	// nodeChecks are, by driver/node, the verdicts on the nodes whose
	// slices publish no device (flagUnpublishedNodes): kept between
	// publishes so that a node is read again only when its slices change
	// or at the resync, and gets one event when it turns so.
	nodeChecks map[string]nodeCheck
	// pluginChecks are, by driver/node, the verdicts on the nodes of the
	// pools' drivers that advertise device-plugin GPUs
	// (flagDevicePluginNodes), kept the same way.
	pluginChecks map[string]pluginCheck
}

// wakeAtDates arms one refresh just after the earliest future date of
// spec.maintenance, so that the free counts and status.maintenance follow
// it then, not at the next resync; or, if that is sooner, at which the price of a
// managed pool begins or ends, for condition Open.
func (p *SizesPublisher) wakeAtDates(gps []v1alpha1.GPUPool) {
	if p.stopWake != nil {
		p.stopWake()
		p.stopWake = nil
	}
	now := p.now()
	next := earliestFutureMaintenance(gps, now)
	for i := range gps {
		if gp := &gps[i]; slices.Contains(p.managed, gp.Name) {
			at := poolcatalog.SettingsFacts(gp, poolcatalog.LeastHolding(gp.Spec.Mode), "", now).Price.Changes
			if !at.IsZero() && (next.IsZero() || at.Before(next)) {
				next = at
			}
		}
	}
	if !next.IsZero() && p.armGrace != nil {
		// At most one resync away: each publish arms it again, and a date
		// centuries ahead (Sub saturates) must not wrap to a negative wait.
		wait := next.Sub(now)
		if p.resync > 0 {
			wait = min(wait, p.resync)
		}
		p.stopWake = p.armGrace(wait+time.Second, p.Notify)
	}
}

// NewSizesPublisher builds the publisher for the reconciler's pools.
func NewSizesPublisher(c cache.Cache, writer client.Client, cfg Config) *SizesPublisher {
	return &SizesPublisher{
		reader:  c,
		cache:   c,
		writer:  writer,
		pools:   slices.Clone(cfg.Pools),
		managed: slices.Clone(cfg.ManagedPools),
		opts: inventory.Options{ProductAttribute: cfg.ProductAttribute, CardAttribute: cfg.CardAttribute,
			TypeAttribute: cfg.TypeAttribute, ParentAttribute: cfg.ParentAttribute,
			DriverVersionAttribute: cfg.DriverVersionAttribute, CUDAVersionAttribute: cfg.CUDAVersionAttribute},
		debounce:        sizesDebounce,
		resync:          sizesResync,
		retryMax:        sizesRetryMax,
		informerTimeout: informerTimeout,
		trigger:         make(chan struct{}, 1),

		unknownLogged: map[string]string{},
		seen:          map[string]bool{},
		startupGrace:  sizesStartupGrace,
		settle:        pluginSettle,
		now:           time.Now,
		armGrace: func(d time.Duration, f func()) func() {
			t := time.AfterFunc(d, f)
			return func() { t.Stop() }
		},
	}
}

// newSizesPublisher is the publisher of r's pools, with what it takes from the
// settings and, for the prices, from the API server. The team publisher shares
// its lock on the prices.
func (r *GPUReservationReconciler) newSizesPublisher(c cache.Cache) *SizesPublisher {
	p, tp := NewSizesPublisher(c, r.client, r.cfg), r.teamPublisher
	p.newPoolsDefault = tp.NewPoolsDefault
	p.currency = liveCurrency(r.apiReader, tp.params)
	p.levels = func() teams.Levels { return tp.Settings().Levels }
	if r.serverTime != nil {
		p.serverDate = func(ctx context.Context) (time.Time, error) { return r.serverTime(ctx, tp.params) }
	}
	p.migMode = func() inventory.Mode { return tp.Settings().MIGMode }
	p.gpuStackOn = func() bool { return tp.Settings().SwitchGPUStack }
	tp.prices = p
	return p
}

// Notify asks for a publication. It never blocks: requests made while one is
// pending are merged.
func (p *SizesPublisher) Notify() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// watchInformer adds h to the informer of obj in c; see informerWatch.add.
func (p *SizesPublisher) watchInformer(ctx context.Context, c cache.Cache, obj client.Object, h toolscache.ResourceEventHandler, opts ...cache.InformerGetOption) {
	_ = informerWatch{cache: c, timeout: p.informerTimeout, resync: p.resync}.add(ctx, obj, "", h, opts...) // logged by add
}

// Watch makes changes of the ResourceSlices, DeviceClasses, claims,
// assignments, nodes outside OpenGPUaaS and GPUPools in the cache trigger a
// publication. The informers
// are those the reconciler watches, except the GPUPool one.
func (p *SizesPublisher) Watch(ctx context.Context, c cache.Cache) {
	h := toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { p.Notify() },
		UpdateFunc: func(o, n any) {
			oldSlice, ook := o.(*resourcev1.ResourceSlice)
			newSlice, nok := n.(*resourcev1.ResourceSlice)
			if ook && nok && !sliceDevicesChanged(&oldSlice.Spec, &newSlice.Spec) {
				return
			}
			p.Notify()
		},
		DeleteFunc: func(any) { p.Notify() },
	}
	for _, obj := range []client.Object{&resourcev1.ResourceSlice{}, &resourcev1.DeviceClass{}} {
		p.watchInformer(ctx, c, obj, h)
	}
	// The pool metrics count free devices: an allocation that appears or
	// goes away refreshes them. The sizes do not depend on claims, so such
	// a run patches nothing.
	claims := toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(o any) {
			if c, ok := o.(*resourcev1.ResourceClaim); ok && c.Status.Allocation != nil {
				p.Notify()
			}
		},
		UpdateFunc: func(o, n any) {
			oc, ook := o.(*resourcev1.ResourceClaim)
			nc, nok := n.(*resourcev1.ResourceClaim)
			if ook && nok && !equality.Semantic.DeepEqual(oc.Status.Allocation, nc.Status.Allocation) {
				p.Notify()
			}
		},
		DeleteFunc: func(any) { p.Notify() },
	}
	p.watchInformer(ctx, c, &resourcev1.ResourceClaim{}, claims)
	p.watchInformer(ctx, c, &v1alpha1.GPUReservation{}, p.reservationPublicationEvents())
	// The nodes outside OpenGPUaaS (F13), metadata only and only those
	// labelled so (CacheOptions): a node that gets the label is added, one
	// that loses it is deleted from the informer. Their status heartbeats
	// are updates that change no label, which publish nothing. Never held
	// back on sync, as the GPUPool watch below.
	nodes := toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { p.Notify() },
		DeleteFunc: func(any) { p.Notify() },
	}
	p.watchInformer(ctx, c, unmanagedNodeMetadata(), nodes, cache.BlockUntilSynced(false))
	// The accepted nodes of the managed pools. Without such a pool their kind
	// may not be installed, and nothing asks for it.
	if len(p.managed) > 0 {
		p.watchInformer(ctx, c, &v1alpha1.GPUPoolClass{}, toolscache.ResourceEventHandlerFuncs{
			AddFunc: func(any) { p.Notify() },
			UpdateFunc: func(o, n any) {
				oc, ook := o.(*v1alpha1.GPUPoolClass)
				nc, nok := n.(*v1alpha1.GPUPoolClass)
				if !ook || !nok || poolClassChanged(oc, nc) {
					p.Notify()
				}
			},
			DeleteFunc: func(any) { p.Notify() },
		}, cache.BlockUntilSynced(false))
		// The access of the teams, which opens a pool too (condition Open).
		p.watchInformer(ctx, c, &v1alpha1.GPUTeam{}, toolscache.ResourceEventHandlerFuncs{
			AddFunc: func(any) { p.Notify() },
			UpdateFunc: func(o, n any) {
				ot, ook := o.(*v1alpha1.GPUTeam)
				nt, nok := n.(*v1alpha1.GPUTeam)
				if !ook || !nok || ot.Generation != nt.Generation {
					p.Notify()
				}
			},
			DeleteFunc: func(any) { p.Notify() },
		}, cache.BlockUntilSynced(false))
	}
	// The GPUPool watch comes last and never fails the others: the pool
	// metrics must not depend on the CRD being established or on the right
	// to read it (Rule 1). Without it the resync still mirrors the pools,
	// and the informer does not hold Start back while it syncs.
	pools := toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { p.Notify() },
		// Every update, status included, so that a foreign write of the
		// status is repaired within the debounce. Our own write causes at
		// most one more run, which writes nothing: publish compares the
		// status with what it computes first.
		UpdateFunc: func(any, any) { p.Notify() },
		DeleteFunc: func(any) { p.Notify() },
	}
	p.watchInformer(ctx, c, &v1alpha1.GPUPool{}, pools, cache.BlockUntilSynced(false))
}

// reservationPublicationKey identifies the pool and reason of a waiting
// reservation that contributes to the queue gauge or demand figures.
func reservationPublicationKey(o any) string {
	ga, ok := o.(*v1alpha1.GPUReservation)
	if !ok || !ga.DeletionTimestamp.IsZero() || !waitsForPool(ga, v1alpha1.ReasonQueued, v1alpha1.ReasonNoCapacity) {
		return ""
	}
	return ga.Spec.Pool + "/" + reservedReason(ga)
}

func (p *SizesPublisher) reservationPublicationEvents() toolscache.ResourceEventHandlerFuncs {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(o any) {
			if reservationPublicationKey(o) != "" {
				p.Notify()
			}
		},
		UpdateFunc: func(o, n any) {
			if reservationPublicationKey(o) != reservationPublicationKey(n) || maintenanceKey(o) != maintenanceKey(n) {
				p.Notify()
			}
		},
		DeleteFunc: func(any) { p.Notify() },
	}
}

// Start runs until ctx ends. It is a manager Runnable and needs leader
// election (the default), so only the active replica writes.
func (p *SizesPublisher) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("sizes-publisher")
	ctx = logf.IntoContext(ctx, log)
	log.Info("publishing pool sizes and metrics", "pools", p.pools)
	// The informers are the manager's, started and synced before a leader
	// runnable starts. Without a watch the resync still publishes.
	p.Watch(ctx, p.cache)
	p.Notify()
	resync := time.NewTicker(p.resync)
	defer resync.Stop()
	defer func() {
		if p.stopGrace != nil {
			p.stopGrace()
		}
		if p.stopWake != nil {
			p.stopWake()
		}
		for _, stop := range p.stopConfirm {
			stop()
		}
	}()
	runDebounced(ctx, "pool sizes", p.trigger, resync.C, p.debounce, p.retryMax, p.publish)
	return nil
}

// runDebounced calls fn once per trigger, at most once per interval, merging
// the triggers that arrive meanwhile. A tick of resync triggers too. When fn
// fails it is called again after a delay that doubles from interval up to
// retryMax, unless a trigger comes first.
func runDebounced(ctx context.Context, what string, trigger <-chan struct{}, resync <-chan time.Time, interval, retryMax time.Duration, fn func(context.Context) error) {
	var last time.Time
	retry := interval
	var retryC <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
		case <-resync:
		case <-retryC:
		}
		if wait := time.Until(last.Add(interval)); !last.IsZero() && wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
		// Triggers that arrived while waiting are covered by this call.
		select {
		case <-trigger:
		default:
		}
		last = time.Now()
		if err := fn(ctx); err != nil {
			logf.FromContext(ctx).Error(err, "publish "+what+"; retrying", "retryIn", retry.String())
			retryC = time.After(retry)
			retry = min(2*retry, retryMax)
			continue
		}
		retryC, retry = nil, interval
	}
}

// publish computes every pool's inventory and writes the GPUPool statuses
// and the pool metrics from it. The GPUPools are listed once, for the cards
// reserved for whole-card use (spec.wholeCardOnlyCards), which the pool
// metrics reflect, and for the statuses. The pool metrics must not depend on
// reading them (Rule 1): when the list fails (the kind is not served, a
// refusal, a timeout) the inventories and gauges are computed with no card
// reserved, and the error is returned at the end for the retry.
func (p *SizesPublisher) publish(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, sizesTimeout)
	defer cancel()
	var gpuPools v1alpha1.GPUPoolList
	listErr := p.reader.List(ctx, &gpuPools)
	if listErr != nil {
		gpuPools = v1alpha1.GPUPoolList{}
		if !p.poolsUnreadable {
			p.poolsUnreadable = true
			logf.FromContext(ctx).Error(listErr, "list GPUPools; the pool metrics are computed with no card reserved until they can be read")
		}
	} else {
		p.poolsUnreadable = false
	}
	reserved := poolcatalog.ReservedCards(gpuPools.Items, p.pools)
	maint := poolcatalog.MaintenanceCards(gpuPools.Items, p.pools)
	pools, sl, err := p.inventories(ctx, reserved, maint)
	if err != nil {
		// A broken DeviceClass need not hide the queues of healthy pools.
		// Keep the same publication deadline and retry on either failure.
		_, queueErr := p.publishQueue(ctx)
		return errors.Join(err, queueErr)
	}
	p.flagUnpublishedNodes(ctx, sl, pools)
	p.flagDevicePluginNodes(ctx, sl, pools)
	p.wakeAtDates(gpuPools.Items)
	if p.started.IsZero() {
		p.started = p.now()
		p.stopGrace = p.armGrace(p.startupGrace, p.Notify)
	}
	inGrace := p.now().Sub(p.started) < p.startupGrace
	// protected are the pools whose DeviceClass exists but which have shown
	// no size yet, inside the grace: an empty inventory is no evidence there;
	// and the pools seen with sizes whose inventories have been empty for
	// less than sizesEmptyConfirm (decision 82). A missing DeviceClass is
	// evidence, but in a managed pool, where the operator makes it again: its
	// renewals and the sizes it takes follow from the figures. A pool outside the configuration is not in pools at all.
	protected := map[string]bool{}
	for name, pool := range pools {
		hasSizes := pool != nil && len(pool.Sizes) > 0
		if hasSizes {
			p.seen[name] = true
			delete(p.emptySince, name)
		}
		if p.preparing[name] || pool != nil && (!p.seen[name] && inGrace || !hasSizes && p.emptyUnconfirmed(name)) {
			protected[name] = true
			// Keep its series.
			continue
		}
		if pool == nil {
			forgetPool(name)
			delete(p.health, name) // a pool that comes back seeds again
		} else {
			recordPool(pool)
			p.countHealthTransitions(pool)
			recordFullCardOnly(name, reservedCards(pool))
			p.logIgnoredCards(ctx, pool, reserved[name])
			p.logUnknownMaintenance(ctx, pool, slices.Sorted(maps.Keys(maint[name])))
		}
	}
	// The set is this pass's only: kept until the next one it would be a
	// second copy of every reservation for nothing (F3).
	defer func() {
		p.reservations, p.reservationsKnown, p.unmanaged, p.outsideCards, p.claimNodes = nil, false, nil, nil, nil
		p.passSlices = nil
	}()
	p.passSlices = sl
	// Publish inventory first, even if the reservation read times out.
	assignments, listed := p.publishQueue(ctx)
	if listed == nil {
		p.reservations, p.reservationsKnown = assignments.Items, true
		sampleDemand(demandFigures.Load(), p.pools, pools, assignments.Items)
	}
	if p.history != nil {
		p.history.sample(p.now(), pools, assignments.Items, listed == nil)
	}
	// Keep the last gauge on a failed list and retry through runDebounced.
	// Other pool status work still runs when the GPUPool list succeeded.
	if listErr != nil {
		return errors.Join(listed, fmt.Errorf("list GPUPools: %w", listErr))
	}
	teamsErr := p.readTeams(ctx)
	return errors.Join(listed, teamsErr, p.syncGPUPools(ctx, gpuPools.Items, pools, protected))
}

// readTeams lists the GPUTeams for condition Open, when there is a managed pool.
func (p *SizesPublisher) readTeams(ctx context.Context) error {
	p.gpuTeams, p.teamsKnown = nil, false
	if len(p.managed) == 0 {
		return nil
	}
	var gts v1alpha1.GPUTeamList
	if err := p.reader.List(ctx, &gts); err != nil {
		return fmt.Errorf("list GPUTeams: %w", err)
	}
	p.gpuTeams, p.teamsKnown = gts.Items, true
	return nil
}

// publishQueue is the sole writer of queue lengths. Use one snapshot of
// persisted reservations for both the gauge and subsequent status work.
func (p *SizesPublisher) publishQueue(ctx context.Context) (v1alpha1.GPUReservationList, error) {
	var assignments v1alpha1.GPUReservationList
	if err := p.reader.List(ctx, &assignments); err != nil {
		return v1alpha1.GPUReservationList{}, fmt.Errorf("list reservations for queue length and status.maintenance: %w", err)
	}
	for pool, n := range queueLengths(p.pools, assignments.Items) {
		recordQueueLength(pool, n)
	}
	return assignments, nil
}

// emptyUnconfirmed reports whether a pool with an empty inventory keeps its
// published figures: it was seen with sizes and its inventories have been
// empty for less than sizesEmptyConfirm. The first empty one arms a refresh
// then, so a pool that is really gone is cleared without waiting for the
// resync.
func (p *SizesPublisher) emptyUnconfirmed(name string) bool {
	if !p.seen[name] {
		return false
	}
	if since, ok := p.emptySince[name]; ok {
		return p.now().Sub(since) < sizesEmptyConfirm
	}
	if p.emptySince == nil {
		p.emptySince = map[string]time.Time{}
	}
	p.emptySince[name] = p.now()
	if p.armGrace != nil {
		// One refresh per pool: another pool turning empty later must not
		// delay this one's clearing.
		if stop := p.stopConfirm[name]; stop != nil {
			stop()
		}
		if p.stopConfirm == nil {
			p.stopConfirm = map[string]func(){}
		}
		p.stopConfirm[name] = p.armGrace(sizesEmptyConfirm, p.Notify)
	}
	return true
}

// logIgnoredCards logs at info level the reserved card identities of the
// pool that name no card of it, and those that name a MIG card of a static
// pool (O6), which are ignored: each list once when it changes, not on every
// refresh.
func (p *SizesPublisher) logIgnoredCards(ctx context.Context, pool *inventory.Pool, listed []string) {
	ids, migCards := unknownCards(pool, listed), ignoredCards(pool, listed)
	if p.changedSinceLogged(pool.Name, ids) && len(ids) > 0 {
		logf.FromContext(ctx).Info("cards reserved for whole-card use that the pool does not have are ignored",
			"pool", pool.Name, "field", "spec.wholeCardOnlyCards", "unknownCards", truncatedList(ids, maxLoggedIDs), "unknownCount", len(ids))
	}
	// A pool name has no slash, so "mig/<pool>" is a key of its own.
	if p.changedSinceLogged("mig/"+pool.Name, migCards) && len(migCards) > 0 {
		logf.FromContext(ctx).Info("cards reserved for whole-card use that are MIG cards of static MIG are ignored: a MIG card cannot be taken whole",
			"pool", pool.Name, "field", "spec.wholeCardOnlyCards", "migCards", truncatedList(migCards, maxLoggedIDs), "migCount", len(migCards))
	}
}

// logUnknownMaintenance logs at info level the cards in maintenance
// (spec.maintenance) that name no card of the pool, which are ignored: once
// when the list changes.
func (p *SizesPublisher) logUnknownMaintenance(ctx context.Context, pool *inventory.Pool, listed []string) {
	// A pool name has no slash, so "maintenance/<pool>" is a key of its own.
	if ids := unknownCards(pool, listed); p.changedSinceLogged("maintenance/"+pool.Name, ids) && len(ids) > 0 {
		logf.FromContext(ctx).Info("cards in maintenance that the pool does not have are ignored",
			"pool", pool.Name, "field", "spec.maintenance", "unknownCards", truncatedList(ids, maxLoggedIDs), "unknownCount", len(ids))
	}
}

// changedSinceLogged records ids under key and reports whether they differ
// from what was recorded there last.
func (p *SizesPublisher) changedSinceLogged(key string, ids []string) bool {
	list := strings.Join(ids, ",")
	if p.unknownLogged[key] == list {
		return false
	}
	p.unknownLogged[key] = list
	return true
}

// maxLoggedIDs bounds the identities one log line lists.
const maxLoggedIDs = 20

// truncatedList joins the first limit ids, followed by how many more there are.
func truncatedList(ids []string, limit int) string {
	if len(ids) <= limit {
		return strings.Join(ids, ",")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(ids[:limit], ","), len(ids)-limit)
}

// nodesOutside returns the nodes outside OpenGPUaaS (unmanagedNodes). When
// they cannot be read it logs the error and returns the ones last read
// (E13: unreadable is not "none"), so that a node outside never comes back
// into the published figures on an outage. p.unmanaged gets only a set read
// this pass: status.unmanagedNodes is kept, not recomputed, on a failed read.
func (p *SizesPublisher) nodesOutside(ctx context.Context) map[string]bool {
	nodes, err := unmanagedNodes(ctx, p.nodeReader)
	if err != nil {
		logf.FromContext(ctx).Error(err, "read the nodes outside OpenGPUaaS; the ones last read stay out of the pools' figures")
		p.unmanaged = nil
		return p.outside
	}
	p.outside, p.unmanaged = nodes, nodes
	return nodes
}

// inventories builds the inventory of each pool; a pool whose DeviceClass is
// missing maps to nil. Sizes do not depend on allocations; the claims are
// read for the free devices of the pool metrics. reserved are the cards
// reserved for whole-card use, maint the cards in maintenance, by pool: a
// card whose date has passed is withdrawn. The slices read are returned too.
func (p *SizesPublisher) inventories(ctx context.Context, reserved map[string][]string,
	maint map[string]map[string]time.Time) (map[string]*inventory.Pool, []resourcev1.ResourceSlice, error) {
	var sl resourcev1.ResourceSliceList
	if err := p.reader.List(ctx, &sl); err != nil {
		return nil, nil, fmt.Errorf("list resource slices: %w", err)
	}
	var claims resourcev1.ResourceClaimList
	if err := p.reader.List(ctx, &claims); err != nil {
		return nil, nil, fmt.Errorf("list resource claims: %w", err)
	}
	out := make(map[string]*inventory.Pool, len(p.pools))
	var errs []error
	// The nodes outside OpenGPUaaS count in no pool's figures.
	unmanaged := p.nodesOutside(ctx)
	p.outsideCards = map[string][]inventory.Card{}
	p.preparing, p.classes = map[string]bool{}, map[string]poolcatalog.ClassState{}
	drivers := map[string]bool{}
	for _, name := range p.pools {
		var nodes map[string]bool
		managed := slices.Contains(p.managed, name)
		if managed {
			var err error
			if nodes, p.classes[name], err = PoolState(ctx, p.reader, name); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		var class resourcev1.DeviceClass
		if err := p.reader.Get(ctx, client.ObjectKey{Name: name}, &class); err != nil {
			if apierrors.IsNotFound(err) {
				out[name] = nil
				p.preparing[name] = managed && !p.classes[name].Removed
				continue
			}
			errs = append(errs, fmt.Errorf("get device class %s: %w", name, err))
			continue
		}
		opts := p.opts
		opts.FullCardOnly = poolcatalog.CardSet(reserved[name])
		opts.Maintenance, opts.MaintenanceEnd = maint[name], p.now()
		opts.UnmanagedNodes = unmanaged
		opts.Nodes = nodes
		drivers[DriverName(&class)] = true
		pool, err := inventory.Build(ctx, &class, DriverName(&class), sl.Items, claims.Items, opts)
		if err != nil {
			errs = append(errs, fmt.Errorf("inventory of pool %s: %w", name, err))
			continue
		}
		out[name] = pool
		p.outsideCards[name] = pool.Unmanaged
	}
	// One pool failing must not remove the published sizes of another, nor
	// publish a partial view: nothing is written until every pool is read.
	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}
	p.claimNodes = gpuClaimNodes(claims.Items, sl.Items, drivers)
	return out, sl.Items, nil
}
