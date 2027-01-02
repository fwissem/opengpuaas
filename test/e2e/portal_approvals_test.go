//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// lifetimeRequestAs creates alice's Lifetime request of 20Gi on the first pool
// in ns and waits until it runs (Reserved, as Timed).
func lifetimeRequestAs(t *testing.T, ns, name string) *v1alpha1.GPUReservation {
	t.Helper()
	return reservedAs(t, ns, name, v1alpha1.KindLifetime)
}

// reservedAs creates alice's reservation of kind in ns, naming her as the
// requester (the portal decides on no reservation without one), and waits
// until it runs.
func reservedAs(t *testing.T, ns, name string, kind v1alpha1.ReservationKind) *v1alpha1.GPUReservation {
	t.Helper()
	ga := newAssignment(ns, name)
	ga.Spec.Kind, ga.Spec.Requester = kind, testUser
	createAs(t, userClient(t), ga)
	waitForAssignment(t, ga, 3*time.Minute, name+" Reserved as Timed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil
	})
	return ga
}

// waitUnchanged waits until the controller has stopped writing to ga, which is
// Reserved (settling: its version holds and its first usage figures are there),
// so a portal form opened next carries the version a confirm will find: a write
// in between answers 409 "Changed since you looked".
func waitUnchanged(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	source, _ := controllerArg(t, "activity-source")
	s := settling{measured: source != "" && source != "none"}
	poll(t, 2*time.Minute, ga.Name+" stops changing", func(ctx context.Context) (bool, string) {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
			return false, err.Error()
		}
		return s.see(&cur), fmt.Sprintf("resourceVersion %s, usage figures written %v", cur.ResourceVersion, cur.Status.Usage != nil)
	})
}

// lifetimeTeam makes a team of one namespace where alice may edit, with the
// given lifetime limit on the first pool in its GPUTeam ("" for none).
func lifetimeTeam(t *testing.T, prefix, limit string) string {
	t.Helper()
	team := newTeam(t, prefix)
	ns := teamNamespaces(t, team, 1)[0]
	grantEdit(t, ns)
	tp := v1alpha1.TeamPool{Pool: firstPool()}
	if limit != "" {
		q := resource.MustParse(limit)
		tp.LifetimeLimit = &q
	}
	setTeamPools(t, team, tp)
	return ns
}

// approvalsForm polls the Approvals page until it offers the form to action.
func approvalsForm(t *testing.T, admin *http.Client, host, action string) (htmlForm, string) {
	t.Helper()
	var f htmlForm
	var body string
	poll(t, 2*time.Minute, "/admin/approvals offers "+action, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin/approvals", nil)
		if err != nil {
			return false, err.Error()
		}
		body = string(b)
		var ok bool
		f, ok = findForm(body, action)
		return code == http.StatusOK && ok, fmt.Sprintf("status %d", code)
	})
	return f, body
}

