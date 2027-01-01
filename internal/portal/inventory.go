package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Cache times of the inventory view.
const (
	// InventoryCacheTTL bounds the API load of the inventory page: the view
	// is built at most once in this time.
	InventoryCacheTTL = 5 * time.Second
	// inventoryMinRefresh is the shortest time between two refreshes asked
	// for by users, so that "refresh" cannot be used to flood the API.
	inventoryMinRefresh = 3 * time.Second
	// inventoryErrorTTL is how long a failed build is remembered: requests
	// in that time get the same error without a call to the API.
	inventoryErrorTTL = 2 * time.Second
)

// InventoryView is what the Inventory page and GET /api/v1/inventory show.
type InventoryView struct {
	// GeneratedAt is when the view was built.
	GeneratedAt time.Time `json:"generatedAt"`
	// MarkingKnown is false when the cards reserved for whole-card use could
	// not be read (the GPUPools are unreadable): the cards then show as not
	// reserved.
	MarkingKnown bool       `json:"markingKnown"`
	Pools        []PoolView `json:"pools"`
	// catalog names the pools and their devices; never serialised.
	catalog *pools.Catalog
	// quotaHeld are the holdings that count against a team's quota, by pool
	// (quota.HeldByStatus); never serialised, and never changed: copy a
	// Quantity before using it.
	quotaHeld map[string][]quota.Holding
	// waiters are the reservations on a waiting list, by pool (waitersBy);
	// never serialised, and never changed.
	waiters map[string][]waiter
	// poolsKnown is false when the GPUPools could not be read: the catalog
	// then guesses every pool's switches and limit, so the team figures are
	// not shown.
	poolsKnown bool
	// reservations are the build's reservations, from which a page names
	// the holders of the slices its reader may see (inventoryPage); never
	// serialised, and never changed.
	reservations []v1alpha1.GPUReservation
	// allocated are, by pool, the devices the reservations' claims hold
	// (claimsOf: by resource pool and name, or by name alone for one
	// reserved before status.resourcePool existed); never serialised.
	allocated map[string]map[[2]string]bool
	// outside are the nodes outside OpenGPUaaS the build read (decision
	// 88); never serialised, and never changed.
	outside map[string]bool
	// version is a hash of what the view shows (Pools and MarkingKnown,
	// not GeneratedAt), set once per build for GET /api/v1/version: two
	// builds of the same cluster give the same version.
	version string
}

// inventoryVersion hashes the serialised pools of v.
func inventoryVersion(v *InventoryView) string {
	h := fnv.New64a()
	enc := json.NewEncoder(h)
	_ = enc.Encode(v.MarkingKnown)
	_ = enc.Encode(v.Pools)
	return strconv.FormatUint(h.Sum64(), 16)
}

// PoolView is one GPU pool.
type PoolView struct {
	// Name is the DeviceClass name; ReadableName is what pages show for it
	// (pools.Title): the display name, else model and card memory.
	Name         string `json:"name"`
	ReadableName string `json:"readableName"`
	Model        string `json:"model,omitempty"`
	// DriverVersion and CUDAVersion are what the pool's devices publish
	// (inventory.Pool): one value, "mixed: a / b", or empty when not
	// published. Informational.
	DriverVersion string `json:"driverVersion,omitempty"`
	CUDAVersion   string `json:"cudaVersion,omitempty"`
	// Problem is set instead of the rest when the pool cannot be shown: its
	// DeviceClass does not exist, or its selectors do not compile.
	Problem   string     `json:"problem,omitempty"`
	CardCount int        `json:"cardCount"`
	Sizes     []SizeView `json:"sizes"`
	Cards     []CardView `json:"cards"`
	// FragmentedCards is the number of cards with free memory that no free
	// device can take whole (the largest free device is smaller than what
	// is free).
	FragmentedCards int `json:"fragmentedCards"`
	// published are the sizes the controller published in the pool's GPUPool
	// status, what admission accepts (none: not published). For the Assign
	// form only.
	published []resource.Quantity
	// openshiftAI: the pool is open to OpenShift AI (GPUPool spec.openshiftAI).
	openshiftAI bool
	// wholeCard tells that the pool hands out whole cards (GPUPool
	// spec.mode); freeTogether is the most free whole cards on one node,
	// perNode the most cards on one node, and cardMemory what one card
	// counts (nil when the cards differ). For the Assign form only.
	wholeCard             bool
	freeTogether, perNode int
	cardMemory            *resource.Quantity
	// migMode is how the pool's driver publishes capacity (decision 26),
	// for the Pools page only: a user cannot tell the mode except by the
	// sizes offered. migMismatch is the message of the GPUPool's condition
	// MIGModeMismatch while True: no new reservation on the pool.
	migMode     inventory.Mode
	migMismatch string
	// waiters are the reservations on the pool's waiting lists. For the
	// Assign form only.
	waiters []waiter
	// The Inventory page's words (decision 37), not part of the API: Meta
	// is "2 cards, open at every access level", Free and FreeClass the chip
	// of its free slices ("4 slices free", "1 slice free", "Full"),
	// SizeChips one chip per size ("20 GB slice: 4 of 8 free").
	Meta, Free, FreeClass string   `json:"-"`
	SizeChips             []string `json:"-"`
}

// SizeView is one size and its counts.
type SizeView struct {
	Memory string `json:"memory"`
	Total  int    `json:"total"`
	Free   int    `json:"free"`
	// Held are devices that are free but held back on cards reserved for
	// whole-card use.
	Held int `json:"held"`
}

