package charts

import (
	"encoding/xml"
	"errors"
	"html/template"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var day0 = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)

// memoryChart is a day of four 6-hour slots: 10 GB twice, no reading, 20 GB.
func memoryChart() Line {
	return Line{
		ID: "mem-1", Caption: "GPU memory used, GB, last 24 hours (UTC)", Title: "GPU memory used by team-b/one",
		Name: "GPU memory used", Unit: "GB", Scale: 1024, Top: 20,
		From: day0, To: day0.Add(24 * time.Hour), Now: day0.Add(24 * time.Hour),
		Data:  Series{Start: day0, Step: 6 * time.Hour, Values: []int32{10240, 10240, NoReading, 20480}},
		Rules: []Rule{{Value: 20, Label: "Reserved 20 GB"}},
		Marks: []Mark{
			{At: day0.Add(9 * time.Hour), Label: "Flagged idle 09:00 UTC"},
			{At: day0.Add(30 * time.Hour), Label: "Ends 06:00 UTC", Release: true}, // outside the window
		},
	}
}

// wellFormed fails t unless s parses as XML (the SVG and its figure are
// written so that it does).
func wellFormed(t *testing.T, s string) {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(s))
	for {
		_, err := d.Token()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatalf("not well-formed: %v\n%s", err, s)
		}
	}
}

// knownClasses are the classes charts.css styles.
var knownClasses = map[string]bool{
	"chart": true, "chart-legend": true, "key": true, "key-line": true, "key-limit": true, "key-mark": true, "key-release": true,
	"grid": true, "axis": true, "axis-end": true, "axis-mid": true, "line": true, "limit": true, "mark": true, "mark-release": true,
	"ahead": true, "sparkline": true, "spark": true,
	"chart-table": true, "table": true, "table-compact": true, "num": true, "muted": true,
	// The administrator charts (decision 38, pull request (c)).
	"area-held": true, "area-idle": true, "area-free": true, "area-unavailable": true, "area-unmeasured": true, "key-unmeasured": true,
	"key-held": true, "key-idle": true, "key-free": true, "key-unavailable": true,
	"series-1": true, "series-2": true, "series-3": true, "key-series-1": true, "key-series-2": true, "key-series-3": true,
	"line-2": true, "line-3": true, "key-line-2": true, "key-line-3": true,
	"span-unhealthy": true, "span-maintenance": true, "key-unhealthy": true, "key-maintenance": true,
	"hbar": true, "key-hbar": true, "ref": true, "key-ref": true,
}

func checkMarkup(t *testing.T, s string) {
	t.Helper()
	wellFormed(t, s)
	if strings.Contains(s, "style=") || strings.Contains(s, "<script") {
		t.Errorf("a style attribute or a script (CSP):\n%s", s)
	}
	for _, m := range regexp.MustCompile(`class="([^"]*)"`).FindAllStringSubmatch(s, -1) {
		for _, c := range strings.Fields(m[1]) {
			if !knownClasses[c] {
				t.Errorf("unknown class %q", c)
			}
		}
	}
}

