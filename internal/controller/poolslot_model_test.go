package controller

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The slot of a managed pool over a cluster in memory with its own clock,
// where a request can be carried out after its sender gave up on it. The
// tests of poolslot_test.go run the same code against an API server.

const (
	slotModelPool  = "model.example.com"
	slotModelQuota = 2
	// requestTimeout is the API server's default --request-timeout: a request
	// is carried out within it, or never.
	requestTimeout = time.Minute
)

var errNoAnswer = errors.New("no answer")

// slotWorld is the cluster.
type slotWorld struct {
	*memCluster
	now  time.Time
	late []lateRequest
	// patch, when set, is what becomes of the next write of a status: it may
	// call do now, later or never, and returns the answer.
	patch func(do func() error) error
	trace []string
	made  int // claims ever made
}

type lateRequest struct {
	at time.Time
	do func()
}

// slotConfig says what the claims of the pool ask for.
var slotConfig = Config{Pools: []string{slotModelPool}, ManagedPools: []string{slotModelPool}, ProductAttribute: "product",
	PoolCards: map[string]PoolCards{slotModelPool: {Driver: slotModelPool, Model: "m"}}}

func newSlotWorld() *slotWorld {
	w := &slotWorld{memCluster: &memCluster{}, now: time.Unix(1_800_000_000, 0)}
	w.put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{teams.DefaultTeamKey: "t"}}},
		acceptedClass(slotModelPool, 1))
	w.put(guardObjects(poolguard.Record{Settled: true})...)
	return w
}

func (w *slotWorld) log(format string, args ...any) {
	w.trace = append(w.trace, w.now.UTC().Format("15:04:05 ")+fmt.Sprintf(format, args...))
}

// request adds a request of 20Gi, of the team t.
func (w *slotWorld) request(i int) *v1alpha1.GPUReservation {
	ga := queueAssignment(fmt.Sprintf("r%d", i), slotModelPool, i, v1alpha1.PhasePending, v1alpha1.ReasonNoCapacity)
	ga.Namespace, ga.Spec.Memory, ga.UID = "ns", sliceOf("20Gi"), types.UID(fmt.Sprintf("uid-%d", i))
	w.put(&ga)
	return &ga
}

func (w *slotWorld) class() *v1alpha1.GPUPoolClass {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.objs[memKey(&v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}})].DeepCopyObject().(*v1alpha1.GPUPoolClass)
}

// slot is the reservation that has the slot, "" when it is free.
func (w *slotWorld) slot() string {
	if a := w.class().Status.Allocation; a != nil && a.Slot != nil {
		return a.Slot.Name
	}
	return ""
}

func (w *slotWorld) deletePool() {
	class := w.class()
	class.DeletionTimestamp = &metav1.Time{Time: w.now}
	w.put(class)
}

func (w *slotWorld) claims() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, o := range w.objs {
		if _, ok := o.(*resourcev1.ResourceClaim); ok {
			n++
		}
	}
	return n
}

// makeClaim is the API server making the claim of the reservation.
func (w *slotWorld) makeClaim(ga *v1alpha1.GPUReservation) error {
	claim := buildClaim(ga, slotModelPool, slotModelPool, nil)
	nameCards(claim, slotConfig.namedCards()[slotModelPool].text)
	claim.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ga, v1alpha1.GroupVersion.WithKind("GPUReservation"))}
	w.mu.Lock()
	_, made := w.objs[memKey(claim)]
	w.mu.Unlock()
	if made {
		return apierrors.NewAlreadyExists(schema.GroupResource{}, claim.Name)
	}
	w.put(claim)
	w.made++
	return nil
}

// dropClaim is the end of the reservation's claim.
func (w *slotWorld) dropClaim(ga *v1alpha1.GPUReservation) {
	w.drop(&resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}})
}

// later lets the API server carry a request out after d.
func (w *slotWorld) later(d time.Duration, do func()) {
	w.late = append(w.late, lateRequest{w.now.Add(d), do})
}

