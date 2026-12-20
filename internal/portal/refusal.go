package portal

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// Refusals. A refused request outside /api/ (a page, or a form's POST) gets
// the message page: a short title, one sentence that says why in plain
// language, what to do, and a way back. A request under /api/ keeps its
// short plain body. The status code is the same either way.
//
// A refusal page never shows the Admin marker: it may come from a write
// handler, which reads no cached right. The pages of a 404 and of a 500
// show no user either, so that a 404 is the same page whether the object is
// missing or hidden from the user (and whatever the path), and a 500 does
// not depend on what failed.

// The sentences of the refusals.
const (
	textNotFound     = "There is nothing here, or you may not see it."
	textUnavailable  = "The cluster did not answer. Try again in a moment."
	textInternal     = "Something went wrong on the portal. Try again; if it keeps happening, tell an administrator."
	textStale        = "This page was open too long, or your session changed. Reload the page and try again."
	textTooMany      = "Too many changes in a short time. Wait a minute and try again."
	textMethod       = "This address does not take that kind of request. Go back and use the page's own links and buttons."
	textSignInAgain  = "Your session could not be used for this. Reload the page to sign in again, then try again."
	textNoNamespace  = "The form names no namespace. Go back, choose one and try again."
	textBadNamespace = "That is not a valid namespace name. Go back, choose a namespace from the list and try again."
	textWriteFailEnd = ". Try again; if it keeps happening, tell an administrator."
)

// textNotAllowed is the refusal of a fresh access check in namespace ns.
func textNotAllowed(ns string) string {
	return "You are not allowed to do this in namespace " + ns + "."
}

// textNoTeam is the refusal of a write in a namespace without a team: the
// team label key is absent or empty there (or the namespace does not exist).
func textNoTeam(ns, key string) string {
	return "Namespace " + ns + " is not part of a team (the namespace label " + key + " names it), so it cannot get GPUs. Ask your cluster administrator to add it to a team."
}

// textNoTeamYet is the row of a namespace without a team on My reservations
// and the refusal of a request for it (decision 44).
const textNoTeamYet = "This namespace cannot get GPUs yet: ask a cluster administrator to give it a team."

// textNoLevel is what a namespace of team with no GPU service level (no level
// label, or one the levels do not name) shows on My reservations and Assign, and
// the refusal of a write there. It does not name the administrator.
func textNoLevel(team string) string {
	return "This namespace belongs to team " + team + " but has no access level set yet, so it cannot get GPUs. Ask an administrator to set it; you cannot set it yourself."
}

// textLevelsUnreadable is what the pages show, and a write's refusal (503),
// while the service level settings of the policy parameters cannot be read.
const textLevelsUnreadable = "The access level settings cannot be read now, so no GPU can be requested or changed. Try again in a moment; if it keeps happening, tell an administrator."

// textTeamDisabled is the refusal of a new assignment or a renewal in a team
// an administrator switched off.
func textTeamDisabled(team string) string {
	return "Team " + team + " is switched off by an administrator: it takes no new GPU and no renewal. Ask an administrator to switch it on."
}

// isAPIPath tells whether r is under /api/, whose refusals stay plain.
func isAPIPath(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/")
}

// refusal is one refused request.
type refusal struct {
	code int
	// plain is the body of the refusal on an API path.
	plain string
	// title and text are those of the page.
	title, text string
	// back and backText, when back is set, are the way back; otherwise
	// backFor finds it.
	back, backText string
	// anonymous leaves the user out of the page.
	anonymous bool
}

// refuse answers r with f: the plain body on an API path, else the message
// page.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, f refusal) {
	if isAPIPath(r) {
		plain(w, f.code, f.plain)
		return
	}
	back, backText := f.back, f.backText
	if back == "" {
		back, backText = s.backFor(r)
	}
	data := pageData{Message: &messagePage{Title: f.title, Text: f.text, Back: back, BackText: backText}}
	if !f.anonymous {
		if id, ok := auth.FromContext(r.Context()); ok {
			data.User = id.User
		}
	}
	// No identity for renderStatus: a refusal sets no cookie and shows no
	// user (its header's Sign out is the link to GET /sign-out, which needs
	// no token).
	s.renderStatus(w, r.WithContext(auth.WithIdentity(r.Context(), auth.Identity{})), f.code, "message", data)
}