func TestLineHTML(t *testing.T) {
	t.Parallel()
	got := string(memoryChart().HTML())
	checkMarkup(t, got)
	for _, want := range []string{
		`<figure class="chart"><figcaption>GPU memory used, GB, last 24 hours (UTC)</figcaption>`,
		`<svg width="440" height="180" viewBox="0 0 440 180" role="img" aria-labelledby="mem-1-t mem-1-d">`,
		`<title id="mem-1-t">GPU memory used by team-b/one</title>`,
		// The figures in words for a screen reader.
		`<desc id="mem-1-d">GPU memory used, GB, 4 Dec, 00:00 UTC to 5 Dec, 00:00 UTC: peak 20 at 4 Dec, 18:00 UTC, average 13.3 over 3 readings; no reading in 1 of 4 slots. Reserved 20 GB. Flagged idle 09:00 UTC.</desc>`,
		// Three gridlines and their values, the unit in the caption.
		`<line class="grid" x1="36" y1="156" x2="440" y2="156"/><text class="axis axis-end" x="30" y="160">0</text>`,
		`<line class="grid" x1="36" y1="88" x2="440" y2="88"/><text class="axis axis-end" x="30" y="92">10</text>`,
		`<line class="grid" x1="36" y1="20" x2="440" y2="20"/><text class="axis axis-end" x="30" y="24">20</text>`,
		// The reserved size, dashed (named in the legend).
		`<line class="limit" x1="36" y1="20" x2="440" y2="20"/>`,
		// Steps, a gap where there is no reading.
		`<path class="line" d="M36 88H238M339 20H440"/>`,
		// The mark inside the window; the one after it is not drawn.
		`<line class="mark" x1="187.5" y1="20" x2="187.5" y2="156"/>`,
		// Times on the axis, UTC.
		`<text class="axis axis-mid" x="137" y="174">06:00</text>`,
		`<text class="axis axis-mid" x="238" y="174">12:00</text>`,
		`<text class="axis axis-mid" x="339" y="174">18:00</text>`,
		// A legend in words beside a line style, never colour alone.
		`<ul class="chart-legend"><li><span class="key key-line"></span>GPU memory used</li><li><span class="key key-limit"></span>Reserved 20 GB</li><li><span class="key key-mark"></span>Flagged idle 09:00 UTC</li></ul></figure>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s\n%s", want, got)
		}
	}
	// No label in the plot: they collide with the series and each other.
	for _, lack := range []string{"mark-release", "Ends 06:00", `class="ahead"`, `<text class="note`} {
		if strings.Contains(got, lack) {
			t.Errorf("has %s", lack)
		}
	}
}

