// Package quota decides GPU memory quota: pure arithmetic over the holdings
// of one team in one pool, resolved limits in, a decision out. It reads no
// GPUPool or GPUTeam (pools.ForTeam resolves the limits) and takes no lock.
package quota

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// maxListed bounds the namespaces a message names.
const maxListed = 10

// Holding is memory one reservation of the team holds in the pool.
type Holding struct {
	Namespace string
	// Name is the reservation's, for messages.
	Name   string
	Memory resource.Quantity
	// Lifetime: an active Lifetime reservation. It counts against the team
	// quota as every holding does, and also against the lifetime limit.
	Lifetime bool
	// Unpublished: the reservation is flagged DevicePublished False (its node
	// gone, a re-cut or a card fault). It counts as every holding does; a
	// request over a limit only because of such holdings waits
	// (UnpublishedWait, decision 71).
	Unpublished bool
}

// HoldingOf is the holding of a reservation, the one place every holding is
// built: its namespace and what it counts (MemoryOf: spec.memory, or its
// whole cards times cardMemory, the pool's card memory); lifetime says
// whether it is an active Lifetime (reservation.LifetimeActive). ok is false
// for whole cards whose card memory is not known: the holding then counts 0,
// and a caller deciding quota must not use it (fail closed).
func HoldingOf(ga *v1alpha1.GPUReservation, lifetime bool, cardMemory *resource.Quantity) (Holding, bool) {
	memory, ok := MemoryOf(ga, cardMemory)
	return Holding{Namespace: ga.Namespace, Name: ga.Name, Memory: memory, Lifetime: lifetime,
		Unpublished: meta.IsStatusConditionFalse(ga.Status.Conditions, v1alpha1.ConditionDevicePublished)}, ok
}

// Limits are the resolved limits of a team in a pool.
type Limits struct {
	// Team is the team's limit; nil: no limit.
	Team *resource.Quantity
	// Caps limit single namespaces, by namespace.
	Caps map[string]resource.Quantity
}

// Request is one reservation to be admitted.
type Request struct {
	Team, Pool, Namespace string
	Memory                resource.Quantity
}

// NamespaceUse is one namespace's holdings and cap.
type NamespaceUse struct {
	Namespace string
	Used      resource.Quantity
	Cap       *resource.Quantity
}

// Decision is the outcome of Check.
type Decision struct {
	Allowed bool
	// Reason is empty when allowed, else v1alpha1.ReasonOverQuota or v1alpha1.ReasonOverNamespaceCap
	// (Check), or v1alpha1.ReasonOverLifetimeLimit (LifetimeCheck).
	Reason string
	// Used and Limit are the team's figures for OverQuota and the
	// namespace's for OverNamespaceCap; Used is before the request.
	Used  resource.Quantity
	Limit resource.Quantity
	// ByNamespace is the team's usage per namespace, largest first, then by name.
	ByNamespace []NamespaceUse
}

// Check decides one request against the holdings of the request's team in the
// request's pool (the request itself excluded). A request passes when the
// used memory plus the request does not exceed the limit: equal passes. The
// team limit is checked first, then the cap on the request's namespace. A nil
// limit passes; a limit of 0 refuses any request.
func Check(r Request, l Limits, held []Holding) Decision {
	used, _, by := Usage(l, held)
	d := Decision{Allowed: true, ByNamespace: by}
	if l.Team != nil && exceeds(used, r.Memory, *l.Team) {
		d.Allowed, d.Reason, d.Used, d.Limit = false, v1alpha1.ReasonOverQuota, used, l.Team.DeepCopy()
		return d
	}
	if c, ok := l.Caps[r.Namespace]; ok {
		// Usage lists every namespace that has a cap, so this one is there.
		var own resource.Quantity
		for _, n := range by {
			if n.Namespace == r.Namespace {
				own = n.Used
			}
		}
		if exceeds(own, r.Memory, c) {
			d.Allowed, d.Reason, d.Used, d.Limit = false, v1alpha1.ReasonOverNamespaceCap, own, c.DeepCopy()
		}
	}
	return d
}

