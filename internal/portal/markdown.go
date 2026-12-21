package portal

import (
	"fmt"
	"html"
	"html/template"
	"regexp"
	"strings"
)

// guide is a page rendered from one of the guides embedded in the binary
// (docs/user-guide.md for Help, docs/admin-guide.md for the Admin Guide).
type guide struct {
	Topics         []guideTopic
	Root, Path     string
	Previous, Next *guideTopic
	// Title is the text of the file's first first-level heading.
	Title string
	// Contents are the second-level headings, in order.
	Contents []guideHeading
	// Body is everything else, as HTML.
	Body template.HTML
}

// guideHeading is one heading of a guide: its anchor and its text.
type guideHeading struct{ ID, Text string }

var (
	guideOrdered = regexp.MustCompile(`^[0-9]{1,9}\. `)
	// guideLocal is a link that stays in the portal: a path of plain
	// segments and an optional anchor, or an anchor alone.
	guideLocal   = regexp.MustCompile(`^(?:/|(?:/[a-z0-9_-]+)+/?)?(?:#[a-z0-9_-]+)?$`)
	guideHTMLTag = regexp.MustCompile(`<[^>]*>`)
	// guidePages are the docs files the portal shows as pages.
	guidePages = map[string]string{"user-guide.md": routeHelp, "admin-guide.md": routeAdminGuide}
)

// renderGuide renders src, a guide written in the small Markdown subset the
// guides use: ATX headings (# to ####) with GitHub's anchors, paragraphs,
// one level of ordered or unordered list whose items may hold a fenced code
// block, fenced code blocks (with a Copy button whose ids start with
// prefix), tables, and inline code, bold and links. Anything else is text.
// Every text is escaped; links leave the portal never: an absolute URL is
// shown as its text, a docs file as its name, the two guides as their pages.
func renderGuide(src, prefix string) guide {
	// The ids the pages already use are taken (base.html, the billing
	// report); the code blocks' ids are kept apart in slug.
	r := &guideRenderer{prefix: prefix, taken: map[string]bool{"main": true, "toasts": true, "report": true, "export": true}}
	r.blocks(strings.Split(strings.ReplaceAll(src, "\r", ""), "\n"))
	// security: the body is built only from the renderer's own tags and
	// escaped text (template.HTMLEscapeString) and checked hrefs.
	return guide{Title: r.title, Contents: r.contents, Body: template.HTML(r.b.String())} //nolint:gosec // see above
}

// guideRenderer is a line-based state machine over the lines of a guide.
type guideRenderer struct {
	b        strings.Builder
	prefix   string
	snippets int
	taken    map[string]bool
	title    string
	hasTitle bool
	contents []guideHeading
}

func (r *guideRenderer) blocks(lines []string) {
	for i := 0; i < len(lines); {
		line := lines[i]
		switch {
		case strings.TrimSpace(line) == "":
			i++
		case isFence(line):
			i = r.code(lines, i, 0)
			r.b.WriteString("\n")
		case headingLevel(line) > 0:
			r.heading(line)
			i++
		case isTableStart(lines, i):
			i = r.table(lines, i)
		case isListItem(line):
			i = r.list(lines, i)
		default:
			i = r.paragraph(lines, i)
		}
	}
}

func isFence(line string) bool { return strings.HasPrefix(strings.TrimSpace(line), "```") }

// headingLevel is the level of an ATX heading of level 1 to 4, else 0.
func headingLevel(line string) int {
	n := len(line) - len(strings.TrimLeft(line, "#"))
	if n < 1 || n > 4 || !strings.HasPrefix(line[n:], " ") || strings.TrimSpace(line[n:]) == "" {
		return 0
	}
	return n
}

func isListItem(line string) bool {
	return strings.HasPrefix(line, "- ") || guideOrdered.MatchString(line)
}

func isTableStart(lines []string, i int) bool {
	if !strings.HasPrefix(lines[i], "|") || i+1 >= len(lines) {
		return false
	}
	sep := strings.TrimSpace(lines[i+1])
	return strings.HasPrefix(sep, "|") && strings.Contains(sep, "-") && strings.Trim(sep, "|-: ") == ""
}

