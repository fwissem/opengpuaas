package portal

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The probes of confirm_rule_test.go show that a route asks first for one
// reducing form. A route can reduce in several ways, so this file holds each
// way to the rule: every variant below takes something away, and the handler
// must show the confirmation and write nothing without confirm=yes. The
// "reduces nothing" variants beside them keep the question from being asked
// when nothing is lost.

// variant is one form posted without the confirmation: written tells that
// the handler wrote anyway.
type variant struct {
	name string
	post func(t *testing.T) (rec *httptest.ResponseRecorder, written bool)
}

func lifetimeLimitOf(s string) func(*v1alpha1.GPUPoolSpec) {
	return func(sp *v1alpha1.GPUPoolSpec) {
		q := resource.MustParse(s)
		sp.LifetimeLimit = &q
	}
}

// poolVariant posts form to the Pools page after setup changed pool-a (and
// the inventory, for what teams hold).
func poolVariant(name string, setup func(s testServer), spec func(*v1alpha1.GPUPoolSpec), kv ...string) variant {
	return variant{name, func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := newWriteServer(t)
		if spec != nil {
			spec(&s.kube.gpuPools[0].Spec)
		}
		if setup != nil {
			setup(s)
		}
		rec := s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(poolSave("7", kv...)), true)
		return rec, len(s.kube.writes) != 0
	}}
}

// teamVariant posts form to path after team-a's entry for pool-a was set.
func teamVariant(name, path string, setup func(s testServer), pool v1alpha1.TeamPool, kv ...string) variant {
	return variant{name, func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := teamAServer(t, func(sp *v1alpha1.GPUTeamSpec) { sp.Pools = []v1alpha1.TeamPool{pool} })
		if setup != nil {
			setup(s)
		}
		rec := s.adminPost(t, path, "root", unconfirmed(teamSave("3", kv...)), true)
		return rec, len(s.kube.writes) != 0
	}}
}

func holdLifetime(memory string) func(s testServer) {
	return func(s testServer) { activeLifetime(s, "team-a", "forever", memory) }
}

