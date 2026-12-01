package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// The sizes each pool offers are published in the parameter ConfigMap of
// gpureservation-policy, so that an assignment for a size the pool does not
// offer is refused at admission (docs/architecture.md, section 5). The
// controller's own UnknownSize check stays as the second line of defence.
const (
	// SizesKeyPrefix starts the ConfigMap keys the controller writes: one
	// key per pool, "sizes.<pool>", whose value is the comma-separated sizes
	// the pool offers, smallest first, as canonical quantities.
	SizesKeyPrefix = "sizes."
	// DefaultPolicyParams is the parameter ConfigMap, namespace/name.
	DefaultPolicyParams = "opengpuaas/opengpuaas-policy-params"

	// sizesDebounce is the shortest time between two publications.
	sizesDebounce = 2 * time.Second
	// sizesResync republishes now and then, which repairs a key edited by
	// hand without a slice changing.
	sizesResync = 10 * time.Minute
	// sizesStartupGrace is how long after the first publication a
	// configured pool never seen with sizes keeps its published key: a
	// pool whose slices vanished while the controller was down still loses
	// it, without waiting for the resync.
	sizesStartupGrace = 2 * time.Minute
	// sizesRetryMax bounds the delay between retries after a failure.
	sizesRetryMax = time.Minute
	// sizesTimeout bounds one publication.
	sizesTimeout = 30 * time.Second
)

// ParsePolicyParams parses "namespace/name". The empty string is the zero
// name, which turns publication off.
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

// sizesKey is the ConfigMap key of a pool's sizes.
func sizesKey(pool string) string { return SizesKeyPrefix + pool }

// sizesValue renders a pool's sizes as the ConfigMap holds them.
func sizesValue(p *inventory.Pool) string { return strings.Join(p.SizeNames(), ",") }

// desiredSizes returns the sizes keys the ConfigMap must hold: one per pool
// that offers at least one size. A pool whose DeviceClass is missing or whose
// driver publishes no sizes yet gets no key, so admission lets its requests
// through and the controller decides (DeviceClassNotFound, or UnknownSize,
// which recovers once the driver publishes): an empty list would refuse
// every request for good.
func desiredSizes(pools map[string]*inventory.Pool) map[string]string {
	want := map[string]string{}
	for name, p := range pools {
		if p != nil && len(p.Sizes) > 0 {
			want[sizesKey(name)] = sizesValue(p)
		}
	}
	return want
}

// sizesChange is the change of one sizes key.
type sizesChange struct {
	Key, Old, New string
	// Removed is true when the key goes away.
	Removed bool
}

// diffSizes compares the sizes keys of data with want. Keys that do not
// start with SizesKeyPrefix are never looked at. The changes are sorted by
// key.
func diffSizes(data, want map[string]string) []sizesChange {
	var changes []sizesChange
	for k, v := range want {
		if old, ok := data[k]; !ok || old != v {
			changes = append(changes, sizesChange{Key: k, Old: old, New: v})
		}
	}
	for k, old := range data {
		if _, keep := want[k]; strings.HasPrefix(k, SizesKeyPrefix) && !keep {
			changes = append(changes, sizesChange{Key: k, Old: old, Removed: true})
		}
	}
	slices.SortFunc(changes, func(a, b sizesChange) int { return strings.Compare(a.Key, b.Key) })
	return changes
}

// sizesPatch is the JSON merge patch that applies the changes and nothing
// else: it names only the changed sizes keys (null removes one) and carries
// the resourceVersion that was read, so a concurrent edit makes it fail with
// a conflict instead of being overwritten.
func sizesPatch(resourceVersion string, changes []sizesChange) ([]byte, error) {
	data := make(map[string]any, len(changes))
	for _, c := range changes {
		if c.Removed {
			data[c.Key] = nil
		} else {
			data[c.Key] = c.New
		}
	}
	return json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": resourceVersion},
		"data":     data,
	})
}

// SizesPublisher writes the sizes each pool offers into the parameter
// ConfigMap: at start, after a ResourceSlice or DeviceClass changes (at most
// once per debounce interval), and every resync interval. It runs on the
// leader only. Failures are logged and retried; they never stop the
// controller.
type SizesPublisher struct {
	// reader lists the slices and classes (the manager's cache).
	reader client.Reader
	// apiReader reads the ConfigMap uncached: the controller may get only
	// that one ConfigMap, so no ConfigMap is cached.
	apiReader client.Reader
	writer    client.Client
	cache     cache.Cache
	params    types.NamespacedName
	pools     []string
	opts      inventory.Options

	debounce, resync, retryMax time.Duration
	trigger                    chan struct{}
	// paramsMissing is set while the ConfigMap is not found, so that its
	// absence is logged at error level once, not on every retry.
	paramsMissing bool
	// seen holds the configured pools of which this process has computed an
	// inventory with at least one size. Until a pool is seen, and for
	// startupGrace after the first publication, its sizes key is not
	// removed and its metrics are left alone: the driver may republish its
	// slices after the controller starts, and an empty inventory then does
	// not mean the pool is gone (see protected in publish). now is the clock of the grace.
	seen         map[string]bool
	started      time.Time
	startupGrace time.Duration
	now          func() time.Time
	// armGrace arms the one-shot refresh at the end of the grace and
	// returns its stop function: without it a stale key would wait for the
	// next unrelated event or the resync. A seam for tests.
	armGrace  func(d time.Duration, f func()) (stop func())
	stopGrace func()
	// unknownLogged is, by pool, the reserved card identities matching no
	// card that were last logged, so the same list is not logged on every
	// refresh.
	unknownLogged map[string]string
}

