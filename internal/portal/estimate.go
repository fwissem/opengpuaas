package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The cost before the user confirms (docs/architecture.md, decision 127): on a
// pool with a price in a currency a request, or days added, is written only
// after a page that says what it costs. The figures are the bill's own
// (billing.Estimate); the user sees what the namespace's team pays, never a
// percent, a factor or the list price.

const (
	// fieldSeen names the estimate the user confirms (seenCost).
	fieldSeen = "seen"
	// fieldAdd names the reservation of My reservations whose Add days
	// proposes the days of the query (addedCost).
	fieldAdd = "add"
	// seenFor is how long a page of a cost may be confirmed.
	seenFor = time.Hour

	costUnknown = "The cost cannot be shown now. You can still reserve."
	costGone    = "This pool has no price now, so no cost can be shown."
	costChanged = "Look at it again: something changed, or the page is more than an hour old."

	// originUnknown is a costQuestion.unknown, for the log.
	originUnknown = "where the durations count from is not known"
)

// costQuestion is what a write asks the user to confirm the cost of.
type costQuestion struct {
	title, verb, back, active string
	pool                      string
	// what is held, in words ("20 GB slice in Training"), and as a
	// reservation, whose spec alone is read.
	what string
	ga   *v1alpha1.GPUReservation
	// start is when the time priced begins, zero: after from now; length how
	// long it is.
	start         time.Time
	after, length time.Duration
	// atMost: the time runs while the request waits, so less may be held, and
	// what is gone is not.
	atMost bool
	// lifetime: a Lifetime is asked for, which has no end once approved.
	lifetime bool
	// later: the time priced may begin or end later than said here, so a
	// price that starts after it may count too.
	later bool
	// unknown says why the time priced or the memory billed is not known, ""
	// when they are.
	unknown string
	// recorded: the bill of these whole cards has its record, or will have at
	// once, whose memory counts and not the pool's now.
	recorded bool
	// payer is who pays: the team, its level and the GPUTeams. Without a team
	// the level is not known either.
	payer func(context.Context) (payer, error)
	// inputs are what the user chose: other ones are confirmed again.
	inputs []string
}

var errLevelUnknown = errors.New("the namespace's team or service level is not known")

type payer struct {
	team, level string
	gpuTeams    []v1alpha1.GPUTeam
}

// confirmCost returns true when the write may go on: nothing in it has a
// price in a currency, or the user confirmed this very cost of this very
// choice. Otherwise it shows the page of the cost and returns false. The
// form's fields are not trusted: seen is only compared, and everything it
// stands for is read and computed again.
func (s *Server) confirmCost(w http.ResponseWriter, r *http.Request, id auth.Identity, q costQuestion) bool {
	seen := r.PostForm.Get(fieldSeen)
	read := func(ctx context.Context, at time.Time) (lines []string, is string) {
		if lines = s.costLines(ctx, q, at); lines == nil && seen != "" {
			lines = []string{costGone}
		}
		return lines, seenCost(at, slices.Concat(lines, q.inputs))
	}
	// Computed again from the time of the page: only a price, a discount or a
	// choice that changed makes it another cost, not the time spent reading.
	now := s.now()
	if at, ok := seenAt(seen, now); ok && r.PostForm.Get(fieldConfirm) == confirmYes {
		if _, is := read(r.Context(), at); is == seen {
			return true
		}
	}
	lines, is := read(r.Context(), now)
	if lines == nil {
		return true
	}
	if seen != "" {
		lines = append([]string{costChanged}, lines...)
	}
	s.showChange(w, r, id, change{title: q.title, verb: q.verb, effects: lines, back: q.back, active: q.active, seen: is})
	return false
}

// seenCost names an estimate made at the instant at. It keeps nothing secret
// and proves nothing: who makes one by hand skips only their own page.
func seenCost(at time.Time, parts []string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strconv.Itoa(len(p)) + ":" + p))
	}
	return strconv.FormatInt(at.Unix(), 10) + "." + hex.EncodeToString(h.Sum(nil))
}

// seenAt is the instant of the estimate named seen; false when it is none or
// too old to confirm at now.
func seenAt(seen string, now time.Time) (time.Time, bool) {
	secs, _, ok := strings.Cut(seen, ".")
	n, err := strconv.ParseInt(secs, 10, 64)
	if !ok || err != nil || n > now.Unix() || n < now.Add(-seenFor).Unix() {
		return time.Time{}, false
	}
	return time.Unix(n, 0).UTC(), true
}

