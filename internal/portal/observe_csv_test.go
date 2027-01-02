package portal

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// rightToLeft is the override that makes a text read as another one.
var rightToLeft = string(rune(0x202E))

func TestWriteObserveCSV(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 21, 14, 5, 0, 0, time.FixedZone("CET", 3600))
	var buf bytes.Buffer
	err := writeObserveCSV(&buf, []string{"node", "read_at", "temperature", "power"}, [][]csvCell{
		{csvText("gpu-1"), csvTime(at, "never read"), csvNumber(0), csvNumber(int64(71))},
		{csvText("=HYPERLINK(\"http://x\")"), csvTime(time.Time{}, "never read"), csvNoData("activity source is off"), csvNoData("")},
		{csvText(" \n@SUM(A1)" + rightToLeft + "\r\nnext"), csvTime(at, ""), csvNumber(1), csvNumber(2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\r\n") {
		t.Error("the lines do not end in CRLF")
	}
	got, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"node", "read_at", "temperature", "power", "no_data_reason"},
		// A real 0 is written; the time carries its zone.
		{"gpu-1", "2026-12-21T13:05:00Z", "0", "71", ""},
		// No data is an empty cell with its reason, never 0; a formula is guarded.
		{"'=HYPERLINK(\"http://x\")", "", "", "", "read_at: never read; temperature: activity source is off; power: not known"},
		{"'@SUM(A1) next", "2026-12-21T13:05:00Z", "1", "2", ""},
	}
	if !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestCSVText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "a=b", "a=b"},
		{"the billing guard", "-1", "'-1"},
		{"a full-width sign", "＝1+1", "'＝1+1"},
		{"a full-width at", "＠SUM(A1)", "'＠SUM(A1)"},
		{"too long", strings.Repeat("é", 5000), strings.Repeat("é", maxCSVTextChars)},
	} {
		if got := csvText(tc.in).value; got != tc.want {
			t.Errorf("%s: %.40q (%d bytes), want %.40q", tc.name, got, len(got), tc.want)
		}
	}
}

// TestWriteObserveCSVGuardsTheReason: the added column is a text like another.
func TestWriteObserveCSVGuardsTheReason(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := writeObserveCSV(&buf, []string{"=a"}, [][]csvCell{{csvNoData("x\ny")}}); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "=a,no_data_reason\r\n,'=a: x y\r\n" {
		t.Errorf("file %q", got)
	}
}

func TestWriteObserveCSVRefusesAShortRow(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := writeObserveCSV(&buf, []string{"a", "b"}, [][]csvCell{{csvText("x")}}); err == nil {
		t.Error("a row of 1 cell under 2 columns was accepted")
	}
}

func TestProblemsCSV(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	columns, rows := problemsCSV(problemList{Total: 5, Rows: []problem{
		{Reason: "MemoryErrors", What: "A card is unhealthy", Fix: "Do this.", Level: levelError, Node: "gpu-1", Card: "card 2",
			Pool: "+A100", poolName: "gpu-a.example.com", Since: since},
		{Reason: problemMemoryErrors, What: "Memory errors", Fix: "Do that.", Level: levelWarning, Team: "red", Namespace: "red-1",
			Reservation: "train", Count: 3, FromEvent: true},
	}})
	var buf bytes.Buffer
	if err := writeObserveCSV(&buf, columns, rows); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "gpu-a.example.com") {
		t.Error("the class name is in the file")
	}
	recs, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 4 {
		t.Fatalf("%d lines, want the header, 2 problems and the line that says the file is cut: %q", len(recs), recs)
	}
	cell := func(row int, column string) string {
		i := slices.Index(recs[0], column)
		if i < 0 {
			t.Fatalf("no column %q in %q", column, recs[0])
		}
		return recs[row][i]
	}
	for _, tc := range []struct {
		row          int
		column, want string
	}{
		{1, "level", "Error"}, {1, "node", "gpu-1"}, {1, "card", "card 2"}, {1, "pool", "'+A100"}, {1, "since", "2026-12-21T09:00:00Z"},
		{1, "count", ""}, {1, "from_event", "no"}, {1, "no_data_reason", ""},
		{2, "level", "Warning"}, {2, "count", "3"}, {2, "from_event", "yes"}, {2, "team", "red"}, {2, "namespace", "red-1"},
		{2, "reservation", "train"}, {2, "since", ""}, {2, "no_data_reason", "since: start not known"},
		{3, "problem", "Only the first 2 of 5 problems are in this file"},
	} {
		if got := cell(tc.row, tc.column); got != tc.want {
			t.Errorf("row %d, %s = %q, want %q", tc.row, tc.column, got, tc.want)
		}
	}
}