// CardView is one physical card.
type CardView struct {
	// Number is the card's number in its pool, from 1 (pools.Pool.CardNumber).
	Number int `json:"number"`
	// ID is set only when the card has no Attribute: an opaque index, since
	// the inventory's own identity embeds the node's name.
	ID string `json:"id,omitempty"`
	// Attribute is the card attribute's value, the identity used to reserve
	// a card for whole-card use. Empty when the devices disagree.
	Attribute string `json:"attribute,omitempty"`
	// FullCardOnly tells that the card is reserved for whole-card use.
	FullCardOnly bool `json:"fullCardOnly"`
	// Health is why the driver reports the card unhealthy, in words
	// (pools.HealthText); empty for a healthy card. An unhealthy card takes
	// no new reservation.
	Health string `json:"health,omitempty"`
	// Maintenance is the date (RFC 3339) from which an administrator takes
	// the card out of service (GPUPool spec.maintenance); empty when none.
	Maintenance string     `json:"maintenance,omitempty"`
	FullSize    string     `json:"fullSize,omitempty"`
	Sizes       []SizeView `json:"sizes"`
	// TotalDevices is the number of devices of the card.
	TotalDevices int `json:"totalDevices"`
	// BusyDevices is the number of devices that cannot be allocated now:
	// allocated, or overlapping an allocated one on the same card.
	BusyDevices int `json:"busyDevices"`
	// FreeDevices is the number of devices that could be allocated now, each
	// counted on its own (held-back devices count).
	FreeDevices int `json:"freeDevices"`
	// UsedMemory, FreeMemory and TotalMemory are the card's memory in use,
	// left and in all, from its counters when it has them. Empty when the
	// card has no memory figure to compute them from.
	UsedMemory  string `json:"usedMemory,omitempty"`
	FreeMemory  string `json:"freeMemory,omitempty"`
	TotalMemory string `json:"totalMemory,omitempty"`
	// UsedPercent is UsedMemory as a percentage of TotalMemory.
	UsedPercent int `json:"usedPercent"`
	// LargestFree is the largest size with a free device (held-back ones
	// included); empty when none is free.
	LargestFree string `json:"largestFree,omitempty"`
	// Fragmented tells that the card has free memory that no free device
	// can take whole.
	Fragmented bool `json:"fragmented"`
	// members are the card's devices, for the Admin view's fragmentation
	// page only: never serialised, since a resource pool usually names the
	// node.
	members []cardMember
	// card is the inventory card, for naming holders on that page only.
	card *inventory.Card
	// node is the card's node, kept out of the shared cached view (never
	// serialised): the Admin pages read it, and Node carries it only in a
	// reader's own copy, for the pools open to his teams (withNodes).
	node string
	// Node is the card's node in a reader's copy of the view, for the pools
	// open to his teams (decision 38); empty in the shared view.
	Node string `json:"node,omitempty"`
	// Bar is the card's slice bar on the Inventory page, its holders named
	// for the reader (inventoryPage); nil for a mixed pool. Line is the
	// card's figures in words ("60 of 80 GB in use, 1 slice free"). Not part
	// of the API.
	Bar  *cardBar `json:"-"`
	Line string   `json:"-"`
}

// NodeName is the card's node, for an administrator's page only.
func (c CardView) NodeName() string { return c.node }

// cardMember is a device of a card: its driver's resource pool and name.
type cardMember struct {
	pool, name string
}

// Inventory builds, and caches for InventoryCacheTTL, the view of the pools.
//
// It reads ResourceSlices and DeviceClasses. The portal's role does not
// grant list on ResourceClaims, so the devices in use are taken from the
// GPUReservation objects' status instead (status.device of an assignment that
// holds its device): the assignments are exactly the claims the controller
// owns.
type Inventory struct {
	reader  client.Reader
	pools   []string
	managed []string // those of pools with a GPUPoolClass
	opts    inventory.Options
	params  types.NamespacedName
	log     *slog.Logger
	now     func() time.Time
	// timeout bounds one build, which is shared by the requests that wait
	// for it and so does not depend on any one request's context.
	timeout time.Duration
	group   singleflight.Group
	// beforeFlight, nil in production, runs between the gate and the start
	// of the shared build; tests set it before the first View only.
	beforeFlight func()

	mu      sync.Mutex
	view    *InventoryView
	built   time.Time
	attempt time.Time // the last build, successful or not
	lastErr error     // the error of the last build, nil after a success
	warned  map[string]bool
	// outside are the nodes outside OpenGPUaaS last read (nodesOutside);
	// outsideFailing is set while they cannot be read, so that the failure
	// is logged once.
	outside        map[string]bool
	outsideFailing bool
}

// nodesOutside returns the nodes outside OpenGPUaaS, which leave every pool
// (decision 88). Unreadable, the last ones read stay out (E13: unreadable is
// not "none"); before any was read every node stays in, and the controller's
// claims and unmanaged-node-claims still keep reservations off them.
func (i *Inventory) nodesOutside(ctx context.Context) map[string]bool {
	nodes, _, err := inventory.ReadUnmanagedNodes(ctx, i.reader)
	i.mu.Lock()
	defer i.mu.Unlock()
	if err != nil {
		if !i.outsideFailing {
			i.outsideFailing = true
			i.log.Warn("the nodes outside OpenGPUaaS cannot be read; the last ones read stay out of their pools", "error", err)
		}
		return i.outside
	}
	i.outside, i.outsideFailing = nodes, false
	return nodes
}

