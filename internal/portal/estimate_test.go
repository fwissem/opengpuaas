package portal

import (
	"errors"
	"html"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// price is a price in currency ("" for cost units) of a GB-hour from at on.
func price(at time.Time, currency, perGBHour string) v1alpha1.AppliedPriceWeight {
	return v1alpha1.AppliedPriceWeight{EffectiveFrom: metav1.NewTime(at), Currency: currency, CostPerGBHour: perGBHour}
}

// changePool changes the GPUPool the writes read, made when there is none.
func changePool(s testServer, name string, change func(*v1alpha1.GPUPool)) {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	for i := range s.kube.gpuPools {
		if s.kube.gpuPools[i].Name == name {
			change(&s.kube.gpuPools[i])
			return
		}
	}
	gp := gpuPool(name, true, "20Gi", "80Gi")
	change(&gp)
	s.kube.gpuPools = append(s.kube.gpuPools, gp)
}

func setPrices(s testServer, prices ...v1alpha1.AppliedPriceWeight) {
	changePool(s, "pool-a", func(gp *v1alpha1.GPUPool) { gp.Status.AppliedPricing = prices })
}

// costServer is a server whose durations count from when the GPU is held, so
// that a request that waits costs as much.
func costServer(t *testing.T) testServer {
	t.Helper()
	s := newTestServer(t)
	s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromReserved
	return s
}

// setDiscount gives a team percent off since a day ago.
func setDiscount(s testServer, team, percent string) {
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	s.kube.gpuTeams = append(s.kube.gpuTeams, v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team},
		Spec: v1alpha1.GPUTeamSpec{Team: team, Enabled: true},
		Status: v1alpha1.GPUTeamStatus{AppliedDiscounts: []v1alpha1.AppliedTeamDiscount{
			{TeamDiscount: v1alpha1.TeamDiscount{Percent: percent}, EffectiveFrom: metav1.NewTime(s.clk.Now().Add(-24 * time.Hour))}}}})
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)

// confirmed is the form the confirmation page body posts.
func confirmed(t *testing.T, body string) url.Values {
	t.Helper()
	form := url.Values{}
	for _, m := range hiddenField.FindAllStringSubmatch(mainContent(body), -1) {
		form.Add(html.UnescapeString(m[1]), html.UnescapeString(m[2]))
	}
	if form.Get(fieldConfirm) != confirmYes || form.Get(fieldSeen) == "" {
		t.Fatalf("no confirmation of a cost:\n%s", textOf(mainContent(body)))
	}
	return form
}

// pageText is the text of a page with plain spaces.
func pageText(body string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(html.UnescapeString(textOf(mainContent(body))), nbsp, " ")), " ")
}

func with(form url.Values, kv ...string) url.Values {
	out := maps.Clone(form)
	for i := 0; i < len(kv); i += 2 {
		out[kv[i]] = []string{kv[i+1]}
	}
	return out
}

// TestReserveShowsTheCost: on a pool with a price in a currency the first
// post writes nothing and says the cost; the second, with what that page
// carries, creates the one reservation asked for.
func TestReserveShowsTheCost(t *testing.T) {
	t.Parallel()
	s := costServer(t)
	now := s.clk.Now()
	setPrices(s, price(now.Add(-time.Hour), "EUR", "0.02"))
	openToAI(s, "true", "pool-a")
	form := with(daysForm("team-b", "pool-a", "20Gi", "3"), fieldName, "my-gpu")
	rec := s.postForm(t, routeAssign, "alice", with(form, fieldLifetime, confirmYes, fieldOpenShiftAI, confirmYes), true)
	back := regexp.MustCompile(`href="(/assign\?[^"]*)">Cancel`).FindStringSubmatch(rec.Body.String())
	if back == nil {
		t.Fatal("Cancel does not lead to the form")
	}
	again := s.do("GET", html.UnescapeString(back[1]), "alice").Body.String()
	for _, want := range []string{`name="days" value="3"`, `name="name" value="my-gpu"`, `<option value="pool-a/20Gi" selected`,
		`name="lifetime" value="yes" checked`, `name="openshiftai" value="yes" checked`} {
		if !strings.Contains(again, want) {
			t.Errorf("Cancel loses the choice %s", want)
		}
	}
	rec = s.postForm(t, routeAssign, "alice", form, true)
	text := pageText(rec.Body.String())
	for _, want := range []string{"Reserve this GPU?", "About 28.80 EUR for 3 days, at today's price.",
		"20 GB slice in ", "This is an estimate for a GPU held from " + now.UTC().Format("2 Jan 2006 15:04 UTC") + ": the cost counts the hours you hold the GPU."} {
		if !strings.Contains(text, want) {
			t.Errorf("the page lacks %q:\n%s", want, text)
		}
	}
	if rec.Code != http.StatusOK || len(s.kube.created) != 0 {
		t.Fatalf("the first post: %d, %d created", rec.Code, len(s.kube.created))
	}
	body := mainContent(rec.Body.String())
	if strings.Contains(body, "btn-danger") || strings.Contains(body, "alert-warning") {
		t.Error("a reservation is confirmed as something destructive")
	}
	s.clk.Advance(2 * time.Minute)
	yes := confirmed(t, rec.Body.String())
	if rec = s.postForm(t, routeAssign, "alice", yes, false); rec.Code != http.StatusForbidden || len(s.kube.created) != 0 {
		t.Fatalf("the confirmation without its token: %d", rec.Code)
	}
	if rec = s.postForm(t, routeAssign, "alice", yes, true); rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
		t.Fatalf("the confirmation: %d, %d created: %s", rec.Code, len(s.kube.created), pageText(rec.Body.String()))
	}
	if ga := s.kube.created[0]; ga.Name != "my-gpu" || ga.Spec.Duration.Duration != 72*time.Hour || ga.Spec.Memory.String() != "20Gi" || ga.Spec.OpenShiftAI {
		t.Errorf("created %+v", ga.Spec)
	}
}

// TestReserveWithoutAPrice: no currency, no page, whatever the cost units.
func TestReserveWithoutAPrice(t *testing.T) {
	t.Parallel()
	for name, prices := range map[string][]v1alpha1.AppliedPriceWeight{
		"no price":                  nil,
		"cost units":                {price(time.Unix(0, 0), "", "3")},
		"a card price, for a slice": {{EffectiveFrom: metav1.NewTime(time.Unix(0, 0)), Currency: "EUR", CostPerCardHour: "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := costServer(t)
			setPrices(s, prices...)
			if rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "3"), true); rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
				t.Errorf("%d, %d created: %s", rec.Code, len(s.kube.created), pageText(rec.Body.String()))
			}
		})
	}
}

// TestCostWords: each kind of estimate in its words, and no percent.
func TestCostWords(t *testing.T) {
	t.Parallel()
	now := newFakeClock().Now()
	at := func(h int) time.Time { return now.Add(time.Duration(h) * time.Hour) }
	eur := func(h int, v string) v1alpha1.AppliedPriceWeight { return price(at(h), "EUR", v) }
	on := func(h int) string { return at(h).UTC().Format("2 Jan 2006 UTC") }
	level := eur(-1, "0.02")
	level.LevelFactors = []v1alpha1.LevelFactor{{Level: "default", Factor: "2"}, {Level: "gold", Factor: "7"}}
	unread := eur(-1, "0.02")
	unread.CurrencyUnread, unread.Currency = true, ""
	for name, tt := range map[string]struct {
		prices  []v1alpha1.AppliedPriceWeight
		form    url.Values
		prepare func(testServer)
		want    []string
		not     []string
	}{
		"a price change inside": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02"), eur(24, "0.04")},
			want: []string{"About 48.00 EUR for 3 days, at today's price. The price changes on " + on(24) + ", and this is counted."}},
		"a price change after the end": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02"), eur(72, "0.04")},
			want: []string{"About 28.80 EUR for 3 days, at today's price."}, not: []string{"changes"}},
		"a first price inside": {prices: []v1alpha1.AppliedPriceWeight{eur(24, "0.02")},
			want: []string{"About 19.20 EUR for 3 days. Time without a price yet (1 day) is not counted."}},
		"a first price at an odd time": {prices: []v1alpha1.AppliedPriceWeight{price(now.Add(9*time.Hour+23*time.Minute+17*time.Second), "EUR", "0.02")},
			want: []string{"Time without a price yet (9h23m) is not counted."}},
		"two currencies, one free": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0"), price(at(24), "USD", "0.02")},
			want: []string{"About 19.20 USD for 3 days"}, not: []string{"0.00"}},
		"two currencies": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02"), price(at(48), "USD", "0.02")},
			want: []string{"About 19.20 EUR and 9.60 USD for 3 days, at today's price. The price changes on " + on(48)}, not: []string{"28.80"}},
		"cost units, then money": {prices: []v1alpha1.AppliedPriceWeight{price(at(-1), "", "9"), eur(24, "0.02")},
			want: []string{"About 19.20 EUR for 3 days. ", "Hours counted in cost units are not in this amount."}, not: []string{"4320"}},
		"free":                {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0")}, want: []string{"No cost for 3 days, at today's price."}},
		"tiny":                {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.000001")}, want: []string{"Less than 0.01 EUR for 3 days, at today's price."}},
		"the level's factor":  {prices: []v1alpha1.AppliedPriceWeight{level}, want: []string{"About 57.60 EUR"}, not: []string{"factor"}},
		"the team's discount": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02")}, prepare: func(s testServer) { setDiscount(s, "team-b", "12.5") }, want: []string{"About 25.20 EUR"}, not: []string{"12.5", "28.80", "%", "iscount"}},
		"another team's":      {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02")}, prepare: func(s testServer) { setDiscount(s, "team-c", "12.5") }, want: []string{"About 28.80 EUR"}, not: []string{"25.20"}},
		"a Lifetime": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02"), eur(24, "0.04")}, form: url.Values{fieldLifetime: {confirmYes}},
			want: []string{"About 9.60 EUR a day, at today's price. No end date. The price changes on " + on(24) + ".",
				"Until an administrator approves, it ends after 3 days like any reservation."}, not: []string{"48.00"}},
		"a Lifetime, a later price": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02"), eur(240, "0.9"), eur(480, "0.8")}, form: url.Values{fieldLifetime: {confirmYes}},
			want: []string{"No end date. The price changes on " + on(240) + "."}, not: []string{on(480)}},
		"a team not judged yet": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02")}, prepare: func(s testServer) {
			// Two GPUTeams could name this team: which counts is not published.
			setDiscount(s, "team-b", "50")
			s.kube.gpuTeams[0].Spec.Team = "Team_B"
			s.kube.namespaces["team-b"].Labels[teams.DefaultTeamKey] = "Team_B"
		}, want: []string{costUnknown}, not: []string{"28.80", "14.40"}},
		"a Lifetime before its first price": {prices: []v1alpha1.AppliedPriceWeight{eur(24, "0.02")}, form: url.Values{fieldLifetime: {confirmYes}},
			want: []string{"About 19.20 EUR for 3 days. Time without a price yet (1 day) is not counted."}},
		"time from the creation": {prices: []v1alpha1.AppliedPriceWeight{eur(-1, "0.02")}, prepare: func(s testServer) {
			s.kube.mu.Lock()
			defer s.kube.mu.Unlock()
			s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromCreation
		}, want: []string{"About 28.80 EUR for 3 days, at today's price.", "Waiting is free."}},
		"an unread currency": {prices: []v1alpha1.AppliedPriceWeight{unread}, want: []string{costUnknown}, not: []string{"28.80"}},
		"an unread pool": {prepare: func(s testServer) { s.kube.poolGetErr = errors.New("no answer") },
			want: []string{costUnknown}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := costServer(t)
			setPrices(s, tt.prices...)
			if tt.prepare != nil {
				tt.prepare(s)
			}
			form := daysForm("team-b", "pool-a", "20Gi", "3")
			maps.Copy(form, tt.form)
			rec := s.postForm(t, routeAssign, "alice", form, true)
			text := pageText(rec.Body.String())
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("the page lacks %q:\n%s", want, text)
				}
			}
			for _, not := range tt.not {
				if strings.Contains(text, not) {
					t.Errorf("the page says %q:\n%s", not, text)
				}
			}
			if len(s.kube.created) != 0 {
				t.Fatal("created before the confirmation")
			}
			// Known or not, the user can go on.
			if rec = s.postForm(t, routeAssign, "alice", confirmed(t, rec.Body.String()), true); rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
				t.Errorf("the confirmation: %d, %d created: %s", rec.Code, len(s.kube.created), pageText(rec.Body.String()))
			}
		})
	}
}

