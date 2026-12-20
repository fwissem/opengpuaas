package portal

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// quotaFixture is the fake cluster of the team views: team-b with its
// teammates team-b2 and team-b3 (teammateFixture; team-b2 holds 20Gi and 40Gi
// of pool-a), a pending reservation of team-b itself that has its claim (20Gi
// of pool-a), and pool-a limited to 100Gi per team. The team holds 80Gi.
func quotaFixture(t *testing.T) testServer {
	t.Helper()
	s := teammateFixture(t)
	pending := reservedAssignment("team-b", "queued", s.clk.Now(), s.clk.Now().Add(time.Hour))
	pending.Status.Phase, pending.Status.Device, pending.Status.Team = v1alpha1.PhasePending, "", "team-b"
	pending.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonWaitingForAllocation}}
	s.kube.put(pending)
	s.invr.mu.Lock()
	s.invr.assignments = append(s.invr.assignments, *pending)
	s.invr.mu.Unlock()
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { q := qty("100Gi"); sp.TeamQuota = &q })
	return s
}

// setPoolSpec changes the GPUPool of the fixture pool (created switched on and
// default when the fixture has none).
func setPoolSpec(s testServer, pool string, change func(*v1alpha1.GPUPoolSpec)) {
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for i := range s.invr.gpuPools {
		if s.invr.gpuPools[i].Name == pool {
			change(&s.invr.gpuPools[i].Spec)
			return
		}
	}
	gp := gpuPool(pool, true)
	change(&gp.Spec)
	s.invr.gpuPools = append(s.invr.gpuPools, gp)
}

// setTeamPool sets the GPUTeam of team-b for pool-a (the object is created on
// first use).
func setTeamPool(s testServer, change func(*v1alpha1.GPUTeamSpec, *v1alpha1.TeamPool)) {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if len(s.kube.gpuTeams) == 0 {
		s.kube.gpuTeams = []v1alpha1.GPUTeam{{ObjectMeta: metav1.ObjectMeta{Name: "team-b"}, Spec: v1alpha1.GPUTeamSpec{Team: "team-b", Enabled: true}}}
	}
	spec := &s.kube.gpuTeams[0].Spec
	if len(spec.Pools) == 0 {
		spec.Pools = []v1alpha1.TeamPool{{Pool: "pool-a"}}
	}
	change(spec, &spec.Pools[0])
}

// cardOf returns the card of namespace ns on My reservations.
func cardOf(t *testing.T, body, ns string) string {
	t.Helper()
	card := regexp.MustCompile(`(?s)<section class="card" id="` + ns + `">.*?</section>`).FindString(body)
	if card == "" {
		t.Fatalf("no card for %s", ns)
	}
	return card
}

var tagPattern = regexp.MustCompile(`<[^>]*>`)

// textOf is the text of an HTML fragment, white space collapsed.
func textOf(fragment string) string {
	return strings.Join(strings.Fields(html.UnescapeString(tagPattern.ReplaceAllString(fragment, " "))), " ")
}

// quotaRow returns the row of pool in the quota table of namespace ns, "" when
// there is none.
func quotaRow(t *testing.T, body, ns, pool string) string {
	t.Helper()
	return regexp.MustCompile(`(?s)<tr id="quota-` + ns + `-` + pool + `">.*?</tr>`).FindString(cardOf(t, body, ns))
}

func namespacesBody(t *testing.T, s testServer) string {
	t.Helper()
	rec := s.do("GET", "/namespaces", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /namespaces: %d %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// TestNamespacesShowsTeamQuota: a namespace the user may write shows its
// team's standing per listed pool: the access, the limit or "no limit", what
// the team holds across its namespaces (a pending reservation with its claim
// included) and what is left; and the time of the figures.
func TestNamespacesShowsTeamQuota(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	body := namespacesBody(t, s)
	if !strings.Contains(body, "as of "+string(localTime(s.clk.Now()))) {
		t.Errorf("the page does not say when the figures are from:\n%s", textOf(mainContent(body)))
	}
	a := textOf(quotaRow(t, body, "team-b", "pool-a"))
	for _, want := range []string{"open to every team (default)", "80 GB", "100 GB", "20 GB"} {
		if !strings.Contains(a, want) {
			t.Errorf("pool-a row lacks %q: %s", want, a)
		}
	}
	b := textOf(quotaRow(t, body, "team-b", "pool-b"))
	// Decision 42: the unit on a use of 0, "no limit" as the remainder.
	if !strings.Contains(b, "open to every team (default)") || strings.Count(b, "no limit") != 2 || !strings.Contains(b, "0 GB") {
		t.Errorf("pool-b row: %s", b)
	}
	if strings.Count(body, "Figures as of") != 1 || !strings.Contains(body, "; they can trail the cluster by a moment.") || strings.Contains(body, "The controller decides") {
		t.Errorf("the figures' time is not said once for the page:\n%s", textOf(mainContent(body)))
	}
	for _, gone := range []string{"NoPoolAccess", "ResourceQuota", "Devices allowed"} {
		if strings.Contains(body, gone) {
			t.Errorf("the page still carries the 0.1 quota: %q", gone)
		}
	}
}

// TestNamespacesAccessPerPool: the access text of every state, with the pool
// and team switches ahead of the team's setting.
func TestNamespacesAccessPerPool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(s testServer)
		want   string
	}{
		{"default pool", func(testServer) {}, "open to every team (default)"},
		{"granted", func(s testServer) {
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Default = false })
			setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) { p.Access = v1alpha1.PoolAccessOn })
		}, "granted"},
		{"switched off for the team", func(s testServer) {
			setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) { p.Access = v1alpha1.PoolAccessOff })
		}, "switched off for your team"},
		{"not granted", func(s testServer) {
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Default = false })
		}, "not granted to your team"},
		{"pool disabled", func(s testServer) {
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Enabled = false })
		}, "switched off"},
		{"team switched off", func(s testServer) {
			setTeamPool(s, func(sp *v1alpha1.GPUTeamSpec, _ *v1alpha1.TeamPool) { sp.Enabled = false })
		}, "team switched off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := quotaFixture(t)
			tc.change(s)
			row := textOf(quotaRow(t, namespacesBody(t, s), "team-b", "pool-a"))
			if !strings.Contains(row, tc.want) {
				t.Errorf("pool-a row lacks %q: %s", tc.want, row)
			}
		})
	}
}

// TestNamespacesTeamOverridesPoolLimit: a GPUTeam's quota replaces the pool's
// teamQuota for that team.
func TestNamespacesTeamOverridesPoolLimit(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) { q := qty("200Gi"); p.Quota = &q })
	row := textOf(quotaRow(t, namespacesBody(t, s), "team-b", "pool-a"))
	if !strings.Contains(row, "200 GB") || !strings.Contains(row, "120 GB") || strings.Contains(row, "100 GB") {
		t.Errorf("the team's own limit is not shown: %s", row)
	}
}