// errReported marks an error publish has already logged; runDebounced
// retries it without logging it again.
var errReported = errors.New("already reported")

// errParamsMissing is the error of readParams when the ConfigMap does not
// exist: no card is then reserved, which the metrics may show.
var errParamsMissing = errors.New("not found")

// NewSizesPublisher builds the publisher for the reconciler's pools.
func NewSizesPublisher(c cache.Cache, apiReader client.Reader, writer client.Client, params types.NamespacedName, cfg Config) *SizesPublisher {
	return &SizesPublisher{
		reader:    c,
		cache:     c,
		apiReader: apiReader,
		writer:    writer,
		params:    params,
		pools:     slices.Clone(cfg.Pools),
		opts:      inventory.Options{ProductAttribute: cfg.ProductAttribute, CardAttribute: cfg.CardAttribute},
		debounce:  sizesDebounce,
		resync:    sizesResync,
		retryMax:  sizesRetryMax,
		trigger:   make(chan struct{}, 1),

		unknownLogged: map[string]string{},
		seen:          map[string]bool{},
		startupGrace:  sizesStartupGrace,
		now:           time.Now,
		armGrace: func(d time.Duration, f func()) func() {
			t := time.AfterFunc(d, f)
			return func() { t.Stop() }
		},
	}
}

// Notify asks for a publication. It never blocks: requests made while one is
// pending are merged.
func (p *SizesPublisher) Notify() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// Watch makes changes of the ResourceSlices, DeviceClasses, claims,
// assignments and GPUPools in the cache trigger a publication. The informers
// are those the reconciler watches, except the GPUPool one.
func (p *SizesPublisher) Watch(ctx context.Context, c cache.Cache) error {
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
		inf, err := c.GetInformer(ctx, obj)
		if err != nil {
			return fmt.Errorf("informer for %T: %w", obj, err)
		}
		if _, err := inf.AddEventHandler(h); err != nil {
			return fmt.Errorf("watch %T: %w", obj, err)
		}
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
	inf, err := c.GetInformer(ctx, &resourcev1.ResourceClaim{})
	if err != nil {
		return fmt.Errorf("informer for claims: %w", err)
	}
	if _, err := inf.AddEventHandler(claims); err != nil {
		return fmt.Errorf("watch claims: %w", err)
	}
	// The queue length metric: an assignment that enters or leaves the
	// queue refreshes it from the cache, which the gate alone cannot keep
	// exact (it does not run when a queued assignment goes away).
	queued := func(o any) bool {
		ga, ok := o.(*v1alpha1.GPUReservation)
		return ok && waitsForPool(ga, v1alpha1.ReasonQueued)
	}
	assignments := toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(o any) {
			if queued(o) {
				p.Notify()
			}
		},
		UpdateFunc: func(o, n any) {
			if queued(o) != queued(n) {
				p.Notify()
			}
		},
		DeleteFunc: func(any) { p.Notify() },
	}
	inf, err = c.GetInformer(ctx, &v1alpha1.GPUReservation{})
	if err != nil {
		return fmt.Errorf("informer for assignments: %w", err)
	}
	if _, err := inf.AddEventHandler(assignments); err != nil {
		return fmt.Errorf("watch assignments: %w", err)
	}
	// The GPUPool watch comes last and never fails the others: the sizes of
	// the ConfigMap must not depend on the CRD being established or on the
	// right to read it (Rule 1). Without it the resync still mirrors the
	// pools, and the informer does not hold Start back while it syncs.
	pools := toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { p.Notify() },
		// Every update, status included, so that a foreign write of the
		// status is repaired within the debounce. Our own write causes at
		// most one more run, which writes nothing: publish compares the
		// status with what it computes first.
		UpdateFunc: func(any, any) { p.Notify() },
		DeleteFunc: func(any) { p.Notify() },
	}
	poolInf, err := c.GetInformer(ctx, &v1alpha1.GPUPool{}, cache.BlockUntilSynced(false))
	if err == nil {
		_, err = poolInf.AddEventHandler(pools)
	}
	if err != nil {
		logf.FromContext(ctx).Error(err, "watch GPUPools; they follow the resync only", "resync", p.resync.String())
	}
	return nil
}