// LifetimeCheck decides the activation of an approved Lifetime request: Check's
// arithmetic over the active Lifetime holdings only, against the team's
// lifetime limit (0 refuses). The reason of a refusal is OverLifetimeLimit.
func LifetimeCheck(r Request, limit resource.Quantity, held []Holding) Decision {
	var lifetime []Holding
	for _, h := range held {
		if h.Lifetime {
			lifetime = append(lifetime, h)
		}
	}
	d := Check(r, Limits{Team: &limit}, lifetime)
	if !d.Allowed {
		d.Reason = v1alpha1.ReasonOverLifetimeLimit
	}
	return d
}

// UnpublishedWait decides a request Check refused (d): when it would pass
// without the holdings flagged Unpublished, it is over only because of them
// and waits instead of failing (decision 71). They still count, so it is
// admitted only once Check passes with them: a node that comes back with
// their devices never takes the team past its limit. msg names the
// requester's namespace's (the user may delete those); those of the team's
// other namespaces are only counted, with their memory, per namespace.
func UnpublishedWait(d Decision, r Request, l Limits, held []Holding) (msg string, wait bool) {
	var live []Holding
	var names []string
	var memory resource.Quantity
	others := map[string]*NamespaceUse{}
	counts := map[string]int{}
	for _, h := range held {
		if !h.Unpublished {
			live = append(live, h)
			continue
		}
		// Only those that count against the limit refused: the team's, or
		// the namespace's for its cap.
		switch {
		case h.Namespace == r.Namespace:
			names = append(names, h.Namespace+"/"+h.Name)
			memory.Add(h.Memory)
		case d.Reason == v1alpha1.ReasonOverQuota:
			if others[h.Namespace] == nil {
				others[h.Namespace] = &NamespaceUse{Namespace: h.Namespace}
			}
			others[h.Namespace].Used.Add(h.Memory)
			counts[h.Namespace]++
			memory.Add(h.Memory)
		}
	}
	if (len(names) == 0 && len(others) == 0) || !Check(r, l, live).Allowed {
		return "", false
	}
	slices.Sort(names)
	if more := len(names) - maxListed; more > 0 {
		names = append(names[:maxListed], fmt.Sprintf("and %d more", more))
	}
	over := fmt.Sprintf("team %s holds %s of its GPU quota of %s in pool %s", r.Team, d.Used.String(),
		d.Limit.String(), r.Pool)
	if d.Reason == v1alpha1.ReasonOverNamespaceCap {
		over = fmt.Sprintf("namespace %s holds %s of its cap of %s in pool %s (team %s)", r.Namespace,
			d.Used.String(), d.Limit.String(), r.Pool, r.Team)
	}
	var who []string
	if len(names) > 0 {
		who = append(who, "yours: "+strings.Join(names, ", "))
	}
	for _, ns := range slices.Sorted(maps.Keys(others)) {
		who = append(who, fmt.Sprintf("%d in namespace %s (%s)", counts[ns], ns, others[ns].Used.String()))
	}
	if len(who) > maxListed {
		who = append(who[:maxListed], fmt.Sprintf("and %d more namespaces", len(who)-maxListed))
	}
	return fmt.Sprintf("%s, and %s of it is held by reservations whose device is no longer published "+
		"(their node is gone, or a re-cut or a card fault): %s. They count until they are deleted or expire. "+
		"This request of %s may go ahead by itself once they no longer hold it; "+
		"delete the ones in your namespace to free the quota now.",
		over, memory.String(), strings.Join(who, "; "), r.Memory.String()), true
}

func exceeds(used, request, limit resource.Quantity) bool {
	used = used.DeepCopy()
	used.Add(request)
	return used.Cmp(limit) > 0
}

