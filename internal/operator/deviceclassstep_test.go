package operator

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/internal/pools"
)

var classDay = time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)

// second is the time so many seconds after classDay.
func second(n int) time.Time { return classDay.Add(time.Duration(n) * time.Second) }

// wantedClass is the DeviceClass of the pool of these tests, a new one at
// each call.
func wantedClass(t *testing.T) *resourcev1.DeviceClass {
	t.Helper()
	class, err := pools.ManagedPool{Name: "a100", UID: "uid-1", Driver: "gpu.nvidia.com", Attribute: "productName", Model: "A100"}.DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	return class
}

// newPool is a look at a new pool for which everything is done but the
// DeviceClass. It began at the second given and took two.
func newPool(t *testing.T, began int) ClassState {
	t.Helper()
	return ClassState{
		Began: second(began), Ended: second(began + 2),
		Prepared: true, SettingsListed: true, RolledOut: true, Protection: "one",
		Wanted: wantedClass(t), WantedText: "productName = A100", Published: true,
	}
}

// openedPool is a look at a pool that is Accepted and has its DeviceClass.
func openedPool(t *testing.T, began int) ClassState {
	t.Helper()
	s := newPool(t, began)
	s.Open, s.MadeBefore, s.Live, s.Ours = true, true, wantedClass(t), true
	return s
}

