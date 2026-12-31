package portal

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// Maintenance mode (Part B) on the Pools page: an administrator puts a card,
// or every card of a node in the pool, in maintenance from a date
// (GPUPool spec.maintenance) and clears an entry when the work is done. The
// node is a shortcut of the page: it writes one entry per card of that node
// that carries the card attribute; a card added to the node later is not
// covered. The page lists, per card, the reservations still running then:
// the teams to warn, with a text to copy. The product sends no mail.

// The maintenance editor's forms post to the pool's save route with the
// hidden field action (formPriceAction).
const (
	actionSetMaintenance   = "set-maintenance"
	actionClearMaintenance = "clear-maintenance"
	formMaintenanceTarget  = "maintenanceTarget"
	formMaintenanceFrom    = "maintenanceFrom"
	formMaintenanceCard    = "maintenanceCard"
	// maxMaintenanceEntries is spec.maintenance's MaxItems.
	maxMaintenanceEntries = 64
	// maintenanceInput is the form of a date: a UTC date and time to the
	// minute, as an input of type datetime-local sends it.
	maintenanceInput = "2006-01-02T15:04"
	// maintenanceLead is how far ahead the form proposes a date: it must still
	// be ahead when the button of the confirmation is pressed.
	maintenanceLead = 10 * time.Minute
	// maintenanceText is a date as the page and the trail write it.
	maintenanceText = "2006-01-02 15:04 UTC"
	cardTarget      = "card:"
	nodeTarget      = "node:"
	// maxMaintenanceYears bounds how far ahead a date may be: a work is
	// planned within years, and a date centuries ahead is a typing error.
	maxMaintenanceYears = 5
)

// maintenanceTarget is an option of the editor's select: a card, or every
// card of a node.
type maintenanceTarget struct{ Value, Text string }

// maintenanceTargets are the cards of the pool that carry the card
// attribute (with a value the form may send), then their nodes, sorted.
func maintenanceTargets(cards []CardView) []maintenanceTarget {
	var out []maintenanceTarget
	var nodes []string
	for _, c := range cards {
		if c.Attribute == "" || !cardValueOK(c.Attribute) {
			continue
		}
		text := fmt.Sprintf("Card #%d (%s)", c.Number, c.Attribute)
		if c.node != "" {
			text += ", node " + c.node
			nodes = append(nodes, c.node)
		}
		out = append(out, maintenanceTarget{Value: cardTarget + c.Attribute, Text: text})
	}
	slices.Sort(nodes)
	for _, n := range slices.Compact(nodes) {
		out = append(out, maintenanceTarget{Value: nodeTarget + n, Text: "Every card of node " + n + " in this pool"})
	}
	return out
}

// errMaintenanceTarget refuses a target that names no card of the pool.
var errMaintenanceTarget = errors.New("choose a card of the pool, or a node of its cards, from the list: reload the page")

// maintenanceCards are the card values a target names (maintenanceTargets).
func maintenanceCards(target string, cards []CardView) ([]string, error) {
	var out []string
	for _, t := range maintenanceTargets(cards) {
		if t.Value == target && strings.HasPrefix(target, cardTarget) {
			return []string{strings.TrimPrefix(target, cardTarget)}, nil
		}
	}
	if node, ok := strings.CutPrefix(target, nodeTarget); ok && node != "" {
		for _, c := range cards {
			if c.node == node && c.Attribute != "" && cardValueOK(c.Attribute) {
				out = append(out, c.Attribute)
			}
		}
	}
	if len(out) == 0 {
		return nil, errMaintenanceTarget
	}
	return out, nil
}

// setMaintenance puts the cards in maintenance from the form's date, which
// must be after now; an entry of a card already listed moves to the date.
// The list stays sorted by card, at most maxMaintenanceEntries.
func setMaintenance(spec *v1alpha1.GPUPoolSpec, cards []string, field string, now time.Time) error {
	from, err := time.Parse(maintenanceInput, field)
	if err != nil {
		return errors.New("the start of the maintenance is a date and time in UTC, to the minute")
	}
	if !from.After(now) {
		return fmt.Errorf("the maintenance starts after now (%s): a past date would stop no running reservation and only confuse its owners",
			now.UTC().Format(maintenanceText))
	}
	if limit := now.UTC().AddDate(maxMaintenanceYears, 0, 0); from.After(limit) {
		return fmt.Errorf("the maintenance starts at most %d years ahead (%s)", maxMaintenanceYears, limit.Format(maintenanceText))
	}
	index := func(card string) int {
		return slices.IndexFunc(spec.Maintenance, func(e v1alpha1.CardMaintenance) bool { return e.Card == card })
	}
	added := 0
	for _, card := range cards {
		if index(card) < 0 {
			added++
		}
	}
	if len(spec.Maintenance)+added > maxMaintenanceEntries {
		return fmt.Errorf("a pool holds at most %d cards in maintenance: clear some first", maxMaintenanceEntries)
	}
	for _, card := range cards {
		if i := index(card); i >= 0 {
			spec.Maintenance[i].From = metav1.NewTime(from)
			continue
		}
		spec.Maintenance = append(spec.Maintenance, v1alpha1.CardMaintenance{Card: card, From: metav1.NewTime(from)})
	}
	slices.SortStableFunc(spec.Maintenance, func(a, b v1alpha1.CardMaintenance) int { return cmp.Compare(a.Card, b.Card) })
	return nil
}