func isBlockStart(lines []string, i int) bool {
	return isFence(lines[i]) || headingLevel(lines[i]) > 0 || isTableStart(lines, i) || isListItem(lines[i])
}

func (r *guideRenderer) heading(line string) {
	level := headingLevel(line)
	text := strings.TrimSpace(line[level:])
	body := r.inline(text)
	plain := html.UnescapeString(guideHTMLTag.ReplaceAllString(body, ""))
	if level == 1 && !r.hasTitle {
		r.title, r.hasTitle = plain, true
		return
	}
	id := r.slug(plain)
	if level == 2 {
		r.contents = append(r.contents, guideHeading{ID: id, Text: plain})
	}
	fmt.Fprintf(&r.b, "<h%d id=\"%s\">%s</h%d>\n", level, id, body, level)
}

// slug is GitHub's anchor of a heading: lower case, spaces as '-', other
// punctuation dropped, "-1", "-2" and so on while the id is taken (by an
// earlier heading or the page). A slug that could be a code block's id
// (prefix-snippet...) gets "section-" before it.
func (r *guideRenderer) slug(text string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(text) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteRune(c)
		case c == ' ':
			b.WriteByte('-')
		}
	}
	base := b.String()
	switch {
	case base == "":
		base = "section"
	case strings.HasPrefix(base, r.prefix+"-snippet"):
		base = "section-" + base
	}
	id := base
	for n := 1; r.taken[id]; n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	r.taken[id] = true
	return id
}

func (r *guideRenderer) paragraph(lines []string, i int) int {
	var text []string
	for ; i < len(lines) && strings.TrimSpace(lines[i]) != ""; i++ {
		if len(text) > 0 && isBlockStart(lines, i) {
			break
		}
		text = append(text, strings.TrimSpace(lines[i]))
	}
	r.b.WriteString("<p>" + r.inline(strings.Join(text, " ")) + "</p>\n")
	return i
}

// code writes the fenced block opening at lines[i], its lines without the
// indent of the fence, and returns the line after its closing fence. It
// writes no line end after the block.
func (r *guideRenderer) code(lines []string, i, indent int) int {
	var body []string
	for i++; i < len(lines) && !isFence(lines[i]); i++ {
		line := lines[i]
		cut := min(indent, len(line)-len(strings.TrimLeft(line, " ")))
		body = append(body, line[cut:])
	}
	r.snippets++
	id := r.prefix + "-snippet"
	if r.snippets > 1 {
		id = fmt.Sprintf("%s-%d", id, r.snippets)
	}
	fmt.Fprintf(&r.b, "<div class=\"code-block\">\n<pre class=\"snippet\" id=\"%s\" tabindex=\"0\">%s</pre>\n"+
		"<button type=\"button\" class=\"btn btn-link\" data-copy=\"%s\" hidden>Copy</button>\n</div>",
		id, template.HTMLEscapeString(strings.Join(body, "\n")), id)
	return min(i+1, len(lines))
}

// list writes the list starting at lines[i]: its items, each one line
// continued by indented lines (a fenced block among them), blank lines
// between items allowed. An item of the other kind ends the list.
func (r *guideRenderer) list(lines []string, i int) int {
	ordered := guideOrdered.MatchString(lines[i])
	open, end := "<ul>\n", "</ul>\n"
	if ordered {
		open, end = "<ol class=\"steps\">\n", "</ol>\n"
	}
	r.b.WriteString(open)
	for i < len(lines) && isListItem(lines[i]) && guideOrdered.MatchString(lines[i]) == ordered {
		first := strings.TrimPrefix(lines[i], "- ")
		if ordered {
			first = lines[i][len(guideOrdered.FindString(lines[i])):]
		}
		text := []string{strings.TrimSpace(first)}
		afterCode := false
		r.b.WriteString("<li>")
		flush := func() {
			if len(text) > 0 {
				r.b.WriteString(r.inline(strings.Join(text, " ")))
				text = nil
			}
		}
		for i++; i < len(lines); {
			line := lines[i]
			if strings.TrimSpace(line) == "" {
				j := i
				for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
					j++
				}
				i = j
				if j < len(lines) && strings.HasPrefix(lines[j], " ") {
					continue
				}
				break
			}
			if !strings.HasPrefix(line, " ") {
				break
			}
			if isFence(line) {
				flush()
				r.b.WriteString("\n")
				i = r.code(lines, i, len(line)-len(strings.TrimLeft(line, " ")))
				afterCode = true
				continue
			}
			if afterCode {
				r.b.WriteString("\n")
				afterCode = false
			}
			text = append(text, strings.TrimSpace(line))
			i++
		}
		flush()
		r.b.WriteString("</li>\n")
	}
	r.b.WriteString(end)
	return i
}

