package operator

import (
	"fmt"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/internal/pools"
)

// The times of a removal. A count of zero is the final one only when no older
// request can still arrive.
const (
	// removalLearn: every API server knows a change of a policy after this
	// time. Kubernetes gives no acknowledgement of it, so it is assumed.
	removalLearn = 120 * time.Second
	// removalDenied is the time from "the denial is in place" to the final
	// count: removalLearn, 60 s for a request let in just before to be stored
	// or given up (the request limit of the API server), and 10 s of margin.
	removalDenied = removalLearn + 60*time.Second + 10*time.Second
	// removalLook is the longest time to the next look at a pool being removed.
	removalLook = 30 * time.Second
)

// RemovalStep is what to do next for a pool being removed.
type RemovalStep string

const (
	// RemovalWait: nothing now. The decision says why, and when to look again.
	RemovalWait RemovalStep = "Wait"
	// RemovalClose: write the name into the lists of closed names.
	RemovalClose RemovalStep = "Close"
	// RemovalDeleteClass: delete the DeviceClass, on the UID and version read.
	RemovalDeleteClass RemovalStep = "DeleteDeviceClass"
	// RemovalConfirm: read the used names and the denial once more, after
	// this count, and decide again on this state with them and Confirmed.
	RemovalConfirm RemovalStep = "Confirm"
	// RemovalRelease: take the operator's finalizer off, on the version read.
	RemovalRelease RemovalStep = "Release"
	// RemovalDone: nothing is left, and there is no finalizer to take off.
	RemovalDone RemovalStep = "Done"
)

// DeviceClassState says whose the DeviceClass with the name of the pool is.
type DeviceClassState int

const (
	DeviceClassUnknown DeviceClassState = iota // not read
	DeviceClassAbsent
	DeviceClassOurs
	DeviceClassForeign
)

// RemovalState is one look at a pool being removed. All of it is read from
// the API server between Began and Ended.
type RemovalState struct {
	Began, Ended time.Time
	// Unread says what could not be read; the rest is then not known.
	Unread string
	// NamesLost: the list of used names is lost, or cannot be understood.
	NamesLost bool
	// NotedTwice: the name is on both objects that keep the used names.
	NotedTwice bool
	// HandMade: the name is in spec.pools, or in the spec last applied.
	HandMade bool
	// Listed: the name is in every policy that has a list of pool names
	// (namePolicies) and exists.
	Listed bool
	// NotInPlace says what of the denial is missing or does not deny; empty:
	// everything is in place.
	NotInPlace string
	// Denial identifies the policies and bindings: the UID and generation of
	// each. A change of any of them gives another text.
	Denial      string
	Count       pools.RemovalCount
	DeviceClass DeviceClassState
	// Finalizer: the class is there and has the operator's finalizer.
	Finalizer bool
	// Confirmed: the names and the denial were read again after the count.
	Confirmed bool
}

// RemovalMemory is all that is remembered of a removal, in memory only: a
// restart starts the times again, which is safe and only slower.
type RemovalMemory struct {
	Denial string
	// Since when the denial is known to be in place, unchanged.
	Since time.Time
	// EmptySince when the pool is known to have no claim, no reservation and,
	// with our finalizer, no DeviceClass, with the denial in place.
	EmptySince time.Time
}

// RemovalDecision is the next step; for a wait also why, in words for an
// administrator, and when to look again.
type RemovalDecision struct {
	Step RemovalStep
	Text string
	Next time.Duration
}

