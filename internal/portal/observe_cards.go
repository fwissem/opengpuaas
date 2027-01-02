package portal

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

const (
	// observeCardsPerPage bounds the rows of the Cards page, and so the
	// histories it reads: one Get each.
	observeCardsPerPage = cardHistoryGetMax
	// maxCardHolders bounds the reservations whose history and events one
	// card's page reads: a card has at most seven MIG slices.
	maxCardHolders = 8
	// maxCardEvents bounds the events a card's page shows; cardEventLimit those
	// it reads of one reservation, whose messages have no bound of their own.
	maxCardEvents  = 20
	cardEventLimit = 100
	// maxRowHolders bounds the reservations named in a row.
	maxRowHolders = 4
)

// cardKeyPattern is the form of a card's address (controller.CardHistoryName).
var cardKeyPattern = regexp.MustCompile(`^card-[0-9a-f]{16}$`)

func cardKeyOf(pool string, c *inventory.Card) string { return controller.CardHistoryName(pool, c.ID) }

// cardRow is a card as the Cards page and its own page show it.
type cardRow struct {
	fleetCard
	// Holders are the first reservations on it, namespace/name; More how many
	// others.
	Holders []string
	More    int
	// Figures are the card's. On a card in slices (Sliced) the use is its
	// busiest slice's and the memory the sum of the slices', as the controller
	// stores them: the source has no figure of the card.
	Figures figures
	Sliced  bool
	Errors  errorWords
	// XidFix is what to do about the last Xid, "" without one.
	XidFix string
	// Changed is when the card's health or maintenance last changed.
	Changed reading
	// history is what the figures were read from, for the charts over time.
	history cardHistoryRead
}

// Withdrawn tells that the card's maintenance has started.
func (r *cardRow) Withdrawn() bool { return r.card.Withdrawn }

// errNoAppNamespace: the portal runs without --policy-params, so it knows no
// namespace of card histories.
var errNoAppNamespace = errors.New("no application namespace")

// cardHistory is the usage history of the card id of pool in the application
// namespace, by the controller's name; nil when it has none, or another
// pool's.
func (s *Server) cardHistory(ctx context.Context, pool, id string) (*v1alpha1.GPUUsageHistorySpec, error) {
	ns := s.cfg.PolicyParams.Namespace
	if ns == "" {
		return nil, errNoAppNamespace
	}
	var h v1alpha1.GPUUsageHistory
	err := s.kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: controller.CardHistoryName(pool, id)}, &h)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case h.Spec.Card == nil || h.Spec.Pool != pool:
		return nil, nil
	}
	return &h.Spec, nil
}

// eachCardHistory calls do for each of cards with its history (nil: none) or
// the error of its read: one Get each, cardHistoryFetchers at a time; cards
// holds observeCardsPerPage at most. do runs in several goroutines, each with
// its own i.
func (s *Server) eachCardHistory(ctx context.Context, cards []fleetCard, do func(i int, spec *v1alpha1.GPUUsageHistorySpec, err error)) {
	errs := make([]error, len(cards))
	sem := make(chan struct{}, cardHistoryFetchers)
	var wg sync.WaitGroup
	for i := range cards {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			var spec *v1alpha1.GPUUsageHistorySpec
			spec, errs[i] = s.cardHistory(ctx, cards[i].Pool, cards[i].card.ID)
			do(i, spec, errs[i])
		})
	}
	wg.Wait()
	// One line for the page, not one a card.
	errs = slices.DeleteFunc(errs, func(err error) bool { return err == nil || errors.Is(err, errNoAppNamespace) })
	if len(errs) > 0 {
		s.log.Warn("reading the cards' usage histories failed; their figures are not shown", "cards", len(errs), "error", errs[0])
	}
}

