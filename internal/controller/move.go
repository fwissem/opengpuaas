package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/inventory"
	"github.com/fwissem/dra-gpu-portal/internal/placement"
)

// Moving unused reservations (docs/architecture.md, section 5, "Packing"):
// an assignment whose claim no pod uses is only a reservation, and the
// controller may re-point it to a fuller card so that a whole card, or more
// room on fewer cards, becomes free. Off by default
// (--move-unused-reservations, or the policy parameter key
// moveUnusedReservations, which overrides the flag so an administrator can
// switch it without a rollout).
//
// A claim's allocation cannot be changed and its name is what the users'
// manifests reference, so a move releases the claim, deletes it and lets the
// normal path make it again under the same name; placement, which then sees
// the source device free, prefers the fuller card. The sequence runs in the
// reconcile of the chosen assignment (startMove), under the pool's lock of
// the one-placement-at-a-time gate:
//
//  1. the assignment and its claim are read from the API server: the move is
//     abandoned unless the assignment is still Reserved, not deleting, not
//     about to expire, and its claim's only reservedFor entry is the
//     assignment's own (no pod uses it);
//  2. placement runs on the inventory without this device: the move is
//     abandoned unless a fuller card can take the size and the move
//     strictly reduces the number of partly used cards;
//  3. condition Moving=True is written (the phase stays Reserved);
//  4. the assignment's entry is removed and the allocation cleared in one
//     status patch guarded by the claim's resourceVersion: a pod that the
//     scheduler reserved the claim for since step 1 makes it fail, and the
//     move is abandoned with nothing changed;
//  5. the claim is deleted with its UID and resourceVersion as
//     preconditions;
//  6. the next reconciles make the claim again (ensureClaim, placement) and
//     reserve it; Moving then becomes false with reason ReservationMoved and
//     an event names both cards. A pod that references the claim between 5
//     and 6 waits Pending until the new claim is reserved.
//
// A moving assignment counts as in flight for the gate (buildQueueView and
// poolQueue.moving), so no other placement of the pool races the move.

// Policy parameter keys of the setting. The controller reads them and never
// writes them.
const (
	MoveUnusedReservationsKey = "moveUnusedReservations"
	MoveIntervalKey           = "moveInterval"

	// DefaultMoveInterval is the default of --move-interval.
	DefaultMoveInterval = 5 * time.Minute

	// moveRequestTTL bounds how long a chosen move waits for its reconcile.
	moveRequestTTL = time.Minute
	// moveNotifyMargin is added to the interval before the next evaluation of
	// a pool that just had a move, so that it is past the rate limit.
	moveNotifyMargin = 100 * time.Millisecond

	eventReservationMoving = "ReservationMoving"
	eventReservationMoved  = "ReservationMoved"
	eventMoveAbandoned     = "MoveAbandoned"
	eventMoveFailed        = "MoveFailed"
)

// moveSettings is the effective setting: on, and the interval between two
// moves of a pool.
type moveSettings struct {
	On       bool
	Interval time.Duration
}

// moveSettingsFrom applies the policy parameter keys over the flags. A key
// that is absent or empty leaves the flag's value; an invalid value is
// ignored and returned in problems, by key.
func moveSettingsFrom(data map[string]string, flags moveSettings) (moveSettings, map[string]string) {
	s := flags
	problems := map[string]string{}
	if v := strings.TrimSpace(data[MoveUnusedReservationsKey]); v != "" {
		switch strings.ToLower(v) {
		case "true":
			s.On = true
		case "false":
			s.On = false
		default:
			problems[MoveUnusedReservationsKey] = fmt.Sprintf("%q is neither true nor false", data[MoveUnusedReservationsKey])
		}
	}
	if v := strings.TrimSpace(data[MoveIntervalKey]); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			problems[MoveIntervalKey] = fmt.Sprintf("%q is not a duration such as 5m", data[MoveIntervalKey])
		case d <= 0:
			problems[MoveIntervalKey] = fmt.Sprintf("%q is not positive", data[MoveIntervalKey])
		default:
			s.Interval = d
		}
	}
	return s, problems
}

// moveRequest is a move the evaluator chose, waiting for the reconcile of
// its assignment.
type moveRequest struct {
	Pool, FromCard, FromDevice, ToCard string
	At                                 time.Time
}

// moveState is the controller's state of the setting, shared by the
// reconciles and the evaluator (run by the sizes publisher).
type moveState struct {
	flags moveSettings
	// events enqueues the reconcile of a chosen assignment.
	events chan event.GenericEvent

	mu       sync.Mutex
	current  moveSettings
	lastPick map[string]time.Time
	pending  map[types.UID]moveRequest
	// logged are the invalid values already logged, by key.
	logged map[string]string
	// notify asks for an evaluation (the publisher's Notify); wake tells
	// the publisher's timer that the interval changed.
	notify func()
	wake   chan struct{}
	// beforeRelease, when set, runs between the checks and the guarded
	// patch (step 4). The suite uses it to make a pod appear there.
	beforeRelease func(ctx context.Context, claim *resourcev1.ResourceClaim)
}

