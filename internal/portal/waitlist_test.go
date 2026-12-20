package portal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The waiting list when a pool is full (Part B): the pages show a
// reservation's place, and Assign lets a user join the list of a full size.

// waitingAssignment is a reservation of team-b that waits for capacity in
// pool-b at the place position of length.
func waitingAssignment(s testServer, name string, position, length int32) *v1alpha1.GPUReservation {
	now := s.clk.Now()
	a := reservedAssignment("team-b", name, now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Spec.Pool = "pool-b"
	a.Status = v1alpha1.GPUReservationStatus{
		Phase:     v1alpha1.PhasePending,
		ExpiresAt: a.Status.ExpiresAt,
		Waiting:   &v1alpha1.GPUReservationWaiting{Position: position, Length: length},
		Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonNoCapacity,
			Message: "Pool pool-b is full, contact the administrator. No free 20Gi device in pool pool-b (4 of 4 in use); " +
				"the reservation waits for a release: position 2 in the waiting list for 20Gi in pool pool-b (best effort)"}},
	}
	return a
}

// fillPoolB takes every 20Gi device of pool-b's one card (part 2 by the
// fixture) and puts waiting reservations of other teams on its list.
func fillPoolB(s testServer, waiting int) {
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for _, j := range []int{0, 1, 3} {
		s.invr.assignments = append(s.invr.assignments, assignment(fmt.Sprintf("b-%d", j), "pool-b", "node-b", fmt.Sprintf("card-0-part-%d", j), v1alpha1.PhaseReserved))
	}
	for i := range waiting {
		w := assignment(fmt.Sprintf("w-%d", i), "pool-b", "", "", v1alpha1.PhasePending)
		w.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonNoCapacity}}
		s.invr.assignments = append(s.invr.assignments, w)
	}
}

// TestNamespacesShowsWaitingPlace: My reservations shows a reservation on a
// waiting list with the chip "Waiting, place 2" (F15 a) and one facts line
// with its place, best effort, and that its time runs; the API carries
// status.waiting.
func TestNamespacesShowsWaitingPlace(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.put(waitingAssignment(s, "queued-up", 2, 3))
	card := cardOf(t, namespacesBody(t, s), "team-b")
	if !strings.Contains(card, `<span class="status status-in-progress"><span class="label label-blue">Waiting, place 2</span>`) {
		t.Errorf("no Waiting chip:\n%s", textOf(card))
	}
	if want := "No free 20 GB slice; your reservation waits for one: position 2 in the waiting list (best effort); its time runs while it waits."; !strings.Contains(textOf(card), want) {
		t.Errorf("the facts lack %q:\n%s", want, textOf(card))
	}

	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	var got NamespaceView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Assignments) != 1 {
		t.Fatalf("API: %v %s", err, rec.Body.String())
	}
	if w := got.Assignments[0].Waiting; w == nil || w.Position != 2 || w.Length != 3 {
		t.Errorf("API waiting = %+v, want 2 of 3", w)
	}

	// A reservation not waiting for capacity has no place, whatever a stale
	// status says.
	reserved := reservedAssignment("team-b", "placed", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour))
	reserved.Status.Waiting = &v1alpha1.GPUReservationWaiting{Position: 1, Length: 1}
	v := s.srv.assignmentView(reserved, true, "default", reservation.Timed{}, s.clk.Now(), nil)
	if v.Waiting != nil || v.Status == "Waiting" {
		t.Errorf("a reserved reservation shows a place: %+v %q", v.Waiting, v.Status)
	}
}

// TestNamespacesShowsPlaceKeptWhileNoDevice (decision 57): a member of the
// waiting list whose pool publishes no device of its size at the moment (its
// GPU node down) reads that it keeps its place, never that the pool is full.
func TestNamespacesShowsPlaceKeptWhileNoDevice(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	ga := waitingAssignment(s, "node-down", 2, 3)
	ga.Status.Conditions[0].Message = fmt.Sprintf(pools.NoDeviceNowMessage, "pool-b") + " No 20Gi device is published (a GPU node down); " +
		"the reservation keeps its place: position 2 in the waiting list for 20Gi in pool pool-b (best effort)"
	s.kube.put(ga)
	text := textOf(cardOf(t, namespacesBody(t, s), "team-b"))
	if want := "has no device of this size online at the moment. Your reservation keeps its place: position 2 in the waiting list (best effort); its time runs while it waits."; !strings.Contains(text, want) {
		t.Errorf("the facts lack %q:\n%s", want, text)
	}
	if strings.Contains(text, "is full") {
		t.Errorf("a pool with no device online reads full:\n%s", text)
	}
}