// TestCostOfCards: whole cards cost their card price where the pool has one.
func TestCostOfCards(t *testing.T) {
	t.Parallel()
	s := wholeCardServer(t)
	s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromReserved
	p := price(s.clk.Now().Add(-time.Hour), "EUR", "0.01")
	p.CostPerCardHour = "0.5"
	setPrices(s, p)
	changePool(s, "pool-a", func(gp *v1alpha1.GPUPool) { q := qty("80Gi"); gp.Status.CardMemory = &q })
	rec := s.postForm(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "1", "24h"), true)
	if text := pageText(rec.Body.String()); !strings.Contains(text, "About 12.00 EUR for 1 day") || !strings.Contains(text, "1 whole card in ") {
		t.Errorf("a card for a day: %s", text)
	}
}

// TestCostOfUnknownCards: cards whose memory is not known have no amount,
// and are not taken for free.
func TestCostOfUnknownCards(t *testing.T) {
	t.Parallel()
	s := wholeCardServer(t)
	setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0.01"))
	rec := s.postForm(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "1", "24h"), true)
	if text := pageText(rec.Body.String()); !strings.Contains(text, costUnknown) || strings.Contains(text, "EUR") || len(s.kube.created) != 0 {
		t.Errorf("%d created: %s", len(s.kube.created), text)
	}
}

// TestCostIsConfirmedAgain: what the user agreed to is what is written. A
// price, a discount or a choice that changed since, a form made by hand and
// an old page all show the page again.
func TestCostIsConfirmedAgain(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change func(testServer)
		form   []string
		want   string
	}{
		"the price":             {change: func(s testServer) { setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0.03")) }, want: "About 43.20 EUR"},
		"no price any more":     {change: func(s testServer) { setPrices(s) }, want: "no price now"},
		"the discount":          {change: func(s testServer) { setDiscount(s, "team-b", "50") }, want: "About 14.40 EUR"},
		"the cost is not known": {change: func(s testServer) { s.kube.poolGetErr = errors.New("no answer") }, want: costUnknown},
		"the days":              {form: []string{fieldDays, "4"}, want: "About 38.40 EUR for 4 days"},
		"the box":               {form: []string{fieldOpenShiftAI, confirmYes}, change: func(s testServer) { openToAI(s, "true", "pool-a") }, want: "About 28.80 EUR"},
		"the Lifetime":          {form: []string{fieldLifetime, confirmYes}, want: "About 9.60 EUR a day"},
		"the name":              {form: []string{fieldName, "other"}, want: "About 28.80 EUR"},
		"no page seen":          {form: []string{fieldSeen, ""}, want: "About 28.80 EUR"},
		"not confirmed":         {form: []string{fieldConfirm, ""}, want: "About 28.80 EUR"},
		"a forged page":         {form: []string{fieldSeen, "1.00"}, want: "About 28.80 EUR"},
		"an old page":           {change: func(s testServer) { s.clk.Advance(2 * time.Hour) }, want: "About 28.80 EUR"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := costServer(t)
			setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0.02"))
			rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "3"), true)
			yes := confirmed(t, rec.Body.String())
			if tt.change != nil {
				tt.change(s)
			}
			rec = s.postForm(t, routeAssign, "alice", with(yes, tt.form...), true)
			text := pageText(rec.Body.String())
			if rec.Code != http.StatusOK || len(s.kube.created) != 0 || !strings.Contains(text, tt.want) {
				t.Fatalf("%d, %d created, want %q: %s", rec.Code, len(s.kube.created), tt.want, text)
			}
			if name != "no page seen" && !strings.Contains(text, costChanged) {
				t.Errorf("the page does not say why it is shown again: %s", text)
			}
			if rec = s.postForm(t, routeAssign, "alice", confirmed(t, rec.Body.String()), true); rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
				t.Errorf("the second confirmation: %d: %s", rec.Code, pageText(rec.Body.String()))
			}
		})
	}
}

// TestCostStaysWhileReading: with a price change inside the period, every
// second of reading moves the exact amount; the page is not shown again for
// that.
func TestCostStaysWhileReading(t *testing.T) {
	t.Parallel()
	s := costServer(t)
	now := s.clk.Now()
	setPrices(s, price(now.Add(-time.Hour), "EUR", "1"), price(now.Add(24*time.Hour), "EUR", "900"))
	rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "3"), true)
	yes := confirmed(t, rec.Body.String())
	s.clk.Advance(10 * time.Minute)
	if rec = s.postForm(t, routeAssign, "alice", yes, true); rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
		t.Errorf("%d: %s", rec.Code, pageText(rec.Body.String()))
	}
}

// TestCostWhenConfirmedLater: on a pool whose durations count from the creation
// the time starts at the confirmation, so a planned rise counts for longer than
// on the page (here 48.07 EUR): it names no maximum.
func TestCostWhenConfirmedLater(t *testing.T) {
	t.Parallel()
	s := costServer(t)
	s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromCreation
	now := s.clk.Now()
	setPrices(s, price(now.Add(-time.Hour), "EUR", "0.02"), price(now.Add(24*time.Hour), "EUR", "0.04"))
	rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "3"), true)
	text := pageText(rec.Body.String())
	if !strings.Contains(text, "About 48.00 EUR for 3 days, at today's price. The price changes on ") || !strings.Contains(text, "Waiting is free.") ||
		strings.Contains(strings.ToLower(text), "at most") || len(s.kube.created) != 0 {
		t.Fatalf("%d created: %s", len(s.kube.created), text)
	}
	s.clk.Advance(10 * time.Minute)
	if rec = s.postForm(t, routeAssign, "alice", confirmed(t, rec.Body.String()), true); rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
		t.Errorf("the confirmation: %d, %d created: %s", rec.Code, len(s.kube.created), pageText(rec.Body.String()))
	}
}