// The part of the window after now is shaded, and a release in it is drawn.
func TestLineAhead(t *testing.T) {
	t.Parallel()
	c := memoryChart()
	c.Now = day0.Add(18 * time.Hour)
	c.Marks = []Mark{{At: day0.Add(21 * time.Hour), Label: "Release 21:00 UTC", Release: true}}
	got := string(c.HTML())
	checkMarkup(t, got)
	for _, want := range []string{
		`<rect class="ahead" x="339" y="20" width="101" height="136"/>`,
		`<line class="mark-release" x1="389.5" y1="20" x2="389.5" y2="156"/>`,
		`<li><span class="key key-release"></span>Release 21:00 UTC</li>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s\n%s", want, got)
		}
	}
}

// A value above the least top raises the axis; a percent chart keeps 100.
func TestLineTop(t *testing.T) {
	t.Parallel()
	c := memoryChart()
	c.Top, c.Rules = 8, nil
	if got := string(c.HTML()); !strings.Contains(got, `<text class="axis axis-end" x="30" y="24">20</text>`) {
		t.Errorf("the top is not the highest reading:\n%s", got)
	}
	// Above the least top, the axis ends on a round figure.
	w := Line{ID: "w", Name: "power", Unit: "W", From: day0, To: day0.Add(24 * time.Hour), Now: day0.Add(24 * time.Hour),
		Data: Series{Start: day0, Step: time.Hour, Values: []int32{664}}}
	if got := string(w.HTML()); !strings.Contains(got, `y="24">700</text>`) || !strings.Contains(got, `y="92">350</text>`) {
		t.Errorf("the top is not round:\n%s", got)
	}
	u := Line{ID: "u", Name: "GPU use", Unit: "%", Top: 100, From: day0, To: day0.Add(24 * time.Hour), Now: day0.Add(24 * time.Hour),
		Data:  Series{Start: day0, Step: 12 * time.Hour, Values: []int32{35, 0}},
		Rules: []Rule{{Value: 1, Label: "Below 1 % counts as no activity"}}}
	got := string(u.HTML())
	checkMarkup(t, got)
	for _, want := range []string{
		`<text class="axis axis-end" x="30" y="24">100</text>`,
		`<line class="limit" x1="36" y1="154.6" x2="440" y2="154.6"/>`,
		`<li><span class="key key-limit"></span>Below 1 % counts as no activity</li>`,
		`<path class="line" d="M36 108.4H238V156H440"/>`,
		"peak 35 at 4 Dec, 00:00 UTC, average 17.5 over 2 readings.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s\n%s", want, got)
		}
	}
}

// Fourteen days are labelled by the day; text is escaped.
func TestLineDaysAndEscaping(t *testing.T) {
	t.Parallel()
	c := Line{ID: "d", Name: "<b>", Unit: "%", Top: 100, From: day0, To: day0.Add(14 * 24 * time.Hour), Now: day0.Add(14 * 24 * time.Hour),
		Data: Series{Start: day0, Step: time.Hour, Values: []int32{5}}}
	got := string(c.HTML())
	checkMarkup(t, got)
	if !strings.Contains(got, ">7 Dec</text>") || strings.Contains(got, ":00</text>") {
		t.Errorf("no day labels:\n%s", got)
	}
	if strings.Contains(got, "<b>") || !strings.Contains(got, "&lt;b&gt;") {
		t.Errorf("not escaped:\n%s", got)
	}
}

func TestTableHTML(t *testing.T) {
	t.Parallel()
	c := memoryChart()
	tab := Table{
		Start: day0, Step: 6 * time.Hour, From: c.From, To: c.To,
		Columns: []Column{
			{Name: "GPU memory used", Unit: "GB", Scale: 1024, Values: c.Data.Values},
			{Name: "GPU use", Unit: "%", Values: []int32{35, 35, NoReading, 0}},
		},
		Time: func(t time.Time) template.HTML { return template.HTML(t.Format("15:04")) },
		Note: "A reading every 6 h.",
	}
	got := string(tab.HTML())
	checkMarkup(t, got)
	want := `<details class="chart-table"><summary>Show as table</summary><table class="table table-compact">` +
		`<thead><tr><th scope="col">From</th><th scope="col">To</th><th scope="col" class="num">GPU memory used, GB</th><th scope="col" class="num">GPU use, %</th></tr></thead><tbody>` +
		// One row per span of equal readings.
		`<tr><td>00:00</td><td>12:00</td><td class="num">10</td><td class="num">35</td></tr>` +
		`<tr><td>12:00</td><td>18:00</td><td class="num">–</td><td class="num">–</td></tr>` +
		`<tr><td>18:00</td><td>00:00</td><td class="num">20</td><td class="num">0</td></tr>` +
		`</tbody></table><p class="muted">A reading every 6 h.</p></details>`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// The table holds the chart's figures: its highest memory cell is the peak
// the chart says, and every reading of the window is in a row.
func TestTableSameFiguresAsChart(t *testing.T) {
	t.Parallel()
	c := memoryChart()
	tab := Table{Start: c.Data.Start, Step: c.Data.Step, From: c.From, To: c.To,
		Columns: []Column{{Name: "m", Unit: "GB", Scale: c.Scale, Values: c.Data.Values}},
		Time:    func(t time.Time) template.HTML { return template.HTML(t.Format(time.RFC3339)) }}
	cells := regexp.MustCompile(`<td class="num">([^<]*)</td>`).FindAllStringSubmatch(string(tab.HTML()), -1)
	var got []string
	for _, m := range cells {
		got = append(got, m[1])
	}
	if strings.Join(got, " ") != "10 – 20" {
		t.Errorf("cells %q", got)
	}
	if !strings.Contains(string(c.HTML()), "peak 20 at") {
		t.Error("the chart's peak is not the table's")
	}
}

func TestSparkline(t *testing.T) {
	t.Parallel()
	got := string(Sparkline([]int32{0, 50, NoReading, 100}, 100))
	checkMarkup(t, got)
	want := `<svg class="sparkline" width="96" height="24" viewBox="0 0 96 24" aria-hidden="true" focusable="false">` +
		`<path class="spark" d="M0 23H24V12H48M72 1H96"/></svg>`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got := Sparkline([]int32{NoReading, NoReading}, 100); got != "" {
		t.Errorf("no reading draws %q", got)
	}
}

// A second series is drawn dashed and named in the legend; shaded spans
// mark a card's states on the time axis, each named once.
func TestLineExtraAndSpans(t *testing.T) {
	t.Parallel()
	c := memoryChart()
	c.Extra = []Named{{Name: "Second", Data: Series{Start: day0, Step: 6 * time.Hour, Values: []int32{5120, 5120, 5120, 5120}}}}
	c.Spans = []Span{
		{From: day0.Add(6 * time.Hour), To: day0.Add(12 * time.Hour), Label: "Unhealthy"},
		{From: day0.Add(12 * time.Hour), To: day0.Add(18 * time.Hour), Label: "In maintenance", Maintenance: true},
		{From: day0.Add(18 * time.Hour), To: day0.Add(30 * time.Hour), Label: "Unhealthy"}, // clipped to the window
	}
	got := string(c.HTML())
	checkMarkup(t, got)
	for _, want := range []string{
		`<path class="line-2" d="M36 122H440"/>`,
		`<rect class="span-unhealthy" x="137" y="20" width="101" height="136"/>`,
		`<rect class="span-maintenance" x="238" y="20" width="101" height="136"/>`,
		`<rect class="span-unhealthy" x="339" y="20" width="101" height="136"/>`,
		`<li><span class="key key-line"></span>GPU memory used</li><li><span class="key key-line-2"></span>Second</li>`,
		`<li><span class="key key-unhealthy"></span>Unhealthy</li><li><span class="key key-maintenance"></span>In maintenance</li>`,
		"Second: peak 5 at 4 Dec, 00:00 UTC, average 5 over 4 readings.",
		"Unhealthy 4 Dec, 06:00 UTC to 4 Dec, 12:00 UTC.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s\n%s", want, got)
		}
	}
	if n := strings.Count(got, `key-unhealthy`); n != 1 {
		t.Errorf("Unhealthy named %d times in the legend", n)
	}
}

// capacityChart is a day of four 6-hour slots of 20 GB: half held, then a
// quarter of it idle, an hour without a sample, then all free.
func capacityChart() Area {
	return Area{ID: "cap-a", Caption: "Capacity, GB, last 24 hours (UTC)", Title: "Capacity of pool A", Unit: "GB", Scale: 1024,
		From: day0, To: day0.Add(24 * time.Hour), Start: day0, Step: 6 * time.Hour,
		Bands: []Band{
			{Name: "Held and active", Class: "area-held", Values: []int32{10240, 10240, NoReading, 0}},
			{Name: "Held and idle", Class: "area-idle", Values: []int32{0, 5120, NoReading, 0}},
			{Name: "Free", Class: "area-free", Values: []int32{10240, 5120, NoReading, 20480}},
		}}
}

func TestAreaHTML(t *testing.T) {
	t.Parallel()
	got := string(capacityChart().HTML())
	checkMarkup(t, got)
	for _, want := range []string{
		`<figure class="chart"><figcaption>Capacity, GB, last 24 hours (UTC)</figcaption>`,
		`<title id="cap-a-t">Capacity of pool A</title>`,
		`<desc id="cap-a-d">GB, 4 Dec, 00:00 UTC to 5 Dec, 00:00 UTC: at 4 Dec, 18:00 UTC, Held and active 0; Held and idle 0; Free 20; total 20. No reading in 1 of 4 slots.</desc>`,
		`<text class="axis axis-end" x="30" y="24">20</text>`,
		// Each band stacked on the ones below it, as steps; a gap without a sample.
		`<path class="area-held" d="M36 88H238V156H36ZM339 156H440V156H339Z"/>`,
		`<path class="area-idle" d="M36 88H137V54H238V88H36ZM339 156H440V156H339Z"/>`,
		`<path class="area-free" d="M36 20H238V54H137V88H36ZM339 20H440V156H339Z"/>`,
		`<text class="axis axis-mid" x="137" y="174">06:00</text>`,
		// The legend top band first, as the stack reads.
		`<ul class="chart-legend"><li><span class="key key-free"></span>Free</li><li><span class="key key-idle"></span>Held and idle</li><li><span class="key key-held"></span>Held and active</li></ul></figure>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s\n%s", want, got)
		}
	}
}

