package operator

import (
	"fmt"
	"slices"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"

	"github.com/fwissem/opengpuaas/internal/pools"
)

const (
	// classProtected is the time from "the name is protected" to the first
	// look that may make or delete the DeviceClass: 120 s until every API
	// server knows the policies (Kubernetes gives no acknowledgement, so it is
	// assumed), 60 s for a claim let in just before to be stored or given up
	// (the request limit of the API server), and 10 s of margin.
	classProtected = 190 * time.Second
	// classLook is the longest time to the next look at a pool that waits.
	classLook = 30 * time.Second
)

// Reasons of a managed pool that is not Accepted because of its DeviceClass.
const (
	ReasonPoolPreparing          = "Preparing"
	ReasonPoolDeviceClassChanged = "DeviceClassChanged"
)

// ClassStep is what to do next for the DeviceClass of a managed pool.
type ClassStep string

const (
	// ClassWait: nothing now.
	ClassWait ClassStep = "Wait"
	// ClassClose: store that the pool is not Accepted, and decide again.
	ClassClose ClassStep = "Close"
	// ClassConfirm: read the protection once more, after the claims of this
	// state, and decide again on this state with it and Confirmed.
	ClassConfirm ClassStep = "Confirm"
	// ClassCreate: create Wanted. When the name exists by now, look again.
	ClassCreate ClassStep = "Create"
	// ClassDelete: delete Live, on the UID and version read, and look again
	// at once: the create follows.
	ClassDelete ClassStep = "Delete"
	// ClassReady: the DeviceClass is right, so the pool may be Accepted.
	ClassReady ClassStep = "Ready"
	// ClassKeep: nobody can tell now. A pool that has nodes keeps its verdict,
	// for the spec it was given for, and its nodes.
	ClassKeep ClassStep = "Keep"
)

// ClassState is one look at a managed pool. All of it is read from the API
// server between Began and Ended: the protection first, the claims after it.
type ClassState struct {
	Began, Ended time.Time
	// Unread says what could not be read, or was cut short. What NotInPlace
	// says is a fault all the same, and so is what Live says, but for
	// LiveUnread. The rest is then not known.
	Unread     string
	LiveUnread bool
	// CardsInDoubt says why it is not known which cards there are; empty: it is.
	// Then no DeviceClass is made or deleted.
	CardsInDoubt string
	// Open: the pool is Accepted in its status. Edited: for an earlier spec.
	Open, Edited bool
	// Objection: something other than its DeviceClass speaks against the pool
	// (JudgePoolClasses): it is being deleted, was written unprotected, and so
	// on. That has its own reason and text.
	Objection bool
	// Prepared: the class has the operator's finalizer and its accepted nodes.
	Prepared bool
	// NoInstall: the OpenGPUaaS does not exist or is being deleted.
	NoInstall bool
	// InSpec: the name is among the pools or the protected classes of the
	// OpenGPUaaS, in its spec or in the one last applied.
	InSpec bool
	// RolledOut: the name is in status.observedPools of the OpenGPUaaS, so the
	// running controller knows the pool.
	RolledOut bool
	// NotInPlace says what of the protection of this name is missing or does
	// not deny: in every policy that lists managed names, and in the fence of
	// the DeviceClasses, in its condition too and with this UID and selector.
	// Empty: everything is in place.
	NotInPlace string
	// TypesUnchecked names a policy that the API server has not checked yet,
	// or found a fault in.
	TypesUnchecked string
	// SettingsListed: the name is in managedPools of gpupool-write-protection.
	SettingsListed bool
	// Protection identifies those policies and their bindings: the UID and
	// generation of each. A change of any of them gives another text.
	Protection string
	// Wanted is the DeviceClass the pool must have (pools.ManagedPool); nil:
	// its driver is not known. WantedText says which cards it selects.
	Wanted     *resourcev1.DeviceClass
	WantedText string
	// Published: a published device matches Wanted, which was tried on all of
	// the driver. NoSelector: it was tried and does not work.
	Published  bool
	NoSelector string
	// Live is the DeviceClass with the name of the pool; nil: there is none.
	// Ours: the operator made it for this GPUPoolClass.
	Live *resourcev1.DeviceClass
	Ours bool
	// MadeBefore: it is noted that the DeviceClass was made once. Unknown is
	// false: then no claim is excused.
	MadeBefore bool
	// Claims are all ResourceClaims that name the pool, exactly or as an
	// alternative. ProvenClaims of them are the claims of its reservations:
	// by UID, namespace, claim name, pool and controlling owner, never by a
	// label.
	Claims, ProvenClaims int
	// Bypass is the answer of PoolBypass; empty: there is no way around.
	Bypass string
	// Confirmed: the protection was read again after the claims.
	Confirmed bool
}