// TestCostNamesAPriceAfterALateConfirmation: the page may be confirmed for an
// hour, and the time asked for starts then. A price that starts just
// before its end or up to an hour after it, as at the end of a free trial, can
// count, or count for longer: it is said.
func TestCostNamesAPriceAfterALateConfirmation(t *testing.T) {
	t.Parallel()
	const charged, later = "If you confirm later, you may be charged.", "If you confirm later, a later price may apply."
	for name, tt := range map[string]struct {
		from  string
		after time.Duration // from the end of the day asked for to the price
		form  url.Values    // nil: a day more for a GPU that is held
		named bool
	}{
		"from the creation":       {from: reservation.DurationFromCreation, after: 5 * time.Minute, form: url.Values{}, named: true},
		"from the hold":           {from: reservation.DurationFromReserved, after: 5 * time.Minute, form: url.Values{}, named: true},
		"just before the end":     {from: reservation.DurationFromCreation, after: -time.Minute, form: url.Values{}, named: true},
		"at the very end":         {from: reservation.DurationFromCreation, form: url.Values{}, named: true},
		"an hour after":           {from: reservation.DurationFromCreation, after: time.Hour, form: url.Values{}, named: true},
		"later than can be":       {from: reservation.DurationFromCreation, after: time.Hour + time.Second, form: url.Values{}},
		"added days do not start": {from: reservation.DurationFromCreation, after: 5 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := costServer(t)
			s.kube.params.Data[reservation.ParamDurationFrom] = tt.from
			path, form, end := routeAssign, daysForm("team-b", "pool-a", "20Gi", "1"), s.clk.Now().Add(24*time.Hour)
			if tt.form == nil {
				ga := idleAssignment(s, "team-b", "long")
				path, form = "/namespaces/team-b/assignments/long/extend", extendForm(ga, "1")
				end = reservation.DurationAnchor(ga).Add(ga.Spec.Duration.Duration + 24*time.Hour)
			}
			setPrices(s, price(s.clk.Now().Add(-1000*time.Hour), "EUR", "0"), price(end.Add(tt.after), "EUR", "0.02"))
			text := pageText(s.postForm(t, path, "alice", form, true).Body.String())
			first, says, not := "No cost for 1 day, at ", charged, later
			if tt.after < 0 { // a minute of it is in the time counted
				first, says, not = "Less than 0.01 EUR for 1 day, at ", later, charged
			}
			if start := "This is an estimate for a GPU held from " + s.clk.Now().UTC().Format("2 Jan 2006 15:04 UTC") + ": "; strings.Contains(text, start) != (tt.form != nil) {
				t.Errorf("the start it is for: %s", text)
			}
			if !strings.Contains(text, first) || strings.Contains(text, says) != tt.named || strings.Contains(text, not) {
				t.Errorf("free, named %v: %s", tt.named, text)
			}
			setPrices(s, price(s.clk.Now().Add(-1000*time.Hour), "EUR", "0.01"), price(end.Add(tt.after), "EUR", "0.02"))
			text = pageText(s.postForm(t, path, "alice", form, true).Body.String())
			if !strings.Contains(text, "About 4.80 EUR for 1 day, at ") || strings.Contains(text, later) != tt.named || strings.Contains(text, charged) {
				t.Errorf("with a price, named %v: %s", tt.named, text)
			}
		})
	}
}

// TestCostNamesNoChangeThatIsNone: a date from which an hour of this GPU costs
// the same is not a later price: a team's discount on a free pool, or a price
// of whole cards for a slice.
func TestCostNamesNoChangeThatIsNone(t *testing.T) {
	t.Parallel()
	reserve := daysForm("team-b", "pool-a", "20Gi", "3")
	discounts := func(s testServer) {
		setDiscount(s, "team-b", "10")
		applied := &s.kube.gpuTeams[len(s.kube.gpuTeams)-1].Status.AppliedDiscounts
		*applied = append(*applied, v1alpha1.AppliedTeamDiscount{TeamDiscount: v1alpha1.TeamDiscount{Percent: "20"}, EffectiveFrom: metav1.NewTime(s.clk.Now().Add(24 * time.Hour))})
	}
	cards := func(perGBHour string, in time.Duration) func(testServer) {
		return func(s testServer) {
			was, is := price(s.clk.Now().Add(-time.Hour), "EUR", perGBHour), price(s.clk.Now().Add(in), "EUR", perGBHour)
			was.CostPerCardHour, is.CostPerCardHour = "1", "2"
			setPrices(s, was, is)
		}
	}
	zeros := func(first string) func(testServer) { // "": no price for a day
		return func(s testServer) {
			list := []v1alpha1.AppliedPriceWeight{price(s.clk.Now().Add(24*time.Hour), "USD", "0")}
			if first != "" {
				list = append([]v1alpha1.AppliedPriceWeight{price(s.clk.Now().Add(-time.Hour), first, "0")}, list...)
			}
			setPrices(s, list...)
		}
	}
	allOff := func(s testServer) {
		setPrices(s, price(s.clk.Now().Add(24*time.Hour), "EUR", "0.02"))
		setDiscount(s, "team-b", "100")
	}
	unitsFirst := func(s testServer) {
		setPrices(s, price(s.clk.Now().Add(-time.Hour), "", "9"), price(s.clk.Now().Add(24*time.Hour), "EUR", "0"))
	}
	paidAfter := func(s testServer) {
		setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0"), price(s.clk.Now().Add(72*time.Hour+30*time.Minute), "EUR", "0.02"))
	}
	for name, tt := range map[string]struct {
		form  url.Values
		held  bool // the time starts when the GPU is held
		setup func(testServer)
		first string
		named string // "": no later price at all
	}{
		"free, free in another currency":                {form: reserve, setup: zeros("EUR"), first: "No cost for 3 days"},
		"waiting, free, free in another currency":       {form: reserve, held: true, setup: zeros("EUR"), first: "No cost for 3 days"},
		"no price, then free":                           {form: reserve, setup: zeros(""), first: "No cost for 3 days"},
		"waiting, no price, then free":                  {form: reserve, held: true, setup: zeros(""), first: "No cost for 3 days"},
		"no price, then all of it off":                  {form: reserve, setup: allOff, first: "No cost for 3 days"},
		"waiting, no price, then all of it off":         {form: reserve, held: true, setup: allOff, first: "No cost for 3 days"},
		"cost units, then free":                         {form: reserve, setup: unitsFirst, first: "No cost for 3 days"},
		"waiting, cost units, then free":                {form: reserve, held: true, setup: unitsFirst, first: "No cost for 3 days"},
		"waiting, another card price":                   {form: reserve, held: true, setup: cards("0.02", 24*time.Hour), first: "About 28.80 EUR for 3 days"},
		"waiting, free, then a price":                   {form: reserve, held: true, setup: paidAfter, first: "No cost for 3 days", named: "If you wait for the GPU, a later price may apply."},
		"free, then a price half an hour after the end": {form: reserve, setup: paidAfter, first: "No cost for 3 days", named: "If you confirm later, you may be charged."},
		"free, another discount":                        {form: reserve, setup: func(s testServer) { setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0")); discounts(s) }, first: "No cost for 3 days"},
		"free, another card price":                      {form: reserve, setup: cards("0", 24*time.Hour), first: "No cost for 3 days"},
		"another card price":                            {form: reserve, setup: cards("0.02", 24*time.Hour), first: "About 28.80 EUR for 3 days"},
		"another card price after the end":              {form: reserve, setup: cards("0.02", 80*time.Hour), first: "About 28.80 EUR for 3 days"},
		"none free, another card price":                 {form: reserve, setup: func(s testServer) { noFreeSlice(s); cards("0.02", 24*time.Hour)(s) }, first: "About 28.80 EUR for 3 days"},
		"a Lifetime, another card price":                {form: with(reserve, fieldLifetime, confirmYes), setup: cards("0.02", 24*time.Hour), first: "About 9.60 EUR a day"},
		"another discount":                              {form: reserve, setup: func(s testServer) { setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0.02")); discounts(s) }, first: "About ", named: "If you confirm later, a later price may apply."},
		"higher half an hour after the grace": {form: reserve, setup: func(s testServer) {
			setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0.02"), price(s.clk.Now().Add(6*24*time.Hour+30*time.Minute), "EUR", "0.2"))
		}, first: "About 28.80 EUR for 3 days", named: "for up to 3 days. A later price may apply then."},
		"higher an hour after the grace": {form: reserve, setup: func(s testServer) {
			setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0.02"), price(s.clk.Now().Add(6*24*time.Hour+time.Hour), "EUR", "0.2"))
		}, first: "About 28.80 EUR for 3 days"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := costServer(t)
			s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromCreation
			if tt.held {
				s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromReserved
			}
			tt.setup(s)
			text := pageText(s.postForm(t, routeAssign, "alice", tt.form, true).Body.String())
			if !strings.Contains(text, tt.first) || !strings.Contains(text, tt.named) ||
				tt.named == "" && (strings.Contains(text, "later price may apply") || strings.Contains(text, "you may be charged")) {
				t.Errorf("want %q and %q: %s", tt.first, tt.named, text)
			}
		})
	}
}

// TestCostConfirmedLaterIsNotAbove: for a price that starts at any time near the
// day asked for, whenever the bill of that day, confirmed later, is above the
// amount of the page, the page says that this can be.
func TestCostConfirmedLaterIsNotAbove(t *testing.T) {
	t.Parallel()
	above := 0
	held := billing.Holding{Memory: 20 << 30}
	cost := func(tariff *billing.Tariff, from time.Time) *big.Rat {
		return tariff.Estimate(held, billing.Attrs{}, from, from.Add(24*time.Hour)).Amounts["EUR"]
	}
	for _, from := range []string{reservation.DurationFromCreation, reservation.DurationFromReserved} {
		for _, was := range []string{"0", "0.000001", "0.02"} {
			for _, min := range []int{1, 30, 60, 90, 720, 1379, 1380, 1381, 1439, 1440, 1441, 1499, 1500, 1501} {
				s := costServer(t) // a new one each time: one user may post only so often
				s.srv.cfg.ExpiryGrace = 0
				s.kube.params.Data[reservation.ParamDurationFrom] = from
				now := s.clk.Now()
				prices := []v1alpha1.AppliedPriceWeight{price(now.Add(-time.Hour), "EUR", was), price(now.Add(time.Duration(min)*time.Minute), "EUR", "0.04")}
				setPrices(s, prices...)
				text := pageText(s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "1"), true).Body.String())
				tariff, more := billing.NewTariff(prices), false
				for _, late := range []time.Duration{time.Minute, 10 * time.Minute, seenFor} {
					more = more || cost(tariff, now.Add(late)).Cmp(cost(tariff, now)) > 0
				}
				if more {
					above++
				}
				if said := strings.Contains(text, "If you confirm later, "); more && !said {
					t.Errorf("from %s, %s then 0.04 after %d min: %s", from, was, min, text)
				}
			}
		}
	}
	if above == 0 {
		t.Error("no bill was above the page: the cases show nothing")
	}
}

// TestConfirmedReserveIsChecked: the confirmation is checked as the first
// post was: rights, limits, the pool.
func TestConfirmedReserveIsChecked(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change func(testServer)
		form   []string
		code   int
	}{
		"another team's namespace": {form: []string{fieldNamespace, "team-c"}, code: http.StatusForbidden},
		"the limit used up": {change: func(s testServer) {
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { q := qty("10Gi"); sp.TeamQuota = &q })
			s.clk.Advance(5 * time.Minute) // past the inventory's cache
		}, code: http.StatusConflict},
		"a size not offered": {form: []string{fieldSize, "30Gi"}, code: http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := costServer(t)
			setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0.02"))
			rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "3"), true)
			yes := confirmed(t, rec.Body.String())
			if tt.change != nil {
				tt.change(s)
			}
			rec = s.postForm(t, routeAssign, "alice", with(yes, tt.form...), true)
			if rec.Code != tt.code || len(s.kube.created) != 0 || strings.Contains(pageText(rec.Body.String()), "EUR") {
				t.Errorf("%d, %d created: %s", rec.Code, len(s.kube.created), pageText(rec.Body.String()))
			}
		})
	}
}

