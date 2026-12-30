package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// What Pools and cards shows more on an installation that can have managed
// pools: the state of each, those that the running portal does not know yet,
// and the cards that no pool gives.

// managedPools is that part of the page.
type managedPools struct {
	// Early are the pools that the running portal does not know: made a moment
	// ago, being prepared, or refused.
	Early []poolLine
	// ListProblem says that some may be missing, RightsWhy why no change is
	// offered.
	ListProblem, RightsWhy string
	// Listed: the pools were listed, so what is not here does not exist.
	Listed bool
	// Models are the cards without a pool; ModelsWhy says why none are listed.
	Models    []freeModel
	ModelsWhy string
}

// poolLine is a managed pool in the table.
type poolLine struct {
	Name, Title, Model string
	State              poolStateView
}

// freeModel is a card model with cards that no pool gives, and how many there
// are, in words. Fits: a pool can have it.
type freeModel struct {
	Model, Where string
	Fits         bool
}

// addManagedPools fills page.Managed, and the state of the rows of the managed
// pools. known says what is known of all of them, levelsUnread that the service
// levels are not.
func (s *Server) addManagedPools(r *http.Request, id auth.Identity, page *adminPoolsPage, settings []v1alpha1.GPUPool, known poolObjects, levelsUnread bool) {
	ctx, now := r.Context(), s.now()
	m := &managedPools{RightsWhy: s.poolRightsWhy(ctx, id, "list")}
	page.Managed = m
	var classes []v1alpha1.GPUPoolClass
	if m.RightsWhy == "" && s.poolClasses != nil {
		var err error
		if classes, err = s.listPoolClasses(r); err != nil {
			s.log.Warn("listing the managed pools with the administrator's token failed", "user", id.User, "error", readFailure(err))
			m.ListProblem = "The list of the pools cannot be read now, so a pool that was just created can be missing here."
		}
		m.Listed = err == nil
	}
	of := func(name string) poolObjects {
		o := poolObjects{name: name, teams: known.teams, levels: known.levels, settingsUnread: known.settingsUnread}
		if i := slices.IndexFunc(settings, func(gp v1alpha1.GPUPool) bool { return gp.Name == name }); i >= 0 {
			o.settings = &settings[i]
		}
		o.settingsUnread = o.settingsUnread || levelsUnread && needsLevels(o.settings)
		return o
	}
	unread := false
	for i := range page.Rows {
		row := &page.Rows[i]
		if !s.managed(row.Name) {
			continue
		}
		o := of(row.Name)
		if at := slices.IndexFunc(classes, func(c v1alpha1.GPUPoolClass) bool { return c.Name == row.Name }); at >= 0 {
			o.class = &classes[at]
		} else {
			// Also when the list does not have it: only this read tells it apart
			// from a pool that is gone.
			s.readPoolClass(ctx, &o)
			if o.class != nil {
				classes = append(classes, *o.class)
			}
		}
		unread = unread || o.classUnread
		st := poolStateOf(o, now)
		if st.Stage == poolIsUnknown {
			st = poolUnreadState // the operator told the portal of it
		}
		row.State = &st
	}
	if m.Listed {
		for i := range classes {
			c := &classes[i]
			if s.managed(c.Name) {
				continue
			}
			o := of(c.Name)
			o.class = c
			_, title := s.poolNames(ctx, o)
			m.Early = append(m.Early, poolLine{Name: c.Name, Title: title, Model: c.Spec.Model, State: poolStateOf(o, now)})
		}
	}
	switch {
	case m.RightsWhy != "":
		m.ModelsWhy = "Only a cluster administrator sees which cards have no pool."
		return
	case unread || !m.Listed:
		m.ModelsWhy = "The cards without a pool cannot be told now. Load this page again."
		return
	}
	m.Models, m.ModelsWhy = s.freeModels(ctx, classes)
}

// listPoolClasses lists the managed pools with the administrator's own token.
func (s *Server) listPoolClasses(r *http.Request) ([]v1alpha1.GPUPoolClass, error) {
	token, err := s.authn.Token(r)
	if err != nil {
		return nil, err
	}
	classes, err := s.poolClasses.List(r.Context(), token)
	slices.SortFunc(classes, func(a, b v1alpha1.GPUPoolClass) int { return cmp.Compare(a.Name, b.Name) })
	return classes, err
}