func newMoveState(on bool, interval time.Duration) *moveState {
	f := moveSettings{On: on, Interval: interval}
	return &moveState{
		flags:    f,
		current:  f,
		events:   make(chan event.GenericEvent, 64),
		lastPick: map[string]time.Time{},
		pending:  map[types.UID]moveRequest{},
		logged:   map[string]string{},
		wake:     make(chan struct{}, 1),
	}
}

// settings returns the last effective setting.
func (m *moveState) settings() moveSettings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.current
}

// interval is the current interval, for the publisher's timer.
func (m *moveState) interval() time.Duration { return m.settings().Interval }

// update computes the setting from the parameter ConfigMap's data, logs an
// invalid value once per change and a change of the setting, and returns it.
func (m *moveState) update(ctx context.Context, data map[string]string) moveSettings {
	s, problems := moveSettingsFrom(data, m.flags)
	m.mu.Lock()
	defer m.mu.Unlock()
	log := logf.FromContext(ctx)
	for key, problem := range problems {
		if v, seen := m.logged[key]; seen && v == data[key] {
			continue
		}
		m.logged[key] = data[key]
		log.Info("invalid reservation move setting in the policy parameters is ignored", "key", key, "problem", problem,
			"moveUnusedReservations", s.On, "moveInterval", s.Interval.String())
	}
	for key := range m.logged {
		if _, bad := problems[key]; !bad {
			delete(m.logged, key)
		}
	}
	if s != m.current {
		log.Info("reservation move setting", "moveUnusedReservations", s.On, "moveInterval", s.Interval.String(),
			"previousOn", m.current.On, "previousInterval", m.current.Interval.String())
		if s.Interval != m.current.Interval {
			select {
			case m.wake <- struct{}{}:
			default:
			}
		}
		m.current = s
	}
	return s
}

// mayPick reports whether the pool may have a move now: none was chosen
// within the interval.
func (m *moveState) mayPick(pool string, now time.Time, interval time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	last, ok := m.lastPick[pool]
	return !ok || now.Sub(last) >= interval
}

// pick records a chosen move and schedules the pool's next evaluation once
// the interval has passed.
func (m *moveState) pick(uid types.UID, req moveRequest, interval time.Duration) {
	m.mu.Lock()
	m.lastPick[req.Pool] = req.At
	m.pending[uid] = req
	notify := m.notify
	m.mu.Unlock()
	if notify != nil {
		time.AfterFunc(interval+moveNotifyMargin, notify)
	}
}

// take returns and forgets the move chosen for the assignment, if any and
// recent.
func (m *moveState) take(uid types.UID, now time.Time) (moveRequest, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	req, ok := m.pending[uid]
	if !ok {
		return moveRequest{}, false
	}
	delete(m.pending, uid)
	return req, now.Sub(req.At) <= moveRequestTTL
}

// setBeforeRelease installs the suite's hook (nil removes it).
func (m *moveState) setBeforeRelease(f func(ctx context.Context, claim *resourcev1.ResourceClaim)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.beforeRelease = f
}

func (m *moveState) hook() func(ctx context.Context, claim *resourcev1.ResourceClaim) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.beforeRelease
}

// movingEntry is a move this process started, until the reservation is
// back or the move is given up.
type movingEntry struct {
	uid types.UID
	at  time.Time
	// oldClaim is the UID of the claim the move releases.
	oldClaim         types.UID
	fromCard, toCard string
	fromDevice       string
}

// isMoving reports whether the assignment's Moving condition is true.
func isMoving(ga *v1alpha1.GPUAssignment) bool {
	return meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionMoving)
}

// movingSince is when the Moving condition became true.
func movingSince(ga *v1alpha1.GPUAssignment) time.Time {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionMoving); c != nil {
		return c.LastTransitionTime.Time
	}
	return time.Time{}
}

// moveIneligible returns why the reservation of the assignment may not be
// moved, or "": it must be Reserved, not deleting, not moving, used by no
// pod and not expire within the interval; its claim must be the
// assignment's, allocated one device, not deleting, and reserved for the
// assignment only.
func moveIneligible(ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim, now time.Time, interval time.Duration) string {
	switch {
	case !ga.DeletionTimestamp.IsZero():
		return "the assignment is being deleted"
	case ga.Status.Phase != v1alpha1.PhaseReserved || !meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved):
		return fmt.Sprintf("the assignment is %s, not Reserved", ga.Status.Phase)
	case isMoving(ga):
		return "the assignment is already moving"
	case ga.Status.ExpiresAt == nil || !ga.Status.ExpiresAt.After(now.Add(interval)):
		return "the assignment expires within the interval"
	case len(ga.Status.Consumers) > 0:
		return "pods use the claim"
	case claim == nil:
		return "the claim is not found"
	case !metav1.IsControlledBy(claim, ga):
		return "the claim is not controlled by the assignment"
	case !claim.DeletionTimestamp.IsZero():
		return "the claim is being deleted"
	case claim.Status.Allocation == nil || len(claim.Status.Allocation.Devices.Results) != 1:
		return "the claim is not allocated one device"
	}
	for _, ref := range claim.Status.ReservedFor {
		if ref.UID != ga.UID {
			if ref.Resource == "pods" && ref.APIGroup == "" {
				return fmt.Sprintf("pod %s uses the claim", ref.Name)
			}
			return fmt.Sprintf("%s %s uses the claim", ref.Resource, ref.Name)
		}
	}
	if reservationIndex(claim.Status.ReservedFor, ga.UID) < 0 {
		return "the claim is not reserved for the assignment"
	}
	return ""
}

