package portal

import (
	"regexp"
	"strings"
	"testing"
)

// TestRenderGuide pins each construct the renderer knows, as golden
// snippets of the body it makes.
func TestRenderGuide(t *testing.T) {
	t.Parallel()
	const copyButton = `<button type="button" class="btn btn-link" data-copy="p-snippet" hidden>Copy</button>`
	tests := []struct {
		name, src, want string
	}{
		{"heading with a github slug", "## How deleting and expiry work",
			`<h2 id="how-deleting-and-expiry-work">How deleting and expiry work</h2>`},
		{"heading levels three and four", "### Three\n#### Four",
			`<h3 id="three">Three</h3>` + "\n" + `<h4 id="four">Four</h4>`},
		{"heading with code and punctuation", "### `/admin`: assignments and history",
			`<h3 id="admin-assignments-and-history"><code>/admin</code>: assignments and history</h3>`},
		{"repeated heading", "## Use\n## Use\n## Use",
			`<h2 id="use">Use</h2>` + "\n" + `<h2 id="use-1">Use</h2>` + "\n" + `<h2 id="use-2">Use</h2>`},
		{"repeat taken by a later heading", "## A\n## A\n## A 1",
			`<h2 id="a">A</h2>` + "\n" + `<h2 id="a-1">A</h2>` + "\n" + `<h2 id="a-1-1">A 1</h2>`},
		{"ids of the page are not taken", "## Main\n## Toasts\n## Report\n## Export",
			`<h2 id="main-1">Main</h2>` + "\n" + `<h2 id="toasts-1">Toasts</h2>` + "\n" + `<h2 id="report-1">Report</h2>` + "\n" + `<h2 id="export-1">Export</h2>`},
		{"snippet ids are not taken", "## P snippet\n## P snippet 2",
			`<h2 id="section-p-snippet">P snippet</h2>` + "\n" + `<h2 id="section-p-snippet-2">P snippet 2</h2>`},
		{"five hashes are text", "##### five", `<p>##### five</p>`},
		{"paragraph lines joined", "one\ntwo\n\nthree", "<p>one two</p>\n<p>three</p>"},
		{"unordered list", "- a\n- b", "<ul>\n<li>a</li>\n<li>b</li>\n</ul>"},
		{"ordered list as steps", "1. a\n2. b", "<ol class=\"steps\">\n<li>a</li>\n<li>b</li>\n</ol>"},
		{"item continued on the next line", "1. a\n   b\n2. c", "<ol class=\"steps\">\n<li>a b</li>\n<li>c</li>\n</ol>"},
		{"loose list is one list", "1. a\n\n2. b", "<ol class=\"steps\">\n<li>a</li>\n<li>b</li>\n</ol>"},
		{"list then paragraph", "- a\n\nafter", "<ul>\n<li>a</li>\n</ul>\n<p>after</p>"},
		{"list kinds do not mix", "- a\n1. b", "<ul>\n<li>a</li>\n</ul>\n<ol class=\"steps\">\n<li>b</li>\n</ol>"},
		{"fenced code with copy", "```yaml\nx: <1>\n  y: \"&\"\n```",
			"<div class=\"code-block\">\n<pre class=\"snippet\" id=\"p-snippet\" tabindex=\"0\">x: &lt;1&gt;\n  y: &#34;&amp;&#34;</pre>\n" + copyButton + "\n</div>"},
		{"second code block numbered", "```\na\n```\n\n```sh\nb\n```",
			"<div class=\"code-block\">\n<pre class=\"snippet\" id=\"p-snippet\" tabindex=\"0\">a</pre>\n" + copyButton + "\n</div>\n" +
				"<div class=\"code-block\">\n<pre class=\"snippet\" id=\"p-snippet-2\" tabindex=\"0\">b</pre>\n" +
				`<button type="button" class="btn btn-link" data-copy="p-snippet-2" hidden>Copy</button>` + "\n</div>"},
		{"unclosed fence runs to the end", "```\na\n\nb", "<div class=\"code-block\">\n<pre class=\"snippet\" id=\"p-snippet\" tabindex=\"0\">a\n\nb</pre>\n" + copyButton + "\n</div>"},
		{"code inside a step", "1. **Use.** Add:\n   ```yaml\n   spec:\n     a: b\n   ```\n2. Next.",
			"<ol class=\"steps\">\n<li><strong>Use.</strong> Add:\n<div class=\"code-block\">\n<pre class=\"snippet\" id=\"p-snippet\" tabindex=\"0\">spec:\n  a: b</pre>\n" +
				copyButton + "\n</div></li>\n<li>Next.</li>\n</ol>"},
		{"text after code inside a step", "1. Add:\n   ```\n   x\n   ```\n   Then run it.\n2. Next.",
			"<ol class=\"steps\">\n<li>Add:\n<div class=\"code-block\">\n<pre class=\"snippet\" id=\"p-snippet\" tabindex=\"0\">x</pre>\n" +
				copyButton + "\n</div>\nThen run it.</li>\n<li>Next.</li>\n</ol>"},
		{"table without a separator row is text", "| a | b |\n| c | d |", "<p>| a | b | | c | d |</p>"},
		{"inline code keeps its text", "run `oc get <x> **y**`", "<p>run <code>oc get &lt;x&gt; **y**</code></p>"},
		{"bold with code inside", "**the `a` b**", "<p><strong>the <code>a</code> b</strong></p>"},
		{"unclosed marks are text", "a ` b ** c [d](e", "<p>a ` b ** c [d](e</p>"},
		{"portal link", "open [Assign](/assign)", `<p>open <a href="/assign">Assign</a></p>`},
		{"anchor link", "see [Pools](#pools)", `<p>see <a href="#pools">Pools</a></p>`},
		{"user guide link", "[the user guide](user-guide.md)", `<p><a href="/help">the user guide</a></p>`},
		{"admin guide link with anchor", "[Pools](admin-guide.md#pools)", `<p><a href="/admin/guide#pools">Pools</a></p>`},
		{"other docs file named", "[install.md](install.md)", `<p>install.md</p>`},
		{"other docs file with its name added", "[the install guide](install.md#cut)", `<p>the install guide (install.md)</p>`},
		{"external link is text", "[a site](https://example.com/x)", `<p>a site</p>`},
		{"script link is text", "[x](javascript:alert(1))", `<p>x)</p>`},
		{"odd path is text", `[x](/a"onclick=1)`, `<p>x</p>`},
		{"protocol-relative is text", "[x](//example.com)", `<p>x</p>`},
		{"table", "| A | B |\n|---|---|\n| `a` | **b** |\n| c | d |",
			"<div class=\"table-scroll\">\n<table class=\"table table-compact\">\n<thead><tr><th scope=\"col\">A</th><th scope=\"col\">B</th></tr></thead>\n<tbody>\n" +
				"<tr><td><code>a</code></td><td><strong>b</strong></td></tr>\n<tr><td>c</td><td>d</td></tr>\n</tbody>\n</table>\n</div>"},
		{"html is text", "<script>alert(1)</script> & <b>", "<p>&lt;script&gt;alert(1)&lt;/script&gt; &amp; &lt;b&gt;</p>"},
		{"windows line ends", "## A\r\n\r\ntext\r\n", "<h2 id=\"a\">A</h2>\n<p>text</p>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := strings.TrimSpace(string(renderGuide(tt.src, "p").Body)); got != tt.want {
				t.Errorf("renderGuide(%q):\n got %q\nwant %q", tt.src, got, tt.want)
			}
		})
	}
}

