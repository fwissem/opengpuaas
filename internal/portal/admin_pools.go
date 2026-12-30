package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// safeModel is the form of a product name the pools page writes into a
// DeviceClass selector: no quote, backslash or control character, so the
// CEL string literal and the YAML single-quoted scalar need no escaping. A
// model outside it is listed, and its class must be written by hand.
var safeModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+:()/-]{0,63}$`)

// stringAttribute is a device's string attribute name, as a slice qualifies
// it: as given, or in the driver's domain when it has none.
func stringAttribute(attrs map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, driver, name string) string {
	if name == "" {
		return ""
	}
	a, ok := attrs[resourcev1.QualifiedName(name)]
	if !ok && !strings.Contains(name, "/") {
		a, ok = attrs[resourcev1.QualifiedName(driver+"/"+name)]
	}
	if !ok || a.StringValue == nil {
		return ""
	}
	return *a.StringValue
}

var nonLabel = regexp.MustCompile(`[^a-z0-9]+`)

// proposePoolName proposes a DeviceClass name for a model of a driver: the
// model as a DNS label, then the driver's name, as in
// "nvidia-a100-sxm4-80gb.gpu.nvidia.com"; the label alone when that is too
// long; "" when the model gives no label.
func proposePoolName(model, driver string) string {
	label := strings.Trim(nonLabel.ReplaceAllString(strings.ToLower(model), "-"), "-")
	if len(label) > validation.DNS1123LabelMaxLength {
		label = strings.TrimRight(label[:validation.DNS1123LabelMaxLength], "-")
	}
	if label == "" {
		return ""
	}
	if name := label + "." + driver; len(validation.IsDNS1123Subdomain(name)) == 0 {
		return name
	}
	return label
}

// The pools page creates nothing: a new pool must be protected from its
// first second, so the DeviceClass, the --pools allowlists and the literals
// of the write-protection policies are applied together by a cluster
// administrator. The page detects the card models no pool selects and
// writes what to apply.

// poolsLiteral is a write-protection policy whose pools allowlist is a
// literal variable, at index Index of spec.variables, as deploy/base/
// policies writes it (TestPoolsLiteralsMatchPolicies ties the two).
type poolsLiteral struct {
	Policy string
	Index  int
}

// poolsLiterals are the allowlist literals an overlay patches for a new pool.
var poolsLiterals = []poolsLiteral{
	{"gpu-claim-write-protection", 1},
	{"gpu-claim-template-write-protection", 1},
	{"gpu-extended-resource-protection", 0},
	{"controller-restrictions-claims", 2},
	{"gpupool-write-protection", 1},
}

// Deployments whose --pools arg an overlay patches, and the index of that
// arg in deploy/base (TestPoolsArgIndices checks them).
const (
	controllerDeploymentName = "opengpuaas-controller"
	controllerPoolsArgIndex  = 3
	portalDeploymentName     = "opengpuaas-portal"
	portalPoolsArgIndex      = 10
)

// unpooledModel is a card model of a pool's driver that the slices list and
// that no configured pool selects, entirely or in part.
type unpooledModel struct {
	Driver, Model string
	// Devices is the number of the model's devices, Unpooled the number no
	// configured pool selects.
	Devices, Unpooled int
	// Classes are the DeviceClasses that are not pools and select at least
	// one of the model's devices: one of them could be added to the pools
	// instead.
	Classes []string
	// Proposed is the name proposed for its pool, Reason why no manifest is
	// written (empty when Manifest is set).
	Proposed, Reason string
	// Manifest is the DeviceClass to apply, PoolsArg the --pools of the
	// controller and the portal with it, Overlay the overlay patches that
	// put it in every allowlist.
	Manifest, PoolsArg, Overlay string
}

// deviceRef is a device of a driver: its resource pool and name.
type deviceRef struct{ pool, name string }

// modelKey is a card model of a driver.
type modelKey struct{ driver, model string }

// modelsWithoutPool reads the slices and the DeviceClasses (no cache) and
// returns, for the drivers of the configured pools, the card models whose
// devices are not all selected by a configured pool. Every device is
// evaluated against every DeviceClass, as the inventory evaluates
// selectors, on the newest generation of each resource pool. A protected
// class (decision 48) is never offered: it is not named among the classes
// that already select a model, so the model gets its per-model manifest.
// With protectedKnown false (the parameters cannot be read) no class is
// named at all: it could be a protected one.
func (i *Inventory) modelsWithoutPool(ctx context.Context, protected []string, protectedKnown bool) ([]unpooledModel, error) {
	var sl resourcev1.ResourceSliceList
	if err := i.reader.List(ctx, &sl); err != nil {
		return nil, fmt.Errorf("list resource slices: %w", err)
	}
	var classes resourcev1.DeviceClassList
	if err := i.reader.List(ctx, &classes); err != nil {
		return nil, fmt.Errorf("list device classes: %w", err)
	}
	drivers := map[string]bool{}
	for j := range classes.Items {
		if slices.Contains(i.pools, classes.Items[j].Name) {
			drivers[controller.DriverName(&classes.Items[j])] = true
		}
	}
	// The newest generation of each resource pool of those drivers.
	type rpKey struct{ driver, pool string }
	newest := map[rpKey]int64{}
	for _, s := range sl.Items {
		k := rpKey{s.Spec.Driver, s.Spec.Pool.Name}
		if drivers[k.driver] && s.Spec.Pool.Generation > newest[k] {
			newest[k] = s.Spec.Pool.Generation
		}
	}
	// One probe slice per resource pool, without counters (a selector sees
	// attributes and capacity only), and the devices of each model.
	probes := map[rpKey]*resourcev1.ResourceSlice{}
	var probeOrder []rpKey
	devices := map[modelKey][]deviceRef{}
	var order []modelKey
	for _, s := range sl.Items {
		k := rpKey{s.Spec.Driver, s.Spec.Pool.Name}
		if !drivers[k.driver] || s.Spec.Pool.Generation != newest[k] {
			continue
		}
		p, ok := probes[k]
		if !ok {
			p = &resourcev1.ResourceSlice{
				ObjectMeta: metav1.ObjectMeta{Name: "probe"},
				Spec:       resourcev1.ResourceSliceSpec{Driver: k.driver, Pool: resourcev1.ResourcePool{Name: k.pool, Generation: 1, ResourceSliceCount: 1}},
			}
			probes[k] = p
			probeOrder = append(probeOrder, k)
		}
		for _, d := range s.Spec.Devices {
			if slices.ContainsFunc(p.Spec.Devices, func(x resourcev1.Device) bool { return x.Name == d.Name }) {
				continue
			}
			c := *d.DeepCopy()
			c.ConsumesCounters = nil
			p.Spec.Devices = append(p.Spec.Devices, c)
			mk := modelKey{k.driver, stringAttribute(d.Attributes, k.driver, i.opts.ProductAttribute)}
			if _, ok := devices[mk]; !ok {
				order = append(order, mk)
			}
			devices[mk] = append(devices[mk], deviceRef{k.pool, d.Name})
		}
	}
	// The devices each class selects. A probe holds one resource pool, so
	// the device names of its cards are that pool's.
	selected := map[string]map[deviceRef]bool{}
	opts := inventory.Options{ProductAttribute: i.opts.ProductAttribute, CardAttribute: i.opts.CardAttribute,
		TypeAttribute: i.opts.TypeAttribute, ParentAttribute: i.opts.ParentAttribute}
	for j := range classes.Items {
		c := &classes.Items[j]
		set := map[deviceRef]bool{}
		selected[c.Name] = set
		// A selector that does not compile selects nothing: decided once per
		// class (Build compiles the selectors before it reads any slice).
		if _, err := inventory.Build(ctx, c, controller.DriverName(c), nil, nil, opts); err != nil {
			continue
		}
		for _, k := range probeOrder {
			p, err := inventory.Build(ctx, c, k.driver, []resourcev1.ResourceSlice{*probes[k]}, nil, opts)
			if err != nil {
				continue // this probe only: the other resource pools still count
			}
			for _, card := range p.Cards {
				for _, name := range card.Devices {
					set[deviceRef{k.pool, name}] = true
				}
			}
		}
	}
	var out []unpooledModel
	for _, mk := range order {
		m := unpooledModel{Driver: mk.driver, Model: mk.model, Devices: len(devices[mk]), Classes: []string{}}
		for _, d := range devices[mk] {
			pooled := false
			for _, pool := range i.pools {
				if selected[pool][d] {
					pooled = true
					break
				}
			}
			if !pooled {
				m.Unpooled++
			}
		}
		if m.Unpooled == 0 {
			continue
		}
		for j := range classes.Items {
			name := classes.Items[j].Name
			if !protectedKnown || slices.Contains(i.pools, name) || slices.Contains(protected, name) {
				continue
			}
			if slices.ContainsFunc(devices[mk], func(d deviceRef) bool { return selected[name][d] }) {
				m.Classes = append(m.Classes, name)
			}
		}
		slices.Sort(m.Classes)
		m.Proposed = proposePoolName(m.Model, m.Driver)
		switch {
		case m.Model == "":
			m.Reason = "Its devices carry no product name (" + i.opts.ProductAttribute + "): a pool selects one product name."
		case len(m.Classes) > 0:
			m.Reason = "A DeviceClass that is not a pool already selects it: add that class to the pools instead, or remove it."
		case m.Unpooled < m.Devices:
			m.Reason = "A pool selects some of its devices but not all: check the selectors of the pools."
		case !safeModel.MatchString(m.Model) || len(validation.IsDNS1123Subdomain(m.Driver)) > 0 || m.Proposed == "":
			m.Reason = "Its product name or driver holds characters the page does not write into a selector: write the DeviceClass by hand."
		case slices.Contains(i.pools, m.Proposed) || slices.ContainsFunc(classes.Items, func(c resourcev1.DeviceClass) bool { return c.Name == m.Proposed }):
			m.Reason = "The proposed name " + m.Proposed + " is already a DeviceClass or a pool: write the DeviceClass by hand under another name."
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b unpooledModel) int {
		return strings.Compare(a.Driver+"\x00"+a.Model, b.Driver+"\x00"+b.Model)
	})
	return out, nil
}

// poolManifest is the DeviceClass of the pool name for a model of driver.
func poolManifest(name, driver, attribute, model string) string {
	// The driver is a DNS subdomain, the model matches safeModel and the
	// attribute is a validated identifier, so nothing needs escaping, in the
	// selector or in the YAML single-quoted scalar.
	return `apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: ` + name + `
  labels:
    app.kubernetes.io/part-of: opengpuaas
    app.kubernetes.io/managed-by: opengpuaas
