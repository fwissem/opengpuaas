//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The portal's user views of the service levels and the reservation kinds
// (step 7k5): alice, with the edit role on a fresh namespace of her own team
// at the first level, through the Route.

// levelsSession is alice's portal session on a fresh namespace mine of its
// own team at level default, where she has the edit role.
type levelsSession struct {
	c    *http.Client
	host string
	mine string
}

func newLevelsSession(t *testing.T, prefix string) levelsSession {
	t.Helper()
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	mine := newTestNamespace(t, prefix)
	labelTeam(t, mine)
	grantEdit(t, mine)
	return levelsSession{c: portalLogin(t, host, tr, oauth, testUser, password), host: host, mine: mine}
}

// page polls GET path until ok accepts the body (the access reviews, the
// namespace listings and the inventory are cached for a moment), and returns
// it.
func (s levelsSession) page(t *testing.T, path, what string, ok func(body string) bool) string {
	t.Helper()
	var body string
	poll(t, 3*time.Minute, what, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(s.c, http.MethodGet, s.host, path, nil)
		if err != nil {
			return false, err.Error()
		}
		body = string(b)
		return code == http.StatusOK && ok(body), fmt.Sprintf("status %d, text %.600s", code, textOfHTML(body))
	})
	return body
}

// card is the namespace's card on My reservations.
func (s levelsSession) card(body string) string {
	return regexp.MustCompile(`(?s)<section class="card" id="` + regexp.QuoteMeta(s.mine) + `">.*?</section>`).FindString(body)
}

// unlabelNS removes the label key from a namespace as the cluster
// administrator.
func unlabelNS(t *testing.T, name, key string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]any{key: nil}}})
	if err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{}
	ns.Name = name
	if err := k8sClient.Patch(opCtx(t), ns, client.RawPatch(types.MergePatchType, body)); err != nil {
		t.Fatalf("remove label %s from %s: %v", key, name, err)
	}
}

// TestPortalNoLevelMessage: a namespace of a team without a service level
// shows the plain sentence and no Assign link on My reservations, the same
// sentence and no pool on Assign, and a request by hand is refused (403)
// without creating anything.
func TestPortalNoLevelMessage(t *testing.T) {
	s := newLevelsSession(t, "e2e-portal-nolevel")
	levelKey, _ := paramValue(t, "levelLabel")
	unlabelNS(t, s.mine, levelKey)
	want := "This namespace has no access level yet, so it cannot get GPUs. Ask an administrator to set one."
	body := s.page(t, "/namespaces", "My reservations shows the no-level sentence for "+s.mine, func(b string) bool {
		return strings.Contains(textOfHTML(s.card(b)), want)
	})
	// No level chip exists any more (F9 wording M8): the check is that no
	// link or button offers to reserve here (Reserve here, Reserve a GPU).
	if card := s.card(body); strings.Contains(card, `href="/assign?namespace=`+s.mine+`"`) {
		t.Errorf("the card of a namespace without a level offers to reserve: %.800s", textOfHTML(card))
	}
	assign := s.page(t, "/assign?namespace="+url.QueryEscape(s.mine), "Assign shows the no-level sentence", func(b string) bool {
		return strings.Contains(textOfHTML(b), want)
	})
	if strings.Contains(assign, `type="radio"`) || strings.Contains(assign, `method="post" action="/assign"`) {
		t.Error("Assign offers a pool or the request form without a level")
	}
	// The page has no form of its own: the CSRF token is the sign-out page's, the one place of the Sign out form.
	signOut := s.page(t, "/sign-out", "the sign-out confirmation", func(b string) bool { return strings.Contains(b, `action="/sign-out"`) })
	form := url.Values{csrfField: {pageForm(t, signOut, "/sign-out").fields.Get(csrfField)}, "namespace": {s.mine},
		"pool": {firstPool()}, "size": {card.first.slice}, "days": {"1"}, "name": {"e2e-nolevel"}}
	code, _, resp, err := portalPost(s.c, s.host, "/assign", form)
	if err != nil || code != http.StatusForbidden || !strings.Contains(textOfHTML(resp), want) {
		t.Errorf("POST /assign without a level: %d (%v), body %.500s", code, err, textOfHTML(resp))
	}
	ga := &v1alpha1.GPUReservation{}
	if err := k8sClient.Get(opCtx(t), client.ObjectKey{Namespace: s.mine, Name: "e2e-nolevel"}, ga); !apierrors.IsNotFound(err) {
		t.Errorf("a refused request created %s: %v", "e2e-nolevel", err)
	}
}