func TestNextClassStep(t *testing.T) {
	t.Parallel()
	const (
		preparing = "This pool is being prepared. This takes about five minutes. Next: "
		changed   = "The DeviceClass of this pool was changed (selector). The pool gives nothing new until it is made again. Next: "
	)
	waited := ClassMemory{Protection: "one", Since: second(0)}
	drift := func(s *ClassState) { s.Live.Spec.Selectors[0].CEL.Expression = "true" }
	for _, tc := range []struct {
		name   string
		state  ClassState
		change func(*ClassState)
		memory ClassMemory
		step   ClassStep
		reason string
		text   string
		next   time.Duration
		want   ClassMemory
	}{
		// The gate before the first create, one point after the other.
		{name: "all points hold: read again", state: newPool(t, 190), memory: waited, step: ClassConfirm, reason: ReasonPoolPreparing, text: preparing + "card class.", want: waited},
		{
			name: "read again and still so: create", state: newPool(t, 190), memory: waited, change: func(s *ClassState) { s.Confirmed = true },
			step: ClassCreate, reason: ReasonPoolPreparing, text: preparing + "card class.", want: waited,
		},
		{
			name: "one part cannot be read, or a list is cut short", state: ClassState{Began: second(500), Ended: second(501), Unread: "the ResourceClaims"}, memory: waited,
			step: ClassKeep, text: "The operator cannot read the ResourceClaims and tries again.", next: 30 * time.Second, want: waited,
		},
		{
			name: "1: something else speaks against the pool", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.Objection = true; s.Confirmed = true },
			step: ClassWait, want: waited,
		},
		{
			name: "1: no finalizer or no nodes yet", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.Prepared = false; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "protection.", next: 30 * time.Second, want: waited,
		},
		{
			name: "2: no installation", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.NoInstall = true; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: "This pool waits: the OpenGPUaaS does not exist or is being deleted.", next: 30 * time.Second, want: waited,
		},
		{
			name: "2: the name is in the spec of the installation", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.InSpec = true; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolNameTaken, text: "Its name is also in the OpenGPUaaS, as a pool or as a protected class: take it out there first.", next: 30 * time.Second, want: waited,
		},
		{
			name: "2: the controller does not know the pool yet", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.RolledOut = false; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "roll-out.", next: 30 * time.Second, want: waited,
		},
		{
			name: "3: the name is not in place", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.NotInPlace = "the binding p does not deny"; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "protection (the binding p does not deny).", next: 30 * time.Second,
		},
		{
			name: "3: the types are not checked", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.TypesUnchecked = "the policy p"; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "protection (the API server has not checked the policy p).", next: 30 * time.Second,
		},
		{
			name: "3: the settings are not protected", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.SettingsListed = false; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "roll-out.", next: 30 * time.Second,
		},
		{
			name: "4: the clock starts at the end of the look that saw it in place", state: newPool(t, 0),
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "3 minutes of waiting.", next: 30 * time.Second, want: ClassMemory{Protection: "one", Since: second(2)},
		},
		{
			name: "4: 190 s are measured to the start of the look", state: newPool(t, 189), memory: waited, change: func(s *ClassState) { s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "3 minutes of waiting.", next: time.Second, want: waited,
		},
		{
			name: "4: a policy or binding was made again or changed", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.Protection = "two"; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "3 minutes of waiting.", next: 30 * time.Second, want: ClassMemory{Protection: "two", Since: second(502)},
		},
		{
			name: "4: restarted", state: newPool(t, 500), change: func(s *ClassState) { s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "3 minutes of waiting.", next: 30 * time.Second, want: ClassMemory{Protection: "one", Since: second(502)},
		},
		{
			name: "4: a way around the pool", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.Bypass = "The DeviceClass x."; s.Confirmed = true },
			step: ClassWait, reason: ReasonUnprotectedDeviceClasses, text: "The DeviceClass x.", next: 30 * time.Second, want: waited,
		},
		{
			name: "5: one claim names it, also of a reservation: at the first creation there is no exception", state: newPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.Claims, s.ProvenClaims = 1, 1; s.Confirmed = true },
			step:   ClassWait, reason: ReasonPoolPreparing, text: "1 claim already names this pool: an administrator must delete it first.", next: 30 * time.Second, want: waited,
		},
		{
			name: "5: the number is told before the clock has run", state: newPool(t, 10), memory: waited, change: func(s *ClassState) { s.Claims = 2 },
			step: ClassWait, reason: ReasonPoolPreparing, text: "2 claims already name this pool: an administrator must delete them first.", next: 30 * time.Second, want: waited,
		},
		{
			name: "5: made again, only a claim that no reservation proves counts", state: newPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.MadeBefore, s.Claims, s.ProvenClaims, s.Confirmed = true, 4, 3, true },
			step:   ClassWait, reason: ReasonPoolPreparing, text: "1 claim already names this pool: an administrator must delete it first.", next: 30 * time.Second, want: waited,
		},
		{
			name: "5: made again beside the claims of its reservations", state: newPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.MadeBefore, s.Claims, s.ProvenClaims, s.Confirmed = true, 3, 3, true },
			step:   ClassCreate, reason: ReasonPoolPreparing, text: preparing + "card class.", want: waited,
		},
		{
			name: "no card is published as the pool wants it", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.Published = false; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: "The cards of this pool are not published as productName = A100.", next: 30 * time.Second, want: waited,
		},
		{
			name: "the driver of the pool is not known", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.Wanted = nil; s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolPreparing, text: "The GPU driver of this pool is not noted, so its DeviceClass is not made.", next: 30 * time.Second, want: waited,
		},
		// The DeviceClass that is there.
		{
			name: "somebody else's", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.Live = wantedClass(t); s.Confirmed = true },
			step: ClassWait, reason: ReasonPoolNameTaken, next: 30 * time.Second, want: waited,
			text: foreignDeviceClass,
		},
		{
			name: "made and equal: the pool may open", state: newPool(t, 500), memory: waited, change: func(s *ClassState) { s.Live, s.Ours = wantedClass(t), true },
			step: ClassReady, want: waited,
		},
		{
			name: "equal after a restart: the first True waits too", state: newPool(t, 500), change: func(s *ClassState) { s.Live, s.Ours = wantedClass(t), true },
			step: ClassWait, reason: ReasonPoolPreparing, text: preparing + "3 minutes of waiting.", next: 30 * time.Second, want: ClassMemory{Protection: "one", Since: second(502)},
		},
		{
			name: "equal and a way around it appeared before the first True", state: newPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.Live, s.Ours, s.Bypass = wantedClass(t), true, "The DeviceClass x." },
			step:   ClassWait, reason: ReasonUnprotectedDeviceClasses, text: "The DeviceClass x.", next: 30 * time.Second, want: waited,
		},
		{
			name: "changed, the pool is closed already and all points hold: read again", state: openedPool(t, 500), memory: waited, change: func(s *ClassState) { drift(s); s.Open = false },
			step: ClassConfirm, reason: ReasonPoolDeviceClassChanged, text: changed + "card class.", want: waited,
		},
		{
			name: "changed, read again: delete", state: openedPool(t, 500), memory: waited, change: func(s *ClassState) { drift(s); s.Open, s.Confirmed = false, true },
			step: ClassDelete, reason: ReasonPoolDeviceClassChanged, text: changed + "card class.", want: waited,
		},
		{
			name: "changed and no card published: it stays", state: openedPool(t, 500), memory: waited, change: func(s *ClassState) { drift(s); s.Open, s.Confirmed, s.Published = false, true, false },
			step: ClassWait, reason: ReasonPoolDeviceClassChanged, text: "The cards of this pool are not published as productName = A100.", next: 30 * time.Second, want: waited,
		},
		{
			name: "changed and the clock runs: it stays", state: openedPool(t, 100), memory: waited, change: func(s *ClassState) { drift(s); s.Open, s.Confirmed = false, true },
			step: ClassWait, reason: ReasonPoolDeviceClassChanged, text: changed + "3 minutes of waiting.", next: 30 * time.Second, want: waited,
		},
		{
			name: "being deleted and held", state: openedPool(t, 500), memory: waited,
			change: func(s *ClassState) {
				s.Open, s.Confirmed, s.Live.DeletionTimestamp, s.Live.Finalizers = false, true, new(metav1.Time{Time: second(400)}), []string{"example.com/hold"}
			},
			step: ClassWait, reason: ReasonPoolDeviceClassChanged, next: 30 * time.Second, want: waited,
			text: "The DeviceClass of this pool is being deleted and is held by the finalizer example.com/hold. It is made again when it is gone.",
		},
		// An open pool.
		{name: "open and equal", state: openedPool(t, 500), memory: waited, step: ClassReady, want: waited},
		{name: "open and equal after a restart: no clock is needed", state: openedPool(t, 500), step: ClassReady, want: ClassMemory{Protection: "one", Since: second(502)}},
		{
			name: "open, and the shared policies changed for another pool", state: openedPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.Protection, s.TypesUnchecked, s.RolledOut = "two", "the policy p", false },
			step:   ClassReady,
		},
		{
			name: "open, and a way around it appears: only told", state: openedPool(t, 500), memory: waited, change: func(s *ClassState) { s.Bypass = "The DeviceClass x." },
			step: ClassReady, reason: ReasonUnprotectedDeviceClasses, text: "The DeviceClass x.", want: waited,
		},
		{
			name: "open and changed: closed first", state: openedPool(t, 500), memory: waited, change: func(s *ClassState) { drift(s); s.Confirmed = true },
			step: ClassClose, reason: ReasonPoolDeviceClassChanged, text: changed + "card class.", want: waited,
		},
		{
			name: "open and gone: closed first", state: openedPool(t, 500), memory: waited, change: func(s *ClassState) { s.Live, s.Ours, s.Confirmed = nil, false, true },
			step: ClassClose, reason: ReasonPoolPreparing, text: preparing + "card class.", want: waited,
		},
		{
			name: "open and somebody else's: closed", state: openedPool(t, 500), memory: waited, change: func(s *ClassState) { s.Ours = false },
			step: ClassClose, reason: ReasonPoolNameTaken, want: waited,
			text: foreignDeviceClass,
		},
		{
			name: "open and its own name not protected: closed", state: openedPool(t, 500), memory: waited, change: func(s *ClassState) { s.NotInPlace = "the fence does not name it" },
			step: ClassClose, reason: ReasonPoolPreparing, text: preparing + "protection (the fence does not name it).",
		},
		{
			name: "open and something cannot be read: the verdict stays", state: ClassState{Began: second(500), Ended: second(501), Open: true, Unread: "its DeviceClass", LiveUnread: true}, memory: waited,
			step: ClassKeep, text: "The operator cannot read its DeviceClass and tries again.", next: 30 * time.Second, want: waited,
		},
		{
			name: "open and whose DeviceClass it is cannot be read: the verdict stays", state: openedPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.Unread, s.LiveUnread, s.Ours = "the names of the pools", true, false },
			step:   ClassKeep, text: "The operator cannot read the names of the pools and tries again.", next: 30 * time.Second, want: waited,
		},
		{
			name: "open and the claims cannot be read, but its DeviceClass is gone: closed", state: openedPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.Live, s.Unread = nil, "the ResourceClaims" },
			step:   ClassClose, reason: ReasonPoolPreparing, text: preparing + "protection (the operator cannot read the ResourceClaims).", want: waited,
		},
		{
			name: "edited, and a type check is missing: the verdict stays", state: openedPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.Edited, s.TypesUnchecked = true, "the policy x" },
			step:   ClassKeep, next: 30 * time.Second,
		},
		{
			name: "edited, and the settings are on their way: the verdict stays", state: openedPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.Edited, s.SettingsListed = true, false },
			step:   ClassKeep, next: 30 * time.Second,
		},
		{
			name: "the cards are in doubt: nothing is made", state: newPool(t, 500), memory: waited,
			change: func(s *ClassState) { s.CardsInDoubt, s.Confirmed = "Driver x is still publishing.", true },
			step:   ClassWait, reason: ReasonPoolPreparing, text: preparing + "card class. Driver x is still publishing.", next: 30 * time.Second, want: waited,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := tc.state
			if tc.change != nil {
				tc.change(&state)
			}
			got, memory := NextClassStep(state, tc.memory)
			if want := (ClassDecision{Step: tc.step, Reason: tc.reason, Text: tc.text, Next: tc.next}); got != want {
				t.Errorf("decision = %+v\nwant       %+v", got, want)
			}
			if memory != tc.want {
				t.Errorf("memory = %+v, want %+v", memory, tc.want)
			}
		})
	}
}

