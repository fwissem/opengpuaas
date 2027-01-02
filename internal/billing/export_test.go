package billing

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func TestDecimalRounding(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"0", "0.000000"},
		{"10", "10.000000"},
		{"1/3", "0.333333"},
		{"2/3", "0.666667"},
		{"123456789/1000", "123456.789000"},
		{"1/2000000", "0.000000"}, // 0.0000005: half to even, down to 0
		{"3/2000000", "0.000002"}, // 0.0000015: up to the even 2
		{"5/2000000", "0.000002"}, // 0.0000025: down to the even 2
		{"7/2000000", "0.000004"}, // 0.0000035: up to the even 4
		{"5000001/10000000", "0.500000"},
		{"-5/2000000", "-0.000002"},
		{"-1/3", "-0.333333"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			if got := decimal(rat(t, tc.in)); got != tc.want {
				t.Errorf("decimal(%s) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}
}

// exportRows are an hour at 0.5 that ended in December and an open,
// unpriced, measured interval whose text cells start with formula
// characters.
func exportRows(t *testing.T) []Row {
	t.Helper()
	priced := redAttrs()
	priced.Weights = Weights{PerGBHour: weight(t, "0.5"), From: t0.Add(-time.Hour)}
	closed := closedRecord("uid-1", "ns-a", 20*gi, 0, priced, t0, t0.Add(time.Hour))
	closed.EndReason, closed.Written = v1alpha1.UsageEndDeleted, t0.Add(time.Hour)
	closed.Node = "worker-gpu-1"
	odd := Attrs{Team: "+team", Organisation: "@org", Level: "-1", Kind: v1alpha1.KindLifetime}
	open := closedRecord("uid-2", "ns-b", gi, 0, odd, t0, time.Time{})
	open.Model = "=HYPERLINK(\"x\")"
	open.Intervals[0].CloseReason = ""
	open.Intervals[0].GPUSecondsAtStart = i64(0)
	return Rows([]Record{closed, open}, MonthOf(t0), t0.Add(30*time.Minute))
}

const intervalsHeader = "month,namespace,reservation,reservation_uid,pool,model,kind,level,team,organisation,start,end,hours," +
	"memory_bytes,cards,gb_hours,card_hours,cost_per_gb_hour,cost_per_card_hour,price_from,cost_units,used_gpu_hours," +
	"close_reason,end_reason,estimated,node,flag,recorded_hours,possible_hours"

func TestWriteCSV(t *testing.T) {
	var buf bytes.Buffer
	e := Export{Month: MonthOf(t0), GeneratedAt: t0, WithOrganisation: true}
	if err := e.WriteCSV(&buf, exportRows(t)); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Count(out, "\r\n") != 3 || strings.Count(out, "\n") != 3 || !strings.HasSuffix(out, "\r\n") {
		t.Fatalf("line ends are not CRLF: %q", out)
	}
	if strings.HasPrefix(out, "\xef\xbb\xbf") {
		t.Error("the CSV starts with a BOM")
	}
	recs, err := csv.NewReader(strings.NewReader(out)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(recs[0], ","); got != intervalsHeader {
		t.Fatalf("header\n%s\nwant\n%s", got, intervalsHeader)
	}
	want := []string{"2026-12", "ns-a", "r-uid-1", "uid-1", "gpu-a", "SIM-A", "Timed", "default", "red", "north",
		"2026-12-03T10:00:00Z", "2026-12-03T11:00:00Z", "1.000000", "21474836480", "0", "20.000000", "0.000000",
		"0.500000", "", "2026-12-03T09:00:00Z", "10.000000", "", "Released", "Deleted", "false", "worker-gpu-1", "", "", ""}
	if got := strings.Join(recs[1], "|"); got != strings.Join(want, "|") {
		t.Errorf("closed row\n%s\nwant\n%s", got, strings.Join(want, "|"))
	}
	open := recs[2]
	for i, want := range map[int]string{
		5: `'=HYPERLINK("x")`, 7: "'-1", 8: "'+team", 9: "'@org", 11: "", 12: "0.500000", 20: "", 21: "",
	} {
		if open[i] != want {
			t.Errorf("open row column %s = %q, want %q", recs[0][i], open[i], want)
		}
	}

	buf.Reset()
	e.WithOrganisation = false
	if err := e.WriteCSV(&buf, exportRows(t)); err != nil {
		t.Fatal(err)
	}
	if header, _, _ := strings.Cut(buf.String(), "\r\n"); strings.Contains(header, "organisation") || strings.Contains(buf.String(), "north") {
		t.Errorf("an organisation without the key: %q", buf.String())
	}
}

func TestCSVFormulaGuard(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"equals", "=1+1", "'=1+1"},
		{"plus", "+1", "'+1"},
		{"minus", "-1", "'-1"},
		{"at", "@a", "'@a"},
		{"tab", "\tx", "'\tx"},
		{"carriage return", "\rx", "'\rx"},
		{"plain", "plain", "plain"},
		{"empty", "", ""},
		{"equals inside", "a=b", "a=b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := GuardCell(tc.in); got != tc.want {
				t.Errorf("GuardCell(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestWriteJSON(t *testing.T) {
	var buf bytes.Buffer
	e := Export{Month: MonthOf(t0), GeneratedAt: t0.Add(1500 * time.Millisecond), WithOrganisation: true}
	if err := e.WriteJSON(&buf, exportRows(t)); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Month       string           `json:"month"`
		GeneratedAt string           `json:"generatedAt"`
		Rows        []map[string]any `json:"rows"`
	}
	dec := json.NewDecoder(&buf)
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if doc.Month != "2026-12" || doc.GeneratedAt != "2026-12-03T10:00:01Z" || len(doc.Rows) != 2 {
		t.Fatalf("document %+v", doc)
	}
	closed, open := doc.Rows[0], doc.Rows[1]
	if closed["cost_units"] != json.Number("10.000000") || closed["organisation"] != "north" || closed["estimated"] != false ||
		closed["memory_bytes"] != json.Number("21474836480") || closed["end"] != "2026-12-03T11:00:00Z" {
		t.Errorf("closed row %v", closed)
	}
	if open["end"] != nil || open["cost_units"] != nil || open["used_gpu_hours"] != nil || open["model"] != `=HYPERLINK("x")` {
		t.Errorf("open row %v", open)
	}
	if len(closed) != strings.Count(intervalsHeader, ",")+1 {
		t.Errorf("row keys %d, want %d", len(closed), strings.Count(intervalsHeader, ",")+1)
	}

	buf.Reset()
	e.WithOrganisation = false
	if err := e.WriteJSON(&buf, exportRows(t)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "organisation") || strings.Contains(buf.String(), "north") {
		t.Errorf("an organisation without the key: %s", buf.String())
	}
}

func TestWriteLines(t *testing.T) {
	priced := redAttrs()
	priced.Weights = Weights{PerGBHour: weight(t, "0.5"), From: t0}
	rs := []Record{
		closedRecord("a", "ns-a", 20*gi, 0, priced, t0, t0.Add(time.Hour)),
		closedRecord("b", "ns-b", 20*gi, 0, redAttrs(), t0, t0.Add(time.Hour)),
	}
	lines := Figures(rs, MonthOf(t0), t0.Add(time.Hour), func(k Key) Key { return Key{Team: k.Team, Organisation: k.Organisation} })
	e := Export{Month: MonthOf(t0), GeneratedAt: t0}

	var buf bytes.Buffer
	if err := e.WriteLinesCSV(&buf, lines); err != nil {
		t.Fatal(err)
	}
	wantCSV := "month,team,namespace,pool,model,kind,level,gb_hours,card_hours,cost_units,unpriced_gb_hours,used_gpu_hours,used_measured,not_charged_gb_hours,not_charged_card_hours\r\n" +
		"2026-12,red,,,,,,40.000000,0.000000,10.000000,20.000000,,false,0.000000,0.000000\r\n"
	if buf.String() != wantCSV {
		t.Errorf("lines CSV\n%q\nwant\n%q", buf.String(), wantCSV)
	}

	buf.Reset()
	e.WithOrganisation = true
	if err := e.WriteLinesJSON(&buf, lines); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Month string           `json:"month"`
		Rows  []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Month != "2026-12" || len(doc.Rows) != 1 || doc.Rows[0]["organisation"] != "north" || doc.Rows[0]["cost_units"] != 10.0 ||
		doc.Rows[0]["used_measured"] != false || doc.Rows[0]["used_gpu_hours"] != nil {
		t.Errorf("lines JSON %s", buf.String())
	}
}
