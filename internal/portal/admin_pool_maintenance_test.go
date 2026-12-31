package portal

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

var maintNow = time.Date(2026, time.December, 10, 9, 30, 0, 0, time.UTC)

// maintCards are cards #1 and #2 on node-a, #3 on node-b, #4 on no node and
// #5 without the card attribute.
func maintCards() []CardView {
	return []CardView{
		{Number: 1, Attribute: "GPU-0", node: "node-a"},
		{Number: 2, Attribute: "GPU-1", node: "node-a"},
		{Number: 3, Attribute: "GPU-2", node: "node-b"},
		{Number: 4, Attribute: "GPU-3"},
		{Number: 5, node: "node-a"},
	}
}

// TestMaintenanceCards: a card target names one card of the pool that
// carries the attribute; a node target every such card of that node; any
// other value is refused.
func TestMaintenanceCards(t *testing.T) {
	t.Parallel()
	tests := []struct {
		target string
		want   []string
		bad    bool
	}{
		{"card:GPU-1", []string{"GPU-1"}, false},
		{"node:node-a", []string{"GPU-0", "GPU-1"}, false},
		{"node:node-b", []string{"GPU-2"}, false},
		{"card:GPU-9", nil, true},
		{"node:", nil, true},
		{"node:node-z", nil, true},
		{"GPU-1", nil, true},
		{"", nil, true},
	}
	for _, tt := range tests {
		t.Run("target "+tt.target, func(t *testing.T) {
			t.Parallel()
			got, err := maintenanceCards(tt.target, maintCards())
			if (err != nil) != tt.bad || !slices.Equal(got, tt.want) {
				t.Errorf("maintenanceCards(%q) = %v, %v; want %v, error %v", tt.target, got, err, tt.want, tt.bad)
			}
		})
	}
	if got := maintenanceTargets(maintCards()); len(got) != 6 || got[0].Value != "card:GPU-0" || got[4].Value != "node:node-a" ||
		got[5].Value != "node:node-b" || !strings.Contains(got[0].Text, "Card #1") || !strings.Contains(got[4].Text, "node-a") {
		t.Errorf("targets %+v, want the four named cards then nodes node-a and node-b", got)
	}
}

// TestSetMaintenance: a date to the minute, in UTC, after now and at most
// five years ahead; an entry of a card already there moves; at most 64
// entries; the words of the trail.
func TestSetMaintenance(t *testing.T) {
	t.Parallel()
	past := metav1.NewTime(maintNow.Add(-time.Hour))
	spec := v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{{Card: "GPU-0", From: past}, {Card: "GPU-404", From: past}}}
	for _, tt := range []struct{ name, from string }{
		{"now", "2026-12-10T09:30"}, {"past", "2026-12-09T10:00"}, {"day only", "2026-12-12"}, {"another form", "12/12/2026 10:00"},
		{"seconds", "2026-12-12T10:00:30"}, {"empty", ""}, {"more than five years ahead", "2031-12-10T09:31"}, {"year 2400", "2400-01-01T00:00"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := *spec.DeepCopy()
			if err := setMaintenance(&s, []string{"GPU-1"}, tt.from, maintNow); err == nil {
				t.Errorf("from %q accepted", tt.from)
			}
		})
	}
	if err := setMaintenance(spec.DeepCopy(), []string{"GPU-1"}, "2031-12-10T09:30", maintNow); err != nil {
		t.Errorf("five years ahead: %v", err)
	}
	if err := setMaintenance(&spec, []string{"GPU-1", "GPU-0"}, "2026-12-12T10:00", maintNow); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	if len(spec.Maintenance) != 3 || spec.Maintenance[0].Card != "GPU-0" || !spec.Maintenance[0].From.Time.Equal(at) ||
		spec.Maintenance[1].Card != "GPU-1" || !spec.Maintenance[1].From.Time.Equal(at) || !spec.Maintenance[2].From.Equal(&past) {
		t.Errorf("entries %+v, want GPU-0 moved, GPU-1 added, GPU-404 kept with its past date", spec.Maintenance)
	}
	full := v1alpha1.GPUPoolSpec{}
	for i := range maxMaintenanceEntries {
		full.Maintenance = append(full.Maintenance, v1alpha1.CardMaintenance{Card: fmt.Sprintf("GPU-%d", 100+i), From: past})
	}
	if err := setMaintenance(&full, []string{"GPU-1"}, "2026-12-12T10:00", maintNow); err == nil {
		t.Error("a 65th entry accepted")
	}
	if err := setMaintenance(&full, []string{"GPU-100"}, "2026-12-12T10:00", maintNow); err != nil {
		t.Errorf("moving an entry of a full list: %v", err)
	}
}