// TestRenderGuideTitleAndContents: the first first-level heading is the
// title, out of the body; the second-level headings are the contents.
func TestRenderGuideTitleAndContents(t *testing.T) {
	t.Parallel()
	g := renderGuide("# User <guide>\n\nIntro.\n\n## One `a`\n\n### Sub\n\n## One a\n", "p")
	if g.Title != "User <guide>" {
		t.Errorf("title %q", g.Title)
	}
	if strings.Contains(string(g.Body), "<h1") || strings.Contains(string(g.Body), "guide&gt;") {
		t.Errorf("the title is in the body: %s", g.Body)
	}
	want := []guideHeading{{ID: "one-a", Text: "One a"}, {ID: "one-a-1", Text: "One a"}}
	if len(g.Contents) != len(want) || g.Contents[0] != want[0] || g.Contents[1] != want[1] {
		t.Errorf("contents %+v, want %+v", g.Contents, want)
	}
}

var (
	guideTag  = regexp.MustCompile(`<(/?)([a-z0-9]+)((?: [a-z-]+(?:="[^"<>]*")?)*)>`)
	guideAttr = regexp.MustCompile(` ([a-z-]+)(?:="[^"<>]*")?`)
	guideHref = regexp.MustCompile(`href="([^"]*)"`)
	// guideHrefAllowed is what a link of a guide may point to: a portal path
	// of plain segments and an optional anchor, or an anchor alone.
	guideHrefAllowed = regexp.MustCompile(`^(?:/|(?:/[a-z0-9_-]+)+/?)?(?:#[a-z0-9_-]+)?$`)
	// guideAttrs are the attributes the renderer may write.
	guideAttrs = map[string]bool{"id": true, "class": true, "href": true, "type": true, "data-copy": true, "hidden": true, "scope": true, "tabindex": true}
	// guideTags are the elements the renderer may write.
	guideTags = map[string]bool{"h1": true, "h2": true, "h3": true, "h4": true, "p": true, "ul": true, "ol": true, "li": true,
		"strong": true, "code": true, "pre": true, "div": true, "button": true, "a": true, "table": true, "thead": true,
		"tbody": true, "tr": true, "th": true, "td": true}
)

