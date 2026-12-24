package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// teamServer holds GPUTeams as the API server does: a status patch lands on
// the version it was based on, or on any when it does not lock.
type teamServer struct {
	client.Client // only what is below is used
	teams         map[string]*v1alpha1.GPUTeam
	// answer is what the status patches get, without landing; nil: they land.
	answer error
	// onPatch is called before a status patch.
	onPatch func(locked bool)
	patches int
	// unread fails every read of a GPUTeam.
	unread error
}

func newTeamServer(teams ...*v1alpha1.GPUTeam) *teamServer {
	s := &teamServer{teams: map[string]*v1alpha1.GPUTeam{}}
	for _, gt := range teams {
		gt.ResourceVersion = "1"
		s.teams[gt.Name] = gt
	}
	return s
}

func (s *teamServer) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *v1alpha1.GPUTeam:
		if s.unread != nil {
			return s.unread
		}
		gt, ok := s.teams[key.Name]
		if !ok {
			return apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("gputeams").GroupResource(), key.Name)
		}
		gt.DeepCopyInto(o)
	case *v1alpha1.GPUPool:
		return apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("gpupools").GroupResource(), key.Name)
	default:
		return fmt.Errorf("unexpected Get of a %T", obj)
	}
	return nil
}

func (s *teamServer) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	l, ok := list.(*v1alpha1.GPUTeamList)
	if !ok {
		return fmt.Errorf("unexpected List of a %T", list)
	}
	for _, gt := range s.teams {
		l.Items = append(l.Items, *gt.DeepCopy())
	}
	return nil
}

func (s *teamServer) Status() client.SubResourceWriter { return teamServerStatus{s: s} }

type teamServerStatus struct {
	client.SubResourceWriter
	s *teamServer
}

func (w teamServerStatus) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
	sent, ok := obj.(*v1alpha1.GPUTeam)
	if !ok {
		return errors.New("not a GPUTeam")
	}
	raw, err := patch.Data(obj)
	if err != nil {
		return err
	}
	locked := strings.Contains(string(raw), "resourceVersion")
	if w.s.onPatch != nil {
		w.s.onPatch(locked)
	}
	w.s.patches++
	if w.s.answer != nil {
		return w.s.answer
	}
	cur := w.s.teams[sent.Name]
	if locked && sent.ResourceVersion != cur.ResourceVersion {
		return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("gputeams").GroupResource(), sent.Name, errors.New("changed"))
	}
	stored := sent.DeepCopy()
	stored.ResourceVersion = cur.ResourceVersion + "+"
	// Times in whole seconds, as the API server keeps them.
	raw, err = json.Marshal(stored)
	if err != nil {
		return err
	}
	back := &v1alpha1.GPUTeam{}
	if err := json.Unmarshal(raw, back); err != nil {
		return err
	}
	w.s.teams[sent.Name] = back
	return nil
}

func discountedTeam(name string, discounts ...v1alpha1.TeamDiscount) *v1alpha1.GPUTeam {
	return &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1}, Spec: v1alpha1.GPUTeamSpec{Team: name, Enabled: true, Discounts: discounts}}
}

func percentFrom(percent string, from time.Time) v1alpha1.TeamDiscount {
	return v1alpha1.TeamDiscount{From: metav1.NewTime(from), Percent: percent}
}

// passOf is one pass of a publisher over the team as cached shows it.
func passOf(p *TeamPublisher, cached *v1alpha1.GPUTeam) error {
	return p.writeTeamStatus(context.Background(), cached.DeepCopy(), *cached.Status.DeepCopy())
}

func discountPublisher(s *teamServer, now *time.Time) *TeamPublisher {
	p := NewTeamPublisher(nil, s, policyParamsKey)
	p.prices = &SizesPublisher{now: func() time.Time { return *now }}
	return p
}

// appliedText is the applied discounts as "percent@hours from t0".
func appliedText(gt *v1alpha1.GPUTeam, t0 time.Time) []string {
	var out []string
	for _, a := range gt.Status.AppliedDiscounts {
		out = append(out, fmt.Sprintf("%s@%g", a.Percent, a.EffectiveFrom.Sub(t0).Hours()))
	}
	return out
}

