package controller

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The billing pause of a reservation of several whole cards (only the unhealthy
// cards pause), through the steps of a billedPath.

// simCard is a whole card of the driver, and the stretch of p.held it is
// billed in now (-1: none).
type simCard struct {
	id        string
	sick      bool
	noExecute bool
	gone      bool // not published
	recut     bool // published as another device
	held      int
}

// several makes the reservation one of n whole cards.
func (p *billedPath) several(n int32) {
	m := *sliceOf("80Gi")
	p.api.ga.Spec.Memory, p.api.ga.Spec.Cards, p.api.pool.Status.CardMemory = nil, &n, &m
	p.r.cfg.CardAttribute, p.r.warned = "parentUUID", &sync.Map{}
	p.cards = make([]simCard, n)
	for i := range p.cards {
		p.cards[i] = simCard{id: fmt.Sprintf("GPU-%d", i), held: -1}
	}
}

// claim is the allocated claim of every card.
func (p *billedPath) claim() *resourcev1.ResourceClaim {
	alloc := &resourcev1.AllocationResult{}
	for i := range p.cards {
		alloc.Devices.Results = append(alloc.Devices.Results, resourcev1.DeviceRequestAllocationResult{Driver: "a", Pool: "n1", Device: fmt.Sprintf("gpu-%d", i)})
	}
	return &resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: alloc}}
}

// published is the driver's slice, still being published when p.partly.
func (p *billedPath) published() []resourcev1.ResourceSlice {
	if p.nodeGone {
		return nil
	}
	spec := resourcev1.ResourceSliceSpec{Driver: "a", NodeName: ptr.To("n1"), Pool: resourcev1.ResourcePool{Name: "n1", Generation: 1, ResourceSliceCount: 1}}
	if p.partly {
		spec.Pool.ResourceSliceCount = 2
	}
	for i, c := range p.cards {
		if c.gone {
			continue
		}
		d := resourcev1.Device{Name: fmt.Sprintf("gpu-%d", i),
			Attributes:       map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"parentUUID": {StringValue: ptr.To(c.id)}},
			Capacity:         map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("80Gi")}},
			ConsumesCounters: []resourcev1.DeviceCounterConsumption{{CounterSet: c.id}}}
		if c.recut {
			d.Name += "-half"
		}
		if c.sick {
			effect := resourcev1.DeviceTaintEffectNoSchedule
			if c.noExecute {
				effect = resourcev1.DeviceTaintEffectNoExecute
			}
			d.Taints = []resourcev1.DeviceTaint{{Key: "a/unhealthy", Value: "memoryErrors", Effect: effect}}
		}
		spec.Devices = append(spec.Devices, d)
	}
	return []resourcev1.ResourceSlice{{Spec: spec}}
}

// judge is what a reconcile does with the driver's slices.
func (p *billedPath) judge(ga *v1alpha1.GPUReservation) {
	claim, all := p.claim(), p.published()
	p.r.applyDevicePublished(ga, claim, all, p.nodeGone)
	p.r.applyHealth(context.Background(), ga, claim, all, p.nodeGone)
}

// giveCards gives the reservation its cards; those already unhealthy are
// billed until they have recovered once.
func (p *billedPath) giveCards(phase int, d time.Duration) {
	p.t.Helper()
	p.step(phase, d, func(ga *v1alpha1.GPUReservation) {
		ga.Status.ClaimCreated = &metav1.Time{Time: p.api.now.Add(p.api.off - p.waited).Truncate(time.Second)}
		ga.Status.Device, ga.Status.Card, ga.Status.Model = "gpu-0", p.cards[0].id, "SIM"
		p.judge(ga)
		p.r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "reserved")
	})
	p.billAll()
}

func (p *billedPath) billAll() {
	for i := range p.cards {
		p.billCard(i, true)
	}
}

// billCard notes that card i is billed, or not, from now on.
func (p *billedPath) billCard(i int, billed bool) {
	switch c := &p.cards[i]; {
	case billed && c.held < 0:
		p.hold()
		c.held = len(p.held) - 1
	case !billed && c.held >= 0:
		p.held[c.held][1] = p.api.now
		c.held = -1
	}
}

// look is a reconcile that finds the cards as change made them.
func (p *billedPath) look(phase int, d time.Duration, change func()) {
	p.t.Helper()
	p.step(phase, d, func(ga *v1alpha1.GPUReservation) {
		if change != nil {
			change()
		}
		p.judge(ga)
	})
}

// fail and recover are a look that finds card i so, billed as the owner wants:
// only a card that fails is not billed.
func (p *billedPath) fail(phase int, d time.Duration, i int) {
	p.t.Helper()
	p.look(phase, d, func() { p.cards[i].sick = true })
	p.billCard(i, false)
}

func (p *billedPath) recover(phase int, d time.Duration, i int) {
	p.t.Helper()
	p.look(phase, d, func() { p.cards[i].sick = false })
	p.billCard(i, true)
}