// freeModels are the card models with cards that none of the pools gives:
// neither one made by hand, nor one of classes, node by node. A node outside
// OpenGPUaaS gives no pool a card, so its cards are left out. Without models, or
// when that cannot be told, it says why.
func (s *Server) freeModels(ctx context.Context, classes []v1alpha1.GPUPoolClass) ([]freeModel, string) {
	models, some, err := s.inventory.modelsOutsidePools(ctx, classes)
	switch {
	case err != nil:
		return nil, s.cardsUnread(err)
	case len(models) == 0 && !some:
		return nil, noCardsPublished
	case len(models) == 0:
		return nil, "Every card that names its model is in a pool, or on a node outside OpenGPUaaS."
	}
	return models, ""
}

const noCardsPublished = "No node publishes GPU cards now. Check the GPU driver, then load this page again."

// cardsUnread says why the models of the published cards cannot be told.
func (s *Server) cardsUnread(err error) string {
	var being *inventory.BeingPublishedError
	if !errors.As(err, &being) {
		s.log.Error("reading the published cards failed", "error", err)
		return "The published cards cannot be read now. Load this page again."
	}
	where := "node " + being.Node
	if being.Node == "" {
		where = "resource pool " + being.Pool
	}
	return "The driver is still publishing the cards of " + where + ". Try again in a moment."
}

// modelsOutsidePools lists the models of freeModels; some tells whether any card
// is published at all.
func (i *Inventory) modelsOutsidePools(ctx context.Context, classes []v1alpha1.GPUPoolClass) (free []freeModel, some bool, err error) {
	var published resourcev1.ResourceSliceList
	if err := i.reader.List(ctx, &published); err != nil {
		return nil, false, fmt.Errorf("list resource slices: %w", err)
	}
	var all resourcev1.DeviceClassList
	if err := i.reader.List(ctx, &all); err != nil {
		return nil, false, fmt.Errorf("list device classes: %w", err)
	}
	byHand := slices.DeleteFunc(all.Items, func(c resourcev1.DeviceClass) bool {
		return !slices.Contains(i.pools, c.Name) || slices.Contains(i.managed, c.Name)
	})
	product := cmp.Or(i.opts.ProductAttribute, controller.DefaultProductAttribute)
	models, err := inventory.NodeModels(ctx, byHand, published.Items, product)
	if err != nil {
		return nil, false, err
	}
	outside := i.nodesOutside(ctx)
	// The nodes with free cards, by model and driver: NodeModels is sorted.
	nodes := map[string]map[string]map[string]bool{}
	var order []string
	for _, m := range models {
		some = true
		if m.Model == "" || outside[m.Node] {
			continue
		}
		if len(m.Classes) > 0 || slices.ContainsFunc(classes, func(c v1alpha1.GPUPoolClass) bool { return givesCards(&c, m) }) {
			continue
		}
		if nodes[m.Model] == nil {
			nodes[m.Model] = map[string]map[string]bool{}
			order = append(order, m.Model)
		}
		if nodes[m.Model][m.Driver] == nil {
			nodes[m.Model][m.Driver] = map[string]bool{}
		}
		nodes[m.Model][m.Driver][m.Node] = true
	}
	for _, model := range order {
		cards, on := 0, map[string]bool{}
		counted := true
		for driver, by := range nodes[model] {
			for n := range by {
				on[n] = true
			}
			opts := i.opts
			opts.Nodes = by
			list, err := cardsOfModel(ctx, opts, pools.ManagedPool{Name: "count", UID: "count", Driver: driver, Attribute: product, Model: model}, published.Items)
			if err != nil {
				i.log.Warn("the cards of a model cannot be counted", "model", model, "driver", driver, "error", err)
				counted = false
			}
			cards += len(list)
		}
		where := "on " + nodeCount(on)
		if counted {
			where = plural(cards, "card") + " " + where
		}
		free = append(free, freeModel{Model: model, Where: where, Fits: poolModelFits(model)})
	}
	return free, some, nil
}

// cardsOfModel are the cards of the pool's driver and model, as the pool would
// have them.
func cardsOfModel(ctx context.Context, opts inventory.Options, p pools.ManagedPool, published []resourcev1.ResourceSlice) ([]inventory.Card, error) {
	class, err := p.DeviceClass()
	if err != nil {
		return nil, err
	}
	opts.ProductAttribute = p.Attribute
	built, err := inventory.Build(ctx, class, p.Driver, published, nil, opts)
	if err != nil {
		return nil, err
	}
	return built.Cards, nil
}

// givesCards tells whether the pool asks for the cards of m, or has them.
func givesCards(c *v1alpha1.GPUPoolClass, m inventory.NodeModel) bool {
	if c.Spec.Model != m.Model {
		return false
	}
	a := c.Status.Accepted
	return c.Spec.AllNodes || slices.Contains(c.Spec.Nodes, m.Node) || a != nil && (a.AllNodes || slices.Contains(a.Nodes, m.Node))
}