// TestAppliedDiscounts: a discount is applied from the later of its date and
// its first sighting, follows the spec until then and is frozen after; an
// edit then is ignored and said. A pass that sees nothing new writes nothing.
func TestAppliedDiscounts(t *testing.T) {
	t0 := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	hour := func(n float64) time.Time { return t0.Add(time.Duration(n * float64(time.Hour))) }
	now := t0
	s := newTeamServer(discountedTeam("red", percentFrom("10", hour(-5)), percentFrom("20", hour(2))))
	p := discountPublisher(s, &now)
	for _, step := range []struct {
		name   string
		at     float64
		spec   []v1alpha1.TeamDiscount // nil: unchanged
		want   []string
		reason string
	}{
		{"first seen", 0, nil, []string{"10@0", "20@2"}, v1alpha1.ReasonDiscountsApplied},
		{"the one to come edited, with a fraction of a second", 1, []v1alpha1.TeamDiscount{percentFrom("10", hour(-5)), percentFrom("25", hour(2).Add(300*time.Millisecond))},
			[]string{"10@0", "25@2"}, v1alpha1.ReasonDiscountsApplied},
		{"edited once in force", 3, []v1alpha1.TeamDiscount{percentFrom("10", hour(-5)), percentFrom("90", hour(2))},
			[]string{"10@0", "25@2"}, v1alpha1.ReasonAppliedDiscountChanged},
		{"removed once in force", 4, []v1alpha1.TeamDiscount{percentFrom("10", hour(-5))}, []string{"10@0", "25@2"}, v1alpha1.ReasonAppliedDiscountChanged},
		{"ended by 0", 5, []v1alpha1.TeamDiscount{percentFrom("25", hour(2)), percentFrom("0", hour(4.5))}, []string{"10@0", "25@2", "0@5"}, v1alpha1.ReasonDiscountsApplied},
		{"the old ones removed", 6, []v1alpha1.TeamDiscount{percentFrom("0", hour(4.5))}, []string{"10@0", "25@2", "0@5"}, v1alpha1.ReasonDiscountsApplied},
	} {
		now = hour(step.at)
		if step.spec != nil {
			s.teams["red"].Spec.Discounts = step.spec
		}
		if err := passOf(p, s.teams["red"]); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		gt := s.teams["red"]
		if got := appliedText(gt, t0); !slices.Equal(got, step.want) {
			t.Errorf("%s: %q, want %q", step.name, got, step.want)
		}
		if c := meta.FindStatusCondition(gt.Status.Conditions, v1alpha1.GPUTeamDiscountsApplied); c == nil || c.Reason != step.reason ||
			strings.ContainsAny(c.Message, "%") {
			t.Errorf("%s: condition %+v, want %s", step.name, c, step.reason)
		}
		patches := s.patches
		now = now.Add(time.Minute)
		if err := passOf(p, gt); err != nil || s.patches != patches {
			t.Errorf("%s: the next pass writes again (err %v)", step.name, err)
		}
	}
	plain := newTeamServer(discountedTeam("blue"))
	if err := passOf(discountPublisher(plain, &now), plain.teams["blue"]); err != nil || plain.patches != 0 {
		t.Errorf("a team without a discount: %d writes, %v", plain.patches, err)
	}
}

// TestDiscountWritesShareThePriceLock: a first sighting is dated and written
// under the lock of the live reads and the optimistic lock, so a stale cache
// dates nothing again; a change of anything else takes neither.
func TestDiscountWritesShareThePriceLock(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	s := newTeamServer(discountedTeam("red", percentFrom("10", now.Add(-time.Hour))))
	p := discountPublisher(s, &now)
	free := func() bool {
		if !p.prices.pricing.TryRLock() {
			return false
		}
		p.prices.pricing.RUnlock()
		return true
	}
	stale := s.teams["red"].DeepCopy()
	s.onPatch = func(locked bool) {
		if !locked || free() {
			t.Errorf("a discount is written with the optimistic lock %v, and a live read could run %v", locked, free())
		}
	}
	if err := passOf(p, stale); err != nil || !free() {
		t.Fatalf("err %v, lock free %v", err, free())
	}
	first := s.teams["red"].Status.AppliedDiscounts[0].EffectiveFrom
	now = now.Add(time.Hour)
	if err := passOf(p, stale); !apierrors.IsConflict(err) {
		t.Errorf("a pass from a stale cache: %v, want a conflict", err)
	}
	if got := s.teams["red"].Status.AppliedDiscounts[0].EffectiveFrom; !got.Equal(&first) {
		t.Errorf("first sighting moved from %s to %s", first, got)
	}
	s.onPatch = func(locked bool) {
		if locked || !free() {
			t.Errorf("a change of use is written with the optimistic lock %v, and holds the releases back %v", locked, !free())
		}
	}
	gt := s.teams["red"].DeepCopy()
	want := *gt.Status.DeepCopy()
	want.NamespaceCount = 7
	if err := p.writeTeamStatus(context.Background(), gt, want); err != nil {
		t.Error(err)
	}
}