// ClassMemory is all that is remembered of a pool, in memory only: a restart
// starts the time again, which is safe and only slower.
type ClassMemory struct {
	Protection string
	// Since when the protection is known to be in place, unchanged.
	Since time.Time
}

// ClassDecision is the next step, and what the pool class then says: Reason
// and Text. Both empty: what it says stays as it is. The text changes with the
// step only, never with the seconds, so that it is not written at every look.
type ClassDecision struct {
	Step         ClassStep
	Reason, Text string
	// Next is when to look again after a wait.
	Next time.Duration
}

// NextClassStep decides the next step for the DeviceClass of a managed pool,
// and what to remember for the next decision. It reads and writes nothing.
//
// The DeviceClass is what makes cards reachable, so it is made only when no
// claim can take one without a reservation: the name has been protected for
// classProtected, measured from the end of the look that saw it to the start
// of the look that counts the claims, and there is none. A pool that is open
// needs no clock: only its own protection and the right DeviceClass, so a
// second pool, which changes the shared policies, never closes the first.
func NextClassStep(s ClassState, m ClassMemory) (ClassDecision, ClassMemory) {
	keep := ClassDecision{Step: ClassKeep, Next: classLook}
	if s.Unread != "" {
		keep.Text = "The operator cannot read " + s.Unread + " and tries again."
		if !s.Open {
			return keep, m
		}
	}
	switch {
	case s.Unread != "": // Protection tells at the next look whether it was changed meanwhile.
	case s.NotInPlace != "" || s.TypesUnchecked != "" || !s.SettingsListed:
		m = ClassMemory{}
	case m.Since.IsZero() || m.Protection != s.Protection:
		m = ClassMemory{Protection: s.Protection, Since: s.Ended}
	}
	if s.Objection {
		return ClassDecision{Step: ClassWait}, m
	}
	d := ClassDecision{Step: ClassWait, Reason: ReasonPoolPreparing, Next: classLook}
	next := "This pool is being prepared. This takes about five minutes. Next: "
	right := false
	switch {
	case s.LiveUnread || s.Live == nil:
	case !s.Ours:
		d.Reason, d.Text = ReasonPoolNameTaken, foreignDeviceClass
		return closeFirst(s, d), m
	case s.Live.DeletionTimestamp != nil:
		d.Reason = ReasonPoolDeviceClassChanged
		d.Text = "The DeviceClass of this pool is being deleted and is held by the finalizer " + strings.Join(s.Live.Finalizers, ", ") + ". It is made again when it is gone."
		return closeFirst(s, d), m
	case s.Wanted == nil:
	default:
		if diff := pools.DeviceClassDifference(s.Live, s.Wanted); diff != "" {
			d.Reason = ReasonPoolDeviceClassChanged
			next = "The DeviceClass of this pool was changed (" + diff + "). The pool gives nothing new until it is made again. Next: "
		} else {
			right = true
		}
	}
	if s.Open && (right || s.LiveUnread) && s.NotInPlace == "" {
		if s.Unread != "" || s.Edited && (s.TypesUnchecked != "" || !s.SettingsListed) {
			return keep, m
		}
		if s.Bypass != "" {
			return ClassDecision{Step: ClassReady, Reason: ReasonUnprotectedDeviceClasses, Text: s.Bypass}, m
		}
		return ClassDecision{Step: ClassReady}, m
	}

	// The gate. What only an administrator can put right comes before the
	// clock, so that it is told at once; the clock runs meanwhile.
	left := m.Since.Add(classProtected).Sub(s.Began)
	claims := s.Claims
	if s.MadeBefore || s.Live != nil {
		claims -= s.ProvenClaims
	}
	switch {
	case s.Wanted == nil:
		d.Text = "The GPU driver of this pool is not noted, so its DeviceClass is not made."
	case s.InSpec:
		d.Reason, d.Text = ReasonPoolNameTaken, "Its name is also in the OpenGPUaaS, as a pool or as a protected class: take it out there first."
	case s.NoInstall:
		d.Text = "This pool waits: the OpenGPUaaS does not exist or is being deleted."
	case s.NotInPlace != "":
		d.Text = next + "protection (" + s.NotInPlace + ")."
	case s.Unread != "":
		d.Text = next + "protection (the operator cannot read " + s.Unread + ")."
	case !right && s.CardsInDoubt != "":
		d.Text = next + "card class. " + s.CardsInDoubt
	case s.TypesUnchecked != "":
		d.Text = next + "protection (the API server has not checked " + s.TypesUnchecked + ")."
	case !s.Prepared:
		d.Text = next + "protection."
	case !s.RolledOut || !s.SettingsListed:
		d.Text = next + "roll-out."
	case s.Bypass != "":
		d.Reason, d.Text = ReasonUnprotectedDeviceClasses, s.Bypass
	case !right && s.NoSelector != "":
		d.Text = "No DeviceClass can select the cards of this pool now: " + s.NoSelector + "."
	case !right && !s.Published:
		d.Text = "The cards of this pool are not published as " + s.WantedText + "."
	case !right && claims > 0:
		d.Text = countText(claims, "claim already names this pool: an administrator must delete it first.", "claims already name this pool: an administrator must delete them first.")
	case left > 0:
		d.Text, d.Next = next+"3 minutes of waiting.", min(classLook, max(left, time.Second))
	case right:
		return ClassDecision{Step: ClassReady}, m
	default:
		d.Step, d.Text, d.Next = ClassConfirm, next+"card class.", 0
		if s.Confirmed {
			d.Step = ClassCreate
			if s.Live != nil {
				d.Step = ClassDelete
			}
		}
	}
	return closeFirst(s, d), m
}

