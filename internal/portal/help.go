package portal

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// routeHelp is the Help page: a short summary of how GPU access works, for
// every signed-in user. It holds no script.
const routeHelp = "/help"

// helpPage is the data of the Help page.
type helpPage struct {
	// DocsURL is the link to the full user guide (--docs-url); empty: the
	// page says the guide ships with the release.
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
	s.render(w, r, "help", pageData{User: id.User, Admin: admin, Active: "help", Help: &helpPage{DocsURL: docs}})
}