// TestDiscountDatesNeverGoBack: a discount to come that a record took before
// the clock was set back is in force: an edit no longer changes it, whether
// this process or the ledger knows it.
func TestDiscountDatesNeverGoBack(t *testing.T) {
	date := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	for _, known := range []string{"read by this process", "in the ledger", ""} {
		now := date.Add(-time.Hour)
		s := newTeamServer(discountedTeam("red", percentFrom("10", date)))
		p := discountPublisher(s, &now)
		if err := passOf(p, s.teams["red"]); err != nil {
			t.Fatal(err)
		}
		switch known {
		case "read by this process":
			if err := p.prices.readDiscounts(context.Background(), s, &billing.Tariff{}, date, true, "red"); err != nil {
				t.Fatal(err)
			}
		case "in the ledger":
			ledger := &billing.Ledger{}
			ledger.Set(billing.Record{UID: "u", Pool: "red", Intervals: []billing.Interval{{Attrs: billing.Attrs{Team: "red", Weights: billing.Weights{DiscountFrom: date}}, Start: date}}})
			p.prices.lastPrice = lastTaken(ledger)
		}
		now = date.Add(-time.Second)
		s.teams["red"].Spec.Discounts[0].Percent = "90"
		if err := passOf(p, s.teams["red"]); err != nil {
			t.Fatal(err)
		}
		want := "10"
		if known == "" {
			want = "90" // no record took it: it follows the spec until its date
		}
		if got := s.teams["red"].Status.AppliedDiscounts[0].Percent; got != want {
			t.Errorf("%q: %s, want %s", known, got, want)
		}
	}
}

// TestDiscountOfAGPUTeamMadeAgain: a record that saw the GPUTeam gone takes
// the discount of the new one, also when that is dated in the same second: the
// clock was set back in between, or the two were as close.
func TestDiscountOfAGPUTeamMadeAgain(t *testing.T) {
	t0 := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	price := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1"}, EffectiveFrom: metav1.NewTime(t0.Add(-time.Hour))}
	for _, back := range []time.Duration{0, 5 * time.Second, 10 * time.Minute} {
		for _, inLedger := range []bool{true, false} { // the record can be on its way to it
			now := t0
			made := func() *v1alpha1.GPUTeam { return discountedTeam("red", percentFrom("20", t0.Add(-time.Hour))) }
			s := newTeamServer(made())
			p := discountPublisher(s, &now)
			ledger := &billing.Ledger{}
			p.prices.lastPrice = lastTaken(ledger)
			rec := billing.Record{UID: "u", Pool: "pool-x", Memory: 1 << 30}
			look := func(at time.Time) {
				t.Helper()
				now = at
				tariff := billing.NewTariff([]v1alpha1.AppliedPriceWeight{price})
				if err := p.prices.readDiscounts(context.Background(), s, tariff, now, true, "red"); err != nil {
					t.Fatal(err)
				}
				rec, _ = billing.Next(rec, billing.Observation{Now: now, Holding: true, HeldSince: t0, AttrsKnown: true,
					Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed}, Tariff: tariff})
				if inLedger {
					ledger.Set(rec)
				}
			}
			pass := func(at time.Time) {
				t.Helper()
				now = at
				if err := passOf(p, s.teams["red"]); err != nil {
					t.Fatal(err)
				}
			}
			pass(t0)
			look(t0.Add(time.Minute))
			delete(s.teams, "red")
			gone := t0.Add(time.Hour)
			look(gone)
			s.teams["red"] = made()
			s.teams["red"].ResourceVersion = "new"
			pass(gone.Add(-back))
			if !inLedger && back > 0 {
				continue // dated before the record's date: nothing knew that date then
			}
			pass(gone.Add(time.Hour))
			look(gone.Add(time.Hour))
			if got := rec.Intervals[len(rec.Intervals)-1].Weights; got.Discount == nil || got.Discount.String() != "20" {
				t.Errorf("clock back %s, record in the ledger %v: %+v, want the 20 %% of the new GPUTeam", back, inLedger, rec.Intervals)
			}
		}
	}
}

