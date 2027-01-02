package portal

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

const openedPool = "/admin/pools/pool-a"

// closedPoolSite is a portal with the managed pool pool-a, "Training", which
// lacks only the switch: accepted, at a price, for team-a. The inventory reads
// other settings, without that name, so lines with its title say SIM-A 80 GB.
func closedPoolSite(t *testing.T) testServer {
	t.Helper()
	s := closingServer(t)
	s.kube.gpuPools[0].Spec.Enabled, s.kube.gpuPools[0].Spec.DisplayName = nil, "Training"
	return s
}

// openForm is the form of the settings of pool-a with the switch on.
func openForm(kv ...string) url.Values {
	return unconfirmed(poolSave("7", append([]string{formEnabled, "on", formDisplayName, "Training"}, kv...)...))
}

const (
	opensAtOnce = "It opens at once."
	staysClosed = "The pool stays closed for now:"
	opensLater  = "It opens by itself as soon as none of this is left."
	noPriceText = "No price is in force; for free use, the price is 0."
	noTeamHas   = "Teams with access: none."
)

// TestOpeningPreview: before a managed pool is switched on, the page says what
// users will see, who can reserve, the price, and everything that still keeps it
// closed, with the settings as they will be saved.
func TestOpeningPreview(t *testing.T) {
	t.Parallel()
	inAWeek := func(s testServer) metav1.Time {
		return metav1.NewTime(s.clk.Now().Truncate(24*time.Hour).AddDate(0, 0, 7))
	}
	noPrice := func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing = nil }
	noTeam := func(s testServer) { s.kube.gpuTeams = nil }
	notReady := func(s testServer) {
		s.kube.poolClasses["pool-a"] = poolClass("pool-a", metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes.")
	}
	going := func(s testServer) {
		s.kube.poolClasses["pool-a"].DeletionTimestamp = &metav1.Time{Time: s.clk.Now()}
	}
	for _, tc := range []struct {
		name   string
		change func(testServer)
		form   []string
		says   []string
		lacks  []string
		plain  bool
	}{
		{name: "nothing is missing", plain: true, lacks: []string{staysClosed, "team-b"}, says: []string{"Open pool Training?",
			"Users will see: Training, 8 x 20 GB, 2 x 80 GB on SIM-A 80 GB.", "Teams with access: team-a (no limit). This can change later on the team pages.",
			"Price now: 1 cost units per GB-hour.", opensAtOnce}},
		{name: "free use", plain: true, change: func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing[0].CostPerGBHour = "0" },
			says: []string{"Price now: 0 cost units per GB-hour.", opensAtOnce}, lacks: []string{staysClosed}},
		{name: "no price", plain: true, change: noPrice, says: []string{"Price now: none.", staysClosed + " " + noPriceText + " " + opensLater}, lacks: []string{opensAtOnce, "No team has access."}},
		{name: "a later price", plain: true, change: func(s testServer) {
			p := v1alpha1.PriceWeight{From: inAWeek(s), CostPerGBHour: "2"}
			s.kube.gpuPools[0].Spec.Pricing = []v1alpha1.PriceWeight{p}
			s.kube.gpuPools[0].Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: p, EffectiveFrom: p.From}}
		}, says: []string{staysClosed + " " + noPriceText + " The first price starts on ", opensLater}, lacks: []string{opensAtOnce}},
		{name: "no team", plain: true, change: noTeam, says: []string{noTeamHas, staysClosed + " No team has access. " + opensLater}, lacks: []string{opensAtOnce}},
		{name: "not accepted yet", plain: true, change: notReady, says: []string{staysClosed + " Its cards are not accepted yet. " + opensLater}, lacks: []string{opensAtOnce}},
		{name: "being removed", plain: true, change: going, says: []string{staysClosed + " The pool is being removed."}, lacks: []string{opensAtOnce, opensLater}},
		{name: "all of it", plain: true, change: func(s testServer) { noPrice(s); noTeam(s); notReady(s) },
			says: []string{staysClosed + " " + noPriceText + " No team has access. Its cards are not accepted yet. " + opensLater}, lacks: []string{opensAtOnce}},
		{name: "made open to every team in the same save", plain: true, change: noTeam, form: []string{formServiceLevel, "pool:default"},
			says: []string{"Teams with access: team-a (no limit), team-b (no limit), team-c (no limit).", opensAtOnce}},
		{name: "opened at a level in the same save", plain: true, change: func(s testServer) {
			noTeam(s)
			s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "gold"
		}, form: []string{formServiceLevel, "level:gold"}, says: []string{"Teams with access: team-b (no limit).", opensAtOnce}},
		{name: "a team without a namespace that can ask", plain: true, change: func(s testServer) {
			delete(s.kube.namespaces["team-a"].Labels, teams.DefaultLevelKey)
		}, says: []string{noTeamHas, opensAtOnce}},
		// The new limit is below what team-a holds: a reduction, so the button is red.
		{name: "own limits", change: func(s testServer) {
			s.kube.gpuTeams[0].Spec.Pools[0].Quota = quantity("20Gi")
			s.kube.gpuTeams = append(s.kube.gpuTeams, grantedTo("team-b"), grantedTo("team-c", func(sp *v1alpha1.GPUTeamSpec) { sp.Enabled = false }))
		}, form: []string{formTeamQuota, "40"}, says: []string{"Teams with access: team-a (limit 20 GB), team-b (limit 40 GB)."}},
		{name: "whole cards", form: []string{formMode, "WholeCard"}, says: []string{"Users will see: Training, 2 whole cards on SIM-A 80 GB.", "must ask for whole cards"}, lacks: []string{"8 x 20 GB"}},
		{name: "another name", plain: true, form: []string{formDisplayName, "Research"}, says: []string{"Open pool Research?", "Users will see: Research, "}},
		{name: "without a name", plain: true, form: []string{formDisplayName, ""}, says: []string{"Open pool SIM-A 80 GB?", "Users will see: SIM-A 80 GB, "}},
		{name: "a limit goes down in the same save", change: func(s testServer) { s.kube.gpuPools[0].Spec.TeamQuota = quantity("80Gi") },
			form: []string{formTeamQuota, "40"}, says: []string{opensAtOnce, "The quota per team in pool SIM-A 80 GB goes from 80 GB to 40 GB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := closedPoolSite(t)
			if tc.change != nil {
				tc.change(s)
			}
			rec := s.adminPost(t, openedPool, "root", openForm(tc.form...), true)
			body := mainContent(rec.Body.String())
			text := textOf(body)
			if rec.Code != http.StatusOK || len(s.kube.writes) != 0 {
				t.Fatalf("%d, %d writes before the confirmation\n%s", rec.Code, len(s.kube.writes), text)
			}
			for _, want := range tc.says {
				if !strings.Contains(text, want) {
					t.Errorf("lacks %q", want)
				}
			}
			for _, no := range tc.lacks {
				if strings.Contains(text, no) {
					t.Errorf("says %q", no)
				}
			}
			if strings.Contains(body, "btn-danger") == tc.plain {
				t.Errorf("a red button: want %v", !tc.plain)
			}
			if t.Failed() {
				t.Log(text)
			}
			if rec := s.adminPost(t, openedPool, "root", hiddenFields(body), true); rec.Code != http.StatusSeeOther || !s.kube.pool("pool-a").Spec.SwitchedOn(true) {
				t.Errorf("confirmed: %d, not switched on\n%s", rec.Code, textOf(mainContent(rec.Body.String())))
			}
		})
	}
}