func earlierOf(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// change is a look that finds the cards as f made them, each billed as a
// reservation of that card alone: from good to bad no more, once good again.
func (p *billedPath) change(phase int, d time.Duration, f func()) {
	p.t.Helper()
	was := slices.Clone(p.cards)
	p.look(phase, d, f)
	for i, c := range p.cards {
		if bad := c.sick || c.gone; !bad || !was[i].sick && !was[i].gone {
			p.billCard(i, !bad)
		}
	}
}

// loseCards and releaseCards end the hold of all cards.
func (p *billedPath) loseCards(phase int, d time.Duration) {
	p.t.Helper()
	p.step(phase, d, func(ga *v1alpha1.GPUReservation) { p.r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "lost") })
	for i := range p.cards {
		p.billCard(i, false)
	}
}

func (p *billedPath) releaseCards(phase int, d time.Duration) {
	p.t.Helper()
	p.step(phase, d, func(ga *v1alpha1.GPUReservation) {
		p.r.billBeforeRelease(context.Background(), ga)
		p.r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, "released")
	})
	for i := range p.cards {
		p.billCard(i, false)
	}
}

// record is the stored billing record.
func (p *billedPath) record() billing.Record {
	p.t.Helper()
	rec, found, err := p.r.backend().store.Get(p.t.Context(), "u")
	if err != nil || !found {
		p.t.Fatalf("billing record: found %v, %v", found, err)
	}
	return rec
}

// stretches are the intervals of the record as "from to paused reason", from
// the start of the path.
func (p *billedPath) stretches() []string {
	p.t.Helper()
	var all []string
	for _, iv := range p.record().Intervals {
		s := fmt.Sprintf("%s open %d", iv.Start.Sub(pathStart), iv.PausedCards)
		if !iv.Open() {
			s = fmt.Sprintf("%s %s %d %s", iv.Start.Sub(pathStart), iv.End.Sub(pathStart), iv.PausedCards, iv.CloseReason)
		}
		if iv.Undated {
			s += " undated"
		}
		if iv.WrongEnd {
			s += " wrong end"
		}
		all = append(all, s)
	}
	return all
}

func (p *billedPath) wantStretches(want ...string) {
	p.t.Helper()
	if got := p.stretches(); !slices.Equal(got, want) {
		p.t.Errorf("stretches\n got %s\nwant %s", strings.Join(got, " | "), strings.Join(want, " | "))
	}
}

// drain returns the events of name so far, and forgets them all.
func (p *billedPath) drain(name string) (found []string) {
	for len(p.events) > 0 {
		if e := <-p.events; strings.Contains(e, name) {
			found = append(found, e)
		}
	}
	return found
}

// pathStart is when a path begins.
var pathStart = time.Date(2027, time.March, 10, 8, 0, 0, 0, time.UTC)

// partialPath is a reservation of n whole cards given at pathStart, the clock right.
func partialPath(t *testing.T, n int32) *billedPath {
	p := newBilledPath(t, [3]time.Duration{})
	p.api.dates = dated
	p.several(n)
	return p
}

const (
	hour   = time.Hour
	second = time.Second
)

