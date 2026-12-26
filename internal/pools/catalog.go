package pools

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// Pool is a listed pool as people see it: the figures of its inventory with
// the settings of its GPUPool, or the defaults (enabled, default as
// CatalogOptions says, no display name) when the object is missing. A managed
// pool has no such defaults: without its settings it is closed.
type Pool struct {
	// Name is the DeviceClass name, the pool's identity everywhere.
	Name string
	// Title is the name to show (Title).
	Title string
	// Numbered tells that Title is the pool's number: it has neither a
	// display name nor a model (CatalogOptions.NumberUntitled).
	Numbered bool
	// Model is the product name shared by every device; empty when they differ.
	Model string
	// CardMemory is the whole-card size every card has; zero when they differ.
	CardMemory resource.Quantity
	// Sizes are the sizes the pool offers, smallest first.
	Sizes []resource.Quantity
	Cards int
	// Managed tells that the pool has a GPUPoolClass.
	Managed bool
	// Enabled: it gives new GPUs, to the teams with access (ForTeam): it is
	// switched on, and a managed pool has no Closed.
	Enabled bool
	// Closed is why a managed pool gives none (WhyClosed), and Price what the
	// least it gives costs.
	Closed []string
	Price  billing.Priced
	// Default opens the pool to every team that has not switched it off.
	Default bool
	// noSettings: a managed pool whose GPUPool is missing or names another
	// class. Not even a grant opens it (ForTeam).
	noSettings bool
	// TeamQuota is the memory each team may hold; nil: no limit.
	TeamQuota *resource.Quantity
	// Mode is Sliced or WholeCard (an empty spec.mode is Sliced).
	Mode v1alpha1.PoolMode
	// Level is the lowest service level that opens the pool; empty: none.
	Level string
	// LifetimeLimit is the memory of active Lifetime reservations each team
	// may hold; nil: 0.
	LifetimeLimit *resource.Quantity
	// Inventory is the pool's inventory; nil when its DeviceClass is missing
	// or cannot be evaluated.
	Inventory *inventory.Pool

	// opensAt is the rank of Level among the configured levels plus one, so
	// that the zero value (and teams.NoRank+1) means no level opens the pool:
	// it is default or grant only. Read it through byLevel and reachedBy.
	opensAt int

	// short names the pool in a device name: the display name, else the
	// model, else Name.
	short string
	// numbers maps Card.ID to the card's number, from 1.
	numbers map[string]int
}

// CardNumber is the number of the card within the pool, from 1; 0 for a card
// the pool does not have. Cards are ordered by resource pool (the node, for a
// node-local driver), then by the card attribute, then by Card.ID, so the
// numbers depend only on which cards exist: adding or removing a card that
// sorts earlier renumbers those after it. They are never stored.
func (p Pool) CardNumber(c *inventory.Card) int {
	return p.numbers[c.ID]
}

// byLevel tells whether a configured level opens the pool.
func (p Pool) byLevel() bool { return p.opensAt > 0 }

// reachedBy tells whether a namespace of rank nsRank is at or above the level
// that opens the pool.
func (p Pool) reachedBy(nsRank int) bool { return p.byLevel() && nsRank >= p.opensAt-1 }

// Catalog is the listed pools with their names, built once from one reading
// of the cluster and never changed.
type Catalog struct {
	pools []Pool
}

// CatalogOptions are the settings a catalog needs besides what it reads.
type CatalogOptions struct {
	// NewPoolsDefault is the default of a listed pool that has no object.
	NewPoolsDefault bool
	// Levels are the configured service levels, lowest first: a pool whose
	// level is not among them opens by grant only.
	Levels teams.Levels
	// NumberUntitled titles a pool with neither a display name nor a model
	// "GPU pool <n>", n its place in the list from 1, so that the portal
	// never shows a DeviceClass name (F15 c); the controller keeps the name.
	NumberUntitled bool
	// Managed are those of the listed pools that have a GPUPoolClass
	// (Config.ManagedPools): one whose settings are missing is closed.
	Managed []string
	// Classes are what their GPUPoolClasses say, and At the time their prices
	// are asked for. Without them a managed pool is closed; only what reads
	// Enabled or Closed needs them.
	Classes map[string]ClassState
	At      time.Time
}