// TestAddDaysShowsTheCost: only the time added is priced, from the old end
// to the new one, and the reservation is patched after the confirmation.
func TestAddDaysShowsTheCost(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	ga := idleAssignment(s, "team-b", "long") // 24h of level default's 168h
	end := reservation.DurationAnchor(ga).Add(ga.Spec.Duration.Duration)
	setPrices(s, price(end.Add(-1000*time.Hour), "EUR", "5"), price(end, "EUR", "0.02"), price(end.Add(24*time.Hour), "EUR", "0.04"))
	setDiscount(s, "team-b", "50")
	size := ga.Spec.SliceSize()
	if want := resource.MustParse("20Gi"); size.Cmp(want) != 0 {
		t.Fatalf("the fixture holds %s", size.String())
	}
	path := "/namespaces/team-b/assignments/long/extend"
	rec := s.postForm(t, path, "alice", extendForm(ga, "2"), true)
	text := pageText(rec.Body.String())
	for _, want := range []string{"Add 2 days?", "About 14.40 EUR for 2 days, at the price planned for then. The price changes on " + end.Add(24*time.Hour).UTC().Format("2 Jan 2006 UTC"), "20 GB slice in "} {
		if !strings.Contains(text, want) {
			t.Errorf("the page lacks %q: %s", want, text)
		}
	}
	if len(s.kube.patches) != 0 {
		t.Fatal("patched before the confirmation")
	}
	// Cancel leads back to the reservation with the days typed.
	back := regexp.MustCompile(`href="(/namespaces\?[^"#]*)#team-b/long">Cancel`).FindStringSubmatch(rec.Body.String())
	if back == nil {
		t.Fatal("Cancel does not lead back to the reservation")
	}
	for query, days := range map[string]string{html.UnescapeString(back[1]): "2", "/namespaces?add=team-b/long&days=99": "1", "/namespaces?add=team-b/other&days=2": "1"} {
		if body := s.do("GET", query, "alice").Body.String(); !regexp.MustCompile(`id="extend-team-b/long" name="days" value="` + days + `"`).MatchString(body) {
			t.Errorf("%s does not propose %s days", query, days)
		}
	}
	yes := confirmed(t, rec.Body.String())
	// More days than were shown: asked again.
	if rec = s.postForm(t, path, "alice", with(yes, fieldDays, "3"), true); len(s.kube.patches) != 0 || !strings.Contains(pageText(rec.Body.String()), "Add 3 days?") {
		t.Fatalf("other days were written: %d %s", rec.Code, pageText(rec.Body.String()))
	}
	// Another version of the reservation: refused, as ever.
	if rec = s.postForm(t, path, "alice", with(yes, fieldGeneration, "9"), true); rec.Code != http.StatusConflict || len(s.kube.patches) != 0 {
		t.Fatalf("a stale confirmation: %d", rec.Code)
	}
	if rec = s.postForm(t, path, "alice", yes, true); rec.Code != http.StatusSeeOther || len(s.kube.patches) != 1 || !strings.Contains(s.kube.patches[0], `"duration":"72h0m0s"`) {
		t.Fatalf("the confirmation: %d %v %s", rec.Code, s.kube.patches, pageText(rec.Body.String()))
	}
}

// TestAddDaysWhileWaiting: without its GPU the end shown is not when the
// days added are held. When the time runs from the hold, they come after the
// whole duration, from now at the earliest; when it runs already, those gone
// by cost nothing.
func TestAddDaysWhileWaiting(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		from string
		held func(*v1alpha1.GPUReservationStatus, metav1.Time) // it had its GPU, and lost it
		want string
		not  string
	}{
		"from the hold":           {from: reservation.DurationFromReserved, want: "About 288.00 EUR for 3 days, at today's price.", not: "changes"},
		"from the creation":       {from: reservation.DurationFromCreation, want: "About 48.00 EUR for 3 days, at today's price.", not: "changes"},
		"from the hold, GPU lost": {from: reservation.DurationFromReserved, held: func(st *v1alpha1.GPUReservationStatus, at metav1.Time) { st.ReservedAt = &at }, want: "About 48.00 EUR for 3 days, at today's price.", not: "changes"},
		// Held before the setting changed: nothing dates that hold but its end.
		"from the hold, GPU lost before": {from: reservation.DurationFromReserved,
			//nolint:staticcheck // SA1019: still written for one release (decision 86).
			held: func(st *v1alpha1.GPUReservationStatus, at metav1.Time) { st.HoldEndedAt = &at }, want: "About 48.00 EUR for 3 days, at today's price.", not: "changes"},
		"from the hold, GPU lost, not billed yet": {from: reservation.DurationFromReserved,
			held: func(st *v1alpha1.GPUReservationStatus, at metav1.Time) {
				st.PendingCloses = []v1alpha1.PendingClose{{Start: at, End: at}}
			}, want: "About 48.00 EUR for 3 days, at today's price.", not: "changes"},
		"the setting not valid":           {from: "Someday", want: costUnknown, not: "EUR"},
		"the setting not valid, GPU lost": {from: "Someday", held: func(st *v1alpha1.GPUReservationStatus, at metav1.Time) { st.ReservedAt = &at }, want: "About 48.00 EUR for 3 days", not: "changes"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			s.kube.params.Data[reservation.ParamDurationFrom] = tt.from
			now := s.clk.Now()
			// 24 h asked for 84 h ago: the end is 60 h ago, 12 h are left of 3 days more.
			ga := reservedAssignment("team-b", "late", now.Add(-84*time.Hour), now.Add(-60*time.Hour))
			ga.Spec.Duration = &metav1.Duration{Duration: 24 * time.Hour}
			ga.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending}
			if tt.held != nil {
				tt.held(&ga.Status, metav1.NewTime(now.Add(-84*time.Hour)))
			}
			s.kube.put(ga)
			setPrices(s, price(now.Add(-1000*time.Hour), "EUR", "0.02"), price(now.Add(-time.Hour), "EUR", "0.2"))
			rec := s.postForm(t, "/namespaces/team-b/assignments/late/extend", "alice", extendForm(s.kube.get("team-b", "late"), "3"), true)
			if text := pageText(rec.Body.String()); !strings.Contains(text, tt.want) || strings.Contains(text, tt.not) || len(s.kube.patches) != 0 {
				t.Errorf("want %q, %d patches: %s", tt.want, len(s.kube.patches), text)
			}
			if rec = s.postForm(t, "/namespaces/team-b/assignments/late/extend", "alice", confirmed(t, rec.Body.String()), true); rec.Code != http.StatusSeeOther || len(s.kube.patches) != 1 {
				t.Errorf("the confirmation: %d %s", rec.Code, pageText(rec.Body.String()))
			}
		})
	}
}

// TestAddDaysKeepsTheEnd: a reservation first held while durations counted
// from the creation keeps its end when the setting changes, so the days added
// follow that end and the price of each of their hours.
func TestAddDaysKeepsTheEnd(t *testing.T) {
	t.Parallel()
	s := costServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "late", now.Add(-12*time.Hour), now.Add(12*time.Hour))
	ga.Spec.Duration = &metav1.Duration{Duration: 24 * time.Hour}
	lost := metav1.NewTime(now.Add(-time.Hour))
	//nolint:staticcheck // SA1019: still written for one release (decision 86).
	ga.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending, HoldEndedAt: &lost}
	s.kube.put(ga)
	setPrices(s, price(now.Add(-1000*time.Hour), "EUR", "0.2"), price(now.Add(24*time.Hour), "EUR", "0.02"))
	rec := s.postForm(t, "/namespaces/team-b/assignments/late/extend", "alice", extendForm(s.kube.get("team-b", "late"), "1"), true)
	// 12 h at 4.00 EUR, 12 h at 0.40 EUR.
	if text := pageText(rec.Body.String()); !strings.Contains(text, "About 52.80 EUR for 1 day, at today's price. The price changes on ") {
		t.Error(text)
	}
}

// noFreeSlice takes every 20Gi device of pool-a, so a request waits.
func noFreeSlice(s testServer) {
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	for _, d := range []string{"card-0-part-1", "card-0-part-2", "card-0-part-3", "card-1-part-2", "card-1-part-3"} {
		s.invr.assignments = append(s.invr.assignments, assignment("taken-"+d, "pool-a", "node-a", d, v1alpha1.PhaseReserved))
	}
}

// cardFreeButPromised makes pool-a a whole-card pool with one card free and an
// older request for two waiting: in strict order it goes first.
func cardFreeButPromised(s testServer) {
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Mode, sp.StrictOrder = v1alpha1.PoolModeWholeCard, true })
	older := assignment("older", "pool-a", "", "", v1alpha1.PhasePending)
	older.Spec.Memory, older.Spec.Cards = nil, new(int32(2))
	older.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonNoCapacity}}
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	s.invr.assignments = []v1alpha1.GPUReservation{assignment("held", "pool-a", "node-a", "card-0-full", v1alpha1.PhaseReserved), older}
}

// sizeWithoutDevice makes pool-a offer 40Gi, of which it has no device now.
func sizeWithoutDevice(s testServer) {
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", true, "20Gi", "40Gi", "80Gi"), gpuPool("pool-b", true)}
}