func quantity(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

// checkAsks fails unless each variant answers with the confirmation page and
// has written nothing.
func checkAsks(t *testing.T, variants []variant) {
	t.Helper()
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()
			rec, written := v.post(t)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="confirm" value="yes"`) || written {
				t.Errorf("unconfirmed: %d (want 200 with the confirmation), written %v:\n%s", rec.Code, written, textOf(mainContent(rec.Body.String())))
			}
		})
	}
}

// checkGoesThrough fails unless each variant is written at once (303).
func checkGoesThrough(t *testing.T, variants []variant) {
	t.Helper()
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()
			rec, written := v.post(t)
			if rec.Code != http.StatusSeeOther || !written {
				t.Errorf("unconfirmed: %d (want 303), written %v:\n%s", rec.Code, written, textOf(mainContent(rec.Body.String())))
			}
		})
	}
}

// TestLifetimeLimitReductionsAreConfirmed (re-check M1): a lifetime limit
// that is absent means 0, so clearing it, removing a team's own limit when
// the pool has none, or "Use the pool defaults" takes the limit below what
// the team holds in active Lifetime reservations (40Gi here).
func TestLifetimeLimitReductionsAreConfirmed(t *testing.T) {
	t.Parallel()
	checkAsks(t, []variant{
		poolVariant("pool limit cleared", holdLifetime("40Gi"), lifetimeLimitOf("100Gi"), "enabled", "on", "default", "on", "lifetimeLimit", ""),
		poolVariant("pool limit typed 0", holdLifetime("40Gi"), lifetimeLimitOf("100Gi"), "enabled", "on", "default", "on", "lifetimeLimit", "0"),
		teamVariant("team limit cleared, pool has none", "/admin/teams/team-a/pools/pool-a", holdLifetime("40Gi"),
			v1alpha1.TeamPool{Pool: "pool-a", LifetimeLimit: quantity("100Gi")}, "access", "on", "lifetimeLimit", ""),
		teamVariant("team limit reset to the pool defaults, pool has none", "/admin/teams/team-a/pools/pool-a/reset", holdLifetime("40Gi"),
			v1alpha1.TeamPool{Pool: "pool-a", LifetimeLimit: quantity("100Gi")}),
	})
}

// TestPriceRemovalIsAskedFirst: a planned price is removed after a question
// only, whatever kind of pool has it; a price added reduces nothing.
func TestPriceRemovalIsAskedFirst(t *testing.T) {
	t.Parallel()
	planned := func(sp *v1alpha1.GPUPoolSpec) {
		sp.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(time.Date(2099, 1, 2, 0, 0, 0, 0, time.UTC)), CostPerGBHour: "2"}}
	}
	checkAsks(t, []variant{poolVariant("planned price removed", nil, planned, "action", "remove-price", "removePriceFrom", "2099-01-02T00:00:00Z")})
	checkGoesThrough(t, []variant{poolVariant("price added", nil, planned, "action", "add-price", "priceFrom", "2099-01-03", "costPerGBHour", "2")})
}

// TestLifetimeLimitRaisesFromZeroAreNotConfirmed (re-check L1): raising a
// limit from the absent 0 is no reduction, whatever is held.
func TestLifetimeLimitRaisesFromZeroAreNotConfirmed(t *testing.T) {
	t.Parallel()
	checkGoesThrough(t, []variant{
		poolVariant("pool limit set", holdLifetime("20Gi"), nil, "enabled", "on", "default", "on", "lifetimeLimit", "10"),
		teamVariant("team limit set, pool has none", "/admin/teams/team-a/pools/pool-a", holdLifetime("20Gi"),
			v1alpha1.TeamPool{Pool: "pool-a"}, "access", "on", "lifetimeLimit", "10"),
	})
}

// TestLifetimeLimitConfirmationSaysZero: the confirmation of a cleared limit
// says it becomes 0, not "no limit".
func TestLifetimeLimitConfirmationSaysZero(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	lifetimeLimitOf("100Gi")(&s.kube.gpuPools[0].Spec)
	holdLifetime("40Gi")(s)
	body := s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed(poolSave("7", "enabled", "on", "default", "on", "lifetimeLimit", "")), true).Body.String()
	if text := textOf(mainContent(body)); !strings.Contains(text, "lifetime limit per team in pool") || !strings.Contains(text, "to 0 GB") || strings.Contains(text, "no limit") {
		t.Errorf("the words of a cleared lifetime limit:\n%s", text)
	}
}

// TestPoolAccessNarrowingIsConfirmed (re-check M2): a pool that opened at a
// level and is changed to grant only, or to a higher level, loses the teams
// without a grant, as a pool that stops being the default does.
func TestPoolAccessNarrowingIsConfirmed(t *testing.T) {
	t.Parallel()
	atLevel := func(sp *v1alpha1.GPUPoolSpec) { sp.Default, sp.Level = new(false), "default" }
	grantOnly := func(sp *v1alpha1.GPUPoolSpec) { sp.Default, sp.Level = new(false), "" }
	checkAsks(t, []variant{
		poolVariant("level to grant only", nil, atLevel, "enabled", "on", "serviceLevel", serviceGrant),
		poolVariant("level to a higher level", nil, atLevel, "enabled", "on", "serviceLevel", "level:gold"),
	})
	checkGoesThrough(t, []variant{
		poolVariant("grant only to a level", nil, grantOnly, "enabled", "on", "serviceLevel", "level:gold"),
		poolVariant("a level to a lower one", nil, func(sp *v1alpha1.GPUPoolSpec) { sp.Default, sp.Level = new(false), "gold" }, "enabled", "on", "serviceLevel", "level:default"),
		poolVariant("level to the default pool", nil, atLevel, "enabled", "on", "serviceLevel", serviceDefault),
	})
}

// TestNamespaceLevelLoweringIsConfirmed (re-check M3): a namespace whose
// level is lowered while it holds reservations leaves them without pool
// access; with none held, or raised, the save goes through.
func TestNamespaceLevelLoweringIsConfirmed(t *testing.T) {
	t.Parallel()
	post := func(held bool, to string) func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		return func(t *testing.T) (*httptest.ResponseRecorder, bool) {
			s, p := newLabelServer(t)
			s.kube.mu.Lock()
			s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "gold"
			s.kube.mu.Unlock()
			if held {
				s.kube.put(reservedAssignment("team-b", "held", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
			}
			rec := s.adminPost(t, "/admin/namespaces/team-b", "root", labelForm("1", formLevel, to), true)
			return rec, len(p.made()) != 0
		}
	}
	checkAsks(t, []variant{{"gold to default with a reservation", post(true, "default")}})
	checkGoesThrough(t, []variant{{"gold to default, nothing held", post(false, "default")}})
}

// TestRenewShorteningIsConfirmed (re-check M4): a renewal to a shorter
// duration ends the reservation earlier (at once when the time already run
// is longer), on the Admin view and on the user's kept route; a longer one
// goes through.
func TestRenewShorteningIsConfirmed(t *testing.T) {
	t.Parallel()
	checkAsks(t, []variant{
		{"admin, shorter than the time run", renewPost(routeAdminRenew, "root", "1h")},
		{"admin, shorter, still ahead", renewPost(routeAdminRenew, "root", "12h")},
		{"user, shorter than the time run", renewPost(routeRenew, "alice", "1h")},
		{"user, shorter, still ahead", renewPost(routeRenew, "alice", "12h")},
	})
	checkGoesThrough(t, []variant{
		{"admin, longer", renewPost(routeAdminRenew, "root", "48h")},
		{"user, longer", renewPost(routeRenew, "alice", "48h")},
	})
}

// renewPost posts the renewal of team-b/busy (24h in total, 5h run) to the
// route as user, without the confirmation; written tells that the duration
// changed.
func renewPost(route, user, duration string) func(t *testing.T) (*httptest.ResponseRecorder, bool) {
	return func(t *testing.T) (*httptest.ResponseRecorder, bool) {
		s := newAdminServer(t)
		now := s.clk.Now()
		s.kube.put(reservedAssignment("team-b", "busy", now.Add(-5*time.Hour), now.Add(19*time.Hour)))
		path := strings.NewReplacer("{namespace}", "team-b", "{name}", "busy").Replace(route)
		form := unconfirmed(renewForm(s.kube.get("team-b", "busy"), duration))
		var rec *httptest.ResponseRecorder
		if user == "root" {
			rec = s.adminPost(t, path, user, form, true)
		} else {
			rec = s.postForm(t, path, user, form, true)
		}
		return rec, s.kube.get("team-b", "busy").Spec.Duration.Duration != 24*time.Hour
	}
}

// TestShorteningConfirmationFromReserved (decision 85): durations counted
// from the first reservation, a request that waited 2h: the page states the
// end the controller sets, status.reservedAt + the new duration, not the
// creation's.
func TestShorteningConfirmationFromReserved(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "waited", now.Add(-5*time.Hour), now.Add(19*time.Hour)) // 24h
	reservedAt := metav1.NewTime(now.Add(-3 * time.Hour))
	expires := metav1.NewTime(reservedAt.Add(24 * time.Hour))
	ga.Status.ReservedAt, ga.Status.ExpiresAt = &reservedAt, &expires
	s.kube.put(ga)
	body := s.adminPost(t, "/admin/assignments/team-b/waited/renew", "root", unconfirmed(renewForm(s.kube.get("team-b", "waited"), "12h")), true).Body.String()
	for _, want := range []time.Time{now.Add(9 * time.Hour), now.Add(21 * time.Hour)} {
		if !strings.Contains(body, want.UTC().Format(timeFormat)) {
			t.Errorf("the confirmation lacks %s (from the first reservation)", want.UTC().Format(timeFormat))
		}
	}
	if from := now.Add(7 * time.Hour).UTC().Format(timeFormat); strings.Contains(body, from) {
		t.Errorf("the confirmation states %s, the end counted from the creation", from)
	}
}

// TestRenewShorteningConfirmationSaysWhatEnds: the page says the reservation
// ends now when the new duration is shorter than the time run, and whether
// it can be undone.
func TestRenewShorteningConfirmationSaysWhatEnds(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-5*time.Hour), now.Add(19*time.Hour)))
	rec := s.adminPost(t, "/admin/assignments/team-b/busy/renew", "root", unconfirmed(renewForm(s.kube.get("team-b", "busy"), "1h")), true)
	text := textOf(mainContent(rec.Body.String()))
	for _, want := range []string{"Shorten reservation team-b/busy?", "ends now", "set a longer duration", `value="1h"`,
		// Decision 65: the pods may stop before the grace is over.
		"its pods are stopped on the date the reservation then shows"} {
		if !strings.Contains(text+rec.Body.String(), want) {
			t.Errorf("the confirmation lacks %q:\n%s", want, text)
		}
	}
}

// TestShorteningConfirmationTimesAreLocalised (F4): the end the confirmation
// names is a <time>, which portal.js writes in the reader's zone with its
// label, like the same instant on the card; without script the UTC text stays.
func TestShorteningConfirmationTimesAreLocalised(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-5*time.Hour), now.Add(19*time.Hour)))
	rec := s.adminPost(t, "/admin/assignments/team-b/busy/renew", "root", unconfirmed(renewForm(s.kube.get("team-b", "busy"), "12h")), true)
	body := rec.Body.String()
	for _, end := range []time.Time{now.Add(7 * time.Hour), now.Add(19 * time.Hour)} {
		if want := "ends " + string(localTime(end)); !strings.Contains(body, want) && !strings.Contains(body, string(localTime(end))) {
			t.Errorf("the confirmation lacks the end %s as a <time>:\n%s", want, textOf(mainContent(body)))
		}
	}
}

// firstRequest sends what a browser sends first, checks that nothing is written
// and returns the page and the form of its button.
func firstRequest(t *testing.T, s testServer, path string, form url.Values) (text string, fields url.Values) {
	t.Helper()
	text, fields, code := askPool(t, s, path, unconfirmed(form))
	if code != http.StatusOK || fields.Get(fieldConfirm) != confirmYes || len(s.kube.writes) != 0 {
		t.Fatalf("%d, %d writes at the first request\n%s", code, len(s.kube.writes), text)
	}
	return text, fields
}

// TestModeChangeIsAskedFirst: a change of the mode refuses the requests that wait
// for the other shape, so it is asked, for a pool of either kind and both ways. A
// pool made by hand does not close when a planned price gives slices none, so the
// day from which they have none is said.
func TestModeChangeIsAskedFirst(t *testing.T) {
	t.Parallel()
	toCards := []string{"New requests in pool SIM-A 80 GB must ask for whole cards. A request that waits for a slice fails, unless the mode is changed back. What runs goes on."}
	toSlices := []string{"New requests in pool SIM-A 80 GB must ask for a slice. A request that waits for whole cards fails, unless the mode is changed back. What runs goes on."}
	for _, managed := range []bool{true, false} {
		for _, tc := range []struct {
			name  string
			from  v1alpha1.PoolMode
			to    string
			plans func(s testServer)
			says  func(s testServer) []string // of a pool made by hand, beside the line of the mode
		}{
			{name: "to whole cards", from: v1alpha1.PoolModeSliced, to: "WholeCard"},
			{name: "to slices", from: v1alpha1.PoolModeWholeCard, to: "Sliced"},
			{name: "to whole cards, a price by the card planned", from: v1alpha1.PoolModeSliced, to: "WholeCard",
				plans: func(s testServer) { plan(s, midnight(s, 1), "", "5", true) }},
			{name: "to slices, a price by the card planned", from: v1alpha1.PoolModeWholeCard, to: "Sliced",
				plans: func(s testServer) { plan(s, midnight(s, 1), "", "5", false) },
				says: func(s testServer) []string {
					return []string{"Slices in pool SIM-A 80 GB have no price from " + dayText(midnight(s, 1)) + " on: their hours are not billed."}
				}},
			{name: "to slices, a price by the card for two days", from: v1alpha1.PoolModeWholeCard, to: "Sliced",
				plans: func(s testServer) {
					plan(s, midnight(s, 1), "", "5", true)
					plan(s, midnight(s, 3), "0", "", false)
				},
				says: func(s testServer) []string {
					return []string{"Slices in pool SIM-A 80 GB have no price from " + dayText(midnight(s, 1)) + " until " + dayText(midnight(s, 3)) + ": their hours are not billed."}
				}},
			{name: "to slices, two prices by the card one after the other", from: v1alpha1.PoolModeWholeCard, to: "Sliced",
				plans: func(s testServer) {
					plan(s, midnight(s, 1), "", "5", true)
					plan(s, midnight(s, 2), "", "6", true)
					plan(s, midnight(s, 3), "0", "", false)
				},
				says: func(s testServer) []string {
					return []string{"Slices in pool SIM-A 80 GB have no price from " + dayText(midnight(s, 1)) + " until " + dayText(midnight(s, 3)) + ": their hours are not billed."}
				}},
			{name: "to slices, a price by the card in force", from: v1alpha1.PoolModeWholeCard, to: "Sliced",
				plans: func(s testServer) {
					gp := &s.kube.gpuPools[0]
					gp.Spec.Pricing, gp.Status.AppliedPricing = nil, nil
					plan(s, s.clk.Now().Add(-time.Hour), "", "5", true)
				},
				says: func(testServer) []string {
					return []string{"Slices in pool SIM-A 80 GB have no price from now on: their hours are not billed."}
				}},
		} {
			t.Run(tc.name+map[bool]string{true: ", managed", false: ", made by hand"}[managed], func(t *testing.T) {
				t.Parallel()
				s := scheduleSite(t, tc.from)
				if !managed {
					s.srv.cfg.ManagedPools = nil
				}
				if tc.plans != nil {
					tc.plans(s)
				}
				text, fields := firstRequest(t, s, openedPool, openForm(formMode, tc.to))
				want := toCards
				if tc.to == "Sliced" {
					want = toSlices
				}
				if tc.says != nil && !managed {
					says := tc.says(s)
					want = append(slices.Clone(want), says...)
					if n := strings.Count(text, "Slices in pool"); n != len(says) {
						t.Errorf("%d lines of days without a price, want %d", n, len(says))
					}
					if len(fields[fieldSeen]) == 0 {
						t.Error("the days are not held to the button")
					}
				} else if strings.Contains(text, "Slices in pool") {
					t.Error("says days of a price that nothing changes")
				}
				for _, w := range want {
					if !strings.Contains(text, w) {
						t.Errorf("lacks %q", w)
					}
				}
				if strings.Contains(text, "Open") {
					t.Error("asked as an opening")
				}
				if t.Failed() {
					t.Log(text)
				}
				if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther || len(s.kube.writes) != 1 {
					t.Errorf("confirmed: %d, %d writes", code, len(s.kube.writes))
				}
			})
		}
	}
}

// TestPriceThatEndsLevelPricesIsAsked: the page gives a price no factors, so the
// levels that pay another price before it pay the same as all from its day on.
// That is money, for some the double: it is asked, for a pool of either kind. A
// price that ends none is written at once.
func TestPriceThatEndsLevelPricesIsAsked(t *testing.T) {
	t.Parallel()
	const formSays = "A price added here is the same for every service level."
	half := []v1alpha1.LevelFactor{{Level: "gold", Factor: "0.5"}, {Level: "premium", Factor: "2"}, {Level: "default", Factor: "1.0"}, {Level: "gone", Factor: "3"}}
	inForce := func(s testServer) {
		gp := &s.kube.gpuPools[0]
		gp.Spec.Pricing[0].LevelFactors, gp.Status.AppliedPricing[0].LevelFactors = half, half
	}
	for _, managed := range []bool{true, false} {
		for _, tc := range []struct {
			name   string
			site   func(s testServer)
			levels string // that end; "": not asked
			says   string
			form   bool // the form says it: a price in force or planned has them
		}{
			{"none", func(testServer) {}, "", "", false},
			{"in force", inForce, "gold, premium", "Price without it on that day: 1 cost units per GB-hour. Some service levels pay another price: ", true},
			{"in force, a later one without comes first", func(s testServer) { inForce(s); plan(s, midnight(s, 1), "3", "", true) }, "", "", true},
			{"planned before it", func(s testServer) {
				plan(s, midnight(s, 1), "3", "", false)
				s.kube.gpuPools[0].Spec.Pricing[1].LevelFactors = half
			}, "gold, premium", "Price without it on that day: 3 cost units per GB-hour.", true},
			{"planned after it", func(s testServer) {
				plan(s, midnight(s, 5), "3", "", true)
				s.kube.gpuPools[0].Spec.Pricing[1].LevelFactors = half
			}, "", "", true},
			{"past", func(s testServer) { inForce(s); plan(s, s.clk.Now().Add(-time.Minute), "3", "", true) }, "", "", false},
			{"of levels that the site does not have", func(s testServer) {
				inForce(s)
				s.kube.params.Data[teams.ParamLevels] = "silver"
			}, "", "", true},
			{"the levels cannot be read", func(s testServer) {
				inForce(s)
				s.kube.params.Data[teams.ParamLevels] = "gold,,gold"
			}, "gold, gone, premium", "the levels cannot be read now", true},
			{"by the API server's clock only", func(s testServer) {
				gp := &s.kube.gpuPools[0]
				by := gp.Status.AppliedPricing[0]
				by.LevelFactors = half
				gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: []v1alpha1.AppliedPriceWeight{by}}
			}, "gold, premium", "Two clocks differed", false},
			{"one that waits for its currency has them", func(s testServer) {
				plan(s, s.clk.Now().Add(-time.Minute), "3", "", true)
				gp := &s.kube.gpuPools[0]
				gp.Spec.Pricing[1].LevelFactors, gp.Status.AppliedPricing[1].LevelFactors = half, half
				gp.Status.AppliedPricing[1].CurrencyUnread = true
				s.kube.params.Data[billing.ParamCurrency] = "?"
			}, "gold, premium", "Price without it on that day: 1 cost units per GB-hour. A newer price, 3 per GB-hour", true},
			{"the newer one waits for its currency", func(s testServer) {
				inForce(s)
				plan(s, s.clk.Now().Add(-time.Minute), "3", "", true)
				s.kube.gpuPools[0].Status.AppliedPricing[1].CurrencyUnread = true
				s.kube.params.Data[billing.ParamCurrency] = "?" // so it goes on waiting
			}, "gold, premium", "Price without it on that day: 1 cost units per GB-hour. Some service levels pay another price: gold 0.5", true},
		} {
			t.Run(tc.name+map[bool]string{true: ", managed", false: ", made by hand"}[managed], func(t *testing.T) {
				t.Parallel()
				s := scheduleSite(t, v1alpha1.PoolModeSliced)
				if !managed {
					s.srv.cfg.ManagedPools = nil
				}
				tc.site(s)
				if says := strings.Contains(textOf(s.do(http.MethodGet, routeAdminPools, "root").Body.String()), formSays); says != tc.form {
					t.Errorf("the form says it: %t, want %t", says, tc.form)
				}
				form := unconfirmed(poolSave("7", formPriceAction, priceAdd, formPriceFrom, midnight(s, 3).Format(time.DateOnly), formCostPerGBHour, "2"))
				if tc.levels == "" {
					if text, _, code := askPool(t, s, openedPool, form); code != http.StatusSeeOther || len(s.kube.writes) != 1 {
						t.Errorf("not written at once: %d, %d writes\n%s", code, len(s.kube.writes), text)
					}
					return
				}
				text, fields := firstRequest(t, s, openedPool, form)
				for _, want := range []string{
					"Add the price from " + dayText(midnight(s, 3)) + " to pool SIM-A 80 GB?",
					"Service levels with a price of their own before it: " + tc.levels + ". This price has none: it is the same for every service level.",
					"Price from that day on: ", tc.says, "before a team's discount",
					"It can be undone until that day begins: remove this price. After that, this page cannot give service levels a price of their own.",
				} {
					if !strings.Contains(text, want) {
						t.Errorf("lacks %q", want)
					}
				}
				if _, after, _ := strings.Cut(text, "Price from that day on: "); !strings.Contains(after, "2 cost units per GB-hour") && !strings.Contains(after, "2 per GB-hour, in a currency not known yet") {
					t.Error("lacks the new price")
				}
				if t.Failed() {
					t.Log(text)
				}
				if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther || len(s.kube.writes) != 1 {
					t.Errorf("confirmed: %d, %d writes", code, len(s.kube.writes))
				}
			})
		}
	}
}

// TestReservedCardIsAskedFirst: a card kept for whole-card use leaves less for
// smaller requests: one line for each card added, none for one taken off.
func TestReservedCardIsAskedFirst(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.WholeCardOnlyCards = []string{"GPU-9"}
	text, fields := firstRequest(t, s, openedPool, reserveSave("7", "GPU-0", "GPU-1"))
	line := func(card string) string {
		return card + " of pool SIM-A 80 GB takes only requests of its full size from now on: smaller requests have the other cards of the pool only. What runs on it goes on."
	}
	if !strings.Contains(text, line("Card #1 (GPU-0)")) || !strings.Contains(text, line("Card #2 (GPU-1)")) || strings.Contains(text, "GPU-9") {
		t.Errorf("want a line for each card added, and no other\n%s", text)
	}
	if _, _, code := askPool(t, s, openedPool, fields); code != http.StatusSeeOther || len(s.kube.writes) != 1 {
		t.Errorf("confirmed: %d, %d writes", code, len(s.kube.writes))
	}
	if _, _, code := askPool(t, s, openedPool, unconfirmed(reserveSave(s.kube.pool("pool-a").ResourceVersion, "GPU-0"))); code != http.StatusSeeOther {
		t.Errorf("a card taken off is asked: %d", code)
	}
}