// costLines say what q costs, as known at the instant at. None: the pool has
// no price in a currency for any of that time. What cannot be read is said
// so: never the full price for the team's, never 0 for unknown.
func (s *Server) costLines(ctx context.Context, q costQuestion, at time.Time) []string {
	unknown := func(why string, err error) []string {
		s.log.Warn("the cost of a request is not shown", "pool", q.pool, "why", why, "error", err)
		return []string{costUnknown}
	}
	var pool v1alpha1.GPUPool
	if err := s.kube.Get(ctx, client.ObjectKey{Name: q.pool}, &pool); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return unknown("the pool cannot be read", err)
	}
	if len(pool.Status.AppliedPricing) == 0 && pool.Status.PricingByServerClock == nil {
		return nil
	}
	var held billing.Holding
	noMemory, memoryErr := "", error(nil) // why the memory billed is not known
	if q.recorded && s.billing != nil {
		rec, found, err := s.billing.Get(ctx, q.ga.UID)
		if held.Memory = rec.Memory; err != nil || !found {
			noMemory, memoryErr = "the memory billed for the cards is not known", err
		}
	} else {
		memory, ok := quota.MemoryOf(q.ga, pool.Status.CardMemory)
		if held.Memory = memory.Value(); !ok {
			noMemory = "the memory of the pool's cards is not known"
		}
	}
	if noMemory != "" {
		held.Memory = 1 << 30 // any: only whether there is a price is asked
	}
	if n, whole := q.ga.Spec.WholeCards(); whole {
		held.Cards = int32(n) //nolint:gosec // G115: at most MaxWholeCards
	}
	from := q.start
	if from.IsZero() {
		from = at.Add(q.after)
	}
	to := from.Add(q.length)
	if (q.atMost || q.unknown != "") && from.Before(at) {
		from = at
	}
	tariff := billing.PoolTariff(&pool)
	p, payerErr := q.payer(ctx)
	// Which of the prices by two clocks counts, so whether it is in a currency,
	// can depend on the level: one not known may be any.
	levels := []string{p.level}
	if p.team == "" {
		levels = tariff.Levels()
	}
	pricedUntil := func(end time.Time) bool {
		return slices.ContainsFunc(levels, func(level string) bool {
			return len(currencies(tariff.Estimate(held, billing.Attrs{Level: level}, from, end).Costs)) > 0
		})
	}
	// However late the last price starts, it can apply to hours without an end.
	priced, longest := pricedUntil(to), tariff.LastChange(from, billing.Attrs{}).Add(time.Second)
	known := to // a price after it does not count, or is said to be left out
	switch {
	case q.lifetime || !priced && (q.later || q.unknown != ""):
		known = longest
	case !priced:
		known = to.Add(s.cfg.ExpiryGrace) // it is held, and billed, until its deletion
	}
	switch {
	case tariff.UnreadWithin(held, from, known):
		return unknown("the currency of the price is not known yet", nil)
	case !priced && !pricedUntil(known):
		return nil
	case noMemory != "":
		return unknown(noMemory, memoryErr)
	case q.unknown != "":
		return unknown(q.unknown, nil)
	case !priced:
		return unknown("a price starts later, when the GPU may still be held", nil)
	case payerErr != nil:
		return unknown("the namespace's team cannot be read", payerErr)
	}
	gts := slices.DeleteFunc(slices.Clone(p.gpuTeams), func(gt v1alpha1.GPUTeam) bool { return gt.Spec.Team != p.team })
	if err := tariff.SetTeam(p.team, gts); err != nil {
		return unknown("the team's discount is not known", err)
	}
	attrs := billing.Attrs{Team: p.team, Level: p.level, Kind: v1alpha1.KindTimed}
	e := tariff.Estimate(held, attrs, from, to)
	what := q.what + ". This is an estimate"
	late := time.Duration(0) // how much later the time can start when it is confirmed
	if q.start.IsZero() {
		late = seenFor
		what += " for a GPU held from " + at.UTC().Format("2 Jan 2006 15:04 UTC")
	}
	what += ": the cost counts the hours you hold the GPU."
	if q.atMost {
		what += " Waiting is free."
	}
	// turns: an hour of this GPU costs something else later in the period. Not
	// At, which also gives the dates that change nothing for it; a price after
	// hours without one is a later one too, and one whose currency is not known.
	// Only zeros in the period: nothing changes, whatever their currency.
	turns := func(from, to time.Time) bool {
		e := tariff.Estimate(held, attrs, from, to)
		paid := slices.ContainsFunc(slices.Collect(maps.Values(e.Amounts)), func(a *big.Rat) bool { return a.Sign() > 0 })
		return paid && (len(e.Changes) > 0 || e.Unpriced > 0) || tariff.UnreadWithin(held, from, to)
	}
	if q.later && !q.lifetime && turns(from, tariff.LastChange(from, attrs).Add(time.Second)) {
		what += " If you wait for the GPU, a later price may apply."
	}
	if late > 0 && !q.lifetime && turns(from, to.Add(late+time.Second)) {
		if costWords(e.Costs, "") == "No cost" {
			what += " If you confirm later, you may be charged."
		} else {
			what += " If you confirm later, a later price may apply."
		}
	}
	after := ""
	if grace := s.cfg.ExpiryGrace; grace > 0 {
		after = " After the end date the GPU still counts until you release it, normally for up to " + daysText(grace) + "."
		// A second earlier: a price that starts at the end is one too.
		if turns(to.Add(-time.Second), to.Add(grace+late)) {
			after += " A later price may apply then."
		}
	}
	perDay := tariff.Day(held, attrs, at)
	first := periodCost(e, q.length, sameCosts(perDay, tariff.Day(held, attrs, from)))
	if !q.lifetime {
		return []string{first, what + after}
	}
	_, next := tariff.At(at, attrs)
	var changes []time.Time
	endless := ""
	if len(currencies(perDay)) > 0 {
		first = costWords(perDay, "About ") + " a day, at today's price. No end date."
		changes = tariff.Estimate(held, attrs, at, tariff.LastChange(at, attrs).Add(time.Second)).Changes
	} else {
		first = periodCost(e, q.length, false)
		endless = " Once approved, it has no end date, and every day you hold the GPU counts."
	}
	switch {
	case len(changes) > 0 && changes[0].Equal(next): // a date only when it is the next one
		first += " The price changes on " + changeDays(changes[:1]) + "."
	case turns(at, tariff.LastChange(at, attrs).Add(time.Second)):
		first += " A later price may apply."
	}
	return []string{first, what, "Until an administrator approves, it ends after " + daysText(q.length) + " like any reservation." + after + endless}
}

