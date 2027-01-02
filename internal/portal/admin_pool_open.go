package portal

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// openingFacts are what decide, beside its settings, whether a managed pool is
// open and to whom, read for one confirmation.
type openingFacts struct {
	class  pools.ClassState
	levels levelSettings
	teams  *teamData
	unit   siteUnit
}

func (s *Server) readOpeningFacts(ctx context.Context, pool string) (openingFacts, error) {
	var f openingFacts
	var err error
	if _, f.class, err = controller.PoolState(ctx, s.kube, pool); err != nil {
		return openingFacts{}, err
	}
	params, err := s.readParams(ctx)
	f.unit = siteUnitOf(params, err)
	if f.levels = s.levelSettingsOf(params, err); f.levels.err != nil {
		return openingFacts{}, fmt.Errorf("the service levels: %w", f.levels.err)
	}
	if f.teams, err = s.readTeams(ctx); err != nil {
		return openingFacts{}, err
	}
	return f, nil
}

// confirmPoolSave is confirmChange for the save of a pool's settings, from gp
// to next: what it takes away, and of a managed pool what it opens or closes. A
// pool made by hand does not close: of it the days without a price are said.
// Opening is asked with everything it depends on, whether by the switch or by
// another setting. The switch is refused while that cannot be read; another
// setting says that it cannot be read.
func (s *Server) confirmPoolSave(w http.ResponseWriter, r *http.Request, id auth.Identity, gp, next *v1alpha1.GPUPool) bool {
	ctx, name, managed := r.Context(), gp.Name, s.managed(gp.Name)
	title := plainPoolTitle(s.catalog(ctx), name)
	c := change{title: "Change pool " + title + "?", verb: "Save", undo: undoBySettingBack, back: routeAdminPools + "#pool-" + name,
		effects: s.poolReductions(ctx, name, title, gp.Spec, next.Spec)}
	seen := ConfirmedPool{Name: name, UID: gp.UID, Generation: gp.Generation}
	if !managed && gp.Spec.IsWholeCard() && !next.Spec.IsWholeCard() {
		if lines := slicesUnpriced(title, next, siteUnitOf(s.readParams(ctx)), s.now()); len(lines) > 0 {
			c.facts, c.seen, c.effects = true, seen, append(c.effects, lines...)
		}
	}
	was, is := gp.Spec.SwitchedOn(managed), next.Spec.SwitchedOn(managed)
	switch {
	case !managed || !is:
	case !was:
		f, err := s.readOpeningFacts(ctx, name)
		if err != nil {
			s.log.Error("reading what opens a pool failed", "pool", name, "error", err)
			s.refuseUnavailable(w, r)
			return false
		}
		c = s.opening(ctx, c, seen, next, f)
	case gp.Spec.OpenToEveryTeam(managed) != next.Spec.OpenToEveryTeam(managed) || gp.Spec.Level != next.Spec.Level || gp.Spec.IsWholeCard() != next.Spec.IsWholeCard():
		f, err := s.readOpeningFacts(ctx, name)
		if err != nil {
			s.log.Error("reading what keeps a pool open failed", "pool", name, "error", err)
			c.facts, c.seen, c.effects = true, seen, append(c.effects, "Whether pool "+title+" opens or closes by this cannot be read now.")
			break
		}
		opens, closes := openedOrClosedBySave(title, poolAccess{gp, f.teams.objs}, poolAccess{next, f.teams.objs}, f.class, f.levels.levels, f.unit, s.now())
		if opens {
			c = s.opening(ctx, c, seen, next, f)
		} else if len(closes) > 0 {
			c.facts, c.seen, c.effects = true, seen, append(c.effects, closes...)
		}
	}
	return s.confirmChange(w, r, id, c)
}

// opening is c as the question whether to open the managed pool, with settings
// next and what else decides, f, before the reductions that c holds.
func (s *Server) opening(ctx context.Context, c change, seen ConfirmedPool, next *v1alpha1.GPUPool, f openingFacts) change {
	card := s.poolCards(ctx, next.Name)
	shown := next.Spec.DisplayName
	if shown == "" {
		shown = shortModelName(card)
	}
	c.title, c.verb, c.plain = "Open pool "+shown+"?", "Open the pool", len(c.effects) == 0
	c.facts, c.seen = true, seen
	c.effects = append(f.openingLines(shown, next, card, s.now()), c.effects...)
	return c
}

