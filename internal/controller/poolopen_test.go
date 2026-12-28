package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// openSettings are those of a managed pool that is open to every team, free.
func openSettings(pool string) *v1alpha1.GPUPool {
	free := v1alpha1.PriceWeight{CostPerGBHour: "0", CostPerCardHour: "0"}
	return &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool},
		Spec:   v1alpha1.GPUPoolSpec{DeviceClassName: pool, Enabled: new(true), Default: new(true), Pricing: []v1alpha1.PriceWeight{free}},
		Status: v1alpha1.GPUPoolStatus{AppliedPricing: []v1alpha1.AppliedPriceWeight{{PriceWeight: free}}}}
}

// priced are openSettings with these prices.
func priced(entries ...v1alpha1.AppliedPriceWeight) *v1alpha1.GPUPool {
	gp := openSettings(slotModelPool)
	gp.Status.AppliedPricing = entries
	return gp
}

func priceFrom(at time.Time, gb, card string) v1alpha1.AppliedPriceWeight {
	return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: metav1.NewTime(at), CostPerGBHour: gb, CostPerCardHour: card}, EffectiveFrom: metav1.NewTime(at)}
}

// openingNow is the clock of these tests, midnight of a day.
var openingNow = time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

// opening is placingWorld with that clock and these settings (nil: none), in the
// copy and in the API server.
func opening(t *testing.T, gp *v1alpha1.GPUPool) *nodesWorld {
	n := placingWorld(t)
	n.nodeNow = func() time.Time { return openingNow }
	n.settings(gp)
	n.copy.catchUp(n.slotWorld.memCluster)
	return n
}

// settings puts them in the API server only.
func (n *nodesWorld) settings(gp *v1alpha1.GPUPool) {
	if gp == nil {
		n.drop(openSettings(slotModelPool))
		return
	}
	n.put(gp)
}

