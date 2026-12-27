package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// clockAPI is the API server of one reservation, with its own clock, now: the
// right one. The controller's is the clock of the synctest bubble a step runs
// in, so it can be set forward and back between two steps.
type clockAPI struct {
	client.Client // nil: a call it does not serve panics
	now           time.Time
	version       int
	ga            *v1alpha1.GPUReservation // nil: gone
	ns            *corev1.Namespace
	pool          *v1alpha1.GPUPool
	record        *v1alpha1.GPUUsageRecord
	// noRecords: the billing records cannot be written. noNamespace and
	// noPool: these cannot be read.
	noRecords, noNamespace, noPool bool
	// stop: the controller stops right after its next status write. stopped:
	// it did, and writes nothing more in this step.
	stop, stopped bool
	dates         string        // of the answers: a mode of TestBilledPaths
	off           time.Duration // of the API server that answers now
}

func (a *clockAPI) stamp(o client.Object, manager, subresource, fields string) {
	a.version++
	o.SetResourceVersion(strconv.Itoa(a.version))
	at := metav1.NewTime(a.now.Add(a.off).Truncate(time.Second))
	o.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate, Subresource: subresource,
		Time: &at, FieldsV1: metav1.NewFieldsV1(fields)}})
}

func (a *clockAPI) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	missing := apierrors.NewNotFound(schema.GroupResource{}, key.Name)
	switch o := obj.(type) {
	case *v1alpha1.GPUReservation:
		if a.ga == nil {
			return missing
		}
		a.ga.DeepCopyInto(o)
	case *corev1.Namespace:
		if a.noNamespace {
			return errors.New("injected namespace failure")
		}
		a.ns.DeepCopyInto(o)
	case *v1alpha1.GPUPool:
		if a.noPool {
			return errors.New("injected pool failure")
		}
		a.pool.DeepCopyInto(o)
	case *v1alpha1.GPUUsageRecord:
		if a.record == nil {
			return missing
		}
		a.record.DeepCopyInto(o)
	default:
		return missing
	}
	return nil
}

func (a *clockAPI) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	if l, ok := list.(*v1alpha1.GPUUsageRecordList); ok && a.record != nil {
		l.Items = []v1alpha1.GPUUsageRecord{*a.record.DeepCopy()}
	}
	return nil
}

func (a *clockAPI) Create(ctx context.Context, obj client.Object, _ ...client.CreateOption) error {
	return a.Update(ctx, obj)
}

func (a *clockAPI) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	if a.noRecords || a.stopped {
		return errors.New("injected store failure")
	}
	o, ok := obj.(*v1alpha1.GPUUsageRecord)
	if !ok {
		return errors.New("not a billing record")
	}
	starts := map[string]bool{}
	for _, iv := range o.Spec.Intervals { // the key of the list, as the CRD has it
		if starts[iv.Start.UTC().String()] {
			return fmt.Errorf("two intervals start at %s", iv.Start)
		}
		starts[iv.Start.UTC().String()] = true
	}
	a.stamp(o, billing.FieldManager, "", `{"f:spec":{"f:intervals":{}}}`)
	a.record = o.DeepCopy()
	return nil
}

func (a *clockAPI) Status() client.SubResourceWriter { return clockAPIStatus{a: a} }

type clockAPIStatus struct {
	client.SubResourceWriter
	a *clockAPI
}

func (s clockAPIStatus) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	if s.a.stopped {
		return errors.New("the controller stopped")
	}
	o, ok := obj.(*v1alpha1.GPUReservation)
	if !ok || o.ResourceVersion != s.a.ga.ResourceVersion {
		return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), errors.New("changed"))
	}
	s.a.stamp(o, "controller", "status", `{"f:status":{}}`)
	s.a.ga = o.DeepCopy()
	s.a.stop, s.a.stopped = false, s.a.stop
	return nil
}

// What the turns are dated by: the answers of the API server, answers without
// a date, always or in one phase, or this node's clock alone, unmarked, so that only the guard stands.
const (
	dated        = "dated"
	undated      = "undated"
	undatedStart = "undated start"
	undatedEnd   = "undated end"
	undatedAfter = "undated after"
	guardOnly    = "guard only"
	// The API server that answers is wrong instead of this node, always or at
	// every other phase: one of the two is right at each turn.
	serverWrong = "server wrong"
	serverFirst = "server wrong, then node"
	nodeFirst   = "node wrong, then server"
)

// The three phases of a path: until the first end of a hold, that end, and
// what comes after it.
const (
	atStart = iota
	atEnd
	after
)

// billedPath runs a reservation through the controller's own steps, and keeps
// when its GPU was really held and billed for.
type billedPath struct {
	t        *testing.T
	api      *clockAPI
	r        *GPUReservationReconciler
	clock    [3]time.Duration // how far the controller's clock is ahead, by phase
	held     [][3]time.Time   // from, to (zero: going on) and the creation of the claim
	waited   time.Duration    // how long before a GPU is given its claim is made
	events   chan string
	owners   []owner
	unlisted bool // an end did not fit in the list: hours can be missing
	// cards are those of a reservation of several (partial_pause_test.go); held
	// then has the stretches of each. partly: the driver still publishes them.
	cards            []simCard
	partly, nodeGone bool
}

