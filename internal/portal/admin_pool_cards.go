package portal

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/portal/charts"
)

// The "Cards reserved for whole-card use" checkboxes of the Pools page: they
// write GPUPool.spec.wholeCardOnlyCards, and the limits below are those of
// its CRD markers.

// Form fields of the checkboxes: one wholeCardOnly value per ticked card, and
// a marker that says the boxes were on the page, so that a form drawn without
// them (a whole-card pool) keeps the list.
const (
	formWholeCardOnly      = "wholeCardOnly"
	formWholeCardOnlyShown = "wholeCardOnlyShown"
	maxReservedCards       = 64
	maxCardValueChars      = 64
)

// invisibleRune is a control or formatting character: the C0 and C1 controls,
// zero width and direction marks, and the line and paragraph separators, which
// a display name refuses too. One rule with the controller's check of a
// reclaim reason.
var invisibleRune = controller.InvisibleRune

// cardValuePattern is the CRD's pattern of one value.
var cardValuePattern = regexp.MustCompile(`^[^\x00-\x1f\x7f,]+$`)

// errCardsSliced is the refusal of cards reserved in a whole-card pool.
var errCardsSliced = errors.New("cards are reserved for whole-card use in a Sliced pool only: untick them, or keep the pool Sliced")

// reserveBox is one checkbox: a card of the pool by the value of its card
// attribute. A listed value that names no card of the pool is Missing: it is
// shown ticked so that it can be unticked.
type reserveBox struct {
	// Number is the card's number in its pool; 0 for a Missing value.
	Number           int
	Value            string
	Checked, Missing bool
	// Reason is set, and the box disabled, when the form cannot send the
	// value (a card with such a value cannot be reserved from the page).
	Reason string
}

// cardValueOK tells whether the form may send v: the CRD's limits, and no
// invisible formatting character (as for a display name).
func cardValueOK(v string) bool {
	return utf8.ValidString(v) && utf8.RuneCountInString(v) <= maxCardValueChars && cardValuePattern.MatchString(v) &&
		!strings.ContainsFunc(v, invisibleRune)
}

// reserveBoxes are the boxes of a pool: its cards that carry the card
// attribute, then the listed values that name none of them. On static MIG
// (staticMIG) the box of a MIG card is disabled: such a card is never taken
// whole, so the marking does not apply to it (decision 26, O6); a value
// already listed stays enabled, so that it can be unticked.
func reserveBoxes(cards []CardView, listed []string, staticMIG bool) []reserveBox {
	var out []reserveBox
	seen := map[string]bool{}
	for _, c := range cards {
		if c.Attribute == "" || seen[c.Attribute] {
			continue
		}
		seen[c.Attribute] = true
		b := reserveBox{Number: c.Number, Value: c.Attribute, Checked: slices.Contains(listed, c.Attribute)}
		if !b.Checked && !cardValueOK(c.Attribute) {
			b.Reason = "cannot be reserved from the page (value has a comma or is too long)"
			if utf8.RuneCountInString(c.Attribute) <= maxCardValueChars && !strings.Contains(c.Attribute, ",") {
				b.Reason = "cannot be reserved from the page (value holds a control or invisible formatting character)"
			}
		}
		if !b.Checked && staticMIG && c.card != nil && !c.card.Whole() {
			b.Reason = "a MIG card is never taken whole: the marking does not apply in Static MIG"
		}
		out = append(out, b)
	}
	for _, v := range slices.Sorted(slices.Values(listed)) {
		if !seen[v] {
			out = append(out, reserveBox{Value: v, Checked: true, Missing: true})
		}
	}
	return out
}