// advance moves the clock, and calls seen after each late request.
func (w *slotWorld) advance(d time.Duration, seen func()) {
	end := w.now.Add(d)
	for {
		slices.SortStableFunc(w.late, func(a, b lateRequest) int { return a.at.Compare(b.at) })
		if len(w.late) == 0 || w.late[0].at.After(end) {
			break
		}
		next := w.late[0]
		w.late, w.now = w.late[1:], next.at
		next.do()
		seen()
	}
	w.now = end
}

// slotClient is a controller's client: it reads its copy and writes to the
// cluster.
type slotClient struct {
	*memCluster
	world *slotWorld
}

func (c slotClient) Status() client.SubResourceWriter { return slotStatus{world: c.world} }

type slotStatus struct {
	client.SubResourceWriter
	world *slotWorld
}

// Patch writes the status on the version that was read, as the API server
// does.
func (s slotStatus) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	sent := obj.DeepCopyObject().(*v1alpha1.GPUPoolClass)
	do := func() error {
		class := s.world.class()
		if class.ResourceVersion != sent.ResourceVersion {
			return apierrors.NewConflict(schema.GroupResource{}, class.Name, errors.New("changed"))
		}
		class.Status = *sent.Status.DeepCopy()
		s.world.put(class)
		return nil
	}
	if patch := s.world.patch; patch != nil {
		s.world.patch = nil
		if err := patch(do); err != nil {
			return err
		}
	} else if err := do(); err != nil {
		return err
	}
	obj.SetResourceVersion(s.world.class().ResourceVersion)
	return nil
}

// slotProcess is one controller process.
type slotProcess struct {
	*GPUReservationReconciler
	name  string
	copy  *memCluster
	state *slotState
	// The reconcile under way: 0 none, 1 no claim in the copy, 2 decided, 3
	// with the slot.
	step  int
	ga    *v1alpha1.GPUReservation
	turn  queueTurn
	began time.Time
}

func (w *slotWorld) start(name string) *slotProcess {
	copied := w.copyNow()
	c := slotClient{memCluster: copied, world: w}
	p := &slotProcess{GPUReservationReconciler: freshReconciler(c, w.memCluster), name: name, copy: copied}
	p.slots = newPoolSlots(slotConfig, c, w.memCluster)
	p.slots.id, p.slots.now = name, func() time.Time { return w.now }
	p.state = &p.queues.pool(slotModelPool).slot
	return p
}

// enter is enterPool without the second of real time between two looks at the
// copy.
func (p *slotProcess) enter(ctx context.Context, ga *v1alpha1.GPUReservation) (queueTurn, queueView, error) {
	for _, f := range []*freshCopy{p.fresh, p.state.fresh} {
		if f != nil {
			f.looked = time.Time{}
		}
	}
	return p.enterPool(ctx, ga, slotModelPool, nil)
}

// take is a reconcile up to the request for the claim: the slot is ga's. The
// pool's lock is given back, as at the end of the reconcile.
func (p *slotProcess) take(t *testing.T, ga *v1alpha1.GPUReservation) queueTurn {
	t.Helper()
	turn, _, err := p.enter(t.Context(), ga)
	if err != nil {
		t.Fatal(err)
	}
	defer turn.done()
	if err := p.slots.takeSlot(t.Context(), turn.class, ga); err != nil {
		t.Fatal(err)
	}
	return turn
}