func newBilledPath(t *testing.T, clock [3]time.Duration) *billedPath {
	t.Helper()
	start := time.Date(2027, time.March, 10, 8, 0, 0, 0, time.UTC)
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns", UID: "u", CreationTimestamp: metav1.NewTime(start.Add(-48 * time.Hour))},
		Spec: v1alpha1.GPUReservationSpec{Pool: "pool-x", Memory: sliceOf("20Gi"), Kind: v1alpha1.KindTimed}}
	api := &clockAPI{now: start, ga: ga,
		ns: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{teams.DefaultTeamKey: "red", teams.DefaultLevelKey: "low"}}},
		pool: &v1alpha1.GPUPool{Status: v1alpha1.GPUPoolStatus{AppliedPricing: []v1alpha1.AppliedPriceWeight{
			{PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: "1"}, EffectiveFrom: metav1.NewTime(start.AddDate(-1, 0, 0))}}}}}
	api.stamp(ga, "kubectl", "", "{}")
	tp := NewTeamPublisher(nil, nil, types.NamespacedName{})
	rec := record.NewFakeRecorder(1000)
	p := &billedPath{t: t, api: api, clock: clock, events: rec.Events, r: &GPUReservationReconciler{client: api, apiReader: api, recorder: rec, teamPublisher: tp,
		sizesPublisher: &SizesPublisher{}, billing: &atomic.Pointer[billingBackend]{}}}
	p.pause(true)
	p.owned(v1alpha1.KindTimed)
	p.r.billing.Store(&billingBackend{store: &billing.CRStore{Reader: api, Writer: api, Namespace: "opengpuaas", Now: time.Now}, ledger: &billing.Ledger{}})
	return p
}

// pause is the setting billingPauseWhileCardUnhealthy.
func (p *billedPath) pause(on bool) {
	p.r.teamPublisher.settings.Store(&Settings{Keys: teams.Keys{Team: teams.DefaultTeamKey, Org: orgKey, Level: teams.DefaultLevelKey}, PauseWhileCardUnhealthy: on,
		RetentionMonths: billing.DefaultRetentionMonths})
}

const orgKey = "example.com/org"

// owner is who a hold is billed to since a time: its team, organisation, level
// and kind.
type owner struct {
	since time.Time
	billing.Attrs
}

// owned notes that the reservation belongs to the namespace's labels, and is
// of kind, from now on.
func (p *billedPath) owned(kind v1alpha1.ReservationKind) {
	l := p.api.ns.Labels
	p.owners = append(p.owners, owner{since: p.api.now, Attrs: billing.Attrs{Team: l[teams.DefaultTeamKey], Organisation: l[orgKey], Level: l[teams.DefaultLevelKey], Kind: kind}})
}

// move gives the namespace a label d later, while its GPU is held.
func (p *billedPath) move(phase int, d time.Duration, key, value string) {
	p.t.Helper()
	p.api.ns.Labels = maps.Clone(p.api.ns.Labels)
	p.api.ns.Labels[key] = value
	p.step(phase, d, nil)
	p.owned(p.owners[len(p.owners)-1].Kind)
}

// foreign tells whether row bills hours to one who did not hold them then.
func (p *billedPath) foreign(row billing.Row, early time.Duration) bool {
	for i, o := range p.owners {
		until := row.End
		if i+1 < len(p.owners) {
			until = p.owners[i+1].since.Add(early)
		}
		if o.Team == row.Team && o.Organisation == row.Organisation && o.Level == row.Level && o.Kind == row.Kind &&
			!row.Start.Before(o.since.Add(-early)) && !row.End.After(until) {
			return false
		}
	}
	return true
}

// run runs f at the controller's clock of the phase.
func (p *billedPath) run(phase int, f func()) {
	node := p.clock[phase]
	p.api.off = 0
	if d := p.api.dates; d == serverWrong || d == serverFirst && phase != atEnd || d == nodeFirst && phase == atEnd {
		node, p.api.off = 0, node
	}
	target := p.api.now.Add(node)
	synctest.Test(p.t, func(*testing.T) {
		time.Sleep(time.Until(target))
		p.r.serverTime = func(context.Context, client.ObjectKey) (time.Time, error) {
			if d := p.api.dates; d == undated || d == [...]string{undatedStart, undatedEnd, undatedAfter}[phase] {
				return time.Time{}, nil
			}
			return p.api.now.Add(p.api.off).Truncate(time.Second), nil
		}
		if p.api.dates == guardOnly {
			p.r.serverTime = nil
		}
		p.r.clock = p.r.newTurnClock(context.Background(), client.ObjectKey{})
		f()
	})
}