// TestNamespacesShowsNamespaceCap: a namespace cap of the team is shown on
// the namespace it caps, with what the namespace holds.
func TestNamespacesShowsNamespaceCap(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) {
		p.NamespaceCaps = []v1alpha1.NamespaceCap{{Namespace: "team-b", Memory: qty("30Gi")}}
	})
	body := namespacesBody(t, s)
	if row := textOf(quotaRow(t, body, "team-b", "pool-a")); !strings.Contains(row, "holds 20 GB of its limit of 30 GB") {
		t.Errorf("the namespace cap is not shown: %s", row)
	}
	if other := textOf(quotaRow(t, body, "team-b", "pool-b")); strings.Contains(other, "cap") {
		t.Errorf("a cap on pool-b: %s", other)
	}
}

// TestQuotaBarStates (decision 45): the bar beside "Team used" is drawn
// against the limit: neutral below 80 %, the warning colour from 80 %, the
// danger colour at 100 % with the words "Quota reached", and over the limit
// with "over by"; no limit draws no bar. The administrator's team page shows
// the same. The team holds 80Gi.
func TestQuotaBarStates(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	// The administrator's team page keeps its words; My reservations says it
	// without "quota" or "pool".
	const reached = "Quota reached: no new reservation in this pool until the team frees some"
	const reachedUser = "Limit reached: no new reservation of this GPU type until the team frees some"
	if row := quotaRow(t, namespacesBody(t, s), "team-b", "pool-b"); strings.Contains(row, "<progress") {
		t.Errorf("a bar without a limit: %s", row)
	}
	for _, tt := range []struct{ limit, bar, words string }{
		{"200Gi", `<progress class="bar" max="100" value="40">`, ""},
		{"100Gi", `<progress class="bar bar-warn" max="100" value="80">`, ""},
		{"80Gi", `<progress class="bar bar-over" max="100" value="100">`, reachedUser},
		{"50Gi", `<progress class="bar bar-over" max="100" value="100">`, "over by 30 GB"},
	} {
		setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { q := qty(tt.limit); sp.TeamQuota = &q })
		s.clk.Advance(InventoryCacheTTL)
		row := quotaRow(t, namespacesBody(t, s), "team-b", "pool-a")
		if !strings.Contains(row, tt.bar) || !strings.Contains(textOf(row), tt.words) {
			t.Errorf("limit %s: want %s and %q in %s", tt.limit, tt.bar, tt.words, row)
		}
		if tt.words == "" && strings.Contains(row, "Limit reached") {
			t.Errorf("limit %s: the words of a full quota: %s", tt.limit, textOf(row))
		}
		// The team page says the same, "Quota reached" at the limit and over it.
		full := tt.limit == "80Gi" || tt.limit == "50Gi"
		admin := s.do("GET", "/admin/teams/team-b", "root")
		if admin.Code != 200 || !strings.Contains(admin.Body.String(), tt.bar) || full != strings.Contains(admin.Body.String(), reached) {
			t.Errorf("limit %s: the team page: %d, want %s (%q): %s", tt.limit, admin.Code, tt.bar, tt.words, textOf(mainContent(admin.Body.String())))
		}
	}
}

// TestNamespacesTeamFiguresAreFromTheCachedSnapshot: the figures come from
// the inventory's snapshot, so a second page within its time makes no new
// list of the reservations.
func TestNamespacesTeamFiguresAreFromTheCachedSnapshot(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	namespacesBody(t, s)
	lists := s.invr.listCount()
	namespacesBody(t, s)
	if n := s.invr.listCount() - lists; n != 0 {
		t.Errorf("a second page made %d inventory lists, want 0", n)
	}
}

// TestNamespacesReadOnlyHasNoTeamFigures: a namespace the user may only view
// shows its own reservations and no figure of its team.
func TestNamespacesReadOnlyHasNoTeamFigures(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	if row := quotaRow(t, namespacesBody(t, s), "team-c", "pool-a"); row != "" {
		t.Errorf("the read-only namespace shows its team's quota: %s", row)
	}
}

// TestNamespacesPoolFiguresFailSafely: unreadable GPUTeams or inventory show
// a sentence in place of the figures, never an access the portal cannot know.
func TestNamespacesPoolFiguresFailSafely(t *testing.T) {
	t.Parallel()
	t.Run("GPUTeams fail", func(t *testing.T) {
		t.Parallel()
		s := quotaFixture(t)
		s.kube.listErrs = map[string]error{"*v1alpha1.GPUTeamList": http.ErrAbortHandler}
		body := namespacesBody(t, s)
		card := cardOf(t, body, "team-b")
		if !strings.Contains(textOf(card), "limit of the team cannot be read now") || quotaRow(t, body, "team-b", "pool-a") != "" {
			t.Errorf("GPUTeams failing: %s", textOf(card))
		}
	})
	t.Run("inventory fails", func(t *testing.T) {
		t.Parallel()
		s := quotaFixture(t)
		s.invr.mu.Lock()
		s.invr.listErr = http.ErrAbortHandler
		s.invr.mu.Unlock()
		body := namespacesBody(t, s)
		card := cardOf(t, body, "team-b")
		if !strings.Contains(textOf(card), "limit of the team cannot be read now") || quotaRow(t, body, "team-b", "pool-a") != "" {
			t.Errorf("inventory failing: %s", textOf(card))
		}
	})
}

// TestNamespacesBannersForPoolAccessAndQuota: a reservation whose PoolAccess
// or WithinQuota is False says until when it runs and why it cannot be
// renewed, and offers no Renew; Unknown holds the renewal too.
func TestNamespacesBannersForPoolAccessAndQuota(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cond metav1.Condition
		want string
	}{
		{"switched off", metav1.Condition{Type: v1alpha1.ConditionPoolAccess, Status: "False", Reason: v1alpha1.ReasonSwitchedOff},
			"cannot be renewed: the GPU type is switched off for the team"},
		{"not granted", metav1.Condition{Type: v1alpha1.ConditionPoolAccess, Status: "False", Reason: v1alpha1.ReasonNotGranted},
			"cannot be renewed: the team has no access to the GPU type"},
		{"over quota", metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: "False", Reason: v1alpha1.ReasonOverQuota},
			"cannot be renewed: the team is over its limit in the GPU type"},
		{"over cap", metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: "False", Reason: v1alpha1.ReasonOverNamespaceCap},
			"cannot be renewed: the namespace is over its limit in the GPU type"},
		{"unreadable", metav1.Condition{Type: v1alpha1.ConditionPoolAccess, Status: "Unknown", Reason: v1alpha1.ReasonAccessUnreadable},
			"Renewal held: whether the GPU type is open to the team cannot be checked now"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := quotaFixture(t)
			now := s.clk.Now()
			ga := reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(5*time.Hour))
			ga.Status.Consumers, ga.Status.Team = nil, "team-b"
			ga.Status.Conditions = append(ga.Status.Conditions, tc.cond)
			s.kube.put(ga)
			body := namespacesBody(t, s)
			text := textOf(cardOf(t, body, "team-b"))
			if !strings.Contains(text, tc.want) {
				t.Errorf("no banner %q:\n%s", tc.want, text)
			}
			until := timesMarked("Runs until " + ga.Status.ExpiresAt.UTC().Format(timeFormat))
			if tc.cond.Status == "False" && !strings.Contains(cardOf(t, body, "team-b"), until+", "+html.EscapeString(tc.want)) {
				t.Errorf("the banner does not say until when it runs:\n%s", text)
			}
			if strings.Contains(body, `action="/namespaces/team-b/assignments/held/extend"`) {
				t.Error("Extend offered while the renewal is held")
			}
			if !strings.Contains(body, `href="/namespaces/team-b/assignments/held/release?uid=`) {
				t.Error("Release withdrawn")
			}
		})
	}
	t.Run("clear conditions show no banner", func(t *testing.T) {
		t.Parallel()
		s := quotaFixture(t)
		now := s.clk.Now()
		ga := reservedAssignment("team-b", "fine", now.Add(-time.Hour), now.Add(5*time.Hour))
		ga.Status.Consumers = nil
		ga.Status.Conditions = append(ga.Status.Conditions,
			metav1.Condition{Type: v1alpha1.ConditionPoolAccess, Status: "True", Reason: v1alpha1.ReasonPoolOpen},
			metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: "True", Reason: v1alpha1.ReasonWithinQuota})
		s.kube.put(ga)
		body := namespacesBody(t, s)
		if strings.Contains(textOf(cardOf(t, body, "team-b")), "cannot be renewed") || !strings.Contains(body, `action="/namespaces/team-b/assignments/fine/extend"`) {
			t.Error("a reservation within its rules is held")
		}
	})
}