// sameCosts tells whether a and b are the same amounts.
func sameCosts(a, b billing.Costs) bool {
	return maps.EqualFunc(a.Amounts, b.Amounts, func(x, y *big.Rat) bool { return x.Cmp(y) == 0 })
}

// periodCost says what length costs by e; today: it starts at the price of
// now, not at one planned for later. Never "at most": confirmed later, the
// time starts later, and more of it may be at a higher price.
func periodCost(e billing.Estimate, length time.Duration, today bool) string {
	s := costWords(e.Costs, "About ") + " for " + daysText(length)
	_, units := e.Amounts[""]
	if e.Unpriced == 0 && !units {
		if today {
			s += ", at today's price"
		} else {
			s += ", at the price planned for then"
		}
	}
	s += "."
	if e.Unpriced > 0 {
		s += " Time without a price yet (" + daysText(max(e.Unpriced.Truncate(time.Minute), time.Minute)) + ") is not counted."
	}
	if units {
		s += " Hours counted in cost units are not in this amount."
	}
	if len(e.Changes) > 0 {
		s += " The price changes on " + changeDays(e.Changes) + ", and this is counted."
	}
	return s
}

// currencies are those of c, in order; cost units are none.
func currencies(c billing.Costs) []string {
	var out []string
	for cur := range c.Amounts {
		if cur != "" {
			out = append(out, cur)
		}
	}
	slices.Sort(out)
	return out
}

// costWords are the amounts of c, one by currency and never added, after
// about. A free part is left out beside another; an amount that rounds to
// nothing is not said to be nothing.
func costWords(c billing.Costs, about string) string {
	cent := big.NewRat(1, 100)
	list := slices.DeleteFunc(currencies(c), func(cur string) bool { return c.Amounts[cur].Sign() == 0 })
	switch {
	case len(list) == 0:
		return "No cost"
	case len(list) == 1 && c.Amounts[list[0]].Cmp(cent) < 0:
		return "Less than 0.01 " + list[0]
	}
	words := make([]string, 0, len(list))
	for _, cur := range list {
		if a := c.Amounts[cur]; a.Cmp(cent) < 0 {
			words = append(words, "less than 0.01 "+cur)
		} else {
			words = append(words, billing.Cents(a)+" "+cur)
		}
	}
	return about + strings.Join(words, " and ")
}

// changeDays are the days of the instants at, in UTC, which they say: the
// rest of the page is in the time zone of the browser.
func changeDays(at []time.Time) string {
	days := make([]string, 0, len(at))
	for _, t := range at {
		days = append(days, t.UTC().Format("2 Jan 2006 UTC"))
	}
	return strings.Join(slices.Compact(days), ", ")
}

// payerOf reads who pays the hours of ns now.
func (s *Server) payerOf(ctx context.Context, ns string, lv nsLevel) (payer, error) {
	data, err := s.readParams(ctx)
	keys, err := s.keysOf(data, err)
	if err != nil {
		return payer{}, err
	}
	var obj corev1.Namespace
	if err := s.kube.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
		return payer{}, err
	}
	team := keys.TeamOf(obj.Labels)
	if team == "" || !lv.judged {
		return payer{}, errLevelUnknown
	}
	gts, err := s.gpuTeams(ctx)
	return payer{team: team, level: lv.name, gpuTeams: gts}, err
}