func (n *nodesWorld) gate(t *testing.T) poolGate {
	t.Helper()
	g, err := n.poolGate(t.Context(), n.client, n.ga, "")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// TestPoolGate: what the settings of a managed pool must say before it gives
// what a reservation asks.
func TestPoolGate(t *testing.T) {
	before, later := openingNow.Add(-time.Hour), openingNow.Add(time.Hour)
	set := func(gp *v1alpha1.GPUPool, change func(*v1alpha1.GPUPool)) *v1alpha1.GPUPool { change(gp); return gp }
	unread := priceFrom(before, "1", "")
	unread.CurrencyUnread = true
	cards := func(ga *v1alpha1.GPUReservation) { ga.Spec.Memory, ga.Spec.Cards = nil, new(int32(2)) }
	held := func(ga *v1alpha1.GPUReservation) {
		ga.Status.Phase = v1alpha1.PhaseReserved
		ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue}}
	}
	whole := func(gp *v1alpha1.GPUPool) { gp.Spec.Mode = v1alpha1.PoolModeWholeCard }
	for _, tt := range []struct {
		name    string
		gp      *v1alpha1.GPUPool
		ga      func(*v1alpha1.GPUReservation)
		closed  string
		changes time.Time
	}{
		{name: "a price", gp: priced(priceFrom(before, "1", ""))},
		{name: "free", gp: priced(priceFrom(before, "0", ""))},
		{name: "no settings", closed: v1alpha1.ReasonPoolDisabled},
		{name: "settings of another class", gp: set(openSettings(slotModelPool), func(gp *v1alpha1.GPUPool) { gp.Spec.DeviceClassName = "other" }), closed: v1alpha1.ReasonPoolDisabled},
		{name: "enabled left out", gp: set(openSettings(slotModelPool), func(gp *v1alpha1.GPUPool) { gp.Spec.Enabled = nil }), closed: v1alpha1.ReasonPoolDisabled},
		{name: "switched off, no price", gp: set(priced(), func(gp *v1alpha1.GPUPool) { gp.Spec.Enabled = new(false) }), closed: v1alpha1.ReasonPoolDisabled},
		{name: "no price", gp: priced(), closed: v1alpha1.ReasonNoPriceInForce},
		{name: "a price in the spec only", gp: set(openSettings(slotModelPool), func(gp *v1alpha1.GPUPool) { gp.Status.AppliedPricing = nil }), closed: v1alpha1.ReasonNoPriceInForce},
		{name: "a price to come", gp: priced(priceFrom(later, "1", "")), closed: v1alpha1.ReasonNoPriceInForce, changes: later},
		{name: "in the second it starts", gp: priced(priceFrom(openingNow, "1", ""))},
		{name: "a price that ends", gp: priced(priceFrom(before, "1", ""), priceFrom(later, "", "1")), changes: later},
		{name: "currency not known", gp: priced(unread), closed: v1alpha1.ReasonCurrencyUnread},
		{name: "a card price, a size", gp: priced(priceFrom(before, "", "1")), closed: v1alpha1.ReasonNoPriceInForce},
		{name: "a card price, cards", gp: set(priced(priceFrom(before, "", "1")), whole), ga: cards},
		{name: "a memory price, cards", gp: set(priced(priceFrom(before, "1", "")), whole), ga: cards},
		// Refused for its shape, not told to wait for a price.
		{name: "a size asked of whole cards", gp: set(priced(priceFrom(before, "", "1")), whole)},
		// The mode was changed under it: its hours have no price any more.
		{name: "a size held, whole cards now", gp: set(priced(priceFrom(before, "", "1")), whole), ga: held, closed: v1alpha1.ReasonNoPriceInForce},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := opening(t, tt.gp)
			if tt.ga != nil {
				tt.ga(n.ga)
			}
			g := n.gate(t)
			if g.closed != tt.closed || !g.price.Changes.Equal(tt.changes) {
				t.Errorf("closed %q, changes %s; want %q, %s", g.closed, g.price.Changes, tt.closed, tt.changes)
			}
			hand := n.slots
			n.slots = nil
			if g := n.gate(t); g != (poolGate{}) {
				t.Errorf("a pool made by hand: %+v", g)
			}
			n.slots = hand
		})
	}
}

