package portal

import (
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestLifetimeInAPoolBeingRemoved (follow-up 470): in a pool being removed a
// reservation is not made a Lifetime, by its user, an approval or the direct
// switch: not offered, refused with the reason, nothing written. A request made
// before says so, and can still be refused. A pool switched off changes nothing.
func TestLifetimeInAPoolBeingRemoved(t *testing.T) {
	t.Parallel()
	const why = "its pool is being removed"
	pool := func(ga *v1alpha1.GPUReservation, reason string) *v1alpha1.GPUReservation {
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionPoolEnabled,
			Status: metav1.ConditionFalse, Reason: reason, Message: "the controller's words"})
		return ga
	}

	t.Run("the user asks", func(t *testing.T) {
		t.Parallel()
		for reason, code := range map[string]int{v1alpha1.ReasonPoolBeingRemoved: http.StatusConflict, v1alpha1.ReasonPoolDisabled: http.StatusSeeOther} {
			s := newTestServer(t)
			ga := pool(idleAssignment(s, "team-b", "long"), reason)
			s.kube.put(ga)
			const path = "/namespaces/team-b/assignments/long/lifetime"
			offered := strings.Contains(assignmentOf(t, namespacesBody(t, s), "team-b", "long"), `action="`+path+`"`)
			if offered != (code == http.StatusSeeOther) {
				t.Errorf("%s: Request Lifetime offered: %t", reason, offered)
			}
			rec := s.postForm(t, path, "alice", lifetimeForm(ga), true)
			if rec.Code != code || (code == http.StatusConflict) != (len(s.kube.writes) == 0) {
				t.Errorf("%s: %d, writes %v", reason, rec.Code, s.kube.writes)
			}
			if got := textOf(rec.Body.String()); code == http.StatusConflict && !strings.Contains(got, why) {
				t.Errorf("%s: %s", reason, got)
			}
		}
	})

	t.Run("a request made before", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		s.kube.put(pool(lifetimeRequest(s, "requested", nil, v1alpha1.ReasonAwaitingApproval), v1alpha1.ReasonPoolBeingRemoved))
		s.kube.put(pool(lifetimeRequest(s, "approved", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"},
			v1alpha1.ReasonNotRenewable), v1alpha1.ReasonPoolBeingRemoved))
		body := namespacesBody(t, s)
		for name, chip := range map[string]string{"requested": "Lifetime approval pending", "approved": "Lifetime approved: not possible"} {
			block := assignmentOf(t, body, "team-b", name)
			if !strings.Contains(block, chip) || !strings.Contains(block, ": it cannot become a Lifetime, "+why+".") ||
				strings.Contains(block, "unless an administrator") || strings.Contains(block, "for now") {
				t.Errorf("%s: %s", name, block)
			}
		}
	})

	t.Run("an administrator decides", func(t *testing.T) {
		t.Parallel()
		s := newAdminServer(t)
		setLifetimeLimit(s, "40Gi")
		ga := pool(waitingLifetimeRequest(s, "team-b", "wanted"), v1alpha1.ReasonPoolBeingRemoved)
		s.kube.put(ga)
		ga = s.kube.get(ga.Namespace, ga.Name)
		body := s.do("GET", "/admin/approvals", "root").Body.String()
		if f := formTo(t, body, "/admin/approvals/team-b/wanted/approve"); !strings.Contains(f.HTML, "disabled") || !strings.Contains(body, why) {
			t.Errorf("Approve is offered, or without the reason: %s", f.HTML)
		}
		if strings.Contains(formTo(t, body, "/admin/approvals/team-b/wanted/refuse").HTML, "disabled") {
			t.Error("Refuse is disabled")
		}
		rec := s.adminPost(t, "/admin/approvals/team-b/wanted/approve", "root", decisionForm(ga), true)
		if got := textOf(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(got, why) || !strings.Contains(got, "Pool being removed") || len(s.kube.writes) != 0 {
			t.Errorf("approve: %d %s, writes %v", rec.Code, got, s.kube.writes)
		}
		form := decisionForm(ga)
		form.Set("reason", "the pool goes")
		if rec := s.adminPost(t, "/admin/approvals/team-b/wanted/refuse", "root", form, true); rec.Code != http.StatusSeeOther {
			t.Errorf("refuse: %d %s", rec.Code, textOf(rec.Body.String()))
		}
		if got := s.kube.get("team-b", "wanted"); got.Spec.Approval == nil || got.Spec.Approval.Decision != v1alpha1.DecisionRefused {
			t.Errorf("after the refusal: %+v", got.Spec.Approval)
		}
	})

	t.Run("the direct switch", func(t *testing.T) {
		t.Parallel()
		s := newAdminServer(t)
		setLifetimeLimit(s, "40Gi")
		ga := pool(idleAssignment(s, "team-b", "plain"), v1alpha1.ReasonPoolBeingRemoved)
		s.kube.put(ga)
		rec := s.adminPost(t, "/admin/assignments/team-b/plain/lifetime", "root", decisionForm(ga), true)
		if got := textOf(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(got, why) || len(s.kube.writes) != 0 {
			t.Errorf("make lifetime: %d %s, writes %v", rec.Code, got, s.kube.writes)
		}
	})
}