// NewInventory returns an inventory reader of the pools in cfg, which must
// be valid. A nil now means time.Now.
func NewInventory(reader client.Reader, cfg Config, log *slog.Logger, now func() time.Time) *Inventory {
	if now == nil {
		now = time.Now
	}
	return &Inventory{
		reader:  reader,
		pools:   slices.Clone(cfg.Pools),
		managed: slices.Clone(cfg.ManagedPools),
		opts:    InventoryOptions(cfg),
		params:  cfg.PolicyParams,
		log:     log,
		now:     now,
		// A zero RequestTimeout (a Config not made by DefaultConfig) must
		// not mean no limit.
		timeout: cmpOr(cfg.RequestTimeout, DefaultRequestTimeout),
		warned:  map[string]bool{},
	}
}

// InventoryOptions are the attributes of the cards that cfg names.
func InventoryOptions(cfg Config) inventory.Options {
	return inventory.Options{ProductAttribute: cfg.ProductAttribute, CardAttribute: cfg.CardAttribute,
		TypeAttribute: cfg.TypeAttribute, ParentAttribute: cfg.ParentAttribute,
		DriverVersionAttribute: cfg.DriverVersionAttribute, CUDAVersionAttribute: cfg.CUDAVersionAttribute}
}

func cmpOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// View returns the view, reusing the last one while it is younger than
// InventoryCacheTTL. With refresh, a view older than inventoryMinRefresh is
// rebuilt. A failed build is remembered for inventoryErrorTTL (for
// inventoryMinRefresh when refresh is asked for): the error is returned
// without calling the API. Concurrent requests share one build, which does
// not hold the lock while it calls the API. The returned view is shared and
// must not be changed.
func (i *Inventory) View(ctx context.Context, refresh bool) (*InventoryView, error) {
	if v, ok, err := i.cached(refresh); ok {
		return v, err
	}
	if i.beforeFlight != nil {
		i.beforeFlight()
	}

	ch := i.group.DoChan("build", func() (any, error) {
		// Look again, whole gate included: see Authenticator.authenticate
		// in internal/auth/identity.go.
		if v, ok, err := i.cached(refresh); ok {
			return v, err
		}
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), i.timeout)
		defer cancel()
		v, err := i.build(bctx)
		i.mu.Lock()
		defer i.mu.Unlock()
		i.attempt = i.now()
		if err != nil {
			i.lastErr = err
			return nil, err
		}
		i.view, i.built, i.lastErr = v, v.GeneratedAt, nil
		return v, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.(*InventoryView), nil
	}
}

// Current is the last view built, whatever its age, or nil before the first
// build: the snapshot the page that just read it was drawn from, for the
// version it carries (pageVersion), with no build.
func (i *Inventory) Current() *InventoryView {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.view
}

// Expire makes the next View build, whatever the view's age: a write through
// the portal changed the reservations the view lists (decision 45: the
// version poll follows them). Nothing on a nil inventory.
func (i *Inventory) Expire() {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.built = time.Time{}
}

// cached applies the gate before a build: a view still young enough is
// returned, and so is the error of a recent failed build; ok is false when
// a build is due.
func (i *Inventory) cached(refresh bool) (*InventoryView, bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.now()
	if i.view != nil {
		limit := InventoryCacheTTL
		if refresh {
			limit = inventoryMinRefresh
		}
		if age := now.Sub(i.built); age >= 0 && age < limit {
			return i.view, true, nil
		}
	}
	if i.lastErr != nil {
		limit := inventoryErrorTTL
		if refresh {
			limit = inventoryMinRefresh
		}
		if since := now.Sub(i.attempt); since >= 0 && since < limit {
			return nil, true, i.lastErr
		}
	}
	return nil, false, nil
}