// The top band's upper edge is the total: the bands sum to it in every slot.
func TestAreaBandsSumToTotal(t *testing.T) {
	t.Parallel()
	c := capacityChart()
	c.Bands = c.Bands[:2]
	// Without the free band the top is 15 GB: the axis follows the total.
	if got := string(c.HTML()); !strings.Contains(got, `<text class="axis axis-end" x="30" y="24">15</text>`) ||
		!strings.Contains(got, `<path class="area-idle" d="M36 65.3H137V20H238V65.3H36Z`) {
		t.Errorf("the top is not the total:\n%s", got)
	}
}

func TestBarsHTML(t *testing.T) {
	t.Parallel()
	c := Bars{ID: "ref", Caption: "Requests refused per day, by reason (UTC days)", Title: "Requests refused", Unit: "requests",
		Start: day0, Step: 24 * time.Hour, Bands: []Band{
			{Name: "QuotaExceeded", Class: "series-1", Values: []int32{2, 0, 1}},
			{Name: "Other reasons", Class: "series-2", Values: []int32{1, 0, 0}},
		}}
	got := string(c.HTML())
	checkMarkup(t, got)
	for _, want := range []string{
		`<desc id="ref-d">requests per day, 4 Dec to 6 Dec (UTC): total 4; QuotaExceeded 3; Other reasons 1; highest 3 on 4 Dec.</desc>`,
		// An even top, so the middle line is a whole count.
		`<text class="axis axis-end" x="30" y="24">4</text>`, `<text class="axis axis-end" x="30" y="92">2</text>`,
		`<rect class="series-1" x="91.3" y="88" width="24" height="68"/>`,
		`<rect class="series-2" x="91.3" y="54" width="24" height="34"/>`,
		`<rect class="series-1" x="360.7" y="122" width="24" height="34"/>`,
		// The days a line over the same days labels (ticks), not the first.
		`<text class="axis axis-mid" x="238" y="174">5 Dec</text>`,
		`<ul class="chart-legend"><li><span class="key key-series-2"></span>Other reasons</li><li><span class="key key-series-1"></span>QuotaExceeded</li></ul>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s\n%s", want, got)
		}
	}
	// A day of zero draws nothing.
	if n := strings.Count(got, "<rect "); n != 3 {
		t.Errorf("%d bars, want 3", n)
	}
}

func TestHBarsHTML(t *testing.T) {
	t.Parallel()
	c := HBars{ID: "gbh", Caption: "GB-hours this month, pool A", Title: "GB-hours per team in pool A", Name: "GB-hours",
		RefLabel: "Quota × hours so far", Bars: []Bar{{Label: "team-a", Value: 12.5, Ref: 40, HasRef: true}, {Label: "<b>", Value: 30}}}
	got := string(c.HTML())
	checkMarkup(t, got)
	for _, want := range []string{
		`<svg width="440" height="90" viewBox="0 0 440 90" role="img" aria-labelledby="gbh-t gbh-d">`,
		`<desc id="gbh-d">GB-hours: team-a 12.5, Quota × hours so far 40; &lt;b&gt; 30.</desc>`,
		`<text class="axis axis-end" x="114" y="36">team-a</text>`,
		`<rect class="hbar" x="120" y="25" width="87.5" height="14"/>`,
		`<text class="axis" x="213.5" y="36">12.5</text>`,
		`<line class="ref" x1="400" y1="22" x2="400" y2="41"/>`,
		`<rect class="hbar" x="120" y="49" width="210" height="14"/>`,
		`<line class="grid" x1="260" y1="20" x2="260" y2="68"/><text class="axis axis-mid" x="260" y="84">20</text>`,
		`<ul class="chart-legend"><li><span class="key key-hbar"></span>GB-hours</li><li><span class="key key-ref"></span>Quota × hours so far</li></ul>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s\n%s", want, got)
		}
	}
	if n := strings.Count(got, `class="ref"`); n != 1 {
		t.Errorf("%d reference marks, want the one bar's", n)
	}
}