func (r *guideRenderer) table(lines []string, i int) int {
	r.b.WriteString("<div class=\"table-scroll\">\n<table class=\"table table-compact\">\n<thead><tr>")
	for _, c := range tableCells(lines[i]) {
		r.b.WriteString("<th scope=\"col\">" + r.inline(c) + "</th>")
	}
	r.b.WriteString("</tr></thead>\n<tbody>\n")
	for i += 2; i < len(lines) && strings.HasPrefix(lines[i], "|"); i++ {
		r.b.WriteString("<tr>")
		for _, c := range tableCells(lines[i]) {
			r.b.WriteString("<td>" + r.inline(c) + "</td>")
		}
		r.b.WriteString("</tr>\n")
	}
	r.b.WriteString("</tbody>\n</table>\n</div>\n")
	return i
}

func tableCells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|")
	cells := strings.Split(line, "|")
	for k := range cells {
		cells[k] = strings.TrimSpace(cells[k])
	}
	return cells
}

// inline renders code spans, bold and links in s; every other byte is
// escaped text. An unclosed mark is text.
func (r *guideRenderer) inline(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		switch {
		case s[i] == '`':
			if j := strings.IndexByte(s[i+1:], '`'); j >= 0 {
				b.WriteString("<code>" + template.HTMLEscapeString(s[i+1:i+1+j]) + "</code>")
				i += j + 2
				continue
			}
		case strings.HasPrefix(s[i:], "**"):
			if j := strings.Index(s[i+2:], "**"); j > 0 {
				b.WriteString("<strong>" + r.inline(s[i+2:i+2+j]) + "</strong>")
				i += j + 4
				continue
			}
		case s[i] == '[':
			if text, target, n, ok := cutLink(s[i:]); ok {
				b.WriteString(r.link(text, target))
				i += n
				continue
			}
		}
		// Plain text up to the next possible mark.
		j := strings.IndexAny(s[i+1:], "`*[")
		if j < 0 {
			j = len(s) - i - 1
		}
		b.WriteString(template.HTMLEscapeString(s[i : i+1+j]))
		i += 1 + j
	}
	return b.String()
}

// cutLink cuts "[text](target)" at the start of s; n is its length.
func cutLink(s string) (text, target string, n int, ok bool) {
	k := strings.Index(s, "](")
	if k < 0 {
		return "", "", 0, false
	}
	m := strings.IndexByte(s[k+2:], ')')
	if m < 0 {
		return "", "", 0, false
	}
	text, target = s[1:k], s[k+2:k+2+m]
	if strings.ContainsAny(text, "[]") || strings.ContainsAny(target, " \t") {
		return "", "", 0, false
	}
	return text, target, k + 3 + m, true
}

// link renders a link: in the portal as a link, a guide as a link to its
// page, another docs file as text with its name, anything else as text.
func (r *guideRenderer) link(text, target string) string {
	label := r.inline(text)
	if target != "" && guideLocal.MatchString(target) {
		return `<a href="` + template.HTMLEscapeString(target) + `">` + label + `</a>`
	}
	file, anchor, _ := strings.Cut(target, "#")
	file = strings.TrimPrefix(file, "./")
	if page, ok := guidePages[file]; ok {
		if anchor != "" && guideLocal.MatchString("#"+anchor) {
			page += "#" + anchor
		}
		return `<a href="` + template.HTMLEscapeString(page) + `">` + label + `</a>`
	}
	if strings.HasSuffix(file, ".md") && !strings.Contains(file, ":") && !strings.Contains(text, file) {
		return label + " (" + template.HTMLEscapeString(file) + ")"
	}
	return label
}