// clearMaintenance removes the entry of the card, whatever its date.
func clearMaintenance(spec *v1alpha1.GPUPoolSpec, card string) error {
	i := slices.IndexFunc(spec.Maintenance, func(e v1alpha1.CardMaintenance) bool { return e.Card == card })
	if i < 0 {
		return errors.New("the pool has no card in maintenance by that name: reload the page")
	}
	spec.Maintenance = slices.Delete(spec.Maintenance, i, i+1)
	return nil
}

// saveMaintenance sets or clears entries of the pool's spec.maintenance,
// keeping the rest of the spec, with its trail entry. The cards are those of
// the inventory now.
func (s *Server) saveMaintenance(w http.ResponseWriter, r *http.Request, id auth.Identity, gp *v1alpha1.GPUPool, action string) {
	next := gp.DeepCopy()
	inv, ok := s.inventoryView(w, r)
	if !ok {
		return
	}
	var cards []CardView
	if i := slices.IndexFunc(inv.Pools, func(p PoolView) bool { return p.Name == gp.Name }); i >= 0 {
		cards = inv.Pools[i].Cards
	}
	// The trail names the pool and the cards as the page does (decision 42),
	// and each action has its own confirmation: from its start a card in
	// maintenance refuses, and clearing one frees the card (the rule of 5 Dec 2026).
	var what, flash string
	c := change{back: routeAdminPools + "#maintenance-" + gp.Name}
	var err error
	switch action {
	case actionSetMaintenance:
		var names []string
		field := r.PostForm.Get(formMaintenanceFrom)
		if names, err = maintenanceCards(r.PostForm.Get(formMaintenanceTarget), cards); err == nil {
			if err = setMaintenance(&next.Spec, names, field, s.now().UTC()); err == nil {
				from, _ := time.Parse(maintenanceInput, field) // parsed by setMaintenance; the ISO form: the page shows it in the reader's zone (round 5)
				what, flash = "maintenance on "+cardWords(names, cards)+" from "+from.UTC().Format(time.RFC3339), "maintenance-set"
				// The cards of a node are read again at the button, so they are facts.
				c.facts, c.seen = true, ConfirmedPool{Name: gp.Name, UID: gp.UID, Generation: gp.Generation}
				c.title, c.verb = "Put "+cardWords(names, cards)+" in maintenance?", "Put in maintenance"
				c.effects = []string{
					"In maintenance from " + dateInWords(from) + ": " + cardWords(names, cards) + ".",
					"New reservations and renewals cannot run past this date there. Running reservations continue, and their teams see the date on My reservations.",
					"Warn the teams yourself: after this, copy the text under Teams to warn on Pools and cards.",
				}
				var moved []string
				moved, c.undo = movedMaintenance(gp.Spec.Maintenance, names, cards, from, s.now())
				c.effects = append(c.effects, moved...)
			}
		}
	case actionClearMaintenance:
		card := r.PostForm.Get(formMaintenanceCard)
		if err = clearMaintenance(&next.Spec, card); err == nil {
			what, flash = "maintenance cleared on "+cardWords([]string{card}, cards), "maintenance-cleared"
			c.title, c.verb = "Clear the maintenance of "+cardWords([]string{card}, cards)+"?", "Clear"
			c.effects = []string{"The card takes reservations again: waiting requests are placed on it, and renewals are no longer bounded by the maintenance date."}
			c.undo = "It can be undone: put the card in maintenance again."
		}
	}
	if err != nil {
		s.adminRefuse(w, r, id, routeAdminPools, "Back to the pools", http.StatusUnprocessableEntity, invalidTitle, err.Error()+".")
		return
	}
	if !s.confirmChange(w, r, id, c) {
		return
	}
	what = "Pool " + plainPoolTitle(inv.catalog, gp.Name) + ": " + what
	addTrail(next, s.newTrailEntry(id, what, gp.Generation+1))
	if !s.commitAdmin(w, r, id, next, false, routeAdminPools, "Back to the pools") {
		return
	}
	s.adminAudit(r.Context(), id, verbUpdate, resourceGPUPools, "", gp.Name, clusterRef(kindGPUPool, next),
		reasonAdminPoolSaved, what+" (by "+id.User+")", "what", what)
	redirectDone(w, r, routeAdminPools+"#maintenance-"+gp.Name, flash)
}