// TestAssignmentsAPIHasNoQuotas: the 0.1 per-namespace quotas are gone from
// the JSON of a namespace.
func TestAssignmentsAPIHasNoQuotas(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"quotas"`) {
		t.Errorf("GET: %d %s", rec.Code, rec.Body.String())
	}
}

// offeredRows returns the rows of the Reserve form's one list that offer
// pool (value pool/...), one option per line; "" when there is none.
func offeredRows(t *testing.T, body, pool string) string {
	t.Helper()
	var out []string
	for _, o := range sizeList(t, body) {
		if strings.HasPrefix(o, `<option value="`+pool+`/`) {
			out = append(out, o)
		}
	}
	return strings.Join(out, "\n")
}

// greyRow returns the text of the greyed row of the one list that names the
// pool of that title (spaces as textOf writes them), "" when there is none.
func greyRow(t *testing.T, body, title string) string {
	t.Helper()
	for _, o := range sizeList(t, body) {
		if strings.HasPrefix(o, `<option value="" disabled>`) && strings.HasPrefix(textOf(o), title+" - ") {
			return textOf(o)
		}
	}
	return ""
}

// TestAssignListsOpenPoolsFirstWithRemaining: the rows of the open pools come
// first, and the team's limit left in each is one chip (F9 PR 3); a closed
// pool follows, one greyed row with its reason, and a line says why.
func TestAssignListsOpenPoolsFirstWithRemaining(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Default = false })
	setPoolSpec(s, "pool-b", func(sp *v1alpha1.GPUPoolSpec) { q := qty("40Gi"); sp.TeamQuota = &q })
	body := s.do("GET", "/assign?namespace=team-b", "alice").Body.String()
	rows := sizeList(t, body)
	if len(rows) < 2 || !strings.HasPrefix(rows[0], `<option value="pool-b/`) || strings.Contains(rows[0], "disabled") || offeredRows(t, body, "pool-a") != "" {
		t.Fatalf("the open pool-b does not come first, or the closed pool-a is offered:\n%s", strings.Join(rows, "\n"))
	}
	if got := textOf(body); !strings.Contains(got, "Your team: <script>alert(1)</script> 80 GB 40 GB left of 40 GB") {
		t.Errorf("no chip of what is left in pool-b: %s", got)
	}
	if got := greyRow(t, body, "SIM-A 80 GB"); got != "SIM-A 80 GB - Not available to your team" || rows[len(rows)-1] != `<option value="" disabled>SIM-A 80`+nb+`GB - Not available to your team</option>` {
		t.Errorf("pool-a is not the last row, greyed with its reason: %q", got)
	}
	if !strings.Contains(textOf(body), "SIM-A 80 GB: Team team-b has no access to GPU type SIM-A 80 GB") {
		t.Errorf("no line says why pool-a is closed: %s", textOf(body))
	}
}

// TestAssignClosedPoolsAreDisabledWithTheReason: every way a pool can be
// closed to the team disables it with its reason, and a request for it by
// hand is refused with the same words.
func TestAssignClosedPoolsAreDisabledWithTheReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		change       func(s testServer)
		reason, text string
	}{
		{"pool disabled", func(s testServer) {
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Enabled = false })
		}, "Switched off", "GPU type SIM-A 80" + nb + "GB is switched off by an administrator"},
		{"switched off for the team", func(s testServer) {
			setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) { p.Access = v1alpha1.PoolAccessOff })
		}, "Switched off for your team", "GPU type SIM-A 80" + nb + "GB is switched off for team team-b: ask your portal administrator to switch it on"},
		{"not granted", func(s testServer) {
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Default = false })
		}, "Not available to your team", "Team team-b has no access to GPU type SIM-A 80" + nb + "GB: ask your portal administrator to give the team access, or to make it a default type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := quotaFixture(t)
			tc.change(s)
			// textOf folds the no-break space the page writes in a size.
			text := strings.ReplaceAll(tc.text, nb, " ")
			// One greyed row with the reason, and a line with the words (F9 PR 3); a link naming the pool offers it no more.
			for _, path := range []string{"/assign?namespace=team-b", "/assign?namespace=team-b&pool=pool-a"} {
				body := s.do("GET", path, "alice").Body.String()
				if got := greyRow(t, body, "SIM-A 80 GB"); got != "SIM-A 80 GB - "+tc.reason || offeredRows(t, body, "pool-a") != "" || !strings.Contains(textOf(body), text) {
					t.Errorf("%s: pool-a row %q:\n%s", path, got, textOf(body))
				}
			}
			rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(textOf(rec.Body.String()), text) || len(s.kube.created) != 0 {
				t.Errorf("POST: %d %s (created %d)", rec.Code, textOf(rec.Body.String()), len(s.kube.created))
			}
		})
	}
}

// sizeOption returns the option of pick (pool/size) on the Assign form.
func sizeOption(t *testing.T, body, size string) string {
	t.Helper()
	o := regexp.MustCompile(`(?s)<option value="` + size + `"[^>]*>.*?</option>`).FindString(body)
	if o == "" {
		t.Fatalf("no option %s:\n%s", size, body)
	}
	return o
}

// teamHolds adds a reservation of ns that holds memory of pool to the
// fixture's inventory.
func (s testServer) teamHolds(ns, name, pool, memory string) {
	ga := reservedAssignment(ns, name, s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour))
	ga.Spec.Pool, ga.Spec.Memory = pool, sliceOf(memory)
	s.invr.mu.Lock()
	s.invr.assignments = append(s.invr.assignments, *ga)
	s.invr.mu.Unlock()
}

