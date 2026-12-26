package portal

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestMoreTimeOnANodeThatLeft (decision 117): the portal refuses more time on
// a node that is out of the pool when it can read the pool's nodes; when it
// cannot, it stores the time and does not say that it was granted.
func TestMoreTimeOnANodeThatLeft(t *testing.T) {
	t.Parallel()
	const refusal = "The GPU is on a node that is no longer in the pool"
	world := func(t *testing.T, node string, readErr error, accepted *v1alpha1.PoolClassNodes) (testServer, *v1alpha1.GPUReservation) {
		t.Helper()
		s := newAdminServer(t)
		s.srv.cfg.ManagedPools = []string{"pool-a"}
		s.invr.mu.Lock()
		s.invr.poolClassErr = readErr
		s.invr.poolClasses = map[string]*v1alpha1.GPUPoolClass{"pool-a": {ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}, Status: v1alpha1.GPUPoolClassStatus{Accepted: accepted}}}
		s.invr.mu.Unlock()
		ga := idleAssignment(s, "team-b", "long")
		ga.Status.Node = node
		s.kube.put(ga)
		return s, s.kube.get("team-b", "long")
	}
	const user, admin = "/namespaces/team-b/assignments/long/", "/admin/assignments/team-b/long/renew"
	ask := map[string]func(s testServer, ga *v1alpha1.GPUReservation) (int, string, string){}
	send := func(path, who string, form func(*v1alpha1.GPUReservation) url.Values) func(testServer, *v1alpha1.GPUReservation) (int, string, string) {
		return func(s testServer, ga *v1alpha1.GPUReservation) (int, string, string) {
			post := s.postForm
			if who == "root" {
				post = s.adminPost
			}
			rec := post(t, path, who, form(ga), true)
			flash := ""
			for _, c := range rec.Result().Cookies() {
				if c.Name == flashCookie {
					flash = flashTexts[c.Value]
				}
			}
			return rec.Code, textOf(rec.Body.String()), flash
		}
	}
	ask["Add days"] = send(user+"extend", "alice", func(ga *v1alpha1.GPUReservation) url.Values { return extendForm(ga, "2") })
	ask["Renew"] = send(user+"renew", "alice", func(ga *v1alpha1.GPUReservation) url.Values { return renewForm(ga, "72h") })
	ask["Renew by an administrator"] = send(admin, "root", func(ga *v1alpha1.GPUReservation) url.Values { return renewForm(ga, "72h") })

	chosen := &v1alpha1.PoolClassNodes{Nodes: []string{"node-1"}}
	const unsure = "Stored. Not granted if the GPU's node is no longer in the pool."
	for name, do := range ask {
		for _, tt := range []struct {
			name     string
			node     string
			err      error
			accepted *v1alpha1.PoolClassNodes
			code     int
			flash    string
		}{
			{name: "the node left", node: "node-2", accepted: chosen, code: http.StatusConflict},
			{name: "the node is in the pool", node: "node-1", accepted: chosen, code: http.StatusSeeOther, flash: "granted"},
			{name: "a pool of every node", node: "node-2", accepted: &v1alpha1.PoolClassNodes{AllNodes: true}, code: http.StatusSeeOther, flash: "granted"},
			{name: "the pool cannot be read", node: "node-2", err: errors.New("forbidden"), code: http.StatusSeeOther, flash: unsure},
			{name: "nothing accepted yet", node: "node-2", code: http.StatusSeeOther, flash: unsure},
			{name: "the node is not known", accepted: chosen, code: http.StatusSeeOther, flash: unsure},
		} {
			t.Run(name+", "+tt.name, func(t *testing.T) {
				s, ga := world(t, tt.node, tt.err, tt.accepted)
				code, body, flash := do(s, ga)
				if code != tt.code || (code == http.StatusConflict) != (len(s.kube.patches) == 0) {
					t.Fatalf("%d, writes %v: %s", code, s.kube.patches, body)
				}
				if code == http.StatusConflict && !strings.Contains(body, refusal) {
					t.Errorf("refused with %s", body)
				}
				if tt.flash == "granted" {
					if flash != flashTexts["extended"] && flash != flashTexts["renewed"] {
						t.Errorf("said %q", flash)
					}
				} else if flash != tt.flash {
					t.Errorf("said %q, want %q", flash, tt.flash)
				}
			})
		}
	}

	held := func(s testServer, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
		ga.Spec.Duration = &metav1.Duration{Duration: 72 * time.Hour}
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionFalse,
			Reason: v1alpha1.ReasonNodeLeftPool, Message: "the controller's words"})
		s.kube.put(ga)
		return s.kube.get("team-b", "long")
	}
	const stored = "More time is stored, not granted: the GPU is on a node that is no longer in the pool. The end date stays; the time is granted if the node comes back."
	t.Run("stored before", func(t *testing.T) {
		s, ga := world(t, "node-2", errors.New("forbidden"), nil)
		ga = held(s, ga)
		if block := assignmentOf(t, namespacesBody(t, s), "team-b", "long"); !strings.Contains(block, stored) || strings.Contains(block, user+"extend") {
			t.Errorf("My reservations: %s", block)
		}
		for _, name := range []string{"Add days", "Renew"} {
			if code, body, _ := ask[name](s, ga); code != http.StatusConflict || !strings.Contains(body, stored) || len(s.kube.patches) != 0 {
				t.Errorf("%s: %d %s", name, code, body)
			}
		}
	})

	t.Run("an administrator withdraws it", func(t *testing.T) {
		s, ga := world(t, "node-2", nil, chosen)
		ga = held(s, ga)
		form := renewForm(ga, "24h")
		form.Del(fieldConfirm)
		body := textOf(s.adminPost(t, admin, "root", form, true).Body.String())
		if end := ga.Status.ExpiresAt.UTC().Format("2 Jan 15:04 UTC"); !strings.Contains(body, "The stored time is withdrawn: reservation team-b/long still ends "+end) || strings.Contains(body, "instead of") ||
			!strings.Contains(body, "It cannot be undone while the GPU's node is not in the pool") {
			t.Errorf("the confirmation: %s", body)
		}
		if rec := s.adminPost(t, admin, "root", renewForm(ga, "24h"), true); rec.Code != http.StatusSeeOther || s.kube.get("team-b", "long").Spec.Duration.Duration != 24*time.Hour {
			t.Errorf("%d %s", rec.Code, textOf(rec.Body.String()))
		}
	})

	// The pool is deleted afterwards: the time is never granted.
	t.Run("stored in a pool being removed", func(t *testing.T) {
		s, ga := world(t, "node-2", nil, chosen)
		ga = held(s, ga)
		ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionPoolEnabled, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonPoolBeingRemoved})
		s.kube.put(ga)
		if block := assignmentOf(t, namespacesBody(t, s), "team-b", "long"); !strings.Contains(block, "More time is stored, not granted") || strings.Contains(block, "comes back") {
			t.Errorf("My reservations: %s", block)
		}
		form := renewForm(s.kube.get("team-b", "long"), "24h")
		form.Del(fieldConfirm)
		if body := textOf(s.adminPost(t, admin, "root", form, true).Body.String()); !strings.Contains(body, "It cannot be undone: the pool is being removed.") || strings.Contains(body, "while the GPU's node") {
			t.Errorf("the confirmation: %s", body)
		}
	})
}
