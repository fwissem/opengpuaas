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
	"k8s.io/utils/ptr"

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
// waiting list with the chip "Waiting, place 2" (F15 a) and one note saying
// why it waits and, as the setting reservationDurationFrom has it, whether
// its time runs while it waits (F9 wording Q3: nothing when the setting is
// not valid); the API carries status.waiting.
func TestNamespacesShowsWaitingPlace(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.put(waitingAssignment(s, "queued-up", 2, 3))
	card := cardOf(t, namespacesBody(t, s), "team-b")
	if !strings.Contains(card, `<span class="status status-in-progress"><span class="label label-blue">Waiting, place 2</span>`) {
		t.Errorf("no Waiting chip:\n%s", textOf(card))
	}
	const waits = "No 20 GB slice is free for your dates. Your reservation is waiting."
	for _, tc := range []struct{ from, want string }{
		{"", waits + " Waiting counts towards your reserved time."},
		{"Creation", waits + " Waiting counts towards your reserved time."},
		// Review L2: the same words as the timeline's "set once it gets a GPU".
		{"Reserved", waits + " Your reserved time starts when it gets a GPU."},
		{"Sometimes", waits},
	} {
		s.kube.mu.Lock()
		s.kube.params.Data[reservation.ParamDurationFrom] = tc.from
		s.kube.mu.Unlock()
		card := textOf(cardOf(t, namespacesBody(t, s), "team-b"))
		if !strings.Contains(card, tc.want) {
			t.Errorf("durationFrom %q: the note lacks %q:\n%s", tc.from, tc.want, card)
		}
		if tc.from == "Sometimes" && (strings.Contains(card, "reserved time") || strings.Contains(card, "time runs")) {
			t.Errorf("an invalid durationFrom still states a rule:\n%s", card)
		}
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
	v := s.srv.assignmentView(reserved, true, reservation.Timed{}, s.clk.Now(), nil)
	if v.Waiting != nil || v.Status == "Waiting" {
		t.Errorf("a reserved reservation shows a place: %+v %q", v.Waiting, v.Status)
	}
}

// TestWaitingSentenceOfEachSize: a request that waits for room says that its
// size is not free for its dates, never that all of them are in use: a free
// one can be on a card in maintenance or unhealthy, or be held back.
func TestWaitingSentenceOfEachSize(t *testing.T) {
	t.Parallel()
	for want, v := range map[string]AssignmentView{
		"No slice is free for your dates.":               {},
		"No 20 GB slice is free for your dates.":         {Memory: "20Gi"},
		"No whole card is free for your dates.":          {Cards: 1},
		"No node has 4 whole cards free for your dates.": {Cards: 4},
	} {
		v.Reason = v1alpha1.ReasonNoCapacity
		if got := strings.ReplaceAll(statusText(&v, false), nb, " "); got != want+" Your reservation is waiting." {
			t.Errorf("%+v: %q, want %q", v.Memory, got, want)
		}
	}
}

// TestLifetimeThatWaitsAgainNamesNoDates (review of PR 300): an active
// Lifetime that lost its GPU has no dates and no reserved time to run: its
// card says neither, for a full pool or one with no GPU online.
func TestLifetimeThatWaitsAgainNamesNoDates(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]string{
		v1alpha1.ReasonNoCapacity:        "No 20 GB slice is free. Your reservation is waiting.",
		v1alpha1.ReasonNoDevicePublished: "is available now. Your reservation is waiting.",
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			ga := lifetimeRequest(s, "lost", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}, v1alpha1.ReasonLifetimeActive)
			ga.Status.Phase, ga.Status.Device, ga.Status.Consumers = v1alpha1.PhasePending, "", nil
			ga.Status.ReservedAt = ptr.To(metav1.NewTime(s.clk.Now().Add(-time.Hour)))
			ga.Status.Conditions[0].Status, ga.Status.Conditions[0].Reason = metav1.ConditionFalse, reason
			s.kube.put(ga)
			text := textOf(assignmentOf(t, namespacesBody(t, s), "team-b", "lost"))
			if !strings.Contains(text, want) || strings.Contains(text, "your dates") || strings.Contains(text, "reserved time") {
				t.Errorf("want %q, no dates and no reserved time:\n%s", want, text)
			}
		})
	}
}