// TestAdminShowsWaiting: Admin > Reservations shows a reservation on a
// waiting list with the one status chip Waiting (decision 42: never Pending
// and Waiting together) and its place in the panel.
func TestAdminShowsWaiting(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	ga := waitingAssignment(s, "queued-up", 2, 3)
	v := s.srv.assignmentView(ga, true, "default", reservation.Timed{}, s.clk.Now(), nil)
	word, why := adminProblem(ga, &v)
	if want := "Position 2 in the waiting list of its pool and size (best effort)."; word != "" || why != want {
		t.Errorf("adminProblem = %q, %q; want no chip word, %q", word, why, want)
	}
	s.kube.put(ga)
	body := s.do("GET", "/admin", "root").Body.String()
	cell := regexp.MustCompile(`(?s)<td class="status-cell">.*?</td>`).FindString(adminMainRow(t, body, "team-b/queued-up"))
	if got := textOf(cell); got != "Waiting" {
		t.Errorf("the status cell reads %q, want Waiting alone", got)
	}
	if !strings.Contains(adminPanel(t, body, "team-b/queued-up"), why) {
		t.Error("the panel does not say the place in the waiting list")
	}
	v.Usage = &UsageView{State: usageIdle, Label: "Idle for 6 h"}
	if word, _ := adminProblem(ga, &v); word != "Idle" {
		t.Errorf("idle and waiting: %q, want Idle first", word)
	}
}

// TestAssignJoinsWaitingList (decision 1 of 11e): a full size stays
// selectable, the page says how many wait and that the request joins the
// waiting list; the POST creates the reservation through the usual checks
// and the result page says it waits.
func TestAssignJoinsWaitingList(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	fillPoolB(s, 2)
	body := textOf(mainContent(s.do("GET", "/assign?namespace=team-b&pool=pool-b", "alice").Body.String()))
	// Decision 42: the hint says who waits ahead, never "0 waiting" beside
	// "position 1 of 1".
	// The one list names the pool of each note (F9 PR 3).
	if want := "20 GB on <script>alert(1)</script> 80 GB: all in use. 2 waiting ahead of you: a request joins the waiting list (best effort); your reservation's time runs while it waits."; !strings.Contains(body, want) {
		t.Errorf("the form lacks %q:\n%s", want, body)
	}
	alone := newTestServer(t)
	fillPoolB(alone, 0)
	if body := textOf(mainContent(alone.do("GET", "/assign?namespace=team-b&pool=pool-b", "alice").Body.String())); !strings.Contains(body,
		"20 GB on <script>alert(1)</script> 80 GB: all in use. Nobody is waiting: a request would be first in the waiting list (best effort); your reservation's time runs while it waits.") || strings.Contains(body, "0 waiting") {
		t.Errorf("the form of a size nobody waits for:\n%s", body)
	}
	rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-b", "20Gi", "1"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
		t.Fatalf("POST on a full size: %d (created %d) %s", rec.Code, len(s.kube.created), textOf(mainContent(rec.Body.String())))
	}
	if joined, ok := landedOnRequest(rec); !ok || !joined {
		t.Errorf("a request on a full size: %d Location %q, want the request page marked joined", rec.Code, rec.Header().Get("Location"))
	}
	// A size with a free device is requested as before.
	rec = s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "1"), true)
	if joined, ok := landedOnRequest(rec); !ok || joined {
		t.Errorf("a free size: %d Location %q", rec.Code, rec.Header().Get("Location"))
	}
}

// TestAssignWholeCardsJoinWaitingList: more whole cards than are free
// together on one node join the pool's waiting list.
func TestAssignWholeCardsJoinWaitingList(t *testing.T) {
	t.Parallel()
	s := wholeCardServer(t)
	s.invr.mu.Lock()
	s.invr.assignments = append(s.invr.assignments, assignment("held", "pool-a", "node-a", "card-0-full", v1alpha1.PhaseReserved))
	s.invr.mu.Unlock()
	body := textOf(mainContent(s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()))
	if want := "SIM-A 80 GB: 1 free together on one node now; more join the waiting list (0 waiting, best effort); your reservation's time runs while you wait."; !strings.Contains(body, want) {
		t.Errorf("the cards note lacks %q:\n%s", want, body)
	}
	rec := s.postForm(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "2", "1h"), true)
	if joined, ok := landedOnRequest(rec); !ok || !joined || len(s.kube.created) != 1 {
		t.Errorf("two cards with one free: %d (created %d) Location %q", rec.Code, len(s.kube.created), rec.Header().Get("Location"))
	}
}

// waitingOfTeamB is a 20Gi reservation of namespace team-b waiting in
// pool-b's 20Gi list.
func waitingOfTeamB(name string) v1alpha1.GPUReservation {
	w := assignment(name, "pool-b", "", "", v1alpha1.PhasePending)
	w.Namespace = "team-b"
	w.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonNoCapacity}}
	return w
}