// TestAssignSizesOverTheRemainingQuotaAreDisabled: a size larger than what is
// left of the team's quota is marked and disabled, and the default is the
// smallest size the team may still take.
func TestAssignSizesOverTheRemainingQuotaAreDisabled(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t) // 20Gi remain of 100Gi
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	big := sizeOption(t, body, "pool-a/80Gi")
	if !strings.Contains(big, "disabled") || !strings.Contains(textOf(big), "over your team's remaining limit") {
		t.Errorf("80Gi: %s", big)
	}
	if small := sizeOption(t, body, "pool-a/20Gi"); strings.Contains(small, "disabled") || !strings.Contains(small, "selected") {
		t.Errorf("20Gi: %s", small)
	}
	s.teamHolds("team-b2", "extra", "pool-a", "20Gi")
	s.clk.Advance(InventoryCacheTTL)
	body = s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	// Decision 42: the pool's display name, "your portal administrator", and
	// no size before one is chosen.
	noSize := "Team team-b already uses 100 GB of the 100 GB it may use in GPU type SIM-A 80 GB (team-b2 80 GB, team-b 20 GB), so this request cannot wait in line: release a reservation, or ask your portal administrator to raise the team's limit, then request again."
	if !strings.Contains(sizeOption(t, body, "pool-a/20Gi"), " disabled>") || !strings.Contains(textOf(body), noSize) || strings.Contains(textOf(body), "this request of") {
		t.Errorf("sizes offered with nothing left, or the refusal is not the portal's: %s", textOf(body))
	}
}

// TestAssignCourtesyRefusalUsesTheControllersWords: a request over the team's
// remaining quota is refused with 409 and the controller's figures in the
// portal's words (decision 42), and creates nothing; the controller stays
// the authority.
func TestAssignCourtesyRefusalUsesTheControllersWords(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "80Gi", "1h", ""), true)
	got := textOf(rec.Body.String())
	for _, want := range []string{
		"Team team-b already uses 80 GB of the 100 GB it may use in GPU type SIM-A 80 GB (team-b2 60 GB, team-b 20 GB) and a further 80 GB would bring it to 160 GB,",
		"so this request cannot wait in line: release a reservation, or ask your portal administrator to raise the team's limit, then request again.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the refusal lacks %q: %s", want, got)
		}
	}
	if rec.Code != http.StatusConflict || len(s.kube.created) != 0 {
		t.Errorf("POST: %d, created %d", rec.Code, len(s.kube.created))
	}
}

// TestAssignCourtesyRefusalForANamespaceCap: a request over the namespace's
// cap is refused with 409 and the controller's cap message.
func TestAssignCourtesyRefusalForANamespaceCap(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) {
		p.NamespaceCaps = []v1alpha1.NamespaceCap{{Namespace: "team-b", Memory: qty("30Gi")}}
	})
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	if !strings.Contains(textOf(body), "Namespace team-b may use at most 30 GB in GPU type SIM-A 80 GB (set for team team-b) and already uses 20 GB: release one of its reservations, or ask your portal administrator to raise the namespace's limit.") {
		t.Errorf("the page does not say the cap: %s", textOf(body))
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
	want := "Namespace team-b may use at most 30 GB in GPU type SIM-A 80 GB (set for team team-b) and already uses 20 GB; a further 20 GB would bring it to 40 GB: release one of its reservations, or ask your portal administrator to raise the namespace's limit."
	if rec.Code != http.StatusConflict || !strings.Contains(textOf(rec.Body.String()), want) || len(s.kube.created) != 0 {
		t.Errorf("POST: %d %s", rec.Code, textOf(rec.Body.String()))
	}
}

// TestAssignWithinTheQuotaCreates: a request the team may still make is
// created, on a pool with a limit and on one without.
func TestAssignWithinTheQuotaCreates(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	for _, pool := range []string{"pool-a", "pool-b"} {
		rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", pool, "20Gi", "1h", "mine-"+pool), true)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("POST on %s: %d %s", pool, rec.Code, rec.Body.String())
		}
	}
	if len(s.kube.created) != 2 {
		t.Errorf("created %d, want 2", len(s.kube.created))
	}
}

// TestAssignHasNoResourceQuotaRefusal: a namespace with no ResourceQuota at
// all takes a request on a default pool: access is the team's, not the
// namespace's.
func TestAssignHasNoResourceQuotaRefusal(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/assign?namespace=team-b", "alice").Body.String()
	if strings.Contains(body, "ResourceQuota") || strings.Contains(body, "NoPoolAccess") {
		t.Errorf("the form still speaks of a ResourceQuota:\n%s", body)
	}
	if a, b := offeredRows(t, body, "pool-a"), offeredRows(t, body, "pool-b"); a == "" || b == "" {
		t.Errorf("a default pool is not offered:\n%s\n%s", a, b)
	}
}

// TestAdminQuotasIsGone: the page, its writes and the nav entry of the 0.1
// namespace quotas no longer exist, for an administrator too.
func TestAdminQuotasIsGone(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, p := range []string{"/admin/quotas", "/admin/quotas?all=1"} {
		if rec := s.do("GET", p, "root"); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s as an administrator: %d, want 404", p, rec.Code)
		}
	}
	for _, p := range []string{"/admin/quotas/team-b/create", "/admin/quotas/team-b/gpus/update", "/admin/quotas/team-b/gpus/delete"} {
		rec := s.postForm(t, p, "root", url.Values{fieldPool: {"pool-a"}}, true)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s as an administrator: %d, want 404", p, rec.Code)
		}
	}
	body := s.do("GET", "/admin", "root").Body.String()
	if strings.Contains(body, "Namespaces and quotas") || strings.Contains(body, "/admin/quotas") {
		t.Error("the Admin nav still has the quota entry")
	}
}

// TestAssignFormNamespaceReadFailure: a namespace the API cannot read is a 503
// (logged once), never "has no team"; one that does not exist has no team.
func TestAssignFormNamespaceReadFailure(t *testing.T) {
	t.Parallel()
	t.Run("API failure", func(t *testing.T) {
		t.Parallel()
		s := quotaFixture(t)
		s.kube.nsGetErr = http.ErrAbortHandler
		rec := s.do("GET", "/assign?namespace=team-b", "alice")
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "is not part of a team") {
			t.Errorf("GET /assign: %d %s", rec.Code, textOf(rec.Body.String()))
		}
		if n := strings.Count(s.logs.String(), "building the Assign form failed"); n != 1 {
			t.Errorf("%d log lines for the failure, want 1", n)
		}
	})
	t.Run("not found", func(t *testing.T) {
		t.Parallel()
		s := quotaFixture(t)
		s.kube.mu.Lock()
		delete(s.kube.namespaces, "team-b")
		s.kube.mu.Unlock()
		rec := s.do("GET", "/assign?namespace=team-b", "alice")
		if rec.Code != http.StatusOK || !strings.Contains(textOf(rec.Body.String()), "is not part of a team") {
			t.Errorf("GET /assign: %d %s", rec.Code, textOf(rec.Body.String()))
		}
	})
}

// TestNamespacesBarWithAZeroLimit: a limit of 0 closes the pool in practice:
// the bar is empty while nothing is held and full (over) once something is.
func TestNamespacesBarWithAZeroLimit(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	for _, pool := range []string{"pool-a", "pool-b"} {
		setPoolSpec(s, pool, func(sp *v1alpha1.GPUPoolSpec) { q := qty("0"); sp.TeamQuota = &q })
	}
	body := namespacesBody(t, s)
	if row := quotaRow(t, body, "team-b", "pool-b"); !strings.Contains(row, `<progress class="bar" max="100" value="0">`) {
		t.Errorf("nothing held against a zero limit: %s", row)
	}
	if row := quotaRow(t, body, "team-b", "pool-a"); !strings.Contains(row, `<progress class="bar bar-over" max="100" value="100">`) {
		t.Errorf("80Gi held against a zero limit: %s", row)
	}
}