// Start runs until ctx ends. It is a manager Runnable and needs leader
// election (the default), so only the active replica writes.
func (p *SizesPublisher) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("sizes-publisher").WithValues("configMap", p.params.String())
	ctx = logf.IntoContext(ctx, log)
	log.Info("publishing pool sizes and metrics", "pools", p.pools, "publishSizes", p.params.Name != "")
	// The informers are the manager's, started and synced before a leader
	// runnable starts. Without the watch the resync still publishes.
	if err := p.Watch(ctx, p.cache); err != nil {
		log.Error(err, "watch slices, device classes, claims and assignments; sizes follow the resync only", "resync", p.resync.String())
	}
	p.Notify()
	resync := time.NewTicker(p.resync)
	defer resync.Stop()
	defer func() {
		if p.stopGrace != nil {
			p.stopGrace()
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
			if errors.Is(err, errReported) {
				logf.FromContext(ctx).V(1).Info("publish "+what+"; retrying", "error", err.Error(), "retryIn", retry.String())
			} else {
				logf.FromContext(ctx).Error(err, "publish "+what+"; retrying", "retryIn", retry.String())
			}
			retryC = time.After(retry)
			retry = min(2*retry, retryMax)
			continue
		}
		retryC, retry = nil, interval
	}
}

// publish computes every pool's sizes and patches the changed sizes keys.
// It reads the parameter ConfigMap first, for the cards reserved for
// whole-card use (fullCardOnly.<pool>), which the pool metrics reflect. The
// metrics are refreshed when the ConfigMap does not exist (no card is
// reserved then), not when it cannot be read: the marking is then unknown.
func (p *SizesPublisher) publish(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, sizesTimeout)
	defer cancel()
	var cm *corev1.ConfigMap
	var cmErr error
	if p.params.Name != "" {
		cm, cmErr = p.readParams(ctx)
		if cmErr != nil && !errors.Is(cmErr, errParamsMissing) {
			// The marking is unknown: gauges computed without it would
			// pretend that no card is reserved. Keep the last ones.
			return cmErr
		}
	}
	var reserved map[string][]string
	if cm != nil {
		reserved = fullCardOnlyFrom(cm.Data, p.pools)
	}
	pools, err := p.inventories(ctx, reserved)
	if err != nil {
		return err
	}
	if p.started.IsZero() {
		p.started = p.now()
		p.stopGrace = p.armGrace(p.startupGrace, p.Notify)
	}
	inGrace := p.now().Sub(p.started) < p.startupGrace
	// protected are the pools whose DeviceClass exists but which have shown
	// no size yet, inside the grace: an empty inventory is no evidence there.
	// A missing DeviceClass is evidence, and a pool outside the
	// configuration is not in pools at all.
	protected := map[string]bool{}
	for name, pool := range pools {
		if pool != nil && len(pool.Sizes) > 0 {
			p.seen[name] = true
		}
		if pool != nil && !p.seen[name] && inGrace {
			protected[name] = true
			// Keep its series.
			continue
		}
		if pool == nil {
			forgetPool(name)
		} else {
			recordPool(pool)
			recordFullCardOnly(name, reservedCards(pool))
			p.logUnknownCards(ctx, pool, reserved[name])
		}
	}
	// The queue gauge follows the gate; this refresh corrects it after a
	// queued assignment went away without passing the gate again.
	var assignments v1alpha1.GPUReservationList
	if err := p.reader.List(ctx, &assignments); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments for the queue length metric")
	} else {
		for pool, n := range queueLengths(p.pools, assignments.Items) {
			recordQueueLength(pool, n)
		}
	}
	// The ConfigMap first: admission reads it, and a slow GPUPool list must
	// not eat its deadline. The GPUPool objects mirror the same inventories;
	// a failure of either does not hold back the other.
	sizesErr := p.publishSizes(ctx, cm, cmErr, pools, protected)
	return errors.Join(sizesErr, p.syncGPUPools(ctx, pools, protected))
}