// TestPoolSlotOneRequest: a slot stands for one request for a claim. Whoever
// finds one, also the reservation it was taken for, first waits until it is
// known what became of that request: a second one would be answered while the
// first is still on its way, and "pool deleted, slot free" would be wrong.
func TestPoolSlotOneRequest(t *testing.T) {
	t.Run("the same reservation, after no answer", func(t *testing.T) {
		w := newSlotWorld()
		ga, p := w.request(0), w.start("a")
		p.slots.claimAnswered(t.Context(), p.take(t, ga).class, ga, context.DeadlineExceeded)
		_, _, err := p.enter(t.Context(), ga)
		wantWait(t, "the next try of the same reservation", err)
		w.advance(slotSettle-time.Second, func() {})
		_, _, err = p.enter(t.Context(), ga)
		wantWait(t, "a second before the end", err)
		if w.slot() != ga.Name {
			t.Errorf("the slot is held by %q, want still %s", w.slot(), ga.Name)
		}
		w.advance(time.Second, func() {})
		p.take(t, ga)
	})
	t.Run("the time counts from the last request", func(t *testing.T) {
		w := newSlotWorld()
		ga, p := w.request(0), w.start("a")
		for try := range 3 {
			p.slots.claimAnswered(t.Context(), p.take(t, ga).class, ga, context.DeadlineExceeded)
			_, _, err := p.enter(t.Context(), ga)
			wantWait(t, fmt.Sprintf("just after request %d", try+1), err)
			w.advance(requestTimeout, func() {})
			_, _, err = p.enter(t.Context(), ga)
			wantWait(t, fmt.Sprintf("a minute after request %d", try+1), err)
			w.advance(slotSettle-requestTimeout, func() {})
		}
	})
	t.Run("the write that frees the slot comes late", func(t *testing.T) {
		w := newSlotWorld()
		ga, p := w.request(0), w.start("a")
		turn := p.take(t, ga)
		var free func() error
		w.patch = func(do func() error) error { free = do; return errNoAnswer }
		p.slots.claimAnswered(t.Context(), turn.class, ga, apierrors.NewForbidden(schema.GroupResource{}, "x", errors.New("a quota")))
		if turn, _, err := p.enter(t.Context(), ga); err == nil { // it may go on only with a slot of its own
			if err := p.slots.takeSlot(t.Context(), turn.class, ga); err != nil {
				t.Fatal(err)
			}
			turn.done()
			_ = free()
			if w.slot() == "" {
				t.Error("the slot is free while the claim is being made")
			}
			return
		}
		if err := free(); err != nil {
			t.Fatal(err)
		}
		p.take(t, ga)
	})
}

// TestPoolSlotClaimThereBefore: the claim of an earlier request arrives between
// the look at the copy, which starts a reconcile, and the slot. No second
// request may be sent: that first claim would be taken for its answer.
func TestPoolSlotClaimThereBefore(t *testing.T) {
	w := newSlotWorld()
	ga, p := w.request(0), w.start("a")
	if err := w.makeClaim(ga); err != nil {
		t.Fatal(err)
	}
	p.copy.catchUp(w.memCluster) // the reconcile has already read the copy
	turn, _, err := p.enter(t.Context(), ga)
	if err != nil {
		t.Fatal(err)
	}
	wantWait(t, "a reservation that has its claim", p.slots.takeSlot(t.Context(), turn.class, ga))
	turn.done()
	if w.slot() != "" {
		t.Errorf("the slot is held by %s", w.slot())
	}
	w.dropClaim(ga)
	p.take(t, ga) // without one it goes on
}

// TestPoolSlotClaimOfATenant: a claim under the reservation's name that the
// controller did not make is not the answer to its request. It keeps no slot:
// else one team could stop the pool for all.
func TestPoolSlotClaimOfATenant(t *testing.T) {
	w := newSlotWorld()
	ga, other, p := w.request(0), w.request(1), w.start("a")
	tenants := func() {
		t.Helper()
		if err := w.makeClaim(ga); err != nil {
			t.Fatal(err)
		}
		var claim resourcev1.ResourceClaim
		if err := w.Get(t.Context(), client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}, &claim); err != nil {
			t.Fatal(err)
		}
		claim.Labels = nil
		w.put(&claim)
	}
	tenants()
	turn := p.take(t, ga) // the API server then says that the name is taken
	p.slots.claimAnswered(t.Context(), turn.class, ga, apierrors.NewAlreadyExists(schema.GroupResource{}, "x"))
	if w.slot() != "" {
		t.Errorf("the slot is held by %s", w.slot())
	}
	w.dropClaim(ga)

	p.slots.claimAnswered(t.Context(), p.take(t, ga).class, ga, context.DeadlineExceeded)
	tenants()
	_, _, err := p.enter(t.Context(), other)
	wantWait(t, "just after a request without an answer", err)
	w.advance(slotSettle, func() {})
	p.take(t, other)
}