// moveInput is what the evaluation of a move reads: the pool's class and
// driver, the slices and the claims (the controller's), and the inventory
// options with the cards reserved for whole-card use.
type moveInput struct {
	Class  *resourcev1.DeviceClass
	Driver string
	Slices []resourcev1.ResourceSlice
	Claims []resourcev1.ResourceClaim
	Opts   inventory.Options
}

// moveCandidate is a worthwhile move.
type moveCandidate struct {
	Assignment *v1alpha1.GPUAssignment
	Claim      *resourcev1.ResourceClaim
	// FromCard and ToCard are the cards' attribute values (the card names
	// status.card shows), else their inventory IDs.
	FromCard, ToCard string
	FromDevice       string
	// ToDevice is the device the evaluation assumed on ToCard; the
	// scheduler may take another free one of the size.
	ToDevice string
	// PartlyBefore and PartlyAfter count the pool's partly used cards.
	PartlyBefore, PartlyAfter int
	// SourceEmpty tells that the move frees the source card entirely, and
	// SourceLeft is what remains of it afterwards (placement.RemainingRatio).
	SourceEmpty bool
	SourceLeft  float64
	Reason      string
}

// cardName is how a card is named in messages: its card attribute, else its
// inventory ID.
func cardName(c *inventory.Card) string {
	if c.Attribute != "" {
		return c.Attribute
	}
	return c.ID
}

// cardUsed reports whether a device of the card is allocated: what its
// counter set has left is less than what it offers, or, for a card without
// counters, a device is not free.
func cardUsed(c *inventory.Card) bool {
	if len(c.Capacity) > 0 {
		for name, total := range c.Capacity {
			if rem, ok := c.Remaining[name]; ok && rem.Cmp(total) < 0 {
				return true
			}
		}
		return false
	}
	for _, d := range c.Members {
		if !d.Free {
			return true
		}
	}
	return false
}

// partlyUsedCards counts the cards of the pool that are used and still have
// a free device.
func partlyUsedCards(p *inventory.Pool) int {
	n := 0
	for i := range p.Cards {
		if c := &p.Cards[i]; cardUsed(c) && c.FreeDevices() > 0 {
			n++
		}
	}
	return n
}

// cardHolding returns the card of the pool that holds the device.
func cardHolding(p *inventory.Pool, resourcePool, device string) *inventory.Card {
	for i := range p.Cards {
		for _, d := range p.Cards[i].Members {
			if d.Name == device && d.Pool == resourcePool {
				return &p.Cards[i]
			}
		}
	}
	return nil
}

// cardByID returns the card of the pool with that ID.
func cardByID(p *inventory.Pool, id string) *inventory.Card {
	for i := range p.Cards {
		if p.Cards[i].ID == id {
			return &p.Cards[i]
		}
	}
	return nil
}

// targetDevice is the device of the card a claim of the size would most
// likely get: the position preference's choice, else the first free device
// of the size.
func targetDevice(c inventory.Card, size resource.Quantity) (inventory.Device, bool) {
	if pos, ok := placement.ChoosePosition(c, size); ok {
		for _, d := range c.Members {
			if d.Name == pos.Device {
				return d, true
			}
		}
	}
	for _, d := range c.Members {
		if d.Free && d.Memory.Cmp(size) == 0 {
			return d, true
		}
	}
	return inventory.Device{}, false
}

// claimsExcept returns the claims without the one with the UID.
func claimsExcept(claims []resourcev1.ResourceClaim, uid types.UID) []resourcev1.ResourceClaim {
	out := make([]resourcev1.ResourceClaim, 0, len(claims))
	for _, c := range claims {
		if c.UID != uid {
			out = append(out, c)
		}
	}
	return out
}