// TestClaimAtTheLastWord: the settings may change between the first look and the
// claim: those the API server has under the pool's lock decide, and what cannot
// be read gives none.
func TestClaimAtTheLastWord(t *testing.T) {
	off := openSettings(slotModelPool)
	off.Spec.Enabled = new(false)
	whole := priced(priceFrom(openingNow.Add(-time.Hour), "", "1"))
	whole.Spec.Mode = v1alpha1.PoolModeWholeCard
	for _, tt := range []struct {
		name         string
		live         *v1alpha1.GPUPool
		fail         bool
		access       v1alpha1.PoolAccess
		noTeams      bool
		teamOff      bool
		ns           func(*nodesWorld) error
		reason, says string
	}{
		{name: "open", live: openSettings(slotModelPool)},
		{name: "switched off since", live: off, reason: v1alpha1.ReasonPoolDisabled, says: "switched off"},
		{name: "the price went since", live: priced(), reason: v1alpha1.ReasonNoPriceInForce, says: "has no price yet. Your request waits. Ask an administrator."},
		{name: "deleted since", reason: v1alpha1.ReasonPoolDisabled, says: "switched off"},
		{name: "not read", fail: true, reason: v1alpha1.ReasonQueued, says: poolUncheckedText},
		{name: "whole cards only since, a size has no price", live: whole, reason: v1alpha1.ReasonQueued, says: poolChangingText},
		{name: "access withdrawn since", live: openSettings(slotModelPool), access: v1alpha1.PoolAccessOff, reason: v1alpha1.ReasonPoolNotOpen, says: "switched it off for the team"},
		{name: "team switched off since", live: openSettings(slotModelPool), teamOff: true, reason: v1alpha1.ReasonTeamDisabled, says: "until it is switched on again"},
		{name: "access not read", live: openSettings(slotModelPool), noTeams: true, reason: v1alpha1.ReasonQueued, says: poolUncheckedText},
		{name: "namespace moved to another team since", live: openSettings(slotModelPool), ns: func(n *nodesWorld) error { n.namespace("u"); return nil },
			reason: v1alpha1.ReasonTeamChanged, says: "moved from team t to team u"},
		{name: "namespace without a team since", live: openSettings(slotModelPool), ns: func(n *nodesWorld) error { n.namespace(""); return nil },
			reason: v1alpha1.ReasonNoTeamLabel, says: "has no team (label " + teams.DefaultTeamKey + ")"},
		{name: "namespace without a level since", live: openSettings(slotModelPool), ns: func(n *nodesWorld) error { n.withoutLevel(); return nil },
			reason: v1alpha1.ReasonPoolNotOpen, says: "has team t but no GPU service level: ask an administrator to set the label " + teams.DefaultLevelKey},
		{name: "namespace not read", live: openSettings(slotModelPool), ns: func(*nodesWorld) error { return errNoAnswer }, reason: v1alpha1.ReasonQueued, says: poolUncheckedText},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := opening(t, openSettings(slotModelPool))
			n.live.teams = func() error {
				if tt.noTeams {
					return errNoAnswer
				}
				if tt.teamOff {
					n.team(false, v1alpha1.PoolAccessOn)
				}
				if tt.access != "" {
					n.access(tt.access) // changed just before; the copy does not know
				}
				return nil
			}
			n.live.fail = func(obj client.Object) error {
				if _, ok := obj.(*corev1.Namespace); ok && tt.ns != nil {
					return tt.ns(n)
				}
				if _, ok := obj.(*v1alpha1.GPUPool); !ok {
					return nil
				}
				if tt.fail {
					return errNoAnswer
				}
				n.settings(tt.live) // changed just before; the copy does not know
				return nil
			}
			c := n.place(t, true)
			if (c != nil) != (tt.reason == "") {
				t.Fatalf("claim made: %v; %+v", c != nil, n.ga.Status.Conditions)
			}
			if n.slot() != "" && c == nil {
				t.Error("the slot was taken for no claim")
			}
			if tt.reason != "" {
				if r := meta.FindStatusCondition(n.ga.Status.Conditions, v1alpha1.ConditionReserved); r == nil || r.Reason != tt.reason || !strings.Contains(r.Message, tt.says) {
					t.Errorf("told %+v, want %s: %s", r, tt.reason, tt.says)
				}
			}
		})
	}
}

// TestClaimByHandAtTheLastWord: in a pool made by hand a team that is switched
// off while its request waits for the pool's lock gets no claim, as the
// controller's copy says; nothing more is asked from the API server.
func TestClaimByHandAtTheLastWord(t *testing.T) {
	for _, off := range []bool{false, true} {
		n := opening(t, openSettings(slotModelPool))
		n.slots, n.cfg.ManagedPools = nil, nil
		team := teamAccessState{status: metav1.ConditionTrue, current: "t"}
		var ns corev1.Namespace
		if err := n.Get(t.Context(), client.ObjectKey{Name: n.ga.Namespace}, &ns); err != nil {
			t.Fatal(err)
		}
		rules := n.poolRules(t.Context(), n.ga, &ns, team)
		n.team(!off, v1alpha1.PoolAccessOn)
		n.copy.catchUp(n.slotWorld.memCluster)
		n.live.teams = func() error { t.Error("the teams are asked from the API server"); return nil }
		n.live.fail = func(obj client.Object) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				t.Error("the namespace is asked from the API server")
			}
			return nil
		}
		claim, _, _, err := n.ensureClaim(t.Context(), n.ga, false, team, true, v1alpha1.PoolModeSliced, nil, &rules)
		if err != nil {
			t.Fatal(err)
		}
		if (claim == nil) != off || (reservedReason(n.ga) == v1alpha1.ReasonTeamDisabled) != off {
			t.Errorf("team off %v: claim made %v, told %q", off, claim != nil, reservedReason(n.ga))
		}
	}
}