// TestPartialPause: the failure scenarios of the per-card pause, each with the
// intervals it must leave ("from to paused-cards reason") and the charge
// checked against the cards one by one.
func TestPartialPause(t *testing.T) {
	tests := []struct {
		name  string
		cards int32
		run   func(p *billedPath)
		want  []string
	}{
		{"one card of eight", 8, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 5)
			p.look(after, hour, nil)
			p.recover(after, 3*hour, 5)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 5h0m0s 1 CardRecovered", "5h0m0s 6h0m0s 0 Released"}},
		{"NoExecute pauses that card only", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.cards[1].noExecute = true
			p.fail(atEnd, hour, 1)
			c := meta.FindStatusCondition(p.api.ga.Status.Conditions, v1alpha1.ConditionCardHealthy)
			if c == nil || !strings.Contains(c.Message, "release it and reserve again") {
				p.t.Errorf("condition %+v, want what to do", c)
			}
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 Released"}},
		{"store down over three changes and the release", 3, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.api.noRecords = true
			p.fail(atEnd, hour, 0)
			p.fail(after, hour, 1)
			p.recover(after, hour, 0)
			p.releaseCards(after, hour)
			p.api.noRecords = false
			p.step(after, hour, nil)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 CardUnhealthy", "2h0m0s 3h0m0s 2 CardRecovered", "3h0m0s 4h0m0s 1 Released"}},
		{"stopped after the status, before the record", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.api.stop = true
			p.fail(atEnd, hour, 1)
			p.look(after, hour, nil)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 3h0m0s 1 Released"}},
		{"a fault seen late", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.api.now = p.api.now.Add(hour) // the card failed here, the controller was down
			p.fail(atEnd, hour, 1)
			p.releaseCards(after, hour)
		}, []string{"0s 2h0m0s 0 CardUnhealthy", "2h0m0s 3h0m0s 1 Released"}},
		{"three changes in one second", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 1)
			p.recover(after, 0, 1)
			p.fail(after, 0, 1)
			p.releaseCards(after, 0)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 1h0m1s 1 CardRecovered", "1h0m1s 1h0m2s 0 CardUnhealthy", "1h0m2s 1h0m2s 1 Released"}},
		{"new team and a fault in the same second", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.move(atEnd, hour, teams.DefaultTeamKey, "blue")
			p.fail(after, 0, 1)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 TeamChanged", "1h0m0s 1h0m1s 0 CardUnhealthy", "1h0m1s 2h0m0s 1 Released"}},
		{"a card unhealthy when it was given", 3, func(p *billedPath) {
			p.cards[0].sick = true
			p.giveCards(atStart, 0)
			p.look(atStart, hour, nil) // the second look finds no new fault
			p.fail(atEnd, hour, 1)
			p.look(after, hour, func() { p.cards[0].sick = false }) // was billed all along
			p.fail(after, hour, 0)
			p.releaseCards(after, hour)
		}, []string{"0s 2h0m0s 0 CardUnhealthy", "2h0m0s 4h0m0s 1 CardUnhealthy", "4h0m0s 5h0m0s 2 Released"}},
		{"nothing known of the slices", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.partly, p.cards[1].gone = true, true })
			if c := meta.FindStatusCondition(p.api.ga.Status.Conditions, v1alpha1.ConditionCardHealthy); c != nil {
				p.t.Errorf("condition %+v from a pool still being published", c)
			}
			p.look(after, hour, func() { p.partly, p.cards[1].gone = false, false })
			p.releaseCards(after, hour)
		}, []string{"0s 3h0m0s 0 Released"}},
		{"unhealthy when given, known only later", 2, func(p *billedPath) {
			p.partly, p.cards[1].sick = true, true
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.partly = false })
			p.releaseCards(after, hour)
		}, []string{"0s 2h0m0s 0 Released"}},
		{"a card that is not the first leaves and comes back", 3, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.cards[2].gone = true })
			p.billCard(2, false)
			p.look(after, hour, func() { p.cards[2].gone = false })
			p.billCard(2, true)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 CardRecovered", "2h0m0s 3h0m0s 0 Released"}},
		{"healthy again, but cut into other devices", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 1)
			p.look(after, hour, func() { p.cards[1].sick, p.cards[1].recut = false, true }) // not the reserved device
			p.look(after, hour, func() { p.cards[1].recut = false })
			p.billCard(1, true)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 3h0m0s 1 CardRecovered", "3h0m0s 4h0m0s 0 Released"}},
		{"a card replaced by another", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.cards[1].gone = true })
			p.billCard(1, false)
			p.look(after, hour, func() { p.cards[1].gone, p.cards[1].id = false, "GPU-NEW" })
			p.billCard(1, true)
			if s := p.api.ga.Status.CardStates; len(s) != 2 || s[1].Card != "GPU-NEW" {
				p.t.Errorf("card states %+v, want the new card", s)
			}
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 CardRecovered", "2h0m0s 3h0m0s 0 Released"}},
		{"the node gone with its slices", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.nodeGone = true })
			p.billCard(0, false)
			p.billCard(1, false)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy"}},
		{"cards fail one by one, the first recovers", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 0)
			p.fail(after, hour, 1)
			if held, _, paused := billedHold(p.api.ga); held || !paused {
				p.t.Errorf("both unhealthy: held %v, paused %v", held, paused)
			}
			p.recover(after, 3*hour, 0)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 CardUnhealthy", "5h0m0s 6h0m0s 1 Released"}},
		{"all recover in the second they failed", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.cards[0].sick, p.cards[1].sick = true, true })
			p.look(after, 0, func() { p.cards[0].sick, p.cards[1].sick = false, false })
			p.look(after, 0, func() { p.cards[0].sick, p.cards[1].sick = true, true })
			p.look(after, 0, func() { p.cards[0].sick, p.cards[1].sick = false, false })
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 1h0m1s 0 CardUnhealthy", "1h0m1s 2h0m0s 0 Released"}},
		{"one fails and one recovers in the same look", 3, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 0)
			p.look(after, hour, func() { p.cards[0].sick, p.cards[1].sick = false, true })
			p.billCard(0, true)
			p.billCard(1, false)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 3h0m0s 1 Released"}},
		{"released while all are paused", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.cards[0].sick, p.cards[1].sick = true, true })
			p.billCard(0, false)
			p.billCard(1, false)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy"}},
		{"allocation lost, given again on cards of the same names", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 1)
			p.loseCards(after, hour)
			if s := p.api.ga.Status.CardStates; s != nil {
				p.t.Errorf("card states %+v of a reservation without cards", s)
			}
			p.cards[0] = simCard{id: "GPU-X", sick: true, held: -1} // unhealthy when given
			p.cards[1] = simCard{id: "GPU-Y", held: -1}
			p.giveCards(after, hour)
			p.look(after, hour, nil)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 AllocationLost", "3h0m0s 5h0m0s 0 Released"}},
		{"used again by pods after the release, a card still unhealthy", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 1)
			p.releaseCards(after, hour)
			p.step(after, hour, func(ga *v1alpha1.GPUReservation) {
				p.r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonClaimInUse, "used again")
			})
			p.billAll()
			p.look(after, hour, nil)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 Released", "3h0m0s 5h0m0s 0 Released"}},
		{"the pause off from the start", 2, func(p *billedPath) {
			p.pause(false)
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.cards[1].sick = true })
			p.look(after, hour, func() { p.cards[1].sick = false })
			if st := p.api.ga.Status; st.BillingPausedAt != nil || st.BilledSince != nil || len(st.PendingCloses) != 0 {
				p.t.Errorf("status %+v, want no trace of a pause", st)
			}
			p.releaseCards(after, hour)
		}, []string{"0s 3h0m0s 0 Released"}},
		{"the pause switched on after two faults", 3, func(p *billedPath) {
			p.pause(false)
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 1) // not in the order of the cards
			p.fail(after, hour, 0)
			p.pause(true)
			p.look(after, hour, nil)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 CardUnhealthy", "2h0m0s 4h0m0s 2 Released"}},
		{"the pause switched on after a fault and a new team", 2, func(p *billedPath) {
			p.pause(false)
			p.giveCards(atStart, 0)
			p.look(atEnd, hour, func() { p.cards[1].sick = true })
			p.move(after, hour, teams.DefaultTeamKey, "blue")
			p.billCard(1, false) // the part the change closed is final
			p.pause(true)
			p.look(after, hour, nil)
			p.releaseCards(after, hour)
		}, []string{"0s 2h0m0s 0 TeamChanged", "2h0m0s 2h0m1s 0 CardUnhealthy", "2h0m1s 4h0m0s 1 Released"}},
		{"the pause switched off after a fault", 3, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 0)
			p.pause(false)
			p.fail(after, hour, 1) // a hold that paused once pauses at every later fault
			p.recover(after, hour, 0)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 CardUnhealthy", "2h0m0s 3h0m0s 2 CardRecovered", "3h0m0s 4h0m0s 1 Released"}},
		{"new price and new team while one is paused", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 1)
			p.price(after, hour)
			p.move(after, hour, teams.DefaultTeamKey, "blue")
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 2h0m0s 1 PriceChanged", "2h0m0s 3h0m0s 1 TeamChanged", "3h0m0s 4h0m0s 1 Released"}},
		{"across the edge of a month", 2, func(p *billedPath) {
			p.api.now = time.Date(2027, time.March, 31, 22, 0, 0, 0, time.UTC)
			p.giveCards(atStart, 0)
			p.fail(atEnd, hour, 1)
			p.releaseCards(after, 5*hour)
		}, []string{"518h0m0s 519h0m0s 0 CardUnhealthy", "519h0m0s 524h0m0s 1 Released"}},
		{"the namespace unreadable at the cut", 2, func(p *billedPath) {
			p.giveCards(atStart, 0)
			p.api.noNamespace = true
			p.fail(atEnd, hour, 1)
			p.wantStretches("0s 1h0m0s 0 CardUnhealthy")
			p.api.noNamespace = false
			p.look(after, hour, nil)
			p.releaseCards(after, hour)
		}, []string{"0s 1h0m0s 0 CardUnhealthy", "1h0m0s 3h0m0s 1 Released"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := partialPath(t, tt.cards)
			tt.run(p)
			p.end(after, time.Minute)
			p.wantStretches(tt.want...)
			if got := p.drain(eventBillingHoldNotRecorded); len(got) != 0 {
				t.Errorf("warnings %v", got)
			}
			checkBilledPath(t, p)
		})
	}
}