// TestNamespacesSaysAPoolIsOffline (review P266-3): a request whose pool
// publishes no device, or only on nodes outside OpenGPUaaS, says so in the
// portal's words, never the controller's (a class, a node label), and
// whether its time runs as the setting has it.
func TestNamespacesSaysAPoolIsOffline(t *testing.T) {
	t.Parallel()
	for name, message := range map[string]string{
		"no device": "pool pool-b: its DeviceClass matches no published device right now (a GPU node down or restarting, or a class selector " +
			"that matches nothing); the reservation waits until a matching device is published, and its time runs while it waits",
		"nodes outside": "pool pool-b: every node of the pool is outside OpenGPUaaS (2 cards on nodes labelled opengpuaas.io/managed=false); " +
			"the reservation waits until one of them is managed again, and its time runs while it waits",
	} {
		for from, rule := range map[string]string{
			"Creation": "Waiting counts towards your reserved time.",
			"Reserved": "Your reserved time starts when it gets a GPU.",
		} {
			t.Run(name+", from "+from, func(t *testing.T) {
				t.Parallel()
				s := newTestServer(t)
				s.kube.params.Data[reservation.ParamDurationFrom] = from
				ga := waitingAssignment(s, "offline", 1, 1)
				ga.Status.Waiting = nil
				ga.Status.Conditions[0].Reason, ga.Status.Conditions[0].Message = v1alpha1.ReasonNoDevicePublished, message
				s.kube.put(ga)
				text := textOf(cardOf(t, namespacesBody(t, s), "team-b"))
				if want := "No GPU of pool <script>alert(1)</script> 80 GB is available now. Your reservation is waiting. " + rule; !strings.Contains(text, want) {
					t.Errorf("the card lacks %q:\n%s", want, text)
				}
				for _, raw := range []string{"DeviceClass", "opengpuaas.io/managed", "time runs"} {
					if strings.Contains(text, raw) {
						t.Errorf("the card shows the controller's %q:\n%s", raw, text)
					}
				}
			})
		}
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
	if want := "Nothing of this size is online in pool <script>alert(1)</script> 80 GB. It keeps its place in line. Waiting counts towards your reserved time."; !strings.Contains(text, want) {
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
	v := s.srv.assignmentView(ga, true, reservation.Timed{}, s.clk.Now(), nil)
	word, why := adminProblem(ga, &v)
	if want := "Estimated place in line / 2 / This pool and size"; word != "" || why != want {
		t.Errorf("adminProblem = %q, %q; want no chip word, %q", word, why, want)
	}
	s.kube.put(ga)
	body := s.do("GET", "/admin", "root").Body.String()
	cell := regexp.MustCompile(`(?s)<td class="status-cell">.*?</td>`).FindString(adminMainRow(t, body, "team-b/queued-up"))
	if got := textOf(cell); got != "Waiting" {
		t.Errorf("the status cell reads %q, want Waiting alone", got)
	}
	// Review L1: the phase filter knows no reason, and its Failed rows read
	// Refused or Failed: the option names both.
	if !strings.Contains(body, `<option value="Failed">Refused or failed</option>`) {
		t.Error("the phase filter does not name Refused or failed")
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
	// Decision 42: the row says who waits, never "0 waiting" beside
	// "position 1 of 1"; the wait and whether its time runs are said once
	// under the list (F9 wording R9, Q3), with no promise of an order.
	if want := "<script>alert(1)</script> 80 GB - 20 GB slice - full - 2 waiting"; !strings.Contains(body, want) {
		t.Errorf("the form lacks %q:\n%s", want, body)
	}
	if want := "Your reservation will wait for a free slice. Waiting counts towards your reserved time."; !strings.Contains(body, want) || strings.Contains(body, "order") {
		t.Errorf("the form lacks %q, or promises an order:\n%s", want, body)
	}
	alone := newTestServer(t)
	fillPoolB(alone, 0)
	if body := textOf(mainContent(alone.do("GET", "/assign?namespace=team-b&pool=pool-b", "alice").Body.String())); !strings.Contains(body,
		"<script>alert(1)</script> 80 GB - 20 GB slice - full - nobody waiting") || strings.Contains(body, "0 waiting") {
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
	if want := "SIM-A 80 GB - 2 whole cards - 1 free on one node - 0 waiting"; !strings.Contains(body, want) || !strings.Contains(body, "More cards than are free wait in line.") {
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
	if want := "Pool <script>alert(1)</script> 80 GB serves its waiting list in strict order: an older request for 2 whole cards goes first; the reservation waits for it. Waiting counts towards your reserved time."; !strings.Contains(text, want) {
		t.Errorf("the facts lack %q (the GPU type's name in place of the pool's):\n%s", want, text)
	}
	if strings.Contains(text, "Pool pool-b") {
		t.Errorf("the pool's own name is shown, not its GPU type's:\n%s", text)
	}
	if strings.Contains(text, "No whole card is free") {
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
			want:  "Pool <script>alert(1)</script> 80 GB has free whole cards for an older reservation; the reservation waits for a release. Waiting counts towards your reserved time.",
			never: "No whole card is free",
		},
		{
			name:   "slices",
			memory: "40Gi",
			message: "Pool pool-b has a free 40Gi device for an older reservation; the reservation waits for a release: " +
				"position 2 in the waiting list for 40Gi in pool pool-b (best effort)",
			want:  "Pool <script>alert(1)</script> 80 GB has a free 40 GB device for an older reservation; the reservation waits for a release. Waiting counts towards your reserved time.",
			never: "No 40 GB slice is free",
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

// TestHeldBeforeAndWaitingAgainKeepsItsEnd (review M1): a reservation that
// held a GPU, lost it and waits again has its end fixed already, whatever
// reservationDurationFrom says (the controller sets status.reservedAt once,
// at the first hold): line 3 shows from its first hold to that end, the
// timeline dates the end, and the note says its time runs while it waits.
func TestHeldBeforeAndWaitingAgainKeepsItsEnd(t *testing.T) {
	t.Parallel()
	for _, from := range []string{"Reserved", "Sometimes"} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			ga := waitingAssignment(s, "again", 1, 1)
			// The controller set reservedAt at its first hold and keeps it.
			first := metav1.NewTime(s.clk.Now().Add(-30 * time.Minute))
			ga.Status.ReservedAt = &first
			s.kube.put(ga)
			s.kube.mu.Lock()
			s.kube.params.Data[reservation.ParamDurationFrom] = from
			s.kube.mu.Unlock()
			end := string(localTime(ga.Status.ExpiresAt.UTC()))
			block := assignmentOf(t, namespacesBody(t, s), "team-b", "again")
			when := regexp.MustCompile(`(?s)<p class="card-when">.*?</p>`).FindString(block)
			if want := string(localTime(first.UTC())) + " to " + end; !strings.Contains(when, want) {
				t.Errorf("line 3 %q, want %q", when, want)
			}
			if !strings.Contains(block, `Ends</span><span class="timeline-when">`+end) || strings.Contains(block, "set once it gets a GPU") {
				t.Errorf("the timeline does not date the fixed end:\n%s", block)
			}
			if !strings.Contains(textOf(block), "Your reservation is waiting. Waiting counts towards your reserved time.") ||
				strings.Contains(block, "starts when it gets a GPU") {
				t.Errorf("the note does not say the time runs while it waits:\n%s", textOf(block))
			}
		})
	}
}

// TestWaitingCardEndFollowsDurationFrom (F9 wording M24, Q3): a
// reservation not placed yet shows its end as the setting
// reservationDurationFrom has it: the end already set when the duration
// counts from the creation; "Ends 1 day after it starts" and no date on the
// timeline when it counts from the first hold (status.expiresAt is then
// provisional); no end at all while the setting cannot be read.
func TestWaitingCardEndFollowsDurationFrom(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	ga := waitingAssignment(s, "queued-up", 1, 1)
	s.kube.put(ga)
	end := string(localTime(ga.Status.ExpiresAt.UTC()))
	requested := "Requested " + string(localTime(ga.CreationTimestamp.UTC()))
	const endsStep = `Ends</span><span class="timeline-when">`
	for _, tc := range []struct {
		from, when, step string
		dated            bool
	}{
		{"Creation", " to " + end, endsStep + end, true},
		{"Reserved", requested + ". Ends 1 day after it starts.", endsStep + "set once it gets a GPU</span>", false},
		{"Sometimes", requested + ".</p>", endsStep + "</span>", false},
	} {
		s.kube.mu.Lock()
		s.kube.params.Data[reservation.ParamDurationFrom] = tc.from
		s.kube.mu.Unlock()
		block := assignmentOf(t, namespacesBody(t, s), "team-b", "queued-up")
		when := regexp.MustCompile(`(?s)<p class="card-when">.*?</p>`).FindString(block)
		if !strings.Contains(when, tc.when) {
			t.Errorf("durationFrom %s: line 3 %q, want %q", tc.from, when, tc.when)
		}
		if !strings.Contains(block, tc.step) {
			t.Errorf("durationFrom %s: the Ends step lacks %q:\n%s", tc.from, tc.step, block)
		}
		if has := strings.Contains(when, end); has != tc.dated {
			t.Errorf("durationFrom %s: line 3 shows the provisional end %v, want %v: %q", tc.from, has, tc.dated, when)
		}
	}
}
