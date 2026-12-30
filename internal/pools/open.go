package pools

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// OpenFacts are what a pool with a GPUPoolClass needs to give a new GPU. The
// zero value is closed.
type OpenFacts struct {
	// Removed: its class is being deleted, or gone.
	Removed bool
	// SwitchedOn: its settings say enabled: true.
	SwitchedOn bool
	// Price is that of what is asked for.
	Price billing.Priced
	// Access: the team of the request may use it; of a pool, some team may.
	Access bool
	// Ready: the operator accepted its class as it is now. That is asked for a
	// new GPU; more time asks only that its verdict can be relied on, which the
	// controller looks at by itself.
	Ready bool
}

// ClassState is what a GPUPoolClass says of its pool.
type ClassState struct{ Removed, Ready bool }

// WhyClosed is the one rule of when a managed pool gives a new GPU, more time
// or a Lifetime: every reason why it does not, the one to tell a user first;
// none: it is open.
func WhyClosed(f OpenFacts) []string {
	var why []string
	if f.Removed {
		why = append(why, v1alpha1.ReasonPoolBeingRemoved)
	}
	if !f.SwitchedOn {
		why = append(why, v1alpha1.ReasonPoolDisabled)
	}
	switch {
	case f.Price.Now:
	case f.Price.Unread:
		why = append(why, v1alpha1.ReasonCurrencyUnread)
	default:
		why = append(why, v1alpha1.ReasonNoPriceInForce)
	}
	if !f.Access {
		why = append(why, v1alpha1.PoolReasonNobodyHasAccess)
	}
	if !f.Ready {
		why = append(why, v1alpha1.PoolReasonNotReady)
	}
	return why
}

// SettingsFacts are the facts that the settings of a managed pool give for
// what h asks, at the instant at. gp nil: it has none. The caller adds the
// others.
func SettingsFacts(gp *v1alpha1.GPUPool, h billing.Holding, level string, at time.Time) OpenFacts {
	if gp == nil {
		return OpenFacts{}
	}
	return OpenFacts{SwitchedOn: gp.Spec.SwitchedOn(true), Price: billing.PoolTariff(gp).Priced(h, level, at)}
}

// LeastHolding is the least that a pool of the mode gives: 1 GiB, or one card.
func LeastHolding(mode v1alpha1.PoolMode) billing.Holding {
	h := billing.Holding{Memory: 1 << 30}
	if mode == v1alpha1.PoolModeWholeCard {
		h.Cards = 1
	}
	return h
}

// SwitchedOff tells that an administrator did not switch the pool on, whatever
// else closes it.
func (p Pool) SwitchedOff() bool {
	if p.Managed {
		return slices.Contains(p.Closed, v1alpha1.ReasonPoolDisabled)
	}
	return !p.Enabled
}

// OpenToSomeTeam tells whether any team has access to the pool.
func OpenToSomeTeam(p Pool, gts []v1alpha1.GPUTeam) bool {
	if p.Default || p.byLevel() {
		return true
	}
	return !p.noSettings && slices.ContainsFunc(gts, func(gt v1alpha1.GPUTeam) bool {
		return gt.Spec.Enabled && slices.ContainsFunc(gt.Spec.Pools, func(tp v1alpha1.TeamPool) bool {
			return tp.Pool == p.Name && tp.Access == v1alpha1.PoolAccessOn
		})
	})
}

// ClosedText says why a managed pool is closed, to an administrator: a sentence
// for each of WhyClosed's reasons.
func ClosedText(reasons []string, price billing.Priced) string {
	var out []string
	for _, r := range reasons {
		switch r {
		case v1alpha1.ReasonPoolBeingRemoved:
			out = append(out, "The pool is being removed.")
		case v1alpha1.ReasonPoolDisabled:
			out = append(out, "The pool is not switched on.")
		case v1alpha1.ReasonNoPriceInForce:
			out = append(out, "No price is in force; for free use, the price is 0."+PriceStartText(price))
		case v1alpha1.ReasonCurrencyUnread:
			out = append(out, "The currency of its price is not known yet."+PriceStartText(price))
		case v1alpha1.PoolReasonNobodyHasAccess:
			out = append(out, "No team has access.")
		case v1alpha1.PoolReasonNotReady:
			out = append(out, "Its cards are not accepted yet.")
		}
	}
	return strings.Join(out, " ")
}

// PriceStartText is when the first price starts, " " before it; "" when none is
// announced.
func PriceStartText(price billing.Priced) string {
	if price.Now || price.Changes.IsZero() {
		return ""
	}
	return fmt.Sprintf(" The first price starts on %s UTC.", price.Changes.UTC().Format("2 Jan 2006, 15:04"))
}

// PoolClosed is WhyClosed for a managed pool as a whole, with settings gp, and
// what the least it gives costs.
func PoolClosed(gp *v1alpha1.GPUPool, gts []v1alpha1.GPUTeam, class ClassState, levels teams.Levels, at time.Time) ([]string, billing.Priced) {
	c := PoolClosedAt(gp, gts, class, levels, at)[0]
	return c.Why, c.Price
}

// Closed is what PoolClosed says of one instant.
type Closed struct {
	Why   []string
	Price billing.Priced
}

// PoolClosedAt is PoolClosed at each of the instants at: only the price changes
// by a date, and its list is made once.
func PoolClosedAt(gp *v1alpha1.GPUPool, gts []v1alpha1.GPUTeam, class ClassState, levels teams.Levels, at ...time.Time) []Closed {
	p, _ := NewCatalog([]string{gp.Name}, []v1alpha1.GPUPool{*gp}, nil, CatalogOptions{Managed: []string{gp.Name}, Levels: levels}).Pool(gp.Name)
	if p.noSettings {
		gp = nil
	}
	f := OpenFacts{Removed: class.Removed, Ready: class.Ready, Access: OpenToSomeTeam(p, gts)}
	prices := make([]billing.Priced, len(at))
	if gp != nil {
		f.SwitchedOn, prices = gp.Spec.SwitchedOn(true), billing.PoolTariff(gp).PricedAt(LeastHolding(p.Mode), "", at...)
	}
	out := make([]Closed, 0, len(at))
	for _, f.Price = range prices {
		out = append(out, Closed{WhyClosed(f), f.Price})
	}
	return out
}

// closed is WhyClosed for the pool as a whole, whichever team asks (ForTeam).
func closed(gp *v1alpha1.GPUPool, mode v1alpha1.PoolMode, class ClassState, at time.Time) ([]string, billing.Priced) {
	f := SettingsFacts(gp, LeastHolding(mode), "", at)
	f.Removed, f.Ready, f.Access = class.Removed, class.Ready, true
	return WhyClosed(f), f.Price
}
