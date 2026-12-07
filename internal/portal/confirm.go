package portal

import (
	"net/http"
	"net/url"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// The rule of 5 Dec 2026 (docs/architecture.md, "Confirmation before a
// destructive action"): every action that frees, deletes, stops, refuses,
// revokes or switches something off goes through a confirmation page first,
// which says what will happen and whether it can be undone. A release, a
// delete or a reclaim of a reservation and the MIG switch have their own
// pages; a settings write that reduces something comes here: its form is
// shown again as hidden fields with confirm=yes, and the handler goes on
// only with that field. confirm_rule_test.go holds every POST route to it.

// changePage is the confirmation of a settings write that reduces something.
type changePage struct {
	// Title is the question; Effects say what will happen, Undo whether
	// and how it can be undone.
	Title   string
	Effects []string
	Undo    string
	// Action is the route the form posts to again, Fields the form as it
	// came (the CSRF token is issued afresh), Verb the button's text, Back
	// where Cancel leads.
	Action string
	Fields url.Values
	Verb   string
	Back   string
}

// change is what a reducing write asks to confirm: nothing, when effects is
// empty.
type change struct {
	title, verb, undo string
	effects           []string
	back              string
}

// undoBySettingBack is the undo of a settings write: nothing running stops.
const undoBySettingBack = "It can be undone: set the values back. Nothing running is stopped by this change."

// confirmChange returns true when the write may go on: c has no effect to
// confirm, or the form carries confirm=yes. Otherwise it shows the
// confirmation of the Admin view, with the form's fields in it, and returns
// false.
func (s *Server) confirmChange(w http.ResponseWriter, r *http.Request, id auth.Identity, c change) bool {
	if len(c.effects) == 0 || r.PostForm.Get(fieldConfirm) == confirmYes {
		return true
	}
	tok, err := s.csrf.Token(w, r, id)
	if err != nil {
		s.log.Error("issuing a CSRF token failed", "error", err)
		s.refuseInternal(w, r)
		return false
	}
	fields := url.Values{}
	for k, vs := range r.PostForm {
		if k != auth.CSRFFieldName && k != fieldConfirm {
			fields[k] = vs
		}
	}
	admin, active := isAdminPath(r.URL.Path), "namespaces" // the user's kept renew route is not an Admin page
	if admin {
		active = "admin"
	}
	data := pageData{User: id.User, Admin: admin, Active: active, AdminSection: adminSection(c.back), CSRF: tok, Change: &changePage{
		Title: c.title, Effects: c.effects, Undo: c.undo, Action: r.URL.Path, Fields: fields, Verb: c.verb, Back: c.back,
	}}
	s.render(w, r, "confirm_change", data)
	return false
}

// lowered tells that a limit goes from from to to (nil: no limit) and lands
// below held, what is held under it now; a limit held unknown (nil) counts
// any lowering.
func lowered(from, to, held *resource.Quantity) bool {
	if to == nil || (from != nil && to.Cmp(*from) >= 0) {
		return false
	}
	return held == nil || to.Cmp(*held) < 0
}

// lifetimeOrZero is a lifetime limit for lowered: an absent one is 0, not "no
// limit" (GPUPool.spec.lifetimeLimit).
func lifetimeOrZero(q *resource.Quantity) *resource.Quantity {
	if q == nil {
		return &resource.Quantity{}
	}
	return q
}

// heldText says what is held against a lowered limit: the figure, or that
// it cannot be read now.
func heldText(held *resource.Quantity) string {
	if held == nil {
		return "what is held cannot be read now"
	}
	return gbText(held) + " is held"
}