// TestClearMaintenance: an entry is removed at any time, a past date and a
// card the pool no longer has included.
func TestClearMaintenance(t *testing.T) {
	t.Parallel()
	spec := v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{
		{Card: "GPU-0", From: metav1.NewTime(maintNow.Add(-time.Hour))}, {Card: "GPU-404", From: metav1.NewTime(maintNow)},
	}}
	if err := clearMaintenance(&spec, "GPU-404"); err != nil || len(spec.Maintenance) != 1 {
		t.Errorf("clear: %v, %+v", err, spec.Maintenance)
	}
	if err := clearMaintenance(&spec, "GPU-9"); err == nil {
		t.Error("clearing an entry that is not there accepted")
	}
}

// TestMaintenanceRows: each entry with its card (or not found in the pool),
// its node, and the reservations holding a device of the card, marked when
// they run past the date; the copy text has one line per team, teams
// sorted, with only those reservations.
func TestMaintenanceRows(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, time.December, 12, 10, 0, 0, 0, time.UTC)
	member := func(name string) inventory.Device { return inventory.Device{Name: name, Pool: "node-a"} }
	cards := maintCards()
	cards[1].card = &inventory.Card{Members: []inventory.Device{member("card-1-part-0"), member("card-1-part-1"), member("card-1-part-2")}}
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a"}, Spec: v1alpha1.GPUPoolSpec{Maintenance: []v1alpha1.CardMaintenance{
		{Card: "GPU-1", From: metav1.NewTime(from)}, {Card: "GPU-404", From: metav1.NewTime(from)},
	}}}
	holder := func(ns, name, team, device string, end time.Time) v1alpha1.GPUReservation {
		a := assignment(name, "pool-a", "node-a", device, v1alpha1.PhaseReserved)
		a.Namespace, a.Status.Team, a.Status.ExpiresAt = ns, team, &metav1.Time{Time: end}
		return a
	}
	lifetime := holder("ns-c", "forever", "team-a", "card-1-part-2", from.Add(-time.Hour))
	lifetime.Spec.Kind, lifetime.Spec.Approval = v1alpha1.KindLifetime, &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}
	meta.SetStatusCondition(&lifetime.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionLifetime, Status: metav1.ConditionTrue, Reason: "LifetimeActive"})
	gas := []v1alpha1.GPUReservation{
		holder("ns-x", "r1", "team-b", "card-1-part-0", from.Add(72*time.Hour)),
		holder("ns-y", "early", "team-a", "card-1-part-1", from.Add(-time.Hour)),
		lifetime,
	}
	got := maintenanceRows(gp, cards, gas, maintNow)
	if len(got) != 2 || got[0].Number != 2 || got[0].Node != "node-a" || got[0].Missing || !got[1].Missing || got[1].Card != "GPU-404" {
		t.Fatalf("rows %+v", got)
	}
	var names []string
	for _, h := range got[0].Holders {
		names = append(names, fmt.Sprintf("%s:%v:%s", h.Name, h.AfterStart, h.Ends))
	}
	if want := []string{"ns-x/r1:true:ends 2026-12-15 10:00 UTC", "ns-y/early:false:ends 2026-12-12 09:00 UTC", "ns-c/forever:true:never ends (Lifetime)"}; !slices.Equal(names, want) {
		t.Errorf("holders %v, want %v", names, want)
	}
	text := maintenanceCopy("SIM 80 GB", got)
	want := "Card #2 of SIM 80 GB (node node-a) goes into maintenance on 2026-12-12 10:00 UTC. Reservations still running then:\n" +
		"team-a: ns-c/forever (never ends, Lifetime)\n" +
		"team-b: ns-x/r1 (ends 2026-12-15 10:00 UTC)\n"
	if text != want {
		t.Errorf("copy text\n got %q\nwant %q", text, want)
	}
}