// NextRemovalStep decides the next step for a pool being removed, and what to
// remember for the next decision. It reads and writes nothing.
//
// The final count is a look that began removalDenied after the denial was in
// place, and removalLearn after the pool was seen empty: a time starts at the
// end of the look that saw it, and is measured to the start of the look that
// counts.
//
// While the class has our finalizer its DeviceClass goes at the first count of
// zero, before that wait and not after it: from then on a request admitted
// before the denial finds no card, the scheduler has the whole wait to forget
// the DeviceClass, and what runs needs it no more. The class remembers the pool,
// so the final count is made also after a restart. Without the finalizer (the
// class is gone, or lost it) only the DeviceClass tells of the pool: it goes at
// the very end, or a restart would forget the final count.
func NextRemovalStep(s RemovalState, m RemovalMemory) (RemovalDecision, RemovalMemory) {
	switch {
	case s.Unread != "":
		// The denial tells at the next look whether it was changed meanwhile.
		return removalWait("The operator cannot read " + s.Unread + " and tries again."), m
	case s.NamesLost:
		return removalWait("The list of used pool names cannot be read: an administrator must check and confirm it."), RemovalMemory{}
	case s.HandMade:
		return removalWait("Its name is also in spec.pools of the OpenGPUaaS: take it out there first."), RemovalMemory{}
	case !s.Listed:
		return RemovalDecision{Step: RemovalClose}, RemovalMemory{}
	case s.NotInPlace != "":
		return removalWait("New requests are not refused for certain: " + s.NotInPlace + "."), RemovalMemory{}
	}
	if m.Since.IsZero() || m.Denial != s.Denial {
		m = RemovalMemory{Denial: s.Denial, Since: s.Ended}
	}
	empty := m.EmptySince
	m.EmptySince = time.Time{}
	switch {
	case s.Count.Held():
		return removalWait(removalCountText(s.Count)), m
	case s.DeviceClass == DeviceClassOurs && s.Finalizer:
		return RemovalDecision{Step: RemovalDeleteClass}, m
	case s.DeviceClass == DeviceClassForeign:
		return removalWait("There is a DeviceClass of this name that the operator did not make; a GPU driver or another product may own it. The removal goes on when it is gone: an administrator deletes it only after a check that nothing uses it."), m
	case s.DeviceClass != DeviceClassAbsent && s.DeviceClass != DeviceClassOurs:
		return removalWait("The operator cannot read its DeviceClass and tries again."), m
	}
	m.EmptySince = empty
	if empty.IsZero() {
		m.EmptySince = s.Ended
	}
	due := m.Since.Add(removalDenied)
	if t := m.EmptySince.Add(removalLearn); t.After(due) {
		due = t
	}
	if left := due.Sub(s.Began); left > 0 {
		d := removalWait("Nothing uses it any more. The operator waits until no older request can arrive.")
		d.Next = min(d.Next, max(left, time.Second))
		return d, m
	}
	switch {
	case !s.NotedTwice:
		return removalWait("Its name is not noted on both the policy and the binding that keep the used names. " + noteAfterReview), m
	case !s.Confirmed:
		return RemovalDecision{Step: RemovalConfirm}, m
	case s.DeviceClass == DeviceClassOurs:
		return RemovalDecision{Step: RemovalDeleteClass}, m
	case s.Finalizer:
		return RemovalDecision{Step: RemovalRelease}, m
	}
	return RemovalDecision{Step: RemovalDone}, m
}

// noteAfterReview is the way out when the name of a pool being removed was lost:
// the operator does not note a name by itself for a class that anybody may have
// written while the protection was missing.
const noteAfterReview = "Check the pool, then change its spec.reviewed (a date or a name): the operator then notes the name and the removal goes on."

func removalWait(why string) RemovalDecision {
	return RemovalDecision{Step: RemovalWait, Text: strings.TrimSpace("This pool is being removed. " + why), Next: removalLook}
}

// removalCountText is what holds a pool, in numbers and without names.
func removalCountText(c pools.RemovalCount) string {
	var parts []string
	add := func(n int, text string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, text))
		}
	}
	running := "running"
	if c.NoEndDate > 0 {
		running += fmt.Sprintf(" (%d without an end date)", c.NoEndDate)
	}
	add(c.Running, running)
	add(c.Releasing, "being released")
	add(c.Waiting, "waiting")
	outside := "claims outside a reservation"
	if c.OutsideClaims == 1 {
		outside = "claim outside a reservation"
	}
	add(c.OutsideClaims, outside)
	return "It still has: " + strings.Join(parts, ", ") + ". Nothing is stopped. " +
		"An administrator can delete what should not be waited for: `oc get gpureservations.opengpuaas.io -A`."
}
