package billing

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Export writes the rows or lines of one month as CSV (RFC 4180: UTF-8
// without BOM, a header row, commas, CRLF) or JSON
// ({"month", "generatedAt", "rows"}). Numbers have 6 decimals, rounded half
// to even; times are RFC 3339 UTC. Without the organisation key no
// organisation column or field is written.
type Export struct {
	Month            Month
	GeneratedAt      time.Time // JSON only
	WithOrganisation bool
}

// WriteCSV writes the interval rows as CSV.
func (e Export) WriteCSV(w io.Writer, rows []Row) error {
	return writeCSV(w, e.rowCells(Row{}), e.rowCells, rows)
}

// WriteJSON writes the interval rows as JSON.
func (e Export) WriteJSON(w io.Writer, rows []Row) error { return writeJSON(w, e, e.rowCells, rows) }

// WriteLinesCSV writes the report lines as CSV.
func (e Export) WriteLinesCSV(w io.Writer, lines []Line) error {
	return writeCSV(w, e.lineCells(NewLine(Key{})), e.lineCells, lines)
}

// WriteLinesJSON writes the report lines as JSON.
func (e Export) WriteLinesJSON(w io.Writer, lines []Line) error {
	return writeJSON(w, e, e.lineCells, lines)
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
	return e.withoutOrganisation([]cell{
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
		{"cost_per_gb_hour", weightCell(r.Weights.PerGBHour), numberCell},
		{"cost_per_card_hour", weightCell(r.Weights.PerCardHour), numberCell},
		{"price_from", rfc3339(r.Weights.From), timeCell},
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
	})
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
	return e.withoutOrganisation([]cell{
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
	})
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
	return decimal(new(big.Rat).SetFrac64(int64(*w), weightScale))
}

// Decimal writes r as the files do, for a page: 6 decimals, rounded half to
// even (N4); "" for nil.
func Decimal(r *big.Rat) string { return decimal(r) }

// decimal writes r with 6 decimals, rounded half to even; "" for nil.
func decimal(r *big.Rat) string {
	if r == nil {
		return ""
	}
	q, m := new(big.Int).QuoRem(new(big.Int).Mul(r.Num(), weightDenom), r.Denom(), new(big.Int))
	twice := new(big.Int).Lsh(new(big.Int).Abs(m), 1)
	if c := twice.Cmp(r.Denom()); c > 0 || c == 0 && q.Bit(0) == 1 {
		q.Add(q, big.NewInt(int64(r.Sign())))
	}
	digits := new(big.Int).Abs(q).String()
	if len(digits) < 7 {
		digits = strings.Repeat("0", 7-len(digits)) + digits
	}
	s := digits[:len(digits)-6] + "." + digits[len(digits)-6:]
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