func TestGridHTML(t *testing.T) {
	t.Parallel()
	g := Grid{Columns: []string{"Team", "GB-hours", "Quota × hours so far"},
		Rows: []GridRow{{Head: "team-a", Cells: []string{"12.500000", "40"}}, {Head: "<i>x</i>", Cells: []string{"<b>", ""}}},
		Note: "Hours so far this month."}
	got := string(g.HTML())
	checkMarkup(t, got)
	want := `<details class="chart-table"><summary>Show as table</summary><table class="table table-compact"><thead><tr>` +
		`<th scope="col">Team</th><th scope="col" class="num">GB-hours</th><th scope="col" class="num">Quota × hours so far</th></tr></thead><tbody>` +
		`<tr><th scope="row">team-a</th><td class="num">12.500000</td><td class="num">40</td></tr>` +
		`<tr><th scope="row"><i>x</i></th><td class="num">&lt;b&gt;</td><td class="num">–</td></tr>` +
		`</tbody></table><p class="muted">Hours so far this month.</p></details>`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// A table names its chart in its summary when a page shows several.
func TestTableLabel(t *testing.T) {
	t.Parallel()
	tab := Table{Label: "capacity", Start: day0, Step: time.Hour, From: day0, To: day0.Add(time.Hour),
		Columns: []Column{{Name: "m", Unit: "GB", Values: []int32{1}}}, Time: func(time.Time) template.HTML { return "t" }}
	if got := string(tab.HTML()); !strings.HasPrefix(got, `<details class="chart-table"><summary>Show capacity as table</summary>`) {
		t.Errorf("got %s", got)
	}
	g := Grid{Label: "refusals <b>", Columns: []string{"Day"}}
	if got := string(g.HTML()); !strings.HasPrefix(got, `<details class="chart-table"><summary>Show refusals &lt;b&gt; as table</summary>`) {
		t.Errorf("got %s", got)
	}
}

// A window without a span draws nothing; a sparkline without a top lies flat
// on its baseline.
func TestZeroSpanAndTop(t *testing.T) {
	t.Parallel()
	c := memoryChart()
	c.To = c.From
	if got := c.HTML(); got != "" {
		t.Errorf("a zero span draws %q", got)
	}
	got := string(Sparkline([]int32{0, 5}, 0))
	checkMarkup(t, got)
	if !strings.Contains(got, `d="M0 23H48V23H96"`) {
		t.Errorf("a zero top is not flat: %s", got)
	}
}

// axisLabels are the texts of a chart's x axis, in order.
func axisLabels(svg string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`<text class="axis axis-mid" x="[^"]*" y="174">([^<]*)</text>`).FindAllStringSubmatch(svg, -1) {
		out = append(out, m[1])
	}
	return out
}