// TestAdminPoolsMaintenanceEditor: the Pools page puts a card, or every card
// of a node, in maintenance from a date in the future and clears an entry;
// each write changes spec.maintenance only and adds a trail entry; a bad
// form is refused with 422 and writes nothing.
func TestAdminPoolsMaintenanceEditor(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.clk.Advance(maintNow.Sub(s.clk.Now()))
	post := func(kv ...string) int {
		t.Helper()
		rv := s.kube.pool("pool-a").ResourceVersion
		return s.adminTwice(t, "/admin/pools/pool-a", poolSave(rv, kv...)).Code
	}
	for _, tc := range [][]string{
		{"action", "set-maintenance", "maintenanceTarget", "card:GPU-1", "maintenanceFrom", "2026-12-10T09:00"},
		{"action", "set-maintenance", "maintenanceTarget", "card:GPU-9", "maintenanceFrom", "2026-12-12T10:00"},
		{"action", "set-maintenance", "maintenanceTarget", "node:node-z", "maintenanceFrom", "2026-12-12T10:00"},
		{"action", "clear-maintenance", "maintenanceCard", "GPU-1"},
	} {
		if code := post(tc...); code != http.StatusUnprocessableEntity {
			t.Errorf("%v: %d, want 422", tc, code)
		}
	}
	if got := s.kube.pool("pool-a"); len(got.Spec.Maintenance) != 0 || len(trailOf(got)) != 0 {
		t.Fatalf("a refusal wrote: %+v", got.Spec.Maintenance)
	}
	// Decision 42: the trail names the pool and the card as the page does,
	// and the write has its own confirmation.
	rec := s.adminTwice(t, "/admin/pools/pool-a", poolSave(s.kube.pool("pool-a").ResourceVersion,
		"action", "set-maintenance", "maintenanceTarget", "card:GPU-1", "maintenanceFrom", "2026-12-12T10:00"))
	if c := rec.Result().Cookies(); rec.Code != http.StatusSeeOther || len(c) == 0 || c[0].Value != "maintenance-set" || flashTexts["maintenance-set"] != "Card put in maintenance." {
		t.Fatalf("set: %d, cookies %v", rec.Code, c)
	}
	got := s.kube.pool("pool-a")
	if len(got.Spec.Maintenance) != 1 || got.Spec.Maintenance[0].Card != "GPU-1" || !got.Spec.SwitchedOn(false) {
		t.Fatalf("after the set: %+v", got.Spec)
	}
	// The date in the ISO form (round 5): the page renders it as <time>.
	if tr := trailOf(got); len(tr) != 1 || tr[0].What != "Pool SIM-A 80 GB: maintenance on Card #2 (GPU-1) from 2026-12-12T10:00:00Z" {
		t.Errorf("trail %+v", tr)
	}
	if code := post("action", "set-maintenance", "maintenanceTarget", "node:node-a", "maintenanceFrom", "2026-12-13T08:15"); code != http.StatusSeeOther {
		t.Fatalf("set the node: %d", code)
	}
	if got := s.kube.pool("pool-a"); len(got.Spec.Maintenance) != 2 || got.Spec.Maintenance[0].Card != "GPU-0" || got.Spec.Maintenance[1].Card != "GPU-1" {
		t.Errorf("the node shortcut: %+v, want GPU-0 and GPU-1", got.Spec.Maintenance)
	}

	// A reservation on card GPU-0 (the fixture's) is listed as a holder.
	holder := reservedAssignment("team-a", "holder", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(23*time.Hour))
	holder.Status.ResourcePool, holder.Status.Team = "node-a", "team-a"
	s.kube.put(holder)
	body := s.do("GET", "/admin/pools", "root").Body.String()
	section := poolSection(body, "pool-a")
	for _, want := range []string{
		"Maintenance", `name="maintenanceTarget"`, `value="node:node-a"`, `name="maintenanceFrom"`, `type="datetime-local"`,
		`data-copy="maintenance-copy-pool-a"`, "goes into maintenance on", `name="maintenanceCard" value="GPU-0"`,
		"Maintenance from",
		// Decision 42: the zone and the time now on the input's label, the
		// copy text's dates as <time> too, "ends" once per holder.
		"In maintenance from (UTC; it is now " + s.clk.Now().UTC().Format("15:04") + " UTC)", // each write moved the clock
		`maintenance on Card #2 (GPU-1) from <time datetime="2026-12-12T10:00:00Z"`,          // the trail's time in the reader's zone (round 5)
		// Decision 42: the native date controls are the browser's; a hint says so.
		"The browser shows the date in its own order (month/day/year in most).",
		`<pre class="snippet" id="maintenance-copy-pool-a" tabindex="0">Card #1 of SIM-A 80` + nb + `GB (node node-a) goes into maintenance on <time datetime="2026-12-13T08:15:00Z"`,
		"team-a/holder</code>, team team-a, ends <time",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("the section of pool-a lacks %q", want)
		}
	}
	if strings.Contains(section, "ends ends") {
		t.Error("a holder's end reads \"ends ends\"")
	}

	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "action", "clear-maintenance", "maintenanceCard", "GPU-0"), true)
	if c := rec.Result().Cookies(); rec.Code != http.StatusSeeOther || len(c) == 0 || c[0].Value != "maintenance-cleared" || flashTexts["maintenance-cleared"] != "Maintenance cleared." {
		t.Fatalf("clear: %d, cookies %v", rec.Code, c)
	}
	got = s.kube.pool("pool-a")
	if len(got.Spec.Maintenance) != 1 || got.Spec.Maintenance[0].Card != "GPU-1" {
		t.Errorf("after the clear: %+v", got.Spec.Maintenance)
	}
	if tr := trailOf(got); tr[len(tr)-1].What != "Pool SIM-A 80 GB: maintenance cleared on Card #1 (GPU-0)" {
		t.Errorf("trail %+v", tr)
	}
}