// TestPortalPoolsOfMyLevel: with the second pool opened at level gold, a
// namespace at level default sees it listed and disabled with the level
// that opens it; raised to gold, the pool can be chosen.
func TestPortalPoolsOfMyLevel(t *testing.T) {
	s := newLevelsSession(t, "e2e-portal-levelpools")
	restorePool(t, secondPool)
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"default": false, "level": "gold"}})
	if err != nil {
		t.Fatal(err)
	}
	gp := &v1alpha1.GPUPool{}
	gp.Name = secondPool
	if err := k8sClient.Patch(opCtx(t), gp, client.RawPatch(types.MergePatchType, body)); err != nil {
		t.Fatalf("open %s at level gold: %v", secondPool, err)
	}
	// The one list (F9 PR 3): a pool's rows are its options pool/size; a
	// closed pool is one greyed row with its reason, offering nothing.
	offered := func(form, pool string) bool {
		return regexp.MustCompile(`<option value="` + regexp.QuoteMeta(pool) + `/[^"]+"( selected)?>`).MatchString(form)
	}
	path := "/assign?namespace=" + url.QueryEscape(s.mine)
	form := s.page(t, path, secondPool+" greyed at level default", func(b string) bool {
		return !offered(b, secondPool) && strings.Contains(textOfHTML(b), "Needs a higher access level") && strings.Contains(textOfHTML(b), "needs access level gold. Ask an administrator to raise yours.")
	})
	if !offered(form, firstPool()) {
		t.Errorf("the default pool %s is not selectable at level default", firstPool())
	}
	labelLevel(t, s.mine, "gold")
	s.page(t, path, secondPool+" selectable at level gold", func(b string) bool { return offered(b, secondPool) })
}

// TestPortalPoolFullMessage: with both 40Gi devices of the second pool taken
// by the test, a request of 40Gi there through the portal is no longer
// refused (409, O14) but created (Part B decision 1): it joins the waiting
// list, and its NoCapacity message begins with exactly "Pool X is full,
// contact the administrator.".
func TestPortalPoolFullMessage(t *testing.T) {
	// Here and not for the package: with refused settings the size is empty.
	fullRow := regexp.MustCompile(regexp.QuoteMeta(gbLabel(card.second.slice)) + ` slice - full - (nobody|[1-9][0-9]*) waiting\b`)
	s := newLevelsSession(t, "e2e-portal-poolfull")
	requireTwoSlices(t)
	waitPoolBFree(t)
	for _, name := range []string{"e2e-fill-a", "e2e-fill-b"} {
		ga := poolBAssignment(s.mine, name, card.second.slice)
		createAssignment(t, ga)
		waitReserved(t, ga)
	}
	path := "/assign?namespace=" + url.QueryEscape(s.mine) + "&pool=" + url.QueryEscape(secondPool)
	body := s.page(t, path, "the inventory shows no free "+card.second.slice+" device of "+secondPool, func(b string) bool {
		// The row's words in GB (decision 37); its value stays pool/40Gi.
		// A full size names who waits instead of "0 of 2 free" (F9 R9).
		return fullRow.MatchString(textOfHTML(b))
	})
	form := pageForm(t, body, "/assign")
	form.fields.Set("pick", secondPool+"/"+card.second.slice)
	form.fields.Set("days", "1")
	form.fields.Set("name", "e2e-full")
	want := "Pool " + secondPool + " is full, contact the administrator."
	code, _, resp, err := portalPost(s.c, s.host, "/assign", form.fields)
	if err != nil || code != http.StatusSeeOther {
		t.Fatalf("POST /assign on a full pool: %d (%v), want 303; body %.500s", code, err, textOfHTML(resp))
	}
	// The one that the portal made, with its uid: what is deleted and looked at from here.
	full := waitForAssignment(t, poolBAssignment(s.mine, "e2e-full", card.second.slice), time.Minute, "made by the portal", func(*v1alpha1.GPUReservation) bool { return true })
	if m := full.Spec.Memory; full.Spec.Pool != secondPool || m == nil || m.Cmp(*sliceOf(card.second.slice)) != 0 || full.Spec.Requester != testUser {
		t.Fatalf("the portal made %+v, want %s of %s for %s", full.Spec, card.second.slice, secondPool, testUser)
	}
	// It waits on the list: deleted first at the end, so it never takes a
	// device the next test needs.
	t.Cleanup(func() { deleteAssignment(t, full) })
	if msg := waitNoCapacity(t, full); !strings.HasPrefix(msg, want) {
		t.Errorf("NoCapacity message %q does not begin with %q", msg, want)
	}
	assertNoClaim(t, full)
}