// evaluateMove decides whether moving the assignment's reservation is
// worthwhile. The assignment and its claim have passed moveIneligible. It
// returns the candidate, or why there is none. Placement runs on the
// inventory without the claim (placement.Choose): the move needs a card
// other than the source, and the pool must have strictly fewer partly used
// cards afterwards, which is the case when the source card is left empty
// next to a card already in use, or the target card is filled.
func evaluateMove(ctx context.Context, in moveInput, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim) (*moveCandidate, string, error) {
	res := claim.Status.Allocation.Devices.Results[0]
	if res.Driver != in.Driver {
		return nil, fmt.Sprintf("the device is of driver %s, not of the pool's %s", res.Driver, in.Driver), nil
	}
	before, err := inventory.Build(ctx, in.Class, in.Driver, in.Slices, in.Claims, in.Opts)
	if err != nil {
		return nil, "", err
	}
	src := cardHolding(before, res.Pool, res.Device)
	if src == nil {
		return nil, fmt.Sprintf("device %s is not in the inventory of pool %s", res.Device, in.Class.Name), nil
	}
	without := claimsExcept(in.Claims, claim.UID)
	minus, err := inventory.Build(ctx, in.Class, in.Driver, in.Slices, without, in.Opts)
	if err != nil {
		return nil, "", err
	}
	choice, ok := placement.Choose(minus, ga.Spec.Memory)
	switch {
	case !ok:
		return nil, "no card can take the size", nil
	case choice.Card.ID == src.ID:
		return nil, fmt.Sprintf("card %s is already the fullest card that can take %s", cardName(src), ga.Spec.Memory.String()), nil
	}
	dev, ok := targetDevice(choice.Card, ga.Spec.Memory)
	if !ok {
		return nil, fmt.Sprintf("card %s has no free device of %s", cardName(&choice.Card), ga.Spec.Memory.String()), nil
	}
	moved := resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "move-target", UID: "move-target"},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: in.Driver, Pool: dev.Pool, Device: dev.Name}},
		}}},
	}
	after, err := inventory.Build(ctx, in.Class, in.Driver, in.Slices, append(without, moved), in.Opts)
	if err != nil {
		return nil, "", err
	}
	pb, pa := partlyUsedCards(before), partlyUsedCards(after)
	if pa >= pb {
		return nil, fmt.Sprintf("not worthwhile: %d partly used cards before the move, %d after", pb, pa), nil
	}
	srcAfter := cardByID(after, src.ID)
	c := &moveCandidate{
		Assignment: ga, Claim: claim,
		FromCard: cardName(src), ToCard: cardName(&choice.Card),
		FromDevice: res.Device, ToDevice: dev.Name,
		PartlyBefore: pb, PartlyAfter: pa,
	}
	if srcAfter != nil {
		c.SourceEmpty = !cardUsed(srcAfter)
		c.SourceLeft = placement.RemainingRatio(*srcAfter)
	}
	c.Reason = fmt.Sprintf("%s; partly used cards %d -> %d", choice.Reason, pb, pa)
	if c.SourceEmpty {
		c.Reason = fmt.Sprintf("frees card %s; %s", c.FromCard, c.Reason)
	}
	return c, "", nil
}

// compareCandidates orders the candidates from the best: the one that
// reduces the partly used cards the most, then frees the most of its card,
// then the oldest.
func compareCandidates(a, b *moveCandidate) int {
	if c := cmp.Compare(b.PartlyBefore-b.PartlyAfter, a.PartlyBefore-a.PartlyAfter); c != 0 {
		return c
	}
	if c := cmp.Compare(b.SourceLeft, a.SourceLeft); c != 0 {
		return c
	}
	return queueCompare(a.Assignment, b.Assignment)
}

// moveSkip is an assignment of the pool considered and left where it is.
type moveSkip struct {
	Assignment *v1alpha1.GPUAssignment
	Reason     string
}

// chooseMove returns the best worthwhile move of the pool's assignments, or
// nil, with why each assignment considered is not moved. claims holds the
// claims by namespace and name.
func chooseMove(ctx context.Context, in moveInput, pool string, assignments []v1alpha1.GPUAssignment,
	claims map[types.NamespacedName]*resourcev1.ResourceClaim, now time.Time, interval time.Duration) (*moveCandidate, []moveSkip, error) {
	var cands []*moveCandidate
	var skipped []moveSkip
	for i := range assignments {
		ga := &assignments[i]
		if ga.Spec.Pool != pool {
			continue
		}
		claim := claims[types.NamespacedName{Namespace: ga.Namespace, Name: assignmentClaimName(ga)}]
		if why := moveIneligible(ga, claim, now, interval); why != "" {
			skipped = append(skipped, moveSkip{ga, why})
			continue
		}
		c, why, err := evaluateMove(ctx, in, ga, claim)
		if err != nil {
			return nil, nil, err
		}
		if c == nil {
			skipped = append(skipped, moveSkip{ga, why})
			continue
		}
		cands = append(cands, c)
	}
	if len(cands) == 0 {
		return nil, skipped, nil
	}
	slices.SortStableFunc(cands, compareCandidates)
	for _, c := range cands[1:] {
		skipped = append(skipped, moveSkip{c.Assignment, "another reservation of the pool is a better move"})
	}
	return cands[0], skipped, nil
}