// maintenanceSoon plans the maintenance of both cards of pool-a in 6 hours: a
// longer request waits, though slices are free until then.
func maintenanceSoon(s testServer) {
	from := metav1.NewTime(s.clk.Now().Add(6 * time.Hour))
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) {
		sp.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: from}, {Card: "GPU-1", From: from}}
	})
}

// TestCostOfAnUnknownStart: a price that starts later may apply to days whose
// start is not known, so nothing is written before the user saw that. Only
// what cannot have a price in a currency is written at once.
func TestCostOfAnUnknownStart(t *testing.T) {
	t.Parallel()
	const atOnce = "" // no page
	const maybeLater = "About 9.60 EUR for 1 day, at today's price. 20 GB slice in SIM-A 80 GB. This is an estimate: the cost counts the hours you hold the GPU. If you wait for the GPU, a later price may apply."
	reserve := daysForm("team-b", "pool-a", "20Gi", "1")
	for name, tt := range map[string]struct {
		from  string
		first int // hours from now to the first price in EUR; 0: none
		// unread: hours from now to a price whose currency is not known; 0: none
		unread int
		then   int // hours from now to a higher price in EUR; 0: none
		units  bool
		form   url.Values // a new request; nil: a day more for one that waits
		setup  func(testServer)
		want   string
	}{
		// 24 h asked for 18 h ago: the day added is hours 6 to 30 from the
		// creation, 24 to 48 when the GPU is held now.
		"add, not valid":                          {from: "Someday", first: 36, want: costUnknown},
		"add, not valid, much later":              {from: "Someday", first: 480, want: costUnknown},
		"add, not valid, no price":                {from: "Someday", want: atOnce},
		"add, not valid, cost units":              {from: "Someday", units: true, want: atOnce},
		"add, from the hold":                      {from: reservation.DurationFromReserved, first: 36, want: "About 4.80 EUR for 1 day. Time without a price yet (12h) is not counted."},
		"add, from the hold, later":               {from: reservation.DurationFromReserved, first: 480, want: costUnknown},
		"add, from the creation":                  {from: reservation.DurationFromCreation, first: 120, want: atOnce},
		"add, after the end":                      {from: reservation.DurationFromCreation, first: 36, want: costUnknown},
		"reserve, not valid":                      {from: "Someday", first: -1, form: reserve, want: costUnknown},
		"reserve, not valid, later":               {from: "Someday", first: 36, form: reserve, want: costUnknown},
		"reserve, not valid, cost units":          {from: "Someday", units: true, form: reserve, want: atOnce},
		"reserve, free now":                       {from: reservation.DurationFromReserved, first: 36, form: reserve, want: costUnknown},
		"reserve, none free":                      {from: reservation.DurationFromReserved, first: 480, form: reserve, setup: noFreeSlice, want: costUnknown},
		"reserve, none free, cost units":          {from: reservation.DurationFromReserved, units: true, form: reserve, setup: noFreeSlice, want: atOnce},
		"reserve, free now, from the creation":    {from: reservation.DurationFromCreation, first: 120, form: reserve, want: atOnce},
		"reserve, after the end":                  {from: reservation.DurationFromCreation, first: 90, form: reserve, want: costUnknown},
		"reserve, after the end, deleted at once": {from: reservation.DurationFromCreation, first: 36, form: reserve, setup: func(s testServer) { s.srv.cfg.ExpiryGrace = 0 }, want: atOnce},
		"reserve, held after the end":             {from: reservation.DurationFromCreation, first: -1, form: reserve, want: "Waiting is free. After the end date the GPU still counts until you release it, normally for up to 3 days."},
		"reserve, held a day after the end":       {from: reservation.DurationFromCreation, first: -1, form: reserve, setup: func(s testServer) { s.srv.cfg.ExpiryGrace = 24 * time.Hour }, want: "you release it, normally for up to 1 day."},
		"reserve, deleted at the end":             {from: reservation.DurationFromCreation, first: -1, form: reserve, setup: func(s testServer) { s.srv.cfg.ExpiryGrace = 0 }, want: "Waiting is free. Reserve"},
		"a Lifetime, from the creation":           {from: reservation.DurationFromCreation, first: -1, form: with(reserve, fieldLifetime, confirmYes), want: "Waiting is free. Until an administrator approves"},
		"reserve, another price after the end":    {from: reservation.DurationFromReserved, first: -1, then: 36, form: reserve, want: maybeLater},
		"reserve, not known after a price":        {from: reservation.DurationFromReserved, first: -1, unread: 36, form: reserve, want: maybeLater},
		"reserve, cards in maintenance":           {from: reservation.DurationFromReserved, first: 36, form: reserve, setup: maintenanceSoon, want: costUnknown},
		"reserve, none free, from creation":       {from: reservation.DurationFromCreation, first: 120, form: reserve, setup: noFreeSlice, want: atOnce},
		"reserve, none free, in the time":         {from: reservation.DurationFromReserved, first: 12, form: reserve, setup: noFreeSlice, want: "About 4.80 EUR for 1 day. Time without a price yet (12h) is not counted. 20 GB slice in SIM-A 80 GB. This is an estimate: the cost counts the hours you hold the GPU. If you wait for the GPU, a later price may apply."},
		"reserve, an older one goes first":        {from: reservation.DurationFromReserved, first: 36, form: cardsForm("team-b", "pool-a", "1", "24h"), setup: cardFreeButPromised, want: costUnknown},
		"reserve, no such device now":             {from: reservation.DurationFromReserved, first: 36, form: daysForm("team-b", "pool-a", "40Gi", "1"), setup: sizeWithoutDevice, want: costUnknown},
		"reserve, a currency not known":           {from: reservation.DurationFromReserved, unread: 12, form: reserve, want: costUnknown},
		"reserve, the next one not known":         {from: reservation.DurationFromReserved, first: -1, unread: 12, form: reserve, want: costUnknown},
		"reserve, not known, after the end":       {from: reservation.DurationFromReserved, unread: 36, form: reserve, want: costUnknown},
		"reserve, none free, not known":           {from: reservation.DurationFromReserved, unread: 36, form: reserve, setup: noFreeSlice, want: costUnknown},
		"add, a currency not known":               {from: reservation.DurationFromCreation, unread: 12, want: costUnknown},
		"a Lifetime, the next one not known":      {from: reservation.DurationFromReserved, first: -1, unread: 480, form: with(reserve, fieldLifetime, confirmYes), want: costUnknown},
		"a Lifetime, free now":                    {from: reservation.DurationFromReserved, first: 36, form: with(reserve, fieldLifetime, confirmYes), want: costUnknown},
		// 876576 hours are 100 years: no date is too far to be said.
		"a Lifetime, money in 100 years":         {from: reservation.DurationFromCreation, units: true, first: 876576, form: with(reserve, fieldLifetime, confirmYes), want: costUnknown},
		"a Lifetime, money much later":           {from: reservation.DurationFromCreation, units: true, first: 2000000, form: with(reserve, fieldLifetime, confirmYes), want: costUnknown},
		"a Lifetime, not known much later":       {from: reservation.DurationFromCreation, units: true, unread: 2000000, form: with(reserve, fieldLifetime, confirmYes), want: costUnknown},
		"reserve, none free, money much later":   {from: reservation.DurationFromReserved, units: true, first: 2000000, form: reserve, setup: noFreeSlice, want: costUnknown},
		"add, not valid, money much later":       {from: "Someday", units: true, first: 2000000, want: costUnknown},
		"reserve, a known end, money much later": {from: reservation.DurationFromCreation, units: true, first: 2000000, form: reserve, want: atOnce},
		"a Lifetime, free now, no price yet":     {from: reservation.DurationFromReserved, form: with(reserve, fieldLifetime, confirmYes), want: atOnce},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			s.kube.params.Data[reservation.ParamDurationFrom] = tt.from
			now := s.clk.Now()
			if tt.setup != nil {
				tt.setup(s)
			}
			var prices []v1alpha1.AppliedPriceWeight
			if tt.units {
				prices = append(prices, price(now.Add(-time.Hour), "", "3"))
			}
			if tt.first != 0 {
				prices = append(prices, price(now.Add(time.Duration(tt.first)*time.Hour), "EUR", "0.02"))
			}
			if tt.then != 0 {
				prices = append(prices, price(now.Add(time.Duration(tt.then)*time.Hour), "EUR", "0.04"))
			}
			if tt.unread != 0 {
				p := price(now.Add(time.Duration(tt.unread)*time.Hour), "", "0.2")
				p.CurrencyUnread = true
				prices = append(prices, p)
			}
			setPrices(s, prices...)
			path, form := routeAssign, tt.form
			if form == nil {
				ga := reservedAssignment("team-b", "late", now.Add(-18*time.Hour), now.Add(6*time.Hour))
				ga.Spec.Duration = &metav1.Duration{Duration: 24 * time.Hour}
				ga.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending}
				s.kube.put(ga)
				path, form = "/namespaces/team-b/assignments/late/extend", extendForm(s.kube.get("team-b", "late"), "1")
			}
			writes := func() int { return len(s.kube.created) + len(s.kube.patches) }
			rec := s.postForm(t, path, "alice", form, true)
			if tt.want == atOnce {
				if rec.Code != http.StatusSeeOther || writes() != 1 {
					t.Errorf("not written at once: %d, %s", rec.Code, pageText(rec.Body.String()))
				}
				return
			}
			text := strings.Replace(pageText(rec.Body.String()), " for a GPU held from "+now.UTC().Format("2 Jan 2006 15:04 UTC"), "", 1)
			if writes() != 0 || !strings.Contains(text, tt.want) || tt.want == costUnknown && strings.Contains(text, "EUR") {
				t.Fatalf("%d writes, want %q: %s", writes(), tt.want, text)
			}
			if rec = s.postForm(t, path, "alice", confirmed(t, rec.Body.String()), true); rec.Code != http.StatusSeeOther || writes() != 1 {
				t.Errorf("the confirmation: %d, %d writes, %s", rec.Code, writes(), pageText(rec.Body.String()))
			}
		})
	}
}