// publishSizes patches the changed sizes keys of the parameter ConfigMap cm.
func (p *SizesPublisher) publishSizes(ctx context.Context, cm *corev1.ConfigMap, cmErr error, pools map[string]*inventory.Pool, protected map[string]bool) error {
	if p.params.Name == "" {
		// Metrics only: --policy-params is empty.
		return nil
	}
	if cmErr != nil {
		return cmErr
	}
	changes := diffSizes(cm.Data, desiredSizes(pools))
	// A pool that was never seen with sizes, within the grace, is not
	// taken for gone: its key stays. Keys of pools that left the
	// configuration are removed at once.
	changes = slices.DeleteFunc(changes, func(c sizesChange) bool {
		return c.Removed && protected[strings.TrimPrefix(c.Key, SizesKeyPrefix)]
	})
	if len(changes) == 0 {
		return nil
	}
	body, err := sizesPatch(cm.ResourceVersion, changes)
	if err != nil {
		return err
	}
	if err := p.writer.Patch(ctx, cm, client.RawPatch(types.MergePatchType, body)); err != nil {
		return fmt.Errorf("patch the sizes of the policy parameters: %w", err)
	}
	log := logf.FromContext(ctx)
	for _, c := range changes {
		pool := strings.TrimPrefix(c.Key, SizesKeyPrefix)
		if c.Removed {
			log.Info("pool sizes removed from the policy parameters", "pool", pool, "key", c.Key, "previous", c.Old)
		} else {
			log.Info("pool sizes published", "pool", pool, "key", c.Key, "sizes", c.New, "previous", c.Old)
		}
	}
	return nil
}

// readParams reads the parameter ConfigMap, uncached. Its absence is logged
// at error level once; the retries until it reappears are logged at debug
// level only.
func (p *SizesPublisher) readParams(ctx context.Context) (*corev1.ConfigMap, error) {
	var cm corev1.ConfigMap
	if err := p.apiReader.Get(ctx, p.params, &cm); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("get the policy parameters: %w", err)
		}
		if p.paramsMissing {
			return nil, fmt.Errorf("the policy parameters do not exist: %w (%w)", errParamsMissing, errReported)
		}
		p.paramsMissing = true
		logf.FromContext(ctx).Error(err, "the policy parameters do not exist; pool sizes are not published until an administrator creates them")
		return nil, fmt.Errorf("the policy parameters do not exist: %w (%w)", errParamsMissing, errReported)
	}
	if p.paramsMissing {
		p.paramsMissing = false
		logf.FromContext(ctx).Info("the policy parameters exist again; publishing pool sizes")
	}
	return &cm, nil
}

// logUnknownCards logs at info level the reserved card identities of the
// pool that name no card of it, which are ignored: once when the list
// changes, not on every refresh.
func (p *SizesPublisher) logUnknownCards(ctx context.Context, pool *inventory.Pool, ids []string) {
	ids = unknownCards(pool, ids)
	unknown := strings.Join(ids, ",")
	if p.unknownLogged[pool.Name] == unknown {
		return
	}
	p.unknownLogged[pool.Name] = unknown
	if unknown != "" {
		logf.FromContext(ctx).Info("cards reserved for whole-card use that the pool does not have are ignored",
			"pool", pool.Name, "key", fullCardOnlyKey(pool.Name), "unknownCards", truncatedList(ids, maxLoggedIDs), "unknownCount", len(ids))
	}
}

// maxLoggedIDs bounds the identities one log line lists.
const maxLoggedIDs = 20

// truncatedList joins the first max ids, followed by how many more there are.
func truncatedList(ids []string, max int) string {
	if len(ids) <= max {
		return strings.Join(ids, ",")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(ids[:max], ","), len(ids)-max)
}

// inventories builds the inventory of each pool; a pool whose DeviceClass is
// missing maps to nil. Sizes do not depend on allocations; the claims are
// read for the free devices of the pool metrics. reserved are the cards
// reserved for whole-card use, by pool.
func (p *SizesPublisher) inventories(ctx context.Context, reserved map[string][]string) (map[string]*inventory.Pool, error) {
	var sl resourcev1.ResourceSliceList
	if err := p.reader.List(ctx, &sl); err != nil {
		return nil, fmt.Errorf("list resource slices: %w", err)
	}
	var claims resourcev1.ResourceClaimList
	if err := p.reader.List(ctx, &claims); err != nil {
		return nil, fmt.Errorf("list resource claims: %w", err)
	}
	out := make(map[string]*inventory.Pool, len(p.pools))
	var errs []error
	for _, name := range p.pools {
		var class resourcev1.DeviceClass
		if err := p.reader.Get(ctx, client.ObjectKey{Name: name}, &class); err != nil {
			if apierrors.IsNotFound(err) {
				out[name] = nil
				continue
			}
			errs = append(errs, fmt.Errorf("get device class %s: %w", name, err))
			continue
		}
		opts := p.opts
		opts.FullCardOnly = cardSet(reserved[name])
		pool, err := inventory.Build(ctx, &class, DriverName(&class), sl.Items, claims.Items, opts)
		if err != nil {
			errs = append(errs, fmt.Errorf("inventory of pool %s: %w", name, err))
			continue
		}
		out[name] = pool
	}
	// One pool failing must not remove the published sizes of another, nor
	// publish a partial view: nothing is written until every pool is read.
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}