// poolBusy returns why the gate's view of the pool forbids a move now, or
// "": a claim of the pool waits for the scheduler (in flight, stuck or past
// the cap), another assignment moves, or a request waits for its turn.
func poolBusy(v queueView) string {
	for _, l := range []struct {
		what string
		list []*v1alpha1.GPUAssignment
	}{{"in flight", v.InFlight}, {"waiting for the scheduler and stuck", v.Stuck}, {"waiting for the scheduler past the cap", v.TimedOut}, {"waiting for its turn", v.Waiting}} {
		if len(l.list) > 0 {
			return fmt.Sprintf("assignment %s/%s of the pool is %s", l.list[0].Namespace, l.list[0].Name, l.what)
		}
	}
	return ""
}

// claimIndex maps the claims by namespace and name.
func claimIndex(claims []resourcev1.ResourceClaim) map[types.NamespacedName]*resourcev1.ResourceClaim {
	out := make(map[types.NamespacedName]*resourcev1.ResourceClaim, len(claims))
	for i := range claims {
		out[client.ObjectKeyFromObject(&claims[i])] = &claims[i]
	}
	return out
}

// evaluateMoves runs on every refresh of the sizes publisher (slices,
// claims and their releases, the resync, the move timer) with the data of
// the parameter ConfigMap. When the setting is on, it chooses at most one
// move per pool per interval and enqueues the chosen assignment's
// reconcile, which carries the move out (startMove).
func (r *GPUAssignmentReconciler) evaluateMoves(ctx context.Context, data map[string]string) {
	s := r.moves.update(ctx, data)
	if !s.On {
		return
	}
	log := logf.FromContext(ctx).WithName("moves")
	var assignments v1alpha1.GPUAssignmentList
	var sl resourcev1.ResourceSliceList
	var claimList resourcev1.ResourceClaimList
	for _, l := range []client.ObjectList{&assignments, &sl, &claimList} {
		if err := r.client.List(ctx, l); err != nil {
			log.Error(err, "list objects to evaluate reservation moves")
			return
		}
	}
	claims := claimIndex(claimList.Items)
	now := time.Now()
	for _, pool := range r.cfg.Pools {
		if !r.moves.mayPick(pool, now, s.Interval) {
			continue
		}
		var class resourcev1.DeviceClass
		if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
			continue
		}
		lim := queueLimit{Now: now, Timeout: r.queues.timeout()}
		q := r.queues.pool(pool)
		q.mu.Lock()
		v := buildQueueView(&v1alpha1.GPUAssignment{}, pool, assignments.Items, claims, nil, lim)
		addMoving(&v, q, assignments.Items, types.UID(""), lim)
		q.mu.Unlock()
		if busy := poolBusy(v); busy != "" {
			log.V(1).Info("reservation moves of the pool wait", "pool", pool, "reason", busy)
			continue
		}
		opts := r.inventoryOptions()
		opts.FullCardOnly = cardSet(parseCardList(data[fullCardOnlyKey(pool)]))
		in := moveInput{Class: &class, Driver: DriverName(&class), Slices: sl.Items, Claims: claimList.Items, Opts: opts}
		best, skipped, err := chooseMove(ctx, in, pool, assignments.Items, claims, now, s.Interval)
		if err != nil {
			log.Error(err, "evaluate reservation moves", "pool", pool)
			continue
		}
		for _, sk := range skipped {
			log.V(1).Info("reservation move decision", "pool", pool, "candidate", sk.Assignment.Namespace+"/"+sk.Assignment.Name,
				"from", sk.Assignment.Status.Card, "to", "", "reason", sk.Reason, "move", false)
		}
		if best == nil {
			continue
		}
		ga := best.Assignment
		log.Info("reservation move decision", "pool", pool, "candidate", ga.Namespace+"/"+ga.Name,
			"from", best.FromCard, "fromDevice", best.FromDevice, "to", best.ToCard, "reason", best.Reason, "move", true)
		r.moves.pick(ga.UID, moveRequest{Pool: pool, FromCard: best.FromCard, FromDevice: best.FromDevice, ToCard: best.ToCard, At: now}, s.Interval)
		select {
		case r.moves.events <- event.GenericEvent{Object: ga.DeepCopy()}:
		default:
			log.Info("reservation move not enqueued: the queue is full", "candidate", ga.Namespace+"/"+ga.Name)
		}
	}
}

// addMoving adds to the view the moves this process started that the view
// does not show yet (the cache may lag), except self's. q.mu is held.
func addMoving(v *queueView, q *poolQueue, assignments []v1alpha1.GPUAssignment, self types.UID, lim queueLimit) {
	if len(q.moving) == 0 {
		return
	}
	shown := map[types.UID]bool{}
	for _, l := range [][]*v1alpha1.GPUAssignment{v.InFlight, v.Stuck, v.TimedOut} {
		for _, a := range l {
			shown[a.UID] = true
		}
	}
	for i := range assignments {
		a := &assignments[i]
		e, ok := q.moving[client.ObjectKeyFromObject(a)]
		if !ok || e.uid != a.UID || a.UID == self || shown[a.UID] || !a.DeletionTimestamp.IsZero() {
			continue
		}
		v.Since[a.UID] = e.at
		if lim.expired(e.at) {
			v.TimedOut = append(v.TimedOut, a)
		} else {
			v.InFlight = append(v.InFlight, a)
		}
	}
	slices.SortFunc(v.InFlight, queueCompare)
	slices.SortFunc(v.TimedOut, queueCompare)
}