// TestPartialPauseMessageAndEvents: the condition says which cards, how many
// are not billed and that the others are; one event for each change of the
// number of unhealthy cards; a look that changes nothing writes nothing.
func TestPartialPauseMessageAndEvents(t *testing.T) {
	p := partialPath(t, 8)
	message := func() string {
		c := meta.FindStatusCondition(p.api.ga.Status.Conditions, v1alpha1.ConditionCardHealthy)
		if c == nil {
			return ""
		}
		return string(c.Status) + " " + c.Reason + " " + c.Message
	}
	p.giveCards(atStart, 0)
	p.drain("")
	for _, s := range []struct {
		change func()
		event  string
		want   []string
	}{
		{func() { p.cards[5].sick = true }, "Warning CardUnhealthy", []string{"False MemoryErrors 1 of the 8 cards is unhealthy (gpu-5: memory errors)",
			"it is not billed until it is healthy again, the other 7 are billed"}},
		{nil, "", []string{"1 of the 8 cards"}},
		{func() { p.cards[2].gone = true }, "Warning CardUnhealthy", []string{"False Gone 2 of the 8 cards are unhealthy (gpu-2: ", "gpu-5: memory errors)", "the other 6 are billed"}},
		{func() { p.cards[2].gone = false }, "Normal CardRecovered", []string{"False MemoryErrors 1 of the 8 cards"}},
		{func() { p.cards[5].sick, p.cards[6].sick = false, true }, "", []string{"1 of the 8 cards is unhealthy (gpu-6: memory errors)"}},
		{func() { p.cards[6].sick = false }, "Normal CardRecovered", []string{"True Recovered"}},
	} {
		p.look(after, hour, s.change)
		events := p.drain("Card")
		if s.event == "" && len(events) != 0 || s.event != "" && (len(events) != 1 || !strings.HasPrefix(events[0], s.event)) {
			t.Errorf("events %q, want one %q", events, s.event)
		}
		got := message()
		for _, want := range s.want {
			if !strings.Contains(got, want) {
				t.Errorf("condition %q, want %q in it", got, want)
			}
		}
		if s.change == nil {
			version := p.api.ga.ResourceVersion // the look before dropped the settled close
			p.look(after, hour, nil)
			if p.api.ga.ResourceVersion != version {
				t.Error("a look that changes nothing wrote the status")
			}
		}
	}
}