// refuseNotFound answers 404. The page is the same for every 404: it shows
// no user and leads to the inventory.
func (s *Server) refuseNotFound(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusNotFound, plain: "not found", title: "Not found", text: textNotFound,
		back: routeInventory, backText: "Back to Free GPUs", anonymous: true})
}

// refuseReleased answers 404 for a reservation of a namespace the user may
// act in that is gone: released in another tab, or never there. It says so
// and leads to the page that lists the reservations (My reservations, or the
// Admin view), not to the inventory.
func (s *Server) refuseReleased(w http.ResponseWriter, r *http.Request) {
	back, backText := routeNamespacesPage, "Back to My reservations"
	if isAdminPath(r.URL.Path) {
		back, backText = routeAdmin, "Back to Admin"
	}
	s.refuse(w, r, refusal{code: http.StatusNotFound, plain: "not found", title: "Already released",
		text: "This reservation was already released, or it never existed. Nothing is left to change.",
		back: back, backText: backText, anonymous: true})
}

// refuseUnavailable answers 503: an access review, the identity or the
// cluster's API did not answer.
func (s *Server) refuseUnavailable(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusServiceUnavailable, plain: "service unavailable", title: "No answer from the cluster", text: textUnavailable})
}

// refuseInternal answers 500; the caller logs the error.
func (s *Server) refuseInternal(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusInternalServerError, plain: "internal error", title: "Something went wrong", text: textInternal, anonymous: true})
}

// refuseNotAllowed answers 403 for a fresh access check that denied the
// user in namespace ns, a name the user gave.
func (s *Server) refuseNotAllowed(w http.ResponseWriter, r *http.Request, ns string) {
	text := textNotAllowed(ns)
	switch {
	case ns == "":
		text = textNoNamespace
	case len(validation.IsDNS1123Label(ns)) > 0:
		// Never echo a name that is not a valid label: it is free text.
		text = textBadNamespace
	}
	s.refuse(w, r, refusal{code: http.StatusForbidden, plain: "forbidden", title: "Not allowed", text: text})
}

// refuseNoTeam answers 403 for a write in a namespace without a team.
func (s *Server) refuseNoTeam(w http.ResponseWriter, r *http.Request, ns, key string) {
	s.refuse(w, r, refusal{code: http.StatusForbidden, plain: "forbidden", title: "Namespace without a team", text: textNoTeam(ns, key)})
}

// refuseNoTeamYet answers 422 to a request for a GPU in a namespace without
// a team, with the sentence of its row on My reservations (decision 44).
func (s *Server) refuseNoTeamYet(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusUnprocessableEntity, plain: "the namespace has no team", title: "Namespace without a team", text: textNoTeamYet})
}

// refuseNoLevel answers 403 for a user's write in a namespace of team
// without a service level.
func (s *Server) refuseNoLevel(w http.ResponseWriter, r *http.Request, team string) {
	s.refuse(w, r, refusal{code: http.StatusForbidden, plain: "forbidden", title: "No access level yet", text: textNoLevel(team)})
}

// refuseLevelsUnreadable answers 503 for a user's write while the service
// level settings cannot be read (levelSettingsOf logged why).
func (s *Server) refuseLevelsUnreadable(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusServiceUnavailable, plain: "service unavailable", title: "Access level settings unreadable", text: textLevelsUnreadable})
}

// refuseTeamDisabled answers 403 for a new assignment or a renewal in a team
// switched off.
func (s *Server) refuseTeamDisabled(w http.ResponseWriter, r *http.Request, team string) {
	s.refuse(w, r, refusal{code: http.StatusForbidden, plain: "forbidden", title: "Team switched off", text: textTeamDisabled(team)})
}

// refuseStale answers 403 for a write whose CSRF token is missing, stale
// or another session's, or that comes from another site or origin. The
// user is not told which: the caller logs the cause.
func (s *Server) refuseStale(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusForbidden, plain: "forbidden", title: "Reload the page", text: textStale})
}

