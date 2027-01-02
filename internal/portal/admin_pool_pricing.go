package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// priceBlock is the data of the "poolpricing" partial: a pool, and what its
// forms send with every write.
type priceBlock struct {
	Pool            poolAdmin
	CSRF, CSRFField string
}

// newPriceBlock is the "priceBlock" template function.
func newPriceBlock(p poolAdmin, csrf, field string) priceBlock {
	return priceBlock{Pool: p, CSRF: csrf, CSRFField: field}
}

// The price editor of the Pools page (decision 16, design 3.4): the hidden
// field action of its forms, which post to the pool's save route.
const (
	formPriceAction     = "action"
	priceAdd            = "add-price"
	priceRemove         = "remove-price"
	formPriceFrom       = "priceFrom"
	formPriceProposed   = "priceProposed"
	formPriceStart      = "priceStart"
	priceStartNow       = "now"
	priceStartDay       = "day"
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
	// OwnLevels: a price in force or planned has factors, which one added here has not.
	OwnLevels bool
	// TwoLists: the prices by the API server's clock count too, and are others.
	TwoLists bool
	// NewUnit is what an entry added now is in; "": the setting cannot be read.
	NewUnit string
	Rows    []priceRow
	// Today and Tomorrow are UTC days: an entry starts on a later day only,
	// unless it is the First of a pool that is not made by hand (Managed).
	Today, Tomorrow string
	Managed, First  bool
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

// removable tells whether the entry of gp dated from may still be removed: the
// controller has it frozen in neither list, so billing follows the settings.
func removable(gp *v1alpha1.GPUPool, from, now time.Time) bool {
	return from.After(now) && !slices.ContainsFunc(slices.Concat(priceLists(gp)...), func(a v1alpha1.AppliedPriceWeight) bool {
		return a.From.Time.Equal(from.Truncate(time.Second)) && controller.PriceFrozen(a, now)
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
		row.Removable = removable(o, e.From.Time, now)
		p.OwnLevels = p.OwnLevels || len(row.Factors) > 0 && (!row.Applied || row.Waits)
		p.Rows = append(p.Rows, row)
	}
	p.OwnLevels = p.OwnLevels || len(p.InForceFactors) > 0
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
		managed := s.managed(gp.Name)
		first := managed && neverPriced(gp)
		switch start := r.PostForm.Get(formPriceStart); {
		case start == "" && first:
			err = errors.New("choose when the first price starts: from now, or on a later day")
		case start == "", start == priceStartDay:
			what, err = addPrice(&next.Spec, r.PostForm, now)
		case start != priceStartNow:
			err = errors.New("a price starts now or on a later day")
		case !first:
			err = errors.New("only the first price of a pool that OpenGPUaaS manages starts at once: choose a later day")
		default:
			what, err = addFirstPrice(&next.Spec, r.PostForm, now)
		}
		if err == nil {
			err = pricesPool(r.PostForm, gp.Spec.Mode)
		}
		if err == nil && strings.TrimSpace(r.PostForm.Get(formCostPerGBHour)) == "" {
			err = s.unbilledSlices(r.Context(), gp.Name, "a cost per card-hour gives them no price: enter a cost per GB-hour too. Whole cards keep the cost per card-hour")
		}
		if err == nil && !s.confirmLevelPricesEnd(w, r, id, gp, next, now) {
			return
		}
		flash = "price-added"
	case priceRemove:
		var removed v1alpha1.PriceWeight
		var unbilled string
		if removed, err = removePrice(next, r.PostForm.Get(formRemovePriceFrom), now); err == nil {
			unbilled, err = s.slicesAfterRemoval(r.Context(), next, removed, now)
		}
		if err == nil && !s.confirmPriceRemoval(w, r, id, gp, next, removed, unbilled, now) {
			return
		}
		what, flash = "entry from "+priceDay(removed.From.Time)+" removed", "price-removed"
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

// neverPriced tells whether the pool never had a price: none in its settings,
// and none that the controller applied by either clock. No hour of it was ever
// priced, so a price that starts at once rewrites nothing.
func neverPriced(gp *v1alpha1.GPUPool) bool {
	return len(gp.Spec.Pricing) == 0 && len(gp.Status.AppliedPricing) == 0 && gp.Status.PricingByServerClock == nil
}

// addFirstPrice adds the entry of the form to spec, which has none, from the
// second of now. A day that the form did not propose was chosen, so it is not
// passed over. It returns the change in words.
func addFirstPrice(spec *v1alpha1.GPUPoolSpec, form url.Values, now time.Time) (string, error) {
	if day := form.Get(formPriceFrom); day != "" && day != form.Get(formPriceProposed) {
		return "", errors.New("the price would start now, but the form also has a later day: choose the later day, or leave the day as the page proposes it")
	}
	price, costs, err := formCosts(form)
	if err != nil {
		return "", err
	}
	price.From = metav1.NewTime(now.Truncate(time.Second))
	spec.Pricing = []v1alpha1.PriceWeight{price}
	return "from " + priceDay(price.From.Time) + ", " + costs, nil
}

// pricesPool refuses an entry of the form that gives the least that a pool of
// the mode holds no price: from its start on what runs in it, or gets its device
// later, would not be billed, and a managed pool would be closed.
func pricesPool(form url.Values, mode v1alpha1.PoolMode) error {
	price, _, err := formCosts(form)
	if err != nil {
		return err
	}
	if billing.NewTariff([]v1alpha1.AppliedPriceWeight{{PriceWeight: price}}).Priced(pools.LeastHolding(mode), "", time.Now()).Now {
		return nil
	}
	return errors.New("this pool gives slices, which have no price by the card-hour: enter a cost per GB-hour, or 0 for free use")
}

// formCosts is the entry of the form without its start, with at least one cost
// of the CRD's pattern, and its costs in words.
func formCosts(form url.Values) (v1alpha1.PriceWeight, string, error) {
	price := v1alpha1.PriceWeight{CostPerGBHour: strings.TrimSpace(form.Get(formCostPerGBHour)), CostPerCardHour: strings.TrimSpace(form.Get(formCostPerCardHour))}
	if price.CostPerGBHour == "" && price.CostPerCardHour == "" {
		return price, "", errors.New("an entry needs a cost per GB-hour, a cost per card-hour or both")
	}
	var parts []string
	for _, c := range []struct{ value, unit string }{{price.CostPerGBHour, "GB-hour"}, {price.CostPerCardHour, "card-hour"}} {
		if c.value == "" {
			continue
		}
		if _, err := billing.ParseWeight(c.value); err != nil {
			return price, "", errors.New("a cost is a number with at most 9 digits and 6 decimals, without sign, exponent or unit")
		}
		parts = append(parts, c.value+" per "+c.unit)
	}
	return price, strings.Join(parts, ", "), nil
}

// addPrice adds the entry of the form to spec: from midnight UTC of a day
// after now's (O17). It returns the change in words.
func addPrice(spec *v1alpha1.GPUPoolSpec, form url.Values, now time.Time) (string, error) {
	day, err := time.Parse(time.DateOnly, form.Get(formPriceFrom))
	if err != nil {
		return "", errors.New("the start of an entry is a day, written YYYY-MM-DD")
	}
	if !day.After(now) {
		return "", fmt.Errorf("an entry starts at 00:00 UTC of a later day than today (%s UTC), so that hours already counted keep the weight they had",
			now.Format(time.DateOnly))
	}
	price, costs, err := formCosts(form)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(spec.Pricing, func(p v1alpha1.PriceWeight) bool { return p.From.Time.Equal(day) }) {
		return "", errors.New("the pool has an entry from that day already: remove it first, or choose another day")
	}
	if len(spec.Pricing) >= maxPriceEntries {
		return "", fmt.Errorf("a pool holds at most %d entries: remove one that is not yet effective first", maxPriceEntries)
	}
	price.From = metav1.NewTime(day)
	spec.Pricing = append(spec.Pricing, price)
	slices.SortStableFunc(spec.Pricing, func(a, b v1alpha1.PriceWeight) int { return a.From.Compare(b.From.Time) })
	return "from " + day.Format(time.DateOnly) + ", " + costs, nil
}

// removePrice removes the entry dated v (RFC 3339) from gp's spec, only when
// it is not effective yet (O17): an applied entry prices hours already
// counted. It returns the entry.
func removePrice(gp *v1alpha1.GPUPool, v string, now time.Time) (removed v1alpha1.PriceWeight, err error) {
	from, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return removed, errors.New("the form names no entry to remove: reload the page")
	}
	i := slices.IndexFunc(gp.Spec.Pricing, func(p v1alpha1.PriceWeight) bool { return p.From.Time.Equal(from) })
	if i < 0 {
		return removed, errors.New("the pool has no entry from that time: reload the page")
	}
	if !removable(gp, from, now) {
		return removed, fmt.Errorf("the entry from %s is already applied: only an entry that is not yet effective can be removed. "+
			"To change the weight, add a new entry with a later date", priceDay(from))
	}
	removed = gp.Spec.Pricing[i]
	gp.Spec.Pricing = slices.Delete(gp.Spec.Pricing, i, i+1)
	return removed, nil
}

// confirmLevelPricesEnd is confirmChange for the price of the form, which next has
// and gp has not: a price added on the page has no factors, so where the price
// before it has some, service levels lose a price of their own, and can pay more.
func (s *Server) confirmLevelPricesEnd(w http.ResponseWriter, r *http.Request, id auth.Identity, gp, next *v1alpha1.GPUPool, now time.Time) bool {
	if neverPriced(gp) {
		return true // it ends no price
	}
	from, _ := time.Parse(time.DateOnly, r.PostForm.Get(formPriceFrom)) // parsed by addPrice
	params, err := s.readParams(r.Context())
	unit := siteUnitOf(params, err)
	levels, _ := teams.ParseLevels(params[teams.ParamLevels]) // nil when they cannot be read: every level counts, and the page says so
	before := unit.applied(gp, now)
	own := ownLevelPrices(before, levels, from)
	if len(own) == 0 {
		return true
	}
	return s.confirmChange(w, r, id, change{
		title: "Add the price from " + dateInWords(from) + " to pool " + plainPoolTitle(s.catalog(r.Context()), gp.Name) + "?", verb: "Add the price",
		back: routeAdminPools + "#pricing-" + gp.Name, facts: true, seen: ConfirmedPool{Name: gp.Name, UID: gp.UID, Generation: gp.Generation},
		undo: "It can be undone until that day begins: remove this price. After that, this page cannot give service levels a price of their own.",
		effects: []string{
			"Service levels with a price of their own before it: " + strings.Join(own, ", ") + ". This price has none: it is the same for every service level.",
			"Price without it on that day: " + pricesOf(before, levels).at(from) + ".",
			"Price from that day on: " + pricesOf(unit.applied(next, now), levels).at(from) + "." + beforeDiscount,
		},
	})
}

// ownLevelPrices are the service levels, of levels when they are known, to which
// a price of gp that counts at the instant at gives another price, by either clock.
func ownLevelPrices(gp *v1alpha1.GPUPool, levels teams.Levels, at time.Time) []string {
	var out []string
	for _, list := range priceLists(gp) {
		for _, known := range []bool{false, true} { // while a currency is not known, the price before counts too
			a := priceIn(list, at, known)
			if a == nil {
				continue
			}
			for _, f := range a.LevelFactors {
				if factor, err := billing.ParseFactor(f.Factor); (err != nil || factor.String() != "1") && (levels == nil || slices.Contains(levels, f.Level)) {
					out = append(out, f.Level)
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// slicesAfterRemoval looks at the slices that run when a price is removed, which
// leaves next. While the price that would go on is planned and gives them none, the
// removal is refused: that one can be removed first. One in force stays, and gives
// them none today either, so then, as when no price is left, line says it. A price
// that ends one in force must be removable: a typing error in it is billed.
func (s *Server) slicesAfterRemoval(ctx context.Context, next *v1alpha1.GPUPool, removed v1alpha1.PriceWeight, now time.Time) (line string, err error) {
	if removed.CostPerGBHour == "" {
		return "", nil // it gave slices no price
	}
	from, applied := removed.From.Time, siteUnitOf(s.readParams(ctx)).applied(next, now)
	if a := withoutGBPriceAt(applied, from); a != nil && removable(next, a.From.Time, now) {
		day := dateInWords(a.EffectiveFrom.Time)
		return "", s.unbilledSlices(ctx, next.Name, "the price from "+day+" has no cost per GB-hour, so it gives them none. This price ends that: remove the price from "+day+" first, then this one")
	}
	if p := billing.PoolTariff(applied).Priced(pools.LeastHolding(v1alpha1.PoolModeSliced), "", from); p.Now || p.Unread {
		return "", nil
	}
	if run := s.unbilledSlices(ctx, next.Name, "from "+dateInWords(from)+" on their hours have no price: they are not billed until a price with a cost per GB-hour starts."); run != nil {
		text := run.Error()
		return strings.ToUpper(text[:1]) + text[1:], nil
	}
	return "", nil
}

// confirmPriceRemoval is confirmChange for the removal of a planned price from
// gp, which leaves next: the entry, what an hour costs from its day on without
// it, what that does to a managed pool, and unbilled (slicesAfterRemoval).
func (s *Server) confirmPriceRemoval(w http.ResponseWriter, r *http.Request, id auth.Identity, gp, next *v1alpha1.GPUPool, removed v1alpha1.PriceWeight, unbilled string, now time.Time) bool {
	ctx, from := r.Context(), removed.From.Time
	title, day := plainPoolTitle(s.catalog(ctx), gp.Name), dateInWords(from)
	params, err := s.readParams(ctx)
	unit := siteUnitOf(params, err)
	levels, _ := teams.ParseLevels(params[teams.ParamLevels]) // nil when they cannot be read: the page says so
	entry := v1alpha1.AppliedPriceWeight{PriceWeight: removed}
	for _, a := range unit.applied(gp, now).Status.AppliedPricing {
		if a.From.Time.Equal(from.Truncate(time.Second)) {
			entry = a
		}
	}
	c := change{title: "Remove the price from " + day + " of pool " + title + "?", verb: "Remove the price", back: routeAdminPools + "#pricing-" + gp.Name,
		facts: true, seen: ConfirmedPool{Name: gp.Name, UID: gp.UID, Generation: gp.Generation},
		undo: "It can be planned again until its day begins: add a price for the same day.",
		effects: []string{
			"This price, which starts on " + day + ", leaves the settings: " + allInWords(&entry, removed.CostPerGBHour, removed.CostPerCardHour) + ".",
			"The controller decides by its own clock when it applies this: a price that has started by its clock stays, and is billed. The prices of the pool on Pools and cards then still count it.",
			"Price from then on: " + pricesOf(unit.applied(next, now), levels).at(from) + "." + beforeDiscount,
		}}
	if unbilled != "" {
		c.effects = append(c.effects, unbilled)
	}
	switch slicesOnly := !next.Spec.IsWholeCard(); {
	case !slicesOnly && removed.CostPerGBHour == "" && s.unbilledSlices(ctx, gp.Name, "") != nil: // the form refuses it then
		c.undo = "It can be planned again until its day begins, but only with a cost per GB-hour too while slices run in this pool."
	case slicesOnly && removed.CostPerGBHour == "":
		c.undo = "It cannot be planned again on this page: it gives slices no price."
	case slicesOnly && removed.CostPerCardHour != "":
		c.undo += " Its cost per card-hour is not set on this page while the pool gives slices."
	}
	if !from.Equal(from.Truncate(24 * time.Hour)) {
		c.undo = "It cannot be planned again on this page for the same time: a price added here starts at 00:00 UTC of a later day."
	}
	if len(removed.LevelFactors) > 0 {
		c.undo += " The prices of service levels are not set on this page."
	}
	if s.managed(gp.Name) {
		c.effects = append(c.effects, s.closedByRemoval(ctx, title, gp, next, unit, now)...)
	}
	return s.confirmChange(w, r, id, c)
}

// closedByRemoval says what the removal of a price does to a managed pool.
func (s *Server) closedByRemoval(ctx context.Context, title string, gp, next *v1alpha1.GPUPool, unit siteUnit, now time.Time) []string {
	if !next.Spec.SwitchedOn(true) {
		return []string{"Pool " + title + " is not switched on. Nobody can reserve in it before and after this."}
	}
	f, err := s.readOpeningFacts(ctx, gp.Name)
	if err != nil {
		s.log.Error("reading what keeps a pool open failed", "pool", gp.Name, "error", err)
		return []string{"Whether pool " + title + " opens or closes by this cannot be read now."}
	}
	if _, closes := openedOrClosedBySave(title, poolAccess{gp, f.teams.objs}, poolAccess{next, f.teams.objs}, f.class, f.levels.levels, unit, now); len(closes) > 0 {
		return closes
	}
	return []string{"Pool " + title + " does not close by this."}
}