// TestDiscountOfADeletedGPUTeam: a discount of all starts at 13:00 and its
// GPUTeam is deleted at 14:00, while one clock is wrong until 16:00. The hours
// between are still free: the record, behind, had not reached that date. Made
// again at 15:00 with 50 %, the new one counts from when it is seen.
func TestDiscountOfADeletedGPUTeam(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	price := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1"}, EffectiveFrom: metav1.NewTime(day)}
	clocks := map[string]twoClocks{"right": {}}
	maps.Copy(clocks, wrongClocks)
	for name, wrong := range clocks {
		for _, again := range []bool{false, true} {
			c := newClockedTeam(t, percentFrom("100", hour(13)))
			c.pass(hour(7))
			rec := billing.Record{UID: "u", Pool: "pool-x", Memory: 1 << 30}
			look := func(h int, end bool) {
				t.Helper()
				c.now = hour(h)
				tariff := billing.NewTariff([]v1alpha1.AppliedPriceWeight{price})
				if err := c.p.prices.readDiscounts(context.Background(), c.s, tariff, c.now, true, "red"); err != nil {
					t.Fatal(err)
				}
				o := billing.Observation{Now: hour(h).Add(min(c.node, c.server, 0)), NowUnknown: c.undated, Holding: true, HeldSince: hour(8), AttrsKnown: true,
					Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed}, Tariff: tariff}
				if c.node != c.server {
					o.NowLatest = hour(h).Add(max(c.node, c.server, 0))
				}
				if end {
					o.Holding, o.Released, o.HeldSince = false, true, o.Now
				}
				rec, _ = billing.Next(rec, o)
			}
			look(8, false)
			c.twoClocks = wrong
			look(12, false)
			look(13, false)
			delete(c.s.teams, "red")
			look(14, false)
			if again {
				c.s.teams["red"] = discountedTeam("red", percentFrom("50", hour(6)))
				c.s.teams["red"].ResourceVersion = "new"
				c.pass(hour(15))
			}
			look(15, false)
			c.twoClocks = twoClocks{}
			if again {
				c.pass(hour(16))
			}
			look(16, false)
			look(20, true)
			cost, _ := strconv.ParseFloat(billing.Decimal(billing.Figures([]billing.Record{rec}, billing.MonthOf(day), hour(20), nil)[0].Cost), 64)
			right, most := 11.0, 11.0 // 5 h, then 6 h from 14:00
			if again {
				right, most = 8.5, 9 // half from 15:00, or from 16:00 when it had to wait
			}
			if cost > most || name == "right" && cost != right {
				t.Errorf("%s, made again %v: bill %g, want %g, or %g at most; %+v", name, again, cost, right, most, rec.Intervals)
			}
		}
	}
}