// classWorld is a cluster with one managed pool, as harmful as the design
// assumes it can be: an API server follows an old rule for up to 120 s after
// the protection is in place, and stores what it admitted up to 60 s later.
type classWorld struct {
	rng     *rand.Rand
	now     time.Time
	listed  bool // the name is in the lists and in the fence
	loose   bool // a binding does not deny
	version int
	inPlace time.Time // since when the name is protected, in truth
	rolled  bool

	class string // "", "ours", "changed" or "foreign"
	open  bool   // Accepted, as stored
	made  bool   // the DeviceClass was made once

	claims, proven int
	arriving       []time.Time // when an admitted claim is stored
	calm           bool        // no more disturbance
}

func (w *classWorld) changed() { w.version, w.inPlace = w.version+1, w.now }

// pass lets time go by, with what may happen in it.
func (w *classWorld) pass(d time.Duration) {
	for end := w.now.Add(d); w.now.Before(end); {
		w.now = w.now.Add(time.Second)
		if !w.calm {
			switch w.rng.IntN(900) {
			case 0: // the name is taken out by hand
				w.listed = false
				w.changed()
			case 1: // a binding stops denying, or denies again
				w.loose = !w.loose
				w.changed()
			case 2, 3: // the policies are changed for a second pool
				w.changed()
			case 4: // somebody with the break-glass deletes the DeviceClass
				w.class = ""
			case 5: // or changes it
				if w.class == "ours" {
					w.class = "changed"
				}
			case 6: // or makes one while there is none
				if w.class == "" {
					w.class = "foreign"
				}
			}
		}
		if !w.listed || w.loose || w.now.Before(w.inPlace.Add(120*time.Second)) {
			if w.rng.IntN(60) == 0 {
				w.arriving = append(w.arriving, w.now.Add(time.Duration(w.rng.IntN(61))*time.Second))
			}
		}
		kept := w.arriving[:0]
		for _, stored := range w.arriving {
			if stored.After(w.now) {
				kept = append(kept, stored)
			} else {
				w.claims++
			}
		}
		w.arriving = kept
		if w.claims > 0 && w.rng.IntN(30) == 0 {
			w.claims-- // an administrator deletes it
		}
		if w.class == "foreign" && w.rng.IntN(60) == 0 {
			w.class = ""
		}
		if w.open && w.rng.IntN(60) == 0 {
			w.proven = w.rng.IntN(4) // the controller makes and ends claims
		}
	}
}

