package portal

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// The safeguards of the portal are what it says before or after something
// that costs a user his GPU: warnings, refusals, confirmations, and the forms
// with their fields. testdata/safeguards.txt lists every one of them, read
// from the templates by this file and never by hand, with the condition it
// shows under and the closed fold that hides it. A page may be drawn again
// freely; a safeguard that disappears, moves to another template, changes its
// words or its condition, or goes into a fold changes the list, which a
// reviewer sees.
//
// The list holds what the templates say. A sentence a handler writes shows in
// it as its slot ({{.Problem}}); its words have their own tests.
//
//	UPDATE_SAFEGUARDS=1 go test -run TestSafeguardsAreListed ./internal/portal
const safeguardsFile = "testdata/safeguards.txt"

const safeguardsHead = `# Every warning, refusal, confirmation, form and field of the portal's templates.
# Written by safeguards_test.go, not by hand. A line that goes away or changes
# is a safeguard that goes away or changes: say why in the pull request.
# template | kind | condition | closed fold | text
`

func TestSafeguardsAreListed(t *testing.T) {
	t.Parallel()
	names, err := fs.Glob(ui.Templates(), "*.html")
	if err != nil || len(names) == 0 {
		t.Fatalf("no template: %v", err)
	}
	sources := map[string]string{}
	for _, name := range names {
		src, err := fs.ReadFile(ui.Templates(), name)
		if err != nil {
			t.Fatal(err)
		}
		sources[name] = string(src)
	}
	got := scanSafeguards(sources)
	path := filepath.FromSlash(safeguardsFile)
	if os.Getenv("UPDATE_SAFEGUARDS") != "" {
		if err := os.WriteFile(path, []byte(safeguardsHead+strings.Join(got, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for line := range strings.Lines(string(raw)) {
		if line = strings.TrimRight(line, "\r\n"); line != "" && !strings.HasPrefix(line, "#") {
			want = append(want, line)
		}
	}
	gone, added := listDiff(want, got)
	for _, line := range gone {
		t.Errorf("gone or changed: %s", line)
	}
	for _, line := range added {
		t.Errorf("not in the list: %s", line)
	}
	if t.Failed() {
		t.Logf("when each change is meant: UPDATE_SAFEGUARDS=1 go test -run %s ./internal/portal, then review the diff of %s", t.Name(), safeguardsFile)
	}
}

// listDiff returns the lines only a has and the lines only b has; a line held
// twice counts twice.
func listDiff(a, b []string) (onlyA, onlyB []string) {
	return linesMissing(a, b), linesMissing(b, a)
}

func linesMissing(from, in []string) []string {
	left := map[string]int{}
	for _, l := range in {
		left[l]++
	}
	var out []string
	for _, l := range from {
		if left[l]--; left[l] < 0 {
			out = append(out, l)
		}
	}
	return out
}

// TestSafeguardScan: each way to lose a safeguard changes the list, and a new
// look does not.
func TestSafeguardScan(t *testing.T) {
	t.Parallel()
	const page = `{{define "content"}}{{/* a comment */}}{{if .Expired}}<div class="alert alert-warning">It ended. {{.When}}</div>{{end}}
<form method="post" action="/x/{{.Name}}"><input type="hidden" name="uid" value="{{.UID}}"><label for="r">Reason; it is final</label>
<input id="r" name="reason" maxlength="200" required><button class="btn btn-danger"{{if .Own}} disabled{{end}}>Refuse</button></form>
<p class="muted">Anyone can falsify the source.</p><p>Nothing here.</p><p>{{.Why}}</p>{{template "part" .}}{{template "bar" .}}{{end}}
{{define "part"}}<p role="status">{{.}}</p>{{end}}{{define "bar"}}<b>{{.Limit}}</b>{{end}}`
	scan := func(src string) []string { return scanSafeguards(map[string]string{"p.html": src}) }
	base := scan(page)
	want := []string{
		`p.html | warning | if .Expired | - | It ended. {{.When}}`,
		`p.html | form | - | - | post /x/{{.Name}}`,
		`p.html | field | - | - | post /x/{{.Name}}: input name="uid" type="hidden" value="{{.UID}}"`,
		`p.html | label | - | - | Reason; it is final`,
		`p.html | field | - | - | post /x/{{.Name}}: input name="reason" maxlength="200" required`,
		`p.html | button | - | - | post /x/{{.Name}}: button {{if .Own}} disabled{{end}}: Refuse`,
		`p.html | note | - | - | Anyone can falsify the source.`,
		`p.html | note | - | - | {{.Why}}`,
		`p.html | part | - | - | part`,
		`p.html | warning | - | - | {{.}}`,
	}
	if gone, added := listDiff(want, base); len(gone)+len(added) != 0 {
		t.Fatalf("the scan lacks %q and adds %q", gone, added)
	}
	const warning = `<div class="alert alert-warning">It ended. {{.When}}</div>`
	for _, tt := range []struct{ name, from, to string }{
		{"a warning removed", warning, ``},
		{"a warning reworded", `It ended.`, `It may have ended.`},
		{"its date dropped", ` {{.When}}`, ``},
		{"its condition changed", `{{if .Expired}}`, `{{if .Never}}`},
		{"a warning folded away", warning, `<details><summary>More</summary>` + warning + `</details>`},
		{"a field no longer required", ` required`, ``},
		{"a guard field dropped", `<input type="hidden" name="uid" value="{{.UID}}">`, ``},
		{"a form sent elsewhere", `action="/x/`, `action="/y/`},
		{"a button always on", `{{if .Own}} disabled{{end}}`, ``},
		{"a final word dropped", `; it is final`, ``},
		{"a note dropped", `<p class="muted">Anyone can falsify the source.</p>`, ``},
		{"a shared part dropped", `{{template "part" .}}`, ``},
	} {
		if !strings.Contains(page, tt.from) {
			t.Fatalf("%s: %q is not in the page", tt.name, tt.from)
		}
		if gone := linesMissing(base, scan(strings.Replace(page, tt.from, tt.to, 1))); len(gone) == 0 {
			t.Errorf("%s: the list does not change", tt.name)
		}
	}
	drawn := strings.NewReplacer(`class="alert alert-warning"`, `class="alert wide" id="w"`, `class="btn btn-danger"`, `class="link danger"`,
		`<p>Nothing here.</p>`, `<table></table>`, `<p class="muted">`, `<details open><summary>Source</summary><p>`, `source.</p>`, `source.</p></details>`).Replace(page)
	if gone, added := listDiff(base, scan(drawn)); len(gone)+len(added) != 0 {
		t.Errorf("a new look changes the list: %q %q", gone, added)
	}
}

var (
	templateComment = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	templateAction  = regexp.MustCompile("(?s)\\{\\{(?:\"(?:\\\\.|[^\"\\\\])*\"|`[^`]*`|[^\"`}])*\\}\\}")
	maskedAction    = regexp.MustCompile("\x01(\\d+)\x02")
	actionWord      = regexp.MustCompile(`^\{\{-?\s*(\w+)`)
	partName        = regexp.MustCompile(`^\{\{-?\s*template "([^"]+)"`)
	htmlTag         = regexp.MustCompile(`(?s)<(/?)([a-zA-Z][a-zA-Z0-9]*)((?:"[^"]*"|[^<>"])*)>`)
	quotedAttr      = regexp.MustCompile(`(?s)([a-zA-Z-]+)="([^"]*)"`)

	// safeguardWords mark a sentence that warns, limits, or says what cannot
	// be undone.
	safeguardWords = regexp.MustCompile(`(?i)\b((cannot|never|not|no longer|only|final|keeps?|may be|must)\b|refus|undo|lost|falsif|forged|expire|stop|delet|releas|reclaim|revok|remov|switch|disabled|maintenance|limit|quota|unavailable|missing|require)`)
	// safeguardSlot marks the slot of such a sentence that a handler writes.
	safeguardSlot = regexp.MustCompile(`\.\w*(Problem|Why|Blocked|Refus|Notice|Note|Hold|Missing|NoTeam|NoLevel)\w*\}`)

	// spokenPages are the templates that only confirm, refuse, or sign in and
	// out: every sentence of theirs is a safeguard.
	spokenPages = []string{"admin_node.html", "admin_settings_mig.html", "confirm.html", "confirm_change.html", "message.html", "relogin.html", "signout.html"}

	voidTags     = []string{"br", "hr", "img", "input", "link", "meta"}
	sentenceTags = []string{"p", "li", "dd", "span", "h1", "h2"}
	fieldAttrs   = []string{"name", "type", "value", "min", "max", "step", "maxlength", "pattern"}
	buttonAttrs  = []string{"name", "value", "formaction"}
)

// openTag is an element whose end the scan has not met yet.
type openTag struct {
	name, attrs string
	from        int    // where its content starts
	kind        string // "" for an element that is no safeguard itself
	cond, fold  string
	summary     string // of a details
}

// safeguardScan walks the source of one template.
type safeguardScan struct {
	file    string
	src     string   // with every action masked: no quote or > of one is read as HTML
	actions []string // the masked actions
	open    []openTag
	conds   []string // the control blocks around the place, "" for a range or a define
	form    string   // the form around the place: its method and address
	define  string   // the shared part the place is in
	out     []safeguardLine
}

// safeguardLine is a line of the list, found in the shared part in; calls is
// the shared part it calls, if it is such a place.
type safeguardLine struct{ text, in, calls string }

// scanSafeguards lists the safeguards of the templates, sorted, one line
// each. A place that calls a shared part is listed when the part holds one.
func scanSafeguards(sources map[string]string) []string {
	var lines []safeguardLine
	for file, src := range sources {
		lines = append(lines, scanTemplate(file, src)...)
	}
	holds := map[string]bool{}
	for grown := true; grown; {
		grown = false
		for _, l := range lines {
			if (l.calls == "" || holds[l.calls]) && !holds[l.in] {
				holds[l.in], grown = true, true
			}
		}
	}
	var out []string
	for _, l := range lines {
		if l.calls == "" || holds[l.calls] {
			out = append(out, l.text)
		}
	}
	slices.Sort(out)
	return out
}

func scanTemplate(file, src string) []safeguardLine {
	s := &safeguardScan{file: file}
	s.src = templateAction.ReplaceAllStringFunc(templateComment.ReplaceAllString(src, ""), func(a string) string {
		s.actions = append(s.actions, a)
		return "\x01" + strconv.Itoa(len(s.actions)-1) + "\x02"
	})
	at := 0
	for _, m := range htmlTag.FindAllStringSubmatchIndex(s.src, -1) {
		s.control(s.src[at:m[0]])
		at = m[1]
		name, attrs := strings.ToLower(s.src[m[4]:m[5]]), s.src[m[6]:m[7]]
		if m[2] != m[3] {
			s.closeTag(name, m[0])
		} else {
			s.openTag(name, attrs, m[1])
		}
	}
	s.control(s.src[at:])
	return s.out
}

// control follows the if, with and range blocks through the text between tags.
func (s *safeguardScan) control(text string) {
	for _, m := range maskedAction.FindAllString(text, -1) {
		action := s.text(m)
		if part := partName.FindStringSubmatch(action); part != nil {
			s.add("part", s.cond(), s.fold(), part[1])
			s.out[len(s.out)-1].calls = part[1]
			continue
		}
		word := actionWord.FindStringSubmatch(action)
		if word == nil {
			continue
		}
		body := strings.TrimSpace(strings.Trim(action, "{}-"))
		last := len(s.conds) - 1
		switch word[1] {
		case "if", "with":
			s.conds = append(s.conds, body)
		case "define", "block":
			s.define = strings.Split(body, `"`)[1]
			s.conds = append(s.conds, "")
		case "range":
			s.conds = append(s.conds, "")
		case "else":
			switch {
			case body == "else" && s.conds[last] == "":
				body = "an empty list"
			case body == "else":
				body = "else of " + s.conds[last]
			}
			s.conds[last] = body
		case "end":
			s.conds = s.conds[:last]
		}
	}
}

func (s *safeguardScan) openTag(name, attrs string, from int) {
	tag := openTag{name: name, attrs: attrs, from: from, cond: s.cond(), fold: s.fold()}
	class := strings.Fields(tagAttr(attrs, "class"))
	role := tagAttr(attrs, "role")
	switch {
	case name == "form":
		s.form = tagAttr(attrs, "method") + " " + s.text(tagAttr(attrs, "action"))
		s.add("form", tag.cond, tag.fold, s.form)
	case name == "input" || name == "select" || name == "textarea":
		s.add("field", tag.cond, tag.fold, s.form+": "+name+s.attrs(attrs, fieldAttrs))
	case name == "button" || name == "label":
		tag.kind = name
	case name == "a" && (slices.Contains(class, "danger") || slices.Contains(class, "btn-danger")):
		tag.kind = "action"
	case role == "alert" || role == "status", slices.Contains(class, "alert"), slices.Contains(class, "quota-reached"), slices.Contains(class, "card-note"):
		tag.kind = "warning"
	case slices.Contains(sentenceTags, name):
		tag.kind = "note"
	}
	if !slices.Contains(voidTags, name) {
		s.open = append(s.open, tag)
	}
}

func (s *safeguardScan) closeTag(name string, end int) {
	i := len(s.open) - 1
	for i >= 0 && s.open[i].name != name {
		i--
	}
	if i < 0 {
		return
	}
	tag := s.open[i]
	s.open = s.open[:i]
	text := s.text(htmlTag.ReplaceAllString(s.src[tag.from:end], ""))
	switch {
	case name == "form":
		s.form = ""
	case name == "summary" && i > 0:
		s.open[i-1].summary = text
	case tag.kind == "" || text == "" || s.within("warning") || tag.kind == "note" && s.within("note"):
		// No safeguard, or said with the sentence around it.
	case tag.kind == "button":
		s.add("button", tag.cond, tag.fold, s.form+": button"+s.attrs(tag.attrs, buttonAttrs)+": "+text)
	case tag.kind == "action":
		s.add("action", tag.cond, tag.fold, s.text(tagAttr(tag.attrs, "href"))+": "+text)
	case tag.kind == "note" && !slices.Contains(spokenPages, s.file) && !safeguardSlot.MatchString(text) &&
		!safeguardWords.MatchString(templateAction.ReplaceAllString(text, "")):
		// A plain sentence.
	default:
		s.add(tag.kind, tag.cond, tag.fold, text)
	}
}

func (s *safeguardScan) add(kind, cond, fold, text string) {
	for _, field := range []*string{&cond, &fold} {
		if *field == "" {
			*field = "-"
		}
	}
	s.out = append(s.out, safeguardLine{text: strings.Join([]string{s.file, kind, cond, fold, text}, " | "), in: s.define})
}

// within reports whether an element of kind is around the place.
func (s *safeguardScan) within(kind string) bool {
	return slices.ContainsFunc(s.open, func(o openTag) bool { return o.kind == kind })
}

// cond is the innermost condition around the place.
func (s *safeguardScan) cond() string {
	for _, c := range slices.Backward(s.conds) {
		if c != "" {
			return c
		}
	}
	return ""
}

// fold is the nearest details around the place that does not come open: its
// summary, with the condition that opens it.
func (s *safeguardScan) fold() string {
	for _, o := range slices.Backward(s.open) {
		if o.name != "details" {
			continue
		}
		if opens := s.text(quotedAttr.ReplaceAllString(o.attrs, "")); opens != "open" {
			return strings.TrimSpace("in " + o.summary + " " + opens)
		}
	}
	return ""
}

// attrs writes the named attributes of a tag in one order, then the bare ones
// (required) and what a condition adds.
func (s *safeguardScan) attrs(attrs string, names []string) string {
	var b strings.Builder
	for _, n := range names {
		if v := tagAttr(attrs, n); v != "" {
			b.WriteString(" " + n + `="` + s.text(v) + `"`)
		}
	}
	if bare := s.text(quotedAttr.ReplaceAllString(attrs, "")); bare != "" {
		b.WriteString(" " + bare)
	}
	return b.String()
}

// text puts the actions back and folds the white space.
func (s *safeguardScan) text(masked string) string {
	out := maskedAction.ReplaceAllStringFunc(masked, func(m string) string {
		i, err := strconv.Atoi(m[1 : len(m)-1])
		if err != nil {
			panic(fmt.Sprintf("a mask that is no number: %q", m))
		}
		return s.actions[i]
	})
	return strings.Join(strings.Fields(out), " ")
}

// attrOf is the value of a quoted attribute, "" without it.
func tagAttr(attrs, name string) string {
	for _, m := range quotedAttr.FindAllStringSubmatch(attrs, -1) {
		if m[1] == name {
			return m[2]
		}
	}
	return ""
}