// TestPartialPauseBlocksRenewal: a renewal is held while any card is unhealthy.
func TestPartialPauseBlocksRenewal(t *testing.T) {
	p := partialPath(t, 3)
	p.giveCards(atStart, 0)
	for i, want := range []bool{true, true, true, false} {
		p.look(after, hour, func() {
			switch i {
			case 0:
				p.cards[0].sick = true
			case 1:
				p.cards[1].sick = true
			case 2:
				p.cards[0].sick = false
			case 3:
				p.cards[1].sick = false
			}
		})
		if got := cardUnhealthy(p.api.ga); got != want {
			t.Errorf("look %d: renewal held %v, want %v", i, got, want)
		}
	}
}

// TestPartialPausePendingFull: 15 ended holds wait for the store and two cuts
// come in one look: one fits, one warning says that one does not, and the
// later stretch is right.
func TestPartialPausePendingFull(t *testing.T) {
	p := partialPath(t, 3)
	p.unlisted = true
	p.pause(false)
	p.giveCards(atStart, 0)
	p.look(atEnd, hour, func() { p.cards[0].sick = true })
	p.look(after, hour, func() { p.cards[1].sick = true })
	p.api.noRecords = true
	old := metav1.NewTime(pathStart.Add(-24 * hour))
	for range v1alpha1.MaxPendingCloses - 1 {
		p.api.ga.Status.PendingCloses = append(p.api.ga.Status.PendingCloses, v1alpha1.PendingClose{Start: old, End: old, ClaimCreated: &old})
	}
	p.pause(true)
	p.drain("")
	p.step(after, hour, func(ga *v1alpha1.GPUReservation) {
		if len(ga.Status.PendingCloses) != v1alpha1.MaxPendingCloses-1 { // trimPending drops the stale ones: put them back
			ga.Status.PendingCloses = nil
			for range v1alpha1.MaxPendingCloses - 1 {
				ga.Status.PendingCloses = append(ga.Status.PendingCloses, v1alpha1.PendingClose{Start: old, End: old, ClaimCreated: &old})
			}
		}
		p.judge(ga)
	})
	if n := len(p.api.ga.Status.PendingCloses); n != v1alpha1.MaxPendingCloses {
		t.Errorf("%d pending closes, want the list full", n)
	}
	if got := p.drain(eventBillingHoldNotRecorded); len(got) != 1 {
		t.Errorf("warnings %q, want one", got)
	}
	p.api.noRecords = false
	p.step(after, hour, nil)
	p.releaseCards(after, hour)
	p.end(after, time.Minute)
	p.wantStretches("0s 1h0m0s 0 CardUnhealthy", "2h0m0s 5h0m0s 2 Released")
}

// TestPartialPauseRecordFull: one card that fails 70 times fills the record;
// then nothing more is billed, with a warning, and nothing wrong before.
func TestPartialPauseRecordFull(t *testing.T) {
	p := partialPath(t, 2)
	p.giveCards(atStart, 0)
	for i := range 140 {
		p.look(after, hour, func() { p.cards[1].sick = i%2 == 0 })
	}
	rec := p.record()
	if len(rec.Intervals) != billing.MaxIntervals || !rec.Full() {
		t.Fatalf("%d intervals, full %v", len(rec.Intervals), rec.Full())
	}
	for i, iv := range rec.Intervals {
		if iv.End.Sub(iv.Start) != hour || iv.PausedCards != int32(i%2) {
			t.Errorf("interval %d: %+v", i, iv)
		}
	}
	p.drain("")
	p.releaseCards(after, hour)
	if got := p.drain(eventBillingHoldNotRecorded); len(got) != 1 || !strings.Contains(got[0], "maximum of intervals") {
		t.Errorf("warnings %q, want one", got)
	}
}

// TestPartialPauseNoTeam: a namespace that has lost its team at a cut and never
// gets one back: the healthy cards are not billed from there, with one warning.
func TestPartialPauseNoTeam(t *testing.T) {
	p := partialPath(t, 2)
	p.giveCards(atStart, 0)
	p.api.ns.Labels = maps.Clone(p.api.ns.Labels)
	delete(p.api.ns.Labels, teams.DefaultTeamKey)
	p.look(atEnd, hour, func() { p.cards[1].sick = true })
	p.drain("")
	p.releaseCards(after, hour)
	if got := p.drain(eventBillingHoldNotRecorded); len(got) != 1 {
		t.Errorf("warnings %q, want one", got)
	}
	p.wantStretches("0s 1h0m0s 0 CardUnhealthy")
}

