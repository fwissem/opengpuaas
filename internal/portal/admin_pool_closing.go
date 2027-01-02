package portal

import (
	"context"
	"errors"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// poolAccess is what a save can change about a managed pool being open: its
// settings, and the teams.
type poolAccess struct {
	settings *v1alpha1.GPUPool
	teams    []v1alpha1.GPUTeam
}

// siteUnit is the currency of the installation, which a new price gets: "" is
// cost units; not known: the setting cannot be read.
type siteUnit struct {
	currency string
	known    bool
}

// siteUnitOf is the currency in the policy parameters, read with err.
func siteUnitOf(params map[string]string, err error) siteUnit {
	currency, bad := billing.ParseCurrency(params[billing.ParamCurrency])
	return siteUnit{currency, err == nil && bad == nil}
}

// applied is gp once the controller has applied the prices of its settings.
func (u siteUnit) applied(gp *v1alpha1.GPUPool, now time.Time) *v1alpha1.GPUPool {
	return controller.WithPricesApplied(gp, now, u.currency, u.known)
}

// withFactorsOf is a copy of gp whose applied prices have the factors of levels
// only: one of another level is nobody's price.
func withFactorsOf(gp *v1alpha1.GPUPool, levels teams.Levels) *v1alpha1.GPUPool {
	out := gp.DeepCopy()
	for _, list := range priceLists(out) {
		for i := range list {
			list[i].LevelFactors = slices.DeleteFunc(list[i].LevelFactors, func(f v1alpha1.LevelFactor) bool { return !slices.Contains(levels, f.Level) })
		}
	}
	return out
}

// onceApplied is when a price that the controller applies at now is in force:
// it starts a second after the one before at the earliest.
func onceApplied(now time.Time) time.Time { return now.Truncate(time.Second).Add(time.Second) }

// priceDays are the dates after now on which a price of the pools, as applied,
// starts by either clock, each once.
func priceDays(now time.Time, applied ...*v1alpha1.GPUPool) []time.Time {
	var days []time.Time
	for _, gp := range applied {
		for _, list := range priceLists(gp) {
			for _, a := range list {
				if a.EffectiveFrom.After(onceApplied(now)) {
					days = append(days, a.EffectiveFrom.Time)
				}
			}
		}
	}
	slices.SortFunc(days, time.Time.Compare)
	return slices.CompactFunc(days, time.Time.Equal)
}

// poolMoment is why a pool is closed from a moment on: now, or a day of
// priceDays.
type poolMoment struct {
	day   time.Time // zero: now
	why   []string
	price billing.Priced
	mode  v1alpha1.PoolMode
}

// overTime judges a now, once the controller has applied its prices, and on
// each of days. Of what opens a pool only the prices change by a date.
func (a poolAccess) overTime(class pools.ClassState, levels teams.Levels, unit siteUnit, now time.Time, days []time.Time) []poolMoment {
	applied := unit.applied(a.settings, now)
	why, price := pools.PoolClosed(a.settings, a.teams, class, levels, now)
	out := []poolMoment{{time.Time{}, why, price, a.settings.Spec.Mode}}
	for i, c := range pools.PoolClosedAt(applied, a.teams, class, levels, append([]time.Time{onceApplied(now)}, days...)...) {
		m := poolMoment{why: c.Why, price: c.Price, mode: a.settings.Spec.Mode}
		if i > 0 {
			m.day = days[i-1]
		}
		out = append(out, m)
	}
	return out
}

// closes says that pool, open just before or not, is closed at m for reasons
// that it had not until then, and what that means.
func (m poolMoment) closes(pool string, open bool, reasons []string) string {
	line := pool + " closes"
	if !open {
		line = pool + " stays closed"
	}
	if !m.day.IsZero() {
		line += " on " + dateInWords(m.day)
	}
	line += ": " + pools.ClosedText(reasons, m.price) + " What runs goes on."
	if slices.ContainsFunc(reasons, noPriceYet) {
		if m.mode == v1alpha1.PoolModeWholeCard {
			line += " Hours without a price are not billed."
		} else {
			line += " The hours of slices without a price are not billed."
		}
	}
	return line + " No new reservation and no renewal while it is closed."
}

// dateInWords is a date in UTC, as pools.PriceStartText says it.
func dateInWords(at time.Time) string { return at.UTC().Format("2 Jan 2006, 15:04") + " UTC" }

// noPriceYet tells the two reasons by which an hour has no price: no price is in force, and
// the currency of the one in force is not known.
func noPriceYet(reason string) bool {
	return reason == v1alpha1.ReasonNoPriceInForce || reason == v1alpha1.ReasonCurrencyUnread
}

// newReasons are those of now that were not there before. A price whose currency
// is not known yet counts by itself once it is: none is less than that, so it is
// new, but not the other way round.
func newReasons(before, now []string) []string {
	var out []string
	for _, r := range now {
		if !slices.Contains(before, r) && (r != v1alpha1.ReasonCurrencyUnread || !slices.Contains(before, v1alpha1.ReasonNoPriceInForce)) {
			out = append(out, r)
		}
	}
	return out
}

// openedOrClosedBySave says what the save does to a managed pool that is
// switched on, now and on every day on which a price starts, with the settings
// as they are and as they will be. It compares the reasons to be closed, not
// only open and closed: what else keeps the pool closed, as cards being
// prepared, passes by itself. closes has a line of the confirmation for each
// moment at which a reason comes. opens: the pool is closed now, and at some
// moment a reason goes and none comes. class, levels and unit are what the save leaves as they are.
func openedOrClosedBySave(title string, before, next poolAccess, class pools.ClassState, levels teams.Levels, unit siteUnit, now time.Time) (opens bool, closes []string) {
	days := priceDays(now, unit.applied(before.settings, now), unit.applied(next.settings, now))
	was, will := before.overTime(class, levels, unit, now, days), next.overTime(class, levels, unit, now, days)
	if class.Removed || slices.Contains(will[0].why, v1alpha1.ReasonPoolDisabled) {
		return false, nil
	}
	var said []string
	open := len(was[0].why) == 0
	closed := !open
	for i, m := range will {
		come := newReasons(was[i].why, m.why)
		if closed && len(come) == 0 && len(newReasons(m.why, was[i].why)) > 0 {
			opens = true
		}
		if fresh := newReasons(said, come); len(fresh) > 0 {
			closes = append(closes, m.closes("Pool "+title, open, fresh))
		}
		said, open = come, len(m.why) == 0
	}
	return opens, closes
}

// closesLater has a line for each later moment at which a pool, which is what
// "It" stands for, gets another reason to be closed: it does not only open.
func (a poolAccess) closesLater(class pools.ClassState, levels teams.Levels, unit siteUnit, now time.Time) []string {
	var out []string
	moments := a.overTime(class, levels, unit, now, priceDays(now, unit.applied(a.settings, now)))
	for i, m := range moments[1:] {
		if come := newReasons(moments[i].why, m.why); len(come) > 0 {
			out = append(out, m.closes("It", len(moments[i].why) == 0, come))
		}
	}
	return out
}

// slicesUnpriced has a line for each time in which gp, a pool made by hand that is
// changed from whole cards to slices, has a price for a card and none for a
// slice. Such a pool does not close by that, so nothing else says it.
func slicesUnpriced(title string, gp *v1alpha1.GPUPool, unit siteUnit, now time.Time) []string {
	applied := unit.applied(gp, now)
	bill := billing.PoolTariff(applied)
	moments := append([]time.Time{onceApplied(now)}, priceDays(now, applied)...)
	cards := bill.PricedAt(pools.LeastHolding(v1alpha1.PoolModeWholeCard), "", moments...)
	var out []string
	said := false
	for i, slice := range bill.PricedAt(pools.LeastHolding(v1alpha1.PoolModeSliced), "", moments...) {
		lost := !slice.Now && cards[i].Now
		if lost && !said {
			from, until := "now", " on"
			if i > 0 {
				from = dateInWords(moments[i])
			}
			if !slice.Changes.IsZero() {
				until = " until " + dateInWords(slice.Changes)
			}
			out = append(out, "Slices in pool "+title+" have no price from "+from+until+": their hours are not billed.")
		}
		said = lost
	}
	return out
}

// withoutGBPrice is the first price of gp, in force or planned, that has no cost
// per GB-hour, so gives slices none; nil: there is none. gp has its prices applied.
func withoutGBPrice(gp *v1alpha1.GPUPool, now time.Time) *v1alpha1.AppliedPriceWeight {
	for _, at := range append([]time.Time{onceApplied(now)}, priceDays(now, gp)...) {
		if a := withoutGBPriceAt(gp, at); a != nil {
			return a
		}
	}
	return nil
}

// withoutGBPriceAt is withoutGBPrice at one instant, by either clock.
func withoutGBPriceAt(gp *v1alpha1.GPUPool, at time.Time) *v1alpha1.AppliedPriceWeight {
	for _, list := range priceLists(gp) {
		if a := priceIn(list, at, false); a != nil && a.CostPerGBHour == "" {
			return a
		}
	}
	return nil
}

// unbilledSlices refuses a save while a reservation of the pool holds a slice, or
// is being given one, or that cannot be read. why says which price would leave it unbilled, and what to
// do: an hour that had no price never gets one later.
func (s *Server) unbilledSlices(ctx context.Context, pool, why string) error {
	var all v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &all); err != nil {
		s.log.Error("listing the reservations of a pool failed", "pool", pool, "error", err)
		return errors.New("whether slices still run in this pool cannot be read now, and " + why)
	}
	if slices.ContainsFunc(all.Items, func(a v1alpha1.GPUReservation) bool {
		_, whole := a.Spec.WholeCards()
		return a.Spec.Pool == pool && !whole && (holdsDevice(&a) ||
			a.Status.Phase == v1alpha1.PhasePending && a.Status.ClaimName != "") // its claim gets a slice whatever the mode is then
	}) {
		return errors.New("slices reserved before still run in this pool, and " + why)
	}
	return nil
}