// TestOpeningConfirms holds the opening to the rule of confirm_rule_test.go,
// whose table takes one probe of a route: confirm=yes alone opens nothing.
func TestOpeningConfirms(t *testing.T) {
	t.Parallel()
	s := closedPoolSite(t)
	form := openForm()
	form.Set(fieldConfirm, confirmYes)
	text, fields, code := askPool(t, s, openedPool, form)
	if code != http.StatusOK || fields.Get(fieldConfirm) != confirmYes || len(fields[fieldSeen]) == 0 || len(s.kube.writes) != 0 {
		t.Errorf("%d, %d writes, form %v\n%s", code, len(s.kube.writes), fields, text)
	}
}

// TestOpeningAsksAgain: what the administrator decided on is read again at the
// button. When it is another one, he is asked again; when the settings
// themselves were changed, the save is refused as every other.
func TestOpeningAsksAgain(t *testing.T) {
	t.Parallel()
	settings := func(change func(*v1alpha1.GPUPoolSpec)) func(testServer) {
		return func(s testServer) {
			change(&s.kube.gpuPools[0].Spec)
			s.kube.gpuPools[0].Generation, s.kube.gpuPools[0].ResourceVersion = 2, "8"
		}
	}
	for _, tc := range []struct {
		name   string
		change func(testServer)
		says   string // "": the save is refused
	}{
		{name: "another team has access", change: func(s testServer) { s.kube.gpuTeams = append(s.kube.gpuTeams, grantedTo("team-b")) },
			says: "Changed: Teams with access: team-a (no limit), team-b (no limit)."},
		{name: "the team lost it", change: func(s testServer) { s.kube.gpuTeams = nil }, says: "Changed: " + staysClosed + " No team has access."},
		{name: "the limit of the team", change: func(s testServer) { s.kube.gpuTeams[0].Spec.Pools[0].Quota = quantity("20Gi") }, says: "Changed: Teams with access: team-a (limit 20 GB)."},
		{name: "another price came into force", change: func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing[0].CostPerGBHour = "3" }, says: "Changed: Price now: 3 "},
		{name: "the price is gone", change: func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing = nil }, says: "Changed: " + staysClosed + " " + noPriceText},
		{name: "the cards are not accepted any more", change: func(s testServer) {
			s.kube.poolClasses["pool-a"] = poolClass("pool-a", metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes.")
		}, says: "Changed: " + staysClosed + " Its cards are not accepted yet."},
		{name: "the level of the namespace", change: func(s testServer) { delete(s.kube.namespaces["team-a"].Labels, teams.DefaultLevelKey) }, says: "Changed: " + noTeamHas},
		{name: "made again under the name", change: func(s testServer) { s.kube.gpuPools[0].UID = "another" }, says: changedSinceMark},
		// The status alone: the version of the settings stays.
		{name: "a lower price by the API server's clock", change: func(s testServer) {
			gp := &s.kube.gpuPools[0]
			lower := gp.Status.AppliedPricing[0]
			lower.CostPerGBHour = "0.5"
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: []v1alpha1.AppliedPriceWeight{lower}}
		}, says: "Changed: Price now: 0.5 cost units per GB-hour."},
		{name: "the currency of the price", change: func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing[0].Currency = "EUR" }, says: "Changed: Price now: 1 EUR per GB-hour."},
		{name: "the currency not known any more", change: func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing[0].CurrencyUnread = true }, says: "Changed: Price now: none."},
		{name: "default", change: settings(func(sp *v1alpha1.GPUPoolSpec) { sp.Default = new(true) })},
		{name: "quota", change: settings(func(sp *v1alpha1.GPUPoolSpec) { sp.TeamQuota = quantity("20Gi") })},
		{name: "level", change: settings(func(sp *v1alpha1.GPUPoolSpec) { sp.Level = "gold" })},
		{name: "planned price", change: settings(func(sp *v1alpha1.GPUPoolSpec) {
			sp.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)), CostPerGBHour: "9"}}
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := closedPoolSite(t)
			_, seen, code := askPool(t, s, openedPool, openForm())
			if code != http.StatusOK {
				t.Fatalf("not asked: %d", code)
			}
			tc.change(s)
			text, again, code := askPool(t, s, openedPool, seen)
			if len(s.kube.writes) != 0 {
				t.Fatalf("written, without a new look\n%s", text)
			}
			if tc.says == "" {
				if code != http.StatusConflict {
					t.Errorf("%d, want a refusal\n%s", code, text)
				}
				return
			}
			if code != http.StatusOK || !strings.Contains(text, changedSinceMark) || !strings.Contains(text, tc.says) {
				t.Fatalf("%d, lacks %q\n%s", code, tc.says, text)
			}
			if _, _, code := askPool(t, s, openedPool, again); code != http.StatusSeeOther {
				t.Errorf("confirmed again: %d", code)
			}
		})
	}
}