// TestPoolSlotClocksApart: the controller before was ahead by exactly the time
// a slot is kept, so the next slot carries the same second. It is another one.
func TestPoolSlotClocksApart(t *testing.T) {
	w := newSlotWorld()
	ga, a, b := w.request(0), w.start("a"), w.start("b")
	a.slots.now = func() time.Time { return w.now.Add(slotSettle) }
	a.take(t, ga)
	_, _, err := b.enter(t.Context(), ga)
	wantWait(t, "the slot of the controller before", err)
	w.advance(slotSettle, func() {})
	b.slots.claimAnswered(t.Context(), b.take(t, ga).class, ga, context.DeadlineExceeded)
	_, _, err = b.enter(t.Context(), ga)
	wantWait(t, "just after a request without an answer", err)
}

// TestPoolSlotNameWithoutAnswer: a controller writes its name on the pool and
// gets no answer. It must still compare its copy before it decides there.
func TestPoolSlotNameWithoutAnswer(t *testing.T) {
	ctx := t.Context()
	w := newSlotWorld()
	held, ga := w.request(0), w.request(1)
	p := w.start("new")
	if err := w.makeClaim(held); err != nil {
		t.Fatal(err)
	}
	p.fresh = nil // the first look of the whole controller is another one
	w.patch = func(do func() error) error { return errors.Join(do(), errNoAnswer) }
	if _, _, err := p.enter(ctx, ga); !errors.Is(err, errNoAnswer) {
		t.Fatalf("%v, want %v", err, errNoAnswer)
	}
	if turn, _, err := p.enter(ctx, ga); !errors.Is(err, errCopyBehind) {
		turn.done()
		t.Fatalf("the next try, on a copy without a claim of the pool: %v, want %v", err, errCopyBehind)
	}
	p.copy.catchUp(w.memCluster)
	p.take(t, ga)
}

// TestPoolSlotUntilTheCopyShowsTheClaim: a claim made without an answer is
// found. The slot stays until the controller's own copy has the claim and its
// reservation, which the quota of the next request is counted from.
func TestPoolSlotUntilTheCopyShowsTheClaim(t *testing.T) {
	ctx := t.Context()
	w := newSlotWorld()
	p := w.start("a")
	first, second := w.request(0), w.request(1) // the copy has neither yet
	p.fresh, p.state.fresh = nil, nil
	class := w.class()
	class.Status.Allocation = &v1alpha1.PoolAllocation{Controller: "a",
		Slot: &v1alpha1.PoolAllocationSlot{Namespace: "ns", Name: first.Name, UID: first.UID, Since: metav1.NewTime(w.now)}}
	w.put(class)
	if err := w.makeClaim(first); err != nil {
		t.Fatal(err)
	}
	stays := func(what string) {
		t.Helper()
		_, _, err := p.enter(ctx, second)
		wantWait(t, what, err)
		if w.slot() != first.Name {
			t.Errorf("%s: the slot is held by %q, want still %s", what, w.slot(), first.Name)
		}
	}
	stays("the copy has neither the claim nor its reservation")
	p.copy.put(first)
	w.advance(2*slotSettle, func() {}) // a claim that exists never runs out
	stays("the copy lacks the claim")
	p.copy.catchUp(w.memCluster)
	turn, v, err := p.enter(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	defer turn.done()
	if n := len(v.Held["t"]); n != 1 || w.slot() != "" {
		t.Errorf("%d claims counted, slot %q, want 1 and free", n, w.slot())
	}
}

// TestTendSlots: a slot left by a controller that stopped is settled although
// nobody asks for a GPU.
func TestTendSlots(t *testing.T) {
	w := newSlotWorld()
	ga := w.request(0)
	w.start("stopped").take(t, ga)
	if err := w.makeClaim(ga); err != nil {
		t.Fatal(err)
	}
	w.deletePool()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- w.start("next").tendSlots(ctx) }()
	for end := time.Now().Add(10 * time.Second); w.slot() != ""; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the slot is never freed: a removal would wait for ever")
		}
	}
	cancel()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