// TestAssignWhenEverySizeIsOverTheQuota: the page says why no size of the
// pool can be chosen and greys every row of it (GET; the one list still
// offers the other pool, F9 PR 3); a POST that names the pool without a size
// gets the controller's refusal and creates nothing.
func TestAssignWhenEverySizeIsOverTheQuota(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	s.teamHolds("team-b2", "extra", "pool-a", "20Gi") // nothing left of 100Gi
	s.clk.Advance(InventoryCacheTTL)
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	rows := offeredRows(t, body, "pool-a")
	if !strings.Contains(textOf(body), "it may use in GPU type SIM-A 80 GB") || !strings.Contains(textOf(body), "cannot wait in line") ||
		rows == "" || strings.Count(rows, " disabled>") != strings.Count(rows, "<option") {
		t.Errorf("GET: rows of pool-a %s\n%s", rows, textOf(body))
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "", "1h", ""), true)
	got := textOf(rec.Body.String())
	if rec.Code != http.StatusConflict || !strings.Contains(got, "it may use in GPU type SIM-A 80 GB") || !strings.Contains(got, "cannot wait in line") || strings.Contains(got, "Choose a size") || len(s.kube.created) != 0 {
		t.Errorf("POST: %d %s (created %d)", rec.Code, got, len(s.kube.created))
	}
}

// TestPoolFiguresFailClosedWithoutGPUPools: when the GPUPools cannot be read the
// catalog would guess "open, default, no limit"; My reservations shows that the
// quota cannot be read, and Assign offers no pool (503).
func TestPoolFiguresFailClosedWithoutGPUPools(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	s.invr.mu.Lock()
	s.invr.poolsErr = http.ErrAbortHandler
	s.invr.mu.Unlock()
	body := namespacesBody(t, s)
	if !strings.Contains(textOf(cardOf(t, body, "team-b")), "limit of the team cannot be read now") || quotaRow(t, body, "team-b", "pool-a") != "" {
		t.Errorf("My reservations with the GPUPools unreadable: %s", textOf(cardOf(t, body, "team-b")))
	}
	if rec := s.do("GET", "/assign?namespace=team-b", "alice"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("GET /assign with the GPUPools unreadable: %d", rec.Code)
	}
}

// TestRenewRefusedWhilePoolAccessOrQuotaHoldsIt: a renewal POSTed by hand while
// PoolAccess or WithinQuota holds it is refused with the banner's reason, as
// for a lost team access; nothing is patched.
func TestRenewRefusedWhilePoolAccessOrQuotaHoldsIt(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	ga := idleAssignment(s, "team-b", "held")
	ga.Status.Conditions = append(ga.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonOverQuota})
	s.kube.put(ga)
	ga = s.kube.get("team-b", "held")
	rec := s.postForm(t, "/namespaces/team-b/assignments/held/renew", "alice", renewForm(ga, "2h"), true)
	if got := textOf(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(got, "cannot be renewed: the team is over its limit in the GPU type") || len(s.kube.patches) != 0 {
		t.Errorf("renew: %d %s (patches %d)", rec.Code, got, len(s.kube.patches))
	}
}

// TestNamespacesShowsDeviceNotPublished (decision 26, O4): a reservation whose
// slice the driver no longer publishes (DevicePublished False) shows the
// condition's message on My reservations, offers neither Extend nor Renew but
// keeps Release, and a renewal or an extension POSTed by hand is refused with
// the same words; True again shows nothing.
func TestNamespacesShowsDeviceNotPublished(t *testing.T) {
	t.Parallel()
	const gone = "the slice SIM-A-80GB #1, 20 GB slice is no longer published by the driver (a re-cut or a card fault); " +
		"the reservation is kept and counted until you delete it; reserve again for a new slice"
	s := quotaFixture(t)
	ga := idleAssignment(s, "team-b", "gone")
	ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDevicePublished,
		Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonDeviceNotPublished, Message: gone})
	s.kube.put(ga)
	body := namespacesBody(t, s)
	if text := textOf(cardOf(t, body, "team-b")); !strings.Contains(text, "cannot be renewed: "+gone+".") {
		t.Errorf("no banner of the slice gone:\n%s", text)
	}
	// Nor Request Lifetime: a gone slice made Lifetime would count for ever (O8).
	block := assignmentOf(t, body, "team-b", "gone")
	for _, action := range []string{"extend", "renew", "lifetime"} {
		if strings.Contains(block, `action="/namespaces/team-b/assignments/gone/`+action+`"`) {
			t.Errorf("%s offered on a slice no longer published", action)
		}
	}
	if !strings.Contains(block, `href="/namespaces/team-b/assignments/gone/release?uid=`) {
		t.Error("Release withdrawn")
	}
	ga = s.kube.get("team-b", "gone")
	for path, form := range map[string]url.Values{"renew": renewForm(ga, "2h"), "extend": extendForm(ga, "1"), "lifetime": lifetimeForm(ga)} {
		rec := s.postForm(t, "/namespaces/team-b/assignments/gone/"+path, "alice", form, true)
		if got := textOf(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(got, gone) {
			t.Errorf("%s: %d %s", path, rec.Code, got)
		}
	}
	if len(s.kube.patches) != 0 || len(s.kube.writes) != 0 {
		t.Errorf("writes of a reservation whose slice is gone: %d patches, %v", len(s.kube.patches), s.kube.writes)
	}

	ga.Status.Conditions[len(ga.Status.Conditions)-1].Status = metav1.ConditionTrue
	s.kube.put(ga)
	block = assignmentOf(t, namespacesBody(t, s), "team-b", "gone")
	if strings.Contains(block, "no longer published") ||
		!strings.Contains(block, `action="/namespaces/team-b/assignments/gone/extend"`) ||
		!strings.Contains(block, `action="/namespaces/team-b/assignments/gone/lifetime"`) {
		t.Errorf("a slice published again is still held:\n%s", block)
	}
}

