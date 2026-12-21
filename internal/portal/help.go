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
	return guidePagesFor(routeAdminGuide, "admin", "guide", adminGuide(), strings.Fields("pools-and-sizes teams settings health-and-cards operations reference"))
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
	s.render(w, r, "help", pageData{User: id.User, Admin: admin, Active: "help", Help: &helpPage{DocsURL: docs}, Guide: userTopics()[r.URL.Path]})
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
	s.render(w, r, "admin_guide", data)
}