// TestTendSlotSaysThatThePoolPlacesNobody: the metric behind the alert is 1
// while the slot of a pool is left without an answer, and 0 again after, also
// for a pool that is being removed.
func TestTendSlotSaysThatThePoolPlacesNobody(t *testing.T) {
	w := newSlotWorld()
	ga, p := w.request(0), w.start("a")
	t.Cleanup(func() { poolRequestsHeld.DeleteLabelValues(slotModelPool) })
	held := func(what string, want float64) {
		t.Helper()
		err := p.tendSlot(t.Context(), slotModelPool)
		var m dto.Metric
		if werr := poolRequestsHeld.WithLabelValues(slotModelPool).Write(&m); werr != nil {
			t.Fatal(werr)
		}
		if got := m.GetGauge().GetValue(); got != want {
			t.Errorf("%s: %v (%v), want %v", what, got, err, want)
		}
	}
	held("a free slot", 0)
	turn := p.take(t, ga)
	held("a request without an answer", 1)
	p.slots.claimAnswered(t.Context(), turn.class, ga, nil)
	held("answered", 0)
	w.start("b").tend(t)
	w.patch = func(func() error) error { return errNoAnswer }
	held("another process has the pool, and nothing can be written", 1)
	held("written", 0)
	w.deletePool()
	held("a pool being removed", 0)
}

// TestTendSlotWhenTheSlotCannotBeTaken: a free slot is looked at without a
// write, so that alone would not show that the pool cannot be written.
func TestTendSlotWhenTheSlotCannotBeTaken(t *testing.T) {
	w := newSlotWorld()
	ga, p := w.request(0), w.start("a")
	t.Cleanup(func() { poolRequestsHeld.DeleteLabelValues(slotModelPool) })
	held := func() float64 {
		t.Helper()
		_ = p.tendSlot(t.Context(), slotModelPool)
		var m dto.Metric
		if err := poolRequestsHeld.WithLabelValues(slotModelPool).Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetGauge().GetValue()
	}
	if held() != 0 {
		t.Fatal("a free slot: want 0")
	}
	turn, _, err := p.enter(t.Context(), ga)
	if err != nil {
		t.Fatal(err)
	}
	noRight := func(func() error) error {
		return apierrors.NewForbidden(schema.GroupResource{}, slotModelPool, errors.New("no right"))
	}
	w.patch = noRight
	if err := p.slots.takeSlot(t.Context(), turn.class, ga); err == nil {
		t.Fatal("the slot is taken without the right")
	}
	turn.done()
	for look := range 2 {
		w.patch = noRight
		if held() != 1 {
			t.Errorf("look %d without the right to write: want 1", look+1)
		}
	}
	w.patch = nil
	if held() != 0 {
		t.Error("the right is back, and nobody asks for a GPU: want 0")
	}
	writes := 0
	w.patch = func(do func() error) error { writes++; return do() }
	if held() != 0 || writes != 0 {
		t.Errorf("one more look writes %d times, want 0: the status is written, nothing is left to try", writes)
	}
}

// deadlineReader keeps the time a look at the cluster was given.
type deadlineReader struct {
	client.Client
	given time.Duration
}

func (d *deadlineReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if end, ok := ctx.Deadline(); ok {
		d.given = time.Until(end)
	}
	return d.Client.List(ctx, list, opts...)
}

// TestPoolSlotTimeOfTheLook: the comparison of the copy has its own time
// (freshCopyTimeout), not that of one request about the slot: a large cluster
// would never get there.
func TestPoolSlotTimeOfTheLook(t *testing.T) {
	w := newSlotWorld()
	p := w.start("a")
	live := &deadlineReader{Client: w.memCluster}
	p.slots.live = live
	if _, err := p.slots.enter(t.Context(), p.state, slotModelPool); err != nil {
		t.Fatal(err)
	}
	if live.given <= slotTimeout {
		t.Errorf("the look has %s, want up to %s", live.given, freshCopyTimeout)
	}
}

// tend is one look of tendSlots.
func (p *slotProcess) tend(t *testing.T) {
	t.Helper()
	if err := p.tendSlot(t.Context(), slotModelPool); err != nil {
		t.Fatal(err)
	}
}

// TestPoolRemovedWhileBehind: while a new controller's copy is behind, a
// reservation is judged from the API server (whileBehind), so its pool's
// removal is too: the copy would let it be renewed.
func TestPoolRemovedWhileBehind(t *testing.T) {
	w := newSlotWorld()
	p := w.start("a")
	w.deletePool()
	p.readLive()
	if removed, err := p.slots.removed(t.Context(), p.client, slotModelPool); err != nil || !removed {
		t.Errorf("removed %v, %v, want true", removed, err)
	}
}