// TestPartialPauseUnknownOnce: one cut without a known time, the next with one:
// only the two stretches it touches are set aside.
func TestPartialPauseUnknownOnce(t *testing.T) {
	p := partialPath(t, 3)
	p.api.dates = undatedEnd
	p.giveCards(atStart, 0)
	p.fail(atEnd, hour, 0)
	p.fail(after, hour, 1)
	p.releaseCards(after, hour)
	p.end(after, time.Minute)
	p.wantStretches("0s 1h0m0s 0 CardUnhealthy undated", "1h0m0s 2h0m0s 1 CardUnhealthy undated", "2h0m0s 3h0m0s 2 Released")
}

// TestPartialPauseUnknownBeforeTheSetting: a fault without a known time while
// the setting is off, which is then turned on: neither the stretch before the
// fault nor the one after it is charged.
func TestPartialPauseUnknownBeforeTheSetting(t *testing.T) {
	p := partialPath(t, 2)
	p.api.dates = undatedEnd
	p.pause(false)
	p.giveCards(atStart, 0)
	p.look(atEnd, hour, func() { p.cards[1].sick = true })
	p.pause(true)
	p.look(after, hour, nil)
	p.releaseCards(after, hour)
	p.wantStretches("0s 1h0m0s 0 CardUnhealthy undated", "1h0m0s 3h0m0s 1 Released undated")
}

// TestPartialPauseClockSetBack: a cut dated before the start of its stretch by
// a clock that is behind is a wrong end, never moved to look right.
func TestPartialPauseClockSetBack(t *testing.T) {
	p := newBilledPath(t, [3]time.Duration{0, -3 * hour, 0})
	p.api.dates = guardOnly // this node's clock alone
	p.several(2)
	p.giveCards(atStart, 0)
	p.fail(atEnd, 2*hour, 1)
	if got := p.stretches(); len(got) != 2 || !strings.HasSuffix(got[0], "wrong end") {
		t.Errorf("stretches %v, want the first with a wrong end", got)
	}

	// Back on the start of an earlier stretch that waits for the record: a
	// start is never used twice.
	p = newBilledPath(t, [3]time.Duration{0, -2 * hour, 0})
	p.api.dates = guardOnly
	p.several(2)
	p.giveCards(atStart, 0)
	p.api.noRecords = true
	p.fail(atStart, 2*hour, 1)
	p.recover(atStart, hour, 1)
	p.fail(atEnd, hour, 1)
	if got, want := p.api.ga.Status.BilledSince.UTC(), pathStart.Add(2*hour+second); !got.Equal(want) {
		t.Errorf("billed since %s, want %s", got, want)
	}

	// Back by seconds, between a pause of all cards and a recovery: not before
	// the pause.
	p = newBilledPath(t, [3]time.Duration{0, -30 * second, 0})
	p.api.dates = dated
	p.several(2)
	p.giveCards(atStart, 0)
	p.look(atStart, hour, func() { p.cards[0].sick, p.cards[1].sick = true, true })
	p.look(atEnd, 10*second, func() { p.cards[0].sick, p.cards[1].sick = false, false })
	p.wantStretches("0s 1h0m0s 0 CardUnhealthy", "1h0m0s open 0")

	// Behind by hours at a fault while the setting is off: after the start of
	// the hold, or turning the setting on would bill the other card twice.
	p = newBilledPath(t, [3]time.Duration{0, -3 * hour, 0})
	p.api.dates = dated
	p.several(2)
	p.pause(false)
	p.giveCards(atStart, 0)
	p.look(atEnd, 2*hour, func() { p.cards[1].sick = true })
	if got, want := p.api.ga.Status.CardStates[1].UnhealthySince, pathStart.Add(second); got == nil || !got.Time.Equal(want) {
		t.Errorf("unhealthy since %v, want %s", got, want)
	}
	p.pause(true)
	p.look(after, hour, nil)
	p.wantStretches("0s 1s 0 CardUnhealthy", "1s open 1")
}

// TestPartialPauseGivenUnhealthyKeepsItsDates: a card that was unhealthy when
// given is billed all along, so its recovery at an unknown time sets nothing
// aside.
func TestPartialPauseGivenUnhealthyKeepsItsDates(t *testing.T) {
	p := partialPath(t, 2)
	p.api.dates = undatedEnd
	p.cards[1].sick = true
	p.giveCards(atStart, 0)
	p.look(atEnd, hour, func() { p.cards[1].sick = false })
	p.releaseCards(after, hour)
	p.wantStretches("0s 2h0m0s 0 Released")
}

// TestPartialPauseStaleLeader: a reconcile that started before another one
// wrote stores nothing: no second cut, no second close.
func TestPartialPauseStaleLeader(t *testing.T) {
	p := partialPath(t, 2)
	p.giveCards(atStart, 0)
	p.look(atEnd, hour, func() {
		p.cards[1].sick = true
		p.api.ga.ResourceVersion = "written by another"
	})
	if st := p.api.ga.Status; st.BillingPausedAt != nil || len(st.PendingCloses) != 0 {
		t.Errorf("a stale write was stored: %+v", st)
	}
	p.wantStretches("0s open 0")
	p.look(after, hour, nil)
	p.wantStretches("0s 2h0m0s 0 CardUnhealthy", "2h0m0s open 1")
}