// movedMaintenance has a line for each of names that has a date in entries, which
// moves to from: one that is out of service takes reservations again until then.
// undo is how the dates before come back; one that has passed cannot be set again.
func movedMaintenance(entries []v1alpha1.CardMaintenance, names []string, cards []CardView, from, now time.Time) (lines []string, undo string) {
	added, planned, begun := slices.Clone(names), []string(nil), []string(nil)
	for _, e := range entries {
		if !slices.Contains(names, e.Card) {
			continue
		}
		added = slices.DeleteFunc(added, func(card string) bool { return card == e.Card })
		if e.From.Time.Equal(from) {
			continue
		}
		card, day := cardWords([]string{e.Card}, cards), dateInWords(e.From.Time)
		if e.From.After(now) {
			planned = append(planned, e.Card)
			lines = append(lines, card+" was planned to be in maintenance from "+day+": it moves to the new date.")
		} else {
			begun = append(begun, e.Card)
			lines = append(lines, card+" is in maintenance since "+day+": it takes reservations again until the new date.")
		}
	}
	switch {
	case len(added) == len(names):
		return nil, "It can be undone: clear the maintenance."
	case len(lines) == 0 && len(added) == 0:
		return nil, "Nothing changes: this date is set already."
	case len(lines) == 0:
		return nil, "It can be undone: clear the maintenance of " + cardWords(added, cards) + "."
	}
	var ways []string
	if len(added) > 0 {
		ways = append(ways, "clear the maintenance of "+cardWords(added, cards))
	}
	if len(planned) > 0 {
		ways = append(ways, "for "+cardWords(planned, cards)+", choose the old date again before it begins")
	}
	if len(begun) > 0 {
		ways = append(ways, "put "+cardWords(begun, cards)+" in maintenance again, from a few minutes ahead: its old date has passed")
	}
	return lines, "It can be undone: " + strings.Join(ways, "; ") + ". Reservations placed until then stay."
}

// maintenanceRow is a card of spec.maintenance on the Pools page.
type maintenanceRow struct {
	// Number is the card's number in its pool; Missing tells that no card of
	// the pool has the value, which can still be cleared.
	Number     int
	Card, Node string
	// From is the date as RFC 3339, for the page; start the same date.
	From    string
	Started bool
	Missing bool
	Holders []maintenanceHolder
	start   time.Time
}

// maintenanceHolder is a reservation holding a device of a card in
// maintenance: namespace/name, team, its end in words ("ends <date>",
// "never ends (Lifetime)"), and whether it runs past the date (the ones to
// warn).
type maintenanceHolder struct {
	Name, Team, Ends string
	AfterStart       bool
	lifetime         bool
}

// maintenanceRows are the entries of gp's spec.maintenance, in the spec's
// order, with the pool's cards and the reservations holding a device of
// each (pools.CardHolders).
func maintenanceRows(gp *v1alpha1.GPUPool, cards []CardView, gas []v1alpha1.GPUReservation, now time.Time) []maintenanceRow {
	var out []maintenanceRow
	for _, e := range gp.Spec.Maintenance {
		row := maintenanceRow{Card: e.Card, From: e.From.UTC().Format(time.RFC3339), Started: !now.Before(e.From.Time), start: e.From.UTC()}
		i := slices.IndexFunc(cards, func(c CardView) bool { return c.Attribute == e.Card })
		if i < 0 {
			row.Missing = true
			out = append(out, row)
			continue
		}
		row.Number, row.Node = cards[i].Number, cards[i].node
		if cards[i].card != nil {
			for _, ga := range pools.CardHolders(cards[i].card, gp.Name, gas) {
				h := maintenanceHolder{Name: ga.Namespace + "/" + ga.Name, Team: ga.Status.Team, AfterStart: reservation.HoldsPast(&ga, e.From.Time)}
				switch end, endless := reservation.End(&ga); {
				case endless && reservation.LifetimeActive(&ga):
					h.Ends, h.lifetime = "never ends (Lifetime)", true
				case endless:
					h.Ends = "never ends"
				default:
					h.Ends = "ends " + end.UTC().Format(maintenanceText)
				}
				row.Holders = append(row.Holders, h)
			}
		}
		out = append(out, row)
	}
	return out
}