// NewCatalog builds the catalog of the listed pools, in list order. objs are
// the GPUPool objects (those of unlisted pools are ignored) and invs the
// inventories by pool name (a missing or nil one is a missing DeviceClass).
func NewCatalog(listed []string, objs []v1alpha1.GPUPool, invs map[string]*inventory.Pool, o CatalogOptions) *Catalog {
	c := &Catalog{pools: make([]Pool, 0, len(listed))}
	for n, name := range listed {
		spec := v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: &o.NewPoolsDefault}
		if i := slices.IndexFunc(objs, func(o v1alpha1.GPUPool) bool { return o.Name == name }); i >= 0 {
			spec = objs[i].Spec
		}
		noSettings, managed := false, slices.Contains(o.Managed, name)
		if managed {
			spec, noSettings = managedSpec(name, objs)
		}
		p := newPool(name, spec, managed, invs[name])
		p.noSettings = noSettings
		if managed {
			var gp *v1alpha1.GPUPool
			if i := slices.IndexFunc(objs, func(o v1alpha1.GPUPool) bool { return o.Name == name }); i >= 0 && !noSettings {
				gp = &objs[i]
			}
			p.Closed, p.Price = closed(gp, p.Mode, o.Classes[name], o.At)
			p.Enabled = len(p.Closed) == 0
		}
		if o.NumberUntitled && spec.DisplayName == "" && p.Model == "" {
			p.Title, p.Numbered = "GPU pool "+strconv.Itoa(n+1), true
			p.short = p.Title
		}
		p.opensAt = o.Levels.Rank(p.Level) + 1
		c.pools = append(c.pools, p)
	}
	return c
}

// managedSpec is the settings of a managed pool, closed when they are missing
// or contradict its name (missing is true).
func managedSpec(name string, objs []v1alpha1.GPUPool) (spec v1alpha1.GPUPoolSpec, missing bool) {
	i := slices.IndexFunc(objs, func(o v1alpha1.GPUPool) bool { return o.Name == name })
	if i < 0 {
		spec, _ = EffectivePoolSpec(name, nil, PoolSettingsManagedNew, false)
		return spec, true
	}
	spec, err := EffectivePoolSpec(name, &objs[i].Spec, PoolSettingsManagedCurrent, false)
	return spec, err != nil // closed with any error
}

func newPool(name string, spec v1alpha1.GPUPoolSpec, managed bool, inv *inventory.Pool) Pool {
	p := Pool{Name: name, Managed: managed, Enabled: spec.SwitchedOn(managed), Default: spec.OpenToEveryTeam(managed), Level: spec.Level, Inventory: inv, Mode: v1alpha1.PoolModeSliced}
	if spec.IsWholeCard() {
		p.Mode = v1alpha1.PoolModeWholeCard
	}
	p.TeamQuota = copyQuantity(spec.TeamQuota)
	p.LifetimeLimit = copyQuantity(spec.LifetimeLimit)
	if inv != nil {
		p.Model, p.Cards = inv.Model, len(inv.Cards)
		for _, s := range inv.Sizes {
			p.Sizes = append(p.Sizes, s.Memory)
		}
		p.CardMemory, _ = inv.CardMemory()
		p.numbers = cardNumbers(inv.Cards)
	}
	p.Title = Title(spec.DisplayName, name, p.Model, &p.CardMemory)
	p.short = cmp.Or(spec.DisplayName, p.Model, name)
	return p
}

// resourcePoolOf is the driver's resource pool of a card, taken from its
// devices that have a size (they all share it).
func resourcePoolOf(c *inventory.Card) string {
	if len(c.Members) == 0 {
		return ""
	}
	return c.Members[0].Pool
}

func cardNumbers(cards []inventory.Card) map[string]int {
	order := make([]*inventory.Card, len(cards))
	for i := range cards {
		order[i] = &cards[i]
	}
	slices.SortFunc(order, func(a, b *inventory.Card) int {
		return cmp.Or(cmp.Compare(resourcePoolOf(a), resourcePoolOf(b)), compareAttribute(a, b), cmp.Compare(a.ID, b.ID))
	})
	numbers := make(map[string]int, len(order))
	for i, c := range order {
		numbers[c.ID] = i + 1
	}
	return numbers
}

// Pools returns the listed pools in list order.
func (c *Catalog) Pools() []Pool {
	return slices.Clone(c.pools)
}