// step is one reconcile d later, that finds what change says.
func (p *billedPath) step(phase int, d time.Duration, change func(ga *v1alpha1.GPUReservation)) {
	p.t.Helper()
	p.api.now = p.api.now.Add(d)
	p.run(phase, func() {
		ctx := context.Background()
		r := *p.r
		buf := &eventBuffer{target: p.r.recorder}
		r.events = buf
		defer func() {
			if p.api.stopped { // and before it starts again, a user of the namespace resets the metadata
				p.api.ga.ManagedFields = nil
				p.api.version++
				p.api.ga.ResourceVersion = strconv.Itoa(p.api.version)
			}
			p.api.stopped = false
		}()
		ga := p.api.ga.DeepCopy()
		ga.ManagedFields = nil // as the cache
		orig := ga.DeepCopy()
		r.trimPending(ctx, ga)
		if change != nil {
			change(ga)
		}
		var unread error
		if p.api.noPool { // the reconcile stores the status and stops at the error
			unread = errors.New("injected pool failure")
		}
		if _, err := r.finish(ctx, orig, ga, ctrl.Result{}, unread); unread != nil || r.events.dropped {
			return
		} else if err != nil {
			p.t.Fatal(err)
		}
		r.billOrRetry(ctx, ga, r.namespaceOrNil(ctx, ga.Namespace))
	})
}

// give gives the reservation a GPU, through a new claim.
func (p *billedPath) give(phase int, d time.Duration) {
	p.t.Helper()
	p.step(phase, d, func(ga *v1alpha1.GPUReservation) {
		ga.Status.ClaimCreated = &metav1.Time{Time: p.api.now.Add(p.api.off - p.waited).Truncate(time.Second)}
		ga.Status.Device, ga.Status.Card, ga.Status.Model = "d", "GPU-0", "SIM"
		p.r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved, "reserved")
	})
	p.hold()
}

func (p *billedPath) hold() {
	p.held = append(p.held, [3]time.Time{p.api.now, {}, p.api.ga.Status.ClaimCreated.UTC()})
}

func (p *billedPath) stop() { p.held[len(p.held)-1][1] = p.api.now }

// lose loses the allocation.
func (p *billedPath) lose(phase int, d time.Duration) {
	p.t.Helper()
	p.step(phase, d, func(ga *v1alpha1.GPUReservation) { p.r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "lost") })
	p.stop()
}

// release publishes the end of the hold, as the release does.
func (p *billedPath) release(phase int, d time.Duration) {
	p.t.Helper()
	p.step(phase, d, func(ga *v1alpha1.GPUReservation) {
		p.r.billBeforeRelease(context.Background(), ga)
		p.r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForClaimDeletion, "released")
	})
	if n := len(p.held) - 1; p.held[n][1].IsZero() {
		p.stop()
	}
}

func (p *billedPath) applyHealth(ga *v1alpha1.GPUReservation, taint string, layout int) {
	claim := &resourcev1.ResourceClaim{Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Driver: "a", Pool: "n1", Device: "gpu-0-p1"}}},
	}}}
	p.r.applyCardHealth(ga, claim, healthSlices(taint, layout), false)
}

// health reads the card: taint "" is healthy. billed: the billing stops and
// starts with it.
func (p *billedPath) health(phase int, d time.Duration, taint string, layout int, billed bool) {
	p.t.Helper()
	p.step(phase, d, func(ga *v1alpha1.GPUReservation) { p.applyHealth(ga, taint, layout) })
	switch sick := taint != "" || layout == cardOffBus; {
	case !billed:
	case sick:
		p.stop()
	default:
		p.hold()
	}
}

// end is the last step of a deletion: the record ends, the finalizer goes.
func (p *billedPath) end(phase int, d time.Duration) {
	p.t.Helper()
	p.api.now = p.api.now.Add(d)
	p.run(phase, func() {
		ctx := context.Background()
		ga := p.api.ga.DeepCopy()
		ga.ManagedFields = nil
		p.r.trimPending(ctx, ga)
		if err := p.r.endBilling(ctx, ga); err != nil {
			p.t.Fatal(err)
		}
	})
	p.api.ga = nil
}

// price is a new price of the pool from the controller's now.
func (p *billedPath) price(phase int, d time.Duration) {
	p.t.Helper()
	p.step(phase, d, func(*v1alpha1.GPUReservation) {
		p.api.pool.Status.AppliedPricing = append(p.api.pool.Status.AppliedPricing, v1alpha1.AppliedPriceWeight{
			PriceWeight: v1alpha1.PriceWeight{CostPerGBHour: strconv.Itoa(len(p.api.pool.Status.AppliedPricing) + 1)}, EffectiveFrom: metav1.Now()})
	})
}