func (i *Inventory) build(ctx context.Context) (*InventoryView, error) {
	var slicesList resourcev1.ResourceSliceList
	if err := i.reader.List(ctx, &slicesList); err != nil {
		return nil, fmt.Errorf("list resource slices: %w", err)
	}
	var assignments v1alpha1.GPUReservationList
	if err := i.reader.List(ctx, &assignments); err != nil {
		return nil, fmt.Errorf("list assignments: %w", err)
	}
	// One list of GPUPool per build. Only the listed pools are looked up in
	// it: a GPUPool alone offers nothing. Unreadable, every pool counts as
	// switched on with no published sizes, as admission does without one; a
	// managed pool counts as switched off (pools.CatalogOptions.Managed).
	var gpuPools v1alpha1.GPUPoolList
	poolsKnown := true
	if err := i.reader.List(ctx, &gpuPools); err != nil && !meta.IsNoMatchError(err) {
		poolsKnown = false
		i.log.Warn("the GPUPools cannot be read; the published sizes and the pools switched off are not known", "error", err)
	}
	unmanaged := i.nodesOutside(ctx)
	newDefault, levels := i.catalogSettings(ctx)
	reserved := pools.ReservedCards(gpuPools.Items, i.pools)
	maint, now := pools.MaintenanceCards(gpuPools.Items, i.pools), i.now()
	cardMemory := pools.ChargedCardMemories(gpuPools.Items)
	view := &InventoryView{GeneratedAt: i.now(), MarkingKnown: poolsKnown, Pools: []PoolView{},
		quotaHeld: quotaHeldBy(assignments.Items, cardMemory), waiters: waitersBy(assignments.Items, cardMemory), poolsKnown: poolsKnown,
		reservations: assignments.Items, allocated: map[string]map[[2]string]bool{}, outside: unmanaged}
	invs := make(map[string]*inventory.Pool, len(i.pools))
	problems := map[string]string{}
	classes := map[string]pools.ClassState{} // of the managed pools; without one, closed
	for _, name := range i.pools {
		var nodes map[string]bool
		if slices.Contains(i.managed, name) {
			var state pools.ClassState
			var err error
			if nodes, state, err = controller.PoolState(ctx, i.reader, name); err != nil {
				i.log.Warn("the nodes of a pool cannot be read; the pool is not shown", "pool", name, "error", err)
				problems[name] = problemPoolClassUnreadable
				continue
			}
			classes[name] = state
		}
		var class resourcev1.DeviceClass
		if err := i.reader.Get(ctx, client.ObjectKey{Name: name}, &class); err != nil {
			if apierrors.IsNotFound(err) {
				problems[name] = problemNoClass
				if slices.Contains(i.managed, name) {
					problems[name] = problemPreparing
				}
				continue
			}
			return nil, fmt.Errorf("get device class %s: %w", name, err)
		}
		driver := controller.DriverName(&class)
		opts := i.opts
		opts.FullCardOnly = pools.CardSet(reserved[name])
		// A card whose maintenance has started leaves the free counts.
		opts.Maintenance, opts.MaintenanceEnd = maint[name], now
		opts.UnmanagedNodes = unmanaged
		opts.Nodes = nodes
		claims := i.claimsOf(name, driver, slicesList.Items, assignments.Items)
		pool, err := inventory.Build(ctx, &class, driver, slicesList.Items, claims, opts)
		if err != nil {
			i.log.Warn("inventory of a pool failed", "pool", name, "error", err)
			problems[name] = problemClassUnreadable
			continue
		}
		invs[name] = pool
		view.allocated[name] = allocatedBy(claims)
	}
	view.catalog = pools.NewCatalog(i.pools, gpuPools.Items, invs, pools.CatalogOptions{NewPoolsDefault: newDefault, Levels: levels, NumberUntitled: true,
		Managed: i.managed, Classes: classes, At: now})
	for _, name := range i.pools {
		p, _ := view.catalog.Pool(name)
		if p.Inventory == nil {
			view.Pools = append(view.Pools, problemPool(p, problems[name]))
			continue
		}
		view.Pools = append(view.Pools, poolView(p))
	}
	for j := range view.Pools {
		view.Pools[j].waiters = view.waiters[view.Pools[j].Name]
		for k := range gpuPools.Items {
			if gp := &gpuPools.Items[k]; gp.Name == view.Pools[j].Name {
				view.Pools[j].published = gp.Status.Sizes
				view.Pools[j].openshiftAI = gp.Spec.OpenShiftAI
				view.Pools[j].migMismatch = migMismatch(gp)
			}
		}
	}
	view.version = inventoryVersion(view)
	return view, nil
}

func problemPool(p pools.Pool, problem string) PoolView {
	return PoolView{Name: p.Name, ReadableName: p.Title, Problem: problem, Sizes: []SizeView{}, Cards: []CardView{}}
}

// catalogSettings reads two settings from the policy parameters, as the
// controller reads them: newPoolsDefault (absent or "" is true, "false" is
// false; true too when the parameters cannot be read, or without
// --policy-params) and the service levels (nil when they cannot be read: a
// pool of a level then opens by grant only, pools.Catalog).
func (i *Inventory) catalogSettings(ctx context.Context) (newDefault bool, levels teams.Levels) {
	if i.params.Name == "" {
		return true, nil
	}
	var cm corev1.ConfigMap
	if err := i.reader.Get(ctx, i.params, &cm); err != nil {
		if !apierrors.IsNotFound(err) {
			i.log.Warn("the policy parameters cannot be read; new pools are taken as default and no level is known", "error", err)
		}
		return true, nil
	}
	levels, _ = teams.ParseLevels(cm.Data[teams.ParamLevels]) // nil on an error
	return cm.Data[teams.ParamNewPoolsDefault] != "false", levels
}

// holdsDevice tells whether an assignment in this phase holds its device:
// the claim stays allocated until the release has finished.
func holdsDevice(a *v1alpha1.GPUReservation) bool {
	switch a.Status.Phase {
	case v1alpha1.PhaseReserved, v1alpha1.PhaseReleasing, v1alpha1.PhaseExpired:
		return a.Status.Device != ""
	}
	return false
}

// claimsOf stands in for the controller's claims of pool: one allocated
// claim per device named in the status of an assignment of the pool that
// holds its device. A device is named by its driver, resource pool (usually
// the node) and name: node-local drivers reuse device names on every node.
// An assignment reserved before status.resourcePool existed has none; it is
// matched by device name alone, which counts the device busy on every node of
// the pool, and a line in the log says so.
func (i *Inventory) claimsOf(pool, driver string, all []resourcev1.ResourceSlice, assignments []v1alpha1.GPUReservation) []resourcev1.ResourceClaim {
	var byName map[string][]string
	var claims []resourcev1.ResourceClaim
	for j := range assignments {
		a := &assignments[j]
		if a.Spec.Pool != pool || !holdsDevice(a) {
			continue
		}
		rps := []string{a.Status.ResourcePool}
		if a.Status.ResourcePool == "" {
			if byName == nil {
				byName = devicePools(driver, all)
			}
			rps = byName[a.Status.Device]
			if key := a.Namespace + "/" + a.Name; !i.warned[key] {
				i.warned[key] = true
				i.log.Info("assignment has no status.resourcePool; its device is matched by name on every resource pool", "assignment", key, "device", a.Status.Device)
			}
		}
		// Every whole card of a reservation of several (status.devices,
		// whose first is status.device).
		devices := a.Status.Devices
		if len(devices) == 0 {
			devices = []string{a.Status.Device}
		}
		var results []resourcev1.DeviceRequestAllocationResult
		for _, rp := range rps {
			for _, d := range devices {
				results = append(results, resourcev1.DeviceRequestAllocationResult{Request: "gpu", Driver: driver, Pool: rp, Device: d})
			}
		}
		claims = append(claims, resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{
			Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: results}},
		}})
	}
	return claims
}