// TestNamespacesShowsCardUnhealthy (Part B, card health): a reservation whose
// card the driver reports unhealthy (CardHealthy False) shows the "Card
// unhealthy" chip and the condition's message on My reservations, offers
// neither Extend nor Renew but keeps Release, and a renewal POSTed by hand
// is refused with the same words. Gone is said once, by DevicePublished's
// words; recovered shows nothing.
func TestNamespacesShowsCardUnhealthy(t *testing.T) {
	t.Parallel()
	const sick = "the card of SIM-A-80GB #1, 20 GB slice is unhealthy (memory errors); the reservation keeps running and is counted " +
		"until you delete it; it cannot be renewed while the card is unhealthy; reserve again for a healthy card"
	const chip = `<span class="label label-red">Card unhealthy</span>`
	s := quotaFixture(t)
	ga := idleAssignment(s, "team-b", "sick")
	ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionCardHealthy,
		Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonCardMemoryErrors, Message: sick})
	s.kube.put(ga)
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "sick")
	if !strings.Contains(block, chip) || !strings.Contains(textOf(block), "cannot be renewed: "+sick+".") {
		t.Errorf("no chip or banner of the unhealthy card:\n%s", block)
	}
	for _, action := range []string{"extend", "renew"} {
		if strings.Contains(block, `action="/namespaces/team-b/assignments/sick/`+action+`"`) {
			t.Errorf("%s offered on an unhealthy card", action)
		}
	}
	if !strings.Contains(block, `href="/namespaces/team-b/assignments/sick/release?uid=`) {
		t.Error("Release withdrawn")
	}
	ga = s.kube.get("team-b", "sick")
	rec := s.postForm(t, "/namespaces/team-b/assignments/sick/renew", "alice", renewForm(ga, "2h"), true)
	if got := textOf(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(got, sick) {
		t.Errorf("renew: %d %s", rec.Code, got)
	}

	// Gone: the card condition says Gone and DevicePublished says why, once.
	const gone = "the slice SIM-A-80GB #1, 20 GB slice is no longer published by the driver (a re-cut or a card fault); " +
		"the reservation is kept and counted until you delete it; reserve again for a new slice"
	ga.Status.Conditions[len(ga.Status.Conditions)-1].Reason, ga.Status.Conditions[len(ga.Status.Conditions)-1].Message = v1alpha1.ReasonCardGone, "gone words"
	ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDevicePublished,
		Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonDeviceNotPublished, Message: gone})
	s.kube.put(ga)
	block = assignmentOf(t, namespacesBody(t, s), "team-b", "sick")
	if text := textOf(block); strings.Count(text, gone) != 1 || strings.Contains(text, "gone words") || !strings.Contains(block, chip) {
		t.Errorf("a gone slice is not said once, by its own words:\n%s", text)
	}

	ga.Status.Conditions = ga.Status.Conditions[:len(ga.Status.Conditions)-1]
	ga.Status.Conditions[len(ga.Status.Conditions)-1] = metav1.Condition{Type: v1alpha1.ConditionCardHealthy,
		Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonCardRecovered, Message: "the card is healthy again"}
	s.kube.put(ga)
	block = assignmentOf(t, namespacesBody(t, s), "team-b", "sick")
	if strings.Contains(block, chip) || strings.Contains(block, "unhealthy") ||
		!strings.Contains(block, `action="/namespaces/team-b/assignments/sick/extend"`) {
		t.Errorf("a recovered card is still held:\n%s", block)
	}
}

// TestRenewalHoldNamesTheLevel: a request waiting for a pool closed by the
// levels shows the controller's facts, which name the levels, the namespace
// and the label key the portal does not know, said in the user's words (no
// pool, level or service level).
func TestRenewalHoldNamesTheLevel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, reason, msg, want string }{
		{"below the level", v1alpha1.ReasonBelowLevel,
			"pool pool-a opens at level gold; namespace team-b is at level default: ask an administrator to raise the level",
			"GPU type SIM-A 80 GB needs access level gold or higher; namespace team-b has default: ask your portal administrator to raise it."},
		{"no level", v1alpha1.ReasonNoLevel,
			"namespace team-b has team team-b but no GPU service level: ask an administrator to set the label opengpuaas.io/level",
			"Namespace team-b has team team-b but no access level yet: ask your portal administrator to set the namespace label opengpuaas.io/level."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := quotaFixture(t)
			now := s.clk.Now()
			ga := reservedAssignment("team-b", "waiting", now, now.Add(time.Hour))
			ga.Status.Phase, ga.Status.Device, ga.Status.Team, ga.Status.ExpiresAt = v1alpha1.PhasePending, "", "team-b", nil
			ga.Status.Consumers = nil
			ga.Status.Conditions = []metav1.Condition{
				{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonPoolNotOpen, Message: tc.msg},
				{Type: v1alpha1.ConditionPoolAccess, Status: metav1.ConditionFalse, Reason: tc.reason, Message: tc.msg},
			}
			s.kube.put(ga)
			text := textOf(cardOf(t, namespacesBody(t, s), "team-b"))
			if !strings.Contains(text, tc.want) || strings.Contains(text, tc.msg) {
				t.Errorf("no banner %q:\n%s", tc.want, text)
			}
		})
	}
}

// TestRenewalHoldTextFollowsThePhase: a request still waiting for its pool
// never ran, and an expired reservation no longer runs: the banner says so, in
// the controller's words.
func TestRenewalHoldTextFollowsThePhase(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	now := s.clk.Now()
	waiting := reservedAssignment("team-b", "waiting", now, now.Add(time.Hour))
	waiting.Status.Phase, waiting.Status.Device, waiting.Status.Team, waiting.Status.ExpiresAt = v1alpha1.PhasePending, "", "team-b", nil
	waiting.Status.Consumers = nil
	waiting.Status.Conditions = []metav1.Condition{
		{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonPoolNotOpen},
		{Type: v1alpha1.ConditionPoolAccess, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonNotGranted,
			Message: fmt.Sprintf(pools.NotGrantedMessage+"; the request waits until an administrator grants it or marks it default", "pool-a", "team-b")},
	}
	s.kube.put(waiting)
	expired := reservedAssignment("team-b", "gone", now.Add(-3*time.Hour), now.Add(-time.Hour))
	expired.Status.Phase, expired.Status.Team, expired.Status.Consumers = v1alpha1.PhaseExpired, "team-b", nil
	expired.Status.Conditions = append(expired.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonOverQuota})
	s.kube.put(expired)
	card := cardOf(t, namespacesBody(t, s), "team-b")
	text := textOf(card)
	if want := "Team team-b has no access to GPU type SIM-A 80 GB; the request waits until your portal administrator gives the team access or makes it a default type."; !strings.Contains(text, want) {
		t.Errorf("no banner for the waiting request %q:\n%s", want, text)
	}
	until := timesMarked(expired.Status.ExpiresAt.UTC().Format(timeFormat))
	if want := "Expired on " + until + ", cannot be renewed: the team is over its limit in the GPU type."; !strings.Contains(card, want) {
		t.Errorf("no banner for the expired reservation %q:\n%s", want, text)
	}
	if strings.Contains(text, "Runs until its expiry") || strings.Contains(card, "Runs until "+until) {
		t.Errorf("a banner says a waiting or expired reservation runs:\n%s", text)
	}
}

// TestGPUPoolKindNotServed: a cluster that does not serve GPUPool has no pool
// objects: the catalog defaults apply and the figures are shown, unlike a real
// failure of the list.
func TestGPUPoolKindNotServed(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	s.invr.mu.Lock()
	s.invr.gpuPools = nil
	s.invr.poolsErr = &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: v1alpha1.GroupVersion.Group, Kind: "GPUPool"}}
	s.invr.mu.Unlock()
	body := namespacesBody(t, s)
	if row := textOf(quotaRow(t, body, "team-b", "pool-a")); !strings.Contains(row, "open to every team (default)") || !strings.Contains(row, "no limit") {
		t.Errorf("GPUPool not served: %s", row)
	}
	if rec := s.do("GET", "/assign?namespace=team-b", "alice"); rec.Code != http.StatusOK {
		t.Errorf("GET /assign: %d", rec.Code)
	}
}