// refuseTooMany answers 429; the caller sets Retry-After.
func (s *Server) refuseTooMany(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusTooManyRequests, plain: "too many requests", title: "Too many changes", text: textTooMany})
}

// refuseMethod answers 405; the caller sets Allow.
func (s *Server) refuseMethod(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusMethodNotAllowed, plain: "method not allowed", title: "Not possible here", text: textMethod})
}

// refuseWriteFailed answers 502 for a write the API failed for another
// reason than a refusal: plainMsg is the API body, err the failure (its
// detail is logged by the caller, never shown).
func (s *Server) refuseWriteFailed(w http.ResponseWriter, r *http.Request, plainMsg string, err error) {
	s.refuse(w, r, refusal{code: http.StatusBadGateway, plain: plainMsg, title: "Change not made",
		text: "The change could not be made: " + writeFailReason(err) + textWriteFailEnd})
}

// writeFailReason says in a few words, without internal detail, why a
// write failed.
func writeFailReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
		return "the cluster did not answer in time"
	case apierrors.IsTooManyRequests(err):
		return "the cluster is busy"
	case apierrors.IsServiceUnavailable(err):
		return "the cluster's API is not available"
	case apierrors.IsInternalError(err):
		return "the cluster reported an internal error"
	default:
		return "the cluster did not accept it"
	}
}

// refuseAuth answers a refused identity: auth.WriteAuthError on an API
// path; else the page of a 503 when the identity could not be established,
// or a 401 page that asks to reload (a page request, on reload, starts a
// new login: refuseIdentity).
func (s *Server) refuseAuth(w http.ResponseWriter, r *http.Request, err error) {
	if isAPIPath(r) {
		auth.WriteAuthError(w, err)
		return
	}
	if errors.Is(err, auth.ErrUnavailable) {
		s.refuseUnavailable(w, r)
		return
	}
	s.refuse(w, r, refusal{code: http.StatusUnauthorized, plain: "unauthorized", title: "Sign in again", text: textSignInAgain, anonymous: true})
}

// backFor is the way back of a refusal: the form's page for a write, else
// the portal page the browser came from (its Referer, from the public
// origin), else the root.
func (s *Server) backFor(r *http.Request) (string, string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if p, text := formPage(r); p != "" {
			return p, text
		}
	}
	if p := s.refererPage(r); p != "" {
		return p, "Back to the page you came from"
	}
	return routeRoot, "Back to the portal"
}

// formPage is the page holding the form of the write r, or "".
func formPage(r *http.Request) (string, string) {
	p := r.URL.Path
	switch {
	case p == routeAssign:
		// The namespace of the form, when already read (formPage parses no
		// body) and a valid name.
		if ns := strings.TrimSpace(r.PostForm.Get(fieldNamespace)); ns != "" && len(validation.IsDNS1123Label(ns)) == 0 {
			return routeAssign + "?" + url.Values{fieldNamespace: {ns}}.Encode(), "Back to the Assign form"
		}
		return routeAssign, "Back to the Assign form"
	case strings.HasPrefix(p, routeNamespacesPage+"/"):
		return routeNamespacesPage, "Back to My reservations"
	case isAdminPath(p):
		return routeAdmin, "Back to the Admin view"
	}
	return "", ""
}

// refererPage is the path and query of the request's Referer when it is a
// page of the portal at its public origin, or "".
func (s *Server) refererPage(r *http.Request) string {
	vs := r.Header.Values("Referer")
	if s.publicOrigin == "" || len(vs) != 1 {
		return ""
	}
	u, err := url.Parse(vs[0])
	if err != nil || !u.IsAbs() || u.Opaque != "" || u.User != nil {
		return ""
	}
	if origin, ok := canonicalOrigin(u.Scheme, u.Host); !ok || origin != s.publicOrigin {
		return ""
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.HasPrefix(u.Path, "/api/") {
		return ""
	}
	if _, _, _, ok := lookupRoute(s.api, "", u.Path); !ok {
		return ""
	}
	p := u.EscapedPath()
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return p
}