// TestLongerAtTheLastWord: more time and a Lifetime are held by the same word;
// one that the copy knows is not asked again, so nothing polls for a price.
func TestLongerAtTheLastWord(t *testing.T) {
	n := opening(t, openSettings(slotModelPool))
	n.ga.Status.Device = "gpu-0"
	open := poolRulesState{settings: n.teamPublisher.Settings(), access: pools.Access{Open: true}, team: "t", facts: pools.LevelFacts{Level: teams.DefaultLevels()[0]}}
	closed := open
	closed.gate.closed = v1alpha1.ReasonNoPriceInForce
	if got := n.longerHold(t.Context(), n.ga, open); got != "" {
		t.Errorf("open: held by %q", got)
	}
	n.settings(priced())
	if got, want := n.longerHold(t.Context(), n.ga, open), "pool "+slotModelPool+" has no price in force"; got != want {
		t.Errorf("held by %q, want %q", got, want)
	}
	if got := n.longerHold(t.Context(), n.ga, closed); got != "" {
		t.Errorf("closed in the copy: held by %q too", got)
	}
	n.live.fail = func(obj client.Object) error {
		if _, ok := obj.(*v1alpha1.GPUPool); ok {
			return errNoAnswer
		}
		return nil
	}
	if got := n.longerHold(t.Context(), n.ga, open); got != poolUncheckedHold {
		t.Errorf("not read: held by %q", got)
	}
	rules := poolRulesState{gate: poolGate{closed: v1alpha1.ReasonNoPriceInForce}, access: pools.Access{Open: true}}
	if got := renewalBlocker("p", teamAccessState{status: metav1.ConditionTrue}, false, rules); got != "pool p has no price in force" {
		t.Errorf("a Lifetime waits because %q", got)
	}
	rules.access, rules.team = pools.Access{Why: v1alpha1.UsageAccessNotGranted}, "t"
	if got := renewalBlocker("p", teamAccessState{status: metav1.ConditionTrue}, false, rules); got != "pool p is not open to team t (NotGranted)" {
		t.Errorf("of a team without access a Lifetime waits because %q", got)
	}
}

// deadlinesReader keeps the deadlines of the reads.
type deadlinesReader struct {
	client.Reader
	reads int
	ends  map[time.Time]bool
}

func (d *deadlinesReader) note(ctx context.Context) {
	end, _ := ctx.Deadline()
	d.reads++
	d.ends[end] = true
}

func (d *deadlinesReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	d.note(ctx)
	return d.Reader.Get(ctx, key, obj, opts...)
}

func (d *deadlinesReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	d.note(ctx)
	return d.Reader.List(ctx, list, opts...)
}

// TestLongerHasOneDeadline: the pool's lock is held for one slotTimeout at the
// most, however many reads the last word takes.
func TestLongerHasOneDeadline(t *testing.T) {
	n := opening(t, openSettings(slotModelPool))
	n.ga.Status.Device = "gpu-0"
	reads := &deadlinesReader{Reader: n.slots.live, ends: map[time.Time]bool{}}
	n.slots.live = reads
	open := poolRulesState{settings: n.teamPublisher.Settings(), access: pools.Access{Open: true}, team: "t", facts: pools.LevelFacts{Level: teams.DefaultLevels()[0]}}
	if got := n.longerHold(t.Context(), n.ga, open); got != "" {
		t.Errorf("held by %q", got)
	}
	if reads.reads < 4 || len(reads.ends) != 1 {
		t.Errorf("%d reads with %d deadlines, want one", reads.reads, len(reads.ends))
	}
	for end := range reads.ends {
		if end.IsZero() || time.Until(end) > slotTimeout {
			t.Errorf("the deadline is %s", end)
		}
	}
}