// TestOpeningNotToBeRead: a pool is not opened on facts that cannot be read.
func TestOpeningNotToBeRead(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"*v1alpha1.GPUPoolClass", "levels"} {
		s := closedPoolSite(t)
		if what == "levels" {
			s.kube.params.Data[teams.ParamLevels] = "gold,,gold"
		}
		s.srv.kube = &unreadKube{s.kube, what}
		if text, _, code := askPool(t, s, openedPool, openForm()); code != http.StatusServiceUnavailable || len(s.kube.writes) != 0 {
			t.Errorf("%s: %d, %d writes\n%s", what, code, len(s.kube.writes), text)
		}
	}
}

// preparing makes the cards of pool-a not accepted yet, as for minutes after its
// creation: a reason to be closed that passes by itself.
func preparing(s testServer) {
	s.kube.poolClasses["pool-a"] = poolClass("pool-a", metav1.ConditionFalse, pools.ReasonPoolPreparing, "Five minutes.")
}

// TestPoolSaveThatClosesAPool: when who may use a managed pool, or its mode, is
// changed so that it closes, or stays closed for one more reason, the
// confirmation says so.
func TestPoolSaveThatClosesAPool(t *testing.T) {
	t.Parallel()
	noTeam := func(s testServer) { s.kube.gpuTeams = nil }
	byCard := func(s testServer) {
		p := &s.kube.gpuPools[0]
		p.Spec.Mode = v1alpha1.PoolModeWholeCard
		p.Status.AppliedPricing[0].CostPerGBHour, p.Status.AppliedPricing[0].CostPerCardHour = "", "5"
	}
	forAll := func(s testServer) { s.kube.gpuPools[0].Spec.Default = new(true) }
	everyTeam := func(s testServer) { noTeam(s); forAll(s) }
	for _, tc := range []struct {
		name   string
		change func(testServer)
		form   []string
		says   string // "": the pool does not close by it
	}{
		{"no longer for every team", everyTeam, []string{formServiceLevel, "pool:grant"}, "Pool SIM-A 80 GB closes: No team has access. What runs goes on."},
		{"no longer at a level", func(s testServer) { noTeam(s); s.kube.gpuPools[0].Spec.Level = "gold" }, []string{formServiceLevel, "pool:grant"}, "Pool SIM-A 80 GB closes: No team has access."},
		{"to a mode without a price", byCard, []string{formMode, "Sliced"}, "Pool SIM-A 80 GB closes: " + noPriceText + " What runs goes on."},
		{"a team keeps it", forAll, []string{formServiceLevel, "pool:grant"}, ""},
		{"a team keeps it, without a price", func(s testServer) { forAll(s); s.kube.gpuPools[0].Status.AppliedPricing = nil }, []string{formServiceLevel, "pool:grant"}, ""},
		{"a team keeps it, its cards being prepared", func(s testServer) { forAll(s); preparing(s) }, []string{formServiceLevel, "pool:grant"}, ""},
		{"no longer for every team, its cards being prepared", func(s testServer) { everyTeam(s); preparing(s) }, []string{formServiceLevel, "pool:grant"}, "Pool GPU pool 1 stays closed: No team has access. What runs goes on."},
		{"to a mode without a price, its cards being prepared", func(s testServer) { byCard(s); preparing(s) }, []string{formMode, "Sliced"}, "Pool GPU pool 1 stays closed: " + noPriceText + " What runs goes on."},
		{"no longer for every team, without a price", func(s testServer) { everyTeam(s); s.kube.gpuPools[0].Status.AppliedPricing = nil }, []string{formServiceLevel, "pool:grant"}, "Pool SIM-A 80 GB stays closed: No team has access. What runs goes on."},
		{"to a mode without a price, being removed", func(s testServer) {
			byCard(s)
			s.kube.poolClasses["pool-a"].DeletionTimestamp = new(metav1.Now())
		}, []string{formMode, "Sliced"}, ""},
		{"switched off as well", everyTeam, []string{formServiceLevel, "pool:grant", formEnabled, ""}, ""},
		{"made by hand", func(s testServer) { everyTeam(s); s.srv.cfg.ManagedPools = nil }, []string{formServiceLevel, "pool:grant"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := closedPoolSite(t)
			s.kube.gpuPools[0].Spec.Enabled = new(true)
			tc.change(s)
			rec := s.adminPost(t, openedPool, "root", openForm(tc.form...), true)
			body := mainContent(rec.Body.String())
			if text := textOf(body); tc.says != "" && (rec.Code != http.StatusOK || !strings.Contains(text, tc.says)) || tc.says == "" && (strings.Contains(text, " closes: ") || strings.Contains(text, " stays closed: ")) {
				t.Fatalf("%d, want %q\n%s", rec.Code, tc.says, text)
			}
			if rec.Code == http.StatusSeeOther {
				return
			}
			if text := textOf(body); strings.Contains(text, "Open pool") || strings.Contains(text, "Open the pool") {
				t.Errorf("asked as an opening\n%s", text)
			}
			if tc.says != "" { // confirm=yes alone closes nothing
				form := openForm(tc.form...)
				form.Set(fieldConfirm, confirmYes)
				if text, fields, code := askPool(t, s, openedPool, form); code != http.StatusOK || len(s.kube.writes) != 0 || len(fields[fieldSeen]) == 0 {
					t.Fatalf("confirm=yes alone: %d, %d writes, form %v\n%s", code, len(s.kube.writes), fields, text)
				}
			}
			if rec := s.adminPost(t, openedPool, "root", hiddenFields(body), true); rec.Code != http.StatusSeeOther {
				t.Errorf("confirmed: %d\n%s", rec.Code, textOf(mainContent(rec.Body.String())))
			}
		})
	}

	t.Run("not to be read", func(t *testing.T) {
		t.Parallel()
		s := closedPoolSite(t)
		s.kube.gpuPools[0].Spec.Enabled = new(true)
		everyTeam(s)
		s.srv.kube = &unreadKube{s.kube, "*v1alpha1.GPUPoolClass"}
		form := openForm(formServiceLevel, "pool:grant")
		form.Set(fieldConfirm, confirmYes)
		text, fields, code := askPool(t, s, openedPool, form)
		if code != http.StatusOK || !strings.Contains(text, "Whether pool SIM-A 80 GB opens or closes by this cannot be read now.") {
			t.Errorf("%d, hidden\n%s", code, text)
		}
		if len(s.kube.writes) != 0 || len(fields[fieldSeen]) == 0 {
			t.Errorf("confirm=yes alone: %d writes, form %v", len(s.kube.writes), fields)
		}
	})
}