// cardRows are the rows of cards with their figures.
func (s *Server) cardRows(ctx context.Context, cards []fleetCard, off bool) []cardRow {
	rows, now := make([]cardRow, len(cards)), s.now()
	s.eachCardHistory(ctx, cards, func(i int, spec *v1alpha1.GPUUsageHistorySpec, err error) {
		rows[i] = cardRowOf(cards[i], spec, err, off, now)
	})
	return rows
}

// cardRowOf is the row of c from its history spec (nil: none), read with err.
func cardRowOf(c fleetCard, spec *v1alpha1.GPUUsageHistorySpec, err error, off bool, now time.Time) cardRow {
	r := cardRow{fleetCard: c, Sliced: c.sliced(), history: cardHistoryRead{spec: spec, err: err, off: off}}
	r.Bar = newCardBar(c.Number, c.card, c.mode, sliceBar(c.card, c.mode, func(rp, device string) (string, string) {
		for _, d := range c.slices {
			if d.by != nil && d.device.Pool == rp && d.device.Name == device {
				return holderOf(d.by, now, nil)
			}
		}
		return "", ""
	}))
	for _, a := range c.holders() {
		if len(r.Holders) == maxRowHolders {
			r.More++
			continue
		}
		r.Holders = append(r.Holders, a.Namespace+"/"+a.Name)
	}
	if err != nil {
		why := whyUnread
		if errors.Is(err, errNoAppNamespace) {
			why = whyNoHistory
		}
		r.Figures.Why, r.Errors.Xid.Why, r.Errors.ECC.Why, r.Changed.Why = why, why, why, why
		return r
	}
	r.Figures, r.Changed = readingsOf(spec, off, now), cardChange(spec, c.state(), now)
	if c.pastLimit && !off && r.Figures.Why != "" {
		r.Figures.Why = whyPastLimit // not "no measurement yet": none will come
		if r.Changed.Value == "" {
			r.Changed.Why = whyPastLimit
		}
	}
	r.Errors = errorsOf(spec, r.Figures.Why, now)
	if r.Errors.Code > 0 {
		r.XidFix = xidHint(r.Errors.Code).Fix
	}
	return r
}

// errorsOf are the errors of a card's history; why says why it has no current
// figure, "" with one. The errors have a slot of their own: a card that fell
// off the bus reports its Xid and nothing else, and that is of today. An old
// code is not.
func errorsOf(spec *v1alpha1.GPUUsageHistorySpec, why string, now time.Time) errorWords {
	none := errorWords{Xid: reading{Why: why}, ECC: reading{Why: why}}
	if spec == nil || spec.Fine == nil || spec.Fine.StepSeconds <= 0 {
		return none
	}
	start, step := seriesStart(spec.Fine)
	c := errorColumns{Xid: spec.Fine.XidCode, ECC: spec.Fine.ECCUncorrected, Memory: spec.Fine.MemoryMiB, Start: start, Step: step}
	if why != "" {
		last := c.lastSlot()
		closed := start.Add(time.Duration(last+1) * step)
		if _, figures := lastReading(spec.Fine); last < 0 || !closed.After(figures) {
			return none // no error was read since the figures stopped
		}
		if now.Sub(closed) > staleAfter(spec.Fine) {
			why = "last read " + agoText(now, closed)
			return errorWords{Xid: reading{Why: why}, ECC: reading{Why: why}}
		}
	}
	return cardErrors(c, now)
}

// holders are the reservations on the card, each once, in its devices' order.
func (c *fleetCard) holders() []*v1alpha1.GPUReservation {
	var out []*v1alpha1.GPUReservation
	for _, d := range c.slices {
		if d.by != nil && !slices.Contains(out, d.by) {
			out = append(out, d.by)
		}
	}
	return out
}

// state is the card's state now, in the bits of its history.
func (c *fleetCard) state() int32 {
	bits := v1alpha1.CardStateOK
	if c.Health != "" {
		bits |= v1alpha1.CardStateUnhealthy
	}
	if c.card.Withdrawn {
		bits |= v1alpha1.CardStateMaintenance
	}
	return bits
}