// TestMaintenanceIsAskedFirst: from its start a card in maintenance refuses what
// would run past it, so putting it there is asked, with the cards and the date.
func TestMaintenanceIsAskedFirst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, target, title, cards string }{
		{"a card", "card:GPU-1", "Put Card #2 (GPU-1) in maintenance?", "Card #2 (GPU-1)"},
		{"a node", "node:node-a", "Put Card #1 (GPU-0), Card #2 (GPU-1) in maintenance?", "Card #1 (GPU-0), Card #2 (GPU-1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			s.clk.Advance(maintNow.Sub(s.clk.Now()))
			form := func() url.Values {
				return poolSave("7", formPriceAction, actionSetMaintenance, formMaintenanceTarget, tc.target, formMaintenanceFrom, "2026-12-12T10:00")
			}
			if _, fields, code := askPool(t, s, openedPool, form()); code != http.StatusOK || len(s.kube.writes) != 0 || len(fields[fieldSeen]) == 0 {
				t.Fatalf("confirm=yes alone: %d, %d writes", code, len(s.kube.writes))
			}
			text, fields := firstRequest(t, s, openedPool, form())
			for _, want := range []string{tc.title, "In maintenance from 12 Dec 2026, 10:00 UTC: " + tc.cards + ".",
				"New reservations and renewals cannot run past this date there. Running reservations continue, and their teams see the date on My reservations.",
				"Warn the teams yourself: after this, copy the text under Teams to warn on Pools and cards.",
				"It can be undone: clear the maintenance."} {
				if !strings.Contains(text, want) {
					t.Errorf("lacks %q\n%s", want, text)
				}
			}
			if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther || len(s.kube.writes) != 1 {
				t.Errorf("confirmed: %d, %d writes", code, len(s.kube.writes))
			}
		})
	}
}

