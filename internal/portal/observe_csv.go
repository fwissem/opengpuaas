package portal

import (
	"bytes"
	"cmp"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// The CSV files of the Observe pages (F3): the tables as shown, with the same
// filters. Written as the billing files are (RFC 4180, a header, CRLF, times
// in RFC 3339 UTC, the same guard against formulas).

const (
	// maxCSVTextChars bounds a text cell.
	maxCSVTextChars = 1024
	// maxFilterChars bounds a filter in the log: a node's name fits.
	maxFilterChars = 253
	// csvNoDataColumn is the last column of every file: why a cell is empty.
	csvNoDataColumn = "no_data_reason"
)

// observeFilter are the filters of the Observe pages; "" is no filter. Pool
// is the pool's object name.
type observeFilter struct{ Node, Model, Pool, Team string }

// csvCell is a cell: its value, or why there is none.
type csvCell struct{ value, missing string }

// csvText is a text cell, on one line and guarded against formulas; empty
// text is an empty cell with nothing to explain.
func csvText(s string) csvCell {
	s = cleanText(s, maxCSVTextChars)
	if strings.IndexAny(s, "＝＋－＠") == 0 {
		// Some spreadsheets read the full-width signs = + - @ as the plain ones.
		return csvCell{value: "'" + s}
	}
	return csvCell{value: billing.GuardCell(s)}
}

// csvTime is a time with its zone; missing says why when t is zero.
func csvTime(t time.Time, missing string) csvCell {
	if t.IsZero() {
		return csvNoData(missing)
	}
	return csvCell{value: t.UTC().Format(time.RFC3339)}
}

// csvNumber is a figure that was read; 0 is a figure, no data is csvNoData.
func csvNumber[T int | int32 | int64](n T) csvCell {
	return csvCell{value: strconv.FormatInt(int64(n), 10)}
}

// csvNoData is a figure that is not known: an empty cell, never 0, whose
// reason goes to the last column.
func csvNoData(why string) csvCell { return csvCell{missing: cmp.Or(why, "not known")} }

// writeObserveCSV writes the header and the rows, and adds the column
// no_data_reason: "temperature: activity source is off; power: ...".
func writeObserveCSV(w io.Writer, columns []string, rows [][]csvCell) error {
	cw := csv.NewWriter(w)
	cw.UseCRLF = true
	if err := cw.Write(append(columns[:len(columns):len(columns)], csvNoDataColumn)); err != nil {
		return err
	}
	for n, row := range rows {
		if len(row) != len(columns) {
			return fmt.Errorf("row %d has %d cells, the file has %d columns", n+1, len(row), len(columns))
		}
		record := make([]string, 0, len(row)+1)
		var missing []string
		for i, column := range columns {
			c := row[i]
			record = append(record, c.value)
			if c.missing != "" {
				missing = append(missing, column+": "+c.missing)
			}
		}
		record = append(record, csvText(strings.Join(missing, "; ")).value)
		if err := cw.Write(record); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// problemsCSV is the Problems list as a file. A list that was cut ends with a
// line that says so.
func problemsCSV(l problemList) (columns []string, rows [][]csvCell) {
	columns = []string{"level", "problem", "fix", "since", "node", "card", "pool", "model", "team", "namespace", "reservation",
		"count", "from_event"}
	for _, p := range l.Rows {
		count, fromEvent := csvText(""), "no"
		if p.Count > 0 {
			count = csvNumber(p.Count)
		}
		if p.FromEvent {
			fromEvent = "yes"
		}
		rows = append(rows, []csvCell{csvText(p.Level.String()), csvText(p.What), csvText(p.Fix), csvTime(p.Since, "start not known"),
			csvText(p.Node), csvText(p.Card), csvText(p.Pool), csvText(p.Model), csvText(p.Team), csvText(p.Namespace),
			csvText(p.Reservation), count, csvText(fromEvent)})
	}
	if l.Total > len(l.Rows) {
		cut := make([]csvCell, len(columns))
		cut[1] = csvText(fmt.Sprintf("Only the first %d of %d problems are in this file", len(l.Rows), l.Total))
		rows = append(rows, cut)
	}
	return columns, rows
}

// observeTable names a table of the Observe pages, for its file and its log
// line: one of the constants, never a request's text.
type observeTable string

const observeTableProblems observeTable = "problems"

// sendObserveCSV answers a table as a file and logs the download with the
// administrator and the filters: one line, whose values the log's handler
// quotes and which hold no control character. The caller has checked that id
// is an administrator.
func (s *Server) sendObserveCSV(w http.ResponseWriter, r *http.Request, id auth.Identity, table observeTable, f observeFilter,
	columns []string, rows [][]csvCell) {
	var file bytes.Buffer
	if err := writeObserveCSV(&file, columns, rows); err != nil {
		s.log.Error("writing an Observe file failed", "table", string(table), "error", err)
		s.refuseInternal(w, r)
		return
	}
	s.log.Info("admin CSV download", "admin", id.User, "table", string(table), "rows", len(rows),
		"filterNode", cleanText(f.Node, maxFilterChars), "filterModel", cleanText(f.Model, maxFilterChars),
		"filterPool", cleanText(f.Pool, maxFilterChars), "filterTeam", cleanText(f.Team, maxFilterChars))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		`attachment; filename="opengpuaas-`+string(table)+"-"+s.now().UTC().Format(time.DateOnly)+`.csv"`)
	if _, err := w.Write(file.Bytes()); err != nil {
		s.log.Error("sending an Observe file failed", "table", string(table), "error", err)
	}
}