// devicePools maps a device name to the resource pools of the driver that
// list a device of that name.
func devicePools(driver string, all []resourcev1.ResourceSlice) map[string][]string {
	byName := map[string][]string{}
	for _, s := range all {
		if s.Spec.Driver != driver {
			continue
		}
		for _, d := range s.Spec.Devices {
			if !slices.Contains(byName[d.Name], s.Spec.Pool.Name) {
				byName[d.Name] = append(byName[d.Name], s.Spec.Pool.Name)
			}
		}
	}
	return byName
}

func poolView(cp pools.Pool) PoolView {
	p := cp.Inventory
	v := PoolView{Name: p.Name, ReadableName: cp.Title, Model: p.Model, CardCount: len(p.Cards), Sizes: sizeViews(p.Sizes), Cards: []CardView{}}
	v.DriverVersion, v.CUDAVersion = p.DriverVersion, p.CUDAVersion
	v.wholeCard, v.migMode = cp.Mode == v1alpha1.PoolModeWholeCard, p.Mode
	v.freeTogether, v.perNode = p.WholeCards()
	if m, ok := p.WholeCardMemory(); ok {
		v.cardMemory = &m
	}
	for j := range p.Cards {
		c := cardView(&p.Cards[j])
		c.card = &p.Cards[j]
		c.Number = cp.CardNumber(&p.Cards[j])
		if c.Attribute != "" {
			c.ID = ""
		} else {
			c.ID = fmt.Sprintf("card-%d", j+1)
		}
		if c.Fragmented {
			v.FragmentedCards++
		}
		c.Line = cardLine(c, v.migMode, v.wholeCard)
		v.Cards = append(v.Cards, c)
	}
	v.Meta, v.Free, v.FreeClass, v.SizeChips = poolWords(cp, v)
	return v
}

// The problems of a pool that cannot be shown, as the API and the
// administrator read them.
const (
	problemNoClass         = "The device class does not exist."
	problemPreparing       = "The device class is being made by OpenGPUaaS." // of a managed pool
	problemClassUnreadable = "The pool's device class cannot be evaluated."
	// problemPoolClassUnreadable: of a managed pool.
	problemPoolClassUnreadable = "The nodes of the pool (its GPUPoolClass) cannot be read."
)

// UserProblem is Problem in a user's words (F9 wording, F11 and F12): no
// class name.
func (v PoolView) UserProblem() string {
	switch v.Problem {
	case problemNoClass:
		return "This pool is not set up yet."
	case problemPreparing:
		return "This pool is being prepared."
	case problemClassUnreadable, problemPoolClassUnreadable:
		return "This pool cannot be read now."
	}
	return v.Problem
}

// MIGMode is how the pool's driver publishes, in words, for the
// administrator's technical fold only (F9 wording, Q2): "static MIG".
func (v PoolView) MIGMode() string {
	return migWords[v.migMode]
}

// withNodes is the reader's copy of v: the cards of the pools open to the
// teams of the namespaces he may write (membership as addTeams judges it)
// carry their node; no other card does (decision 38, F6). The shared cached
// view is not changed; the copy is shallow but for the cards it fills. When
// the teams cannot be read, no card carries a node. The open pools come
// with the reader's teams (readerTeams), from the same per-identity cache.
func (s *Server) withNodes(r *http.Request, id auth.Identity, v *InventoryView) *InventoryView {
	var open map[string]bool
	if mine := s.readerTeams(r, id); mine != nil {
		open = mine.open
	}
	if len(open) == 0 {
		return v
	}
	out := *v
	out.Pools = slices.Clone(v.Pools)
	for i := range out.Pools {
		p := &out.Pools[i]
		if !open[p.Name] {
			continue
		}
		p.Cards = slices.Clone(p.Cards)
		for j := range p.Cards {
			p.Cards[j].Node = p.Cards[j].node
		}
	}
	return &out
}

// openPools are the pools open to the teams of the namespaces in list the
// reader may write, each at its namespace's level (metas, snap: the team
// labels readerTeams read); nil when they cannot be read. The access to a
// pool is the team's standing as My reservations shows it (teamReads, one
// snapshot of the GPUTeams and the inventory).
func (s *Server) openPools(ctx context.Context, list []Namespace, metas []metav1.ObjectMeta, snap *teams.Teams) map[string]bool {
	open := map[string]bool{}
	if !slices.ContainsFunc(list, func(n Namespace) bool { return n.Writable }) {
		return open
	}
	levels := s.levelSettingsOf(s.readParams(ctx))
	reads := teamReads{ctx: ctx, s: s}
	for _, n := range list {
		m, ok := snap.Of(n.Name)
		i := slices.IndexFunc(metas, func(o metav1.ObjectMeta) bool { return o.Name == n.Name })
		if !n.Writable || !ok || i < 0 {
			continue
		}
		st, _, err := reads.standings(m.Team, snap, levels.of(&corev1.Namespace{ObjectMeta: metas[i]}).rank)
		if err != nil {
			return nil // logged once by teamReads
		}
		for _, p := range st {
			if p.Access.Open {
				open[p.Access.Pool] = true
			}
		}
	}
	return open
}

