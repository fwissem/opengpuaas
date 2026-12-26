package operator

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/internal/pools"
)

var removalStart = time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)

// at is the time so many seconds after removalStart.
func at(seconds int) time.Time { return removalStart.Add(time.Duration(seconds) * time.Second) }

// emptyPool is a look at a pool that is closed, in place, empty and without
// a DeviceClass, that began at the second given and took two.
func emptyPool(second int) RemovalState {
	return RemovalState{
		Began: at(second), Ended: at(second + 2),
		NotedTwice: true, Listed: true, Denial: "one", DeviceClass: DeviceClassAbsent, Finalizer: true,
	}
}

// waitedLongEnough is the memory of a pool closed at 0 and seen empty at 10.
var waitedLongEnough = RemovalMemory{Denial: "one", Since: at(0), EmptySince: at(10)}

func TestNextRemovalStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		state  RemovalState
		change func(*RemovalState)
		memory RemovalMemory
		step   RemovalStep
		text   string // part of the text of a wait
		next   time.Duration
		want   RemovalMemory
	}{
		// Step 2, close.
		{
			name: "not listed yet: close it, all times start again", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.Listed = false },
			step:   RemovalClose,
		},
		{
			name: "just closed: both times start at the end of the look", state: emptyPool(0),
			step: RemovalWait, text: "Nothing uses it any more", next: 30 * time.Second,
			want: RemovalMemory{Denial: "one", Since: at(2), EmptySince: at(2)},
		},
		{
			name: "the used names are lost or unreadable", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.NamesLost = true; s.Listed = false },
			step:   RemovalWait, text: "The list of used pool names cannot be read: an administrator must check and confirm it", next: 30 * time.Second,
		},
		{
			name: "the name is in spec.pools", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.HandMade = true; s.Listed = false },
			step:   RemovalWait, text: "spec.pools", next: 30 * time.Second,
		},
		{
			name: "a policy is missing", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.NotInPlace = "the policy p is missing" },
			step:   RemovalWait, text: "the policy p is missing", next: 30 * time.Second,
		},
		{
			name: "one policy is missing and the name is not in the other: close that one", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.NotInPlace = "the policy p is missing"; s.Listed = false },
			step:   RemovalClose,
		},
		{
			name: "listed and a binding does not deny", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.NotInPlace = "the binding p does not deny" },
			step:   RemovalWait, text: "the binding p does not deny", next: 30 * time.Second,
		},
		{
			name: "a policy made again, or changed for another pool", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.Denial = "two" },
			step:   RemovalWait, text: "Nothing uses it any more", next: 30 * time.Second,
			want: RemovalMemory{Denial: "two", Since: at(1002), EmptySince: at(1002)},
		},
		// What cannot be read.
		{
			name: "a read failed: wait, the times stay", state: RemovalState{Began: at(1000), Ended: at(1001), Unread: "the ResourceClaims"}, memory: waitedLongEnough,
			step: RemovalWait, text: "cannot read the ResourceClaims", next: 30 * time.Second, want: waitedLongEnough,
		},
		// Step 3, count.
		{
			name: "something holds it", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) {
				s.Count = pools.RemovalCount{Running: 3, NoEndDate: 1, Releasing: 1, Waiting: 2, OutsideClaims: 1}
				s.DeviceClass = DeviceClassOurs
			},
			step: RemovalWait, next: 30 * time.Second, want: RemovalMemory{Denial: "one", Since: at(0)},
			text: "This pool is being removed. It still has: 3 running (1 without an end date), 1 being released, 2 waiting, 1 claim outside a reservation. " +
				"Nothing is stopped. An administrator can delete what should not be waited for: `oc get gpureservations.opengpuaas.io -A`.",
		},
		{
			name: "only the numbers there are", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.Count = pools.RemovalCount{OutsideClaims: 2} },
			step:   RemovalWait, text: "It still has: 2 claims outside a reservation. ", next: 30 * time.Second,
			want: RemovalMemory{Denial: "one", Since: at(0)},
		},
		{
			name: "failed ones do not hold", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.Count = pools.RemovalCount{Failed: 2} },
			step:   RemovalConfirm, want: waitedLongEnough,
		},
		// Step 4, the DeviceClass.
		{
			name: "ours and empty: delete it at once, the empty time starts again", state: emptyPool(5), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.DeviceClass = DeviceClassOurs },
			step:   RemovalDeleteClass, want: RemovalMemory{Denial: "one", Since: at(0)},
		},
		{
			name: "ours, with no finalizer that remembers the pool: it stays until the end", state: emptyPool(100), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.DeviceClass = DeviceClassOurs; s.Finalizer = false },
			step:   RemovalWait, text: "Nothing uses it any more", next: 30 * time.Second, want: waitedLongEnough,
		},
		{
			name: "the same at the end: read once more first", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.DeviceClass = DeviceClassOurs; s.Finalizer = false },
			step:   RemovalConfirm, want: waitedLongEnough,
		},
		{
			name: "the same, confirmed: delete it", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.DeviceClass = DeviceClassOurs; s.Finalizer = false; s.Confirmed = true },
			step:   RemovalDeleteClass, want: waitedLongEnough,
		},
		{
			name: "somebody else's: left alone and named", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.DeviceClass = DeviceClassForeign },
			step:   RemovalWait, text: "a DeviceClass of this name that the operator did not make", next: 30 * time.Second,
			want: RemovalMemory{Denial: "one", Since: at(0)},
		},
		// Step 5, the times of the final count.
		{
			name: "190 s are counted from the start of the look", state: emptyPool(189), memory: waitedLongEnough,
			step: RemovalWait, text: "Nothing uses it any more", next: time.Second, want: waitedLongEnough,
		},
		{
			name: "190 s after the denial", state: emptyPool(190), memory: waitedLongEnough,
			step: RemovalConfirm, want: waitedLongEnough,
		},
		{
			name: "120 s after it was seen empty, counted from the start of the look", state: emptyPool(999),
			memory: RemovalMemory{Denial: "one", Since: at(0), EmptySince: at(880)},
			step:   RemovalWait, text: "Nothing uses it any more", next: time.Second,
			want: RemovalMemory{Denial: "one", Since: at(0), EmptySince: at(880)},
		},
		{
			name: "120 s after it was seen empty", state: emptyPool(1000),
			memory: RemovalMemory{Denial: "one", Since: at(0), EmptySince: at(880)},
			step:   RemovalConfirm, want: RemovalMemory{Denial: "one", Since: at(0), EmptySince: at(880)},
		},
		// Steps 6 and 7.
		{
			name: "noted on one object only", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.NotedTwice = false },
			step:   RemovalWait, text: "noted on both", next: 30 * time.Second, want: waitedLongEnough,
		},
		{
			name: "confirmed: release", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.Confirmed = true },
			step:   RemovalRelease, want: waitedLongEnough,
		},
		{
			name: "confirmed without our finalizer (it was lost, or an orphan): done", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.Confirmed = true; s.Finalizer = false },
			step:   RemovalDone, want: waitedLongEnough,
		},
		{
			name: "the name is missing when it is confirmed: back to closing", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.Confirmed = true; s.Listed = false },
			step:   RemovalClose,
		},
		{
			name: "the denial changed when it is confirmed: the times start again", state: emptyPool(1000), memory: waitedLongEnough,
			change: func(s *RemovalState) { s.Confirmed = true; s.Denial = "two" },
			step:   RemovalWait, text: "Nothing uses it any more", next: 30 * time.Second,
			want: RemovalMemory{Denial: "two", Since: at(1002), EmptySince: at(1002)},
		},
		{
			name: "a restart starts both times again", state: emptyPool(1000),
			step: RemovalWait, text: "Nothing uses it any more", next: 30 * time.Second,
			want: RemovalMemory{Denial: "one", Since: at(1002), EmptySince: at(1002)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := tc.state
			if tc.change != nil {
				tc.change(&state)
			}
			got, memory := NextRemovalStep(state, tc.memory)
			if got.Step != tc.step {
				t.Errorf("step = %s, want %s", got.Step, tc.step)
			}
			if memory != tc.want {
				t.Errorf("memory = %+v, want %+v", memory, tc.want)
			}
			if tc.step != RemovalWait {
				return
			}
			if !strings.Contains(got.Text, tc.text) || !strings.HasPrefix(got.Text, "This pool is being removed. ") {
				t.Errorf("text = %q, want %q in it", got.Text, tc.text)
			}
			if got.Next != tc.next {
				t.Errorf("next look in %s, want %s", got.Next, tc.next)
			}
		})
	}
}