// TestAssignJoinBoundedByQuota (decision of 11e): a waiting request holds
// nothing in the controller, so Assign refuses a join (422) once the team's
// holdings in the pool and its requests waiting for the size reach the
// quota; nothing is created. Below that, the join goes through.
func TestAssignJoinBoundedByQuota(t *testing.T) {
	t.Parallel()
	withWaiting := func(names ...string) testServer {
		s := newTestServer(t)
		fillPoolB(s, 0)
		setPoolSpec(s, "pool-b", func(sp *v1alpha1.GPUPoolSpec) { q := qty("40Gi"); sp.TeamQuota = &q })
		s.invr.mu.Lock()
		for _, n := range names {
			s.invr.assignments = append(s.invr.assignments, waitingOfTeamB(n))
		}
		s.invr.mu.Unlock()
		return s
	}
	s := withWaiting("tb-w1")
	if rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-b", "20Gi", "1"), true); rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
		t.Errorf("second join within the quota: %d (created %d) %s", rec.Code, len(s.kube.created), textOf(mainContent(rec.Body.String())))
	}
	s = withWaiting("tb-w1", "tb-w2")
	rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-b", "20Gi", "1"), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(textOf(mainContent(rec.Body.String())), waitingQuotaMessage) || len(s.kube.created) != 0 {
		t.Errorf("third join over the quota: %d (created %d) %s", rec.Code, len(s.kube.created), textOf(mainContent(rec.Body.String())))
	}
}

// TestAssignFullAndOffPoolRefused: a pool both full and switched off is
// refused in its own words; nothing is created, nothing joins a list (the
// refusal says nothing of one; the one list shown again may, for another pool).
func TestAssignFullAndOffPoolRefused(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	fillPoolB(s, 1)
	s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", true, "20Gi", "80Gi"), gpuPool("pool-b", false, "20Gi")}
	rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-b", "20Gi", "1"), true)
	if rec.Code == http.StatusSeeOther || len(s.kube.created) != 0 || strings.Contains(assignAlert(rec.Body.String()), "waiting list") {
		t.Errorf("a full pool switched off: %d (created %d) %s", rec.Code, len(s.kube.created), textOf(mainContent(rec.Body.String())))
	}
}

// TestNamespacesKeepsTheStrictOrderReason: a request of one whole card that
// waits behind an older, larger one in a strict-order pool says what the
// controller says (the older request goes first), never "No node has a free
// whole card", which is false while a card is free.
func TestNamespacesKeepsTheStrictOrderReason(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	ga := waitingAssignment(s, "behind-older", 2, 2)
	ga.Spec.Memory = nil
	ga.Status.Conditions[0].Message = "Pool pool-b serves its waiting list in strict order: an older request for 2 whole cards goes first; " +
		"the reservation waits for it: position 2 in the waiting list for whole cards in pool pool-b (best effort)"
	s.kube.put(ga)
	text := textOf(cardOf(t, namespacesBody(t, s), "team-b"))
	if want := "Pool <script>alert(1)</script> 80 GB serves its waiting list in strict order: an older request for 2 whole cards goes first; the reservation waits for it: position 2 in the waiting list (best effort); its time runs while it waits."; !strings.Contains(text, want) {
		t.Errorf("the facts lack %q (the GPU type's name in place of the pool's):\n%s", want, text)
	}
	if strings.Contains(text, "Pool pool-b") {
		t.Errorf("the pool's own name is shown, not its GPU type's:\n%s", text)
	}
	if strings.Contains(text, "No node has a free whole card") {
		t.Errorf("a strict-order wait says no card is free:\n%s", text)
	}
}

// TestNamespacesKeepsTheOlderTurnReason: a request that waits because the free
// room is promised to an older reservation says so, for whole cards and for
// slices alike, never "No node has a free whole card" or "No free ... slice",
// which are false while room is free.
func TestNamespacesKeepsTheOlderTurnReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		memory  string
		message string
		want    string
		never   string
	}{
		{
			name: "whole cards",
			message: "Pool pool-b has free whole cards for an older reservation; the reservation waits for a release: " +
				"position 2 in the waiting list for whole cards in pool pool-b (best effort)",
			want:  "Pool <script>alert(1)</script> 80 GB has free whole cards for an older reservation; the reservation waits for a release: position 2 in the waiting list (best effort); its time runs while it waits.",
			never: "No node has a free whole card",
		},
		{
			name:   "slices",
			memory: "40Gi",
			message: "Pool pool-b has a free 40Gi device for an older reservation; the reservation waits for a release: " +
				"position 2 in the waiting list for 40Gi in pool pool-b (best effort)",
			want:  "Pool <script>alert(1)</script> 80 GB has a free 40 GB device for an older reservation; the reservation waits for a release: position 2 in the waiting list (best effort); its time runs while it waits.",
			never: "slice; your reservation waits for one",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			ga := waitingAssignment(s, "behind-older", 2, 2)
			ga.Spec.Memory = nil
			if tt.memory != "" {
				ga.Spec.Memory = sliceOf(tt.memory)
			}
			ga.Status.Conditions[0].Message = tt.message
			s.kube.put(ga)
			text := textOf(cardOf(t, namespacesBody(t, s), "team-b"))
			if !strings.Contains(text, tt.want) {
				t.Errorf("the facts lack %q:\n%s", tt.want, text)
			}
			if strings.Contains(text, tt.never) {
				t.Errorf("a wait for an older turn says no room is free (%q):\n%s", tt.never, text)
			}
			if strings.Contains(text, "Pool pool-b") {
				t.Errorf("the pool's own name is shown, not its GPU type's:\n%s", text)
			}
		})
	}
}