// poolWords are the words of a pool's card on the Inventory page (decision
// 37): its meta line ("2 cards, open at every access level": the MIG mode is
// an administrator's, F9 wording Q2), the chip of its free slices ("4 slices
// free" green, "1 slice free" amber, "Full" grey) and one chip per size,
// all from what the driver publishes.
func poolWords(cp pools.Pool, v PoolView) (meta, free, freeClass string, sizes []string) {
	parts := []string{plural(v.CardCount, "card")}
	// A default pool opens to every level, whatever level it also names; a
	// team can still be switched off from it, so never "every team".
	switch {
	case cp.Default:
		parts = append(parts, "open at every access level")
	case cp.Level != "":
		parts = append(parts, "from level "+cp.Level)
	default:
		parts = append(parts, "granted teams only")
	}
	// A sized device that is a whole card by the catalog's rule (round 5)
	// reads "Whole card"; the chip counts cards when every size is one.
	wholeSize := func(memory string) bool {
		return slices.ContainsFunc(v.Cards, func(c CardView) bool { return c.card != nil && c.card.Whole() && c.FullSize == memory })
	}
	unit, n, allWhole := "slice", 0, len(v.Sizes) > 0
	lines := make([]string, 0, len(v.Sizes))
	for _, s := range v.Sizes {
		n += s.Free
		what := gbOf(s.Memory) + " slice"
		switch {
		case v.wholeCard, wholeSize(s.Memory):
			what = "Whole card " + gbOf(s.Memory)
		default:
			allWhole = false
		}
		// The free devices of a card in maintenance are counted apart
		// (decision 42): free until the card's date.
		held, until := maintenanceFree(v.Cards, s.Memory, "%d free until %s")
		line := fmt.Sprintf("%s: %d of %d free", what, s.Free-held, s.Total)
		if held > 0 {
			line += ", " + strings.Join(until, ", ")
		}
		lines = append(lines, line)
	}
	if v.wholeCard || allWhole {
		unit = "card"
	}
	held, until := maintenanceFree(v.Cards, "", "%d until %s (maintenance)")
	n -= held
	switch {
	case len(v.Sizes) == 0 && held == 0:
		free, freeClass = "No device detected", "" // nothing published (a card in MIG mode): not "Full"
	case n == 0 && held == 0:
		free, freeClass = "Full", ""
	case n == 1:
		free, freeClass = "1 "+unit+" free", "label-yellow"
	case n == 0:
		free, freeClass = "0 "+unit+"s free", "label-yellow"
	default:
		free, freeClass = plural(n, unit)+" free", "label-green"
	}
	if len(until) > 0 {
		free += ", " + strings.Join(until, ", ")
	}
	return strings.Join(parts, ", "), free, freeClass, lines
}

// maintenanceFree counts the free devices of the cards in maintenance, of
// one size or of every size (""), and words them by date, earliest first,
// in format (the count, then the date): "1 free until 2026-12-09 09:00 UTC".
func maintenanceFree(cards []CardView, size, format string) (n int, words []string) {
	by := map[string]int{}
	for _, c := range cards {
		if c.Maintenance == "" {
			continue
		}
		for _, s := range c.Sizes {
			if size != "" && s.Memory != size {
				continue
			}
			n += s.Free
			by[c.Maintenance] += s.Free
		}
	}
	for _, at := range slices.Sorted(maps.Keys(by)) {
		if by[at] == 0 {
			continue
		}
		when := at
		if t, err := time.Parse(time.RFC3339, at); err == nil {
			when = t.UTC().Format(timeFormat)
		}
		words = append(words, fmt.Sprintf(format, by[at], when))
	}
	return n, words
}

// migWords is how a pool's driver publishes, in the words of a pool's card.
var migWords = map[inventory.Mode]string{
	inventory.ModeStatic:  "static MIG",
	inventory.ModeDynamic: "dynamic MIG",
	inventory.ModeNone:    "no MIG",
	inventory.ModeMixed:   "static and dynamic MIG",
}

// cardLine is a card's figures in words, after its name (decision 37): "60
// of 80 GB in use, 1 slice free", "full", "not available" for an
// unhealthy card (it takes no reservation). The memory part needs the card's
// memory figure; the free part counts the free devices, never those held
// back for whole-card use (Static MIG; a whole-card pool counts cards), or
// says the free memory (Dynamic MIG, whose devices overlap).
func cardLine(c CardView, mode inventory.Mode, wholeCard bool) string {
	if c.Health != "" {
		return "not available"
	}
	var parts []string
	if c.TotalMemory != "" {
		parts = append(parts, strings.TrimSuffix(gbOf(c.UsedMemory), nbsp+"GB")+" of "+gbOf(c.TotalMemory)+" in use")
	}
	free := 0
	for _, s := range c.Sizes {
		free += s.Free
	}
	unit := "slice"
	if wholeCard {
		unit = "card"
	}
	switch {
	case mode == inventory.ModeDynamic && c.FreeMemory != "" && c.FreeMemory != "0":
		parts = append(parts, gbOf(c.FreeMemory)+" free")
	case mode == inventory.ModeDynamic || free == 0:
		parts = append(parts, "full")
	default:
		parts = append(parts, plural(free, unit)+" free")
	}
	return strings.Join(parts, ", ")
}

// plural is n and the noun, with an s unless n is 1: "1 card", "2 cards".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

