package portal

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/portal/ui"
)

// routeHelp is the Help page, the user manual rendered from
// docs/user-guide.md, for every signed-in user. It holds no script.
const routeHelp = "/help"

// routeAdminGuide is the Admin view's Guide, rendered from
// docs/admin-guide.md; administrators only, like every Admin route.
const routeAdminGuide = "/admin/guide"

// The two guides, rendered once from the copies embedded in the binary: no
// file is read from disk and nothing is fetched.
var (
	userGuide  = sync.OnceValue(func() *guide { return embeddedGuide("user-guide.md", "help") })
	adminGuide = sync.OnceValue(func() *guide { return embeddedGuide("admin-guide.md", "guide") })
)

type guideTopic struct{ Path, Title string }

// Only these embedded pages become routes. No request path enters a file lookup.
var userTopics = sync.OnceValue(func() map[string]*guide {
	return guidePagesFor(routeHelp, "user", "help", userGuide(), strings.Fields("getting-started reserve-a-gpu use-it-in-your-pod extend-or-renew release waiting-list quotas-and-costs idle-release faq-and-troubleshooting"))
})
var adminTopics = sync.OnceValue(func() map[string]*guide {
	return guidePagesFor(routeAdminGuide, "admin", "guide", adminGuide(), strings.Fields("pools-and-sizes teams settings health-and-cards observe operations backup-and-restore reference"))
})

func guidePagesFor(root, folder, prefix string, full *guide, slugs []string) map[string]*guide {
	pages := map[string]*guide{}
	topics := make([]guideTopic, len(slugs))
	for i, slug := range slugs {
		path := root + "/" + slug
		page := embeddedGuide(folder+"/"+slug+".md", prefix)
		topics[i] = guideTopic{Path: path, Title: page.Title}
		page.Path = path
		page.Root = root
		page.Topics = topics
		if i > 0 {
			page.Previous = &topics[i-1]
		}
		if i+1 < len(topics) {
			page.Next = &topics[i+1]
		}
		pages[path] = page
	}
	complete := *full
	complete.Topics = topics
	complete.Root = root
	complete.Path = root
	pages[root] = &complete
	return pages
}

func embeddedGuide(name, prefix string) *guide {
	src, err := fs.ReadFile(ui.Docs(), name)
	if err != nil {
		panic(err) // the file is embedded
	}
	text := string(src)
	if strings.Contains(name, "/") {
		// Source topics link up to sibling manuals. The renderer only accepts known guides.
		lines := strings.Split(text, "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "<!-- part ") {
				lines[i] = ""
				continue
			}
			lines[i] = strings.ReplaceAll(line, "](../", "](")
		}
		text = strings.Join(lines, "\n")
	}
	g := renderGuide(text, prefix)
	return &g
}

// helpPage is the data of the Help page.
type helpPage struct {
	// DocsURL is the link to the same guide on the documentation site
	// (--docs-url); empty: no link, the page names docs/user-guide.md.
	DocsURL string
	Query   string
	Matches []guideMatch
}

type guideMatch struct {
	Topic guideTopic
	Line  string
}

// Index the same allowlisted user files as the topic routes, in reading order.
// Keep plain text for html/template to escape, including example commands.
var userGuideLines = sync.OnceValue(func() []guideMatch {
	return guideLinesFor(userTopics()[routeHelp].Topics, "user", routeHelp)
})

var adminGuideLines = sync.OnceValue(func() []guideMatch {
	return guideLinesFor(adminTopics()[routeAdminGuide].Topics, "admin", routeAdminGuide)
})

func guideLinesFor(topics []guideTopic, folder, root string) []guideMatch {
	var lines []guideMatch
	for _, topic := range topics {
		name := folder + "/" + strings.TrimPrefix(topic.Path, root+"/") + ".md"
		src, err := fs.ReadFile(ui.Docs(), name)
		if err != nil {
			panic(err) // files are embedded
		}
		for _, raw := range strings.Split(string(src), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "<!--") || strings.HasPrefix(line, "```") {
				continue
			}
			lines = append(lines, guideMatch{Topic: topic, Line: guideLineText(line)})
		}
	}
	return lines
}

func guideLineText(line string) string {
	var text strings.Builder
	line = strings.TrimLeft(line, "# ")
	for len(line) > 0 {
		if line[0] == '[' {
			if label, _, n, ok := cutLink(line); ok {
				text.WriteString(label)
				line = line[n:]
				continue
			}
		}
		text.WriteByte(line[0])
		line = line[1:]
	}
	return strings.NewReplacer("**", "", "`", "").Replace(text.String())
}

func (h *helpPage) search(query string, lines []guideMatch) {
	h.Query = strings.TrimSpace(query)
	if h.Query == "" {
		return
	}
	terms := make(map[string]struct{})
	for _, word := range strings.Fields(strings.ToLower(h.Query)) {
		terms[word] = struct{}{}
	}
nextLine:
	for _, match := range lines {
		line := strings.ToLower(match.Line)
		for term := range terms {
			if !strings.Contains(line, term) {
				continue nextLine
			}
		}
		h.Matches = append(h.Matches, match)
	}
}

// ParseDocsURL checks --docs-url: empty, or an https URL with a host and
// no user information. It returns the URL without surrounding white space.
func ParseDocsURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return "", fmt.Errorf("docs URL %q is not a URL", s)
	case !strings.EqualFold(u.Scheme, "https"):
		return "", fmt.Errorf("docs URL %q: the scheme must be https", s)
	case u.Opaque != "" || u.Hostname() == "":
		return "", errors.New("docs URL has no host")
	case u.User != nil:
		return "", errors.New("docs URL must not hold user information")
	}
	return u.String(), nil
}

// handleHelpPage is GET /help.
func (s *Server) handleHelpPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	admin, err := s.checker.IsAdmin(r.Context(), id)
	if err != nil {
		s.log.Warn("admin check failed", "user", id.User, "error", err)
	}
	docs, _ := ParseDocsURL(s.cfg.DocsURL)
	help := &helpPage{DocsURL: docs}
	if r.URL.Path == routeHelp {
		help.search(r.URL.Query().Get("q"), userGuideLines())
	}
	s.render(w, r, "help", pageData{User: id.User, Admin: admin, Active: "help", Help: help, Guide: userTopics()[r.URL.Path]})
}

// handleAdminGuidePage is GET /admin/guide (route has checked the
// administrator).
func (s *Server) handleAdminGuidePage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	data, ok := s.adminPage(w, r, id, "guide")
	if !ok {
		return
	}
	data.Guide = adminTopics()[r.URL.Path]
	data.Help = &helpPage{}
	if r.URL.Path == routeAdminGuide {
		data.Help.search(r.URL.Query().Get("q"), adminGuideLines())
	}
	s.render(w, r, "admin_guide", data)
}