// cardChange says when the state in a card's history (healthy, unhealthy, in
// maintenance) last changed: over the 24 hours of fine slots, then the 14
// days of hourly ones. A card whose state is another one live changed in the
// newest slot, which may hold both, or since; a history that stopped says nothing.
func cardChange(spec *v1alpha1.GPUUsageHistorySpec, live int32, now time.Time) reading {
	if spec == nil {
		return reading{Why: whyNotYet}
	}
	state, since := v1alpha1.NoReading, time.Time{}
	for _, series := range []*v1alpha1.UsageSeries{spec.Fine, spec.Coarse} {
		if series == nil || series.StepSeconds <= 0 {
			continue
		}
		start, step := seriesStart(series)
		for i := min(len(series.State), len(series.MemoryMiB)) - 1; i >= 0; i-- {
			at := start.Add(time.Duration(i) * step)
			if series.State[i] == v1alpha1.NoReading || (!since.IsZero() && at.Add(step).After(since)) {
				continue // nothing known, or an hour the fine slots say better
			}
			if state == v1alpha1.NoReading {
				switch closed := at.Add(step); {
				case series.State[i] != live:
					return reading{Value: "changed in the last " + spanText(now.Sub(at))}
				case now.Sub(closed) > staleAfter(series):
					return reading{Why: "last read " + agoText(now, closed)}
				}
			} else if series.State[i] != state {
				return reading{Value: "changed " + agoText(now, since)}
			}
			state, since = series.State[i], at
		}
	}
	if since.IsZero() {
		return reading{Why: whyNotYet}
	}
	return reading{Value: "no change in " + spanText(now.Sub(since))}
}

// handleObserveCardsPage serves the Cards page: the cards of the filters, 64
// a page, with their figures.
func (s *Server) handleObserveCardsPage(w http.ResponseWriter, r *http.Request) {
	p, f, cards, ok := s.observed(w, r, routeObserveCards)
	if !ok {
		return
	}
	p.Rows = s.cardRows(r.Context(), p.turnTo(r.URL.Query(), cards), f.off)
	s.renderObserve(w, r, "observe_cards", p)
}

// turnTo sets the page of cards that q asks for and returns its cards.
func (p *observePage) turnTo(q url.Values, cards []fleetCard) []fleetCard {
	page, valid := pageNumber(q)
	if !valid {
		p.Form.Problem = strings.TrimSpace(p.Form.Problem + " The page number is not valid and is ignored.")
	}
	last := max((len(cards)+observeCardsPerPage-1)/observeCardsPerPage, 1)
	page = min(page, last)
	from := (page - 1) * observeCardsPerPage
	to := min(from+observeCardsPerPage, len(cards))
	p.From, p.To, p.File = from+1, to, p.Form.address(routeObserveCardsCSV, page)
	if page > 1 {
		p.Previous = p.Form.address(routeObserveCards, page-1)
	}
	if page < last {
		p.Next = p.Form.address(routeObserveCards, page+1)
	}
	return cards[from:to]
}

// pageNumber is the page asked for, 1 without one; false for what is not a
// page number.
func pageNumber(q url.Values) (int, bool) {
	v := q.Get(queryPageNum)
	if v == "" {
		return 1, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 1, false
	}
	return n, true
}

// cardDetail is the data of a card's page.
type cardDetail struct {
	cardRow
	Slices []sliceRow
	// Uncut is the memory of a Dynamic MIG card not cut yet; "" elsewhere.
	Uncut string
	// Driver, CUDA and MIG are what the driver publishes for the pool,
	// Devices how many devices it publishes for the card.
	Driver, CUDA, MIG, Devices string
	Events                     []eventView
	// EventsProblem and EventsCapped say that events are missing; "" when not.
	EventsProblem, EventsCapped string
	OverTime                    *cardTime
}

// sliceRow is a slice of a card, or the card itself, and who holds it.
type sliceRow struct {
	Size string
	// State is Free, Held back, Not available, or how its reservation uses it,
	// Expired and Being released before that.
	State, Team, Namespace, Name string
	Figures                      figures
}