// TestSendObserveCSV: the file is an attachment, and the download leaves one
// log line with the administrator and the filters, which no filter text can
// forge or split, with either handler of slog.
func TestSendObserveCSV(t *testing.T) {
	t.Parallel()
	forged := "x\"\n{\"msg\":\"admin CSV download\",\"admin\":\"someone-else\"}\r\nmsg=forged admin=other" + rightToLeft
	for name, handler := range map[string]func(*bytes.Buffer) slog.Handler{
		"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
		"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ts := newTestServer(t)
			var logs bytes.Buffer
			ts.srv.log = slog.New(handler(&logs))
			rec := httptest.NewRecorder()
			ts.srv.sendObserveCSV(rec, httptest.NewRequest(http.MethodGet, "/x", nil), auth.Identity{User: "root"}, observeTableProblems,
				observeFilter{Node: forged, Model: strings.Repeat("m", 5000), Pool: "gpu-a", Team: "red"},
				[]string{"node"}, [][]csvCell{{csvText("gpu-1")}})
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/csv; charset=utf-8" ||
				!strings.HasPrefix(rec.Header().Get("Content-Disposition"), `attachment; filename="opengpuaas-problems-`) ||
				!strings.Contains(rec.Body.String(), "gpu-1") {
				t.Errorf("answer %d %v %q", rec.Code, rec.Header(), rec.Body.String())
			}
			out := logs.String()
			if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
				t.Fatalf("%d lines in the log, want 1", strings.Count(out, "\n"))
			}
			if len(out) > 1500 || strings.Contains(out, rightToLeft) {
				t.Errorf("the filters are not bounded and cleaned: %d bytes", len(out))
			}
			if name == "text" {
				if !strings.Contains(out, " admin=root ") || !strings.Contains(out, ` table=problems `) {
					t.Errorf("log line %q", out)
				}
				return
			}
			var line map[string]any
			if err := json.Unmarshal([]byte(out), &line); err != nil {
				t.Fatal(err)
			}
			if line["msg"] != "admin CSV download" || line["admin"] != "root" || line["table"] != "problems" ||
				line["filterPool"] != "gpu-a" || line["filterTeam"] != "red" || line["rows"] != float64(1) {
				t.Errorf("log line %v", line)
			}
			if node, _ := line["filterNode"].(string); !strings.HasPrefix(node, `x" {"msg"`) {
				t.Errorf("filterNode %q", node)
			}
		})
	}
}

// TestSendObserveCSVCleansEveryFilter: no filter goes to the log as sent.
func TestSendObserveCSVCleansEveryFilter(t *testing.T) {
	t.Parallel()
	ts := newTestServer(t)
	raw := "a\n" + rightToLeft + strings.Repeat("b", 1000)
	ts.srv.sendObserveCSV(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil), auth.Identity{User: "root"},
		observeTableProblems, observeFilter{Node: raw, Model: raw, Pool: raw, Team: raw}, []string{"node"}, nil)
	var line map[string]any
	if err := json.Unmarshal(ts.logs.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	want := "a " + strings.Repeat("b", maxFilterChars-2)
	for _, key := range []string{"filterNode", "filterModel", "filterPool", "filterTeam"} {
		if line[key] != want {
			t.Errorf("%s = %.60q", key, line[key])
		}
	}
}

// TestSendObserveCSVBadRow: a file that cannot be written whole is not sent
// in part, and is not logged as a download.
func TestSendObserveCSVBadRow(t *testing.T) {
	t.Parallel()
	ts := newTestServer(t)
	rec := httptest.NewRecorder()
	ts.srv.sendObserveCSV(rec, httptest.NewRequest(http.MethodGet, "/x", nil), auth.Identity{User: "root"}, observeTableProblems,
		observeFilter{}, []string{"a", "b"}, [][]csvCell{{csvText("x")}})
	if rec.Code != http.StatusInternalServerError || strings.Contains(ts.logs.String(), "admin CSV download") {
		t.Errorf("answer %d, log %q", rec.Code, ts.logs.String())
	}
}