// modeKeepsSlicesBilled refuses a change of the mode of gp while slices run and a
// price in force or planned gives them none.
func (s *Server) modeKeepsSlicesBilled(ctx context.Context, gp *v1alpha1.GPUPool) error {
	now := s.now()
	a := withoutGBPrice(siteUnitOf(s.readParams(ctx)).applied(gp, now), now)
	if a == nil {
		return nil
	}
	why := "the price from " + dateInWords(a.EffectiveFrom.Time) + " has no cost per GB-hour, so it gives them none: correct that price first. "
	if a.EffectiveFrom.After(onceApplied(now)) {
		why += "Remove it, and add it again with a cost per GB-hour too"
	} else {
		why += "It is in force, so add a price with a cost per GB-hour from a later day. The mode can be changed once that one is in force"
	}
	return s.unbilledSlices(ctx, gp.Name, why)
}

// closings are the managed pools that the change of the team's settings
// closes, one line for each. What cannot be read is said, never left out.
func (tw *teamWrite) closings(ctx context.Context) []string {
	s := tw.s
	granted := func(spec *v1alpha1.GPUTeamSpec, pool string) bool {
		return spec.Enabled && slices.ContainsFunc(spec.Pools, func(p v1alpha1.TeamPool) bool { return p.Pool == pool && p.Access == v1alpha1.PoolAccessOn })
	}
	var lost []string
	for _, pool := range s.cfg.ManagedPools {
		if granted(&tw.old, pool) && !granted(&tw.spec, pool) {
			lost = append(lost, pool)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	after := slices.Clone(tw.td.objs)
	for i := range after {
		if after[i].Name == tw.obj.Name {
			after[i].Spec = tw.spec
		}
	}
	cat := s.catalog(ctx)
	var out []string
	for _, pool := range lost {
		title := plainPoolTitle(cat, pool)
		var gp v1alpha1.GPUPool
		var levels teams.Levels
		var class pools.ClassState
		err := s.kube.Get(ctx, client.ObjectKey{Name: pool}, &gp)
		if apierrors.IsNotFound(err) {
			continue // without settings it is closed already
		}
		if err == nil {
			_, class, err = controller.PoolState(ctx, s.kube, pool)
		}
		if err == nil && needsLevels(&gp) {
			var params map[string]string
			if params, err = s.readParams(ctx); err == nil {
				levels, err = teams.ParseLevels(params[teams.ParamLevels])
			}
		}
		if err != nil {
			s.log.Error("reading what opens a pool failed", "pool", pool, "error", err)
			out = append(out, "Pool "+title+" closes if no other team has access: its settings cannot be read now. What runs goes on.")
			continue
		}
		// The save changes no price, so the currency of new ones says nothing here.
		_, closes := openedOrClosedBySave(title, poolAccess{&gp, tw.td.objs}, poolAccess{&gp, after}, class, levels, siteUnit{}, s.now())
		out = append(out, closes...)
	}
	return out
}