spec:
  selectors:
    - cel:
        expression: '` + pools.ProductSelector(driver, attribute, model) + `'
`
}

// overlayPatches are the overlay patches that set pools as the allowlist
// everywhere: the policy parameters, the literal of each write-protection
// policy, and the --pools of the controller and the portal.
func overlayPatches(params string, pools []string) string {
	quoted := make([]string, len(pools))
	for i, p := range pools {
		quoted[i] = strconv.Quote(p)
	}
	list := "[" + strings.Join(quoted, ", ") + "]"
	joined := strings.Join(pools, ",")
	var b strings.Builder
	b.WriteString("patches:\n")
	fmt.Fprintf(&b, "  - target:\n      kind: ConfigMap\n      name: %s\n    patch: |-\n      - op: replace\n        path: /data/pools\n        value: %s\n", params, joined)
	for _, l := range poolsLiterals {
		fmt.Fprintf(&b, "  - target:\n      kind: ValidatingAdmissionPolicy\n      name: %s\n    patch: |-\n      - op: replace\n        path: /spec/variables/%d/expression\n        value: '%s'\n", l.Policy, l.Index, list)
	}
	for _, d := range []struct {
		name  string
		index int
	}{{controllerDeploymentName, controllerPoolsArgIndex}, {portalDeploymentName, portalPoolsArgIndex}} {
		fmt.Fprintf(&b, "  - target:\n      kind: Deployment\n      name: %s\n    patch: |-\n      - op: replace\n        path: /spec/template/spec/containers/0/args/%d\n        value: --pools=%s\n", d.name, d.index, joined)
	}
	return b.String()
}

// adminPoolsPage is the data of the pools page.
type adminPoolsPage struct {
	Pools  []string
	Models []unpooledModel
	// NewPoolsDefault is the setting: a pool the controller creates is
	// default (open to every team) or not. Read only here; the Settings page
	// shows how a cluster administrator changes it.
	NewPoolsDefault bool
	// NewPoolsKnown is false when the policy parameters cannot be read: the
	// setting is then not stated.
	NewPoolsKnown bool
	// Rows are the listed pools, with the form of each one that has a GPUPool.
	Rows []poolAdmin
	// PoolsProblem says why no --pools arg and no overlay patches are shown:
	// the portal's --pools differ from the pools of the policy parameters
	// (the controller's), so a list built from the portal's would replace
	// the controller's with another one.
	PoolsProblem string
	// LevelsProblem says that the service levels cannot be read now.
	LevelsProblem string
	// Nodes are the GPU nodes with their switch "Managed by OpenGPUaaS"
	// (decision 91); NodesWhy says why no switch is offered, NodesIntro what
	// taking a node out does under the setting switchGPUStack.
	Nodes                []nodeRow
	NodesWhy, NodesIntro string
	// Managed is what an installation that can have managed pools shows more,
	// and other than Models, PoolsProblem and Pools; nil elsewhere.
	Managed *managedPools
}

func (s *Server) handleAdminPoolsPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	data, perr := s.readParams(r.Context())
	params := s.paramsOrNil(data, perr)
	var models []unpooledModel
	if !s.cfg.ManagedPoolsSet {
		var err error
		models, err = s.inventory.modelsWithoutPool(r.Context(), controller.ParsePools(params[controller.ParamProtectedDeviceClasses]), params != nil)
		if err != nil {
			s.log.Error("reading the card models failed", "error", err)
			s.refuseUnavailable(w, r)
			return
		}
	}
	page := &adminPoolsPage{Pools: s.cfg.Pools}
	if params == nil {
		page.PoolsProblem = "The pools of the policy parameters cannot be read, so the portal cannot tell that its pools are the controller's: no allowlist is shown. The protected classes cannot be read either, so no DeviceClass is offered to add to the pools."
	} else if controllerPools := controller.ParsePools(params["pools"]); !slices.Equal(controllerPools, s.cfg.Pools) {
		page.PoolsProblem = "The portal's pools (" + orNone(strings.Join(s.cfg.Pools, ",")) + ") differ from the controller's (" + orNone(strings.Join(controllerPools, ",")) +
			", the pools of the policy parameters): align them first; no allowlist is shown."
	}
	for i := range models {
		m := &models[i]
		if m.Reason != "" {
			continue
		}
		m.Manifest = poolManifest(m.Proposed, m.Driver, s.cfg.ProductAttribute, m.Model)
		if page.PoolsProblem != "" {
			continue
		}
		pools := append(slices.Clone(s.cfg.Pools), m.Proposed)
		m.PoolsArg = "--pools=" + strings.Join(pools, ",")
		m.Overlay = overlayPatches(cmp.Or(s.cfg.PolicyParams.Name, "opengpuaas-policy-params"), pools)
	}
	inv, ok := s.inventoryView(w, r)
	if !ok {
		return
	}
	var objs v1alpha1.GPUPoolList
	if err := s.kube.List(r.Context(), &objs); err != nil {
		s.log.Error("listing the GPUPools failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	page.NewPoolsKnown = params != nil
	page.NewPoolsDefault = params == nil || params[teams.ParamNewPoolsDefault] != "false"
	var reservations v1alpha1.GPUReservationList
	if err := s.kube.List(r.Context(), &reservations); err != nil {
		s.log.Error("listing the reservations failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	levels, lerr := teams.ParseLevels(params[teams.ParamLevels])
	if params == nil || lerr != nil {
		page.LevelsProblem = "The service levels cannot be read now: the service level offers the default pool, grant only and each pool's current level."
	}
	// The requests waiting, from the list this page reads anyway (decision 41).
	s.setApprovalsWaiting(countUndecided(reservations.Items, s.now()))
	page.Rows = poolRows(inv, objs.Items, reservations.Items, levels, s.now())
	stack := s.stackSettingFrom(data, perr)
	page.NodesIntro = nodesIntro(stack)
	newUnit := ""
	if currency, err := billing.ParseCurrency(params[billing.ParamCurrency]); params != nil && err == nil {
		newUnit = priceUnit(currency)
	}
	page.Nodes, page.NodesWhy = s.nodeRows(r, id, inv, objs.Items, reservations.Items, stack)
	for i := range page.Rows {
		if j := slices.IndexFunc(objs.Items, func(o v1alpha1.GPUPool) bool { return o.Name == page.Rows[i].Name }); j >= 0 {
			page.Rows[i].Pricing = pricingOf(&objs.Items[j], s.now())
			page.Rows[i].Pricing.NewUnit = newUnit
			page.Rows[i].Maintenance = poolMaintenanceOf(&objs.Items[j], page.Rows[i].Title, page.Rows[i].Cards, reservations.Items, s.now())
			page.Rows[i].Cards = withMaintenance(page.Rows[i].Cards, objs.Items[j].Spec.Maintenance)
			page.Rows[i].DemandSince = demandSince(objs.Items[j].Status.Demand, s.now())
		}
	}
	if keys, err := s.keysOf(data, perr); err == nil {
		s.countBelowLevel(r.Context(), inv, page.Rows, keys, levels)
	}
	// What a limit of 0 means (decision 41): the teams that override it.
	teamObjs, err := s.gpuTeams(r.Context())
	if err != nil {
		s.log.Warn("listing the GPUTeams failed; the pools do not say which teams override the lifetime limit", "error", err)
	} else {
		for i := range page.Rows {
			if page.Rows[i].NoLifetime {
				page.Rows[i].LifetimeNote, page.Rows[i].LifetimeOverrides = lifetimeNote(teamObjs, page.Rows[i].Name)
			}
		}
	}
	if s.cfg.ManagedPoolsSet {
		s.addManagedPools(r, id, page, objs.Items, poolObjects{teams: teamObjs, levels: levels, settingsUnread: err != nil}, page.LevelsProblem != "")
	}
	if pool, size, ok := limitPrefill(r, inv.catalog); ok {
		for i := range page.Rows {
			if page.Rows[i].Name == pool && page.Rows[i].Exists {
				page.Rows[i].LifetimeField, page.Rows[i].Prefill = size, true
			}
		}
	}
	s.addCardCharts(r.Context(), page.Rows)
	pd, ok := s.adminPage(w, r, id, "pools")
	if !ok {
		return
	}
	page.Models = append([]unpooledModel{}, models...)
	pd.AdminP, pd.Live = page, s.pageVersion(r, id)
	s.render(w, r, "admin_pools", pd)
}

// lifetimeNote is what a pool's lifetime limit of 0 means, given the GPUTeams:
// no Lifetime can become active, or only the teams with an override of their
// own for pool (named, sorted) can activate one.
func lifetimeNote(teamObjs []v1alpha1.GPUTeam, pool string) (note, overrides string) {
	var names []string
	for i := range teamObjs {
		for _, p := range teamObjs[i].Spec.Pools {
			if p.Pool == pool && p.LifetimeLimit != nil && !p.LifetimeLimit.IsZero() {
				names = append(names, teamObjs[i].Spec.Team)
			}
		}
	}
	// One sentence per case (round 5): the page says nothing else about it.
	if len(names) == 0 {
		return "No Lifetime can become active on this pool until you choose a lifetime limit per team (it is 0): requests keep running as Timed meanwhile.", ""
	}
	slices.Sort(names)
	names = slices.Compact(names)
	overrides = strings.Join(names, ", ")
	return "The lifetime limit per team is 0: only the teams with an override of their own (" + overrides + ") can activate a Lifetime here; choose a limit for the other teams.", overrides
}

// countBelowLevel counts, for each pool opened by a level, the reservations
// that hold memory on it in a namespace at a lower configured level: they
// keep running and cannot be extended. One list of the namespaces, only when
// a pool has a level.
// shortcut: a grant to the team opens the pool whatever the level, which is
// not looked at here; the controller's PoolAccess on each reservation is exact.
func (s *Server) countBelowLevel(ctx context.Context, inv *InventoryView, rows []poolAdmin, keys teams.Keys, levels teams.Levels) {
	if !slices.ContainsFunc(rows, func(p poolAdmin) bool { return levels.Rank(p.Level) >= 0 }) {
		return
	}
	list := namespaceMetadata()
	if err := s.kube.List(ctx, list); err != nil {
		s.log.Warn("listing the namespaces failed: the reservations below a pool's level are not counted", "error", err)
		return
	}
	rank := make(map[string]int, len(list.Items))
	for _, n := range list.Items {
		rank[n.Name] = levels.Rank(keys.LevelOf(n.Labels))
	}
	for i := range rows {
		want := levels.Rank(rows[i].Level)
		if want < 0 {
			continue
		}
		for _, h := range inv.quotaHeld[rows[i].Name] {
			if r, ok := rank[h.Namespace]; ok && r >= 0 && r < want {
				rows[i].BelowLevel++
			}
		}
	}
}

// poolAdmin is a listed pool on the pools page: what the inventory knows of
// it, and the settings of its GPUPool.
type poolAdmin struct {
	Name, Title, Model, Problem string
	// State is that of a managed pool; nil for one made by hand.
	State *poolStateView
	// Frag is the pool's cards with their free slices and holders (the old
	// Fragmentation page); nil when the pool cannot be shown.
	Frag *fragPool
	// Versions is the pool's driver and CUDA versions in words (versionsText).
	Versions string
	// Exists tells that the pool has a GPUPool object: the form is shown
	// only then (the controller creates the objects, the portal never does).
	Exists      bool
	DisplayName string
	// Enabled and Default are the settings (the defaults of a pool without
	// an object); QuotaField is the form's value of the team quota and
	// QuotaText the quota in words.
	Enabled, Default bool
	QuotaField       string
	QuotaText        string
	// WholeCard is the mode (a pool without an object is Sliced); Holding
	// counts the pool's reservations that hold devices, which a change of
	// mode leaves as they are. StrictOrder is spec.strictOrder (decision
	// 83), shown on a whole-card pool only.
	WholeCard   bool
	StrictOrder bool
	Holding     int
	// Level is the level that opens the pool; ServiceLevels the select's
	// options. LifetimeField is the form's value of the lifetime limit per
	// team, NoLifetime tells that it is absent or 0 (no Lifetime is
	// activated), BelowLevel counts the reservations below the level.
	Level         string
	ServiceLevels []levelOption
	LifetimeField string
	NoLifetime    bool
	BelowLevel    int
	// LifetimeNote says what a limit of 0 means (decision 41): no Lifetime
	// can become active, or only the teams with an override of their own
	// (LifetimeOverrides, their names) can activate one; empty when the
	// GPUTeams cannot be read. Prefill tells that the form was opened from
	// Approvals: LifetimeField proposes the request's size, the field has the
	// focus and the save comes back to Approvals.
	LifetimeNote, LifetimeOverrides string
	Prefill                         bool
	// Reserve are the boxes of the cards reserved for whole-card use.
	Reserve []reserveBox
	Sizes   []SizeView
	Cards   []CardView
	// Version is the resourceVersion the form was made from, Generation its
	// metadata.generation (poolFormCurrent).
	Version, Generation string
	// Trail is the object's trail, newest first; Changed tells that the
	// spec moved since its last entry, ChangedSince when that entry was.
	Trail        []trailRow
	Changed      bool
	ChangedSince string
	// SharingAlert is the message of the GPUPool's SharingSafe condition
	// while it is False (decision 15); empty otherwise.
	SharingAlert string
	// The MIG mode (decision 26). MIGBadge is the mode the pool's driver
	// publishes, in words, MIGClass its label colour, both empty while it is
	// not detected. FixedLayout tells that each card's devices are fixed
	// (static MIG or whole GPUs): Layouts then hold their slices, and
	// StaticMIG adds the line that the layout changes outside the portal.
	// MIGMismatch is the message of the condition MIGModeMismatch while True.
	// Gone are the reservations whose device the driver no longer publishes.
	MIGBadge, MIGClass                 string
	FixedLayout, StaticMIG, DynamicMIG bool
	MIGMismatch                        string
	Gone                               []goneReservation
	// Layouts are the cards with their slices, in the order of Cards.
	Layouts []cardLayout
	// CardCharts are the cards' usage charts, in the order of Cards; nil
	// for a card without them (addCardCharts).
	CardCharts []*cardCharts
	// Pricing is the price block of a pool that has an object.
	Pricing poolPricing
	// Maintenance is the maintenance block of a pool that has an object.
	Maintenance poolMaintenance
	// Demand is the pool's demand line (demandText); DemandSince the start
	// of figures that cover less than a day (demandSince).
	Demand      string
	DemandSince *time.Time
}

// AdvancedOpen tells that the pool's advanced fields (service level, lifetime
// limit, mode, reserved cards) hold something other than their defaults, or
// that the form was opened from Approvals or the pool's cards cannot be read
// (its Problem is shown in that block): the page then draws them open, so
// that a value that is set is never hidden. The defaults are an open pool, no
// lifetime limit, the sliced mode and no reserved card.
func (p poolAdmin) AdvancedOpen() bool {
	return !p.Default || p.Level != "" || !p.NoLifetime || p.WholeCard || p.Prefill || p.Problem != "" ||
		slices.ContainsFunc(p.Reserve, func(b reserveBox) bool { return b.Checked })
}

// cardLayout is a card of the Pools page with its fixed layout drawn as a
// slice bar: its slices, and the reservations on it whose slice is no longer
// published.
type cardLayout struct {
	Number int
	Bar    *cardBar
}

// goneReservation is a reservation whose device the driver no longer
// publishes (DevicePublished False): who holds it and the condition's words.
type goneReservation struct{ Holder, Message string }

// migBadge is the detected MIG mode in words and its label colour.
func migBadge(m inventory.Mode) (text, class string) {
	switch m {
	case inventory.ModeStatic:
		return "Static MIG", "" // a mode, not a state: a plain chip (decision 37)
	case inventory.ModeDynamic:
		return "Dynamic MIG: Technology Preview", "label-orange"
	case inventory.ModeNone:
		return "Whole cards (no MIG)", "label-purple"
	case inventory.ModeMixed:
		return "Static and dynamic MIG at once", "label-red"
	}
	return "", ""
}

// migMismatch is the message of a GPUPool's MIGModeMismatch while True.
func migMismatch(o *v1alpha1.GPUPool) string {
	if c := meta.FindStatusCondition(o.Status.Conditions, v1alpha1.ConditionMIGModeMismatch); c != nil && c.Status == metav1.ConditionTrue {
		return cmp.Or(c.Message, c.Reason)
	}
	return ""
}

// cardLayouts are the fixed layouts of the cards of pool, in mode: the slice
// bar of each card (sliceBar, the holder named from the reservations of pool
// that hold a device) and, on the card its status names, each reservation of
// the pool whose device is no longer published. now dates the idle slices.
func cardLayouts(pool string, mode inventory.Mode, cards []CardView, reservations []v1alpha1.GPUReservation, now time.Time) []cardLayout {
	out := make([]cardLayout, 0, len(cards))
	for _, c := range cards {
		if c.card == nil {
			out = append(out, cardLayout{Number: c.Number})
			continue
		}
		segs := sliceBar(c.card, mode, holderWords(pool, c.Attribute, reservations, now, nil))
		total := cardTotal(c.card)
		for i := range reservations {
			a := &reservations[i]
			if a.Spec.Pool == pool && c.Attribute != "" && a.Status.Card == c.Attribute && devicePublishedFalse(a) {
				// A reservation of whole cards holds this card whole.
				memory := total
				if a.Spec.Memory != nil {
					memory = *a.Spec.Memory
				}
				words, _ := holderOf(a, now, nil)
				segs = append(segs, barSegment{Size: gb(memory), Text: ", no longer published, " + words,
					State: segGone, Units: units(memory, total)})
			}
		}
		out = append(out, cardLayout{Number: c.Number, Bar: newCardBar(c.Number, c.card, mode, segs)})
	}
	return out
}

// sliceHolder is the reservation of pool that holds device on the driver's
// resource pool resourcePool (a node's), on the card whose attribute is
// card; nil when none can be named. Device names repeat from node to node:
// a reservation that records its resource pool is named only on that one,
// and the first such match wins. A reservation that records none is named
// only when its status names the same card, never on another node's device
// of the same name.
func sliceHolder(pool, card, device, resourcePool string, reservations []v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	var legacy *v1alpha1.GPUReservation
	for i := range reservations {
		a := &reservations[i]
		if a.Spec.Pool != pool || !holdsDevice(a) ||
			(a.Status.Device != device && !slices.Contains(a.Status.Devices, device)) {
			continue
		}
		switch {
		case resourcePool != "" && a.Status.ResourcePool == resourcePool:
			return a
		case a.Status.ResourcePool == "" && legacy == nil && card != "" && a.Status.Card == card:
			legacy = a
		}
	}
	return legacy
}

// devicePublishedFalse reports whether the driver no longer publishes the
// reservation's device (decision 26).
func devicePublishedFalse(a *v1alpha1.GPUReservation) bool {
	return meta.IsStatusConditionFalse(a.Status.Conditions, v1alpha1.ConditionDevicePublished)
}

// deviceGoneText is the condition's words when the driver no longer
// publishes the reservation's device (DevicePublished False), ending with a
// period; empty otherwise. Such a reservation is neither renewed nor made a
// Lifetime: the gone slice would count for ever (O4, O8).
func deviceGoneText(a *v1alpha1.GPUReservation) string {
	c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionDevicePublished)
	if c == nil || c.Status != metav1.ConditionFalse {
		return ""
	}
	return strings.TrimSuffix(cmp.Or(c.Message, "its slice is no longer published by the driver"), ".") + "."
}

// poolRemovedHold says why a reservation cannot become a Lifetime when the
// controller saw that its pool is being removed; empty otherwise.
func poolRemovedHold(a *v1alpha1.GPUReservation) string {
	c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionPoolEnabled)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonPoolBeingRemoved {
		return ""
	}
	return "its pool is being removed"
}

// cardUnhealthyText is the condition's words when the driver reports the
// reservation's card unhealthy (CardHealthy False), ending with a period;
// empty otherwise, and for Gone, which deviceGoneText says already.
func cardUnhealthyText(a *v1alpha1.GPUReservation) string {
	c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionCardHealthy)
	if c == nil || c.Status != metav1.ConditionFalse || (c.Reason == v1alpha1.ReasonCardGone && deviceGoneText(a) != "") {
		return ""
	}
	return strings.TrimSuffix(cmp.Or(c.Message, "the driver reports its card unhealthy"), ".") + "."
}

// sharingAlert is the text of the alert of a pool whose SharingSafe is False.
func sharingAlert(o *v1alpha1.GPUPool) string {
	if c := meta.FindStatusCondition(o.Status.Conditions, v1alpha1.PoolConditionSharingSafe); c != nil && c.Status == metav1.ConditionFalse {
		return cmp.Or(c.Message, c.Reason)
	}
	return ""
}

// levelOption is an option of the service level select.
type levelOption struct {
	Value, Text string
	Selected    bool
}

// The values of the service level select: a level is levelPrefix and its
// name (a label value never holds ":").
const (
	formServiceLevel  = "serviceLevel"
	formLifetimeLimit = "lifetimeLimit"
	serviceDefault    = "pool:default"
	serviceGrant      = "pool:grant"
	levelPrefix       = "level:"
)

var errServiceLevel = fmt.Errorf("the service level is the default pool, a configured level or grant only")

// serviceLevels are the options of the select for a pool at isDefault and
// level: the default pool, each configured level, a level set with oc that is
// not configured (kept selected, so a save does not change it), grant only.
func serviceLevels(isDefault bool, level string, levels teams.Levels) []levelOption {
	opts := []levelOption{{Value: serviceDefault, Text: "Default pool (every level)", Selected: isDefault}}
	for _, l := range levels {
		opts = append(opts, levelOption{Value: levelPrefix + l, Text: "Level " + l + " and above", Selected: l == level})
	}
	if level != "" && !slices.Contains(levels, level) {
		opts = append(opts, levelOption{Value: levelPrefix + level, Text: level + " (not configured: grant only)", Selected: true})
	}
	return append(opts, levelOption{Value: serviceGrant, Text: "Grant only", Selected: !isDefault && level == ""})
}

// parseServiceLevel reads the select: default and level together. A level
// must be configured, or be the pool's current one.
func parseServiceLevel(v string, levels teams.Levels, current string) (isDefault bool, level string, err error) {
	switch v {
	case serviceDefault:
		return true, "", nil
	case serviceGrant:
		return false, "", nil
	}
	if l, ok := strings.CutPrefix(v, levelPrefix); ok && l != "" && (slices.Contains(levels, l) || l == current) {
		return false, l, nil
	}
	return false, "", errServiceLevel
}

// serviceText is a pool's service level in words, for the trail.
func serviceText(isDefault bool, level string) string {
	switch {
	case isDefault:
		return "default pool"
	case level != "":
		return "level " + level
	}
	return "grant only"
}

// poolRows are the listed pools of inv, in list order, with their GPUPool in
// objs, the count of their reservations that hold devices, and the service
// level select over the configured levels; now dates the idle slices, as on
// Inventory and Fragmentation.
func poolRows(inv *InventoryView, objs []v1alpha1.GPUPool, reservations []v1alpha1.GPUReservation, levels teams.Levels, now time.Time) []poolAdmin {
	rows := make([]poolAdmin, 0, len(inv.Pools))
	frags := fragPools(inv, reservations, now)
	for fi, pv := range inv.Pools {
		cp, _ := inv.catalog.Pool(pv.Name)
		row := poolAdmin{
			Name: pv.Name, Title: readableName(pv.ReadableName), Model: pv.Model, Problem: pv.Problem, Sizes: pv.Sizes, Cards: pv.Cards, Frag: &frags[fi],
			Enabled: cp.Enabled, Default: cp.Default, QuotaField: gbField(cp.TeamQuota), QuotaText: gbText(cp.TeamQuota),
			WholeCard: cp.Mode == v1alpha1.PoolModeWholeCard, Trail: []trailRow{},
		}
		row.MIGBadge, row.MIGClass = migBadge(pv.migMode)
		row.Versions = pv.VersionsText()
		row.StaticMIG, row.DynamicMIG = pv.migMode == inventory.ModeStatic, pv.migMode == inventory.ModeDynamic
		row.FixedLayout = row.StaticMIG || pv.migMode == inventory.ModeNone
		// Every card's slice bar, as on Inventory (decision 37); a mixed
		// pool draws none.
		row.Layouts = cardLayouts(pv.Name, pv.migMode, pv.Cards, reservations, now)
		for i := range reservations {
			a := &reservations[i]
			if a.Spec.Pool == pv.Name && devicePublishedFalse(a) {
				c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionDevicePublished)
				row.Gone = append(row.Gone, goneReservation{Holder: a.Namespace + "/" + a.Name, Message: cmp.Or(c.Message, c.Reason)})
			}
		}
		for i := range reservations {
			if reservations[i].Spec.Pool == pv.Name && holdsDevice(&reservations[i]) {
				row.Holding++
			}
		}
		if i := slices.IndexFunc(objs, func(o v1alpha1.GPUPool) bool { return o.Name == pv.Name }); i >= 0 {
			o := &objs[i]
			row.Exists, row.DisplayName, row.Version = true, o.Spec.DisplayName, o.ResourceVersion
			row.Generation = strconv.FormatInt(o.Generation, 10)
			row.Enabled, row.Default, row.WholeCard = o.Spec.SwitchedOn(cp.Managed), o.Spec.OpenToEveryTeam(cp.Managed), o.Spec.IsWholeCard()
			row.StrictOrder = o.Spec.StrictOrder
			row.QuotaField, row.QuotaText = gbField(o.Spec.TeamQuota), gbText(o.Spec.TeamQuota)
			row.Level, row.LifetimeField = o.Spec.Level, gbField(o.Spec.LifetimeLimit)
			row.Reserve = reserveBoxes(pv.Cards, o.Spec.WholeCardOnlyCards, row.StaticMIG)
			row.Trail = trailRows(o)
			row.ChangedSince, row.Changed = changedOutside(o)
			row.SharingAlert = sharingAlert(o)
			row.MIGMismatch = migMismatch(o)
			row.Demand = demandText(o.Status.Demand)
		} else {
			row.Demand = demandText(nil)
		}
		row.NoLifetime = row.LifetimeField == "" || row.LifetimeField == "0"
		row.ServiceLevels = serviceLevels(row.Default, row.Level, levels)
		rows = append(rows, row)
	}
	return rows
}

// The quantities of the pages are whole GB (GiB), written <n>Gi, at most one PiB.
const maxQuotaGB = 1 << 20

var quotaDigits = regexp.MustCompile(`^[0-9]{1,7}$`)

// errQuota is the refusal of a quantity field.
var errQuota = fmt.Errorf(
	"a quantity is a whole number of GB from 0 to %d: no unit, sign, fraction or exponent", maxQuotaGB)

// parseGB reads a form field of whole GB. Empty is no quantity (nil).
func parseGB(v string) (*resource.Quantity, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	if !quotaDigits.MatchString(v) {
		return nil, errQuota
	}
	n, err := strconv.Atoi(v)
	if err != nil || n > maxQuotaGB {
		return nil, errQuota
	}
	return resource.NewQuantity(int64(n)<<30, resource.BinarySI), nil
}

// parseGBKeep is parseGB for a field the form showed with gbField(current): a
// value left as shown keeps current, even when it is not a whole number of GB
// (set with oc, which the page cannot write), so saving something else does
// not refuse it; only a changed value is read as whole GB.
func parseGBKeep(v string, current *resource.Quantity) (*resource.Quantity, error) {
	if current != nil && strings.TrimSpace(v) == gbField(current) {
		keep := current.DeepCopy()
		return &keep, nil
	}
	return parseGB(v)
}

// wholeGB tells whether q is a whole number of GB.
func wholeGB(q *resource.Quantity) bool { return q.Value()%(1<<30) == 0 }

// gbField is the form value of a quantity: its whole GB, or its text when it
// is not a whole number of GB (set with oc), which parseGB then refuses, so
// that a save never changes it by accident.
func gbField(q *resource.Quantity) string {
	switch {
	case q == nil:
		return ""
	case wholeGB(q):
		return strconv.FormatInt(q.Value()>>30, 10)
	}
	return q.String()
}

// gbText is a quantity in words: "160 GB", or "no limit" for none.
func gbText(q *resource.Quantity) string {
	switch {
	case q == nil:
		return "no limit"
	case wholeGB(q):
		return gbField(q) + " GB"
	case float64(q.Value())/(1<<30) >= 10:
		// From 10 GB the Inventory label rounds to a whole number, which would
		// hide a change of half a GB in a confirmation or the trail: two
		// decimals, trailing zeros dropped ("10.5 GB").
		g := strconv.FormatFloat(float64(q.Value())/(1<<30), 'f', 2, 64)
		return strings.TrimSuffix(strings.TrimRight(g, "0"), ".") + nbsp + "GB"
	}
	return gb(*q)
}

// lifetimeText is a lifetime limit in words: absent is 0.
func lifetimeText(q *resource.Quantity) string {
	if q == nil {
		return "0 GB (none chosen)"
	}
	return gbText(q)
}

const maxDisplayNameChars = 64

// errDisplayName is the refusal of a display name.
var errDisplayName = fmt.Errorf(
	"a display name is at most %d characters, without control or invisible formatting characters", maxDisplayNameChars)

// validDisplayName checks a display name as the CRD does, and a little more:
// valid UTF-8, no control character, no formatting character (zero width,
// direction marks).
func validDisplayName(v string) error {
	if !plainText(v, maxDisplayNameChars) {
		return errDisplayName
	}
	return nil
}

// plainText tells whether v is valid UTF-8 of at most limit characters, with
// no control character and no formatting character (zero width, direction
// marks, line and paragraph separators).
func plainText(v string, limit int) bool {
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > limit {
		return false
	}
	for _, r := range v {
		if invisibleRune(r) {
			return false
		}
	}
	return true
}

// errMode is the refusal of a mode that does not exist.
var errMode = errors.New("the mode is " + string(v1alpha1.PoolModeSliced) + " or " + string(v1alpha1.PoolModeWholeCard))

// errStrictOrderSliced refuses the strict order on a pool that is not in
// whole cards (decision 83).
var errStrictOrderSliced = errors.New("strict first come, first served applies to a whole-card pool only")

// Route of the pool edit form's write.
const routeAdminPool = "/admin/pools/{pool}"

// poolFormCurrent tells whether a pool form was made from the pool as it is:
// the same resourceVersion, or the same generation (only the status moved:
// the controller writes it while a maintenance runs or the sizes change, and
// a confirmation page widens the window). The write itself is made on the
// pool just read, with its resourceVersion.
func poolFormCurrent(form url.Values, gp *v1alpha1.GPUPool) bool {
	if form.Get(formVersion) == gp.ResourceVersion {
		return true
	}
	gen := form.Get("generation")
	return gen != "" && gen == strconv.FormatInt(gp.Generation, 10)
}

func (s *Server) handleAdminPoolSave(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	if !s.allowWrite(w, r, id) {
		return
	}
	name := r.PathValue("pool")
	if !slices.Contains(s.cfg.Pools, name) {
		s.refuseNotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.refuseBadForm(w, r)
		return
	}
	var gp v1alpha1.GPUPool
	if err := s.kube.Get(r.Context(), client.ObjectKey{Name: name}, &gp); err != nil {
		if apierrors.IsNotFound(err) {
			s.adminRefuse(w, r, id, routeAdminPools, "Back to the pools", http.StatusNotFound, "No GPUPool object yet",
				"The pool has no GPUPool object yet: the controller creates it, the portal never does. "+
					"Try again in a moment.")
			return
		}
		s.log.Error("reading a GPUPool failed", "pool", name, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if !poolFormCurrent(r.PostForm, &gp) {
		s.adminRefuse(w, r, id, routeAdminPools, "Back to the pools",
			http.StatusConflict, changedTitle, changedAdminText)
		return
	}
	// The price editor's forms change spec.pricing only, the maintenance
	// editor's spec.maintenance only.
	switch action := r.PostForm.Get(formPriceAction); action {
	case "":
	case actionSetMaintenance, actionClearMaintenance:
		s.saveMaintenance(w, r, id, &gp, action)
		return
	default:
		s.savePricing(w, r, id, &gp, action)
		return
	}
	next := gp.DeepCopy()
	next.Spec.DisplayName = strings.TrimSpace(r.PostForm.Get(formDisplayName))
	// A switch left out of the object stays so while the form says what it means
	// (keepLeftOut): an edit of something else writes nothing about it.
	managed := s.managed(name)
	next.Spec.Enabled = keepLeftOut(gp.Spec.Enabled, gp.Spec.SwitchedOn(managed), r.PostForm.Get(formEnabled) != "")
	var err error
	if err = validDisplayName(next.Spec.DisplayName); err == nil {
		next.Spec.TeamQuota, err = parseGBKeep(r.PostForm.Get(formTeamQuota), gp.Spec.TeamQuota)
	}
	// The mode: absent from the form, or the one in force (an empty one is
	// Sliced), kept as it is.
	switch mode := v1alpha1.PoolMode(r.PostForm.Get(formMode)); mode {
	case "", cmp.Or(gp.Spec.Mode, v1alpha1.PoolModeSliced):
	case v1alpha1.PoolModeSliced, v1alpha1.PoolModeWholeCard:
		next.Spec.Mode = mode
	default:
		err = errMode
	}
	// The strict order (decision 83): sent by the form of a whole-card pool
	// only (strictOrderShown); else kept as it is. It is never switched on
	// for a pool that stays or becomes Sliced, where it means nothing.
	if r.PostForm.Get(formStrictOrderShown) != "" && err == nil {
		next.Spec.StrictOrder = r.PostForm.Get(formStrictOrder) != ""
		if next.Spec.StrictOrder && !gp.Spec.StrictOrder && !next.Spec.IsWholeCard() {
			err = errStrictOrderSliced
		}
	}
	// A pool switched to Sliced loses its strict order, so switching it back
	// never turns it on without its confirmation.
	if gp.Spec.IsWholeCard() && !next.Spec.IsWholeCard() {
		next.Spec.StrictOrder = false
	}
	// The service level and the lifetime limit: a field the form does not
	// send leaves the value as it is.
	if v, ok := r.PostForm[formServiceLevel]; ok && err == nil {
		var levels teams.Levels
		if strings.HasPrefix(v[0], levelPrefix) {
			// A level is checked against the configured ones: unreadable, the
			// save waits (503), never a refusal of the value.
			data, rerr := s.readParams(r.Context())
			if rerr == nil {
				levels, rerr = teams.ParseLevels(data[teams.ParamLevels])
			}
			if rerr != nil {
				s.log.Error("the service levels cannot be read", "pool", name, "error", rerr)
				s.refuseUnavailable(w, r)
				return
			}
		}
		var everyTeam bool
		everyTeam, next.Spec.Level, err = parseServiceLevel(v[0], levels, gp.Spec.Level)
		next.Spec.Default = keepLeftOut(gp.Spec.Default, gp.Spec.OpenToEveryTeam(managed), everyTeam)
		if next.Spec.Level != "" {
			next.Spec.Default = &everyTeam // the API server wants it written beside a level
		}
	}
	if _, ok := r.PostForm[formLifetimeLimit]; ok && err == nil {
		if next.Spec.LifetimeLimit, err = parseGBKeep(r.PostForm.Get(formLifetimeLimit), gp.Spec.LifetimeLimit); err != nil {
			err = fmt.Errorf("the lifetime limit: %w", err)
		}
	}
	if err == nil {
		err = applyReservedCards(next, r.PostForm)
	}
	if err != nil {
		s.adminRefuse(w, r, id, routeAdminPools, "Back to the pools",
			http.StatusUnprocessableEntity, invalidTitle, err.Error()+".")
		return
	}
	// A save made from Approvals returns there (decision 41).
	done := doneTarget(r, routeAdminPools+"#pool-"+name)
	if equality.Semantic.DeepEqual(gp.Spec, next.Spec) {
		redirectDone(w, r, done, "no-change")
		return
	}
	title := plainPoolTitle(s.catalog(r.Context()), name)
	if !s.confirmChange(w, r, id, change{title: "Change pool " + title + "?", verb: "Save", undo: undoBySettingBack,
		back: routeAdminPools + "#pool-" + name, effects: s.poolReductions(r.Context(), name, title, gp.Spec, next.Spec)}) {
		return
	}
	what := poolChange(title, gp.Spec, next.Spec, managed)
	addTrail(next, s.newTrailEntry(id, what, gp.Generation+1))
	if !s.commitAdmin(w, r, id, next, false, routeAdminPools, "Back to the pools") {
		return
	}
	s.adminAudit(r.Context(), id, verbUpdate, resourceGPUPools, "", name, clusterRef(kindGPUPool, next),
		reasonAdminPoolSaved, what+" (by "+id.User+")", "what", what)
	redirectDone(w, r, done, "pool-saved")
}

// managed tells whether the pool has a GPUPoolClass (--managed-pools).
func (s *Server) managed(pool string) bool { return slices.Contains(s.cfg.ManagedPools, pool) }

// keepLeftOut is a switch of a pool as a form leaves it: stored when the form
// asks for what it means already (is), also when it is left out, else asked.
func keepLeftOut(stored *bool, is, asked bool) *bool {
	if asked == is {
		return stored
	}
	return &asked
}

// poolReductions says what a save of pool takes away (the rule of 5 Dec
// 2026): the pool disabled, or its quota or lifetime limit per team lowered
// below what a team holds in it.
func (s *Server) poolReductions(ctx context.Context, pool, title string, old, next v1alpha1.GPUPoolSpec) []string {
	var out []string
	managed := s.managed(pool)
	if old.SwitchedOn(managed) && !next.SwitchedOn(managed) {
		out = append(out, "Pool "+title+" is disabled: no new reservation in it for any team; running reservations keep running.")
	}
	if old.OpenToEveryTeam(managed) && !next.OpenToEveryTeam(managed) {
		out = append(out, "Pool "+title+" is no longer open to every team: a team without a grant on it (or below its level) takes no new reservation and no renewal in it; running reservations are flagged and keep running.")
	}
	if !old.StrictOrder && next.StrictOrder {
		out = append(out, "Pool "+title+" serves its waiting list in strict first come, first served: small requests may wait behind an older larger one while free cards stay idle. Undo: switch it off.")
	}
	if s.narrowsAccess(ctx, old, next, managed) {
		out = append(out, "Pool "+title+" opens at a higher level or by grant only: a team without a grant on it (or below the level) takes no new reservation and no renewal in it; running reservations are flagged and keep running.")
	}
	// The most a team holds in the pool, and the most by active Lifetime
	// reservations; unknown when the inventory or the teams cannot be read.
	var held, heldLifetime *resource.Quantity
	inv, err := s.inventory.View(ctx, false)
	td, terr := s.readTeams(ctx)
	if err == nil && terr == nil {
		byTeam, lifetimeByTeam := map[string]resource.Quantity{}, map[string]resource.Quantity{}
		for _, h := range inv.quotaHeld[pool] {
			m, ok := td.snap.Of(h.Namespace)
			if !ok {
				continue
			}
			q := byTeam[m.Team]
			q.Add(h.Memory)
			byTeam[m.Team] = q
			if h.Lifetime {
				q := lifetimeByTeam[m.Team]
				q.Add(h.Memory)
				lifetimeByTeam[m.Team] = q
			}
		}
		held, heldLifetime = mostHeld(byTeam), mostHeld(lifetimeByTeam)
	}
	if lowered(old.TeamQuota, next.TeamQuota, held) {
		out = append(out, "The quota per team in pool "+title+" "+loweredText(old.TeamQuota, next.TeamQuota, held)+" by one team: no new reservation and no renewal for a team over it until it frees some; running reservations are not stopped.")
	}
	if from, to := orZero(old.LifetimeLimit), orZero(next.LifetimeLimit); lowered(from, to, heldLifetime) {
		out = append(out, "The lifetime limit per team in pool "+title+" "+loweredText(from, to, heldLifetime)+" by one team's active Lifetime reservations: no Lifetime request is activated for a team over it; running reservations are not stopped.")
	}
	return out
}

// narrowsAccess tells that a pool that opened at a level now opens at a
// higher one or by grant only (a default pool that stops being one has its
// own sentence). Levels that cannot be read count as narrowing.
func (s *Server) narrowsAccess(ctx context.Context, old, next v1alpha1.GPUPoolSpec, managed bool) bool {
	switch {
	case old.OpenToEveryTeam(managed) || next.OpenToEveryTeam(managed) || old.Level == "" || old.Level == next.Level:
		return false
	case next.Level == "":
		return true
	}
	data, err := s.readParams(ctx)
	if err != nil {
		return true
	}
	levels, err := teams.ParseLevels(data[teams.ParamLevels])
	if err != nil {
		return true
	}
	return levels.Rank(old.Level) != teams.NoRank && levels.Rank(next.Level) > levels.Rank(old.Level)
}

// mostHeld is the largest of the figures by team, zero when there is none.
func mostHeld(byTeam map[string]resource.Quantity) *resource.Quantity {
	var most resource.Quantity
	for _, q := range byTeam {
		if q.Cmp(most) > 0 {
			most = q
		}
	}
	return &most
}

// clusterRef is the event reference of a cluster-scoped object of this API.
func clusterRef(kind string, obj client.Object) *corev1.ObjectReference {
	return &corev1.ObjectReference{
		Kind: kind, APIVersion: v1alpha1.GroupVersion.String(), Name: obj.GetName(), UID: obj.GetUID(),
	}
}

// poolChange says what a save changed in pool, for the trail and the event.
func poolChange(pool string, old, next v1alpha1.GPUPoolSpec, managed bool) string {
	var parts []string
	if old.DisplayName != next.DisplayName {
		parts = append(parts, fmt.Sprintf("display name %q", next.DisplayName))
	}
	if on := next.SwitchedOn(managed); on != old.SwitchedOn(managed) {
		parts = append(parts, "enabled "+strconv.FormatBool(on))
	}
	if was, is := old.OpenToEveryTeam(managed), next.OpenToEveryTeam(managed); was != is || old.Level != next.Level {
		parts = append(parts, "service level "+serviceText(is, next.Level)+" (was "+serviceText(was, old.Level)+")")
	}
	if !equality.Semantic.DeepEqual(old.TeamQuota, next.TeamQuota) {
		parts = append(parts, "team quota "+gbText(next.TeamQuota)+" (was "+gbText(old.TeamQuota)+")")
	}
	if !equality.Semantic.DeepEqual(old.LifetimeLimit, next.LifetimeLimit) {
		parts = append(parts, "lifetime limit "+lifetimeText(next.LifetimeLimit)+" (was "+lifetimeText(old.LifetimeLimit)+")")
	}
	if old.Mode != next.Mode {
		parts = append(parts, fmt.Sprintf("mode %s (was %s)", next.Mode, cmp.Or(old.Mode, v1alpha1.PoolModeSliced)))
	}
	if old.StrictOrder != next.StrictOrder {
		parts = append(parts, "strict first come, first served "+strconv.FormatBool(next.StrictOrder))
	}
	if !slices.Equal(old.WholeCardOnlyCards, next.WholeCardOnlyCards) {
		parts = append(parts, "cards reserved for whole-card use: "+cardsChange(old.WholeCardOnlyCards, next.WholeCardOnlyCards))
	}
	// pool is the display name (decision 42: the trail reads as the page).
	return "Pool " + pool + ": set " + strings.Join(parts, ", ")
}

// The price editor of the Pools page (decision 16, design 3.4): the hidden
// field action of its forms, which post to the pool's save route.
const (
	formPriceAction     = "action"
	priceAdd            = "add-price"
	priceRemove         = "remove-price"
	formPriceFrom       = "priceFrom"
	formCostPerGBHour   = "costPerGBHour"
	formCostPerCardHour = "costPerCardHour"
	formRemovePriceFrom = "removePriceFrom"
	// maxPriceEntries is spec.pricing's MaxItems.
	maxPriceEntries = 32
)

// priceRow is an entry of spec.pricing on the Pools page.
type priceRow struct {
	// From is the day (or the time, for an entry not at midnight UTC set
	// with oc), Value what the remove form sends.
	From, Value, PerGB, PerCard, State string
	// Unit is the currency the controller gave it, or cost units; "": none
	// yet. Waits: it could not be read.
	Unit                      string
	Applied, Removable, Waits bool
	// Factors are the service levels that pay a multiple.
	Factors []v1alpha1.LevelFactor
}

// poolPricing is the price block of a pool: the weights in force as the
// controller applied them, read only, and the entries of the spec.
type poolPricing struct {
	InForcePerGB, InForcePerCard, InForceUnit, EffectiveFrom string
	HasInForce                                               bool
	InForceFactors                                           []v1alpha1.LevelFactor
	// TwoLists: the prices by the API server's clock count too, and are others.
	TwoLists bool
	// NewUnit is what an entry added now is in; "": the setting cannot be read.
	NewUnit string
	Rows    []priceRow
	// Today and Tomorrow are UTC days: an entry starts on a later day only.
	Today, Tomorrow string
}

// priceDay is the start of an entry as the page writes it: its day when it
// is at midnight UTC, else the RFC 3339 time.
func priceDay(t time.Time) string {
	t = t.UTC()
	if t.Equal(t.Truncate(24 * time.Hour)) {
		return t.Format(time.DateOnly)
	}
	return t.Format(time.RFC3339)
}

// effective tells whether the controller applied the entry dated from and
// it is in force at or before now. Dates are compared to the second, as the
// status stores them.
func effective(applied []v1alpha1.AppliedPriceWeight, from, now time.Time) bool {
	return slices.ContainsFunc(applied, func(a v1alpha1.AppliedPriceWeight) bool {
		return a.From.Time.Equal(from.Truncate(time.Second)) && !a.EffectiveFrom.After(now)
	})
}

// priceUnit is the unit of a price in currency.
func priceUnit(currency string) string { return cmp.Or(currency, "cost units") }

// pricingOf is the price block of o at now.
func pricingOf(o *v1alpha1.GPUPool, now time.Time) poolPricing {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	p := poolPricing{TwoLists: o.Status.PricingByServerClock != nil, Today: today.Format(time.DateOnly), Tomorrow: today.AddDate(0, 0, 1).Format(time.DateOnly)}
	// The entry in force: the latest effectiveFrom not after now, then from.
	var in *v1alpha1.AppliedPriceWeight
	for i, a := range o.Status.AppliedPricing {
		if a.EffectiveFrom.After(now) || a.CurrencyUnread {
			continue
		}
		if in == nil || a.EffectiveFrom.After(in.EffectiveFrom.Time) || a.EffectiveFrom.Equal(&in.EffectiveFrom) && !a.From.Before(&in.From) {
			in = &o.Status.AppliedPricing[i]
		}
	}
	if in != nil {
		p.HasInForce, p.InForcePerGB, p.InForcePerCard = true, in.CostPerGBHour, in.CostPerCardHour
		p.InForceUnit, p.InForceFactors = priceUnit(in.Currency), in.LevelFactors
		p.EffectiveFrom = in.EffectiveFrom.UTC().Format(time.RFC3339)
	}
	for _, e := range o.Spec.Pricing {
		row := priceRow{From: priceDay(e.From.Time), Value: e.From.UTC().Format(time.RFC3339), PerGB: e.CostPerGBHour, PerCard: e.CostPerCardHour, Factors: e.LevelFactors}
		row.Applied = effective(o.Status.AppliedPricing, e.From.Time, now)
		for _, a := range o.Status.AppliedPricing { // one that waited has a second entry once its currency is read
			if a.From.Time.Equal(e.From.Truncate(time.Second)) {
				row.Unit, row.Waits = priceUnit(a.Currency), a.CurrencyUnread
			}
		}
		if row.Waits {
			row.Unit = ""
		}
		switch {
		case row.Applied && in != nil && in.From.Time.Equal(e.From.Truncate(time.Second)):
			row.State = "Applied, in force"
		case row.Applied:
			row.State = "Applied"
		default:
			row.State = "Not yet effective"
		}
		row.Removable = !row.Applied && e.From.After(now)
		p.Rows = append(p.Rows, row)
	}
	return p
}

// savePricing adds or removes an entry of the pool's spec.pricing, keeping
// the rest of the spec, with its trail entry. The controller applies it
// (status.appliedPricing) and keeps the past whatever the spec says.
func (s *Server) savePricing(w http.ResponseWriter, r *http.Request, id auth.Identity, gp *v1alpha1.GPUPool, action string) {
	next := gp.DeepCopy()
	now := s.now().UTC()
	var what, flash string
	var err error
	switch action {
	case priceAdd:
		what, err = addPrice(&next.Spec, r.PostForm, now)
		flash = "price-added"
	case priceRemove:
		what, err = removePrice(next, r.PostForm.Get(formRemovePriceFrom), now)
		flash = "price-removed"
	default:
		err = errors.New("the form asks for a change the page does not offer")
	}
	if err != nil {
		s.adminRefuse(w, r, id, routeAdminPools, "Back to the pools", http.StatusUnprocessableEntity, invalidTitle, err.Error()+".")
		return
	}
	what = "Pool " + plainPoolTitle(s.catalog(r.Context()), gp.Name) + ": pricing: " + what
	addTrail(next, s.newTrailEntry(id, what, gp.Generation+1))
	if !s.commitAdmin(w, r, id, next, false, routeAdminPools, "Back to the pools") {
		return
	}
	s.adminAudit(r.Context(), id, verbUpdate, resourceGPUPools, "", gp.Name, clusterRef(kindGPUPool, next),
		reasonAdminPoolSaved, what+" (by "+id.User+")", "what", what)
	redirectDone(w, r, routeAdminPools+"#pricing-"+gp.Name, flash)
}

// addPrice adds the entry of the form to spec: from midnight UTC of a day
// after now's (O17), with at least one cost of the CRD's pattern. It returns
// the change in words.
func addPrice(spec *v1alpha1.GPUPoolSpec, form url.Values, now time.Time) (string, error) {
	day, err := time.Parse(time.DateOnly, form.Get(formPriceFrom))
	if err != nil {
		return "", errors.New("the start of an entry is a day, written YYYY-MM-DD")
	}
	if !day.After(now) {
		return "", fmt.Errorf("an entry starts at 00:00 UTC of a later day than today (%s UTC), so that hours already counted keep the weight they had",
			now.Format(time.DateOnly))
	}
	gb, card := strings.TrimSpace(form.Get(formCostPerGBHour)), strings.TrimSpace(form.Get(formCostPerCardHour))
	if gb == "" && card == "" {
		return "", errors.New("an entry needs a cost per GB-hour, a cost per card-hour or both")
	}
	var parts []string
	for _, c := range []struct{ value, unit string }{{gb, "GB-hour"}, {card, "card-hour"}} {
		if c.value == "" {
			continue
		}
		if _, err := billing.ParseWeight(c.value); err != nil {
			return "", errors.New("a cost is a number with at most 9 digits and 6 decimals, without sign, exponent or unit")
		}
		parts = append(parts, c.value+" per "+c.unit)
	}
	if slices.ContainsFunc(spec.Pricing, func(p v1alpha1.PriceWeight) bool { return p.From.Time.Equal(day) }) {
		return "", errors.New("the pool has an entry from that day already: remove it first, or choose another day")
	}
	if len(spec.Pricing) >= maxPriceEntries {
		return "", fmt.Errorf("a pool holds at most %d entries: remove one that is not yet effective first", maxPriceEntries)
	}
	spec.Pricing = append(spec.Pricing, v1alpha1.PriceWeight{From: metav1.NewTime(day), CostPerGBHour: gb, CostPerCardHour: card})
	slices.SortStableFunc(spec.Pricing, func(a, b v1alpha1.PriceWeight) int { return a.From.Compare(b.From.Time) })
	return "from " + day.Format(time.DateOnly) + ", " + strings.Join(parts, ", "), nil
}

// removePrice removes the entry dated v (RFC 3339) from gp's spec, only when
// it is not effective yet (O17): an applied entry prices hours already
// counted. It returns the change in words.
func removePrice(gp *v1alpha1.GPUPool, v string, now time.Time) (string, error) {
	from, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return "", errors.New("the form names no entry to remove: reload the page")
	}
	i := slices.IndexFunc(gp.Spec.Pricing, func(p v1alpha1.PriceWeight) bool { return p.From.Time.Equal(from) })
	if i < 0 {
		return "", errors.New("the pool has no entry from that time: reload the page")
	}
	if !from.After(now) || effective(gp.Status.AppliedPricing, from, now) {
		return "", fmt.Errorf("the entry from %s is already applied: only an entry that is not yet effective can be removed. "+
			"To change the weight, add a new entry with a later date", priceDay(from))
	}
	gp.Spec.Pricing = slices.Delete(gp.Spec.Pricing, i, i+1)
	return "entry from " + priceDay(from) + " removed", nil
}