// TestCostByTwoClocks: while the lists of prices by two clocks differ, which
// one counts, so whether the price is in a currency, can depend on the level.
// It is asked at the level that pays: a free price in a currency is confirmed,
// cost units are not, and a level not known is said so.
func TestCostByTwoClocks(t *testing.T) {
	t.Parallel()
	const atOnce = "" // no page
	at := func(hours int, currency, perGBHour string, factors ...v1alpha1.LevelFactor) v1alpha1.AppliedPriceWeight {
		p := price(time.Time{}.Add(time.Duration(hours)*time.Hour), currency, perGBHour) // moved to now below
		p.LevelFactors = factors
		return p
	}
	free := v1alpha1.LevelFactor{Level: "default", Factor: "0"} // default is the level of team-b
	twice := v1alpha1.LevelFactor{Level: "default", Factor: "2"}
	freeForOthers := v1alpha1.LevelFactor{Level: "gold", Factor: "0"}
	reserve := url.Values{fieldNamespace: {"team-b"}, fieldPool: {"pool-a"}, fieldSize: {"20Gi"}, fieldDuration: {"24h"}}
	lifetime := with(reserve, fieldLifetime, confirmYes)
	flows := map[string]url.Values{"reserve": reserve, "a Lifetime": lifetime, "add": nil}
	type prices = []v1alpha1.AppliedPriceWeight
	for name, tt := range map[string]struct {
		node, server prices // each case also runs with the two exchanged
		from         string // what durations count from, "": the hold
		noLevel      bool   // nothing tells the level
		flows        []string
		// want begins the page; exchanged is that of the two exchanged, when it
		// is another one.
		want      string
		exchanged *string
	}{
		"a free currency, newer": {node: prices{at(-1000, "", "1")}, server: prices{at(-1000, "", "1"), at(-1, "EUR", "0.02", free)},
			flows: []string{"reserve", "a Lifetime", "add"}, want: "No cost"},
		"a free currency, of the same second": {node: prices{at(-1, "", "1")}, server: prices{at(-1, "EUR", "0.02", free)},
			flows: []string{"reserve", "a Lifetime", "add"}, want: "No cost"},
		"a currency free for another level": {node: prices{at(-1000, "", "1")}, server: prices{at(-1000, "", "1"), at(-1, "EUR", "0.02", freeForOthers)},
			flows: []string{"reserve", "a Lifetime", "add"}, want: atOnce},
		"a currency free for another level, of the same second": {node: prices{at(-1, "", "1")}, server: prices{at(-1, "EUR", "0.02", freeForOthers)},
			flows: []string{"reserve", "a Lifetime", "add"}, want: atOnce, exchanged: new("About 9.60 EUR")},
		"a currency at twice the price": {node: prices{at(-1000, "", "1")}, server: prices{at(-1000, "", "1"), at(-1, "EUR", "0.02", twice)},
			flows: []string{"reserve", "a Lifetime", "add"}, want: atOnce},
		"free cost units, newer": {node: prices{at(-1000, "EUR", "0.02")}, server: prices{at(-1000, "EUR", "0.02"), at(-1, "", "1", free)},
			flows: []string{"reserve", "a Lifetime", "add"}, want: atOnce},
		"free cost units, of the same second": {node: prices{at(-1, "EUR", "0.02")}, server: prices{at(-1, "", "1", free)},
			flows: []string{"reserve", "a Lifetime", "add"}, want: atOnce},
		"cost units free for another level": {node: prices{at(-1000, "EUR", "0.02")}, server: prices{at(-1000, "EUR", "0.02"), at(-1, "", "1", freeForOthers)},
			flows: []string{"reserve", "a Lifetime", "add"}, want: "About 9.60 EUR"},
		"a free currency later, while waiting": {node: prices{at(-1000, "", "1")}, server: prices{at(-1000, "", "1"), at(480, "EUR", "0.02", free)},
			flows: []string{"reserve", "a Lifetime"}, want: costUnknown},
		"a free currency after the end": {node: prices{at(-1000, "", "1")}, server: prices{at(-1000, "", "1"), at(36, "EUR", "0.02", free)},
			from: reservation.DurationFromCreation, flows: []string{"reserve", "a Lifetime"}, want: costUnknown},
		"a currency later, free for another level": {node: prices{at(-1000, "", "1")}, server: prices{at(-1000, "", "1"), at(36, "EUR", "0.02", freeForOthers)},
			from: reservation.DurationFromCreation, flows: []string{"reserve", "a Lifetime"}, want: atOnce},
		"a free currency, no level": {node: prices{at(-1000, "", "1")}, server: prices{at(-1000, "", "1"), at(-1, "EUR", "0.02", free)},
			noLevel: true, flows: []string{"reserve", "add"}, want: costUnknown},
		"free cost units, no level": {node: prices{at(-1000, "EUR", "0.02")}, server: prices{at(-1000, "EUR", "0.02"), at(-1, "", "1", free)},
			noLevel: true, flows: []string{"reserve", "add"}, want: costUnknown},
		"cost units only, no level": {node: prices{at(-1000, "", "1")}, server: prices{at(-1000, "", "1"), at(-1, "", "2", free)},
			noLevel: true, flows: []string{"reserve", "add"}, want: atOnce},
	} {
		for _, exchanged := range []bool{false, true} {
			node, server, want := tt.node, tt.server, tt.want
			if exchanged {
				node, server = server, node
				if name += ", exchanged"; tt.exchanged != nil {
					want = *tt.exchanged
				}
			}
			for _, flow := range tt.flows {
				t.Run(name+", "+flow, func(t *testing.T) {
					t.Parallel()
					s := costServer(t)
					if tt.from != "" {
						s.kube.params.Data[reservation.ParamDurationFrom] = tt.from
					}
					now := s.clk.Now()
					fromNow := func(list prices) prices {
						list = slices.Clone(list)
						for i := range list {
							list[i].EffectiveFrom = metav1.NewTime(now.Add(list[i].EffectiveFrom.Sub(time.Time{})))
						}
						return list
					}
					changePool(s, "pool-a", func(gp *v1alpha1.GPUPool) {
						gp.Status.AppliedPricing = fromNow(node)
						gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: fromNow(server)}
					})
					if tt.noLevel {
						s.srv.cfg.PolicyParams.Name = ""
					}
					path, form := routeAssign, flows[flow]
					if form == nil {
						ga := idleAssignment(s, "team-b", "long") // 24h
						if tt.noLevel {                           // the page refuses to add days then: what it would say
							q := s.srv.addedCost(t.Context(), userFlow(ga), ga, nsLevel{from: reservation.DurationFromReserved}, 1)
							if lines := s.srv.costLines(t.Context(), q, now); strings.Join(lines, " ") != want {
								t.Errorf("want %q, lines %q", want, lines)
							}
							return
						}
						path, form = "/namespaces/team-b/assignments/long/extend", extendForm(ga, "1")
					}
					writes := func() int { return len(s.kube.created) + len(s.kube.patches) }
					rec := s.postForm(t, path, "alice", form, true)
					text := pageText(rec.Body.String())
					if want == atOnce {
						if rec.Code != http.StatusSeeOther || writes() != 1 {
							t.Errorf("not written at once: %d, %s", rec.Code, text)
						}
						return
					}
					if writes() != 0 || !strings.Contains(text, want) || want == costUnknown && strings.Contains(text, "EUR") {
						t.Fatalf("%d writes, want %q: %s", writes(), want, text)
					}
					if rec = s.postForm(t, path, "alice", confirmed(t, rec.Body.String()), true); rec.Code != http.StatusSeeOther || writes() != 1 {
						t.Errorf("the confirmation: %d, %d writes, %s", rec.Code, writes(), pageText(rec.Body.String()))
					}
				})
			}
		}
	}
}

// TestAddDaysAfterAnEarlierEnd: a maintenance, cancelled since, left the end of
// a reservation of 3 days after 2. A day more moves it to the 4th: both days
// are asked for, and priced.
func TestAddDaysAfterAnEarlierEnd(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		from   string
		waits  bool
		prices func(now time.Time) []v1alpha1.AppliedPriceWeight
		want   string
	}{
		"held":                     {from: reservation.DurationFromReserved, want: "About 19.20 EUR for 2 days, at today's price. 20 GB slice in SIM-A 80 GB, from "},
		"waits, from the creation": {from: reservation.DurationFromCreation, waits: true, want: "About 19.20 EUR for 2 days, at today's price."},
		"waits, from the hold":     {from: reservation.DurationFromReserved, waits: true, want: "About 9.60 EUR for 1 day, at today's price."},
		"a price on the day in between": {from: reservation.DurationFromCreation, want: "About 4.80 EUR for 2 days. Time without a price yet (36h) is not counted.",
			prices: func(now time.Time) []v1alpha1.AppliedPriceWeight {
				return []v1alpha1.AppliedPriceWeight{price(now.Add(30*time.Hour), "EUR", "0.02"), {EffectiveFrom: metav1.NewTime(now.Add(42 * time.Hour)), Currency: "EUR", CostPerCardHour: "1"}}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			s.srv.cfg.ExpiryGrace = 0
			s.kube.params.Data[reservation.ParamDurationFrom] = tt.from
			now := s.clk.Now()
			prices := []v1alpha1.AppliedPriceWeight{price(now.Add(-1000*time.Hour), "EUR", "0.02")}
			if tt.prices != nil {
				prices = tt.prices(now)
			}
			setPrices(s, prices...)
			ga := reservedAssignment("team-b", "cut", now.Add(-24*time.Hour), now.Add(24*time.Hour))
			ga.Spec.Duration = &metav1.Duration{Duration: 72 * time.Hour}
			if tt.waits {
				ga.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending, ExpiresAt: ga.Status.ExpiresAt}
			}
			s.kube.put(ga)
			rec := s.postForm(t, "/namespaces/team-b/assignments/cut/extend", "alice", extendForm(s.kube.get("team-b", "cut"), "1"), true)
			if text := pageText(rec.Body.String()); len(s.kube.patches) != 0 || !strings.Contains(text, tt.want) {
				t.Fatalf("%d, %d patches, want %q: %s", rec.Code, len(s.kube.patches), tt.want, text)
			}
			if rec = s.postForm(t, "/namespaces/team-b/assignments/cut/extend", "alice", confirmed(t, rec.Body.String()), true); rec.Code != http.StatusSeeOther || len(s.kube.patches) != 1 {
				t.Errorf("the confirmation: %d, %d patches", rec.Code, len(s.kube.patches))
			}
		})
	}
}