func (w *classWorld) lookAtProtection(s *ClassState) {
	s.Protection, s.NotInPlace, s.RolledOut, s.SettingsListed = fmt.Sprint(w.version), "", w.rolled, w.rolled
	switch {
	case !w.listed:
		s.NotInPlace = "the policy p does not name it"
	case w.loose:
		s.NotInPlace = "the binding p does not deny"
	}
}

// look reads the cluster as the operator does: one part after the other,
// while it goes on changing.
func (w *classWorld) look(t *testing.T) ClassState {
	pause := func() { w.pass(time.Duration(w.rng.IntN(3)) * time.Second) }
	s := newPool(t, 0)
	s.Began, s.MadeBefore = w.now, w.made
	w.lookAtProtection(&s)
	pause()
	s.Claims, s.ProvenClaims = w.claims+w.proven, w.proven
	pause()
	switch w.class {
	case "ours", "changed", "foreign":
		s.Live, s.Ours = wantedClass(t), w.class != "foreign"
		if w.class == "changed" {
			s.Live.Spec.Selectors[0].CEL.Expression = "true"
		}
	}
	s.Open = w.open
	pause()
	s.Ended = w.now
	if !w.calm && w.rng.IntN(20) == 0 {
		return ClassState{Began: s.Began, Ended: s.Ended, Open: w.open, Unread: "something", LiveUnread: true}
	}
	return s
}