// readableName is a pool's title with its size said once (decision 37): the
// model's own size token before the card memory is left out, "SIM-A-80GB 80
// GB" reads "SIM-A 80 GB", with a no-break space before GB. Any other title
// is kept as it is.
func readableName(title string) string {
	m := sizeTwice.FindStringSubmatch(title)
	if m == nil || m[2] != m[3] {
		return strings.Replace(title, " GB", nbsp+"GB", 1)
	}
	return m[1] + " " + m[3] + nbsp + "GB"
}

// sizeTwice is a title made of a model ending in its size and the card
// memory: 1 the model without the token, 2 the token's number, 3 the memory.
var sizeTwice = regexp.MustCompile(`(?i)^(.+?)[-_ ](\d+) ?G(?:B|i)? (\d+) GB$`)

// inventoryTiles are the Inventory page's tiles (decision 34): counts over
// the pools the view already holds, a pool with a problem left out; nil
// without a pool. The sizes are the published ones (Rule 2); the memory tile
// is left out when no card has a memory figure.
func inventoryTiles(v *InventoryView) []tile {
	if len(v.Pools) == 0 {
		return nil
	}
	type sizeCount struct {
		size resource.Quantity
		free int
	}
	var free, held int
	var sizes []sizeCount
	var used, total, largest resource.Quantity
	hasMemory := false
	largestTile := tile{Label: "Largest free slice", Figure: "none"}
	// count adds (or, with sign -1, takes away) free devices of a size.
	count := func(s SizeView, sign int) {
		free += sign * s.Free
		q, err := resource.ParseQuantity(s.Memory)
		if s.Free == 0 || err != nil {
			return
		}
		i := slices.IndexFunc(sizes, func(c sizeCount) bool { return c.size.Cmp(q) == 0 })
		if i < 0 {
			sizes, i = append(sizes, sizeCount{size: q}), len(sizes)
		}
		sizes[i].free += sign * s.Free
	}
	var untilWords []string
	for _, p := range v.Pools {
		if p.Problem != "" {
			continue
		}
		for _, s := range p.Sizes {
			count(s, 1)
		}
		// The devices of a card in maintenance are free only until its
		// date (decision 42): counted apart, never the largest.
		n, until := maintenanceFree(p.Cards, "", "%d go into maintenance %s")
		held += n
		untilWords = append(untilWords, until...)
		for _, c := range p.Cards {
			u, errU := resource.ParseQuantity(c.UsedMemory)
			t, errT := resource.ParseQuantity(c.TotalMemory)
			if errU == nil && errT == nil {
				// Add takes the format (Gi) of the first non-zero quantity.
				used.Add(u)
				total.Add(t)
				hasMemory = true
			}
			if c.Maintenance != "" {
				for _, s := range c.Sizes {
					count(s, -1)
				}
				continue
			}
			if q, err := resource.ParseQuantity(c.LargestFree); err == nil && q.Cmp(largest) > 0 {
				largest, largestTile.Figure = q, gb(q)
				largestTile.Note = fmt.Sprintf("%s, card %d", p.ReadableName, c.Number)
			}
		}
	}

	slices.SortFunc(sizes, func(a, b sizeCount) int { return a.size.Cmp(b.size) })
	freeNote := make([]string, 0, len(sizes))
	for _, s := range sizes {
		if s.free > 0 {
			freeNote = append(freeNote, fmt.Sprintf("%s ×%d", gb(s.size), s.free))
		}
	}
	note := strings.Join(freeNote, ", ")
	if held > 0 {
		note += "; " + strings.Join(untilWords, ", ")
	}
	tiles := []tile{
		cardsTile(v),
		{Label: "Free slices", Figure: strconv.Itoa(free), Note: note},
	}
	if hasMemory && total.Value() > 0 {
		percent := percentOf(used, total)
		tiles = append(tiles, tile{
			Label:   "In use",
			Figure:  strconv.Itoa(percent) + "%",
			Note:    gb(used) + " of " + gb(total),
			Meter:   true,
			Percent: percent,
		})
	}
	return append(tiles, largestTile)
}

// cardsTile is the Cards tile of the Inventory and of the Admin Reservations
// page: the cards of the pools that can be shown, those pools, and the
// unhealthy cards and those in maintenance when there are any. A pool with
// a problem counts nowhere.
func cardsTile(v *InventoryView) tile {
	var pools, cards, unhealthy, maintenance int
	for _, p := range v.Pools {
		if p.Problem != "" {
			continue
		}
		pools++
		cards += p.CardCount
		for _, c := range p.Cards {
			if c.Health != "" {
				unhealthy++
			}
			if c.Maintenance != "" {
				maintenance++
			}
		}
	}
	note := fmt.Sprintf("in %d pool", pools)
	if pools != 1 {
		note += "s"
	}
	var states []string
	if unhealthy > 0 {
		states = append(states, fmt.Sprintf("%d unhealthy", unhealthy))
	}
	if maintenance > 0 {
		states = append(states, fmt.Sprintf("%d in maintenance", maintenance))
	}
	if len(states) > 0 {
		note += "; " + strings.Join(states, ", ")
	}
	return tile{Label: "Cards", Figure: strconv.Itoa(cards), Note: note}
}

// percentOf is used as a whole percentage of total, rounded down; 0 when
// total is not positive.
func percentOf(used, total resource.Quantity) int {
	if total.Value() <= 0 {
		return 0
	}
	return int(used.Value() * 100 / total.Value())
}