// TestOldestAtOpening: when the price starts, a request that waited for it
// lets the older ones go first, and a new one all of them; one that cannot be served
// holds nobody up for long.
func TestOldestAtOpening(t *testing.T) {
	waiting := func(ga *v1alpha1.GPUReservation, reason string) {
		ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: reason}}
	}
	for _, tt := range []struct {
		name   string
		start  time.Duration // before now
		other  string        // what the other request waits for
		older  bool
		mine   string
		change func(*v1alpha1.GPUReservation) // of the other
		steps  bool
		reason string
	}{
		{name: "an older one waits for the price", other: v1alpha1.ReasonNoPriceInForce, older: true, mine: v1alpha1.ReasonNoPriceInForce, steps: true, reason: v1alpha1.ReasonNoPriceInForce},
		{name: "for its currency", other: v1alpha1.ReasonCurrencyUnread, older: true, mine: v1alpha1.ReasonCurrencyUnread, steps: true, reason: v1alpha1.ReasonCurrencyUnread},
		{name: "a new request", other: v1alpha1.ReasonNoPriceInForce, older: true, steps: true, reason: v1alpha1.ReasonQueued},
		{name: "a younger one", other: v1alpha1.ReasonNoPriceInForce, mine: v1alpha1.ReasonNoPriceInForce},
		{name: "an older one that waits for its team", other: v1alpha1.ReasonPoolNotOpen, older: true, mine: v1alpha1.ReasonNoPriceInForce},
		{name: "an older one being deleted", other: v1alpha1.ReasonNoPriceInForce, older: true, mine: v1alpha1.ReasonNoPriceInForce,
			change: func(o *v1alpha1.GPUReservation) { o.DeletionTimestamp = &metav1.Time{Time: openingNow} }},
		{name: "the price started long ago", start: openingTurn, other: v1alpha1.ReasonNoPriceInForce, older: true, mine: v1alpha1.ReasonNoPriceInForce},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := opening(t, priced(priceFrom(openingNow.Add(-tt.start), "1", "")))
			other := n.request(1)
			waiting(other, tt.other)
			other.CreationTimestamp = metav1.NewTime(n.ga.CreationTimestamp.Add(time.Minute))
			if tt.older {
				other.CreationTimestamp = metav1.NewTime(n.ga.CreationTimestamp.Add(-time.Minute))
			}
			if tt.change != nil {
				tt.change(other)
			}
			n.put(other)
			if tt.mine != "" {
				waiting(n.ga, tt.mine)
			}
			n.copy.catchUp(n.slotWorld.memCluster)
			if c := n.place(t, true); (c == nil) != tt.steps {
				t.Fatalf("claim made: %v; %+v", c != nil, n.ga.Status.Conditions)
			}
			if tt.steps && reservedReason(n.ga) != tt.reason {
				t.Errorf("it waits for %s, want %s", reservedReason(n.ga), tt.reason)
			}
		})
	}
}

// TestGateWait: nothing but the clock says that a price begins or ends, also
// after a restart, since the time is worked out from the settings.
func TestGateWait(t *testing.T) {
	at := func(d time.Duration) poolGate {
		return poolGate{price: billing.Priced{Changes: openingNow.Add(d)}}
	}
	for want, g := range map[time.Duration]poolGate{0: {}, time.Minute: at(time.Minute), time.Hour: at(1000 * time.Hour), time.Millisecond: at(-time.Second)} {
		if got := g.wait(openingNow); got < want || got > want+10*time.Millisecond {
			t.Errorf("%+v: %s, want %s", g, got, want)
		}
	}
	start := openingNow.Add(90 * time.Second)
	n := opening(t, priced(priceFrom(start, "1", "")))
	g := n.gate(t)
	woken := openingNow.Add(g.wait(openingNow))
	n.nodeNow = func() time.Time { return woken }
	if g = n.gate(t); g.closed != "" || n.place(t, g.closed == "") == nil {
		t.Errorf("woken at the start of the price: %+v, %+v", g, n.ga.Status.Conditions)
	}
}

