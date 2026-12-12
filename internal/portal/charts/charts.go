// Package charts draws the portal's charts (decision 38) as inline SVG the
// server writes: a fixed viewBox, classes only (the CSP forbids style
// attributes; charts.css colours them from the console's tokens, so the
// theme switch re-themes them), a title and a description for a screen
// reader, a legend in words, and the same figures as a table. No script, no
// library: a page with charts works with JavaScript off.
//
// The markup follows the dark console's chart conventions: classes grid,
// axis, axis-end, axis-mid, line, line-2, line-3, limit, mark, mark-release,
// ahead, span-unhealthy, span-maintenance, the bands' area-* and series-*,
// hbar, ref; legend keys key-<the same>. Four kinds: Line (one series, or a
// few in distinct line styles), Area (stacked bands over time), Bars
// (stacked counts per day) and HBars (one bar per label with a reference
// mark); Table and Grid hold their figures.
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
	// Extra are at most two more series of the same unit, drawn dashed
	// (line-2) then dotted (line-3) and named in the legend.
	Extra []Named
	Rules []Rule
	Marks []Mark
	// Spans shade parts of the window: a card's states on the time axis.
	Spans []Span
}

// Named is a series with its name.
type Named struct {
	Name string
	Data Series
}

// Span is a shaded part of a window, labelled: unhealthy, or in maintenance.
type Span struct {
	From, To    time.Time
	Label       string
	Maintenance bool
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
	x := timeX(c.From, c.To)
	// The slots of the window, clipped to it; the figures of the readings.
	slots := c.Data.window(c.From, c.To)
	main := figuresOf(slots, sc)
	extra := make([][]slot, len(c.Extra))
	extraFigures := make([]figures, len(c.Extra))
	peak := main.peak
	for i, e := range c.Extra {
		extra[i] = e.Data.window(c.From, c.To)
		extraFigures[i] = figuresOf(extra[i], sc)
		peak = math.Max(peak, extraFigures[i].peak)
	}
	top := axisTop(peak, c.Top)
	y := yScale(top)

	var b strings.Builder
	desc := c.Name + ", " + c.Unit + ", " + when(c.From) + " to " + when(c.To) + ": "
	if main.readings == 0 {
		desc += "no reading."
	} else {
		desc += main.words()
		if missing := len(slots) - main.readings; missing > 0 {
			desc += "; no reading in " + strconv.Itoa(missing) + " of " + strconv.Itoa(len(slots)) + " slots"
		}
		desc += "."
	}
	for i, e := range c.Extra {
		if f := extraFigures[i]; f.readings > 0 {
			desc += " " + e.Name + ": " + f.words() + "."
		}
	}
	var drawn []Mark
	for _, m := range c.Marks {
		if !m.At.Before(c.From) && !m.At.After(c.To) {
			drawn = append(drawn, m)
		}
	}
	var spans []Span
	for _, s := range c.Spans {
		if s.To.After(c.From) && s.From.Before(c.To) {
			spans = append(spans, Span{From: maxTime(s.From, c.From), To: minTime(s.To, c.To), Label: s.Label, Maintenance: s.Maintenance})
		}
	}
	for _, r := range c.Rules {
		desc += " " + r.Label + "."
	}
	for _, m := range drawn {
		desc += " " + m.Label + "."
	}
	for _, s := range spans {
		desc += " " + s.Label + " " + when(s.From) + " to " + when(s.To) + "."
	}
	open(&b, c.ID, c.Caption, c.Title, desc, height)

	if c.Now.Before(c.To) {
		a := x(maxTime(c.Now, c.From))
		b.WriteString(`<rect class="ahead" x="` + num(a) + `" y="` + strconv.Itoa(plotTop) + `" width="` + num(plotRight-a) +
			`" height="` + strconv.Itoa(plotBottom-plotTop) + `"/>`)
	}
	for _, s := range spans {
		b.WriteString(`<rect class="` + spanClass(s) + `" x="` + num(x(s.From)) + `" y="` + strconv.Itoa(plotTop) + `" width="` +
			num(x(s.To)-x(s.From)) + `" height="` + strconv.Itoa(plotBottom-plotTop) + `"/>`)
	}
	yAxis(&b, top, y)
	timeAxis(&b, c.From, c.To, x)
	// The rules and marks are named in the legend, each beside its own line
	// style: labels in the plot collide with the series and each other.
	for _, r := range c.Rules {
		b.WriteString(hline("limit", y(r.Value)))
	}
	at := func(v int32) float64 { return y(float64(v) / sc) }
	if d := path(slots, x, at); d != "" {
		b.WriteString(`<path class="line" d="` + d + `"/>`)
	}
	for i := range c.Extra {
		if d := path(extra[i], x, at); d != "" {
			b.WriteString(`<path class="line-` + strconv.Itoa(i+2) + `" d="` + d + `"/>`)
		}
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
	for i, e := range c.Extra {
		b.WriteString(`<li><span class="key key-line-` + strconv.Itoa(i+2) + `"></span>` + esc(e.Name) + `</li>`)
	}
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
	named := map[string]bool{}
	for _, s := range spans {
		if k := spanClass(s) + s.Label; !named[k] {
			named[k] = true
			b.WriteString(`<li><span class="key key-` + strings.TrimPrefix(spanClass(s), "span-") + `"></span>` + esc(s.Label) + `</li>`)
		}
	}
	b.WriteString(`</ul></figure>`)
	//nolint:gosec // every text is escaped; the rest is the builder's own markup and numbers.
	return template.HTML(b.String())
}

func spanClass(s Span) string {
	if s.Maintenance {
		return "span-maintenance"
	}
	return "span-unhealthy"
}

// window is the slots of s inside [from, to), clipped to it.
func (s Series) window(from, to time.Time) []slot {
	var out []slot
	for i, v := range s.Values {
		t0, t1 := s.at(i), s.at(i+1)
		if !t1.After(from) || !t0.Before(to) {
			continue
		}
		out = append(out, slot{maxTime(t0, from), minTime(t1, to), v})
	}
	return out
}

// figures are a series' readings in a window: their count, sum and peak.
type figures struct {
	readings  int
	sum, peak float64
	peakAt    time.Time
}

func figuresOf(slots []slot, sc float64) figures {
	f := figures{peak: math.Inf(-1)}
	for _, s := range slots {
		if s.v == NoReading {
			continue
		}
		v := float64(s.v) / sc
		f.readings++
		f.sum += v
		if v > f.peak {
			f.peak, f.peakAt = v, s.from
		}
	}
	return f
}

// words are the figures for a screen reader: "peak 20 at ..., average 13.3
// over 3 readings".
func (f figures) words() string {
	return "peak " + num(f.peak) + " at " + when(f.peakAt) + ", average " + num(f.sum/float64(f.readings)) +
		" over " + strconv.Itoa(f.readings) + " reading" + plural(f.readings)
}

// axisTop is the top of a y axis: least, or above it the peak up to the
// next half of its power of ten (664 is 700, 13 is 15); never 0.
func axisTop(peak, least float64) float64 {
	top := least
	if peak > top {
		step := math.Max(1, math.Pow(10, math.Floor(math.Log10(peak)))/2)
		top = math.Ceil(peak/step) * step
	}
	if top <= 0 {
		top = 1
	}
	return top
}

// yScale maps a value to the plot's height, 0 to top.
func yScale(top float64) func(float64) float64 {
	return func(v float64) float64 {
		return plotBottom - math.Min(math.Max(v, 0), top)/top*(plotBottom-plotTop)
	}
}

// timeX maps a time of [from, to] to the plot's width.
func timeX(from, to time.Time) func(time.Time) float64 {
	span := float64(to.Sub(from))
	return func(t time.Time) float64 {
		return plotLeft + float64(t.Sub(from))/span*(plotRight-plotLeft)
	}
}

// open writes the figure, its caption, the svg of the chart's height and
// its title and description.
func open(b *strings.Builder, id, caption, title, desc string, h int) {
	esc := template.HTMLEscapeString
	b.WriteString(`<figure class="chart"><figcaption>` + esc(caption) + `</figcaption>`)
	b.WriteString(`<svg width="` + strconv.Itoa(width) + `" height="` + strconv.Itoa(h) + `" viewBox="0 0 ` +
		strconv.Itoa(width) + ` ` + strconv.Itoa(h) + `" role="img" aria-labelledby="` + esc(id) + `-t ` + esc(id) + `-d">`)
	b.WriteString(`<title id="` + esc(id) + `-t">` + esc(title) + `</title>`)
	b.WriteString(`<desc id="` + esc(id) + `-d">` + esc(desc) + `</desc>`)
}

// yAxis writes the three gridlines, 0, the middle and the top, and their
// values.
func yAxis(b *strings.Builder, top float64, y func(float64) float64) {
	for _, v := range []float64{0, top / 2, top} {
		gy := y(v)
		b.WriteString(hline("grid", gy))
		b.WriteString(`<text class="axis axis-end" x="` + strconv.Itoa(plotLeft-6) + `" y="` + num(gy+4) + `">` + num(v) + `</text>`)
	}
}

// timeAxis writes the times of the x axis: hours over two days at most,
// else days.
func timeAxis(b *strings.Builder, from, to time.Time, x func(time.Time) float64) {
	for _, t := range visibleTicks(from, to, x) {
		label := t.Format("15:04")
		if to.Sub(from) > 2*24*time.Hour {
			label = t.Format("2 Jan")
		}
		b.WriteString(`<text class="axis axis-mid" x="` + num(x(t)) + `" y="` + strconv.Itoa(labelY) + `">` + label + `</text>`)
	}
}

// legendBands writes the keys of bands, the top band first as the stack
// reads; a band's key is its class without "area-".
func legendBands(b *strings.Builder, bands []Band) {
	for i := len(bands) - 1; i >= 0; i-- {
		b.WriteString(`<li><span class="key key-` + strings.TrimPrefix(bands[i].Class, "area-") + `"></span>` +
			template.HTMLEscapeString(bands[i].Name) + `</li>`)
	}
}

// Band is one band of a stacked chart (Area, Bars), bottom first: its name
// in the legend, its class in charts.css and its values (NoReading: none).
type Band struct {
	Name, Class string
	Values      []int32
}

// Area is a stacked area of bands over a time window, as steps: slot i of
// every band starts at Start + i*Step. A slot where a band has no reading is
// a gap in all of them. The top band's upper edge is the bands' sum.
type Area struct {
	ID, Caption, Title string
	// Unit is the bands' unit; Scale the stored value per unit (0 is 1).
	Unit     string
	Scale    float64
	From, To time.Time
	Start    time.Time
	Step     time.Duration
	Bands    []Band
}

// areaSlot is a slot of an Area inside the window: its span and the bands'
// running sums, nil without a reading.
type areaSlot struct {
	from, to time.Time
	sums     []float64
}

// HTML is the chart: a figure with its caption, the SVG and the legend.
func (c Area) HTML() template.HTML {
	sc := scale(c.Scale)
	x := timeX(c.From, c.To)
	n := 0
	for _, band := range c.Bands {
		n = max(n, len(band.Values))
	}
	var slots []areaSlot
	var last *areaSlot
	peak, readings := 0.0, 0
	for i := range n {
		t0, t1 := c.Start.Add(time.Duration(i)*c.Step), c.Start.Add(time.Duration(i+1)*c.Step)
		if !t1.After(c.From) || !t0.Before(c.To) {
			continue
		}
		s := areaSlot{from: maxTime(t0, c.From), to: minTime(t1, c.To)}
		sum := 0.0
		for _, band := range c.Bands {
			if i >= len(band.Values) || band.Values[i] == NoReading {
				s.sums = nil
				break
			}
			sum += float64(band.Values[i]) / sc
			s.sums = append(s.sums, sum)
		}
		slots = append(slots, s)
		if s.sums != nil {
			readings++
			peak = math.Max(peak, sum)
			last = &s
		}
	}
	top := axisTop(peak, 0)
	y := yScale(top)

	desc := c.Unit + ", " + when(c.From) + " to " + when(c.To) + ": "
	if last == nil {
		desc += "no reading."
	} else {
		parts := make([]string, len(c.Bands))
		prev := 0.0
		for i, band := range c.Bands {
			parts[i] = band.Name + " " + num(last.sums[i]-prev)
			prev = last.sums[i]
		}
		desc += "at " + when(last.from) + ", " + strings.Join(parts, "; ") + "; total " + num(prev) + "."
		if missing := len(slots) - readings; missing > 0 {
			desc += " No reading in " + strconv.Itoa(missing) + " of " + strconv.Itoa(len(slots)) + " slots."
		}
	}
	var b strings.Builder
	open(&b, c.ID, c.Caption, c.Title, desc, height)
	yAxis(&b, top, y)
	timeAxis(&b, c.From, c.To, x)
	for i, band := range c.Bands {
		if d := areaPath(slots, i, x, y); d != "" {
			b.WriteString(`<path class="` + template.HTMLEscapeString(band.Class) + `" d="` + d + `"/>`)
		}
	}
	b.WriteString(`</svg><ul class="chart-legend">`)
	legendBands(&b, c.Bands)
	b.WriteString(`</ul></figure>`)
	//nolint:gosec // every text is escaped; the rest is the builder's own markup and numbers.
	return template.HTML(b.String())
}

// areaPath is band k of slots as one closed step shape per run of slots
// with readings: along its top (the sum up to k) left to right, back along
// its bottom (the sum below k).
func areaPath(slots []areaSlot, k int, x func(time.Time) float64, y func(float64) float64) string {
	topOf := func(s areaSlot) float64 { return s.sums[k] }
	bottomOf := func(s areaSlot) float64 {
		if k == 0 {
			return 0
		}
		return s.sums[k-1]
	}
	var b strings.Builder
	for start := 0; start < len(slots); {
		if slots[start].sums == nil {
			start++
			continue
		}
		end := start
		for end+1 < len(slots) && slots[end+1].sums != nil {
			end++
		}
		run := slots[start : end+1]
		b.WriteString("M" + num(x(run[0].from)) + " " + num(y(topOf(run[0]))))
		for i := 1; i < len(run); i++ {
			if topOf(run[i]) != topOf(run[i-1]) {
				b.WriteString("H" + num(x(run[i].from)) + "V" + num(y(topOf(run[i]))))
			}
		}
		b.WriteString("H" + num(x(run[len(run)-1].to)) + "V" + num(y(bottomOf(run[len(run)-1]))))
		for i := len(run) - 1; i > 0; i-- {
			if bottomOf(run[i-1]) != bottomOf(run[i]) {
				b.WriteString("H" + num(x(run[i].from)) + "V" + num(y(bottomOf(run[i-1]))))
			}
		}
		b.WriteString("H" + num(x(run[0].from)) + "Z")
		start = end + 1
	}
	return b.String()
}

// Bars are stacked bars of counts, one bar per UTC day from Start (Step a
// day), the bands bottom first; a band's zero draws nothing.
type Bars struct {
	ID, Caption, Title string
	// Unit is what is counted ("requests").
	Unit  string
	Start time.Time
	Step  time.Duration
	Bands []Band
}

// HTML is the chart: a figure with its caption, the SVG and the legend.
func (c Bars) HTML() template.HTML {
	n := 0
	for _, band := range c.Bands {
		n = max(n, len(band.Values))
	}
	value := func(band Band, i int) float64 {
		if i >= len(band.Values) || band.Values[i] == NoReading {
			return 0
		}
		return float64(band.Values[i])
	}
	totals := make([]float64, n)
	sums := make([]float64, len(c.Bands))
	total, peak, peakDay := 0.0, 0.0, 0
	for i := range n {
		for j, band := range c.Bands {
			totals[i] += value(band, i)
			sums[j] += value(band, i)
		}
		total += totals[i]
		if totals[i] > peak {
			peak, peakDay = totals[i], i
		}
	}
	// An even top, so the middle gridline is a whole count.
	top := 2.0
	if peak > 0 {
		step := math.Max(2, math.Pow(10, math.Floor(math.Log10(peak))))
		top = math.Ceil(peak/step) * step
	}
	y := yScale(top)
	day := func(i int) time.Time { return c.Start.Add(time.Duration(i) * c.Step) }

	desc := c.Unit + " per day, " + day(0).UTC().Format("2 Jan") + " to " + day(max(n-1, 0)).UTC().Format("2 Jan") + " (UTC): "
	if total == 0 {
		desc += "none."
	} else {
		desc += "total " + num(total)
		for j, band := range c.Bands {
			desc += "; " + band.Name + " " + num(sums[j])
		}
		desc += "; highest " + num(peak) + " on " + day(peakDay).UTC().Format("2 Jan") + "."
	}
	var b strings.Builder
	open(&b, c.ID, c.Caption, c.Title, desc, height)
	yAxis(&b, top, y)
	w := float64(plotRight-plotLeft) / float64(max(n, 1))
	bw := math.Min(24, w*0.7)
	// The days labelled are those a line over the same days labels; a range
	// too short for two of them also labels its first day.
	ticked := map[int64]bool{}
	for _, t := range visibleTicks(c.Start, day(n), timeX(c.Start, day(n))) {
		ticked[t.Unix()] = true
	}
	labelled := map[int64]bool{}
	for i := range n {
		if ticked[day(i).Unix()] {
			labelled[day(i).Unix()] = true
		}
	}
	if n > 0 && len(labelled) < 2 {
		labelled[day(0).Unix()] = true
	}
	for i := range n {
		cx := plotLeft + (float64(i)+0.5)*w
		sum := 0.0
		for _, band := range c.Bands {
			v := value(band, i)
			if v <= 0 {
				continue
			}
			h := math.Max(y(sum)-y(sum+v), minBar)
			b.WriteString(`<rect class="` + template.HTMLEscapeString(band.Class) + `" x="` + num(cx-bw/2) + `" y="` + num(y(sum)-h) +
				`" width="` + num(bw) + `" height="` + num(h) + `"/>`)
			sum += v
		}
		if labelled[day(i).Unix()] {
			b.WriteString(`<text class="axis axis-mid" x="` + num(cx) + `" y="` + strconv.Itoa(labelY) + `">` + day(i).UTC().Format("2 Jan") + `</text>`)
		}
	}
	b.WriteString(`</svg><ul class="chart-legend">`)
	legendBands(&b, c.Bands)
	b.WriteString(`</ul></figure>`)
	//nolint:gosec // every text is escaped; the rest is the builder's own markup and numbers.
	return template.HTML(b.String())
}

// HBars are horizontal bars, one per label, from 0, each with an optional
// reference mark across it (a quota): the bars' series is Name, the marks'
// RefLabel. The chart grows a row per bar.
type HBars struct {
	ID, Caption, Title string
	Name, RefLabel     string
	Bars               []Bar
}

// Bar is a bar of HBars: its label, its value and its reference mark.
type Bar struct {
	Label  string
	Value  float64
	Ref    float64
	HasRef bool
}

// The geometry of HBars: the labels left of barLeft, the values right of
// the bars, a row of rowH per bar.
const (
	barLeft, barRight = 120, 400
	rowH              = 24
	maxLabelRunes     = 16
)

// HTML is the chart: a figure with its caption, the SVG and the legend.
func (c HBars) HTML() template.HTML {
	esc := template.HTMLEscapeString
	peak, refs := 0.0, false
	parts := make([]string, len(c.Bars))
	for i, bar := range c.Bars {
		peak = math.Max(peak, bar.Value)
		parts[i] = bar.Label + " " + num(bar.Value)
		if bar.HasRef {
			peak, refs = math.Max(peak, bar.Ref), true
			parts[i] += ", " + c.RefLabel + " " + num(bar.Ref)
		}
	}
	top := axisTop(peak, 0)
	x := func(v float64) float64 { return barLeft + math.Max(v, 0)/top*(barRight-barLeft) }
	bottom := plotTop + rowH*len(c.Bars)
	var b strings.Builder
	open(&b, c.ID, c.Caption, c.Title, c.Name+": "+strings.Join(parts, "; ")+".", bottom+22)
	for _, v := range []float64{0, top / 2, top} {
		gx := num(x(v))
		b.WriteString(`<line class="grid" x1="` + gx + `" y1="` + strconv.Itoa(plotTop) + `" x2="` + gx + `" y2="` + strconv.Itoa(bottom) + `"/>` +
			`<text class="axis axis-mid" x="` + gx + `" y="` + strconv.Itoa(bottom+16) + `">` + num(v) + `</text>`)
	}
	for i, bar := range c.Bars {
		row := plotTop + rowH*i
		label := bar.Label
		if r := []rune(label); len(r) > maxLabelRunes {
			label = string(r[:maxLabelRunes-1]) + "…"
		}
		ty := strconv.Itoa(row + 16)
		b.WriteString(`<text class="axis axis-end" x="` + strconv.Itoa(barLeft-6) + `" y="` + ty + `">` + esc(label) + `</text>`)
		w := x(bar.Value) - barLeft
		if bar.Value > 0 {
			w = math.Max(w, minBar)
		}
		b.WriteString(`<rect class="hbar" x="` + strconv.Itoa(barLeft) + `" y="` + strconv.Itoa(row+5) + `" width="` + num(w) +
			`" height="14"/><text class="axis" x="` + num(x(bar.Value)+6) + `" y="` + ty + `">` + num(bar.Value) + `</text>`)
		if bar.HasRef {
			rx := num(x(bar.Ref))
			b.WriteString(`<line class="ref" x1="` + rx + `" y1="` + strconv.Itoa(row+2) + `" x2="` + rx + `" y2="` + strconv.Itoa(row+21) + `"/>`)
		}
	}
	b.WriteString(`</svg><ul class="chart-legend"><li><span class="key key-hbar"></span>` + esc(c.Name) + `</li>`)
	if refs {
		b.WriteString(`<li><span class="key key-ref"></span>` + esc(c.RefLabel) + `</li>`)
	}
	b.WriteString(`</ul></figure>`)
	//nolint:gosec // every text is escaped; the rest is the builder's own markup and numbers.
	return template.HTML(b.String())
}

// Grid is a chart's figures as a table behind "Show as table", for the
// charts that are not one series of time slots (Table): a head per row and
// a cell per column after the first; "–" for an empty cell.
type Grid struct {
	// Columns are the headers, the first that of the row heads.
	Columns []string
	Rows    []GridRow
	// Note follows the table.
	Note template.HTML
	// Label names the chart in the summary, as Table's.
	Label string
}

// GridRow is a row of a Grid: its head (the caller's HTML: a <time>) and
// its cells (text).
type GridRow struct {
	Head  template.HTML
	Cells []string
}

// HTML is the table in its disclosure.
func (g Grid) HTML() template.HTML {
	esc := template.HTMLEscapeString
	var b strings.Builder
	b.WriteString(summary(g.Label))
	for i, c := range g.Columns {
		if i == 0 {
			b.WriteString(`<th scope="col">` + esc(c) + `</th>`)
			continue
		}
		b.WriteString(`<th scope="col" class="num">` + esc(c) + `</th>`)
	}
	b.WriteString(`</tr></thead><tbody>`)
	for _, r := range g.Rows {
		b.WriteString(`<tr><th scope="row">` + string(r.Head) + `</th>`)
		for _, c := range r.Cells {
			if c == "" {
				c = "–"
			}
			b.WriteString(`<td class="num">` + esc(c) + `</td>`)
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table>`)
	if g.Note != "" {
		b.WriteString(`<p class="muted">` + string(g.Note) + `</p>`)
	}
	b.WriteString(`</details>`)
	//nolint:gosec // headers and cells escaped; row heads and Note are the caller's HTML.
	return template.HTML(b.String())
}

// hline is a horizontal line across the plot at y.
func hline(class string, y float64) string {
	return `<line class="` + class + `" x1="` + strconv.Itoa(plotLeft) + `" y1="` + num(y) + `" x2="` + strconv.Itoa(plotRight) +
		`" y2="` + num(y) + `"/>`
}

// ticks are the times labelled on the axis: every 6 hours over two days at
// most, else every few UTC days (five labels at most). They are multiples of
// the step, not offsets of from, so charts of the same days (paired charts,
// bars and lines) label the same days whatever their window starts at.
func ticks(from, to time.Time) []time.Time {
	step := 6 * time.Hour
	if days := to.Sub(from).Hours() / 24; days > 2 {
		step = time.Duration(math.Ceil(days/5)) * 24 * time.Hour
	}
	var out []time.Time
	for t := from.UTC().Truncate(step).Add(step); t.Before(to); t = t.Add(step) {
		out = append(out, t)
	}
	return out
}

// visibleTicks are the ticks of [from, to] clear of the plot's edges.
func visibleTicks(from, to time.Time, x func(time.Time) float64) []time.Time {
	var out []time.Time
	for _, t := range ticks(from, to) {
		if tx := x(t); tx >= plotLeft+16 && tx <= plotRight-16 {
			out = append(out, t)
		}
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
	// Label names the chart in the summary ("Show capacity as table") where
	// a page has several; empty is "Show as table".
	Label string
}

// summary opens a table's disclosure, its table and its header row.
func summary(label string) string {
	s := "Show as table"
	if label != "" {
		s = "Show " + template.HTMLEscapeString(label) + " as table"
	}
	return `<details class="chart-table"><summary>` + s + `</summary><table class="table table-compact"><thead><tr>`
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
	b.WriteString(summary(t.Label) + `<th scope="col">From</th><th scope="col">To</th>`)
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

// minBar is the least length in px of a bar of a non-zero value, so a small
// figure beside a large scale stays visible; the exact value is in the
// chart's text and table.
const minBar = 3