// parseReservedCards reads the ticked values as the CRD does: sorted, once
// each, at most 64 of at most 64 characters, no comma or control character.
func parseReservedCards(values []string) ([]string, error) {
	var out []string
	for _, v := range values {
		if !cardValueOK(v) {
			return nil, fmt.Errorf("a card is named by the value of its card attribute: 1 to %d characters, no comma, control or invisible formatting character", maxCardValueChars)
		}
		out = append(out, v)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > maxReservedCards {
		return nil, fmt.Errorf("at most %d cards can be reserved for whole-card use", maxReservedCards)
	}
	return out, nil
}

// cardsChange says which values a save added and removed, for the trail:
// "+A +B −C", cut to 120 characters with an ellipsis.
func cardsChange(old, next []string) string {
	var parts []string
	for _, v := range slices.Sorted(slices.Values(next)) {
		if !slices.Contains(old, v) {
			parts = append(parts, "+"+v)
		}
	}
	for _, v := range slices.Sorted(slices.Values(old)) {
		if !slices.Contains(next, v) {
			parts = append(parts, "−"+v)
		}
	}
	s := strings.Join(parts, " ")
	if r := []rune(s); len(r) > maxCardsChangeChars {
		s = string(r[:maxCardsChangeChars-1]) + "…"
	}
	return s
}

// maxCardsChangeChars bounds the values a trail entry names.
const maxCardsChangeChars = 120

// The usage charts of each card on the Pools page (decision 38 (6)). The
// portal reads, with its own ServiceAccount, the card's GPUUsageHistory in
// the application namespace by the name the controller gives it: one Get per
// card of the listed pools, at most cardHistoryGetMax per page, never a list.

// cardHistoryGetMax bounds the card histories one Pools page reads;
// cardHistoryFetchers bounds those read at once.
const (
	cardHistoryGetMax   = 64
	cardHistoryFetchers = 4
)

// cardCharts are a card's charts over 24 hours and their table, or the
// sentence said instead.
type cardCharts struct {
	Empty  string
	Charts []template.HTML
	Table  template.HTML
	// Note says why a card has fewer charts than another of its pool: no
	// power or temperature reading (decision 42).
	Note string
}

// cardChartKinds is the number of charts of a card whose source gives
// every reading: memory, use, power and temperature.
const cardChartKinds = 4

// addCardCharts sets the card charts of rows: the cards chosen in page
// order up to the bound, their histories read cardHistoryFetchers at a time,
// each result in its own card's slot.
func (s *Server) addCardCharts(ctx context.Context, rows []poolAdmin) {
	ns, now := s.cfg.PolicyParams.Namespace, s.now()
	gets, skipped := 0, 0
	sem := make(chan struct{}, cardHistoryFetchers)
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		for i := range rows {
			fullest := 0
			for _, c := range rows[i].CardCharts {
				if c != nil {
					fullest = max(fullest, len(c.Charts))
				}
			}
			for _, c := range rows[i].CardCharts {
				if c != nil && len(c.Charts) > 0 && len(c.Charts) < fullest && fullest == cardChartKinds {
					c.Note = "No power or temperature reading for this card."
				}
			}
		}
	}()
	for i := range rows {
		row := &rows[i]
		row.CardCharts = make([]*cardCharts, len(row.Cards))
		if ns == "" || row.Problem != "" {
			continue
		}
		for j, c := range row.Cards {
			if c.card == nil {
				continue
			}
			if gets == cardHistoryGetMax {
				skipped++
				continue
			}
			gets++
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				row.CardCharts[j] = s.cardChartsOf(ctx, row, c, now)
			})
		}
	}
	if skipped > 0 {
		s.log.Info("the Pools page reads at most this many card histories; the other cards show no chart",
			"bound", cardHistoryGetMax, "skipped", skipped)
	}
}