// TestPortalApprovesLifetime: gpu-admin approves alice's Lifetime request on
// the Approvals page; it becomes an active Lifetime with no end date, and its
// trail names the administrator. A second request is refused with a reason;
// alice's My reservations shows the refusal and that it runs as Timed. As
// alice, the page and its writes are 404.
func TestPortalApprovesLifetime(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	ns := lifetimeTeam(t, "e2e-pal", card.first.times(2))
	wanted := lifetimeRequestAs(t, ns, "wanted")
	refused := lifetimeRequestAs(t, ns, "refused")

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)

	approve := "/admin/approvals/" + ns + "/" + wanted.Name + "/approve"
	// Let status writes settle before opening each form. A stale POST must still fail.
	waitUnchanged(t, wanted)
	f, _ := approvalsForm(t, admin, host, approve)
	if code, loc, resp, err := portalPost(admin, host, approve, f.fields); err != nil || code != http.StatusSeeOther || loc != "/admin/approvals" {
		t.Fatalf("POST %s: %d Location %q (%v); body %.500s", approve, code, loc, err, resp)
	}
	got := waitForAssignment(t, wanted, 2*time.Minute, wanted.Name+" an active Lifetime with no end date", func(g *v1alpha1.GPUReservation) bool {
		return g.Spec.Approval != nil && g.Spec.Approval.Decision == v1alpha1.DecisionApproved && g.Spec.Approval.By == adminTestUser &&
			meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionLifetime) && g.Status.ExpiresAt == nil
	})
	if trail := trailOf(t, got); len(trail) == 0 || trail[len(trail)-1].By != adminTestUser || !strings.Contains(trail[len(trail)-1].What, "Approved Lifetime") {
		t.Errorf("the trail of %s does not show the approval: %+v", wanted.Name, trail)
	}
	poll(t, time.Minute, "an event AdminLifetimeApproved on "+wanted.Name, func(ctx context.Context) (bool, string) {
		var list corev1.EventList
		if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
			return false, err.Error()
		}
		for _, e := range list.Items {
			if e.InvolvedObject.Kind == "GPUReservation" && e.InvolvedObject.Name == wanted.Name && e.Reason == "AdminLifetimeApproved" {
				return true, ""
			}
		}
		return false, fmt.Sprintf("%d events in %s, none of them", len(list.Items), ns)
	})

	refuse := "/admin/approvals/" + ns + "/" + refused.Name + "/refuse"
	waitUnchanged(t, refused)
	f, _ = approvalsForm(t, admin, host, refuse)
	f.fields.Set("reason", "no room this quarter")
	if code, _, resp, err := portalPost(admin, host, refuse, f.fields); err != nil || code != http.StatusSeeOther {
		t.Fatalf("POST %s: %d (%v); body %.500s", refuse, code, err, resp)
	}
	waitForAssignment(t, refused, time.Minute, refused.Name+" refused, still Timed", func(g *v1alpha1.GPUReservation) bool {
		return g.Spec.Approval != nil && g.Spec.Approval.Decision == v1alpha1.DecisionRefused &&
			g.Spec.Approval.Reason == "no room this quarter" && g.Status.ExpiresAt != nil && g.Status.Phase == v1alpha1.PhaseReserved
	})

	session := portalLogin(t, host, tr, oauth, testUser, password)
	poll(t, time.Minute, "alice's My reservations shows the refusal", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
		if err != nil {
			return false, err.Error()
		}
		// F15 b: one grey note under the dates carries the reason, never a
		// red "Lifetime refused"; line 3 of the card keeps the end date.
		page := string(b)
		return code == http.StatusOK && strings.Contains(page, "Reason: no room this quarter. To ask again, make a new reservation.") &&
				!strings.Contains(page, "Lifetime refused") && strings.Contains(page, `<p class="card-when"><time`),
			fmt.Sprintf("status %d", code)
	})
	// The direct switch: gpu-admin makes a Timed reservation of alice's
	// Lifetime from its confirmation; 20 GB of the 40 GB limit are left.
	direct := reservedAs(t, ns, "direct", v1alpha1.KindTimed)
	// The form carries the version it shows: a controller status write after
	// Reserved would answer 409 Changed since you looked (seen on a gate).
	waitUnchanged(t, direct)
	var cur v1alpha1.GPUReservation
	if err := k8sClient.Get(opCtx(t), client.ObjectKeyFromObject(direct), &cur); err != nil {
		t.Fatal(err)
	}
	switchPath := "/admin/assignments/" + ns + "/" + direct.Name + "/lifetime"
	code, _, page, err := portalDo(admin, http.MethodGet, host, switchPath+"?uid="+string(cur.UID), nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET the switch's confirmation: %d (%v)", code, err)
	}
	sw := adminForm(t, string(page), switchPath, "", "")
	if code, _, resp, err := portalPost(admin, host, switchPath, sw.fields); err != nil || code != http.StatusSeeOther {
		t.Fatalf("POST %s: %d (%v); body %.500s", switchPath, code, err, resp)
	}
	waitForAssignment(t, direct, 2*time.Minute, direct.Name+" made an active Lifetime", func(g *v1alpha1.GPUReservation) bool {
		return g.Spec.Kind == v1alpha1.KindLifetime && g.Spec.Approval != nil && g.Spec.Approval.By == adminTestUser &&
			meta.IsStatusConditionTrue(g.Status.Conditions, v1alpha1.ConditionLifetime)
	})

	if code, _, _, err := portalDo(session, http.MethodGet, host, "/admin/approvals", nil); err != nil || code != http.StatusNotFound {
		t.Errorf("GET /admin/approvals as %s: %d (%v), want 404", testUser, code, err)
	}
	for _, p := range []string{approve, refuse, "/admin/assignments/" + ns + "/" + refused.Name + "/lifetime"} {
		if code, _, _, err := portalPost(session, host, p, url.Values{csrfField: {"forged"}, "uid": {"x"}}); err != nil || code != http.StatusNotFound {
			t.Errorf("POST %s as %s: %d (%v), want 404", p, testUser, code, err)
		}
	}
}

// TestPortalApproveRefusedOverLimit: with no lifetime limit (0), Approve is
// disabled with the reason, and a POST of the form answers 409 and decides
// nothing; the request keeps running as Timed.
func TestPortalApproveRefusedOverLimit(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	ns := lifetimeTeam(t, "e2e-pao", "")
	ga := lifetimeRequestAs(t, ns, "over")

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	approve := "/admin/approvals/" + ns + "/" + ga.Name + "/approve"
	waitUnchanged(t, ga) // else the 409 below can be that of a moved version
	f, body := approvalsForm(t, admin, host, approve)
	if !strings.Contains(body, "choose a lifetime limit") || !strings.Contains(body, `disabled aria-describedby="why-`) {
		t.Errorf("Approve is not disabled with the limit-0 reason")
	}
	code, _, resp, err := portalPost(admin, host, approve, f.fields)
	if err != nil || code != http.StatusConflict || !strings.Contains(resp, "No room in the lifetime limit") {
		t.Fatalf("POST %s: %d (%v), want 409; body %.500s", approve, code, err, resp)
	}
	got := waitForAssignment(t, ga, time.Minute, ga.Name+" still undecided and Timed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	if got.Spec.Approval != nil || got.Status.ExpiresAt == nil {
		t.Errorf("a refused approval decided: %+v, expiresAt %v", got.Spec.Approval, got.Status.ExpiresAt)
	}
}