// handleObserveCardPage serves one card.
func (s *Server) handleObserveCardPage(w http.ResponseWriter, r *http.Request) {
	rng, _, ok := chartRange(r)
	if !ok {
		s.refuseRange(w, r)
		return
	}
	p, d, ok := s.observedCard(w, r)
	if !ok {
		return
	}
	d.OverTime = cardOverTime(&d.fleetCard, d.history, rng, p.Drawn)
	p.Tiles, p.Card = cardTiles(&d.cardRow), d
	s.renderObserve(w, r, "observe_card", p)
}

// observedCard reads the card of the request's address, with its slices and
// events; false when it answered the request.
func (s *Server) observedCard(w http.ResponseWriter, r *http.Request) (*observePage, *cardDetail, bool) {
	key := r.PathValue("card")
	if !cardKeyPattern.MatchString(key) {
		s.refuseCard(w, r)
		return nil, nil, false
	}
	p, f, _, ok := s.observed(w, r, routeObserveCards)
	if !ok {
		return nil, nil, false
	}
	i := slices.IndexFunc(f.cards, func(c fleetCard) bool { return c.Key == key })
	if i < 0 {
		s.refuseCard(w, r)
		return nil, nil, false
	}
	ctx := r.Context()
	d := &cardDetail{cardRow: s.cardRows(ctx, f.cards[i:i+1], f.off)[0]}
	d.Driver, d.CUDA, d.MIG = d.pool.DriverVersion, d.pool.CUDAVersion, d.pool.MIGMode()
	d.Devices = plural(len(d.slices), "device")
	if m, ok := d.card.Memory(); ok && d.onDemand() && m.Free.Sign() > 0 {
		d.Uncut = gb(m.Free)
	}
	holders := d.holders()
	holders = holders[:min(len(holders), maxCardHolders)]
	var wg sync.WaitGroup
	wg.Go(func() { d.Slices = s.sliceRows(ctx, &d.cardRow, holders, f.off) })
	events, capped, err := s.cardEvents(ctx, holders)
	wg.Wait()
	if err != nil {
		s.log.Error("listing the events of a card's reservations failed", "card", key, "error", err)
		d.EventsProblem = "The events cannot be read now."
	}
	for i := range events {
		events[i].Message = f.titles.of(events[i].Message)
	}
	d.Events = events
	if capped {
		d.EventsCapped = "Some events may be missing: only the first " + strconv.Itoa(cardEventLimit) + " of each reservation are read."
	}
	return p, d, true
}

// refuseCard answers 404 for a card no pool shows now.
func (s *Server) refuseCard(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusNotFound, plain: "not found", title: "Card not found",
		text: "No pool shows this card now. Its node may be down or outside OpenGPUaaS, or the card may have moved to another pool.",
		back: routeObserveCards, backText: "Back to the cards"})
}

// cardTiles are the card's own figures: temperature and power, the errors,
// and on a whole card its use and memory. On a card in slices those are the
// slices', in their table.
func cardTiles(r *cardRow) []tile {
	t := func(label string, x reading) tile {
		switch {
		case r.Figures.Why != "":
			return tile{Label: label, Figure: "no data", Note: r.Figures.Why}
		case x.Value == "":
			return tile{Label: label, Figure: "no data", Note: x.Why}
		}
		return tile{Label: label, Figure: x.Value, Note: "read " + r.Figures.Age}
	}
	var out []tile
	if !r.Sliced {
		out = append(out, t("Compute", r.Figures.Compute), t("Memory used", r.Figures.Memory))
	}
	last := tile{Label: "Errors", Figure: cmp.Or(r.Errors.Xid.Value, "no data"), Note: r.Errors.Xid.Why + r.Errors.Seen} // one or the other
	if r.Errors.Xid.Value == noXid {
		last.Figure, last.Note = "none", noXid
	}
	return append(out, t("Temperature", r.Figures.Temperature), t("Power draw", r.Figures.Power), last)
}