// cardChartsOf reads card c's history (cardHistory) and draws it.
func (s *Server) cardChartsOf(ctx context.Context, row *poolAdmin, c CardView, now time.Time) *cardCharts {
	spec, err := s.cardHistory(ctx, row.Name, c.card.ID)
	if err != nil {
		s.log.Warn("reading a card's usage history failed; its charts are not shown", "pool", row.Name, "error", err)
		return &cardCharts{Empty: "The usage history of this card cannot be read now."}
	}
	return drawCard(row.Name+"-"+strconv.Itoa(c.Number), "card "+strconv.Itoa(c.Number)+" of "+row.Title, c, spec, !c.card.Whole(), range24h, now)
}

// cardSeries is what the window rng of a card's history is drawn from, and
// the window's start: the last 24 hours by the user charts' rules (lastDay,
// with hourlyBefore), or the 14 days of the hourly ring.
func cardSeries(spec *v1alpha1.GPUUsageHistorySpec, rng string, now time.Time) (series *v1alpha1.UsageSeries, from, hourlyBefore time.Time) {
	if rng == range14d {
		return spec.Coarse, now.Add(-14 * day), time.Time{}
	}
	series, hourlyBefore = lastDay(spec, now)
	return series, now.Add(-24 * time.Hour), hourlyBefore
}

// drawCard is the charts of card c's history (nil: none yet) over the window
// rng, range24h or range14d (cardSeries): memory against the card's, GPU use
// (its busiest slice's when the card is sliced), power and temperature where the source
// gives them, the unhealthy and maintenance slots shaded and the maintenance
// date marked.
func drawCard(id, who string, c CardView, spec *v1alpha1.GPUUsageHistorySpec, sliced bool, rng string, now time.Time) *cardCharts {
	words, stamp := "last 24 hours", "15:04 UTC"
	if rng == range14d {
		words, stamp = "last 14 days", "2 Jan, 15:04 UTC"
	}
	if spec == nil {
		if rng == range14d {
			return &cardCharts{Empty: "No measurements yet. The first is expected within " + spanText(2*v1alpha1.HistoryCoarseStep) + "."}
		}
		return &cardCharts{Empty: noHistoryYet()}
	}
	series, from, hourlyBefore := cardSeries(spec, rng, now)
	if series == nil || !hasReading(series, from, now) {
		if rng == range14d && spec.Fine != nil && hasReading(spec.Fine, from, now) {
			return &cardCharts{Empty: firstExpected(now, v1alpha1.HistoryCoarseStep)} // its first hour is not over
		}
		if hasAnyReading(spec) {
			return &cardCharts{Empty: "No measurement in the " + words + "."}
		}
		step := v1alpha1.HistoryFineStep
		if rng == range14d {
			step = v1alpha1.HistoryCoarseStep
		} else if spec.Fine != nil && spec.Fine.StepSeconds > 0 {
			step = time.Duration(spec.Fine.StepSeconds) * time.Second
		}
		return &cardCharts{Empty: firstExpected(now, step)}
	}
	start, step := seriesStart(series)
	data := func(v []int32) charts.Series { return charts.Series{Start: start, Step: step, Values: v} }
	spans := stateSpans(series.State, start, step)
	var marks []charts.Mark
	if at, err := time.Parse(time.RFC3339, c.Maintenance); err == nil {
		marks = []charts.Mark{{At: at, Label: "Maintenance from " + at.UTC().Format(stamp)}}
	}
	total := cardTotal(c.card)
	totalGB := float64(total.Value()) / (1 << 30)
	mem := charts.Line{ID: id + "-mem", Caption: "GPU memory used, GB, " + words + " (UTC)", Title: "GPU memory used on " + who,
		Name: "GPU memory used", Unit: "GB", Scale: 1024, Top: totalGB, From: from, To: now, Now: now,
		Data: data(series.MemoryMiB), Marks: marks, Spans: spans}
	if totalGB > 0 {
		mem.Rules = []charts.Rule{{Value: totalGB, Label: "Card " + pools.MemoryLabel(total)}}
	}
	useName := "GPU use"
	if sliced {
		useName = "GPU use, busiest slice"
	}
	use := charts.Line{ID: id + "-use", Caption: useName + ", %, " + words + " (UTC)", Title: useName + " of " + who,
		Name: useName, Unit: "%", Top: 100, From: from, To: now, Now: now, Data: data(series.UtilizationPercent), Marks: marks, Spans: spans}
	out := &cardCharts{Charts: []template.HTML{mem.HTML(), use.HTML()}}
	cols := []charts.Column{
		{Name: "GPU memory used", Unit: "GB", Scale: 1024, Values: series.MemoryMiB},
		{Name: useName, Unit: "%", Values: series.UtilizationPercent},
	}
	// Watts and degrees only where the source gives them, never estimated.
	for _, m := range []struct {
		key, name, unit string
		values          []int32
	}{{"power", "GPU power draw", "W", series.PowerWatts}, {"temp", "GPU temperature", "°C", series.TemperatureCelsius}} {
		if !readingIn(m.values, start, step, from, now) {
			continue
		}
		out.Charts = append(out.Charts, charts.Line{ID: id + "-" + m.key, Caption: m.name + ", " + m.unit + ", " + words + " (UTC)",
			Title: m.name + " of " + who, Name: m.name, Unit: m.unit, From: from, To: now, Now: now,
			Data: data(m.values), Marks: marks, Spans: spans}.HTML())
		cols = append(cols, charts.Column{Name: m.name, Unit: m.unit, Values: m.values})
	}
	note := "One row per span of equal readings, in slots of " + spanText(step)
	if !hourlyBefore.IsZero() {
		note += " (hourly figures before " + hourlyBefore.UTC().Format(timeFormat) + ")"
	}
	note += "; – is no reading."
	for _, sp := range spans {
		note += " " + sp.Label + " from " + sp.From.UTC().Format(timeFormat) + " to " + sp.To.UTC().Format(timeFormat) + "."
	}
	out.Table = charts.Table{Label: "card " + strconv.Itoa(c.Number) + " usage", Start: start, Step: step, From: from, To: now, Columns: cols, Time: localTime, Note: withLocalTimes(note)}.HTML()
	return out
}