// checkGuideHTML fails when body holds a tag the renderer does not write,
// an unbalanced tag, a < or > that is not part of a tag, or a link that
// leaves the portal.
func checkGuideHTML(t *testing.T, src, body string) {
	t.Helper()
	var stack []string
	for _, m := range guideTag.FindAllStringSubmatch(body, -1) {
		name := m[2]
		if !guideTags[name] {
			t.Fatalf("input %q: tag <%s> in %q", src, name, body)
		}
		for _, a := range guideAttr.FindAllStringSubmatch(m[3], -1) {
			if !guideAttrs[a[1]] {
				t.Fatalf("input %q: attribute %s in %q", src, a[1], body)
			}
		}
		if m[1] == "" {
			stack = append(stack, name)
			continue
		}
		if len(stack) == 0 || stack[len(stack)-1] != name {
			t.Fatalf("input %q: unbalanced </%s> in %q", src, name, body)
		}
		stack = stack[:len(stack)-1]
	}
	if len(stack) != 0 {
		t.Fatalf("input %q: unclosed %v in %q", src, stack, body)
	}
	if rest := guideTag.ReplaceAllString(body, ""); strings.ContainsAny(rest, "<>") {
		t.Fatalf("input %q: a raw < or > outside the tags in %q", src, body)
	}
	for _, m := range guideHref.FindAllStringSubmatch(body, -1) {
		if m[1] == "" || !guideHrefAllowed.MatchString(m[1]) {
			t.Fatalf("input %q: link %q leaves the portal", src, m[1])
		}
	}
}

// FuzzRenderGuide: whatever the input, the body is well formed, every text
// is escaped and no link leaves the portal. Plain go test runs the seeds.
func FuzzRenderGuide(f *testing.F) {
	for _, seed := range []string{
		"", "#", "# t\n## a\n### b", "<script>alert(1)</script>", "`<img src=x onerror=alert(1)>`",
		"**<b>**", "[<x>](/a)", "[x](/a\"><script>)", "[x](javascript:alert(1))", "[x](https://example.com)",
		"| <a> | b |\n|---|---|\n| c |", "|\n|-|\n|", "1. ```\n<x>\n", "- a\n  - b\n    ```\n    c", "```\n```\n```",
		"\x00\xff<\r\n>", "[`a`](#b) **[c](/d)**", "**a [b** c](/d)", "1. a\n\n   b\n\n2. c", "## \"'<>&",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		g := renderGuide(src, "p")
		checkGuideHTML(t, src, string(g.Body))
		for _, h := range g.Contents {
			if strings.ContainsAny(h.ID, "<>\"' ") {
				t.Fatalf("input %q: heading id %q", src, h.ID)
			}
		}
	})
}