// TestDiscountDateWithdrawnBeforeTheDeletion: a team has 50 % off; an entry for
// 13:00 is seen by its record, then withdrawn, and the GPUTeam deleted at 13:50,
// with no record written in between. The date never came, so it bills nothing:
// the team keeps its 50 % until its GPUTeam is seen gone.
func TestDiscountDateWithdrawnBeforeTheDeletion(t *testing.T) {
	day := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	price := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1"}, EffectiveFrom: metav1.NewTime(day)}
	half := percentFrom("50", hour(-9))
	for _, tc := range []struct{ percent, team string }{{"0", "red"}, {"100", "red"}, {"0", "Red_1"}} {
		c := newClockedTeam(t, half, percentFrom(tc.percent, hour(13)))
		c.p.reader = c.s
		c.team().Spec.Team = tc.team // Red_1 can have several GPUTeams
		meta.SetStatusCondition(&c.team().Status.Conditions, metav1.Condition{Type: v1alpha1.GPUTeamUnique, Status: metav1.ConditionTrue,
			Reason: v1alpha1.GPUTeamUnique, LastTransitionTime: metav1.NewTime(hour(-9))})
		c.pass(hour(7))
		rec := billing.Record{UID: "u", Pool: "pool-x", Memory: 1 << 30}
		look := func(at time.Time, end bool) {
			t.Helper()
			c.now = at
			tariff := billing.NewTariff([]v1alpha1.AppliedPriceWeight{price})
			if err := c.p.prices.readDiscounts(context.Background(), c.s, tariff, at, true, tc.team); err != nil {
				t.Fatal(err)
			}
			o := billing.Observation{Now: at, Holding: !end, HeldSince: hour(8), AttrsKnown: true, Attrs: billing.Attrs{Team: tc.team, Kind: v1alpha1.KindTimed}, Tariff: tariff}
			if end {
				o.Released, o.HeldSince = true, at
			}
			rec, _ = billing.Next(rec, o)
		}
		look(hour(8), false)
		look(hour(12), false)
		c.edit([]v1alpha1.TeamDiscount{half})
		c.pass(hour(12).Add(10 * time.Minute))
		delete(c.s.teams, "red") // at 13:50
		look(hour(14), false)
		look(hour(20), true)
		if got := billing.Decimal(billing.Figures([]billing.Record{rec}, billing.MonthOf(day), hour(20), nil)[0].Cost); got != "9.000000" { // 6 h at half, then 6 h
			t.Errorf("%s %% from 13:00, withdrawn, team %s: bill %s, want 9; %+v", tc.percent, tc.team, got, rec.Intervals)
		}
	}
}

// TestReadDiscounts: what a billing record waits for before it takes the
// discounts of a team, and what it takes.
func TestReadDiscounts(t *testing.T) {
	t0 := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	hour := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Hour) }
	applied := func(percent string, from time.Time) v1alpha1.AppliedTeamDiscount {
		return v1alpha1.AppliedTeamDiscount{TeamDiscount: percentFrom(percent, from), EffectiveFrom: metav1.NewTime(from)}
	}
	unique := func(gt *v1alpha1.GPUTeam, status metav1.ConditionStatus, since time.Time) *v1alpha1.GPUTeam {
		gt.Status.Conditions = []metav1.Condition{{Type: v1alpha1.GPUTeamUnique, Status: status, LastTransitionTime: metav1.NewTime(since)}}
		return gt
	}
	named := func(name, team string, ds ...v1alpha1.AppliedTeamDiscount) *v1alpha1.GPUTeam {
		gt := discountedTeam(team)
		gt.Name, gt.Status.AppliedDiscounts = name, ds
		return gt
	}
	for _, tc := range []struct {
		name  string
		teams []*v1alpha1.GPUTeam
		team  string
		want  string // "percent since" at hour 5; "" for nothing off; "wait"
	}{
		{"no GPUTeam", nil, "red", ""},
		{"a valid name needs no condition and nothing is cut", []*v1alpha1.GPUTeam{unique(named("red", "red", applied("10", hour(-9))), metav1.ConditionTrue, hour(3))}, "red", "10 -9"},
		{"another value, alone", []*v1alpha1.GPUTeam{unique(named("a.x", "Team_A", applied("10", hour(-9))), metav1.ConditionTrue, hour(3)), named("red", "red")}, "Team_A", "10 3"},
		{"another value, not judged yet", []*v1alpha1.GPUTeam{named("a.x", "Team_A", applied("10", hour(-9)))}, "Team_A", "wait"},
		{"another value, the second one gone but not judged yet", []*v1alpha1.GPUTeam{unique(named("a.x", "Team_A", applied("10", hour(-9))), metav1.ConditionFalse, hour(3))}, "Team_A", "wait"},
		{"two, the smaller percent since the later judgement", []*v1alpha1.GPUTeam{
			unique(named("a.x", "Team_A", applied("10", hour(-9))), metav1.ConditionFalse, hour(3)),
			unique(named("b.x", "Team_A", applied("30", hour(-9))), metav1.ConditionFalse, hour(4))}, "Team_A", "10 4"},
		{"two, one without a discount", []*v1alpha1.GPUTeam{
			unique(named("a.x", "Team_A", applied("10", hour(-9))), metav1.ConditionFalse, hour(3)),
			unique(named("b.x", "Team_A"), metav1.ConditionFalse, hour(4))}, "Team_A", "0 4"},
		{"two, one not judged yet", []*v1alpha1.GPUTeam{
			unique(named("a.x", "Team_A", applied("10", hour(-9))), metav1.ConditionFalse, hour(3)), named("b.x", "Team_A")}, "Team_A", "wait"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tariff := &billing.Tariff{}
			err := (&SizesPublisher{}).readDiscounts(context.Background(), newTeamServer(tc.teams...), tariff, hour(5), false, "", tc.team)
			got := ""
			if w, _ := tariff.At(hour(5), billing.Attrs{Team: tc.team}); errors.Is(err, errPricesUnread) {
				got = "wait"
			} else if !w.DiscountFrom.IsZero() {
				got = fmt.Sprintf("0 %g", w.DiscountFrom.Sub(t0).Hours())
				if w.Discount != nil {
					got = fmt.Sprintf("%s %g", w.Discount, w.DiscountFrom.Sub(t0).Hours())
				}
			}
			if got != tc.want {
				t.Errorf("%q (err %v), want %q", got, err, tc.want)
			}
		})
	}
}

