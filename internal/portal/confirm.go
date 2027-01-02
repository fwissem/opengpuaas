package portal

import (
	"cmp"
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
	// Plain: nothing is reduced or lost (the page of a cost, estimate.go).
	Plain bool
}

// change is what a reducing write asks to confirm: nothing, when effects is
// empty.
type change struct {
	title, verb, undo string
	effects           []string
	back              string
	// Of the page of a cost only (confirmCost): active is its navigation
	// entry, seen the estimate it shows.
	active, seen string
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
	s.showChange(w, r, id, c)
	return false
}

// showChange shows the page that asks to confirm c, with the form's fields.
func (s *Server) showChange(w http.ResponseWriter, r *http.Request, id auth.Identity, c change) {
	tok, err := s.csrf.Token(w, r, id)
	if err != nil {
		s.log.Error("issuing a CSRF token failed", "error", err)
		s.refuseInternal(w, r)
		return
	}
	fields := url.Values{}
	for k, vs := range r.PostForm {
		if k != auth.CSRFFieldName && k != fieldConfirm && k != fieldSeen {
			fields[k] = vs
		}
	}
	if c.seen != "" {
		fields.Set(fieldSeen, c.seen)
	}
	admin, active := isAdminPath(r.URL.Path), cmp.Or(c.active, "namespaces") // the user's kept renew route is not an Admin page
	if admin {
		active = "admin"
	}
	data := pageData{User: id.User, Admin: admin, Active: active, AdminSection: adminSection(c.back), CSRF: tok, Change: &changePage{
		Title: c.title, Effects: c.effects, Undo: c.undo, Action: r.URL.Path, Fields: fields, Verb: c.verb, Back: c.back, Plain: c.seen != "",
	}}
	s.render(w, r, "confirm_change", data)
}

// lowered tells that a limit goes from from to to (nil: no limit): any
// lowering of a limit that was set is confirmed, whatever is held under it
// (decision 51); a limit set where there was none is, only when it lands
// below held, what is held under it now (nil: not known, counts).
func lowered(from, to, held *resource.Quantity) bool {
	switch {
	case to == nil:
		return false
	case from != nil:
		return to.Cmp(*from) < 0
	}
	return held == nil || to.Cmp(*held) < 0
}

// orZero is a lifetime limit with the meaning of absent: 0, so that no
// Lifetime is activated (not "no limit"). Clearing the field is a lowering to
// 0 and reads "0 GB".
func orZero(q *resource.Quantity) *resource.Quantity {
	if q == nil {
		return &resource.Quantity{}
	}
	return q
}

// loweredText says a limit goes from from to to, and what is held under it:
// the figure, or that it cannot be read now.
func loweredText(from, to, held *resource.Quantity) string {
	h := "what is held cannot be read now"
	if held != nil {
		h = gbText(held) + " is held"
	}
	return "goes from " + gbText(from) + " to " + gbText(to) + " while " + h
}
