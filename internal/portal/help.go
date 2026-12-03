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

func embeddedGuide(name, prefix string) *guide {
	src, err := fs.ReadFile(ui.Docs(), name)
	if err != nil {
		panic(err) // the file is embedded
	}
	g := renderGuide(string(src), prefix)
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
	s.render(w, r, "help", pageData{User: id.User, Admin: admin, Active: "help", Help: &helpPage{DocsURL: docs}, Guide: userGuide()})
}

// handleAdminGuidePage is GET /admin/guide (route has checked the
// administrator).
func (s *Server) handleAdminGuidePage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	data, ok := s.adminPage(w, r, id, "guide")
	if !ok {
		return
	}
	data.Guide = adminGuide()
	s.render(w, r, "admin_guide", data)
}