func sizeViews(in []inventory.Size) []SizeView {
	out := make([]SizeView, 0, len(in))
	for _, s := range in {
		out = append(out, SizeView{Memory: s.Memory.String(), Total: s.Total, Free: s.Free, Held: s.Held})
	}
	return out
}

func cardView(c *inventory.Card) CardView {
	v := CardView{
		ID:           c.ID,
		Attribute:    c.Attribute,
		FullCardOnly: c.FullCardOnly,
		Health:       pools.HealthText(c.Health),
		Sizes:        sizeViews(c.Sizes),
		TotalDevices: c.TotalDevices(),
		FreeDevices:  c.FreeDevices(),
		node:         c.Node,
	}
	if c.Maintenance != nil {
		v.Maintenance = c.Maintenance.UTC().Format(time.RFC3339)
	}
	if !c.FullSize.IsZero() {
		v.FullSize = c.FullSize.String()
	}
	for _, m := range c.Members {
		if !m.Free {
			v.BusyDevices++
		}
		v.members = append(v.members, cardMember{pool: m.Pool, name: m.Name})
	}
	if largest := largestFree(c); !largest.IsZero() {
		v.LargestFree = largest.String()
	}
	// Memory figures come from the inventory's capacity layout.
	if m, ok := c.Memory(); ok {
		used := m.Total.DeepCopy()
		used.Sub(m.Free)
		v.TotalMemory, v.FreeMemory, v.UsedMemory = m.Total.String(), m.Free.String(), used.String()
		v.UsedPercent = percentOf(used, m.Total)
		v.Fragmented = m.Fragmented
	}
	return v
}

// quotaHeldBy lists, by pool, the memory the reservations hold that counts
// against a team's quota, judged from their status alone; whole cards count
// cards times the pool's card memory (cardMemory by pool).
func quotaHeldBy(items []v1alpha1.GPUReservation, cardMemory map[string]*resource.Quantity) map[string][]quota.Holding {
	out := map[string][]quota.Holding{}
	for i := range items {
		a := &items[i]
		if quota.HeldByStatus(a) {
			// Shown figures only: a card memory not known counts 0 here.
			h, _ := quota.HoldingOf(a, reservation.LifetimeActive(a), cardMemory[a.Spec.Pool])
			out[a.Spec.Pool] = append(out[a.Spec.Pool], h)
		}
	}
	return out
}

// legendItem is one entry of the Inventory's legend: a swatch's class and
// its words.
type legendItem struct{ Class, Text string }

// inventoryPage is v as its reader sees it (decision 37): a copy whose cards
// carry their slice bars, the holders named by team for an administrator
// and, for a user, for his own teams only (mine; another team's slice is a
// grey "in use", finding F6); and the legend of what the bars show. v is
// shared and stays as it is.
func inventoryPage(v *InventoryView, now time.Time, admin bool, mine *readerTeamSet) (*InventoryView, []legendItem) {
	visible := mine.has
	if admin {
		visible = nil
	}
	page := *v
	page.Pools = slices.Clone(v.Pools)
	shown := map[string]string{} // team name: its colour class
	var idle, other, free bool
	for j := range page.Pools {
		p := &page.Pools[j]
		p.ReadableName = readableName(p.ReadableName)
		p.Cards = slices.Clone(p.Cards)
		allocated := v.allocated[p.Name]
		for k := range p.Cards {
			c := &p.Cards[k]
			// The holder named for the reader; the legend takes its team
			// where it is chosen (an unhealthy card's block keeps the
			// words, not the colour). A device a claim holds but no
			// reservation names (one reserved before status.resourcePool
			// existed, on another card) is "in use", as the card line says.
			held := func(rp, device string) (string, string) {
				if a := sliceHolder(p.Name, c.Attribute, device, rp, v.reservations); a != nil {
					words, class := holderOf(a, now, visible)
					if class != segOtherClass && a.Status.Team != "" {
						shown[a.Status.Team] = teamClass(a.Status.Team)
					}
					return words, class
				}
				if allocated[[2]string{rp, device}] {
					return "in use", segOtherClass
				}
				return "", ""
			}
			c.Bar = newCardBar(c.Number, c.card, p.migMode, sliceBar(c.card, p.migMode, held))
			if c.Bar == nil {
				continue
			}
			for _, s := range c.Bar.Segments {
				switch {
				case strings.Contains(s.Class, "seg-idle"):
					idle = true
				case s.Class == segOtherClass:
					other = true
				case s.State == segFree:
					free = true
				}
			}
		}
	}
	legend := make([]legendItem, 0, len(shown)+3)
	for _, team := range slices.Sorted(maps.Keys(shown)) {
		legend = append(legend, legendItem{Class: shown[team], Text: team})
	}
	if other {
		legend = append(legend, legendItem{Class: segOtherClass, Text: "Another team"})
	}
	if idle {
		legend = append(legend, legendItem{Class: "seg-idle", Text: "Idle"})
	}
	if free {
		legend = append(legend, legendItem{Class: "seg-free", Text: "Free"})
	}
	return &page, legend
}

// allocatedBy are the devices claims hold, by resource pool and name. A
// result with admin access holds nothing: Kubernetes does not count it as in
// use (decision 48), as inventory.Build does not.
func allocatedBy(claims []resourcev1.ResourceClaim) map[[2]string]bool {
	out := map[[2]string]bool{}
	for _, c := range claims {
		if c.Status.Allocation == nil {
			continue
		}
		for _, r := range c.Status.Allocation.Devices.Results {
			if r.AdminAccess == nil || !*r.AdminAccess {
				out[[2]string{r.Pool, r.Device}] = true
			}
		}
	}
	return out
}