// closeFirst: while the pool is still Accepted, the first step is to store
// that it is not.
func closeFirst(s ClassState, d ClassDecision) ClassDecision {
	if s.Open {
		d.Step, d.Next = ClassClose, 0
	}
	return d
}

func countText(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// BypassInput is what PoolBypass judges.
type BypassInput struct {
	// Driver publishes the cards of the pool.
	Driver string
	// Classes are all DeviceClasses.
	Classes []resourcev1.DeviceClass
	// Pools are the names of all pools, made by hand and managed, those being
	// removed included: nobody but the controller can claim through them.
	Pools []string
	// Protected and Acknowledged are the lists of the OpenGPUaaS.
	Protected, Acknowledged []string
	// Claims are all ResourceClaims.
	Claims []resourcev1.ResourceClaim
}

// PoolBypass says, for an administrator, how somebody could get a card of a
// managed pool without a reservation; empty: in no way. First a DeviceClass
// that nothing protects, by the rule of the pools made by hand
// (pools.Bypassing); then a claim from before the protection, through a class
// that is protected now, whether it has its card or not.
func PoolBypass(in BypassInput) string {
	open, _, _ := pools.Partition(pools.Bypassing(in.Classes, in.Pools, in.Protected, []string{in.Driver}), in.Acknowledged)
	switch names := pools.Classes(open); len(names) {
	case 0:
	case 1:
		return "The DeviceClass " + names[0] + " can give the cards of this pool without a reservation. Add it to protectedDeviceClasses in the installation, or remove it."
	default:
		return "The DeviceClasses " + strings.Join(names, ", ") + " can give the cards of this pool without a reservation. Add them to protectedDeviceClasses in the installation, or remove them."
	}
	// A protected class that is not there may come back, so it counts; only a
	// class that selects another driver proves that it gives no such card.
	reach := slices.DeleteFunc(slices.Clone(in.Protected), func(name string) bool {
		i := slices.IndexFunc(in.Classes, func(c resourcev1.DeviceClass) bool { return c.Name == name })
		return i >= 0 && slices.ContainsFunc(pools.Pins(&in.Classes[i]), func(d string) bool { return d != in.Driver })
	})
	var through []string
	count := 0
	for i := range in.Claims {
		devices := &in.Claims[i].Spec.Devices
		if monitorsOnly(devices) {
			continue
		}
		found := false
		for _, class := range requestedClasses(devices) {
			if slices.Contains(reach, class) {
				found = true
				through = append(through, class)
			}
		}
		if found {
			count++
		}
	}
	if count == 0 {
		return ""
	}
	slices.Sort(through)
	names := strings.Join(slices.Compact(through), ", ")
	return countText(count, "claim through "+names+" can take cards of this pool: an administrator must delete it.",
		"claims through "+names+" can take cards of this pool: an administrator must delete them.")
}

// monitorsOnly tells whether a claim only watches cards that others have: the
// shape that gpu-claim-write-protection lets through (decision 48).
func monitorsOnly(devices *resourcev1.DeviceClaim) bool {
	return len(devices.Config) == 0 && len(devices.Constraints) == 0 &&
		!slices.ContainsFunc(devices.Requests, func(r resourcev1.DeviceRequest) bool {
			return r.Exactly == nil || r.Exactly.AdminAccess == nil || !*r.Exactly.AdminAccess
		})
}

// requestedClasses are the DeviceClasses a claim names, exactly or as an
// alternative.
func requestedClasses(devices *resourcev1.DeviceClaim) []string {
	var names []string
	for _, r := range devices.Requests {
		if r.Exactly != nil {
			names = append(names, r.Exactly.DeviceClassName)
		}
		for _, s := range r.FirstAvailable {
			names = append(names, s.DeviceClassName)
		}
	}
	return names
}