// TestLiveDiscountsWaitForAnUncertainWrite: while a write of a discount that
// got no answer may still land, a billing record waits; a refusal is an
// answer, and another version of the GPUTeam ends the wait.
func TestLiveDiscountsWaitForAnUncertainWrite(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		answer error
		waits  bool
	}{
		"no answer": {errors.New("connection reset"), true},
		"refused":   {apierrors.NewForbidden(v1alpha1.GroupVersion.WithResource("gputeams").GroupResource(), "red", errors.New("no")), false},
	} {
		s := newTeamServer(discountedTeam("red", percentFrom("10", now.Add(-time.Hour))))
		p := discountPublisher(s, &now)
		r := &GPUReservationReconciler{sizesPublisher: p.prices, apiReader: s}
		s.answer = tc.answer
		if err := passOf(p, s.teams["red"]); err == nil {
			t.Fatalf("%s: the write succeeded", name)
		}
		if _, err := r.livePrices(context.Background(), "pool-x", now, "red"); errors.Is(err, errPricesUnread) != tc.waits {
			t.Errorf("%s: %v, want a wait %v", name, err, tc.waits)
		}
		s.teams["red"].ResourceVersion = "2"
		if _, err := r.livePrices(context.Background(), "pool-x", now, "red"); err != nil {
			t.Errorf("%s: another version still waits: %v", name, err)
		}
	}
}