// TestAdminShowsWhyRenewIsMissing: the Admin list says why a reservation has no
// Renew button: the hold of the pool access or quota, and a team access that
// cannot be checked.
func TestAdminShowsWhyRenewIsMissing(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	held := reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(5*time.Hour))
	held.Status.Consumers, held.Status.Team = nil, "team-b"
	held.Status.Conditions = append(held.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionWithinQuota, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonOverQuota})
	s.kube.put(held)
	unknown := reservedAssignment("team-b", "unknown", now.Add(-time.Hour), now.Add(5*time.Hour))
	unknown.Status.Consumers, unknown.Status.Team = nil, "team-b"
	unknown.Status.Conditions = append(unknown.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: metav1.ConditionUnknown, Reason: v1alpha1.ReasonSettingsUnreadable})
	s.kube.put(unknown)
	body := s.do("GET", "/admin?namespace=team-b", "root").Body.String()
	for name, want := range map[string]string{"held": "cannot be renewed: the team is over its limit in the GPU type", "unknown": "The team access cannot be checked now; renewal held"} {
		// The row with its detail panel (decision 33).
		row := regexp.MustCompile(`(?s)<tr id="team-b/` + name + `">.*?</tr>\s*<tr class="detail" id="detail-team-b/` + name + `">.*?</tr>`).FindString(body)
		if !strings.Contains(textOf(row), want) || strings.Contains(row, "/"+name+"/renew") {
			t.Errorf("%s: want %q and no Renew: %s", name, want, textOf(row))
		}
	}
}

// TestTeamPoolsWarnOnceForATeam: with the figures unreadable, a page with
// several namespaces of one team logs the failure once.
func TestTeamPoolsWarnOnceForATeam(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"alice", "create", "", "pods", "", "team-b2"}, rule{"alice", "create", "", "pods", "", "team-b3"})
	s.sar.mu.Unlock()
	s.kube.listErrs = map[string]error{"*v1alpha1.GPUTeamList": errors.New("boom")}
	body := namespacesBody(t, s)
	if n := strings.Count(textOf(body), "limit of the team cannot be read now"); n < 2 {
		t.Fatalf("%d namespaces show the problem, want at least 2", n)
	}
	if n := strings.Count(s.logs.String(), "the quota of the team cannot be read"); n != 1 {
		t.Errorf("%d warnings, want 1", n)
	}
}

// TestNamespacesPageReadsOneSnapshotForQuotaAndTeammates: the team figures and
// the teammates' holdings come from the one view the page loads, not from a
// second read of the inventory (a clock that makes every view stale shows it).
func TestNamespacesPageReadsOneSnapshotForQuotaAndTeammates(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	tick := s.clk.Now()
	s.srv.inventory.now = func() time.Time { tick = tick.Add(time.Minute); return tick }
	namespacesBody(t, s)
	s.invr.mu.Lock()
	s.invr.sliceLists = 0
	s.invr.mu.Unlock()
	body := namespacesBody(t, s)
	if !strings.Contains(teammatesOf(t, body, "team-b"), "team-b2") || quotaRow(t, body, "team-b", "pool-a") == "" {
		t.Fatal("the page lacks the teammates or the figures")
	}
	s.invr.mu.Lock()
	builds := s.invr.sliceLists
	s.invr.mu.Unlock()
	// The page's own catalog, and one view for the card.
	if builds != 2 {
		t.Errorf("the page built the inventory %d times, want 2", builds)
	}
}

// levelPool makes pool-b a pool of level gold (not default).
func levelPool(s testServer) {
	setPoolSpec(s, "pool-b", func(sp *v1alpha1.GPUPoolSpec) { sp.Default, sp.Level = false, "gold" })
}

// setLevel sets the service level label of namespace ns ("" removes it).
func setLevel(s testServer, ns, level string) {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	if level == "" {
		delete(s.kube.namespaces[ns].Labels, teams.DefaultLevelKey)
		return
	}
	s.kube.namespaces[ns].Labels[teams.DefaultLevelKey] = level
}

// TestAssignPoolsOfMyLevel (7k5): only the pools the namespace's level opens
// can be chosen; a pool of a higher level is listed, disabled, with the level
// that opens it, and a request for it by hand is refused with those words.
// At that level the pool opens.
func TestAssignPoolsOfMyLevel(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	levelPool(s)
	body := s.do("GET", "/assign?namespace=team-b", "alice").Body.String()
	if got := greyRow(t, body, "<script>alert(1)</script> 80 GB"); got != "<script>alert(1)</script> 80 GB - Needs a higher access level" ||
		offeredRows(t, body, "pool-b") != "" || !strings.Contains(textOf(body), "needs access level gold or higher") {
		t.Errorf("pool-b at level default: %q", got)
	}
	if offeredRows(t, body, "pool-a") == "" {
		t.Error("the default pool-a is not offered at level default")
	}
	if row := textOf(quotaRow(t, namespacesBody(t, s), "team-b", "pool-b")); !strings.Contains(row, "opens at access level gold") {
		t.Errorf("My reservations, pool-b at level default: %s", row)
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-b", "20Gi", "1h", ""), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(textOf(rec.Body.String()), "needs access level gold or higher") || len(s.kube.created) != 0 {
		t.Errorf("POST at level default: %d %s (created %d)", rec.Code, textOf(rec.Body.String()), len(s.kube.created))
	}

	setLevel(s, "team-b", "gold")
	body = s.do("GET", "/assign?namespace=team-b", "alice").Body.String()
	if offeredRows(t, body, "pool-b") == "" {
		t.Errorf("pool-b at level gold is not offered:\n%s", strings.Join(sizeList(t, body), "\n"))
	}
}