// forgetMovesOf drops the moves of assignments that are gone. q.mu is held.
func forgetMovesOf(q *poolQueue, live map[types.NamespacedName]types.UID) {
	for key, e := range q.moving {
		if live[key] != e.uid {
			delete(q.moving, key)
		}
	}
}

// readMoveParams reads the parameter ConfigMap's data, uncached; nil when
// --policy-params is empty or the ConfigMap does not exist.
func (r *GPUAssignmentReconciler) readMoveParams(ctx context.Context) (map[string]string, error) {
	if r.cfg.PolicyParams.Name == "" {
		return nil, nil
	}
	var cm corev1.ConfigMap
	if err := r.apiReader.Get(ctx, r.cfg.PolicyParams, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the policy parameters %s: %w", r.cfg.PolicyParams, err)
	}
	return cm.Data, nil
}

// startMove carries out the move the evaluator chose for the assignment, if
// any (steps 1 to 5 of the sequence above). handled tells the caller that
// the reconcile is over; otherwise it goes on as usual (no move was chosen,
// or the move was given up before anything was written).
func (r *GPUAssignmentReconciler) startMove(ctx context.Context, ga *v1alpha1.GPUAssignment) (ctrl.Result, bool, error) {
	now := time.Now()
	req, ok := r.moves.take(ga.UID, now)
	if !ok {
		return ctrl.Result{}, false, nil
	}
	pool := req.Pool
	log := logf.FromContext(ctx).WithValues("assignment", ga.Name, "namespace", ga.Namespace, "pool", pool)
	abandon := func(reason string) (ctrl.Result, bool, error) {
		log.Info("reservation move abandoned", "from", req.FromCard, "fromDevice", req.FromDevice, "to", req.ToCard,
			"reason", reason, "started", false)
		countMove(pool, moveAbandoned)
		return ctrl.Result{}, false, nil
	}

	data, err := r.readMoveParams(ctx)
	if err != nil {
		return abandon(err.Error())
	}
	s := r.moves.update(ctx, data)
	if !s.On {
		return abandon("the setting was switched off")
	}

	// The pool's lock: no claim of the pool is created while the move is
	// checked and started, and the move is in flight before it is released.
	q := r.queues.pool(pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	lim := queueLimit{Now: now, Timeout: r.queues.timeout()}
	v, err := r.readQueue(ctx, ga, pool, q, lim)
	if err != nil {
		return abandon(err.Error())
	}
	if busy := poolBusy(v); busy != "" {
		return abandon(busy)
	}

	// Step 1: the assignment and the claim as the API server has them.
	var fresh v1alpha1.GPUAssignment
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(ga), &fresh); err != nil || fresh.UID != ga.UID {
		return abandon(fmt.Sprintf("the assignment cannot be read again: %v", err))
	}
	var claim resourcev1.ResourceClaim
	var claimp *resourcev1.ResourceClaim
	switch err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: fresh.Namespace, Name: assignmentClaimName(&fresh)}, &claim); {
	case err == nil:
		claimp = &claim
	case !apierrors.IsNotFound(err):
		return abandon(fmt.Sprintf("the claim cannot be read: %v", err))
	}
	if why := moveIneligible(&fresh, claimp, now, s.Interval); why != "" {
		return abandon(why)
	}

	// Step 2: placement on the inventory without this device.
	var class resourcev1.DeviceClass
	if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
		return abandon(fmt.Sprintf("device class %s: %v", pool, err))
	}
	var sl resourcev1.ResourceSliceList
	var claimList resourcev1.ResourceClaimList
	if err := r.client.List(ctx, &sl); err != nil {
		return abandon(err.Error())
	}
	if err := r.client.List(ctx, &claimList); err != nil {
		return abandon(err.Error())
	}
	claims := append(claimsExcept(claimList.Items, claim.UID), claim)
	opts := r.inventoryOptions()
	opts.FullCardOnly = cardSet(parseCardList(data[fullCardOnlyKey(pool)]))
	in := moveInput{Class: &class, Driver: DriverName(&class), Slices: sl.Items, Claims: claims, Opts: opts}
	cand, why, err := evaluateMove(ctx, in, &fresh, &claim)
	if err != nil {
		return abandon(err.Error())
	}
	if cand == nil {
		return abandon(why)
	}
	mlog := log.WithValues("from", cand.FromCard, "fromDevice", cand.FromDevice, "to", cand.ToCard)

	// Step 3: Moving=True, the phase stays Reserved.
	msg := fmt.Sprintf("moving the reservation, which no pod uses, from card %s (device %s) to card %s: claim %s is released, "+
		"deleted and made again under the same name; a pod that starts meanwhile waits for it", cand.FromCard, cand.FromDevice, cand.ToCard, claim.Name)
	base := fresh.DeepCopy()
	setCondition(&fresh, v1alpha1.ConditionMoving, metav1.ConditionTrue, v1alpha1.ReasonReservationMoving, msg)
	if err := r.client.Status().Patch(ctx, &fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return abandon(fmt.Sprintf("the assignment changed: %v", err))
	}
	key := client.ObjectKeyFromObject(&fresh)
	q.moving[key] = movingEntry{uid: fresh.UID, at: now, oldClaim: claim.UID, fromCard: cand.FromCard, toCard: cand.ToCard, fromDevice: cand.FromDevice}
	r.events.committed = true
	r.recorder.Event(&fresh, corev1.EventTypeNormal, eventReservationMoving, msg)
	mlog.Info("reservation move started", "claim", claim.Name, "reason", cand.Reason)

	// Step 4: release, guarded by the resourceVersion read in step 1.
	if hook := r.moves.hook(); hook != nil {
		hook(ctx, &claim)
	}
	data4, err := releasePatch(&claim, reservationIndex(claim.Status.ReservedFor, fresh.UID))
	if err != nil {
		return ctrl.Result{}, true, err
	}
	if err := r.client.Status().Patch(ctx, &claim, client.RawPatch(types.JSONPatchType, data4)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsInvalid(err) || apierrors.IsNotFound(err) {
			return r.abandonStarted(ctx, &fresh, q, cand,
				fmt.Sprintf("claim %s changed since it was checked (a pod may have started to use it): %s", claim.Name, apiMessage(err)))
		}
		// Unknown outcome: the next reconcile finds out (continueMove).
		return ctrl.Result{}, true, fmt.Errorf("release claim %s for the move: %w", claim.Name, err)
	}
	mlog.Info("claim released for the move", "claim", claim.Name,
		"window", "a pod that references the claim from now on waits Pending until the new claim is reserved")

	// Step 5: delete it, unless it changed since the release.
	if _, err := r.deleteClaimIfUnchanged(ctx, &claim); err != nil {
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{RequeueAfter: shortRequeue}, true, nil
}