// TestBillingWritesAtTheLiveDiscounts: a hold that ended half an hour ago is
// written, by each path that closes one, with the discount that the API server
// shows since an hour ago, while the cache shows none. When it cannot be read
// nothing is written: a closed interval is final, and "not read" is not "none".
func TestBillingWritesAtTheLiveDiscounts(t *testing.T) {
	ctx := testCtx(t)
	base := time.Now().UTC().Truncate(time.Second)
	at := base.Add
	start, date, end := at(-3*time.Hour), at(-time.Hour), at(-30*time.Minute)
	one := billing.Weight(1_000_000)
	price := v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: metav1.NewTime(start), CostPerGBHour: "1"}, EffectiveFrom: metav1.NewTime(start)}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{testTeamKey: "red"}}}
	for path, finish := range map[string]func(*GPUReservationReconciler, *v1alpha1.GPUReservation) error{
		"release": func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) error {
			_, err := r.bill(ctx, ga, ns)
			return err
		},
		"finalizer": func(r *GPUReservationReconciler, ga *v1alpha1.GPUReservation) error { return r.endBilling(ctx, ga) },
		"keeper": func(r *GPUReservationReconciler, _ *v1alpha1.GPUReservation) error {
			(&billingKeeper{r: r, now: func() time.Time { return end }}).run(ctx)
			return nil
		},
	} {
		for _, unread := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, unread %v", path, unread), func(t *testing.T) {
				store, ledger := &billing.Memory{}, &billing.Ledger{}
				rec, err := store.Put(ctx, billing.Record{UID: types.UID("u-" + randomSuffix(t)), Namespace: "ns-gone", Name: "gone", Pool: "pool-x", Memory: 1 << 30,
					Intervals: []billing.Interval{{Start: start, Attrs: billing.Attrs{Team: "red", Kind: v1alpha1.KindTimed, Weights: billing.Weights{PerGBHour: &one, From: start}}}}})
				if err != nil {
					t.Fatal(err)
				}
				if err := ledger.Rebuild(ctx, store, base); err != nil {
					t.Fatal(err)
				}
				known := discountedTeam("red")
				known.Status.AppliedDiscounts = []v1alpha1.AppliedTeamDiscount{{TeamDiscount: percentFrom("50", date), EffectiveFrom: metav1.NewTime(date)}}
				live := newTeamServer(known)
				if unread {
					live.unread = errors.New("injected read failure")
				}
				tp := NewTeamPublisher(nil, nil, policyParamsKey)
				tp.settings.Store(&Settings{Keys: teams.Keys{Team: testTeamKey}})
				buf := &eventBuffer{}
				r := &GPUReservationReconciler{client: &poolView{Client: goneReader{newTeamServer(discountedTeam("red"))}, get: pricedPool(price)},
					apiReader: &poolView{Client: goneReader{live}, get: pricedPool(price)}, sizesPublisher: &SizesPublisher{}, teamPublisher: tp,
					recorder: buf, events: buf, billing: &atomic.Pointer[billingBackend]{}}
				r.billing.Store(&billingBackend{store: store, ledger: ledger})
				ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{UID: rec.UID, Namespace: rec.Namespace, Name: rec.Name},
					Spec: v1alpha1.GPUReservationSpec{Pool: "pool-x", Memory: sliceOf("1Gi")}}
				ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse,
					Reason: v1alpha1.ReasonWaitingForClaimDeletion, LastTransitionTime: metav1.NewTime(end)}}
				ga.Status.PendingCloses = []v1alpha1.PendingClose{{Start: metav1.NewTime(start), End: metav1.NewTime(end), Reason: string(v1alpha1.UsageCloseReleased)}}
				if err := finish(r, ga); path != "keeper" && errors.Is(err, errPricesUnread) != unread {
					t.Fatalf("err %v, want the discounts unread %v", err, unread)
				}
				got, _, err := store.Get(ctx, rec.UID)
				if err != nil {
					t.Fatal(err)
				}
				if unread {
					if len(got.Intervals) != 1 || !got.Intervals[0].Open() {
						t.Errorf("written without the discounts: %+v", got.Intervals)
					}
					return
				}
				wantPercents(t, got, "", "50")
				if len(got.Intervals) == 2 && (!got.Intervals[0].End.Equal(date) || !got.Intervals[1].End.Equal(end)) {
					t.Errorf("intervals %+v, want the discount from %s to %s", got.Intervals, date, end)
				}
			})
		}
	}
}

// goneReader is a server where no reservation and no namespace is left.
type goneReader struct{ *teamServer }

func (g goneReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *v1alpha1.GPUReservation, *corev1.Namespace, *resourcev1.ResourceClaim:
		return apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("gone").GroupResource(), key.Name)
	}
	return g.teamServer.Get(ctx, key, obj, opts...)
}

// TestDiscountsChangedPredicate: the records wake for a discount, for a
// GPUTeam that becomes or stops being the only one of its team, and for one
// deleted; not for a change of use.
func TestDiscountsChangedPredicate(t *testing.T) {
	base := discountedTeam("red")
	change := func(f func(*v1alpha1.GPUTeam)) *v1alpha1.GPUTeam {
		gt := base.DeepCopy()
		f(gt)
		return gt
	}
	p := discountsChangedPredicate()
	for name, tc := range map[string]struct {
		to   *v1alpha1.GPUTeam
		want bool
	}{
		"use": {change(func(gt *v1alpha1.GPUTeam) { gt.Status.NamespaceCount = 3 }), false},
		"discount": {change(func(gt *v1alpha1.GPUTeam) {
			gt.Status.AppliedDiscounts = []v1alpha1.AppliedTeamDiscount{{TeamDiscount: percentFrom("1", time.Now())}}
		}), true},
		"unique": {change(func(gt *v1alpha1.GPUTeam) {
			gt.Status.Conditions = []metav1.Condition{{Type: v1alpha1.GPUTeamUnique, LastTransitionTime: metav1.Now()}}
		}), true},
	} {
		if got := p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: tc.to}); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if !p.Delete(event.DeleteEvent{Object: base}) || p.Create(event.CreateEvent{Object: base}) {
		t.Error("want a deletion passed and a creation not")
	}
}