// TestCostAfterTheEndDate: the days after the end date are not in the amount,
// but a price that starts in them is named, on Add days, Reserve and a Lifetime.
func TestCostAfterTheEndDate(t *testing.T) {
	t.Parallel()
	const counts, later = " After the end date the GPU still counts until you release it, normally for up to 3 days.", " A later price may apply then."
	reserve := daysForm("team-b", "pool-a", "20Gi", "1")
	for name, tt := range map[string]struct {
		first, then int    // hours from now to the first price in EUR and to a higher one
		currency    string // of the higher one; "": not known
		form        url.Values
		want, not   string
	}{
		"add, higher from the new end":      {first: -1000, then: 47, currency: "EUR", want: counts + later},
		"add, not known after the new end":  {first: -1000, then: 60, want: counts + later},
		"add, higher after those days":      {first: -1000, then: 47 + 72, currency: "EUR", want: counts, not: later},
		"reserve, higher after the end":     {first: -1000, then: 30, currency: "EUR", form: reserve, want: counts + later},
		"a Lifetime, first price today":     {first: 12, form: with(reserve, fieldLifetime, confirmYes), want: "it ends after 1 day like any reservation." + counts, not: later},
		"a Lifetime, higher after that end": {first: -1000, then: 30, currency: "EUR", form: with(reserve, fieldLifetime, confirmYes), want: "it ends after 1 day like any reservation." + counts + later},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t) // the time counts from the creation
			now := s.clk.Now()
			prices := []v1alpha1.AppliedPriceWeight{price(now.Add(time.Duration(tt.first)*time.Hour), "EUR", "0.02")}
			if tt.then != 0 {
				p := price(now.Add(time.Duration(tt.then)*time.Hour), tt.currency, "0.2")
				p.CurrencyUnread = tt.currency == ""
				prices = append(prices, p)
			}
			setPrices(s, prices...)
			path, form := routeAssign, tt.form
			if form == nil { // held for an hour, of 24
				path, form = "/namespaces/team-b/assignments/long/extend", extendForm(idleAssignment(s, "team-b", "long"), "1")
			}
			text := pageText(s.postForm(t, path, "alice", form, true).Body.String())
			if !strings.Contains(text, tt.want) || tt.not != "" && strings.Contains(text, tt.not) {
				t.Errorf("want %q, not %q: %s", tt.want, tt.not, text)
			}
		})
	}
}

// TestCostNamesEveryLaterPrice: a price after hours without one is a later
// price too, for a GPU waited for and for a Lifetime.
func TestCostNamesEveryLaterPrice(t *testing.T) {
	t.Parallel()
	reserve := daysForm("team-b", "pool-a", "20Gi", "1")
	lifetime := with(reserve, fieldLifetime, confirmYes)
	fromCreation := func(s testServer) {
		s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromCreation
	}
	// A slice has a price, then for ten days only a card has one.
	comesBack := func(now time.Time) []v1alpha1.AppliedPriceWeight {
		return []v1alpha1.AppliedPriceWeight{
			price(now.Add(-time.Hour), "EUR", "0.02"),
			{EffectiveFrom: metav1.NewTime(now.Add(240 * time.Hour)), Currency: "EUR", CostPerCardHour: "1"},
			price(now.Add(480*time.Hour), "EUR", "0.2"),
		}
	}
	hours := func(now time.Time, n int) time.Time { return now.Add(time.Duration(n) * time.Hour) }
	const endless = "for up to 3 days. Once approved, it has no end date, and every day you hold the GPU counts."
	for name, tt := range map[string]struct {
		form      url.Values
		setup     func(testServer)
		prices    func(now time.Time) []v1alpha1.AppliedPriceWeight
		want, not string
	}{
		"a Lifetime, a later change after it": {form: lifetime, want: "No end date. A later price may apply.", not: "The price changes on",
			prices: func(now time.Time) []v1alpha1.AppliedPriceWeight {
				return append(comesBack(now), price(hours(now, 720), "EUR", "0.3"))
			}},
		"a Lifetime, no price today": {form: lifetime, want: endless, not: "At most", setup: fromCreation,
			prices: func(now time.Time) []v1alpha1.AppliedPriceWeight {
				return []v1alpha1.AppliedPriceWeight{price(hours(now, 12), "EUR", "0.02")}
			}},
		"a Lifetime, cost units today": {form: lifetime, want: endless, not: "At most", setup: fromCreation,
			prices: func(now time.Time) []v1alpha1.AppliedPriceWeight {
				return []v1alpha1.AppliedPriceWeight{price(hours(now, -1), "", "3"), price(hours(now, 12), "EUR", "0.02")}
			}},
		"a Lifetime, the first price still to come": {form: lifetime, want: "Time without a price yet (12h) is not counted. A later price may apply.",
			prices: func(now time.Time) []v1alpha1.AppliedPriceWeight {
				return []v1alpha1.AppliedPriceWeight{price(now.Add(12*time.Hour), "EUR", "0.02"), price(now.Add(240*time.Hour), "EUR", "0.2")}
			}},
		"a Lifetime, a price that comes back": {form: lifetime, prices: comesBack, want: "No end date. A later price may apply."},
		"none free, a price that comes back":  {form: reserve, setup: noFreeSlice, prices: comesBack, want: "If you wait for the GPU, a later price may apply."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromReserved
			if tt.setup != nil {
				tt.setup(s)
			}
			setPrices(s, tt.prices(s.clk.Now())...)
			if text := pageText(s.postForm(t, routeAssign, "alice", tt.form, true).Body.String()); !strings.Contains(text, tt.want) || tt.not != "" && strings.Contains(text, tt.not) {
				t.Errorf("want %q, not %q: %s", tt.want, tt.not, text)
			}
		})
	}
}

// TestAddDaysOfCards: whole cards that were held are billed with the card
// memory of their record, whatever the pool's is now; without a record that
// can be read there is no amount.
func TestAddDaysOfCards(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		recorded, cardPrice string // the record's memory, "" for none
		cards               int32
		waits, failed       bool // never held; the record cannot be read
		units               bool
		want                string // "": no page
	}{
		"another card memory now":     {recorded: "80Gi", cards: 1, want: "About 19.20 EUR for 1 day"},
		"two cards":                   {recorded: "160Gi", cards: 2, want: "About 38.40 EUR for 1 day"},
		"a price for each card":       {recorded: "80Gi", cards: 1, cardPrice: "0.5", want: "About 12.00 EUR for 1 day"},
		"no record yet":               {cards: 1, want: costUnknown},
		"no record, cost units":       {cards: 1, units: true},
		"the record cannot be read":   {recorded: "80Gi", cards: 1, failed: true, want: costUnknown},
		"not held yet: the pool's is": {cards: 1, waits: true, want: "About 9.60 EUR for 1 day"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := wholeCardServer(t)
			s.kube.params.Data[reservation.ParamDurationFrom] = reservation.DurationFromReserved
			p := price(s.clk.Now().Add(-1000*time.Hour), "EUR", "0.01")
			if p.CostPerCardHour = tt.cardPrice; tt.units {
				p.Currency = ""
			}
			setPrices(s, p)
			changePool(s, "pool-a", func(gp *v1alpha1.GPUPool) { q := qty("40Gi"); gp.Status.CardMemory = &q })
			ga := idleAssignment(s, "team-b", "cards")
			ga.Spec.Memory, ga.Spec.Cards = nil, &tt.cards
			if tt.waits {
				ga.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending}
			}
			mem := &billing.Memory{}
			if tt.recorded != "" {
				q := qty(tt.recorded)
				if _, err := mem.Put(t.Context(), billing.Record{UID: ga.UID, Namespace: ga.Namespace, Name: ga.Name, Pool: ga.Spec.Pool, Memory: q.Value(), Cards: tt.cards}); err != nil {
					t.Fatal(err)
				}
			}
			s.srv.billing = mem
			if tt.failed {
				s.srv.billing = &failingStore{}
			}
			q := s.srv.addedCost(t.Context(), userFlow(ga), ga, nsLevel{name: "default", judged: true, from: reservation.DurationFromReserved}, 1)
			lines := s.srv.costLines(t.Context(), q, s.clk.Now())
			if (len(lines) == 0) != (tt.want == "") || len(lines) > 0 && !strings.HasPrefix(lines[0], tt.want) {
				t.Errorf("want %q, lines %q", tt.want, lines)
			}
		})
	}
}

// TestReserveCostNeedsTheLevel: an installation without policy parameters
// does not tell the namespace's level, whose factor may double the price: no
// amount, and the request still goes through once confirmed.
func TestReserveCostNeedsTheLevel(t *testing.T) {
	t.Parallel()
	s := costServer(t)
	s.srv.cfg.PolicyParams.Name = ""
	p := price(s.clk.Now().Add(-time.Hour), "EUR", "0.02")
	p.LevelFactors = []v1alpha1.LevelFactor{{Level: "default", Factor: "2"}}
	setPrices(s, p)
	rec := s.postForm(t, routeAssign, "alice", url.Values{fieldNamespace: {"team-b"}, fieldPool: {"pool-a"}, fieldSize: {"20Gi"}, fieldDuration: {"24h"}}, true)
	if text := pageText(rec.Body.String()); !strings.Contains(text, costUnknown) || strings.Contains(text, "EUR") || len(s.kube.created) != 0 {
		t.Fatalf("%d, %d created: %s", rec.Code, len(s.kube.created), text)
	}
	if rec = s.postForm(t, routeAssign, "alice", confirmed(t, rec.Body.String()), true); rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
		t.Errorf("the confirmation: %d %s", rec.Code, pageText(rec.Body.String()))
	}
}