// paths are the ways a billed hour begins and ends. A GPU is given at the
// start; every other time is since the step before.
var paths = []struct {
	name string
	run  func(p *billedPath)
}{
	{"released", func(p *billedPath) {
		p.give(atStart, 0)
		p.release(atEnd, 2*time.Hour)
		p.end(after, time.Minute)
	}},
	{"released, pods keep it 9 hours more", func(p *billedPath) {
		p.give(atStart, 0)
		p.step(atEnd, 2*time.Hour, nil)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"used again by pods after the release", func(p *billedPath) {
		p.give(atStart, 0)
		p.release(atEnd, 2*time.Hour)
		p.step(after, time.Hour, func(ga *v1alpha1.GPUReservation) {
			p.r.turn(ga, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonClaimInUse, "used again")
		})
		p.hold()
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"GPU lost, deleted 5 days later", func(p *billedPath) {
		p.give(atStart, 0)
		p.lose(atEnd, 2*time.Hour)
		p.step(after, time.Hour, nil)
		p.end(after, 120*time.Hour)
	}},
	{"GPU lost and given again", func(p *billedPath) {
		p.give(atStart, 0)
		p.lose(atEnd, 2*time.Hour)
		p.give(after, 20*time.Minute)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"GPU lost twice", func(p *billedPath) {
		p.give(atStart, 0)
		p.lose(atEnd, 2*time.Hour)
		p.give(after, 20*time.Minute)
		p.lose(after, 3*time.Hour)
		p.give(after, 20*time.Minute)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"unhealthy card", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.health(after, time.Hour, "memoryErrors", cardWhole, false)
		p.release(after, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"card off the bus", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atEnd, 2*time.Hour, "", cardOffBus, true)
		p.release(after, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"unhealthy card, recovered", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.health(after, 5*time.Hour, "", cardWhole, true)
		p.release(after, 4*time.Hour)
		p.end(after, time.Minute)
	}},
	{"unhealthy card, the clock wrong at the recovery", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atStart, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.health(atEnd, 5*time.Hour, "", cardWhole, true)
		p.release(after, 4*time.Hour)
		p.end(after, time.Minute)
	}},
	{"given to a claim that had waited", func(p *billedPath) {
		p.waited = 20 * time.Hour
		p.give(atStart, 0)
		p.release(atEnd, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"given to a claim that had waited, new prices", func(p *billedPath) {
		p.waited = 20 * time.Hour
		p.give(atStart, 0)
		p.price(atStart, time.Hour)
		p.release(atEnd, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"given to a claim that had waited, records not writable", func(p *billedPath) {
		p.give(atStart, 0)
		p.lose(atStart, time.Hour)
		p.waited = 20 * time.Hour
		p.api.now = p.api.now.Add(21 * time.Hour)
		p.api.noRecords = true
		p.give(atStart, 0)
		p.release(atEnd, 9*time.Hour)
		p.step(after, time.Hour, nil)
		p.api.noRecords = false
		p.end(after, 20*time.Hour)
	}},
	{"unhealthy card twice", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atStart, time.Hour, "memoryErrors", cardWhole, true)
		p.health(atStart, time.Hour, "", cardWhole, true)
		p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"unhealthy card, then lost and given again", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.step(after, time.Hour, func(ga *v1alpha1.GPUReservation) { p.r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "lost") })
		p.give(after, 20*time.Minute)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"given with a card already unhealthy", func(p *billedPath) { // billed, as before: the fault is older than the hold
		p.give(atStart, 0)
		p.health(atStart, time.Hour, "memoryErrors", cardWhole, true)
		p.step(atStart, time.Hour, func(ga *v1alpha1.GPUReservation) { p.r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "lost") })
		p.give(atEnd, 20*time.Minute)
		p.health(after, time.Hour, "memoryErrors", cardWhole, false)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"unhealthy card, the pause off", func(p *billedPath) {
		p.pause(false)
		p.give(atStart, 0)
		p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, false)
		p.release(after, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"the pause switched off during a fault", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.pause(false)
		p.health(after, time.Hour, "memoryErrors", cardWhole, false)
		p.release(after, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"new price", func(p *billedPath) {
		p.give(atStart, 0)
		p.price(atEnd, 2*time.Hour)
		p.step(after, time.Minute, nil)
		p.release(after, 6*time.Hour)
		p.end(after, 100*time.Hour)
	}},
	{"unhealthy card in the second it was given", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atStart, 0, "memoryErrors", cardWhole, true)
		p.release(atEnd, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"unhealthy and well again in the second it was given", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atStart, 0, "memoryErrors", cardWhole, true)
		p.health(atStart, 0, "", cardWhole, true)
		p.release(atEnd, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"well again and unhealthy in one second", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atStart, time.Hour, "memoryErrors", cardWhole, true)
		p.health(atStart, time.Hour, "", cardWhole, true)
		p.health(atStart, 0, "memoryErrors", cardWhole, true)
		p.release(atEnd, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"new price in the second of the start and of the end", func(p *billedPath) {
		p.give(atStart, 0)
		p.price(atStart, 0)
		p.price(atEnd, 2*time.Hour)
		p.release(atEnd, 0)
		p.end(after, time.Minute)
	}},
	{"new price, GPU lost, given again", func(p *billedPath) {
		p.give(atStart, 0)
		p.price(atEnd, 2*time.Hour)
		p.lose(after, time.Hour)
		p.give(after, 20*time.Minute)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"new team, then new level", func(p *billedPath) {
		p.give(atStart, 0)
		p.move(atEnd, 2*time.Hour, teams.DefaultTeamKey, "blue")
		p.move(after, time.Hour, teams.DefaultLevelKey, "high")
		p.release(after, 6*time.Hour)
		p.end(after, time.Minute)
	}},
	{"new team after 4 hours, for 8 more", func(p *billedPath) {
		p.give(atStart, 0)
		p.move(atEnd, 4*time.Hour, teams.DefaultTeamKey, "blue")
		p.release(after, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"new organisation, then back", func(p *billedPath) {
		p.give(atStart, 0)
		p.move(atEnd, 4*time.Hour, orgKey, "north")
		p.move(after, 5*time.Hour, orgKey, "")
		p.release(after, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"new level, GPU lost at once", func(p *billedPath) {
		p.give(atStart, 0)
		p.move(atEnd, 4*time.Hour, teams.DefaultLevelKey, "high")
		p.lose(after, 10*time.Minute)
		p.end(after, 100*time.Hour)
	}},
	{"new team, the end written 9 hours late", func(p *billedPath) {
		p.give(atStart, 0)
		p.move(atEnd, 4*time.Hour, teams.DefaultTeamKey, "blue")
		p.api.noRecords = true
		p.release(after, 4*time.Hour)
		p.step(after, 9*time.Hour, nil)
		p.api.noRecords = false
		p.end(after, time.Minute)
	}},
	{"new team and a new price together", func(p *billedPath) {
		p.give(atStart, 0)
		p.api.ns.Labels = maps.Clone(p.api.ns.Labels)
		p.api.ns.Labels[teams.DefaultTeamKey] = "blue"
		p.price(atEnd, 4*time.Hour)
		p.owned(v1alpha1.KindTimed)
		p.step(after, time.Hour, nil)
		p.release(after, 7*time.Hour)
		p.end(after, time.Minute)
	}},
	{"Lifetime, then Timed again", func(p *billedPath) {
		p.give(atStart, 0)
		p.step(atEnd, 4*time.Hour, func(ga *v1alpha1.GPUReservation) {
			ga.Spec.Kind, ga.Spec.Approval = v1alpha1.KindLifetime, &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}
			p.r.turn(ga, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive, "active")
		})
		p.owned(v1alpha1.KindLifetime)
		p.api.ga.Spec.Kind = v1alpha1.KindTimed
		p.step(after, 5*time.Hour, func(ga *v1alpha1.GPUReservation) {
			meta.RemoveStatusCondition(&ga.Status.Conditions, v1alpha1.ConditionLifetime)
		})
		p.owned(v1alpha1.KindTimed)
		p.release(after, 8*time.Hour)
		p.end(after, time.Minute)
	}},
	{"the pause switched on during a fault", func(p *billedPath) {
		p.pause(false)
		p.give(atStart, 0)
		p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.pause(true)
		p.step(after, time.Hour, func(ga *v1alpha1.GPUReservation) { p.applyHealth(ga, "memoryErrors", cardWhole) })
		p.release(after, 6*time.Hour)
		p.end(after, time.Minute)
	}},
	{"the pause switched on during a fault, after a new price", func(p *billedPath) {
		switchedOnAfter(p, func() { p.price(after, time.Hour) })
	}},
	{"the pause switched on during a fault, after a new team", func(p *billedPath) {
		switchedOnAfter(p, func() { p.move(after, time.Hour, teams.DefaultTeamKey, "blue") })
	}},
	{"Lifetime approved", func(p *billedPath) {
		p.give(atStart, 0)
		p.api.ga.Spec.Kind, p.api.ga.Spec.Approval = v1alpha1.KindLifetime, &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}
		p.step(atEnd, 2*time.Hour, func(ga *v1alpha1.GPUReservation) {
			p.r.turn(ga, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive, "active")
		})
		p.owned(v1alpha1.KindLifetime)
		p.step(after, time.Hour, nil)
		p.release(after, 6*time.Hour)
		p.end(after, time.Minute)
	}},
	{"whole cards, GPU lost", func(p *billedPath) {
		n, m := int32(2), *sliceOf("80Gi")
		p.api.ga.Spec.Memory, p.api.ga.Spec.Cards, p.api.pool.Status.CardMemory = nil, &n, &m
		p.give(atStart, 0)
		p.lose(atEnd, 2*time.Hour)
		p.end(after, 120*time.Hour)
	}},
	{"records not writable from the end on", func(p *billedPath) {
		p.give(atStart, 0)
		p.api.noRecords = true
		p.lose(atEnd, 2*time.Hour)
		p.step(after, time.Hour, nil)
		p.api.noRecords = false
		p.end(after, 120*time.Hour)
	}},
	{"records not writable for a whole hold", func(p *billedPath) {
		p.give(atStart, 0)
		p.lose(atStart, time.Hour)
		p.api.noRecords = true
		p.give(atStart, time.Hour)
		p.lose(atEnd, 2*time.Hour)
		p.step(after, time.Hour, nil)
		p.give(after, 20*time.Minute)
		p.step(after, 20*time.Hour, nil)
		p.api.noRecords = false
		p.step(after, time.Minute, nil)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"namespace not readable while given", func(p *billedPath) {
		p.give(atStart, 0)
		p.lose(atStart, time.Hour)
		p.api.noNamespace = true
		p.give(atStart, time.Hour)
		p.lose(atEnd, 2*time.Hour)
		p.give(after, 20*time.Minute)
		p.api.noNamespace = false
		p.step(after, 20*time.Hour, nil)
		p.release(after, time.Hour)
		p.end(after, time.Minute)
	}},
	{"pool not readable at the end", func(p *billedPath) {
		p.give(atStart, 0)
		p.api.noPool = true
		p.lose(atEnd, 2*time.Hour)
		p.step(after, time.Hour, nil)
		p.api.noPool = false
		p.end(after, 120*time.Hour)
	}},
	{"ledger rebuilt at a restart", func(p *billedPath) {
		p.give(atStart, 0)
		p.run(atStart, func() {
			ledger := &billing.Ledger{}
			if err := ledger.Rebuild(context.Background(), p.r.backend().store, time.Now()); err != nil {
				p.t.Fatal(err)
			}
			p.r.billing.Store(&billingBackend{store: p.r.backend().store, ledger: ledger})
		})
		p.lose(atEnd, 2*time.Hour)
		p.give(after, 20*time.Minute)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"restart between the end and the record", func(p *billedPath) {
		p.give(atStart, 0)
		bill := p.r.billing
		p.r.billing = nil // the end is stored, and the controller stops
		p.step(atEnd, 2*time.Hour, func(ga *v1alpha1.GPUReservation) { p.r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "lost") })
		p.stop()
		p.r.billing = bill
		p.give(after, 20*time.Minute)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"stopped as the GPU was given, to a claim that had waited", func(p *billedPath) {
		p.waited, p.api.stop = 20*time.Hour, true
		p.give(atStart, 0)
		p.step(atEnd, time.Hour, nil)
		p.release(atEnd, time.Hour)
		p.end(after, time.Minute)
	}},
	{"stopped as the card was well again", func(p *billedPath) {
		p.give(atStart, 0)
		p.health(atStart, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.api.stop = true
		p.health(atEnd, 5*time.Hour, "", cardWhole, true)
		p.release(after, 4*time.Hour)
		p.end(after, time.Minute)
	}},
	{"stopped as the card was well again, at the edge of a month", func(p *billedPath) {
		p.api.now = time.Date(2027, time.March, 31, 18, 0, 0, 0, time.UTC)
		p.give(atStart, 0)
		p.health(atStart, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.api.stop = true
		p.health(atEnd, 4*time.Hour, "", cardWhole, true)
		p.release(after, 2*time.Hour)
		p.end(after, time.Minute)
	}},
	{"stopped as the GPU was lost, for 9 hours", func(p *billedPath) {
		p.give(atStart, 0)
		p.api.stop = true
		p.lose(atEnd, 2*time.Hour)
		p.give(after, 9*time.Hour)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"stopped at the release, for 9 hours", func(p *billedPath) {
		p.give(atStart, 0)
		p.api.stop = true
		p.release(atEnd, 2*time.Hour)
		p.end(after, 9*time.Hour)
	}},
	{"stopped as the card failed, for 9 hours", func(p *billedPath) {
		p.give(atStart, 0)
		p.api.stop = true
		p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, true)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"the list of ended holds full", func(p *billedPath) {
		p.unlisted = true
		p.give(atStart, 0)
		p.step(atEnd, 2*time.Hour, func(ga *v1alpha1.GPUReservation) {
			old := metav1.NewTime(p.api.now.Add(-24 * time.Hour))
			for range v1alpha1.MaxPendingCloses {
				ga.Status.PendingCloses = append(ga.Status.PendingCloses, v1alpha1.PendingClose{Start: old, End: old, ClaimCreated: &old})
			}
			p.r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, "lost")
		})
		p.stop()
		p.give(after, 20*time.Minute)
		p.release(after, 9*time.Hour)
		p.end(after, time.Minute)
	}},
	{"gone without its release", func(p *billedPath) { // an orphan: its end is when it was found
		p.give(atStart, 0)
		p.api.now = p.api.now.Add(2 * time.Hour)
		p.api.ga = nil
		p.run(atEnd, func() { (&billingKeeper{r: p.r, now: time.Now}).run(context.Background()) })
		p.stop()
	}},
}

// switchedOnAfter turns the pause on during a fault, after a change that split
// the hold since. The part the change closed is final, so the hours until then
// stay charged, as the setting was: the pause begins at the change.
func switchedOnAfter(p *billedPath, change func()) {
	p.pause(false)
	p.give(atStart, 0)
	p.health(atEnd, 2*time.Hour, "memoryErrors", cardWhole, false)
	p.stop()
	change()
	// By a wrong clock the change may not have come yet: then the fault.
	if iv := p.api.record.Spec.Intervals; len(iv) > 1 {
		p.held[0][1] = iv[1].Start.Time
	} else if p.clock == ([3]time.Duration{}) && !strings.HasPrefix(p.api.dates, "undated") {
		p.t.Errorf("the change did not split the hold: %+v", iv)
	}
	p.pause(true)
	p.step(after, time.Hour, func(ga *v1alpha1.GPUReservation) { p.applyHealth(ga, "memoryErrors", cardWhole) })
	p.release(after, 6*time.Hour)
	p.end(after, time.Minute)
}

// clocks are how the controller's clock can be wrong: how far ahead it is at
// the start, at the first end and after it.
var clocks = []struct {
	name string
	off  [3]time.Duration
}{
	{"right", [3]time.Duration{}},
	{"4 minutes ahead", [3]time.Duration{4 * time.Minute, 4 * time.Minute, 4 * time.Minute}},
	{"4 minutes behind", [3]time.Duration{-4 * time.Minute, -4 * time.Minute, -4 * time.Minute}},
	{"3 hours ahead at the start, then right", [3]time.Duration{3 * time.Hour, 0, 0}},
	{"3 hours ahead at the start, right after the end", [3]time.Duration{3 * time.Hour, 3 * time.Hour, 0}},
	{"3 hours ahead always", [3]time.Duration{3 * time.Hour, 3 * time.Hour, 3 * time.Hour}},
	{"3 hours ahead at the end, then right", [3]time.Duration{0, 3 * time.Hour, 0}},
	{"3 hours ahead from the end", [3]time.Duration{0, 3 * time.Hour, 3 * time.Hour}},
	{"3 hours behind at the end, then right", [3]time.Duration{0, -3 * time.Hour, 0}},
	{"3 hours behind from the end", [3]time.Duration{0, -3 * time.Hour, -3 * time.Hour}},
	{"1 hour behind at the end, then right", [3]time.Duration{0, -time.Hour, 0}},
	{"3 hours behind at the start, then right", [3]time.Duration{-3 * time.Hour, 0, 0}},
	// Set back by exactly what had passed: two times fall in the same second.
	{"the end in the second of the start", [3]time.Duration{0, -2 * time.Hour, 0}},
	{"the end in the second of the start, the clock stays", [3]time.Duration{0, -2 * time.Hour, -2 * time.Hour}},
	{"the next start in the second of the last end", [3]time.Duration{0, 0, -20 * time.Minute}},
	{"the recovery in the second of the pause", [3]time.Duration{0, 0, -5 * time.Hour}},
	{"the recovery in the second of the start", [3]time.Duration{0, 0, -7 * time.Hour}},
	{"the start in the second of a claim that waited", [3]time.Duration{-20 * time.Hour, 0, 0}},
	{"40 days ahead at the end, then right", [3]time.Duration{0, 960 * time.Hour, 0}},
	{"40 days behind at the end, then right", [3]time.Duration{0, -960 * time.Hour, 0}},
}

// guardAlone is in how many cases of TestBilledPaths the guard of the record
// alone charges too much without a flag: nothing in the record contradicts a
// start inside its claim's own wait, a recovery dated too early, or a late end
// recorded after that time. The time of the turns is what stops them, or its
// mark when it is not known (decision 103).
const guardAlone = 31

// TestBilledPaths: each way a billed hour begins and ends, with each clock of
// the controller, through its own steps. While the API server's answers have a
// date the charge is what was held, to the second of the clock's rounding,
// whatever the controller's clock says, and every charged row lies within one
// stretch that was held: hours too many of one must not hide behind hours
// missing of another. Nothing is flagged then: the guard had nothing to do.
// Without a date, and only then, hours can be withheld, marked: never one too
// many.
func TestBilledPaths(t *testing.T) {
	unflagged := 0
	for _, dates := range []string{dated, serverWrong, serverFirst, nodeFirst, undated, undatedStart, undatedEnd, undatedAfter, guardOnly} {
		for _, path := range paths {
			for _, clock := range clocks {
				t.Run(fmt.Sprintf("%s/%s/%s", dates, path.name, clock.name), func(t *testing.T) {
					p := newBilledPath(t, clock.off)
					p.api.dates = dates
					path.run(p)
					if charged, held, flagged := checkBilledPath(t, p); dates == guardOnly && charged > held && !flagged {
						unflagged++
					}
				})
			}
		}
	}
	if unflagged != guardAlone {
		t.Errorf("the guard alone: %d cases too much without a flag, want %d", unflagged, guardAlone)
	}
}

// checkBilledPath returns the hours charged and held, the latter with the
// rounding of its ends. guardOnly is counted, not judged.
func checkBilledPath(t *testing.T, p *billedPath) (charged, held float64, flagged bool) {
	t.Helper()
	for _, h := range p.held {
		held += h[1].Sub(h[0]).Hours()
	}
	if p.api.record == nil {
		t.Fatal("no billing record")
	}
	rec, _, err := p.r.backend().store.Get(t.Context(), "u")
	if err != nil {
		t.Fatal(err)
	}
	// Both ends of a stretch are up to a second early: the header has no
	// fractions. A clock within a minute of the right one is used as it is.
	early, rounding := clockTolerance+2*time.Second, float64(2*len(p.held)+2)/3600
	oneRight := slices.Contains([]string{dated, serverWrong, serverFirst, nodeFirst}, p.api.dates)
	now := p.api.now.Add(90 * 24 * time.Hour)
	for m := (billing.Month{Year: 2026, Month: time.October}); !m.Start().After(now); m = billing.MonthOf(m.End()) {
		for _, row := range billing.Rows([]billing.Record{rec}, m, now) {
			units, in := 1, slices.ContainsFunc(p.held, func(h [3]time.Time) bool {
				return !row.Start.Before(h[0].Add(-early)) && !row.End.After(h[1].Add(early))
			})
			if len(p.cards) > 0 { // each billed card was held all along, one after another if they swap
				units = int(row.Cards)
				var had time.Duration
				for _, h := range p.held {
					had += max(0, earlierOf(row.End, h[1].Add(early)).Sub(laterOf(row.Start, h[0].Add(-early))))
				}
				in = had >= time.Duration(units)*row.End.Sub(row.Start)
			}
			charged += float64(units) * float64(row.Seconds) / 3600
			flagged = flagged || row.Impossible
			if p.api.dates != guardOnly && row.Seconds > 1 && !in {
				t.Errorf("OVERCHARGED: %s to %s, in no stretch that was held", row.Start.Format("01-02 15:04:05"), row.End.Format("01-02 15:04:05"))
			}
			// Without a date a change waits, with the old owner: as in an outage.
			if oneRight && row.Seconds > 1 && p.foreign(row, early) {
				t.Errorf("BILLED TO ANOTHER: %s to %s to %+v", row.Start.Format("01-02 15:04:05"), row.End.Format("01-02 15:04:05"), row.Attrs)
			}
		}
	}
	// Two turns per stretch, and a change of its owner, each dated at most the
	// difference too short.
	differ, turns := 0.0, float64(2*len(p.held)+len(p.owners)-1)
	if len(p.cards) > 0 { // the turn of one card also cuts the hours of the others
		turns *= float64(len(p.cards))
		rounding *= float64(len(p.cards))
	}
	for _, off := range p.clock {
		differ = max(differ, off.Abs().Hours())
	}
	switch {
	case p.api.dates == guardOnly:
	case charged > held+rounding:
		t.Errorf("OVERCHARGED: %.3f h, held %.3f (flagged %v)", charged, held, flagged)
	case oneRight && p.unlisted:
	case oneRight && differ == 0 && (charged < held-rounding || flagged):
		t.Errorf("charged %.3f h, held %.3f, flagged %v: want what was held", charged, held, flagged)
	case p.api.dates != undated && !flagged && !p.warned() && charged < held-rounding-turns*differ:
		t.Errorf("MISSING MORE THAN THE DIFFERENCE: %.3f h, held %.3f", charged, held)
	case p.api.dates != undated:
	case charged < held-rounding && !flagged && !p.warned():
		t.Errorf("MISSING IN SILENCE: %.3f h, held %.3f", charged, held)
	}
	if t.Failed() || testing.Verbose() {
		for _, iv := range rec.Intervals {
			t.Logf("%s to %s, claim %s, %s, wrong end %v, undated %v", iv.Start.Format("01-02 15:04:05"), iv.End.Format("01-02 15:04:05"),
				iv.ClaimCreated.Format("01-02 15:04"), iv.CloseReason, iv.WrongEnd, iv.Undated)
		}
		t.Logf("held %.3f, charged %.3f, flagged %v, overruns %v", held, charged, flagged, rec.Overruns)
	}
	return charged, held + rounding, flagged
}

// warned tells whether a hold was announced as missing.
func (p *billedPath) warned() bool {
	var all []string
	for len(p.events) > 0 {
		all = append(all, <-p.events)
	}
	return slices.ContainsFunc(all, func(e string) bool { return strings.Contains(e, eventBillingHoldNotRecorded) })
}