// TestPartialPauseRecordDeleted: an administrator deletes the record during a
// partial pause: a new one opens at the current stretch, with its number.
func TestPartialPauseRecordDeleted(t *testing.T) {
	p := partialPath(t, 3)
	p.giveCards(atStart, 0)
	p.fail(atEnd, hour, 0)
	p.look(after, hour, nil)
	p.api.record = nil
	p.look(after, hour, nil)
	p.wantStretches("1h0m0s open 1")
}

// TestOneCardKeepsItsStatus: a reservation of one card, by either way to ask
// for it, and a slice store none of the fields of several.
func TestOneCardKeepsItsStatus(t *testing.T) {
	for name, cards := range map[string]*int32{"slice": nil, "cards: 1": ptr.To(int32(1))} {
		p := newBilledPath(t, [3]time.Duration{})
		p.api.dates = dated
		if cards != nil {
			p.several(1)
		}
		p.give(atStart, 0)
		p.health(atEnd, hour, "memoryErrors", cardWhole, true)
		p.health(after, hour, "", cardWhole, true)
		st := p.api.ga.Status
		if st.CardStates != nil || st.BilledSince != nil || st.BillingPausedAt == nil {
			t.Errorf("%s: status %+v", name, st)
		}
		p.wantStretches("0s 1h0m0s 0 CardUnhealthy", "2h0m0s open 0")
	}
}

// partialPaths are paths of several cards for the two clocks of TestBilledPaths.
var partialPaths = []struct {
	name string
	run  func(p *billedPath)
}{
	{"one card of three", func(p *billedPath) {
		p.several(3)
		p.giveCards(atStart, 0)
		p.fail(atEnd, 2*hour, 1)
		p.look(after, hour, nil)
		p.releaseCards(after, 8*hour)
		p.end(after, time.Minute)
	}},
	{"one card of three, recovered", func(p *billedPath) {
		p.several(3)
		p.giveCards(atStart, 0)
		p.fail(atEnd, 2*hour, 1)
		p.recover(after, 5*hour, 1)
		p.releaseCards(after, 4*hour)
		p.end(after, time.Minute)
	}},
	{"both cards, one after the other, then one well", func(p *billedPath) {
		p.several(2)
		p.giveCards(atStart, 0)
		p.fail(atStart, hour, 0)
		p.fail(atEnd, 2*hour, 1)
		p.recover(after, 5*hour, 0)
		p.releaseCards(after, 4*hour)
		p.end(after, time.Minute)
	}},
	{"three changes in one second", func(p *billedPath) {
		p.several(3)
		p.giveCards(atStart, 0)
		p.fail(atStart, 2*hour, 0)
		p.recover(atStart, 0, 0)
		p.fail(atStart, 0, 0)
		p.releaseCards(atEnd, 8*hour)
		p.end(after, time.Minute)
	}},
	{"records not writable over two changes", func(p *billedPath) {
		p.several(3)
		p.giveCards(atStart, 0)
		p.api.noRecords = true
		p.fail(atEnd, 2*hour, 0)
		p.fail(after, 3*hour, 1)
		p.releaseCards(after, 4*hour)
		p.api.noRecords = false
		p.end(after, 20*hour)
	}},
	{"stopped as a card failed", func(p *billedPath) {
		p.several(2)
		p.giveCards(atStart, 0)
		p.api.stop = true
		p.fail(atEnd, 2*hour, 1)
		p.look(after, hour, nil)
		p.releaseCards(after, 8*hour)
		p.end(after, time.Minute)
	}},
	{"new team while one is paused", func(p *billedPath) {
		p.several(2)
		p.giveCards(atStart, 0)
		p.fail(atStart, hour, 1)
		p.move(atEnd, 3*hour, teams.DefaultTeamKey, "blue")
		p.releaseCards(after, 6*hour)
		p.end(after, time.Minute)
	}},
	{"one paused, then lost and given again", func(p *billedPath) {
		p.several(2)
		p.giveCards(atStart, 0)
		p.fail(atStart, hour, 1)
		p.loseCards(atEnd, 2*hour)
		p.cards[1].sick = false
		p.giveCards(after, 20*time.Minute)
		p.releaseCards(after, 6*hour)
		p.end(after, time.Minute)
	}},
	{"the pause switched on during a fault", func(p *billedPath) {
		p.several(2)
		p.pause(false)
		p.giveCards(atStart, 0)
		p.fail(atEnd, 2*hour, 1)
		p.pause(true)
		p.look(after, hour, nil)
		p.releaseCards(after, 6*hour)
		p.end(after, time.Minute)
	}},
}

