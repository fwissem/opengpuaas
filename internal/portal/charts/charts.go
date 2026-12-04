// Package charts draws the portal's charts (decision 38) as inline SVG the
// server writes: a fixed viewBox, classes only (the CSP forbids style
// attributes; charts.css colours them from the console's tokens, so the
// theme switch re-themes them), a title and a description for a screen
// reader, a legend in words, and the same figures as a table. No script, no
// library: a page with charts works with JavaScript off.
//
// The markup follows the dark console's chart conventions: classes grid,
// axis, axis-end, axis-mid, line, limit, mark, mark-release, ahead, note,
// note-subtle; legend keys key-line, key-limit, key-mark, key-release.
package charts

import (
	"html/template"
	"math"
	"strconv"
	"strings"
	"time"
)

// NoReading is a slot without a reading (the usage history's -1).
const NoReading int32 = -1

// The geometry of a line chart: the viewBox, the plot inside it and the
// baseline of the time labels.
const (
	width, height = 440, 180
	plotLeft      = 36
	plotRight     = 440
	plotTop       = 20
	plotBottom    = 156
	labelY        = 174
)

// Series is a columnar series: slot i starts at Start + i*Step and holds
// Values[i], or NoReading.
type Series struct {
	Start  time.Time
	Step   time.Duration
	Values []int32
}

// at is the start of slot i.
func (s Series) at(i int) time.Time { return s.Start.Add(time.Duration(i) * s.Step) }

// Line is a step chart of one series over a time window, with horizontal
// reference lines and vertical marks.
type Line struct {
	// ID is unique on the page: the ids of the title and the description.
	ID string
	// Caption says what, the unit and the window, above the chart; Title
	// what and whose, for a screen reader.
	Caption, Title string
	// Name is the series' name (legend, description); Unit its unit.
	Name, Unit string
	// Scale is the stored value per unit (1024: MiB to GB); 0 is 1.
	Scale float64
	// Top is the least top of the y axis, in Unit; a higher reading raises it.
	Top float64
	// From and To are the window; the part after Now is shaded as ahead.
	From, To, Now time.Time
	Data          Series
	Rules         []Rule
	Marks         []Mark
}

// Rule is a dashed horizontal line at Value (in the chart's unit), labelled.
type Rule struct {
	Value float64
	Label string
}

// Mark is a vertical line at a time, labelled; Release draws it as the
// scheduled release. A mark outside the window is not drawn.
type Mark struct {
	At      time.Time
	Label   string
	Release bool
}

// scale is the stored value per unit.
func scale(s float64) float64 {
	if s == 0 {
		return 1
	}
	return s
}

// num writes v with at most one decimal.
func num(v float64) string {
	return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
}

// when writes a time in a description: "4 Dec, 18:00 UTC" (never a page
// time, which the page writes as a <time>).
func when(t time.Time) string { return t.UTC().Format("2 Jan, 15:04 UTC") }

