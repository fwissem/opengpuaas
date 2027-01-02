package portal

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// "Download CSV" of the Observe pages (F3): each table as a file, from the
// reads of its page, with the filters of its page and within its bounds. What
// the page says beside the table (a pool left out, a failed read) is a line
// at the end of the file.
const (
	routeObserveModelsCSV   = "/admin/observe/models.csv"
	routeObserveOutsideCSV  = "/admin/observe/outside.csv"
	routeObserveCardsCSV    = "/admin/observe/cards.csv"
	routeObserveProblemsCSV = "/admin/observe/problems.csv"
	routeObserveSlicesCSV   = routeObserveCard + "/slices.csv"
	routeObserveEventsCSV   = routeObserveCard + "/events.csv"

	// maxProblemsFile bounds the lines of the problems' file.
	maxProblemsFile = 2000
)

// The tables, for the files' names and the log.
const (
	observeTableModels  observeTable = "models"
	observeTableOutside observeTable = "nodes-outside"
	observeTableCards   observeTable = "cards"
	observeTableSlices  observeTable = "card-slices"
	observeTableEvents  observeTable = "card-events"
)

// csvFigure is a reading as a number without its unit, which the column says.
func csvFigure(x reading, why string) csvCell {
	if why != "" || x.Value == "" {
		return csvNoData(why + x.Why) // one or the other
	}
	number, _, _ := strings.Cut(x.Value, nbsp)
	return csvText(number)
}

func csvYesNo(yes bool) csvCell {
	if yes {
		return csvText("yes")
	}
	return csvText("no")
}

// csvNotes are lines that hold a note each, in the column at.
func csvNotes(columns []string, at int, notes []string) [][]csvCell {
	var out [][]csvCell
	for _, n := range notes {
		row := make([]csvCell, len(columns))
		row[at] = csvText(n)
		out = append(out, row)
	}
	return out
}

// refuseFile answers 400 for a filter or a page that is not valid: a file of
// everything must not pass for a filtered one.
func (s *Server) refuseFile(w http.ResponseWriter, r *http.Request, back, backText string) {
	s.refuse(w, r, refusal{code: http.StatusBadRequest, plain: "bad request", title: "No file for these filters",
		text: "A filter of the address is not valid. Open the page, choose the filters again and download the file from there.",
		back: back, backText: backText})
}

// handleObserveFile serves the table of an Observe page as a file.
func (s *Server) handleObserveFile(table observeTable) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if table == observeTableSlices || table == observeTableEvents {
			s.sendCardFile(w, r, table)
			return
		}
		p, f, cards, ok := s.observed(w, r, routeObserve)
		if !ok {
			return
		}
		if table == observeTableCards {
			cards = p.turnTo(r.URL.Query(), cards)
		}
		if p.Form.Problem != "" {
			s.refuseFile(w, r, routeObserve, "Back to the fleet overview")
			return
		}
		var columns []string
		var rows [][]csvCell
		notes, at := p.Notes, 0
		switch table {
		case observeTableModels:
			columns, rows = modelsCSV(fleetModels(cards))
		case observeTableOutside:
			columns, rows = outsideCSV(p.Outside)
		case observeTableCards:
			columns, rows = cardsCSV(s.cardRows(r.Context(), cards, f.off))
			if len(cards) < p.Matching {
				notes = append(notes[:len(notes):len(notes)], "Only cards "+strconv.Itoa(p.From)+" to "+strconv.Itoa(p.To)+" of "+strconv.Itoa(p.Matching)+" are in this file")
			}
		case observeTableProblems:
			list := s.problems(r.Context(), f, cards, p.Form.observeFilter, maxProblemsFile)
			columns, rows = problemsCSV(list.list)
			notes, at = append(notes[:len(notes):len(notes)], list.Missing...), 1
		}
		id, _ := auth.FromContext(r.Context())
		s.sendObserveCSV(w, r, id, table, p.Form.observeFilter, columns, append(rows, csvNotes(columns, at, notes)...))
	}
}

// sendCardFile answers a table of a card's page.
func (s *Server) sendCardFile(w http.ResponseWriter, r *http.Request, table observeTable) {
	_, d, ok := s.observedCard(w, r)
	if !ok {
		return
	}
	var columns, notes []string
	var rows [][]csvCell
	if table == observeTableSlices {
		columns, rows = slicesCSV(d.Slices)
	} else {
		columns, rows = eventsCSV(d.Events)
		if d.EventsProblem != "" {
			notes = append(notes, d.EventsProblem)
		}
		if d.EventsCapped != "" {
			notes = append(notes, d.EventsCapped)
		}
	}
	id, _ := auth.FromContext(r.Context())
	s.sendObserveCSV(w, r, id, table, observeFilter{}, columns, append(rows, csvNotes(columns, 0, notes)...))
}