// TestAssignNoLevel (7k5): a namespace with a team and no service level gets
// the plain sentence and no pool; a request by hand is refused with it and
// creates nothing.
func TestAssignNoLevel(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	setLevel(s, "team-b", "")
	want := textNoLevel("team-b")
	body := s.do("GET", "/assign?namespace=team-b", "alice").Body.String()
	if !strings.Contains(textOf(body), want) || strings.Contains(body, `id="pool-pool-a"`) || strings.Contains(mainContent(body), `method="post"`) {
		t.Errorf("Assign without a level:\n%s", textOf(body))
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
	if rec.Code != http.StatusForbidden || !strings.Contains(textOf(rec.Body.String()), want) || len(s.kube.created) != 0 {
		t.Errorf("POST without a level: %d %s (created %d)", rec.Code, textOf(rec.Body.String()), len(s.kube.created))
	}
}

// TestPortalNoLevelMessage (7k5): My reservations shows the level badge of a
// namespace; one with a team and no level shows the plain sentence, no badge
// and no Assign link.
func TestPortalNoLevelMessage(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	card := cardOf(t, namespacesBody(t, s), "team-b")
	if !strings.Contains(textOf(card), "Access level: default") || !strings.Contains(card, `href="/assign?namespace=team-b"`) {
		t.Errorf("team-b at level default:\n%s", textOf(card))
	}
	setLevel(s, "team-b", "")
	card = cardOf(t, namespacesBody(t, s), "team-b")
	want := "This namespace belongs to team team-b but has no access level set yet, so it cannot get GPUs. Ask an administrator to set it; you cannot set it yourself."
	if got := textNoLevel("team-b"); got != want {
		t.Errorf("textNoLevel = %q, want %q", got, want)
	}
	if !strings.Contains(textOf(card), want) || strings.Contains(card, `href="/assign?namespace=team-b"`) || strings.Contains(textOf(card), "Access level:") {
		t.Errorf("team-b without a level:\n%s", textOf(card))
	}
	// A level the parameters do not name is no level either.
	setLevel(s, "team-b", "platinum")
	if card = cardOf(t, namespacesBody(t, s), "team-b"); !strings.Contains(textOf(card), want) {
		t.Errorf("team-b at an unknown level:\n%s", textOf(card))
	}
}

// TestLevelsUnreadable (7k5 review, code-review 2, security L5): service
// level settings that cannot be read are not "no level": My reservations and
// Assign say they cannot be read now, a write answers 503 and creates
// nothing, and one log line names the key.
func TestLevelsUnreadable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, key, value string }{
		{"levels unparseable", teams.ParamLevels, "default,,gold"},
		{"no level key", teams.ParamLevelLabel, ""},
		{"a Timed maximum unparseable", "timedMaximum.default", "soon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			s.kube.mu.Lock()
			if tc.value == "" {
				delete(s.kube.params.Data, tc.key)
			} else {
				s.kube.params.Data[tc.key] = tc.value
			}
			s.kube.mu.Unlock()
			card := textOf(cardOf(t, namespacesBody(t, s), "team-b"))
			if !strings.Contains(card, textLevelsUnreadable) || strings.Contains(card, "has no access level set yet") {
				t.Errorf("My reservations:\n%s", card)
			}
			if n := strings.Count(s.logs.String(), "the service levels cannot be read"); n != 1 || !strings.Contains(s.logs.String(), `"key":"`+tc.key+`"`) {
				t.Errorf("%d log lines naming the key %s:\n%s", n, tc.key, s.logs.String())
			}
			body := textOf(mainContent(s.do("GET", "/assign?namespace=team-b", "alice").Body.String()))
			if !strings.Contains(body, textLevelsUnreadable) || strings.Contains(body, "Show sizes") {
				t.Errorf("Assign:\n%s", body)
			}
			rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "1"), true)
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(textOf(rec.Body.String()), textLevelsUnreadable) || len(s.kube.created) != 0 {
				t.Errorf("POST: %d (created %d) %s", rec.Code, len(s.kube.created), textOf(mainContent(rec.Body.String())))
			}
		})
	}
}

// TestPlainAccessHoldKeepsTheFacts: the controller's message of a request held
// by a closed GPU type is said in the user's words with every fact, also when
// the controller appends the renewal it holds back; a message of a shape the
// portal does not know stays as it is, never a cause of the portal's own.
func TestPlainAccessHoldKeepsTheFacts(t *testing.T) {
	t.Parallel()
	const (
		at      = "2026-01-02T03:04:05Z"
		pending = "; renewal pending: spec.duration asks for an expiry at " + at + ", applied once the rule allows it"
		renewal = "; a renewal to " + at + " is applied once the rule allows it"
	)
	title := func(pool string) string { return "Title of " + pool }
	for _, tc := range []struct{ name, msg, want string }{
		{"below the level", "pool pool-a opens at level gold; namespace team-b is at level default: ask an administrator to raise the level",
			"GPU type Title of pool-a needs access level gold or higher; namespace team-b has default: ask your portal administrator to raise it"},
		{"no level", "namespace team-b has team team-b but no GPU service level: ask an administrator to set the label example.com/level",
			"Namespace team-b has team team-b but no access level yet: ask your portal administrator to set the namespace label example.com/level"},
		{"switched off", fmt.Sprintf(pools.SwitchedOffMessage, "pool-a", "team-b") + "; the request waits until it is switched on again",
			"GPU type Title of pool-a is switched off for team team-b; the request waits until your portal administrator switches it on again"},
		{"not granted", fmt.Sprintf(pools.NotGrantedMessage, "pool-a", "team-b") + "; the request waits until an administrator grants it or marks it default",
			"Team team-b has no access to GPU type Title of pool-a; the request waits until your portal administrator gives the team access or makes it a default type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := plainAccessHold(tc.msg, title); !ok || got != tc.want {
				t.Errorf("plain = %q, %v; want %q", got, ok, tc.want)
			}
			if got, ok := plainAccessHold(tc.msg+pending, title); !ok || got != tc.want+renewal {
				t.Errorf("with the renewal: %q, %v; want %q", got, ok, tc.want+renewal)
			}
			if got := accessHoldText(tc.msg+pending+".", title); got != tc.want+renewal+"." {
				t.Errorf("accessHoldText = %q", got)
			}
		})
	}
	unknown := "pool pool-a is full of something the portal has never heard of" + pending
	if got, ok := plainAccessHold(unknown, title); ok || got != unknown {
		t.Errorf("an unknown shape: %q, %v; want it unchanged", got, ok)
	}
	if got := accessHoldText(unknown, title); got != unknown {
		t.Errorf("accessHoldText of an unknown shape = %q", got)
	}
}

// TestNamespacesSwitchedOffTeamHasNoLimitFigure: a team switched off holds
// nothing, so its row says so instead of "no limit" for limit and remaining.
func TestNamespacesSwitchedOffTeamHasNoLimitFigure(t *testing.T) {
	t.Parallel()
	s := quotaFixture(t)
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.TeamQuota = nil })
	setTeamPool(s, func(sp *v1alpha1.GPUTeamSpec, _ *v1alpha1.TeamPool) { sp.Enabled = false })
	row := textOf(quotaRow(t, namespacesBody(t, s), "team-b", "pool-a"))
	if strings.Contains(row, "no limit") || strings.Count(row, "team switched off") < 3 {
		t.Errorf("a switched-off team's row says a limit or does not say it is off: %s", row)
	}
}

// TestTeamQuotaLine: the text of a team's line on the Inventory tile and the
// figure a reader with that one team gets: truthful when the team is
// switched off, has no pool open or cannot be read.
func TestTeamQuotaLine(t *testing.T) {
	t.Parallel()
	limit, used := qty("40Gi"), qty("20Gi")
	open := poolStanding{Title: "SIM-A 80 GB", Access: pools.Access{Pool: "pool-a", Limit: &limit}, Used: used}
	free := poolStanding{Title: "SIM-B 80 GB", Access: pools.Access{Pool: "pool-b"}}
	closed := poolStanding{Title: "SIM-C 80 GB", Reason: v1alpha1.ReasonPoolDisabled}
	off := poolStanding{Title: "SIM-A 80 GB", Reason: v1alpha1.ReasonTeamDisabled}
	for _, tc := range []struct {
		name         string
		st           []poolStanding
		err          error
		text, figure string
	}{
		{"a limit", []poolStanding{open, free}, nil, "SIM-A 80 GB: 20 / 40" + nbsp + "GB, SIM-B 80 GB: no limit", "20 / 40" + nbsp + "GB"},
		{"no limit", []poolStanding{free}, nil, "SIM-B 80 GB: no limit", "No limit"},
		{"switched off", []poolStanding{open, off}, nil, "switched off", "Switched off"},
		{"no pool open", []poolStanding{closed}, nil, "no pool open", "-"},
		{"unreadable", nil, errors.New("down"), "its limit cannot be read now", "-"},
	} {
		text, figure := teamQuotaLine(tc.st, tc.err)
		if text != tc.text || figure != tc.figure {
			t.Errorf("%s: got %q, %q; want %q, %q", tc.name, text, figure, tc.text, tc.figure)
		}
	}
}