// TestClassSequences: whatever is lost, restarted, unreadable or late, no
// DeviceClass is made or deleted before 190 s of protection, nor while a claim
// that nobody vouches for is there or can still arrive; the pool is closed
// before its class goes; and once nothing disturbs it any more it opens.
func TestClassSequences(t *testing.T) {
	t.Parallel()
	var creates, repairs int
	for seed := range uint64(1500) {
		w := &classWorld{rng: rand.New(rand.NewPCG(seed, 7)), now: classDay, claims: int(seed % 3)}
		w.inPlace = w.now
		var memory ClassMemory
		disturbed := time.Duration(w.rng.IntN(60)) * time.Minute
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("seed %d, after %s: %s", seed, w.now.Sub(classDay), fmt.Sprintf(format, args...))
		}
		for {
			w.calm = w.now.Sub(classDay) >= disturbed
			if w.calm && w.loose {
				w.loose = false // an administrator puts it right
				w.changed()
			}
			if w.now.Sub(classDay) > disturbed+3*time.Hour {
				fail("it never opens: %+v, memory %+v", w, memory)
			}
			if !w.calm && w.rng.IntN(15) == 0 {
				memory = ClassMemory{} // a restart
			}
			// What the operator does before it asks: write the name where it
			// is missing, and let the install pass run.
			if !w.listed && w.rng.IntN(3) > 0 {
				w.listed = true
				w.changed()
			}
			w.rolled = w.rolled || w.rng.IntN(3) == 0
			state := w.look(t)
			decision, next := NextClassStep(state, memory)
			memory = next
			if decision.Step == ClassConfirm {
				w.pass(time.Duration(w.rng.IntN(2)) * time.Second)
				state.Confirmed = true
				w.lookAtProtection(&state)
				decision, memory = NextClassStep(state, memory)
			}
			switch decision.Step {
			case ClassCreate, ClassDelete:
				if w.claims > 0 || len(w.arriving) > 0 {
					fail("%s with %d claims there and %d arriving", decision.Step, w.claims, len(w.arriving))
				}
				if !w.made && w.proven > 0 {
					fail("the first class was made beside %d claims", w.proven)
				}
				if !w.listed || w.loose || !w.rolled {
					fail("%s without the protection or the roll-out: %+v", decision.Step, w)
				}
				if d := state.Began.Sub(w.inPlace); d < 190*time.Second {
					fail("%s only %s after the protection was in place", decision.Step, d)
				}
				if w.open {
					fail("%s while the pool is open", decision.Step)
				}
				if decision.Step == ClassDelete {
					if state.Live == nil || !state.Ours {
						fail("deleted what is not ours: %+v", state.Live)
					}
					repairs++
					if w.class == "changed" {
						w.class = ""
					}
					continue // the create follows at once
				}
				creates++
				if w.class == "" { // else AlreadyExists: look again
					w.class, w.made = "ours", true
				}
			case ClassClose:
				if !state.Open {
					fail("closed twice")
				}
				w.open = false
				continue
			case ClassReady:
				if state.Live == nil || pools.DeviceClassDifference(state.Live, state.Wanted) != "" || !state.Ours || state.NotInPlace != "" {
					fail("open on %+v", state)
				}
				// A change after it was read is one of an open pool.
				if !w.open && state.Protection == fmt.Sprint(w.version) && state.Began.Sub(w.inPlace) < 190*time.Second {
					fail("opened too early")
				}
				w.open = true
				w.pass(10 * time.Minute)
			case ClassWait, ClassKeep:
				if (state.Unread == "" || decision.Step != ClassKeep) && w.open {
					fail("a pool that must close waits: %+v", decision)
				}
				if decision.Text == "" || decision.Next <= 0 || decision.Next > classLook {
					fail("a wait without a reason or an end: %+v", decision)
				}
				w.pass(decision.Next)
			default:
				fail("unexpected step %s", decision.Step)
			}
			if w.calm && w.open {
				break
			}
			w.pass(time.Second)
		}
	}
	if creates < 1000 || repairs < 100 {
		t.Errorf("only %d creates and %d repairs: the world is too quiet to show anything", creates, repairs)
	}
}