// removalWorld is a cluster with one pool being removed, as harmful as the
// design assumes it can be: a server follows an old rule for up to 120 s
// after the denial is in place, and stores what it admitted up to 60 s later.
type removalWorld struct {
	rng        *rand.Rand
	now        time.Time
	listed     bool
	loose      bool
	version    int
	inPlace    time.Time // since when the denial is in place, in truth
	deviceOurs bool
	claims     int
	arriving   []time.Time // when an admitted claim is stored
	calm       bool        // no more disturbance
	finalizer  bool        // of ours, on the class
}

// pass lets time go by, with what may happen in it.
func (w *removalWorld) pass(d time.Duration) {
	for end := w.now.Add(d); w.now.Before(end); {
		w.now = w.now.Add(time.Second)
		denied := w.listed && !w.loose
		if !w.calm {
			switch w.rng.IntN(600) {
			case 0: // the name is taken out by hand, or an older operator ran
				w.listed = false
				w.version++
			case 1: // a binding stops denying, and is put right again
				w.loose = !w.loose
				w.version++
				w.inPlace = w.now
			case 2: // a policy is made again, or changed for another pool
				w.version++
				w.inPlace = w.now
			case 3: // an old install pass makes the DeviceClass again
				w.deviceOurs = true
			}
		}
		if !denied || w.now.Before(w.inPlace.Add(120*time.Second)) {
			if w.rng.IntN(40) == 0 {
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
			w.claims-- // its user is done
		}
	}
}

// look reads the cluster as the operator does: one part after the other,
// while it goes on changing.
func (w *removalWorld) look() RemovalState {
	pause := func() { w.pass(time.Duration(w.rng.IntN(3)) * time.Second) }
	s := RemovalState{Began: w.now, NotedTwice: true, Finalizer: w.finalizer}
	w.lookAtDenial(&s)
	pause()
	s.Count.OutsideClaims = w.claims
	pause()
	s.DeviceClass = DeviceClassAbsent
	if w.deviceOurs {
		s.DeviceClass = DeviceClassOurs
	}
	pause()
	s.Ended = w.now
	if !w.calm && w.rng.IntN(20) == 0 {
		return RemovalState{Began: s.Began, Ended: s.Ended, Unread: "something"}
	}
	return s
}

func (w *removalWorld) lookAtDenial(s *RemovalState) {
	s.Listed, s.Denial, s.NotInPlace = w.listed, fmt.Sprint(w.version), ""
	if w.loose {
		s.NotInPlace = "the binding does not deny"
	}
}

// Whatever is lost, restarted, unreadable or late, a pool is never released
// while a claim is left or can still arrive, nor before the two times; and
// once nothing disturbs it any more, it is released. Without our finalizer the
// same holds for the delete of its DeviceClass, which is then the last trace.
func TestRemovalSequences(t *testing.T) {
	t.Parallel()
	for seed := range uint64(2000) {
		w := &removalWorld{rng: rand.New(rand.NewPCG(seed, 4)), now: removalStart, deviceOurs: true, claims: int(seed % 3), finalizer: seed%2 == 0}
		var memory RemovalMemory
		var lastSeen time.Time // the last look that saw a claim or the DeviceClass
		disturbed := time.Duration(w.rng.IntN(40)) * time.Minute
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("seed %d, after %s: %s", seed, w.now.Sub(removalStart), fmt.Sprintf(format, args...))
		}
		for done := false; !done; {
			w.calm = w.now.Sub(removalStart) >= disturbed
			if w.calm && w.loose {
				w.loose, w.inPlace = false, w.now // an administrator puts it right
				w.version++
			}
			if w.now.Sub(removalStart) > disturbed+3*time.Hour {
				fail("it never ends: %+v, memory %+v", w, memory)
			}
			if !w.calm && w.rng.IntN(15) == 0 {
				memory = RemovalMemory{} // a restart
			}
			state := w.look()
			if state.Unread == "" && (state.Count.Held() || w.finalizer && state.DeviceClass != DeviceClassAbsent) {
				lastSeen = state.Began
			}
			decision, next := NextRemovalStep(state, memory)
			memory = next
			if decision.Step == RemovalConfirm {
				w.pass(time.Duration(w.rng.IntN(2)) * time.Second)
				state.Confirmed = true
				w.lookAtDenial(&state)
				decision, memory = NextRemovalStep(state, memory)
			}
			final := func() {
				if w.claims > 0 || len(w.arriving) > 0 {
					fail("%s with %d claims left and %d arriving", decision.Step, w.claims, len(w.arriving))
				}
				if d := state.Began.Sub(w.inPlace); d < 190*time.Second {
					fail("the final count came %s after the denial", d)
				}
				if d := state.Began.Sub(lastSeen); d < 120*time.Second {
					fail("the final count came %s after something was seen", d)
				}
			}
			switch decision.Step {
			case RemovalClose:
				w.listed = true
				w.version++
				w.inPlace = w.now
				w.pass(time.Second)
			case RemovalDeleteClass:
				if !w.finalizer {
					final()
				}
				w.deviceOurs = false
				w.pass(time.Second)
			case RemovalWait:
				if decision.Text == "" || decision.Next <= 0 || decision.Next > removalLook {
					fail("a wait without a reason or an end: %+v", decision)
				}
				w.pass(decision.Next)
			case RemovalRelease, RemovalDone:
				if (decision.Step == RemovalRelease) != w.finalizer {
					fail("unexpected step %s", decision.Step)
				}
				final()
				done = true
			default:
				fail("unexpected step %s", decision.Step)
			}
		}
	}
}