// openingLines say what opening a managed pool means: what users will see, who
// has access, the price, what still keeps it closed (pools.WhyClosed, nothing
// judged here), and the days on which it closes. next is as it will be saved, shown its name.
func (f openingFacts) openingLines(shown string, next *v1alpha1.GPUPool, card PoolView, now time.Time) []string {
	why, price := pools.PoolClosed(next, f.teams.objs, f.class, f.levels.levels, now)
	state := "It opens at once."
	if len(why) > 0 {
		state = "The pool stays closed for now: " + pools.ClosedText(why, price)
		if !f.class.Removed {
			state += " It opens by itself as soon as none of this is left."
		}
	}
	return append([]string{
		"Users will see: " + shown + ", " + cardsInWords(card, next.Spec.IsWholeCard()),
		"Teams with access: " + orNone(strings.Join(f.teamsIn(next), ", ")) + ". This can change later on the team pages.",
		poolPriceInWords(next, f.levels.levels, f.unit, now),
		state,
	}, poolAccess{next, f.teams.objs}.closesLater(f.class, f.levels.levels, f.unit, now)...)
}

// teamsIn are the teams with a namespace that has access to the pool, each with
// its limit. A limit of 0 is listed: it is access, but gives nothing.
func (f openingFacts) teamsIn(next *v1alpha1.GPUPool) []string {
	p, _ := pools.NewCatalog([]string{next.Name}, []v1alpha1.GPUPool{*next}, nil,
		pools.CatalogOptions{Managed: []string{next.Name}, Levels: f.levels.levels}).Pool(next.Name)
	var out []string
	for _, team := range f.teams.names {
		policy := teams.Lookup(f.teams.objs, team)
		if !policy.Enabled {
			continue
		}
		rank := teams.NoRank
		for _, ns := range f.teams.snap.Namespaces(team) {
			if f.levels.off {
				rank = pools.AnyLevel
			} else if m, ok := f.teams.snap.Of(ns); ok {
				rank = max(rank, f.levels.levels.Rank(m.Level))
			}
		}
		a := pools.ForTeam(p, policy, rank)
		if !a.Open {
			continue
		}
		limit := "no limit"
		if a.Limit != nil {
			limit = "limit " + strings.ReplaceAll(gbText(a.Limit), nbsp, " ")
		}
		out = append(out, team+" ("+limit+")")
	}
	return out
}

// poolCards is the pool in the inventory; without a model when it cannot be
// read.
func (s *Server) poolCards(ctx context.Context, name string) PoolView {
	inv, err := s.inventory.View(ctx, false)
	if err == nil {
		if i := slices.IndexFunc(inv.Pools, func(p PoolView) bool { return p.Name == name }); i >= 0 {
			return inv.Pools[i]
		}
	} else {
		s.log.Warn("inventory unavailable; the page does not say the cards of the pool", "pool", name, "error", err)
	}
	return PoolView{Name: name}
}

// shortModelName is the name a pool has without a display name: its card model
// in short, "A100 80 GB", with plain spaces, so that it can be saved as one.
func shortModelName(p PoolView) string {
	return strings.ReplaceAll(readableName(pools.Title("", p.Name, p.Model, p.cardMemory)), nbsp, " ")
}

// cardsInWords are the sizes that a pool hands out and its card model. Never
// what is free: that moves by itself.
func cardsInWords(p PoolView, wholeCard bool) string {
	if p.Problem != "" || p.Model == "" {
		return "its cards and sizes cannot be read now."
	}
	var out []string
	if wholeCard {
		out = []string{plural(p.CardCount, "whole card")}
	} else {
		for _, size := range p.Sizes {
			out = append(out, strconv.Itoa(size.Total)+" x "+strings.ReplaceAll(gbOf(size.Memory), nbsp, " "))
		}
	}
	return strings.Join(out, ", ") + " on " + shortModelName(p) + "."
}