// requestCost asks to confirm what the request ga costs: held are its words.
// Whether it will wait is not known here, whatever is free: an older request, a
// planned maintenance or a node may hold it back.
func requestCost(in assignInput, p *assignPage, facts *teamFacts, ga *v1alpha1.GPUReservation, held string) costQuestion {
	form := url.Values{fieldNamespace: {in.namespace}, fieldPool: {p.Pool}}
	for k, v := range map[string]string{fieldPick: in.pick, fieldSize: in.size, fieldCards: in.cards, fieldDays: in.days, fieldDuration: in.duration, fieldName: in.name} {
		if v != "" {
			form.Set(k, v)
		}
	}
	if in.lifetime {
		form.Set(fieldLifetime, confirmYes)
	}
	if in.openshiftAI {
		form.Set(fieldOpenShiftAI, confirmYes)
	}
	q := costQuestion{
		title: "Reserve this GPU?", verb: "Reserve", back: routeAssign + "?" + form.Encode(), active: "assign",
		pool: p.Pool, what: held + " in " + p.PoolTitle, ga: ga, length: ga.Spec.Duration.Duration,
		atMost: p.from == reservation.DurationFromCreation, lifetime: in.lifetime,
		later: p.from == reservation.DurationFromReserved,
		payer: func(context.Context) (payer, error) {
			if !p.judged {
				return payer{}, errLevelUnknown
			}
			return payer{team: p.team, level: p.level, gpuTeams: facts.gpuTeams}, nil
		},
		inputs: []string{form.Encode()},
	}
	if p.from == "" {
		q.unknown = originUnknown
	}
	return q
}

// addedCost asks to confirm what days more of ga cost: the time added only,
// from its end to the new one, which is more than those days when that end came
// earlier than the duration says (a maintenance, cancelled since, or time given
// up in a managed pool). While it waits for its first GPU, that end is
// right only when the time runs from the creation; else the days come after a
// whole duration that has not begun. Once held, its end never moves.
func (s *Server) addedCost(ctx context.Context, f assignmentFlow, ga *v1alpha1.GPUReservation, lv nsLevel, days int) costQuestion {
	size := ga.Spec.SliceSize()
	what := gb(size) + " slice"
	n, whole := ga.Spec.WholeCards()
	if whole {
		what = cardsWords(int(n))
	}
	added := time.Duration(days) * day
	waits, held := ga.Status.Device == "", ga.Status.Device != "" || everHeld(&ga.Status)
	q := costQuestion{
		title: "Add " + daysText(added) + "?", verb: "Add days", back: f.back, active: f.active,
		pool: ga.Spec.Pool, what: what + " in " + poolTitle(s.catalog(ctx), ga.Spec.Pool), ga: ga,
		start: reservation.DurationAnchor(ga).Add(ga.Spec.Duration.Duration), length: added,
		atMost: waits, recorded: whole && held,
		payer: func(ctx context.Context) (payer, error) {
			if ga.Status.Phase == "" {
				return payer{}, errors.New("the controller has not judged the reservation yet: its pool may be closed to the team")
			}
			return s.payerOf(ctx, ga.Namespace, lv)
		},
		inputs: []string{string(ga.UID), strconv.FormatInt(ga.Generation, 10), strconv.Itoa(days)},
	}
	// Cancel leads back to the form with the days typed.
	page, anchor, _ := strings.Cut(f.back, "#")
	q.back = page + "?" + url.Values{fieldAdd: {anchor}, fieldDays: {strconv.Itoa(days)}}.Encode() + "#" + anchor
	if end := ga.Status.ExpiresAt; end != nil && end.Time.Before(q.start) {
		newEnd := q.start.Add(added)
		q.start, q.length = end.Time, newEnd.Sub(end.Time)
	}
	switch {
	case held || lv.from == reservation.DurationFromCreation:
		if q.length != added {
			q.what += ", from " + changeDays([]time.Time{q.start}) + " to " + changeDays([]time.Time{q.start.Add(q.length)})
		}
	case lv.from == reservation.DurationFromReserved:
		q.start, q.after, q.length = time.Time{}, ga.Spec.Duration.Duration, added
		q.atMost, q.later = false, true
	default:
		q.unknown = originUnknown
	}
	return q
}

// proposeDays puts the days a cancelled Add days had typed back in its form,
// when they are among those it offers.
func (v *NamespaceView) proposeDays(query url.Values) {
	n, err := parseDays(query.Get(fieldDays), 0)
	for i := range v.Assignments {
		if a := &v.Assignments[i]; err == nil && a.Anchor == query.Get(fieldAdd) && a.ExtendMin <= n && n <= a.ExtendMax {
			a.ExtendDefault = n
		}
	}
}
