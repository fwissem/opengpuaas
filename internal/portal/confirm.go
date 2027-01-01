package portal

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strconv"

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
	// Plain: the button takes nothing away, so it is not red. Changed: what
	// was confirmed is not what stands here now. YAML is what to put in Git
	// instead.
	Plain, Changed bool
	YAML           string
}

// change is what a reducing write asks to confirm: nothing, when effects is
// empty. With facts it always asks.
type change struct {
	title, verb, undo string
	effects           []string
	back              string
	// facts: the effects are what the administrator decides on, read again at
	// the button. When one of them is not what the page showed, or the pool is
	// not the one seen (zero: none is shown), the page asks again. So no line
	// may hold what moves by itself, such as free cards or the time.
	facts bool
	seen  ConfirmedPool
	// plain and yaml: Plain and YAML of the page.
	plain bool
	yaml  string
	// Of the page of a cost only (confirmCost): active is its navigation
	// entry, cost the estimate it shows.
	active, cost string
}

// The form fields that carry what a page with facts showed: a digest of each
// line, and the UID and generation of the pool. On the page of a cost,
// fieldSeen names the estimate (seenCost). They compare and protect
// nothing; the form is protected as every other.
const (
	fieldSeen           = "seen"
	fieldSeenUID        = "seenUID"
	fieldSeenGeneration = "seenGeneration"
)

// undoBySettingBack is the undo of a settings write: nothing running stops.
const undoBySettingBack = "It can be undone: set the values back. Nothing running is stopped by this change."

// confirmChange returns true when the write may go on: c has no effect to
// confirm and no facts, or the form carries confirm=yes, of facts with what the page showed
// (sameFacts). Otherwise it shows the confirmation of the Admin view, with the
// form's fields in it, and returns false.
func (s *Server) confirmChange(w http.ResponseWriter, r *http.Request, id auth.Identity, c change) bool {
	if !c.facts && len(c.effects) == 0 || r.PostForm.Get(fieldConfirm) == confirmYes && (!c.facts || sameFacts(r.PostForm, c)) {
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
		switch k {
		case auth.CSRFFieldName, fieldConfirm, fieldSeen, fieldSeenUID, fieldSeenGeneration:
		default:
			fields[k] = vs
		}
	}
	effects, changed := c.effects, c.facts && r.PostForm.Get(fieldConfirm) == confirmYes && r.PostForm.Has(fieldSeenUID)
	if c.facts {
		fields[fieldSeen] = factDigests(c.effects)
		fields.Set(fieldSeenUID, string(c.seen.UID))
		fields.Set(fieldSeenGeneration, strconv.FormatInt(c.seen.Generation, 10))
	}
	if changed {
		effects = markNew(c.effects, r.PostForm[fieldSeen])
	}
	if c.cost != "" {
		fields.Set(fieldSeen, c.cost)
	}
	admin, active := isAdminPath(r.URL.Path), cmp.Or(c.active, "namespaces") // the user's kept renew route is not an Admin page
	if admin {
		active = "admin"
	}
	data := pageData{User: id.User, Admin: admin, Active: active, AdminSection: adminSection(c.back), CSRF: tok, Change: &changePage{
		Title: c.title, Effects: effects, Undo: c.undo, Action: r.URL.Path, Fields: fields, Verb: c.verb, Back: c.back,
		Plain: c.plain || c.cost != "", Changed: changed, YAML: c.yaml,
	}}
	s.render(w, r, "confirm_change", data)
}

// sameFacts tells whether form carries what c shows now: the pool, its
// version, and each line, in any order.
func sameFacts(form url.Values, c change) bool {
	return form.Get(fieldSeenUID) == string(c.seen.UID) &&
		form.Get(fieldSeenGeneration) == strconv.FormatInt(c.seen.Generation, 10) &&
		slices.Equal(slices.Sorted(slices.Values(form[fieldSeen])), slices.Sorted(slices.Values(factDigests(c.effects))))
}

// factDigests is the digest of each line.
func factDigests(lines []string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		sum := sha256.Sum256([]byte(line))
		out[i] = hex.EncodeToString(sum[:8])
	}
	return out
}

// markNew is lines, each one without a digest in seen marked, in words.
func markNew(lines, seen []string) []string {
	out := slices.Clone(lines)
	for i, digest := range factDigests(lines) {
		if !slices.Contains(seen, digest) {
			out[i] = "Changed: " + out[i]
		}
	}
	return out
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