// abandonStarted clears Moving after the guarded release failed: nothing
// else was changed. q.mu is held.
func (r *GPUAssignmentReconciler) abandonStarted(ctx context.Context, ga *v1alpha1.GPUAssignment, q *poolQueue, cand *moveCandidate, reason string) (ctrl.Result, bool, error) {
	msg := fmt.Sprintf("the move to card %s was abandoned, the reservation stays on card %s: %s", cand.ToCard, cand.FromCard, reason)
	base := ga.DeepCopy()
	setCondition(ga, v1alpha1.ConditionMoving, metav1.ConditionFalse, v1alpha1.ReasonMoveAbandoned, msg)
	if err := r.client.Status().Patch(ctx, ga, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		// Moving stays true and the entry known: the next reconcile, which
		// finds the claim still reserved, ends the move as abandoned.
		return ctrl.Result{}, true, fmt.Errorf("clear the Moving condition: %w", err)
	}
	delete(q.moving, client.ObjectKeyFromObject(ga))
	pool := ga.Spec.Pool
	countMove(pool, moveAbandoned)
	r.recorder.Event(ga, corev1.EventTypeNormal, eventMoveAbandoned, msg)
	logf.FromContext(ctx).Info("reservation move abandoned", "assignment", ga.Name, "namespace", ga.Namespace, "pool", pool,
		"from", cand.FromCard, "to", cand.ToCard, "reason", reason, "started", true)
	return ctrl.Result{}, true, nil
}

// deleteClaimIfUnchanged deletes the claim with its UID and resourceVersion
// as preconditions. deleted is false when it changed since it was read (it
// is left alone) or is already gone.
func (r *GPUAssignmentReconciler) deleteClaimIfUnchanged(ctx context.Context, claim *resourcev1.ResourceClaim) (bool, error) {
	uid, rv := claim.UID, claim.ResourceVersion
	err := r.client.Delete(ctx, claim, client.Preconditions{UID: &uid, ResourceVersion: &rv})
	switch {
	case apierrors.IsConflict(err), apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("delete claim %s: %w", claim.Name, err)
	}
	return true, nil
}

// movingEntryOf returns the move this process started for the assignment.
func (r *GPUAssignmentReconciler) movingEntryOf(ga *v1alpha1.GPUAssignment) (movingEntry, bool) {
	q := r.queues.pool(ga.Spec.Pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	e, ok := q.moving[client.ObjectKeyFromObject(ga)]
	return e, ok && e.uid == ga.UID
}

// forgetMoving drops the move of the assignment.
func (r *GPUAssignmentReconciler) forgetMoving(ga *v1alpha1.GPUAssignment) {
	q := r.queues.pool(ga.Spec.Pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.moving, client.ObjectKeyFromObject(ga))
}

// continueMove deletes the claim a move released when the deletion did not
// happen yet (the reconcile that released it failed, or the cache shows the
// claim between the release and the deletion). It reports whether the
// claim was the released one.
func (r *GPUAssignmentReconciler) continueMove(ctx context.Context, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim) (bool, error) {
	if !isMoving(ga) || !claim.DeletionTimestamp.IsZero() || claim.Status.Allocation != nil ||
		reservationIndex(claim.Status.ReservedFor, ga.UID) >= 0 || len(claim.Status.ReservedFor) > 0 {
		return false, nil
	}
	e, ok := r.movingEntryOf(ga)
	if !ok || e.oldClaim != claim.UID {
		return false, nil
	}
	if _, err := r.deleteClaimIfUnchanged(ctx, claim); err != nil {
		return true, err
	}
	r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, fmt.Sprintf("claim %s is being made again for the move", claim.Name))
	return true, nil
}