// TestAddDaysPayerUnknown: what decides the team's price is not known, or the
// pool did not take the reservation yet: no amount, never the full price.
func TestAddDaysPayerUnknown(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change func(testServer, *v1alpha1.GPUReservation)
		judged bool
		known  bool
	}{
		"all known":                  {judged: true, known: true},
		"the level not judged":       {},
		"the namespace not read":     {judged: true, change: func(s testServer, _ *v1alpha1.GPUReservation) { delete(s.kube.namespaces, "team-b") }},
		"the reservation not judged": {judged: true, change: func(_ testServer, ga *v1alpha1.GPUReservation) { ga.Status = v1alpha1.GPUReservationStatus{} }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			ga := idleAssignment(s, "team-b", "long")
			setPrices(s, price(s.clk.Now().Add(-1000*time.Hour), "EUR", "0.02"))
			if tt.change != nil {
				tt.change(s, ga)
			}
			q := s.srv.addedCost(t.Context(), userFlow(ga), ga, nsLevel{name: "default", judged: tt.judged}, 2)
			lines := s.srv.costLines(t.Context(), q, s.clk.Now())
			if tt.known != (len(lines) == 2) || !tt.known && !slices.Equal(lines, []string{costUnknown}) {
				t.Errorf("lines %q", lines)
			}
		})
	}
}

// openToAI switches the option on or off and opens pools to it, for the
// pages and the writes.
func openToAI(s testServer, on string, pools ...string) {
	s.kube.mu.Lock()
	s.kube.params.Data[hwprofile.ParamProfiles] = on
	s.kube.mu.Unlock()
	for _, p := range pools {
		setPoolSpec(s, p, func(sp *v1alpha1.GPUPoolSpec) { sp.OpenShiftAI = true })
		changePool(s, p, func(gp *v1alpha1.GPUPool) { gp.Spec.OpenShiftAI = true })
	}
}

// TestOpenShiftAIBoxShown: the box is offered, unchecked, only with the
// option on and an open pool the team can take; else no word of it.
func TestOpenShiftAIBoxShown(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		prepare func(testServer)
		shown   bool
	}{
		"an open pool":            {func(s testServer) { openToAI(s, "true", "pool-a") }, true},
		"the option off":          {func(s testServer) { openToAI(s, "false", "pool-a") }, false},
		"the option not set":      {func(s testServer) { openToAI(s, "", "pool-a") }, false},
		"the option not readable": {func(s testServer) { openToAI(s, "maybe", "pool-a") }, false},
		"no open pool":            {func(s testServer) { openToAI(s, "true") }, false},
		"an open pool closed to the team": {func(s testServer) {
			openToAI(s, "true", "pool-a")
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Enabled = new(false) })
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			tt.prepare(s)
			body := s.do("GET", "/assign?namespace=team-b", "alice").Body.String()
			if got := strings.Contains(body, "OpenShift AI"); got != tt.shown {
				t.Fatalf("the page speaks of OpenShift AI: %v, want %v", got, tt.shown)
			}
			if tt.shown && (!strings.Contains(body, `name="openshiftai" value="yes" aria-describedby`) || !strings.Contains(pageText(body), "Works with: ")) {
				t.Errorf("the box is not there, or is checked:\n%s", pageText(body))
			}
		})
	}
}

// TestOpenShiftAIBoxWritten: the mark is written only when the box is
// checked, also through the page of the cost, and only for a pool that is
// open when the reservation is written.
func TestOpenShiftAIBoxWritten(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		prepare func(testServer)
		between func(testServer) // after the page of the cost was shown
		form    []string
		priced  bool
		code    int
		marked  bool
		text    string
	}{
		"checked":            {form: []string{fieldOpenShiftAI, confirmYes}, code: 303, marked: true},
		"not checked":        {code: 303},
		"checked and priced": {form: []string{fieldOpenShiftAI, confirmYes}, priced: true, code: 303, marked: true},
		"another value":      {form: []string{fieldOpenShiftAI, "true"}, code: 303},
		"a pool not open": {form: []string{fieldOpenShiftAI, confirmYes, fieldPool, "pool-b", fieldSize, "20Gi"}, code: 422,
			text: "is not open to OpenShift AI. Choose a size of "},
		"closed meanwhile": {prepare: func(s testServer) {
			changePool(s, "pool-a", func(gp *v1alpha1.GPUPool) { gp.Spec.OpenShiftAI = false })
		}, form: []string{fieldOpenShiftAI, confirmYes}, code: 422, text: "is not open to OpenShift AI."},
		"closed after the cost was shown": {between: func(s testServer) {
			changePool(s, "pool-a", func(gp *v1alpha1.GPUPool) { gp.Spec.OpenShiftAI = false })
		}, form: []string{fieldOpenShiftAI, confirmYes}, priced: true, code: 422, text: "is not open to OpenShift AI."},
		"switched off after the cost was shown": {between: func(s testServer) { openToAI(s, "false") }, form: []string{fieldOpenShiftAI, confirmYes}, priced: true, code: 422,
			text: "OpenShift AI support is off."},
		"switched off meanwhile": {prepare: func(s testServer) { openToAI(s, "false") }, form: []string{fieldOpenShiftAI, confirmYes}, code: 422,
			text: "OpenShift AI support is off."},
		"the pool not readable": {prepare: func(s testServer) { s.kube.poolGetErr = errors.New("no answer") }, form: []string{fieldOpenShiftAI, confirmYes}, code: 503},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			openToAI(s, "true", "pool-a")
			if tt.priced {
				setPrices(s, price(s.clk.Now().Add(-time.Hour), "EUR", "0.02"))
			}
			if tt.prepare != nil {
				tt.prepare(s)
			}
			rec := s.postForm(t, routeAssign, "alice", with(daysForm("team-b", "pool-a", "20Gi", "3"), tt.form...), true)
			if tt.between != nil {
				tt.between(s)
			}
			if tt.priced {
				rec = s.postForm(t, routeAssign, "alice", confirmed(t, rec.Body.String()), true)
			}
			text := pageText(rec.Body.String())
			if rec.Code != tt.code || !strings.Contains(text, tt.text) {
				t.Fatalf("%d, want %d with %q: %s", rec.Code, tt.code, tt.text, text)
			}
			if tt.code != 303 {
				if len(s.kube.created) != 0 {
					t.Error("a refused request was created")
				}
				if name == "a pool not open" && !strings.Contains(rec.Body.String(), `name="openshiftai" value="yes" checked`) {
					t.Error("the form shown again lost the choice")
				}
				return
			}
			if len(s.kube.created) != 1 || s.kube.created[0].Spec.OpenShiftAI != tt.marked {
				t.Errorf("created %+v, want the mark %v", s.kube.created, tt.marked)
			}
		})
	}
}

// TestOpenShiftAILine: My reservations says in one line where a marked
// reservation stands with OpenShift AI, and nothing of one that is not.
func TestOpenShiftAILine(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		unmarked bool
		status   metav1.ConditionStatus
		reason   string
		want     string
	}{
		"ready":              {status: "True", reason: v1alpha1.ReasonProfileReady, want: "In OpenShift AI, choose the hardware profile GPU reservation long for your workbench or model server."},
		"no condition yet":   {want: "The hardware profile is being prepared."},
		"pending":            {status: "False", reason: v1alpha1.ReasonProfilePending, want: "The hardware profile is being prepared."},
		"no GPU yet":         {status: "False", reason: v1alpha1.ReasonProfileNotReserved, want: "Offered as soon as the reservation has its GPU."},
		"ended":              {status: "False", reason: v1alpha1.ReasonProfileEnded, want: "The reservation has ended, so OpenShift AI no longer offers it."},
		"off":                {status: "False", reason: v1alpha1.ReasonOptionOff, want: "OpenShift AI support is off: ask your administrator. You keep the GPU, and running work goes on."},
		"pool":               {status: "False", reason: v1alpha1.ReasonProfilePoolNotOpen, want: "is not open to OpenShift AI: ask your administrator."},
		"kueue":              {status: "False", reason: v1alpha1.ReasonKueueProject, want: "Kueue manages this project"},
		"name taken":         {status: "False", reason: v1alpha1.ReasonProfileNameTaken, want: "already has another hardware profile with that name"},
		"write failed":       {status: "False", reason: v1alpha1.ReasonProfileWriteFailed, want: "This is tried again by itself."},
		"unknown":            {status: "False", reason: "SomethingNew", want: "Not offered now."},
		"not marked":         {unmarked: true},
		"no longer marked":   {unmarked: true, status: "False", reason: v1alpha1.ReasonNotMarked},
		"ready, not renewed": {status: "Unknown", reason: v1alpha1.ReasonProfileReady, want: "Not offered now."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			ga := idleAssignment(s, "team-b", "long")
			ga.Spec.OpenShiftAI = !tt.unmarked
			if tt.status != "" {
				ga.Status.Conditions = append(ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionOpenShiftAIReady, Status: tt.status, Reason: tt.reason,
					Message: "<b>the controller's words</b>"})
			}
			s.kube.put(ga)
			block := assignmentOf(t, namespacesBody(t, s), "team-b", "long")
			text := strings.Join(strings.Fields(strings.ReplaceAll(html.UnescapeString(textOf(block)), nbsp, " ")), " ")
			if tt.want == "" {
				if strings.Contains(block, "OpenShift AI") {
					t.Errorf("an unmarked reservation speaks of OpenShift AI: %s", text)
				}
				return
			}
			if !strings.Contains(text, tt.want) || strings.Contains(text, "the controller's words") {
				t.Errorf("want %q: %s", tt.want, text)
			}
		})
	}
}