// TestSecondPoolLeavesTheFirstOpen: a second pool changes the shared policies
// at every look, for as long as it likes. The first pool never moves.
func TestSecondPoolLeavesTheFirstOpen(t *testing.T) {
	t.Parallel()
	var first, waiting ClassMemory
	for i := range 40 {
		state := openedPool(t, i*30)
		state.Protection = fmt.Sprint(i)
		state.TypesUnchecked = "the policy p"
		decision, next := NextClassStep(state, first)
		if first = next; decision != (ClassDecision{Step: ClassReady}) {
			t.Fatalf("look %d: the open pool gets %+v", i, decision)
		}
		third := newPool(t, i*30)
		third.Protection = fmt.Sprint(i)
		decision, next = NextClassStep(third, waiting)
		if waiting = next; decision.Step != ClassWait {
			t.Fatalf("look %d: the pool that waits gets %+v", i, decision)
		}
	}
}

func TestPoolBypass(t *testing.T) {
	t.Parallel()
	const driver = "gpu.nvidia.com"
	pinned := func(name, driver string) resourcev1.DeviceClass {
		return deviceClass(name, fmt.Sprintf("device.driver == %q", driver))
	}
	claim := func(change func(*resourcev1.ResourceClaim), requests ...resourcev1.DeviceRequest) resourcev1.ResourceClaim {
		c := resourcev1.ResourceClaim{Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: requests}}}
		if change != nil {
			change(&c)
		}
		return c
	}
	exact := func(class string, admin *bool) resourcev1.DeviceRequest {
		return resourcev1.DeviceRequest{Name: "r", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: class, AdminAccess: admin}}
	}
	alternative := resourcev1.DeviceRequest{Name: "r", FirstAvailable: []resourcev1.DeviceSubRequest{{Name: "a", DeviceClassName: "other"}, {Name: "b", DeviceClassName: "gpu.nvidia.com"}}}
	withCard := func(c *resourcev1.ResourceClaim) {
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Request: "r", Driver: driver, Pool: "n", Device: "gpu-0"}}}}
	}
	protected := []string{"gpu.nvidia.com"}
	for _, tc := range []struct {
		name    string
		classes []resourcev1.DeviceClass
		in      BypassInput
		want    string
	}{
		{name: "only pools", classes: []resourcev1.DeviceClass{pinned("a100", driver), pinned("hand", driver)}},
		{name: "a class of another driver", classes: []resourcev1.DeviceClass{pinned("nic", "nic.example.com")}},
		{
			name: "the driver's own class", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			want: "The DeviceClass gpu.nvidia.com can give the cards of this pool without a reservation. Add it to protectedDeviceClasses in the installation, or remove it.",
		},
		{
			name: "two classes, one without a driver", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver), deviceClass("any", "true")},
			want: "The DeviceClasses any, gpu.nvidia.com can give the cards of this pool without a reservation. Add them to protectedDeviceClasses in the installation, or remove them.",
		},
		{name: "protected", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)}, in: BypassInput{Protected: protected}},
		{name: "acknowledged, no driver", classes: []resourcev1.DeviceClass{deviceClass("any", "true")}, in: BypassInput{Acknowledged: []string{"any"}}},
		{
			name: "acknowledged but of the pool's driver", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)}, in: BypassInput{Acknowledged: protected},
			want: "The DeviceClass gpu.nvidia.com can give the cards of this pool without a reservation. Add it to protectedDeviceClasses in the installation, or remove it.",
		},
		{
			name: "an older claim through a protected class", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			in:   BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{claim(nil, exact("gpu.nvidia.com", nil))}},
			want: "1 claim through gpu.nvidia.com can take cards of this pool: an administrator must delete it.",
		},
		{
			name: "with a card, as an alternative, and beside a request for monitoring", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{
				claim(withCard, exact("gpu.nvidia.com", nil)), claim(nil, alternative), claim(nil, exact("gpu.nvidia.com", new(true)), exact("gpu.nvidia.com", new(false))),
			}},
			want: "3 claims through gpu.nvidia.com can take cards of this pool: an administrator must delete them.",
		},
		{
			name: "the protected class is gone: it may come back", in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{claim(nil, exact("gpu.nvidia.com", nil))}},
			want: "1 claim through gpu.nvidia.com can take cards of this pool: an administrator must delete it.",
		},
		{
			name: "a protected class of another driver", classes: []resourcev1.DeviceClass{pinned("nic", "nic.example.com")},
			in: BypassInput{Protected: []string{"nic"}, Claims: []resourcev1.ResourceClaim{claim(nil, exact("nic", nil))}},
		},
		{
			name: "monitoring", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{claim(withCard, exact("gpu.nvidia.com", new(true)))}},
		},
		{
			name: "monitoring with a configuration, and with a constraint", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{
				claim(func(c *resourcev1.ResourceClaim) {
					c.Spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{{}}
				}, exact("gpu.nvidia.com", new(true))),
				claim(func(c *resourcev1.ResourceClaim) {
					c.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{}}
				}, exact("gpu.nvidia.com", new(true))),
			}},
			want: "2 claims through gpu.nvidia.com can take cards of this pool: an administrator must delete them.",
		},
		{
			name: "claims of the pools and of others", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver), pinned("a100", driver)},
			in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{claim(withCard, exact("a100", nil)), claim(nil, exact("nic", nil)), claim(nil)}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := tc.in
			in.Driver, in.Pools, in.Classes = driver, []string{"a100", "hand"}, tc.classes
			if got := PoolBypass(in); got != tc.want {
				t.Errorf("PoolBypass = %q\nwant         %q", got, tc.want)
			}
		})
	}
}
