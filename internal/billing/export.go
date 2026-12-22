package billing

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Export writes the rows or lines of one month as CSV (RFC 4180: UTF-8
// without BOM, a header row, commas, CRLF) or JSON
// ({"month", "generatedAt", "rows"}). Numbers have 6 decimals, rounded half
// to even; times are RFC 3339 UTC. Without the organisation key no
// organisation column or field is written.
//
// The columns of the money (currency, amount) are written when the site has
// a currency or something in the file has one: a site without prices in a
// currency keeps the file it had. A report line with amounts in several
// currencies is one row for each, and its other figures are on the first
// only, so that every column can be added up.
//
// An administrator's interval has the list price and, in the last columns,
// the factor of its level and what its team has off: all new columns come
// together, as soon as one is needed. A user's has what an hour costs him,
// all included, since the last change of it, and no column tells what is
// included.
type Export struct {
	Month            Month
	GeneratedAt      time.Time // JSON only
	WithOrganisation bool
	// Currency tells that the site has a currency.
	Currency bool
	// Admin: the reader is an administrator.
	Admin bool
}

// WriteCSV writes the interval rows as CSV.
func (e Export) WriteCSV(w io.Writer, rows []Row) error {
	e = e.forRows(rows)
	return writeCSV(w, e.rowCells(Row{}), e.rowCells, rows)
}

// WriteJSON writes the interval rows as JSON.
func (e Export) WriteJSON(w io.Writer, rows []Row) error {
	e = e.forRows(rows)
	return writeJSON(w, e, e.rowCells, rows)
}

// WriteLinesCSV writes the report lines as CSV.
func (e Export) WriteLinesCSV(w io.Writer, lines []Line) error {
	e, lines = e.forLines(lines)
	return writeCSV(w, e.lineCells(NewLine(Key{})), e.lineCells, lines)
}

// WriteLinesJSON writes the report lines as JSON.
func (e Export) WriteLinesJSON(w io.Writer, lines []Line) error {
	e, lines = e.forLines(lines)
	return writeJSON(w, e, e.lineCells, lines)
}

// WriteFinanceCSV writes the file for a ledger: one row for each team,
// organisation and currency of lines, which are grouped by the first two. The
// hours of a team are on its first row only, and a team without any price has
// a row without an amount, so that every column can be added up and nobody is
// missing. GeneratedAt tells whether the month is over, so final. A file that
// has cost units has a last column for them: they are not money.
func (e Export) WriteFinanceCSV(w io.Writer, lines []Line) error {
	_, lines = e.forLines(lines)
	units := slices.ContainsFunc(lines, func(l Line) bool { return l.Cost != nil })
	final := "yes"
	if e.GeneratedAt.Before(e.Month.End()) {
		final = "no"
	}
	cells := func(l Line) []cell {
		currency, amount := l.oneAmount()
		out := []cell{
			{"month", e.Month.String(), textCell},
			{"final", final, textCell},
			{"team", l.Team, textCell},
			{"organisation", l.Organisation, textCell},
			{"currency", currency, textCell},
			{"amount", decimal(amount), numberCell},
			{"gb_hours", decimal(l.GBHours()), numberCell},
			{"card_hours", decimal(l.CardHours()), numberCell},
			{"unpriced_gb_hours", decimal(l.UnpricedGBHours()), numberCell},
			{"not_charged_gb_hours", decimal(l.NotChargedGBHours()), numberCell},
			{"generated_at", rfc3339(e.GeneratedAt), timeCell},
		}
		if units {
			out = append(out, cell{"cost_units", decimal(l.Cost), numberCell})
		}
		return e.withoutOrganisation(out)
	}
	return writeCSV(w, cells(NewLine(Key{})), cells, lines)
}

// oneAmount is the amount of a line that forLines made, which has one at
// most.
func (l Line) oneAmount() (currency string, amount *big.Rat) {
	for c, a := range l.Amounts {
		return c, a
	}
	return "", nil
}

// forRows is e with the columns that rows need.
func (e Export) forRows(rows []Row) Export {
	e.Currency = e.Currency || slices.ContainsFunc(rows, func(r Row) bool {
		w := r.Weights
		return w.Currency != "" || e.Admin && (w.Factor != nil || !w.DiscountFrom.IsZero())
	})
	return e
}

// forLines is e with the columns that lines need, and lines with at most one
// currency each.
func (e Export) forLines(lines []Line) (Export, []Line) {
	out := make([]Line, 0, len(lines))
	for _, l := range lines {
		currencies := slices.Sorted(maps.Keys(l.Amounts))
		if len(currencies) == 0 {
			out = append(out, l)
			continue
		}
		e.Currency = true
		for i, c := range currencies {
			one := l
			if i > 0 {
				one = NewLine(l.Key)
				one.UsedMeasured = l.UsedMeasured
			}
			one.Amounts = map[string]*big.Rat{c: l.Amounts[c]}
			out = append(out, one)
		}
	}
	return e, out
}

// money are the last cells of a row or line: an amount and its currency,
// empty without one.
func (e Export) money(currency string, amount *big.Rat) []cell {
	if !e.Currency {
		return nil
	}
	if amount == nil {
		currency = ""
	}
	return []cell{{"currency", currency, textCell}, {"amount", decimal(amount), numberCell}}
}

type cellKind int

const (
	textCell   cellKind = iota // a string; guarded against formulas in CSV
	timeCell                   // RFC 3339, or empty (JSON null)
	numberCell                 // a decimal or an integer, or empty (JSON null)
	flagCell                   // true or false
)

type cell struct {
	name, value string
	kind        cellKind
}

func (e Export) rowCells(r Row) []cell {
	hours := new(big.Rat).SetFrac64(r.Seconds, 3600)
	var usedHours *big.Rat
	if r.UsedGPUSeconds != nil {
		usedHours = new(big.Rat).SetFrac64(*r.UsedGPUSeconds, 3600)
	}
	l := Line{ByteSeconds: big.NewInt(r.Memory), CardSeconds: big.NewInt(int64(r.Cards))}
	l.ByteSeconds.Mul(l.ByteSeconds, big.NewInt(r.Seconds))
	l.CardSeconds.Mul(l.CardSeconds, big.NewInt(r.Seconds))
	// An interval that is not charged has 0 in every figure to add up, and
	// what it recorded apart.
	var flag string
	var recorded, possible *big.Rat
	switch {
	case r.Impossible:
		flag, recorded, possible = FlagImpossibleHours, big.NewRat(r.Recorded, 3600), big.NewRat(r.Possible, 3600)
		if r.WrongEnd {
			flag = FlagWrongDates
		}
	case r.NotChecked:
		flag = FlagNotChecked
	}
	w := r.Weights
	perGB, perCard := weightCell(w.PerGBHour), weightCell(w.PerCardHour)
	last := e.money(w.Currency, r.Amount)
	from := w.From
	switch {
	case !e.Admin:
		perGB, perCard = w.effectiveCell(w.PerGBHour), w.effectiveCell(w.PerCardHour)
		if !from.IsZero() { // of a price: hours without one have no date either
			from = later(from, w.DiscountFrom)
		}
	case e.Currency:
		var percent string
		if w.Discount != nil {
			percent = w.Discount.String()
		}
		last = append(last, cell{"level_factor", weightCell(w.Factor), numberCell}, cell{"discount_percent", percent, numberCell},
			cell{"discount_from", rfc3339(w.DiscountFrom), timeCell})
	}
	return e.withoutOrganisation(append([]cell{
		{"month", e.Month.String(), textCell},
		{"namespace", r.Namespace, textCell},
		{"reservation", r.Reservation, textCell},
		{"reservation_uid", string(r.UID), textCell},
		{"pool", r.Pool, textCell},
		{"model", r.Model, textCell},
		{"kind", string(r.Kind), textCell},
		{"level", r.Level, textCell},
		{"team", r.Team, textCell},
		{"organisation", r.Organisation, textCell},
		{"start", rfc3339(r.Start), timeCell},
		{"end", rfc3339(r.End), timeCell},
		{"hours", decimal(hours), numberCell},
		{"memory_bytes", strconv.FormatInt(r.Memory, 10), numberCell},
		{"cards", strconv.FormatInt(int64(r.Cards), 10), numberCell},
		{"gb_hours", decimal(l.GBHours()), numberCell},
		{"card_hours", decimal(l.CardHours()), numberCell},
		{"cost_per_gb_hour", perGB, numberCell},
		{"cost_per_card_hour", perCard, numberCell},
		{"price_from", rfc3339(from), timeCell},
		{"cost_units", decimal(r.Cost), numberCell},
		{"used_gpu_hours", decimal(usedHours), numberCell},
		{"close_reason", string(r.CloseReason), textCell},
		{"end_reason", string(r.EndReason), textCell},
		{"estimated", strconv.FormatBool(r.Estimated), flagCell},
		// Last, so the columns before keep their positions (decision 38).
		{"node", r.Node, textCell},
		{"flag", flag, textCell},
		{"recorded_hours", decimal(recorded), numberCell},
		{"possible_hours", decimal(possible), numberCell},
	}, last...))
}

// The values of the flag column: more hours than the reservation can have
// held, not charged; an end before the start, so that the hours held are
// missing; hours that nothing can check any more, charged.
const (
	FlagImpossibleHours = "impossible_hours"
	FlagWrongDates      = "wrong_dates"
	FlagNotChecked      = "not_checked"
)

func (e Export) lineCells(l Line) []cell {
	var used *big.Rat
	if l.UsedMeasured {
		used = new(big.Rat).SetFrac64(l.UsedGPUSeconds, 3600)
	}
	currency, amount := l.oneAmount()
	return e.withoutOrganisation(append([]cell{
		{"month", e.Month.String(), textCell},
		{"team", l.Team, textCell},
		{"organisation", l.Organisation, textCell},
		{"namespace", l.Namespace, textCell},
		{"pool", l.Pool, textCell},
		{"model", l.Model, textCell},
		{"kind", l.Kind, textCell},
		{"level", l.Level, textCell},
		{"gb_hours", decimal(l.GBHours()), numberCell},
		{"card_hours", decimal(l.CardHours()), numberCell},
		{"cost_units", decimal(l.Cost), numberCell},
		{"unpriced_gb_hours", decimal(new(big.Rat).SetFrac(l.UnpricedByteSeconds, byteSecPerGB)), numberCell},
		{"used_gpu_hours", decimal(used), numberCell},
		{"used_measured", strconv.FormatBool(l.UsedMeasured), flagCell},
		{"not_charged_gb_hours", decimal(l.NotChargedGBHours()), numberCell},
		{"not_charged_card_hours", decimal(new(big.Rat).SetFrac(l.NotChargedCardSeconds, secondsPerH)), numberCell},
	}, e.money(currency, amount)...))
}

func (e Export) withoutOrganisation(cells []cell) []cell {
	if e.WithOrganisation {
		return cells
	}
	out := cells[:0]
	for _, c := range cells {
		if c.name != "organisation" {
			out = append(out, c)
		}
	}
	return out
}

// writeCSV writes the names of header, then the cells of each item.
func writeCSV[T any](w io.Writer, header []cell, cellsOf func(T) []cell, items []T) error {
	cw := csv.NewWriter(w)
	cw.UseCRLF = true
	names := make([]string, 0, len(header))
	for _, c := range header {
		names = append(names, c.name)
	}
	if err := cw.Write(names); err != nil {
		return err
	}
	for _, it := range items {
		cells := cellsOf(it)
		values := make([]string, 0, len(cells))
		for _, c := range cells {
			v := c.value
			if c.kind == textCell {
				v = GuardCell(v)
			}
			values = append(values, v)
		}
		if err := cw.Write(values); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// writeJSON writes {"month", "generatedAt", "rows"}, a row being an object of
// the cells of an item.
func writeJSON[T any](w io.Writer, e Export, cellsOf func(T) []cell, items []T) error {
	rows := make([]map[string]any, 0, len(items))
	for _, it := range items {
		cells := cellsOf(it)
		row := make(map[string]any, len(cells))
		for _, c := range cells {
			row[c.name] = c.jsonValue()
		}
		rows = append(rows, row)
	}
	return json.NewEncoder(w).Encode(struct {
		Month       string           `json:"month"`
		GeneratedAt string           `json:"generatedAt"`
		Rows        []map[string]any `json:"rows"`
	}{e.Month.String(), rfc3339(e.GeneratedAt), rows})
}

// GuardCell keeps a spreadsheet from reading a text cell of a CSV file as a
// formula. Every CSV the product writes uses it.
func GuardCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func weightCell(w *Weight) string {
	if w == nil {
		return ""
	}
	return decimal(w.rat())
}

// effectiveCell is what a list price of w costs, all included.
func (w Weights) effectiveCell(list *Weight) string {
	if list == nil {
		return ""
	}
	return decimal(w.effective(list.rat()))
}

// Decimal writes r as the files do, for a page: 6 decimals, rounded half to
// even (N4); "" for nil.
func Decimal(r *big.Rat) string { return decimal(r) }

// Cents writes an amount of money for a page: 2 decimals, rounded half to
// even from the exact amount; "" for nil.
func Cents(r *big.Rat) string { return decimals(r, 2) }

// decimal writes r with 6 decimals, rounded half to even; "" for nil.
func decimal(r *big.Rat) string { return decimals(r, 6) }

// decimals writes r with n decimals, at least one, rounded half to even; ""
// for nil.
func decimals(r *big.Rat, n int) string {
	if r == nil {
		return ""
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
	q, m := new(big.Int).QuoRem(new(big.Int).Mul(r.Num(), scale), r.Denom(), new(big.Int))
	twice := new(big.Int).Lsh(new(big.Int).Abs(m), 1)
	if c := twice.Cmp(r.Denom()); c > 0 || c == 0 && q.Bit(0) == 1 {
		q.Add(q, big.NewInt(int64(r.Sign())))
	}
	digits := new(big.Int).Abs(q).String()
	if len(digits) <= n {
		digits = strings.Repeat("0", n+1-len(digits)) + digits
	}
	s := digits[:len(digits)-n] + "." + digits[len(digits)-n:]
	if q.Sign() < 0 {
		s = "-" + s
	}
	return s
}

// jsonValue is the cell as JSON: empty times and numbers are null, numbers
// keep their decimals.
func (c cell) jsonValue() any {
	switch c.kind {
	case timeCell:
		if c.value == "" {
			return nil
		}
	case numberCell:
		if c.value == "" {
			return nil
		}
		return json.Number(c.value)
	case flagCell:
		return c.value == "true"
	}
	return c.value
}