// next does the next thing of the process, whatever it is.
func (p *slotProcess) next(w *slotWorld, rnd *rand.Rand, requests []*v1alpha1.GPUReservation, gone map[string]bool) {
	ctx := context.Background()
	if p.step > 0 && w.now.Sub(p.began) >= reconcileTimeout {
		w.log("%s has no time left for %s", p.name, p.ga.Name)
		if p.step == 3 {
			p.slots.claimAnswered(ctx, p.turn.class, p.ga, context.DeadlineExceeded)
		}
		if p.step > 1 {
			p.turn.done()
		}
		p.step = 0
		return
	}
	switch p.step {
	case 0:
		if rnd.IntN(4) == 0 {
			if p.state.fresh != nil {
				p.state.fresh.looked = time.Time{}
			}
			_, err := p.slots.enter(ctx, p.state, slotModelPool)
			w.log("%s tends: %v", p.name, err)
			return
		}
		// ensureClaim reads the copy before it takes the pool's lock.
		ga := requests[rnd.IntN(len(requests))]
		if gone[ga.Name] || p.copy.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ClaimName(ga.Name)}, &resourcev1.ResourceClaim{}) == nil {
			return
		}
		w.log("%s finds no claim of %s in its copy", p.name, ga.Name)
		p.ga, p.began, p.step = ga, w.now, 1
	case 1:
		p.step = 0
		turn, v, err := p.enter(ctx, p.ga)
		if err != nil {
			w.log("%s enters for %s: %v", p.name, p.ga.Name, err)
			return
		}
		limit := resource.MustParse(strconv.Itoa(slotModelQuota*20) + "Gi")
		req := quota.Request{Team: "t", Pool: slotModelPool, Namespace: p.ga.Namespace, Memory: *p.ga.Spec.Memory}
		w.log("%s enters for %s, the team holds %d", p.name, p.ga.Name, len(v.Held["t"]))
		if !quota.Check(req, quota.Limits{Team: &limit}, v.Held["t"]).Allowed {
			turn.done()
			return
		}
		p.turn, p.step = turn, 2
	case 2:
		p.step = 3
		err := p.slots.takeSlot(ctx, p.turn.class, p.ga)
		w.log("%s takes the slot for %s: %v", p.name, p.ga.Name, err)
		if err != nil {
			p.turn.done()
			p.step = 0
		}
	case 3:
		ga, answer := p.ga, error(context.DeadlineExceeded)
		switch rnd.IntN(8) {
		case 0:
			answer = apierrors.NewForbidden(schema.GroupResource{}, ga.Name, errors.New("exceeded quota: a ResourceQuota"))
		case 1:
			_ = w.makeClaim(ga)
		case 2: // lost
		case 3, 4:
			w.later(time.Duration(rnd.Int64N(int64(requestTimeout))), func() { w.log("LATE claim of %s: %v", ga.Name, w.makeClaim(ga)) })
		default:
			answer = w.makeClaim(ga)
		}
		w.log("%s asks for the claim of %s: %v", p.name, ga.Name, answer)
		p.slots.claimAnswered(ctx, p.turn.class, ga, answer)
		switch {
		case answer == nil, apierrors.IsAlreadyExists(answer):
			p.turn.claimCreated(ga)
		case !refused(answer):
			p.turn.claimUnsure(ga)
		}
		p.turn.done()
		p.step = 0
	}
}

