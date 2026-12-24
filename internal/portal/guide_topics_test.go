package portal

import (
	"bytes"
	stdhtml "html"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

var (
	topicTag  = regexp.MustCompile(`<[^>]*>`)
	guideLink = regexp.MustCompile(`rel="(prev|next)" href="([^"]*)"`)
	guideMark = strings.NewReplacer("#", "", "*", "", "`", "")
)

// topicOpening is the title of a topic's source and how its text starts, up
// to a full stop or a link, without the Markdown marks.
func topicOpening(src string) (title, opening string) {
	for line := range strings.Lines(src) {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "<!-- part "):
		case title == "":
			title = strings.TrimPrefix(line, "# ")
		default:
			opening, _, _ = strings.Cut(strings.TrimSpace(guideMark.Replace(line)), ".")
			opening, _, _ = strings.Cut(opening, "[")
			return title, opening
		}
	}
	return title, ""
}

// guideLinks is where the links of a page with this rel lead.
func guideLinks(html, rel string) []string {
	var hrefs []string
	for _, m := range guideLink.FindAllStringSubmatch(html, -1) {
		if m[1] == rel {
			hrefs = append(hrefs, m[2])
		}
	}
	return hrefs
}

func TestGuideTopics(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tc := range []struct {
		root, user string
		slugs      []string
	}{
		{"/help", "alice", strings.Fields("getting-started reserve-a-gpu use-it-in-your-pod extend-or-renew release waiting-list quotas-and-costs idle-release faq-and-troubleshooting")},
		{"/admin/guide", "root", strings.Fields("pools-and-sizes teams settings health-and-cards observe operations backup-and-restore reference")},
	} {
		folder := "user"
		if tc.user == "root" {
			folder = "admin"
		}
		for _, dir := range []fs.FS{os.DirFS("../../docs"), ui.Docs()} {
			files, err := fs.Glob(dir, folder+"/*.md")
			if err != nil || len(files) != len(tc.slugs) {
				t.Fatalf("unexpected topic inventory for %s: %v", folder, err)
			}
		}
		full := s.do("GET", tc.root, tc.user).Body.String()
		for i, slug := range tc.slugs {
			name := folder + "/" + slug + ".md"
			want, err := os.ReadFile("../../docs/" + name)
			if err != nil {
				t.Fatal(err)
			}
			got, err := fs.ReadFile(ui.Docs(), name)
			if err != nil || !bytes.Equal(want, got) {
				t.Errorf("stale embedded %s", name)
			}
			path := tc.root + "/" + slug
			rec := s.do("GET", path, tc.user)
			html := rec.Body.String()
			if !strings.Contains(html, `href="`+path+`" aria-current="location"`) || strings.Count(html, `aria-current="location"`) != 1 {
				t.Errorf("wrong topic highlighted on %s", path)
			}
			if rec.Code != 200 || !strings.Contains(full, `href="`+path+`"`) || strings.Count(html, "<h1>") != 1 || strings.Contains(html, "<!-- part") {
				t.Errorf("broken guide topic %s", path)
			}
			title, opening := topicOpening(string(want))
			if !strings.Contains(html, "<h1>"+title+"</h1>") {
				t.Errorf("%s does not have the heading %q", path, title)
			}
			_, text, _ := strings.Cut(html, `<section class="card guide">`)
			text = strings.TrimSpace(text)
			if strings.HasPrefix(text, `<nav class="toc"`) { // the contents come before the text
				_, text, _ = strings.Cut(text, "</nav>")
			}
			text = strings.TrimSpace(stdhtml.UnescapeString(topicTag.ReplaceAllString(text, "")))
			if opening == "" || !strings.HasPrefix(text, opening) {
				t.Errorf("the text of %s starts %.80q, want its own %q", path, text, opening)
			}
			for rel, at := range map[string]int{"prev": i - 1, "next": i + 1} {
				var neighbor []string
				if at >= 0 && at < len(tc.slugs) {
					neighbor = []string{tc.root + "/" + tc.slugs[at]}
				}
				if got := guideLinks(html, rel); !slices.Equal(got, neighbor) {
					t.Errorf("the %s link of %s leads to %q, want %q", rel, path, got, neighbor)
				}
			}
			if tc.user == "root" && s.do("GET", path, "alice").Code != 404 {
				t.Errorf("admin topic exposed: %s", path)
			}
		}
		if s.do("GET", tc.root+"/unknown", tc.user).Code != 404 {
			t.Error("unknown topic accepted")
		}
	}
}