// HTML is the chart: a figure with its caption, the SVG and the legend.
// Empty when To is not after From: a window without a span has no axis.
func (c Line) HTML() template.HTML {
	if !c.To.After(c.From) {
		return ""
	}
	esc := template.HTMLEscapeString
	sc := scale(c.Scale)
	span := float64(c.To.Sub(c.From))
	x := func(t time.Time) float64 {
		return plotLeft + float64(t.Sub(c.From))/span*(plotRight-plotLeft)
	}
	// The slots of the window, clipped to it; the figures of the readings.
	var slots []slot
	readings, sum, peak, peakAt := 0, 0.0, math.Inf(-1), time.Time{}
	for i, v := range c.Data.Values {
		t0, t1 := c.Data.at(i), c.Data.at(i+1)
		if !t1.After(c.From) || !t0.Before(c.To) {
			continue
		}
		slots = append(slots, slot{maxTime(t0, c.From), minTime(t1, c.To), v})
		if v == NoReading {
			continue
		}
		f := float64(v) / sc
		readings++
		sum += f
		if f > peak {
			peak, peakAt = f, t0
		}
	}
	top := c.Top
	if peak > top {
		// Up to the next half of its power of ten: 664 is 700, 13 is 15.
		step := math.Max(1, math.Pow(10, math.Floor(math.Log10(peak)))/2)
		top = math.Ceil(peak/step) * step
	}
	if top <= 0 {
		top = 1
	}
	y := func(v float64) float64 {
		return plotBottom - math.Min(math.Max(v, 0), top)/top*(plotBottom-plotTop)
	}

	var b strings.Builder
	b.WriteString(`<figure class="chart"><figcaption>` + esc(c.Caption) + `</figcaption>`)
	b.WriteString(`<svg width="` + strconv.Itoa(width) + `" height="` + strconv.Itoa(height) + `" viewBox="0 0 ` +
		strconv.Itoa(width) + ` ` + strconv.Itoa(height) + `" role="img" aria-labelledby="` + esc(c.ID) + `-t ` + esc(c.ID) + `-d">`)
	b.WriteString(`<title id="` + esc(c.ID) + `-t">` + esc(c.Title) + `</title>`)

	desc := c.Name + ", " + c.Unit + ", " + when(c.From) + " to " + when(c.To) + ": "
	if readings == 0 {
		desc += "no reading."
	} else {
		desc += "peak " + num(peak) + " at " + when(peakAt) + ", average " + num(sum/float64(readings)) +
			" over " + strconv.Itoa(readings) + " reading" + plural(readings)
		if missing := len(slots) - readings; missing > 0 {
			desc += "; no reading in " + strconv.Itoa(missing) + " of " + strconv.Itoa(len(slots)) + " slots"
		}
		desc += "."
	}
	var drawn []Mark
	for _, m := range c.Marks {
		if !m.At.Before(c.From) && !m.At.After(c.To) {
			drawn = append(drawn, m)
		}
	}
	for _, r := range c.Rules {
		desc += " " + r.Label + "."
	}
	for _, m := range drawn {
		desc += " " + m.Label + "."
	}
	b.WriteString(`<desc id="` + esc(c.ID) + `-d">` + esc(desc) + `</desc>`)

	if c.Now.Before(c.To) {
		a := x(maxTime(c.Now, c.From))
		b.WriteString(`<rect class="ahead" x="` + num(a) + `" y="` + strconv.Itoa(plotTop) + `" width="` + num(plotRight-a) +
			`" height="` + strconv.Itoa(plotBottom-plotTop) + `"/>`)
	}
	for _, v := range []float64{0, top / 2, top} {
		gy := y(v)
		b.WriteString(hline("grid", gy))
		b.WriteString(`<text class="axis axis-end" x="` + strconv.Itoa(plotLeft-6) + `" y="` + num(gy+4) + `">` + num(v) + `</text>`)
	}
	for _, t := range ticks(c.From, c.To) {
		tx := x(t)
		if tx < plotLeft+16 || tx > plotRight-16 {
			continue
		}
		label := t.Format("15:04")
		if c.To.Sub(c.From) > 2*24*time.Hour {
			label = t.Format("2 Jan")
		}
		b.WriteString(`<text class="axis axis-mid" x="` + num(tx) + `" y="` + strconv.Itoa(labelY) + `">` + label + `</text>`)
	}
	// The rules and marks are named in the legend, each beside its own line
	// style: labels in the plot collide with the series and each other.
	for _, r := range c.Rules {
		b.WriteString(hline("limit", y(r.Value)))
	}
	if d := path(slots, x, func(v int32) float64 { return y(float64(v) / sc) }); d != "" {
		b.WriteString(`<path class="line" d="` + d + `"/>`)
	}
	for _, m := range drawn {
		mx, class := x(m.At), "mark"
		if m.Release {
			class = "mark-release"
		}
		b.WriteString(`<line class="` + class + `" x1="` + num(mx) + `" y1="` + strconv.Itoa(plotTop) + `" x2="` + num(mx) +
			`" y2="` + strconv.Itoa(plotBottom) + `"/>`)
	}
	b.WriteString(`</svg><ul class="chart-legend">`)
	b.WriteString(`<li><span class="key key-line"></span>` + esc(c.Name) + `</li>`)
	for _, r := range c.Rules {
		b.WriteString(`<li><span class="key key-limit"></span>` + esc(r.Label) + `</li>`)
	}
	for _, m := range drawn {
		key := "key-mark"
		if m.Release {
			key = "key-release"
		}
		b.WriteString(`<li><span class="key ` + key + `"></span>` + esc(m.Label) + `</li>`)
	}
	b.WriteString(`</ul></figure>`)
	//nolint:gosec // every text is escaped; the rest is the builder's own markup and numbers.
	return template.HTML(b.String())
}

// hline is a horizontal line across the plot at y.
func hline(class string, y float64) string {
	return `<line class="` + class + `" x1="` + strconv.Itoa(plotLeft) + `" y1="` + num(y) + `" x2="` + strconv.Itoa(plotRight) +
		`" y2="` + num(y) + `"/>`
}

// ticks are the times labelled on the axis: every 6 hours over two days at
// most, else every few UTC days (five labels at most).
func ticks(from, to time.Time) []time.Time {
	step, t := 6*time.Hour, from.UTC().Truncate(6*time.Hour)
	if days := to.Sub(from).Hours() / 24; days > 2 {
		step = time.Duration(math.Ceil(days/5)) * 24 * time.Hour
		t = from.UTC().Truncate(24 * time.Hour)
	}
	var out []time.Time
	for t = t.Add(step); t.Before(to); t = t.Add(step) {
		out = append(out, t)
	}
	return out
}