// TestBilledPathsOfSeveralCards is TestBilledPaths with some of the cards
// paused. The guard of the record alone is not judged (TestBilledPaths).
func TestBilledPathsOfSeveralCards(t *testing.T) {
	for _, dates := range []string{dated, serverWrong, serverFirst, nodeFirst, undated, undatedStart, undatedEnd, undatedAfter} {
		for _, path := range partialPaths {
			for _, clock := range clocks {
				t.Run(fmt.Sprintf("%s/%s/%s", dates, path.name, clock.name), func(t *testing.T) {
					p := newBilledPath(t, clock.off)
					p.api.dates = dates
					path.run(p)
					checkBilledPath(t, p)
				})
			}
		}
	}
}

// TestPartialPauseAsSingleCards: a reservation of n cards is billed as n
// reservations of one card with the same faults. Random histories: faults and
// recoveries, a third of all events in the second of the one before, new teams
// and prices, store outages, restarts, cards that leave, are replaced or are
// unhealthy when given, allocations lost. No stretch may begin before the end
// of the one before it, and none be flagged.
func TestPartialPauseAsSingleCards(t *testing.T) {
	runs := 400
	if testing.Short() {
		runs = 50
	}
	worst := 0.0
	for seed := range runs {
		rnd := rand.New(rand.NewPCG(uint64(seed), 7))
		p := partialPath(t, int32(2+rnd.IntN(7)))
		for i := range p.cards {
			p.cards[i].sick = rnd.IntN(6) == 0
		}
		p.giveCards(atStart, 0)
		same, prices := 0, 1
		for range 5 + rnd.IntN(30) {
			d := time.Duration(0)
			if rnd.IntN(3) > 0 {
				d = time.Duration(rnd.IntN(4000)) * second
			} else {
				same++
			}
			i := rnd.IntN(len(p.cards))
			if len(p.api.ga.Status.PendingCloses) >= v1alpha1.MaxPendingCloses-2 {
				p.api.noRecords = false
				p.step(after, d, nil)
				d = 0
			}
			switch e := rnd.IntN(12); {
			case e < 4:
				p.change(after, d, func() { p.cards[i].sick = !p.cards[i].sick })
			case e < 6: // two at once
				j := (i + 1) % len(p.cards)
				p.change(after, d, func() { p.cards[i].sick, p.cards[j].sick = !p.cards[i].sick, !p.cards[j].sick })
			case e == 6: // leaves, or comes back as another card
				p.change(after, d, func() {
					if p.cards[i].gone = !p.cards[i].gone; !p.cards[i].gone && rnd.IntN(2) == 0 {
						p.cards[i].id = "GPU-new-" + strconv.Itoa(rnd.IntN(1000000))
					}
				})
			case e == 7:
				p.api.now = p.api.now.Add(d)
				p.move(after, 0, teams.DefaultTeamKey, []string{"red", "blue"}[rnd.IntN(2)])
			case e == 8 && prices < 5:
				prices++
				p.price(after, d)
			case e == 9:
				p.api.noRecords = !p.api.noRecords
				p.look(after, d, nil)
			case e == 10: // stops after its next status write
				p.api.stop = true
				p.look(after, d, nil)
				p.api.stop = false
			case e == 11 && rnd.IntN(3) == 0:
				p.loseCards(after, d)
				for i := range p.cards {
					p.cards[i].gone = false // only a published device is allocated
				}
				p.giveCards(after, time.Minute)
			default:
				p.look(after, d, nil)
			}
		}
		p.api.noRecords = false
		p.releaseCards(after, 100*hour)
		p.step(after, second, nil)
		p.end(after, second)

		held, charged := 0.0, 0.0
		for _, h := range p.held {
			held += h[1].Sub(h[0]).Seconds()
		}
		rec := p.record()
		for m := billing.MonthOf(pathStart); !m.Start().After(p.api.now); m = billing.MonthOf(m.End()) {
			for _, row := range billing.Rows([]billing.Record{rec}, m, p.api.now) {
				charged += float64(row.Seconds) * float64(row.Cards)
			}
		}
		for i := 1; i < len(rec.Intervals); i++ {
			if rec.Intervals[i].Start.Before(rec.Intervals[i-1].End) {
				t.Errorf("seed %d: interval %d begins before the end of the one before", seed, i)
			}
		}
		if rec.Impossible() {
			t.Errorf("seed %d: flagged impossible", seed)
		}
		diff := max(charged-held, held-charged)
		worst = max(worst, diff)
		if diff > float64(3*(same+1)*len(p.cards)) {
			t.Errorf("seed %d: %.0f card seconds charged, %.0f held\n%s", seed, charged, held, strings.Join(p.stretches(), "\n"))
		}
		if t.Failed() {
			return
		}
	}
	t.Logf("%d histories: at most %.0f card seconds from the cards one by one", runs, worst)
}

// TestCardStatesAreTheControllersOnly: no field of the pause is in the part of
// a reservation that a user may write.
func TestCardStatesAreTheControllersOnly(t *testing.T) {
	spec := reflect.TypeFor[v1alpha1.GPUReservationSpec]()
	for _, name := range []string{"CardStates", "BilledSince", "BillingPausedAt", "PendingCloses"} {
		if _, found := spec.FieldByName(name); found {
			t.Errorf("spec.%s: a user could write it", name)
		}
	}
}