// moveObservation is what one reconcile saw of the claim it reserved.
type moveObservation struct {
	claimUID types.UID
}

// transientMoveReasons are the Reserved reasons of the normal path while a
// moving claim is being made again: the phase stays Reserved.
var transientMoveReasons = []string{v1alpha1.ReasonWaitingForAllocation, v1alpha1.ReasonQueued}

// applyMove adjusts the status of an assignment that was moving when the
// reconcile started (orig): while its claim is made again it keeps the
// phase, device and Reserved condition it had; once reserved again the move
// ends, as moved when the claim is a new one (or, after a restart, the
// device changed), as abandoned otherwise; when the normal path reports
// anything else the move failed and the assignment follows that path.
func (r *GPUAssignmentReconciler) applyMove(ctx context.Context, orig, ga *v1alpha1.GPUAssignment, obs *moveObservation) {
	if !isMoving(orig) || !isMoving(ga) {
		return
	}
	pool := ga.Spec.Pool
	log := logf.FromContext(ctx).WithValues("assignment", ga.Name, "namespace", ga.Namespace, "pool", pool)
	cond := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	e, known := r.movingEntryOf(ga)
	fromCard, fromDevice := orig.Status.Card, orig.Status.Device
	if known {
		fromCard, fromDevice = e.fromCard, e.fromDevice
	}
	switch {
	case cond != nil && cond.Status == metav1.ConditionTrue:
		moved := ga.Status.Device != orig.Status.Device
		if known && obs != nil && obs.claimUID != "" {
			moved = obs.claimUID != e.oldClaim
		}
		if moved {
			msg := fmt.Sprintf("moved from card %s to card %s (device %s to %s)", cardOrUnknown(fromCard), cardOrUnknown(ga.Status.Card), fromDevice, ga.Status.Device)
			setCondition(ga, v1alpha1.ConditionMoving, metav1.ConditionFalse, v1alpha1.ReasonReservationMoved, msg)
			r.recorder.Event(ga, corev1.EventTypeNormal, eventReservationMoved, msg)
			r.count(func() { countMove(pool, moveMoved) })
			log.Info("reservation moved", "from", fromCard, "fromDevice", fromDevice, "to", ga.Status.Card, "toDevice", ga.Status.Device)
		} else {
			msg := fmt.Sprintf("the move was abandoned, the reservation stays on card %s (device %s)", cardOrUnknown(ga.Status.Card), ga.Status.Device)
			setCondition(ga, v1alpha1.ConditionMoving, metav1.ConditionFalse, v1alpha1.ReasonMoveAbandoned, msg)
			r.recorder.Event(ga, corev1.EventTypeNormal, eventMoveAbandoned, msg)
			r.count(func() { countMove(pool, moveAbandoned) })
			log.Info("reservation move abandoned", "reason", "the claim is reserved again without having been made again", "started", true)
		}
		r.forgetMoving(ga)
	case cond != nil && ga.Status.Phase == v1alpha1.PhasePending && slices.Contains(transientMoveReasons, cond.Reason):
		st := &ga.Status
		st.Phase = orig.Status.Phase
		st.Device, st.Model, st.Card = orig.Status.Device, orig.Status.Model, orig.Status.Card
		st.Consumers = orig.Status.Consumers
		if prev := meta.FindStatusCondition(orig.Status.Conditions, v1alpha1.ConditionReserved); prev != nil {
			meta.SetStatusCondition(&st.Conditions, *prev)
		}
	default:
		why := "the assignment is " + string(ga.Status.Phase)
		if cond != nil {
			why = fmt.Sprintf("%s (%s): %s", why, cond.Reason, cond.Message)
		}
		msg := fmt.Sprintf("the claim was released to move the reservation off card %s, but the new claim is not reserved; %s", cardOrUnknown(fromCard), why)
		setCondition(ga, v1alpha1.ConditionMoving, metav1.ConditionFalse, v1alpha1.ReasonMoveFailed, msg)
		r.recorder.Event(ga, corev1.EventTypeWarning, eventMoveFailed, msg)
		r.count(func() { countMove(pool, moveFailed) })
		log.Info("reservation move failed", "from", fromCard, "fromDevice", fromDevice, "reason", why)
		r.forgetMoving(ga)
	}
}