// TestPoolGateTexts: each reservation is told what the closed pool means for it,
// and that nothing it has is taken away.
func TestPoolGateTexts(t *testing.T) {
	expiry := metav1.NewTime(openingNow.Add(time.Hour))
	held := []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionTrue}}
	noPrice := poolGate{closed: v1alpha1.ReasonNoPriceInForce}
	starts := noPrice
	starts.price.Changes = openingNow
	for _, tt := range []struct {
		name   string
		gate   poolGate
		status v1alpha1.GPUReservationStatus
		more   bool
		want   string
	}{
		{name: "waiting", gate: noPrice, status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending,
			Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonNoPriceInForce}}},
			want: "Pool p has no price yet. Your request waits. Ask an administrator."},
		{name: "waiting for a date", gate: starts, status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending,
			Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonNoPriceInForce}}},
			want: "Pool p has no price yet. Your request waits. The first price starts on 28 Dec 2026, 00:00 UTC."},
		{name: "running", gate: noPrice, status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, ExpiresAt: &expiry, Conditions: held},
			want: "pool p has no price in force: this reservation keeps running until it expires at 2026-12-28T01:00:00Z; it cannot be renewed and new reservations wait"},
		{name: "running, more time stored", gate: noPrice, status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, ExpiresAt: &expiry, Conditions: held}, more: true,
			want: "; renewal pending: no price (spec.duration asks for an expiry at 2026-12-28T00:00:00Z, applied once a price is in force)"},
		{name: "currency", gate: poolGate{closed: v1alpha1.ReasonCurrencyUnread}, status: v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseFailed},
			want: "the currency of the price of pool p is not known yet: this request was refused and holds no GPU"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := record.NewFakeRecorder(4)
			r := &GPUReservationReconciler{recorder: rec}
			ga := &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Pool: "p"}, Status: tt.status}
			var pending *time.Time
			if tt.more {
				pending = &openingNow
			}
			r.applyPoolState(ga, false, tt.gate, nil, pending)
			c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolEnabled)
			if c == nil || c.Status != metav1.ConditionFalse || c.Reason != tt.gate.closed || !strings.HasSuffix(c.Message, tt.want) {
				t.Errorf("told %+v, want %s", c, tt.want)
			}
			if e := <-rec.Events; !strings.HasPrefix(e, corev1.EventTypeWarning+" "+tt.gate.closed) {
				t.Errorf("event %q", e)
			}
			r.applyPoolState(ga, true, poolGate{}, nil, nil)
			if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolEnabled); c.Status != metav1.ConditionTrue {
				t.Errorf("open again: %+v", c)
			}
			r.applyPoolState(ga, false, tt.gate, errors.New("no answer"), nil)
			if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionPoolEnabled); c.Reason != v1alpha1.ReasonPoolUnreadable || strings.Contains(c.Message, "price") {
				t.Errorf("settings not read: %+v", c)
			}
		})
	}
}