// Usage is the arithmetic of Check for status, metrics and the portal: the
// team's total, whether it is over its limit (strictly: at the limit is not),
// and the usage per namespace, largest first then by name. It lists the
// namespaces that hold memory and those that have a cap.
func Usage(l Limits, held []Holding) (used resource.Quantity, over bool, by []NamespaceUse) {
	per := map[string]*resource.Quantity{}
	for ns := range l.Caps {
		per[ns] = &resource.Quantity{}
	}
	for _, h := range held {
		used.Add(h.Memory)
		if per[h.Namespace] == nil {
			per[h.Namespace] = &resource.Quantity{}
		}
		per[h.Namespace].Add(h.Memory)
	}
	for ns, u := range per {
		n := NamespaceUse{Namespace: ns, Used: *u}
		if c, ok := l.Caps[ns]; ok {
			n.Cap = &c
		}
		by = append(by, n)
	}
	slices.SortFunc(by, func(a, b NamespaceUse) int {
		return cmp.Or(b.Used.Cmp(a.Used), cmp.Compare(a.Namespace, b.Namespace))
	})
	return used, l.Team != nil && used.Cmp(*l.Team) > 0, by
}

// Message says why the request was refused, in canonical quantities. It is
// empty for an allowed decision.
func (d Decision) Message(r Request) string {
	after := d.Used.DeepCopy()
	after.Add(r.Memory)
	switch d.Reason {
	case v1alpha1.ReasonOverQuota:
		return fmt.Sprintf("team %s is over its GPU quota in pool %s: it holds %s of %s%s; "+
			"this request of %s would bring it to %s. "+
			"No reservation is queued for quota: release one, or ask an administrator to "+
			"raise the quota, then request again.",
			r.Team, r.Pool, d.Used.String(), d.Limit.String(), d.breakdown(), r.Memory.String(), after.String())
	case v1alpha1.ReasonOverNamespaceCap:
		return fmt.Sprintf("namespace %s is capped at %s in pool %s by team %s: it holds %s; "+
			"this request of %s would bring it to %s.",
			r.Namespace, d.Limit.String(), r.Pool, r.Team, d.Used.String(), r.Memory.String(), after.String())
	case v1alpha1.ReasonOverLifetimeLimit:
		return fmt.Sprintf("team %s is at its lifetime limit in pool %s: active Lifetime reservations hold %s of %s; "+
			"this one of %s would bring them to %s. It keeps running as Timed until an administrator raises the limit "+
			"or another Lifetime is released.",
			r.Team, r.Pool, d.Used.String(), d.Limit.String(), r.Memory.String(), after.String())
	}
	return ""
}

// breakdown is " (ns 20Gi, ...)" of the namespaces that hold memory, at most
// maxListed, then "and N more"; empty when none holds any.
func (d Decision) breakdown() string {
	var parts []string
	for _, n := range d.ByNamespace {
		if !n.Used.IsZero() {
			parts = append(parts, n.Namespace+" "+n.Used.String())
		}
	}
	if len(parts) == 0 {
		return ""
	}
	if more := len(parts) - maxListed; more > 0 {
		parts = append(parts[:maxListed], fmt.Sprintf("and %d more", more))
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// MemoryOf is what a reservation counts against the quota: spec.memory for a
// slice, or the number of whole cards (absent: one) times cardMemory, the
// whole-card size every card of the pool shares (Rule 2: from the slices).
// ok is false for whole cards when cardMemory is nil: not known.
func MemoryOf(ga *v1alpha1.GPUReservation, cardMemory *resource.Quantity) (resource.Quantity, bool) {
	n, whole := ga.Spec.WholeCards()
	if !whole {
		return ga.Spec.SliceSize(), true
	}
	if cardMemory == nil {
		return resource.Quantity{}, false
	}
	m := cardMemory.DeepCopy()
	m.Mul(int64(n))
	return m, true
}

// HeldByStatus says whether a reservation holds memory, judged from its
// status alone, for readers that cannot see claims (the portal): Reserved,
// Expired, Releasing, or Pending with the reason WaitingForAllocation,
// Unschedulable or PodRejected (the claim exists).
func HeldByStatus(ga *v1alpha1.GPUReservation) bool {
	switch ga.Status.Phase {
	case v1alpha1.PhaseReserved, v1alpha1.PhaseExpired, v1alpha1.PhaseReleasing:
		return true
	case v1alpha1.PhasePending:
		c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
		return c != nil && slices.Contains([]string{
			v1alpha1.ReasonWaitingForAllocation, v1alpha1.ReasonUnschedulable, v1alpha1.ReasonPodRejected,
		}, c.Reason)
	}
	return false
}
