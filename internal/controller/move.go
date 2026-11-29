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
//     assignment's own (no pod uses it), and unless the claim can be made
//     again: the namespace still opted in, its quota for the pool not over
//     its limit (canRecreate);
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

	// gateProblem is the problem key of a setting ignored because the
	// one-placement-at-a-time gate is off.
	gateProblem = "serializePerPool"
	// flagIntervalProblem is the problem key of a clamped --move-interval.
	flagIntervalProblem = "--move-interval"

	eventReservationMoving = "ReservationMoving"
	eventReservationMoved  = "ReservationMoved"
	eventMoveAbandoned     = "MoveAbandoned"
	eventMoveFailed        = "MoveFailed"
)

// The bounds of the move interval, for the flag and the key alike. A
// variable so the suite can lower the floor.
var (
	minMoveInterval = 10 * time.Second
	maxMoveInterval = 24 * time.Hour
)

// clampInterval bounds d to [minMoveInterval, maxMoveInterval] and reports
// whether it had to.
func clampInterval(d time.Duration) (time.Duration, bool) {
	switch {
	case d < minMoveInterval:
		return minMoveInterval, true
	case d > maxMoveInterval:
		return maxMoveInterval, true
	}
	return d, false
}

// moveSettings is the effective setting: on, and the interval between two
// moves of a pool.
type moveSettings struct {
	On       bool
	Interval time.Duration
}

// moveSettingsFrom applies the policy parameter keys over the flags. A key
// that is absent or empty leaves the flag's value; an invalid value is
// ignored and returned in problems, by key, as is a clamped interval (the
// bounds apply to the flag and the key alike). The key's interval applies
// only while moves are on; off, the interval is the flag's, which only paces
// the timer that looks for a change of the setting. gate is
// --serialize-per-pool: without the one-placement-at-a-time gate the
// setting is off whatever the key says.
func moveSettingsFrom(data map[string]string, flags moveSettings, gate bool) (moveSettings, map[string]string) {
	problems := map[string]string{}
	flagInterval, clamped := clampInterval(flags.Interval)
	if clamped {
		problems[flagIntervalProblem] = fmt.Sprintf("%s is outside [%s, %s]; %s is used", flags.Interval, minMoveInterval, maxMoveInterval, flagInterval)
	}
	s := moveSettings{On: flags.On, Interval: flagInterval}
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
	if s.On && !gate {
		problems[gateProblem] = "reservation moves need --serialize-per-pool=true; they stay off"
		s.On = false
	}
	if !s.On {
		return s, problems
	}
	if v := strings.TrimSpace(data[MoveIntervalKey]); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			problems[MoveIntervalKey] = fmt.Sprintf("%q is not a duration such as 5m", data[MoveIntervalKey])
		case d <= 0:
			problems[MoveIntervalKey] = fmt.Sprintf("%q is not positive", data[MoveIntervalKey])
		default:
			b, clamped := clampInterval(d)
			if clamped {
				problems[MoveIntervalKey] = fmt.Sprintf("%q is outside [%s, %s]; %s is used", data[MoveIntervalKey], minMoveInterval, maxMoveInterval, b)
			}
			s.Interval = b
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
	// failed are the moves reported failed, by assignment, until it is
	// reserved again: a reservation on another device then corrects the
	// verdict (correctFailedMove).
	failed map[types.UID]failedMove
	// notify asks for an evaluation (the publisher's Notify); wake tells
	// the publisher's timer that the interval changed.
	notify func()
	wake   chan struct{}
	// beforeRelease, when set, runs between the checks and the guarded
	// patch (step 4), and beforeDelete between the release and the deletion
	// (step 5). The suite uses them to change the claim there.
	beforeRelease, beforeDelete func(ctx context.Context, claim *resourcev1.ResourceClaim)
	// grace is Config.MoveQuotaGrace; under mu so the suite can shorten it
	// while the manager runs.
	grace time.Duration
	// correction is Config.MoveCorrectionWindow (zero: the default rule).
	correction time.Duration
	// fault, when set, fails the reconcile of an assignment before its
	// active path (and so before applyMove). The suite uses it to keep a
	// move undecided.
	fault func(ga *v1alpha1.GPUAssignment) error
}