// TestPortalExtendStopsAtMaximum: My reservations offers Extend in whole days
// up to the creation plus the level's maximum (720h at level default); more
// days are refused with the portal's sentence (decision 42: the days still
// addable, before admission is asked) and nothing changes; the days left
// are accepted, and Extend is then no longer offered.
func TestPortalExtendStopsAtMaximum(t *testing.T) {
	s := newLevelsSession(t, "e2e-portal-extend")
	ga := newAssignment(s.mine, "e2e-extend") // 1h
	createAssignment(t, ga)
	waitReserved(t, ga)
	path := "/namespaces/" + s.mine + "/assignments/" + ga.Name + "/extend"
	body := s.page(t, "/namespaces", "My reservations offers Extend for "+ga.Name, func(b string) bool {
		return strings.Contains(b, `action="`+path+`"`)
	})
	// F9 wording M55, M94: the form's chips, and the refusal's sentence.
	const chips, bound = "Up to 29 more days 30 days maximum in total", "You can add at most 29 more days (30 days maximum in total)."
	if !strings.Contains(textOfHTML(s.card(body)), chips) || !strings.Contains(s.card(body), `max="29"`) {
		t.Errorf("the Extend form does not stop at the maximum: %.800s", textOfHTML(s.card(body)))
	}
	form := pageForm(t, body, path)
	form.fields.Set("days", "30")
	code, _, resp, err := portalPost(s.c, s.host, path, form.fields)
	if err != nil || code != http.StatusUnprocessableEntity || !strings.Contains(textOfHTML(resp), bound) {
		t.Errorf("30 more days: %d (%v), want 422; body %.500s", code, err, textOfHTML(resp))
	}
	form.fields.Set("days", "29")
	if code, _, resp, err := portalPost(s.c, s.host, path, form.fields); err != nil || code != http.StatusSeeOther {
		t.Fatalf("29 more days: %d (%v); body %.500s", code, err, textOfHTML(resp))
	}
	got := &v1alpha1.GPUReservation{}
	if err := k8sClient.Get(opCtx(t), client.ObjectKeyFromObject(ga), got); err != nil || got.Spec.Duration == nil || got.Spec.Duration.Duration != 697*time.Hour {
		t.Fatalf("after 29 days: %v %v, want spec.duration 697h", err, got.Spec.Duration)
	}
	s.page(t, "/namespaces", "Extend no longer offered at the maximum", func(b string) bool {
		return strings.Contains(b, `id="`+s.mine+"/"+ga.Name+`"`) && !strings.Contains(b, `action="`+path+`"`)
	})
}

// TestPortalRequestLifetime: Request Lifetime on a Timed reservation writes
// kind Lifetime and no approval; My reservations then shows it waiting for an
// administrator, running as Timed; the same form again is stale (409).
func TestPortalRequestLifetime(t *testing.T) {
	s := newLevelsSession(t, "e2e-portal-lifetime")
	ga := newAssignment(s.mine, "e2e-lifetime")
	createAssignment(t, ga)
	waitReserved(t, ga)
	path := "/namespaces/" + s.mine + "/assignments/" + ga.Name + "/lifetime"
	body := s.page(t, "/namespaces", "My reservations offers Request Lifetime for "+ga.Name, func(b string) bool {
		return strings.Contains(b, `action="`+path+`"`)
	})
	form := pageForm(t, body, path)
	if form.fields.Get("uid") == "" || form.fields.Get("generation") == "" {
		t.Fatal("the Request Lifetime form carries no uid or generation")
	}
	if code, loc, resp, err := portalPost(s.c, s.host, path, form.fields); err != nil || code != http.StatusSeeOther || loc != "/namespaces#"+s.mine+"/"+ga.Name {
		t.Fatalf("POST lifetime: %d Location %q (%v); body %.500s", code, loc, err, textOfHTML(resp))
	}
	got := &v1alpha1.GPUReservation{}
	if err := k8sClient.Get(opCtx(t), client.ObjectKeyFromObject(ga), got); err != nil || got.Spec.Kind != v1alpha1.KindLifetime || got.Spec.Approval != nil {
		t.Fatalf("after the request: %v, kind %q approval %v", err, got.Spec.Kind, got.Spec.Approval)
	}
	if code, _, _, err := portalPost(s.c, s.host, path, form.fields); err != nil || code != http.StatusConflict {
		t.Errorf("the same form again: %d (%v), want 409", code, err)
	}
	s.page(t, "/namespaces", "My reservations shows the request waiting", func(b string) bool {
		text := textOfHTML(s.card(b))
		return strings.Contains(text, "Lifetime approval pending") && strings.Contains(text, "Your timed reservation ends ")
	})
}