// TestDayTicksDoNotDependOnTheWindowStart (F21): two charts of the same
// 30 days that start a day apart label the same days, so paired charts
// never read 17 Nov on one and 18 Nov on the other.
func TestDayTicksDoNotDependOnTheWindowStart(t *testing.T) {
	t.Parallel()
	a := day0.Add(-30 * 24 * time.Hour)
	got := map[time.Time]bool{}
	for _, tk := range ticks(a, a.Add(30*24*time.Hour)) {
		got[tk] = true
	}
	shared := 0
	for _, tk := range ticks(a.Add(24*time.Hour), a.Add(31*24*time.Hour)) {
		if got[tk] {
			shared++
		}
	}
	if shared < 4 {
		t.Errorf("windows a day apart share %d day ticks, want at least 4", shared)
	}
}

// TestBarsAndLineLabelTheSameDays (F21): the days of a per-day bar chart and
// of a line chart over the same range are the same days.
func TestBarsAndLineLabelTheSameDays(t *testing.T) {
	t.Parallel()
	const n = 30
	values := make([]int32, n)
	for i := range values {
		values[i] = int32(i + 1)
	}
	step := 24 * time.Hour
	bars := string(Bars{ID: "b", Caption: "c", Title: "t", Unit: "u", Start: day0, Step: step,
		Bands: []Band{{Name: "n", Class: "series-1", Values: values}}}.HTML())
	line := string(Line{ID: "l", Caption: "c", Title: "t", Name: "n", Unit: "u", From: day0, To: day0.Add(n * step),
		Data: Series{Start: day0, Step: step, Values: values}}.HTML())
	if got, want := axisLabels(bars), axisLabels(line); len(want) == 0 || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("bars label %v, the line over the same days %v", got, want)
	}
}