// stateSpans are the runs of slots of a card's states: unhealthy (bit 1)
// and in maintenance (bit 2), each its own span.
func stateSpans(state []int32, start time.Time, step time.Duration) []charts.Span {
	var out []charts.Span
	for _, k := range []struct {
		bit         int32
		label       string
		maintenance bool
	}{{v1alpha1.CardStateUnhealthy, "Unhealthy", false}, {v1alpha1.CardStateMaintenance, "In maintenance", true}} {
		for i := 0; i < len(state); i++ {
			if state[i] == v1alpha1.NoReading || state[i]&k.bit == 0 {
				continue
			}
			j := i
			for j+1 < len(state) && state[j+1] != v1alpha1.NoReading && state[j+1]&k.bit != 0 {
				j++
			}
			out = append(out, charts.Span{From: start.Add(time.Duration(i) * step), To: start.Add(time.Duration(j+1) * step),
				Label: k.label, Maintenance: k.maintenance})
			i = j
		}
	}
	return out
}

// applyReservedCards sets the cards of next from the ticked boxes, when the
// form has them. A list that holds the ticked values already is left as it
// is, whatever its order. next is a copy of the pool as it is.
func applyReservedCards(next *v1alpha1.GPUPool, form url.Values) error {
	if form.Get(formWholeCardOnlyShown) != "" {
		cards, err := parseReservedCards(form[formWholeCardOnly])
		if err != nil {
			return err
		}
		have := slices.Clone(next.Spec.WholeCardOnlyCards)
		slices.Sort(have)
		if !slices.Equal(slices.Compact(have), cards) {
			next.Spec.WholeCardOnlyCards = cards
		}
	}
	if next.Spec.IsWholeCard() && len(next.Spec.WholeCardOnlyCards) > 0 {
		return errCardsSliced
	}
	return nil
}