// slot is a slot of a series inside the window: its span and its value.
type slot struct {
	from, to time.Time
	v        int32
}

// path is the series as steps: one horizontal run per slot, a vertical
// step where the value changes, a gap where there is no reading. The slots
// are in time order and adjacent.
func path(slots []slot, x func(time.Time) float64, y func(int32) float64) string {
	var b strings.Builder
	in, prev, end := false, int32(0), time.Time{}
	for _, s := range slots {
		switch {
		case s.v == NoReading:
			if in {
				b.WriteString("H" + num(x(end)))
				in = false
			}
			continue
		case !in:
			b.WriteString("M" + num(x(s.from)) + " " + num(y(s.v)))
			in = true
		case s.v != prev:
			b.WriteString("H" + num(x(s.from)) + "V" + num(y(s.v)))
		}
		prev, end = s.v, s.to
	}
	if in {
		b.WriteString("H" + num(x(end)))
	}
	return b.String()
}

// Sparkline is a small line of values (equal slots, 0 to top), drawn
// without axes for a row that says its figures in words: hidden from a
// screen reader. Empty when there is no reading; flat on its baseline when
// top is not above zero (no scale to draw against).
func Sparkline(values []int32, top float64) template.HTML {
	const w, h = 96, 24
	slots := make([]slot, len(values))
	for i, v := range values {
		// Time stands for the position: slot i spans [i, i+1).
		slots[i] = slot{time.Unix(int64(i), 0), time.Unix(int64(i+1), 0), v}
	}
	n := float64(len(values))
	y := func(v int32) float64 {
		if top <= 0 {
			return h - 1
		}
		return h - 1 - math.Min(float64(v), top)/top*(h-2)
	}
	d := path(slots, func(t time.Time) float64 { return float64(t.Unix()) / n * w }, y)
	if d == "" {
		return ""
	}
	//nolint:gosec // numbers only.
	return template.HTML(`<svg class="sparkline" width="96" height="24" viewBox="0 0 96 24" aria-hidden="true" focusable="false">` +
		`<path class="spark" d="` + d + `"/></svg>`)
}

// Table is the figures of one or more series of the same slots as a table
// behind "Show as table": one row per span of equal readings, from and to,
// a cell per column, "–" for no reading.
type Table struct {
	// Slot i starts at Start + i*Step; only the slots in [From, To) are shown.
	Start    time.Time
	Step     time.Duration
	From, To time.Time
	Columns  []Column
	// Time writes a time cell (the page's <time>).
	Time func(time.Time) template.HTML
	// Note follows the table: the sample period, the marks.
	Note template.HTML
}

// Column is a series of a Table, in Unit (stored value / Scale).
type Column struct {
	Name, Unit string
	Scale      float64
	Values     []int32
}

// HTML is the table in its disclosure.
func (t Table) HTML() template.HTML {
	esc := template.HTMLEscapeString
	var b strings.Builder
	b.WriteString(`<details class="chart-table"><summary>Show as table</summary><table class="table table-compact"><thead><tr>` +
		`<th scope="col">From</th><th scope="col">To</th>`)
	n := 0
	for _, c := range t.Columns {
		b.WriteString(`<th scope="col" class="num">` + esc(c.Name) + ", " + esc(c.Unit) + `</th>`)
		n = max(n, len(c.Values))
	}
	b.WriteString(`</tr></thead><tbody>`)
	cell := func(c Column, i int) string {
		if i >= len(c.Values) || c.Values[i] == NoReading {
			return "–"
		}
		return num(float64(c.Values[i]) / scale(c.Scale))
	}
	row := func(i int) string {
		cells := make([]string, len(t.Columns))
		for j, c := range t.Columns {
			cells[j] = cell(c, i)
		}
		return strings.Join(cells, "\x00")
	}
	at := func(i int) time.Time { return t.Start.Add(time.Duration(i) * t.Step) }
	for i := 0; i < n; {
		if !at(i+1).After(t.From) || !at(i).Before(t.To) {
			i++
			continue
		}
		j := i + 1
		for j < n && at(j).Before(t.To) && row(j) == row(i) {
			j++
		}
		b.WriteString(`<tr><td>` + string(t.Time(maxTime(at(i), t.From))) + `</td><td>` + string(t.Time(minTime(at(j), t.To))) + `</td>`)
		for _, c := range t.Columns {
			b.WriteString(`<td class="num">` + cell(c, i) + `</td>`)
		}
		b.WriteString(`</tr>`)
		i = j
	}
	b.WriteString(`</tbody></table>`)
	if t.Note != "" {
		b.WriteString(`<p class="muted">` + string(t.Note) + `</p>`)
	}
	b.WriteString(`</details>`)
	//nolint:gosec // names escaped, numbers formatted here; Time and Note are the caller's HTML.
	return template.HTML(b.String())
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