// quotaGrace is how long a moving claim refused by the namespace's quota,
// a refused allocation pod or no capacity count as waiting rather than
// failed (Config.MoveQuotaGrace).
func (m *moveState) quotaGrace() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.grace
}

// injectedFault returns the suite's fault for the assignment, if any.
func (m *moveState) injectedFault(ga *v1alpha1.GPUAssignment) error {
	m.mu.Lock()
	f := m.fault
	m.mu.Unlock()
	if f == nil {
		return nil
	}
	return f(ga)
}

func newMoveState(on bool, interval, grace time.Duration) *moveState {
	f := moveSettings{On: on, Interval: interval}
	cur := f
	cur.Interval, _ = clampInterval(interval)
	return &moveState{
		flags:    f,
		current:  cur,
		events:   make(chan event.GenericEvent, 64),
		lastPick: map[string]time.Time{},
		pending:  map[types.UID]moveRequest{},
		failed:   map[types.UID]failedMove{},
		logged:   map[string]string{},
		wake:     make(chan struct{}, 1),
		grace:    grace,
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

// update computes the setting from the parameter ConfigMap's data and the
// gate (--serialize-per-pool, as it is now), logs an invalid, clamped or
// ignored value once per change and a change of the setting, and returns it.
func (m *moveState) update(ctx context.Context, data map[string]string, gate bool) moveSettings {
	s, problems := moveSettingsFrom(data, m.flags, gate)
	m.mu.Lock()
	defer m.mu.Unlock()
	log := logf.FromContext(ctx)
	for key, problem := range problems {
		if v, seen := m.logged[key]; seen && v == data[key] {
			continue
		}
		m.logged[key] = data[key]
		log.Info("reservation move setting adjusted", "key", key, "problem", problem,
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

// prune forgets the chosen moves of assignments that are gone or deleting.
func (m *moveState) prune(live map[types.UID]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for uid := range m.pending {
		if !live[uid] {
			delete(m.pending, uid)
		}
	}
	for uid := range m.failed {
		if !live[uid] {
			delete(m.failed, uid)
		}
	}
}

// failedMove is a move reported failed: where the reservation was, where
// it was going, and when the verdict was given.
type failedMove struct {
	fromCard, fromPool, fromDevice, toCard string
	at                                     time.Time
}

// recordFailed records a MoveFailed verdict. A record that knows the
// target is never replaced by one that does not (a later verdict given
// without this process's move entry).
func (m *moveState) recordFailed(uid types.UID, f failedMove) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.failed[uid]; ok && old.toCard != "" && f.toCard == "" {
		return
	}
	m.failed[uid] = f
}

// peekFailed returns the failed move of the assignment, if any.
func (m *moveState) peekFailed(uid types.UID) (failedMove, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.failed[uid]
	return f, ok
}

// dropFailed forgets the failed move of the assignment if it is still the
// one recorded at.
func (m *moveState) dropFailed(uid types.UID, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.failed[uid]; ok && f.at.Equal(at) {
		delete(m.failed, uid)
	}
}

// setHooks installs the suite's hooks (nil removes one).
func (m *moveState) setHooks(beforeRelease, beforeDelete func(ctx context.Context, claim *resourcev1.ResourceClaim)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.beforeRelease, m.beforeDelete = beforeRelease, beforeDelete
}

// runHook runs the hook of a stage once and removes it.
func (m *moveState) runHook(ctx context.Context, release bool, claim *resourcev1.ResourceClaim) {
	m.mu.Lock()
	h := &m.beforeDelete
	if release {
		h = &m.beforeRelease
	}
	f := *h
	*h = nil
	m.mu.Unlock()
	if f != nil {
		f(ctx, claim)
	}
}

// movingEntry is a move this process started, until the reservation is
// back or the move is given up.
type movingEntry struct {
	uid types.UID
	at  time.Time
	// oldClaim is the UID of the claim the move releases.
	oldClaim             types.UID
	fromCard, toCard     string
	fromPool, fromDevice string
	// oldPod is the UID of the allocation pod that existed, or still
	// lingered, when the move started: a verdict about it says nothing of
	// the new claim.
	oldPod types.UID
	// released is set once the old claim's reservation may be gone: the
	// guarded release succeeded, or failed with an unknown outcome. From
	// then on the old claim seen in the cache proves nothing (continueMove).
	released bool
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
// moved, or "": it must be Reserved in an enabled namespace, not deleting, not expired, not moving, used by no
// pod and not expire within the interval; its claim must be the
// assignment's, allocated one device, not deleting, and reserved for the
// assignment only.
func moveIneligible(ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim, now time.Time, interval time.Duration) string {
	switch {
	case !ga.DeletionTimestamp.IsZero():
		return "the assignment is being deleted"
	case ga.Status.Phase == v1alpha1.PhaseExpired || ga.Status.DeleteAfter != nil ||
		meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionExpired):
		// Its claim is not made again once released (ensureClaim).
		return "the assignment has expired"
	case ga.Status.Phase != v1alpha1.PhaseReserved || !meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved):
		return fmt.Sprintf("the assignment is %s, not Reserved", ga.Status.Phase)
	case !meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionNamespaceEnabled):
		// Opted out: the claim could not be made again.
		return "the namespace is not enabled for GPU assignments"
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
	// FromPool and FromDevice are the source device and its driver's
	// resource pool.
	FromPool, FromDevice string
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
//
// before is the pool's inventory with every claim of in.Claims; it is built
// once per pool (buildBefore). movePrefilter runs first.
func evaluateMove(ctx context.Context, in moveInput, before *inventory.Pool, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim) (*moveCandidate, string, error) {
	src, why := movePrefilter(in, before, ga, claim)
	if why != "" {
		return nil, why, nil
	}
	res := claim.Status.Allocation.Devices.Results[0]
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
		FromPool: res.Pool, FromDevice: res.Device, ToDevice: dev.Name,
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

// buildBefore is the pool's inventory with all the claims.
func buildBefore(ctx context.Context, in moveInput) (*inventory.Pool, error) {
	return inventory.Build(ctx, in.Class, in.Driver, in.Slices, in.Claims, in.Opts)
}

// movePrefilter rules out, on the current inventory alone, the reservations
// whose move cannot be worthwhile, and returns the source card otherwise: a
// device on a full card (leaving it makes it partly used, at best filling
// another), or with no other partly used card that has a free device of the
// size (moving onto an empty card leaves as many partly used cards).
func movePrefilter(in moveInput, before *inventory.Pool, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim) (*inventory.Card, string) {
	res := claim.Status.Allocation.Devices.Results[0]
	if res.Driver != in.Driver {
		return nil, fmt.Sprintf("the device is of driver %s, not of the pool's %s", res.Driver, in.Driver)
	}
	src := cardHolding(before, res.Pool, res.Device)
	if src == nil {
		return nil, fmt.Sprintf("device %s is not in the inventory of pool %s", res.Device, in.Class.Name)
	}
	if src.FreeDevices() == 0 {
		return nil, fmt.Sprintf("card %s is full: moving off it cannot leave fewer partly used cards", cardName(src))
	}
	for i := range before.Cards {
		c := &before.Cards[i]
		if c.ID != src.ID && cardUsed(c) && c.FreeFor(ga.Spec.Memory) > 0 {
			return src, ""
		}
	}
	return nil, fmt.Sprintf("no other partly used card has a free %s device", ga.Spec.Memory.String())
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
	var before *inventory.Pool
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
		if before == nil {
			var err error
			if before, err = buildBefore(ctx, in); err != nil {
				return nil, nil, err
			}
		}
		c, why, err := evaluateMove(ctx, in, before, ga, claim)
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
	s := r.moves.update(ctx, data, r.queues.enabled())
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
	live := map[types.UID]bool{}
	for i := range assignments.Items {
		if a := &assignments.Items[i]; a.DeletionTimestamp.IsZero() {
			live[a.UID] = true
		}
	}
	r.moves.prune(live)
	now := time.Now()
	for _, pool := range r.cfg.Pools {
		if !r.moves.mayPick(pool, now, s.Interval) {
			continue
		}
		var class resourcev1.DeviceClass
		if err := r.client.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
			continue
		}
		lim := r.queueLimit(now)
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
		// Held until the move is decided (applyMove's cap), within the
		// hold bound; past it, timed out.
		v.Since[a.UID] = e.at
		held := lim.moveHeld(e.at)
		if lim.MoveHold == 0 {
			held = !lim.expired(e.at)
		}
		if held {
			v.InFlight = append(v.InFlight, a)
		} else {
			v.TimedOut = append(v.TimedOut, a)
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
	s := r.moves.update(ctx, data, r.queues.enabled())
	if !s.On {
		return abandon("the setting is off")
	}

	// The pool's lock: no claim of the pool is created while the move is
	// checked and started, and the move is in flight before it is released.
	q := r.queues.pool(pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	lim := r.queueLimit(now)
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
	// The claim must be possible to make again: the namespace still opted
	// in, the pool's quota with room for it once the old claim is gone.
	if why, err := r.canRecreate(ctx, fresh.Namespace, pool); err != nil || why != "" {
		if err != nil {
			why = err.Error()
		}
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
	before, err := buildBefore(ctx, in)
	if err != nil {
		return abandon(err.Error())
	}
	cand, why, err := evaluateMove(ctx, in, before, &fresh, &claim)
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
	entry := movingEntry{uid: fresh.UID, at: now, oldClaim: claim.UID, fromCard: cand.FromCard, toCard: cand.ToCard, fromPool: cand.FromPool, fromDevice: cand.FromDevice}
	var oldPod corev1.Pod
	if err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: fresh.Namespace, Name: AllocationPodName(fresh.Name)}, &oldPod); err == nil {
		entry.oldPod = oldPod.UID
	}
	q.moving[key] = entry
	r.events.committed = true
	r.recorder.Event(&fresh, corev1.EventTypeNormal, eventReservationMoving, msg)
	mlog.Info("reservation move started", "claim", claim.Name, "reason", cand.Reason)

	// Step 4: release, guarded by the resourceVersion read in step 1.
	r.moves.runHook(ctx, true, &claim)
	data4, err := moveReleasePatch(&claim, &fresh)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	if err := r.client.Status().Patch(ctx, &claim, client.RawPatch(types.JSONPatchType, data4)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsInvalid(err) || apierrors.IsNotFound(err) {
			return r.abandonStarted(ctx, &fresh, q, cand,
				fmt.Sprintf("claim %s changed since it was checked (a pod may have started to use it): %s", claim.Name, apiMessage(err)))
		}
		// Unknown outcome: the next reconcile finds out (continueMove).
		markReleased(q, key)
		return ctrl.Result{}, true, fmt.Errorf("release claim %s for the move: %w", claim.Name, err)
	}
	markReleased(q, key)
	mlog.Info("claim released for the move", "claim", claim.Name,
		"window", "a pod that references the claim from now on waits Pending until the new claim is reserved")

	// Step 5: delete it, unless it changed since the release (a pod was
	// scheduled on it: it is left alone and reserved again).
	r.moves.runHook(ctx, false, &claim)
	deleted, err := r.deleteClaimIfUnchanged(ctx, &claim)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	if !deleted {
		mlog.Info("claim changed after the release; it is left alone and reserved again", "claim", claim.Name)
	}
	return ctrl.Result{RequeueAfter: shortRequeue}, true, nil
}

// markReleased records that the move's release may have happened. q.mu is
// held.
func markReleased(q *poolQueue, key types.NamespacedName) {
	if e, ok := q.moving[key]; ok {
		e.released = true
		q.moving[key] = e
	}
}

// moveReleasePatch is the move's release of the claim: the assignment's
// entry, its only one, removed and the allocation cleared, guarded by the
// claim's resourceVersion (releasePatch).
func moveReleasePatch(claim *resourcev1.ResourceClaim, ga *v1alpha1.GPUAssignment) ([]byte, error) {
	if len(claim.Status.ReservedFor) != 1 || claim.Status.ReservedFor[0].UID != ga.UID || claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim %s is not allocated and reserved for %s alone", claim.Name, ga.Name)
	}
	return releasePatch(claim, 0)
}

// canRecreate returns why the claim of an assignment of the namespace could
// not be made again after a move, or "": read from the API server, the
// namespace must still carry the opt-in label, and the namespace must have
// a quota for the pool (pool access), computed, and not over its limit:
// used, which counts the old claim, at most hard, so that once the old
// claim is gone the new one fits (the check ensureClaim makes, without this
// assignment's own device).
func (r *GPUAssignmentReconciler) canRecreate(ctx context.Context, namespace, pool string) (string, error) {
	var ns corev1.Namespace
	if err := r.apiReader.Get(ctx, client.ObjectKey{Name: namespace}, &ns); err != nil {
		return "", fmt.Errorf("get namespace %s: %w", namespace, err)
	}
	if ns.Labels[r.cfg.OptInLabel] != "true" {
		return fmt.Sprintf("namespace %s is no longer opted in", namespace), nil
	}
	var quotas corev1.ResourceQuotaList
	if err := r.apiReader.List(ctx, &quotas, client.InNamespace(namespace)); err != nil {
		return "", fmt.Errorf("list resource quotas of namespace %s: %w", namespace, err)
	}
	name := quotaResource(pool)
	access := false
	for _, q := range quotas.Items {
		if len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil {
			continue
		}
		_, inSpec := q.Spec.Hard[name]
		hard, inStatus := q.Status.Hard[name]
		if !inSpec && !inStatus {
			continue
		}
		access = true
		used, computed := q.Status.Used[name]
		switch {
		case !inStatus || !computed:
			return fmt.Sprintf("quota %s for pool %s is not computed yet", q.Name, pool), nil
		case used.Cmp(hard) > 0:
			return fmt.Sprintf("quota %s for pool %s is over its limit (%s of %s): the claim could not be made again", q.Name, pool, used.String(), hard.String()), nil
		}
	}
	if !access {
		return fmt.Sprintf("namespace %s has no GPU quota for pool %s: the claim could not be made again", namespace, pool), nil
	}
	return "", nil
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

// releasedMove reports whether this process released the assignment's
// claim for a move that is not over.
func (r *GPUAssignmentReconciler) releasedMove(ga *v1alpha1.GPUAssignment) bool {
	e, ok := r.movingEntryOf(ga)
	return ok && e.released
}

// markUnreleased records that the old claim keeps (or got back) an
// allocation: from now on it is judged as the assignment's claim.
func (r *GPUAssignmentReconciler) markUnreleased(ga *v1alpha1.GPUAssignment) {
	q := r.queues.pool(ga.Spec.Pool)
	q.mu.Lock()
	defer q.mu.Unlock()
	key := client.ObjectKeyFromObject(ga)
	if e, ok := q.moving[key]; ok && e.uid == ga.UID {
		e.released = false
		q.moving[key] = e
	}
}

// continueMove handles the claim the cache shows when it is the one this
// process released for a move: the cache may lag behind the release and
// the deletion, so the old claim proves nothing. A released claim not
// deleted yet is deleted; otherwise the API server says what it is: gone or
// replaced (the cache lags: wait for the new one), still reserved for the
// assignment (the release did not happen) or allocated again (a pod was
// scheduled on it before the deletion): then the move ends on that claim,
// which is returned so the caller reserves the API server's copy. handled
// tells that the status says why the assignment waits.
func (r *GPUAssignmentReconciler) continueMove(ctx context.Context, ga *v1alpha1.GPUAssignment, claim *resourcev1.ResourceClaim) (bool, *resourcev1.ResourceClaim, error) {
	if !isMoving(ga) {
		return false, nil, nil
	}
	e, ok := r.movingEntryOf(ga)
	if !ok || !e.released || claim.UID != e.oldClaim {
		return false, nil, nil
	}
	released := func(c *resourcev1.ResourceClaim) bool {
		return c.DeletionTimestamp.IsZero() && c.Status.Allocation == nil && len(c.Status.ReservedFor) == 0
	}
	waiting := fmt.Sprintf("claim %s is being made again for the move", claim.Name)
	if released(claim) {
		if _, err := r.deleteClaimIfUnchanged(ctx, claim); err != nil {
			return true, nil, err
		}
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
		return true, nil, nil
	}
	var fresh resourcev1.ResourceClaim
	err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(claim), &fresh)
	switch {
	case apierrors.IsNotFound(err) || (err == nil && fresh.UID != e.oldClaim):
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
		return true, nil, nil
	case err != nil:
		return true, nil, fmt.Errorf("get claim %s: %w", claim.Name, err)
	case !fresh.DeletionTimestamp.IsZero():
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
		return true, nil, nil
	case released(&fresh):
		if _, err := r.deleteClaimIfUnchanged(ctx, &fresh); err != nil {
			return true, nil, err
		}
		r.setPending(ga, v1alpha1.ReasonWaitingForAllocation, waiting)
		return true, nil, nil
	}
	// Reserved for the assignment still, or allocated again: the move ends
	// on the old claim, judged by the device it holds.
	logf.FromContext(ctx).Info("the claim released for the move is allocated again; it stays the assignment's claim",
		"assignment", ga.Name, "namespace", ga.Namespace, "claim", fresh.Name, "reservedFor", len(fresh.Status.ReservedFor))
	r.markUnreleased(ga)
	return false, &fresh, nil
}

// moveObservation is what one reconcile saw of the claim it reserved.
type moveObservation struct {
	claimUID types.UID
	// pod and allocClaim are the allocation pod and the claim allocate
	// looked at, if any.
	pod        *podObservation
	allocClaim *claimObservation
}

// podObservation is what the outcome of a move needs of an allocation pod.
type podObservation struct {
	uid         types.UID
	created     time.Time
	terminating bool
}

// claimObservation is the claim allocate looked at.
type claimObservation struct {
	uid     types.UID
	created time.Time
}

// moveVerdict is what decides whether the normal path's verdict on a moving
// assignment (the Reserved reason of a Pending assignment) ends the move.
type moveVerdict struct {
	Reason string
	// Pod and Claim are the allocation pod and the claim allocate looked at.
	Pod   *podObservation
	Claim *claimObservation
	// OldClaim and OldPod are the claim the move released and the
	// allocation pod that existed when it started (empty after a restart).
	OldClaim, OldPod types.UID
	// Elapsed is the time since the move started (the Moving condition's
	// transition, both on the controller's clock), Cap the decision cap and
	// Grace Config.MoveQuotaGrace.
	Elapsed, Cap, Grace time.Duration
}

// podOwned reports whether the allocation pod is the new claim's, on the
// API server's clock only: created not before the claim (both creation
// times), the claim not the released one, the pod not the one that existed
// when the move started (a same-second creation) and not terminating.
func (v moveVerdict) podOwned() bool {
	p, c := v.Pod, v.Claim
	return p != nil && c != nil && !p.terminating && c.uid != v.OldClaim && (v.OldPod == "" || p.uid != v.OldPod) &&
		!p.created.Before(c.created)
}

// stable reports whether the verdict is a failure of the move rather than a
// moment of it. Past the cap every verdict is (a move that has not got its
// reservation back by then has failed, with or without a new pod). Before
// it: Unschedulable only about a pod of the new claim (podOwned;
// unschedulable() has applied the unschedulable window), a refused pod, no
// capacity and the quota (which may follow from the old claim not being gone
// everywhere yet) once the grace has passed, the waiting reasons never,
// any other reason (the namespace, its pool access, a name conflict) at
// once.
func (v moveVerdict) stable() bool {
	if v.Elapsed >= v.Cap {
		return true
	}
	switch v.Reason {
	case v1alpha1.ReasonWaitingForAllocation, v1alpha1.ReasonQueued:
		return false
	case v1alpha1.ReasonUnschedulable:
		// After a restart nothing tells the old pod from a new one: wait
		// for the cap.
		return v.OldClaim != "" && v.podOwned()
	case v1alpha1.ReasonPodRejected, v1alpha1.ReasonNoCapacity, v1alpha1.ReasonQuotaExceeded:
		return v.Elapsed >= v.Grace
	}
	return true
}

// moveDecisionCap is when a move must be decided, from its start: the
// unschedulable window or the grace, whichever is longer, plus one more
// unschedulable window, so that a pod made late still gets all of its own.
func (r *GPUAssignmentReconciler) moveDecisionCap() time.Duration {
	return max(r.cfg.UnschedulableAfter, r.moves.quotaGrace()) + r.cfg.UnschedulableAfter
}

// applyMove adjusts the status of an assignment that was moving when the
// reconcile started (orig): while its claim is made again it keeps the
// phase, device and Reserved condition it had; once reserved again the move
// ends, as moved when the claim is a new one (or, after a restart, the
// device changed), as abandoned otherwise; when the normal path reports
// anything else the move failed and the assignment follows that path.
//
// It returns when to look again (zero: no need).
func (r *GPUAssignmentReconciler) applyMove(ctx context.Context, orig, ga *v1alpha1.GPUAssignment, obs *moveObservation) time.Duration {
	if !isMoving(orig) {
		r.forgetEndedMove(orig, ga)
		r.correctFailedMove(ctx, ga)
		return 0
	}
	if !isMoving(ga) {
		// Ended elsewhere in the reconcile: the pool is not held for it.
		r.afterCommit(func() { r.forgetMoving(ga) })
		return 0
	}
	pool := ga.Spec.Pool
	log := logf.FromContext(ctx).WithValues("assignment", ga.Name, "namespace", ga.Namespace, "pool", pool)
	cond := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	e, known := r.movingEntryOf(ga)
	fromCard, fromPool, fromDevice := orig.Status.Card, orig.Status.ResourcePool, orig.Status.Device
	if known {
		fromCard, fromPool, fromDevice = e.fromCard, e.fromPool, e.fromDevice
	}
	sameClaim := known && obs != nil && obs.claimUID == e.oldClaim
	v := moveVerdict{Elapsed: time.Since(movingSince(orig)), Cap: r.moveDecisionCap(), Grace: r.moves.quotaGrace()}
	if cond != nil {
		v.Reason = cond.Reason
	}
	if known {
		v.OldClaim, v.OldPod = e.oldClaim, e.oldPod
	}
	if obs != nil {
		v.Pod, v.Claim = obs.pod, obs.allocClaim
	}
	transient := func() bool {
		return cond != nil && ga.Status.Phase == v1alpha1.PhasePending && !v.stable()
	}
	staleOld := cond != nil && cond.Status == metav1.ConditionTrue && known && e.released && sameClaim
	switch {
	case staleOld && v.Elapsed < v.Cap:
		// The old claim, seen before its release (continueMove normally
		// catches it): nothing is concluded from it; the pool stays held.
		r.keepMoving(orig, ga)
		return shortRequeue
	case cond != nil && cond.Status == metav1.ConditionTrue && !staleOld:
		// A new claim is a move; on the old one (allocated again, or after
		// a restart) the device it holds decides.
		moved := ga.Status.Card != fromCard || ga.Status.Device != fromDevice ||
			(fromPool != "" && ga.Status.ResourcePool != fromPool)
		if known && obs != nil && obs.claimUID != "" && !sameClaim {
			moved = true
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
		r.afterCommit(func() { r.forgetMoving(ga) })
	case transient():
		// Undecided: the move goes on, and is looked at again.
		r.keepMoving(orig, ga)
		return shortRequeue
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
		r.afterCommit(func() { r.forgetMoving(ga) })
		toCard := ""
		if known {
			toCard = e.toCard
		}
		f := failedMove{fromCard: fromCard, fromPool: fromPool, fromDevice: fromDevice, toCard: toCard, at: time.Now()}
		r.afterCommit(func() { r.moves.recordFailed(ga.UID, f) })
	}
	return 0
}

// correctFailedMove corrects a move reported failed once the assignment is
// reserved again on the card the move was going to, on another device than
// the one it was moved off, within the correction window of the verdict:
// the Moving condition becomes ReservationMoved and the move is counted as
// moved. The failed count is not reduced; the correction is logged. Any
// other later reservation drops the record without counting.
func (r *GPUAssignmentReconciler) correctFailedMove(ctx context.Context, ga *v1alpha1.GPUAssignment) {
	if !meta.IsStatusConditionTrue(ga.Status.Conditions, v1alpha1.ConditionReserved) {
		return
	}
	f, ok := r.moves.peekFailed(ga.UID)
	if !ok {
		return
	}
	now, window := time.Now(), r.moveCorrectionWindow()
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionMoving)
	pool := ga.Spec.Pool
	log := logf.FromContext(ctx).WithValues("assignment", ga.Name, "namespace", ga.Namespace, "pool", pool,
		"from", f.fromCard, "fromDevice", f.fromDevice, "target", f.toCard, "card", ga.Status.Card, "device", ga.Status.Device)
	// The record is kept until it corrects the verdict, or nothing can any
	// more; a reservation seen elsewhere meanwhile leaves it.
	drop := ""
	switch {
	case c == nil || c.Reason != v1alpha1.ReasonMoveFailed:
		drop = "the Moving condition is no longer MoveFailed"
	case f.toCard == "":
		drop = "the move's target card is unknown"
	case now.Sub(f.at) > window:
		drop = fmt.Sprintf("the correction window of %s has passed", window)
	}
	if drop != "" {
		r.moves.dropFailed(ga.UID, f.at)
		log.Info("failed reservation move record dropped", "reason", drop)
		return
	}
	if !failedMoveCorrected(f, ga, now, window) {
		log.V(1).Info("failed reservation move record kept: the reservation is not on the target card")
		return
	}
	// Consumed once the corrected status is written.
	r.afterCommit(func() { r.moves.dropFailed(ga.UID, f.at) })
	msg := fmt.Sprintf("moved from card %s to card %s (device %s to %s); the move had first been reported failed",
		cardOrUnknown(f.fromCard), cardOrUnknown(ga.Status.Card), f.fromDevice, ga.Status.Device)
	setCondition(ga, v1alpha1.ConditionMoving, metav1.ConditionFalse, v1alpha1.ReasonReservationMoved, msg)
	r.recorder.Event(ga, corev1.EventTypeNormal, eventReservationMoved, msg)
	r.count(func() { countMove(pool, moveMoved) })
	log.Info("reservation move reported failed has succeeded; the failed count is not reduced")
}

// failedMoveCorrected reports whether the reservation proves that a move
// reported failed did happen: on the target card, on another (resource
// pool, device) than the source, within window of the verdict.
func failedMoveCorrected(f failedMove, ga *v1alpha1.GPUAssignment, now time.Time, window time.Duration) bool {
	st := &ga.Status
	return f.toCard != "" && st.Card == f.toCard && (st.ResourcePool != f.fromPool || st.Device != f.fromDevice) &&
		now.Sub(f.at) <= window
}

// correctionWindow is Config.MoveCorrectionWindow; zero means the default
// rule.
func (m *moveState) correctionWindow() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.correction
}

// moveCorrectionWindow is how long after a MoveFailed verdict a reservation
// on the target card corrects it: Config.MoveCorrectionWindow when set,
// else the serialize timeout, or the decision cap when that is longer.
func (r *GPUAssignmentReconciler) moveCorrectionWindow() time.Duration {
	if w := r.moves.correctionWindow(); w > 0 {
		return w
	}
	return max(r.queues.timeout(), r.moveDecisionCap())
}

// forgetEndedMove drops this process's move entry of an assignment whose
// Moving condition the status shows as ended since the entry was made: an
// entry left behind must not hold the pool. An entry newer than the
// condition (the cache not showing the move yet) is kept.
func (r *GPUAssignmentReconciler) forgetEndedMove(orig, ga *v1alpha1.GPUAssignment) {
	e, ok := r.movingEntryOf(ga)
	if !ok {
		return
	}
	c := meta.FindStatusCondition(orig.Status.Conditions, v1alpha1.ConditionMoving)
	if c != nil && c.Status == metav1.ConditionFalse && !c.LastTransitionTime.Time.Before(e.at.Truncate(time.Second)) {
		r.afterCommit(func() { r.forgetMoving(ga) })
	}
}

// keepMoving restores what a moving assignment shows while its claim is
// made again: the phase, device and Reserved condition it had.
func (r *GPUAssignmentReconciler) keepMoving(orig, ga *v1alpha1.GPUAssignment) {
	st := &ga.Status
	st.Phase = orig.Status.Phase
	st.Device, st.ResourcePool, st.Model, st.Card = orig.Status.Device, orig.Status.ResourcePool, orig.Status.Model, orig.Status.Card
	st.Consumers = orig.Status.Consumers
	if prev := meta.FindStatusCondition(orig.Status.Conditions, v1alpha1.ConditionReserved); prev != nil {
		meta.SetStatusCondition(&st.Conditions, *prev)
	}
}