// slotHistory plays one random history: up to three processes at once, each
// stopped anywhere, their clocks up to four minutes apart, copies that are
// behind, answers lost, requests carried out late, and the pool deleted at any
// moment. With releases, reservations are released and claims deleted to be made
// again (recreateClaim) too, and the quota is not judged: a late claim of a
// released reservation holds nothing for long. It returns what went wrong, with
// the history, and whether the removal could finish.
func slotHistory(seed uint64, releases bool) (wrong string, removed bool) {
	w, rnd := newSlotWorld(), rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // a repeatable history, not a secret
	var requests []*v1alpha1.GPUReservation
	gone := map[string]bool{}
	reservations := 5
	if releases {
		reservations = 2 // more happens to each
	}
	for i := range reservations {
		requests = append(requests, w.request(i))
	}
	started := 0
	start := func() *slotProcess {
		started++
		p := w.start(strconv.Itoa(started))
		ahead := time.Duration(rnd.IntN(240)-120) * time.Second
		p.slots.now = func() time.Time { return w.now.Add(ahead) }
		w.log("process %d starts, its clock %s ahead", started, ahead)
		return p
	}
	// look is what the operator does: once deleted and free, no claim comes.
	atRemoval, deleted := 0, false
	look := func() {
		if !removed && deleted && w.slot() == "" {
			removed, atRemoval = true, w.made
			w.log("OPERATOR: deleted and slot free, %d claims made", w.made)
		}
		switch {
		case wrong != "":
		case removed && w.made > atRemoval:
			wrong = "a claim came after the pool was deleted and its slot free\n" + strings.Join(w.trace, "\n")
		case !releases && w.claims() > slotModelQuota:
			wrong = fmt.Sprintf("%d claims for a quota of %d\n%s", w.claims(), slotModelQuota, strings.Join(w.trace, "\n"))
		}
	}
	processes := []*slotProcess{start()}
	for range 90 {
		if w.patch == nil && rnd.IntN(8) == 0 {
			fate, after := rnd.IntN(3), time.Duration(rnd.Int64N(int64(requestTimeout)))
			w.patch = func(do func() error) error {
				switch fate {
				case 0:
					w.log("a write of the status gets no answer: %v", do())
				case 1:
					w.log("a write of the status is lost")
				default:
					w.log("a write of the status comes late")
					w.later(after, func() { w.log("LATE write of the status: %v", do()) })
				}
				return errNoAnswer
			}
		}
		one := processes[rnd.IntN(len(processes))]
		switch k := rnd.IntN(20); {
		case k == 0 && len(processes) < 3:
			processes = append(processes, start())
		case k == 1 && len(processes) > 1:
			w.log("%s stops", processes[0].name)
			processes = processes[1:]
		case k == 2 && !deleted && rnd.IntN(2) == 0:
			deleted = true
			w.deletePool()
			w.log("the pool is DELETED")
		case k == 3 && releases:
			ga := requests[rnd.IntN(len(requests))]
			w.dropClaim(ga)
			if rnd.IntN(4) == 0 {
				gone[ga.Name] = true
				w.drop(ga)
				w.log("%s is released", ga.Name)
			} else {
				w.log("the claim of %s is deleted, to be made again", ga.Name)
			}
		case k <= 6:
			one.copy.catchUp(w.memCluster)
			w.log("the copy of %s catches up", one.name)
		case k <= 8:
			w.advance(time.Duration(rnd.IntN(35))*time.Second, look)
		default:
			one.next(w, rnd, requests, gone)
		}
		look()
	}
	// Whatever is left, a new process frees the slot once nothing fails.
	w.advance(2*time.Minute, look)
	w.patch = nil
	last := start()
	for range 6 {
		last.copy.catchUp(w.memCluster)
		_, err := last.slots.enter(context.Background(), last.state, slotModelPool)
		w.log("%s tends: %v", last.name, err)
		w.advance(30*time.Second, look)
	}
	if look(); wrong == "" && w.slot() != "" {
		wrong = "the slot is never free\n" + strings.Join(w.trace, "\n")
	}
	return wrong, removed
}

// TestPoolSlotHistories plays random histories. Nothing in one of them gives
// a claim after "pool deleted and slot free", or one over the quota, or leaves
// the slot taken.
func TestPoolSlotHistories(t *testing.T) {
	for releases, histories := range map[bool]int{false: 2000, true: 8000} {
		t.Run(fmt.Sprintf("releases %v", releases), func(t *testing.T) {
			removals, failed := 0, 0
			for seed := range histories {
				wrong, removed := slotHistory(uint64(seed), releases) //nolint:gosec // never negative
				if removed {
					removals++
				}
				if wrong != "" {
					if failed++; failed == 1 {
						t.Errorf("history %d: %s", seed, wrong)
					}
				}
			}
			if failed > 0 {
				t.Errorf("%d of %d histories went wrong", failed, histories)
			}
			if removals < histories/10 {
				t.Errorf("only %d of %d histories remove the pool: they show nothing", removals, histories)
			}
		})
	}
}