// Pool returns the listed pool of that name.
func (c *Catalog) Pool(name string) (Pool, bool) {
	if c == nil {
		return Pool{}, false
	}
	if i := slices.IndexFunc(c.pools, func(p Pool) bool { return p.Name == name }); i >= 0 {
		return c.pools[i], true
	}
	return Pool{}, false
}

// DeviceName is the name of a device of a pool: "<short> #<n>, <size> slice",
// or "<short> #<n>, whole card" for a device of the card's full size on a card
// with a counter set (or a single sized device). The device is found by its
// driver's resource pool and name; an empty resource pool (a reservation made
// before it was recorded) matches by name alone, and is refused when more than
// one card has a device of that name. ok is false when the pool or the device
// is not known. A nil catalog knows none.
func (c *Catalog) DeviceName(pool, resourcePool, device string) (string, bool) {
	p, ok := c.Pool(pool)
	if !ok {
		return "", false
	}
	card, size, ok := p.device(resourcePool, device)
	if !ok {
		return "", false
	}
	return p.DeviceLabel(card, size), true
}

// device finds a device of the pool and its card, as DeviceName does.
func (p Pool) device(resourcePool, device string) (*inventory.Card, resource.Quantity, bool) {
	if p.Inventory == nil {
		return nil, resource.Quantity{}, false
	}
	var found *inventory.Card
	var size resource.Quantity
	for i := range p.Inventory.Cards {
		card := &p.Inventory.Cards[i]
		for _, m := range card.Members {
			if m.Name != device || (resourcePool != "" && m.Pool != resourcePool) {
				continue
			}
			if found != nil {
				return nil, resource.Quantity{}, false
			}
			found, size = card, m.Memory
		}
	}
	return found, size, found != nil
}

// DevicesName names the devices of one reservation, all in one driver's
// resource pool: DeviceName for one device; for several, each a whole card,
// "<short> #1 and #2, whole cards" ("#1, #2 and #3, ..."), in card order.
// ok is false when a device is not known or is not a whole card.
func (c *Catalog) DevicesName(pool, resourcePool string, devices []string) (string, bool) {
	if len(devices) == 1 {
		return c.DeviceName(pool, resourcePool, devices[0])
	}
	p, ok := c.Pool(pool)
	if !ok || len(devices) == 0 {
		return "", false
	}
	numbers := make([]int, 0, len(devices))
	for _, d := range devices {
		card, size, ok := p.device(resourcePool, d)
		if !ok || !isWholeCard(card, size) {
			return "", false
		}
		numbers = append(numbers, p.CardNumber(card))
	}
	slices.Sort(numbers)
	text := make([]string, len(numbers))
	for i, n := range numbers {
		text[i] = "#" + strconv.Itoa(n)
	}
	last := len(text) - 1
	return fmt.Sprintf("%s %s and %s, whole cards", p.short, strings.Join(text[:last], ", "), text[last]), true
}

// isWholeCard tells that a device of the size is the whole card: the card's
// full size on a card that can be taken whole (inventory.Card.Whole).
func isWholeCard(card *inventory.Card, size resource.Quantity) bool {
	return size.Cmp(card.FullSize) == 0 && card.Whole()
}

// compareAttribute orders cards by their card attribute: as numbers when the
// inventory marks it an integer (10 after 2), as text otherwise.
func compareAttribute(a, b *inventory.Card) int {
	if a.AttributeInt && b.AttributeInt {
		x, errx := strconv.ParseInt(a.Attribute, 10, 64)
		y, erry := strconv.ParseInt(b.Attribute, 10, 64)
		if errx == nil && erry == nil {
			return cmp.Compare(x, y)
		}
	}
	return cmp.Compare(a.Attribute, b.Attribute)
}

// DeviceLabel names a device of the given size on a card of the pool: "<short>
// #<n>, whole card" when the size is the card's full size and the card has a
// counter set (or a single sized device), else "<short> #<n>, <size> slice".
func (p Pool) DeviceLabel(card *inventory.Card, size resource.Quantity) string {
	what := MemoryLabel(size) + " slice"
	if isWholeCard(card, size) {
		what = "whole card"
	}
	return fmt.Sprintf("%s #%d, %s", p.short, p.CardNumber(card), what)
}