// TestStoredTimeAfterTheEnd: more time stored while the pool was closed is not
// given to a reservation that ended before the pool opened, whatever closed
// it; time asked for once it is open is another matter.
func TestStoredTimeAfterTheEnd(t *testing.T) {
	now := openingNow
	for _, tt := range []struct {
		name          string
		expires       time.Duration
		status        metav1.ConditionStatus
		reason        string
		seen, settled int64 // generations; the reservation's is 3
		hand, end     bool
	}{
		{name: "ended while closed", expires: -time.Minute, status: metav1.ConditionFalse, reason: v1alpha1.ReasonNoPriceInForce, seen: 3, settled: 2, end: true},
		{name: "ended while switched off", expires: -time.Minute, status: metav1.ConditionFalse, reason: v1alpha1.ReasonPoolDisabled, seen: 3, settled: 2, end: true},
		{name: "not read when it ended", expires: -time.Minute, status: metav1.ConditionUnknown, reason: v1alpha1.ReasonPoolUnreadable, seen: 3, settled: 2, end: true},
		{name: "not ended", expires: time.Minute, status: metav1.ConditionFalse, reason: v1alpha1.ReasonNoPriceInForce, seen: 3, settled: 2},
		{name: "asked for since it is open", expires: -time.Minute, status: metav1.ConditionFalse, reason: v1alpha1.ReasonNoPriceInForce, seen: 2, settled: 2},
		{name: "asked for after the end", expires: -time.Minute, status: metav1.ConditionTrue, seen: 2, settled: 2},
		{name: "held for another reason than its settings", expires: -time.Minute, status: metav1.ConditionTrue, seen: 3, settled: 2, end: true},
		{name: "nothing stored", expires: -time.Minute, status: metav1.ConditionFalse, reason: v1alpha1.ReasonNoPriceInForce, seen: 3, settled: 3},
		{name: "a pool made by hand", expires: -time.Minute, status: metav1.ConditionFalse, reason: v1alpha1.ReasonPoolDisabled, seen: 3, settled: 2, hand: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := opening(t, openSettings(slotModelPool))
			if tt.hand {
				n.slots = nil
			}
			ga := n.ga
			ga.Generation = 3
			ga.Status.ExpiresAt = &metav1.Time{Time: now.Add(tt.expires)}
			ga.Status.Conditions = []metav1.Condition{
				{Type: v1alpha1.ConditionPoolEnabled, Status: tt.status, Reason: tt.reason, ObservedGeneration: tt.seen},
				{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionTrue, ObservedGeneration: tt.settled}}
			if got := n.endedWithStoredTime(ga, now); got != tt.end {
				t.Errorf("%v, want %v", got, tt.end)
			}
			// By the real clock: the end date stays only then, and it is told once.
			for _, asked := range []struct {
				longer time.Duration
				kind   v1alpha1.ReservationKind
				closed bool
				told   bool
			}{
				{longer: 2 * time.Hour, kind: v1alpha1.KindTimed, told: true},
				{longer: 2 * time.Hour, kind: v1alpha1.KindLifetime},
				{longer: time.Minute, kind: v1alpha1.KindTimed},
				{longer: 2 * time.Hour, kind: v1alpha1.KindTimed, closed: true},
			} {
				rec := record.NewFakeRecorder(4)
				n.recorder = rec
				now := ga.DeepCopy()
				ends := metav1.NewTime(time.Now().Add(tt.expires).Truncate(time.Second))
				now.CreationTimestamp, now.Status.ReservedAt, now.Status.ExpiresAt = metav1.NewTime(time.Now().Add(-time.Hour)), nil, &ends
				now.Spec.Duration, now.Spec.Kind = &metav1.Duration{Duration: asked.longer}, asked.kind
				pending := n.applyStoredDuration(now.DeepCopy(), now, !asked.closed, 24*time.Hour, !asked.closed, nil)
				if tt.end && !asked.closed && (pending != nil || !now.Status.ExpiresAt.Equal(&ends)) {
					t.Errorf("%+v: ends %s, pending %v; want %s and nothing stored", asked, now.Status.ExpiresAt, pending, ends)
				}
				if asked.closed && tt.settled != 3 && pending == nil {
					t.Errorf("%+v: not stored while the pool is closed", asked)
				}
				if !tt.end && !asked.closed && asked.longer > time.Hour && tt.settled != 3 && !now.Status.ExpiresAt.After(ends.Time) {
					t.Errorf("%+v: not made longer", asked)
				}
				told := false
				for len(rec.Events) > 0 {
					told = strings.Contains(<-rec.Events, "could give it more time") || told
				}
				if told != (tt.end && asked.told) {
					t.Errorf("%+v: told %v", asked, told)
				}
			}
		})
	}
}