// sliceRows are the slices of r. A slice's memory and use are those of the
// usage history of the reservation that holds it, read by name; a whole
// card's are the card's.
func (s *Server) sliceRows(ctx context.Context, r *cardRow, holders []*v1alpha1.GPUReservation, off bool) []sliceRow {
	reads := make([]*historyRead, len(holders))
	for i, a := range holders {
		reads[i] = &historyRead{ga: a}
	}
	if r.Sliced {
		s.readHistories(ctx, reads)
	}
	figuresOf := func(a *v1alpha1.GPUReservation) figures {
		if !r.Sliced {
			return r.Figures
		}
		i := slices.Index(holders, a)
		if i < 0 {
			return figures{Why: "past the reservations this page reads"}
		}
		h := reads[i]
		switch ref := h.hist.Spec.Reservation; {
		case h.err != nil && !apierrors.IsNotFound(h.err):
			s.log.Warn("reading a usage history failed; the slice's figures are not shown", "namespace", a.Namespace, "error", h.err)
			return figures{Why: whyUnread}
		case h.err != nil, ref == nil, ref.UID != a.UID:
			// None yet, or an earlier reservation's of the same name.
			return readingsOf(nil, off, s.now())
		}
		return readingsOf(&h.hist.Spec, off, s.now())
	}
	var out []sliceRow
	for _, d := range r.slices {
		row := sliceRow{Size: gb(d.device.Memory), State: "Free", Figures: figures{Why: whyNoHolder}}
		switch {
		case d.by != nil:
			row.State, row.Team, row.Namespace, row.Name = useOf(d.by), d.by.Status.Team, d.by.Namespace, d.by.Name
			row.Figures = figuresOf(d.by)
			switch d.by.Status.Phase {
			case v1alpha1.PhaseExpired:
				row.State = "Expired"
			case v1alpha1.PhaseReleasing:
				row.State = "Being released"
			}
		case d.held:
			row.State, row.Figures.Why = useUnknown, "its reservation does not name this card"
		case r.onDemand():
			continue // a size the card can still be cut to, not a slice
		case r.Health != "" || r.card.Withdrawn:
			row.State = "Not available"
		case r.FullCardOnly && !r.card.IsFullSize(d.device.Memory):
			row.State = "Held back for a whole card"
		}
		out = append(out, row)
	}
	return out
}

// cardEvents are the newest events of the reservations holders, one bounded
// list each in its namespace; capped tells that the cluster holds more. An
// event of an earlier reservation of the same name, or of another namespace's,
// is left out.
func (s *Server) cardEvents(ctx context.Context, holders []*v1alpha1.GPUReservation) (out []eventView, capped bool, err error) {
	// One reservation at a time, its events made the newest few views before the
	// next: eventViewOf cuts their texts.
	for _, a := range holders {
		more, err := s.eachEvent(ctx, cardEventLimit, func(e *corev1.Event) {
			if e.InvolvedObject.Namespace != a.Namespace || e.InvolvedObject.Name != a.Name || (e.InvolvedObject.UID != "" && e.InvolvedObject.UID != a.UID) {
				return
			}
			if v, ok := eventViewOf(e, kindGPUReservation); ok {
				out = append(out, v)
			}
		}, client.InNamespace(a.Namespace), client.MatchingFields{"involvedObject.kind": kindGPUReservation, "involvedObject.name": a.Name})
		if err != nil {
			return nil, false, err
		}
		capped = capped || more
		out = newestEvents(out)
	}
	return out, capped, nil
}

// newestEvents are the maxCardEvents newest of events, newest first, in a
// slice of their own.
func newestEvents(events []eventView) []eventView {
	slices.SortStableFunc(events, func(a, b eventView) int { return b.When.Compare(a.When) })
	return slices.Clone(events[:min(len(events), maxCardEvents)])
}