// TestPoolSaveThatOpensAPool: a pool that is switched on but closed is opened by
// a change of who may use it, or of its mode, too, at once or as soon as the
// rest is there. That is asked as the switch.
func TestPoolSaveThatOpensAPool(t *testing.T) {
	t.Parallel()
	noTeam := func(s testServer) { s.kube.gpuTeams = nil }
	noPrice := func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing = nil }
	cardPriceOnly := func(s testServer) {
		p := &s.kube.gpuPools[0].Status.AppliedPricing[0]
		p.CostPerGBHour, p.CostPerCardHour = "", "5"
	}
	for _, tc := range []struct {
		name   string
		change func(testServer)
		form   []string
		says   []string // nil: the save opens nothing, and is not asked
	}{
		{"to every team", noTeam, []string{formServiceLevel, "pool:default"},
			[]string{"Users will see: Training, 8 x 20 GB", "Teams with access: team-a (no limit), team-b (no limit), team-c (no limit).", "Price now: 1 "}},
		{"to a mode with a price", cardPriceOnly, []string{formMode, "WholeCard"},
			[]string{"Users will see: Training, 2 whole cards on SIM-A 80 GB.", "Teams with access: team-a (no limit).", "Price now: 5 "}},
		{"to every team, its cards being prepared", func(s testServer) { noTeam(s); preparing(s) }, []string{formServiceLevel, "pool:default"},
			[]string{"Teams with access: team-a (no limit), team-b (no limit), team-c (no limit).", staysClosed + " Its cards are not accepted yet. " + opensLater}},
		{"to a mode with a price, its cards being prepared", func(s testServer) { cardPriceOnly(s); preparing(s) }, []string{formMode, "WholeCard"},
			[]string{"Price now: 5 ", staysClosed + " Its cards are not accepted yet. " + opensLater}},
		{"to every team, without a price", func(s testServer) { noTeam(s); s.kube.gpuPools[0].Status.AppliedPricing = nil },
			[]string{formServiceLevel, "pool:default"}, []string{staysClosed + " " + noPriceText + " " + opensLater}},
		{"to every team, being removed", func(s testServer) {
			noTeam(s)
			s.kube.poolClasses["pool-a"].DeletionTimestamp = new(metav1.Now())
		}, []string{formServiceLevel, "pool:default"}, nil},
		{"open already", func(testServer) {}, []string{formServiceLevel, "pool:default"}, nil},
		// The same reason before and after: the save takes none away.
		{"to every team, a team had access, without a price", noPrice, []string{formServiceLevel, "pool:default"}, nil},
		{"to every team, a team had access, its cards being prepared", preparing, []string{formServiceLevel, "pool:default"}, nil},
		{"made by hand", func(s testServer) { noTeam(s); s.srv.cfg.ManagedPools = nil }, []string{formServiceLevel, "pool:default"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := closedPoolSite(t)
			s.kube.gpuPools[0].Spec.Enabled = new(true)
			tc.change(s)
			form := openForm(tc.form...)
			if tc.says == nil {
				if text, _, code := askPool(t, s, openedPool, form); code != http.StatusSeeOther {
					t.Errorf("asked: %d\n%s", code, text)
				}
				return
			}
			form.Set(fieldConfirm, confirmYes)
			text, fields, code := askPool(t, s, openedPool, form)
			if code != http.StatusOK || len(s.kube.writes) != 0 || len(fields[fieldSeen]) == 0 {
				t.Fatalf("%d, %d writes, form %v\n%s", code, len(s.kube.writes), fields, text)
			}
			state := opensAtOnce
			if strings.HasPrefix(tc.says[len(tc.says)-1], staysClosed) {
				state = opensLater
			}
			for _, want := range append(tc.says, "Open pool Training?", state) {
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

// TestModeWithoutAPriceOpensNothing: a change of the mode is asked, and not as an
// opening when the pool stays closed for the same reason.
func TestModeWithoutAPriceOpensNothing(t *testing.T) {
	t.Parallel()
	s := closedPoolSite(t)
	s.kube.gpuPools[0].Spec.Enabled = new(true)
	s.kube.gpuPools[0].Status.AppliedPricing = nil
	if text, _, code := askPool(t, s, openedPool, openForm(formMode, "WholeCard")); code != http.StatusOK || strings.Contains(text, "Open") || !strings.Contains(text, "must ask for whole cards") {
		t.Errorf("%d\n%s", code, text)
	}
}

// TestHandMadePoolOpensAsBefore: a pool made by hand is switched on without a
// question.
func TestHandMadePoolOpensAsBefore(t *testing.T) {
	t.Parallel()
	for name, s := range map[string]testServer{"Kustomize": newWriteServer(t), "beside managed pools": closedPoolSite(t)} {
		for i := range s.kube.gpuPools {
			s.kube.gpuPools[i].Spec.Enabled = new(false)
		}
		if _, _, code := askPool(t, s, "/admin/pools/pool-b", unconfirmed(poolSave("7", formEnabled, "on"))); code != http.StatusSeeOther || !s.kube.pool("pool-b").Spec.SwitchedOn(false) {
			t.Errorf("%s: %d, not switched on at once", name, code)
		}
	}
}

// TestDisplayNameFilledInNotStored: the form of a managed pool without a name
// proposes the card model in short. Only a save stores it.
func TestDisplayNameFilledInNotStored(t *testing.T) {
	t.Parallel()
	s := closedPoolSite(t)
	field := func(pool string) string {
		t.Helper()
		body := s.do("GET", "/admin/pools", "root").Body.String()
		_, rest, ok := strings.Cut(body, `id="displayName-`+pool+`" name="displayName" value="`)
		if !ok {
			t.Fatalf("no name field of %s", pool)
		}
		value, _, _ := strings.Cut(rest, `"`)
		return value
	}
	if got := field("pool-a"); got != "Training" {
		t.Errorf("the name given is %q in the form", got)
	}
	s.kube.gpuPools[0].Spec.DisplayName = ""
	if got := field("pool-a"); got != "SIM-A 80 GB" {
		t.Errorf("filled in %q, with plain spaces: want SIM-A 80 GB", got)
	}
	if got := field("pool-b"); got != "" {
		t.Errorf("filled in %q for a pool made by hand", got)
	}
	if len(s.kube.writes) != 0 || s.kube.pool("pool-a").Spec.DisplayName != "" {
		t.Error("a look at the page stored the name")
	}
	text, fields, _ := askPool(t, s, openedPool, openForm(formDisplayName, field("pool-a")))
	if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther || s.kube.pool("pool-a").Spec.DisplayName != "SIM-A 80 GB" {
		t.Errorf("%d, stored %q\n%s", code, s.kube.pool("pool-a").Spec.DisplayName, text)
	}
	delete(s.invr.classes, "pool-a")
	s.kube.gpuPools[0].Spec.DisplayName = ""
	s.clk.Advance(time.Hour)
	if got := field("pool-a"); got != "" {
		t.Errorf("filled in %q without a card model", got)
	}
}