func modelsCSV(models []fleetModel) (columns []string, rows [][]csvCell) {
	columns = []string{"model", "nodes", "cards", "whole", "sliced", "slices_per_size"}
	for _, m := range models {
		rows = append(rows, []csvCell{csvText(m.Model), csvNumber(m.Nodes), csvNumber(m.Cards), csvNumber(m.Whole), csvNumber(m.Sliced), csvText(m.Slices)})
	}
	return columns, rows
}

func outsideCSV(nodes []outsideNode) (columns []string, rows [][]csvCell) {
	columns = []string{"node", "gpus", "model", "state", "reservations_left", "figures"}
	known := func(s string) csvCell {
		if s == "" {
			return csvNoData("")
		}
		return csvText(s)
	}
	for i := range nodes {
		n := &nodes[i]
		rows = append(rows, []csvCell{csvText(n.Name), known(n.GPUs), known(n.Model), csvText(strings.TrimSpace(n.Phase + " " + n.Outside)),
			csvText(strings.Join(n.Left, ", ")), csvText(n.FiguresText())})
	}
	return columns, rows
}

func cardsCSV(cards []cardRow) (columns []string, rows [][]csvCell) {
	columns = []string{"card", "node", "pool", "model", "in_slices", "holders", "compute_percent", "memory_used_gb", "temperature_celsius", "power_watts",
		"read_at", "last_xid", "memory_errors", "health", "last_change"}
	for i := range cards {
		c := &cards[i]
		holders := make([]string, 0, len(c.Holders))
		for _, a := range c.holders() {
			holders = append(holders, a.Namespace+"/"+a.Name)
		}
		xid := csvText("none")
		switch {
		case c.Errors.Code > 0:
			xid = csvNumber(c.Errors.Code)
		case c.Errors.Xid.Value == "":
			xid = csvNoData(c.Errors.Xid.Why)
		}
		words := func(x reading) csvCell {
			if x.Value == "" {
				return csvNoData(x.Why)
			}
			return csvText(x.Value)
		}
		health := "Healthy"
		switch {
		case c.Health != "":
			health = "Unhealthy: " + c.Health
		case c.Withdrawn():
			health = "In maintenance"
		case c.Maintenance != "":
			health = "Healthy, maintenance from " + c.Maintenance
		}
		f := &c.Figures
		rows = append(rows, []csvCell{csvText("Card " + strconv.Itoa(c.Number)), csvText(c.NodeName()), csvText(c.Title), csvText(c.Model), csvYesNo(c.Sliced),
			csvText(strings.Join(holders, ", ")), csvFigure(f.Compute, f.Why), csvFigure(f.Memory, f.Why), csvFigure(f.Temperature, f.Why),
			csvFigure(f.Power, f.Why), csvTime(f.At, f.Why), xid, words(c.Errors.ECC), csvText(health), words(c.Changed)})
	}
	return columns, rows
}

func slicesCSV(slices []sliceRow) (columns []string, rows [][]csvCell) {
	columns = []string{"slice", "state", "team", "namespace", "reservation", "compute_percent", "memory_used_gb", "read_at"}
	for i := range slices {
		x := &slices[i]
		f := &x.Figures
		rows = append(rows, []csvCell{csvText(x.Size), csvText(x.State), csvText(x.Team), csvText(x.Namespace), csvText(x.Name),
			csvFigure(f.Compute, f.Why), csvFigure(f.Memory, f.Why), csvTime(f.At, f.Why)})
	}
	return columns, rows
}

func eventsCSV(events []eventView) (columns []string, rows [][]csvCell) {
	columns = []string{"when", "reservation", "type", "what", "details", "count", "other_source"}
	for i := range events {
		e := &events[i]
		what := e.Reason
		if !e.Unverified {
			what = eventWords(e.Reason)
		}
		rows = append(rows, []csvCell{csvTime(e.When, ""), csvText(e.Object), csvText(e.Type), csvText(what), csvText(inGB(e.Message)), csvNumber(e.Count),
			csvYesNo(e.Unverified)})
	}
	return columns, rows
}