// TestSmallValuesKeepAVisibleBar (F21): a non-zero value is never drawn
// thinner than minBar, however large the scale; a zero draws nothing, and
// the exact value stays in the figures (desc, the value text, the table).
func TestSmallValuesKeepAVisibleBar(t *testing.T) {
	t.Parallel()
	h := string(HBars{ID: "g", Caption: "c", Title: "t", Name: "GB-hours", Bars: []Bar{{Label: "big", Value: 15000}, {Label: "small", Value: 3.6}, {Label: "none"}}}.HTML())
	widths := regexp.MustCompile(`<rect class="hbar" x="120" y="\d+" width="([\d.]+)"`).FindAllStringSubmatch(h, -1)
	if len(widths) != 3 {
		t.Fatalf("%d bars, want 3:\n%s", len(widths), h)
	}
	if w, _ := strconv.ParseFloat(widths[1][1], 64); w < minBar {
		t.Errorf("a bar of 3.6 against 15000 is %s px wide, want at least %d", widths[1][1], minBar)
	}
	if widths[2][1] != "0" {
		t.Errorf("a bar of 0 is %s px wide, want 0", widths[2][1])
	}
	if !strings.Contains(h, ">3.6</text>") || !strings.Contains(h, "small 3.6") {
		t.Errorf("the exact value 3.6 is not in the text:\n%s", h)
	}
	v := string(Bars{ID: "v", Caption: "c", Title: "t", Unit: "u", Start: day0, Step: 24 * time.Hour,
		Bands: []Band{{Name: "n", Class: "series-1", Values: []int32{1000, 1, 0}}}}.HTML())
	hs := regexp.MustCompile(`<rect class="series-1" x="[\d.]+" y="[\d.]+" width="[\d.]+" height="([\d.]+)"`).FindAllStringSubmatch(v, -1)
	if len(hs) != 2 {
		t.Fatalf("%d bars, want 2:\n%s", len(hs), v)
	}
	if h, _ := strconv.ParseFloat(hs[1][1], 64); h < minBar {
		t.Errorf("a bar of 1 against 1000 is %s px high, want at least %d", hs[1][1], minBar)
	}
}

// TestBarsLabelShortRangesAndOtherZones (review of F21): a per-day chart of
// one or two days still labels its first day, and a Start in another zone
// labels the same days as one in UTC.
func TestBarsLabelShortRangesAndOtherZones(t *testing.T) {
	t.Parallel()
	bars := func(start time.Time, n int) string {
		values := make([]int32, n)
		for i := range values {
			values[i] = 1
		}
		return string(Bars{ID: "b", Caption: "c", Title: "t", Unit: "u", Start: start, Step: 24 * time.Hour,
			Bands: []Band{{Name: "n", Class: "series-1", Values: values}}}.HTML())
	}
	for _, n := range []int{1, 2} {
		if got := axisLabels(bars(day0, n)); len(got) == 0 || got[0] != "4 Dec" {
			t.Errorf("%d day(s): labels %v, want the first day, 4 Dec, labelled", n, got)
		}
	}
	zone := time.FixedZone("UTC+1", 3600)
	if utc, local := axisLabels(bars(day0, 30)), axisLabels(bars(day0.In(zone), 30)); len(utc) == 0 || strings.Join(utc, ",") != strings.Join(local, ",") {
		t.Errorf("a start in another zone labels %v, in UTC %v", local, utc)
	}
}