// TestMaintenanceMovedIsSaid: a card that has a date already moves to the new one.
// One that is out for work takes reservations again until then, and clearing the
// entry does not bring the old date back.
func TestMaintenanceMovedIsSaid(t *testing.T) {
	t.Parallel()
	const (
		one, two  = "Card #1 (GPU-0)", "Card #2 (GPU-1)"
		out       = one + " is in maintenance since 10 Dec 2026, 08:30 UTC: it takes reservations again until the new date."
		planned   = " was planned to be in maintenance from 11 Dec 2026, 08:00 UTC: it moves to the new date."
		putBack   = "put " + one + " in maintenance again, from a few minutes ahead: its old date has passed"
		setBefore = ", choose the old date again before it begins"
		stay      = " Reservations placed until then stay."
	)
	begun, ahead, same := maintNow.Add(-time.Hour), time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC), time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, target string
		has          []v1alpha1.CardMaintenance
		lines        []string
		undo         string // "": nothing changes
	}{
		{"out for work", "card:GPU-0", maintained("GPU-0", begun), []string{out}, putBack + "." + stay},
		{"planned", "card:GPU-0", maintained("GPU-0", ahead), []string{one + planned}, "for " + one + setBefore + "." + stay},
		{"another card is out", "card:GPU-1", maintained("GPU-0", begun), nil, "clear the maintenance."},
		{"the same date", "card:GPU-0", maintained("GPU-0", same), nil, ""},
		{"a node, one out for work", "node:node-a", maintained("GPU-0", begun), []string{out}, "clear the maintenance of " + two + "; " + putBack + "." + stay},
		{"a node, one planned", "node:node-a", maintained("GPU-1", ahead), []string{two + planned}, "clear the maintenance of " + one + "; for " + two + setBefore + "." + stay},
		{"a node, one of each", "node:node-a", append(maintained("GPU-0", begun), maintained("GPU-1", ahead)...), []string{out, two + planned},
			"for " + two + setBefore + "; " + putBack + "." + stay},
		{"a node, one has the date and one is new", "node:node-a", maintained("GPU-0", same), nil, "clear the maintenance of " + two + "."},
		{"a node, one has the date and one moves", "node:node-a", append(maintained("GPU-0", same), maintained("GPU-1", ahead)...), []string{two + planned},
			"for " + two + setBefore + "." + stay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			s.clk.Advance(maintNow.Sub(s.clk.Now()))
			s.kube.gpuPools[0].Spec.Maintenance = tc.has
			text, fields := firstRequest(t, s, openedPool, poolSave("7", formPriceAction, actionSetMaintenance, formMaintenanceTarget, tc.target, formMaintenanceFrom, "2026-12-12T10:00"))
			undo := "It can be undone: " + tc.undo
			if tc.undo == "" {
				undo = "Nothing changes: this date is set already."
			}
			for _, want := range append(tc.lines, undo) {
				if !strings.Contains(text, want) {
					t.Errorf("lacks %q", want)
				}
			}
			if n := strings.Count(text, " the new date"); n != len(tc.lines) {
				t.Errorf("%d cards move, want %d", n, len(tc.lines))
			}
			if t.Failed() {
				t.Log(text)
			}
			if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther || len(s.kube.writes) != 1 {
				t.Errorf("confirmed: %d, %d writes", code, len(s.kube.writes))
			}
		})
	}

	t.Run("it begins while the page is read", func(t *testing.T) {
		t.Parallel()
		s := newWriteServer(t)
		s.clk.Advance(maintNow.Sub(s.clk.Now()))
		s.kube.gpuPools[0].Spec.Maintenance = maintained("GPU-0", maintNow.Add(time.Hour))
		before, fields := firstRequest(t, s, openedPool, poolSave("7", formPriceAction, actionSetMaintenance, formMaintenanceTarget, "card:GPU-0", formMaintenanceFrom, "2026-12-12T10:00"))
		if !strings.Contains(before, one+" was planned to be") {
			t.Errorf("not planned\n%s", before)
		}
		s.clk.Advance(time.Hour)
		if text, _, code := askPool(t, s, openedPool, fields); code != http.StatusOK || !strings.Contains(text, one+" is in maintenance since") {
			t.Errorf("%d, not asked again\n%s", code, text)
		}
	})
}

// maintained is one entry of spec.maintenance.
func maintained(card string, from time.Time) []v1alpha1.CardMaintenance {
	return []v1alpha1.CardMaintenance{{Card: card, From: metav1.NewTime(from)}}
}

// TestMaintenanceDateProposedOutlastsTheQuestion: the date that the form proposes
// is still ahead when the button of the confirmation is pressed minutes later.
func TestMaintenanceDateProposedOutlastsTheQuestion(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	forms := sentForms(s.do(http.MethodGet, routeAdminPools, "root").Body.String())
	i := slices.IndexFunc(forms, func(f sentForm) bool {
		return f.action == openedPool && f.sends.Get(formPriceAction) == actionSetMaintenance
	})
	if i < 0 {
		t.Fatal("no form for a maintenance")
	}
	_, fields := firstRequest(t, s, openedPool, forms[i].sends)
	s.clk.Advance(5 * time.Minute)
	if text, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther {
		t.Errorf("pressed after five minutes: %d\n%s", code, text)
	}
}