// maintenanceCopy is the text an administrator pastes to the teams: per card
// of the pool (title), its date and, one line per team (teams sorted), the
// reservations still running then.
func maintenanceCopy(title string, rows []maintenanceRow) string {
	var b strings.Builder
	for _, row := range rows {
		if row.Missing {
			continue
		}
		fmt.Fprintf(&b, "Card #%d of %s", row.Number, title)
		if row.Node != "" {
			fmt.Fprintf(&b, " (node %s)", row.Node)
		}
		fmt.Fprintf(&b, " goes into maintenance on %s.", row.start.Format(maintenanceText))
		byTeam := map[string][]string{}
		for _, h := range row.Holders {
			if !h.AfterStart {
				continue
			}
			ends := h.Ends
			if h.lifetime {
				ends = "never ends, Lifetime"
			}
			team := cmp.Or(h.Team, "no team")
			byTeam[team] = append(byTeam[team], h.Name+" ("+ends+")")
		}
		if len(byTeam) == 0 {
			b.WriteString(" No reservation is still running then.\n")
			continue
		}
		b.WriteString(" Reservations still running then:\n")
		for _, team := range slices.Sorted(maps.Keys(byTeam)) {
			fmt.Fprintf(&b, "%s: %s\n", team, strings.Join(byTeam[team], ", "))
		}
	}
	return b.String()
}

// poolMaintenance is the Maintenance block of a pool on the Pools page.
type poolMaintenance struct {
	Targets  []maintenanceTarget
	Rows     []maintenanceRow
	CopyText string
	// Min is the earliest date the form takes, the next minute in UTC, Proposed
	// the one it holds (maintenanceLead);
	// Now the time now in UTC (HH:MM), beside the input's zone.
	Min, Proposed, Now string
}

// poolMaintenanceOf is the Maintenance block of the pool with object gp.
func poolMaintenanceOf(gp *v1alpha1.GPUPool, title string, cards []CardView, gas []v1alpha1.GPUReservation, now time.Time) poolMaintenance {
	m := poolMaintenance{Targets: maintenanceTargets(cards), Rows: maintenanceRows(gp, cards, gas, now)}
	m.CopyText = maintenanceCopy(title, m.Rows)
	m.Min = now.UTC().Truncate(time.Minute).Add(time.Minute).Format(maintenanceInput)
	m.Proposed = now.UTC().Truncate(time.Minute).Add(maintenanceLead).Format(maintenanceInput)
	m.Now = now.UTC().Format("15:04")
	return m
}

// cardWords names cards as the page does, "Card #2 (GPU-1)"; a value no
// card of the pool has is named alone.
func cardWords(ids []string, cards []CardView) string {
	out := make([]string, 0, len(ids))
	for _, id := range slices.Sorted(slices.Values(ids)) {
		word := id
		if i := slices.IndexFunc(cards, func(c CardView) bool { return c.Attribute == id }); i >= 0 {
			word = fmt.Sprintf("Card #%d (%s)", cards[i].Number, id)
		}
		out = append(out, word)
	}
	return strings.Join(out, ", ")
}

// cardMaintenance is the earliest date from which a card holding a device
// of the reservation is in maintenance, read from the inventory's cards
// (GPUPool spec.maintenance); ok is false when none is or the pool is not
// known. The date is a copy: the inventory is shared.
func cardMaintenance(cat *pools.Catalog, a *v1alpha1.GPUReservation) (from time.Time, ok bool) {
	p, known := cat.Pool(a.Spec.Pool)
	if !known || p.Inventory == nil {
		return time.Time{}, false
	}
	for i := range p.Inventory.Cards {
		c := &p.Inventory.Cards[i]
		if c.Maintenance != nil && (!ok || c.Maintenance.Before(from)) &&
			len(pools.CardHolders(c, a.Spec.Pool, []v1alpha1.GPUReservation{*a})) > 0 {
			from, ok = *c.Maintenance, true
		}
	}
	return from, ok
}

// maintenanceNote is the Assign page's line on a pool whose cards are in
// maintenance: the card a request lands on is not known before placement,
// so it says how many cards and from when; "" when none is.
func maintenanceNote(cards []CardView) string {
	n, first := 0, ""
	for _, c := range cards {
		if c.Maintenance == "" {
			continue
		}
		n++
		if first == "" || c.Maintenance < first { // RFC 3339 in UTC sorts as text
			first = c.Maintenance
		}
	}
	switch {
	case n == 0:
		return ""
	case n == 1:
		return "1 card in maintenance from " + first + ". Longer reservations use another card or wait."
	}
	return fmt.Sprintf("%d cards in maintenance, the first from %s. Longer reservations use another card or wait.", n, first)
}

// withMaintenance returns a copy of cards whose Maintenance chip follows
// spec.maintenance of the pool's object (the view's cards are shared).
func withMaintenance(cards []CardView, entries []v1alpha1.CardMaintenance) []CardView {
	out := slices.Clone(cards)
	for i := range out {
		out[i].Maintenance = ""
		if j := slices.IndexFunc(entries, func(e v1alpha1.CardMaintenance) bool { return e.Card == out[i].Attribute }); j >= 0 && out[i].Attribute != "" {
			out[i].Maintenance = entries[j].From.UTC().Format(time.RFC3339)
		}
	}
	return out
}
