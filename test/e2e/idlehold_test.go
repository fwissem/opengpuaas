package e2e

// Shared with idlehold_unit_test.go, so that what proves that an unused GPU
// stays reserved is tested offline.
import (
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// unreleased returns an error unless the reservation is Reserved, not being
// deleted, billed, and without any date of a stop, a release or a deletion.
func unreleased(g *v1alpha1.GPUReservation) error {
	st := &g.Status
	if !g.DeletionTimestamp.IsZero() || st.Phase != v1alpha1.PhaseReserved || st.DeleteAfter != nil || st.PodsStopAt != nil || st.BillingPausedAt != nil ||
		st.Usage != nil && st.Usage.ReleaseAt != nil || meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionIdleReleaseScheduled) != nil ||
		meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionExpired) {
		return fmt.Errorf("%s: phase %s, deletion %v, deleteAfter %v, podsStopAt %v, billingPausedAt %v, usage %+v, conditions %+v; want it Reserved with no release",
			g.Name, st.Phase, g.DeletionTimestamp, st.DeleteAfter, st.PodsStopAt, st.BillingPausedAt, st.Usage, st.Conditions)
	}
	return nil
}

// idleAfter returns an error unless the GPU was seen unused by a reading later
// than deadline: the flag of a controller that reads no more proves nothing.
func idleAfter(g *v1alpha1.GPUReservation, deadline time.Time) error {
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionIdle)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonNoActivity {
		return fmt.Errorf("condition Idle %+v", c)
	}
	if u := g.Status.Usage; u == nil || u.SampledAt == nil || !u.SampledAt.After(deadline) {
		return fmt.Errorf("no reading after %s: %+v", deadline.UTC().Format(time.TimeOnly), u)
	}
	return nil
}

// idleLifeEnd is how long the reservation of TestIdleFlag lasts by its own end. A
// product that releases plans nothing for one that ends before its date, so the end
// must lie behind every step.
const idleLifeEnd = 2 * time.Hour

// idleWatch watches an unused reservation until two readings of its GPU lie behind
// the time at which a release would have come: a product that releases does it at a
// reading, so the time alone proves nothing.
type idleWatch struct {
	until       time.Time     // a release would have come by then
	apart       time.Duration // readings further apart than this are two
	release     string        // the stored setting of the release, all the time
	lifetime    string        // what is asked, the reason of the condition Lifetime, all the time; "" for none asked
	first, last time.Time     // the readings after until
}

// look judges one look at the reservation. fine is its history, read before it;
// nil: the readings are those of its status, as the simulated source makes one
// appear at once. release is the stored setting now. It reports whether the watch is
// over, and is an error when the reservation is released, or to be, or no longer called
// idle, and when what the step is about does not stand: the setting, the request or its
// approval, and a normal end far enough behind, as nothing is released shortly before it.
func (w *idleWatch) look(g *v1alpha1.GPUReservation, fine *v1alpha1.UsageSeries, release string) (bool, error) {
	if err := unreleased(g); err != nil {
		return false, err
	}
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionIdle)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonNoActivity || g.Status.Usage == nil {
		return false, fmt.Errorf("condition Idle %+v, usage %+v; want it idle all the time", c, g.Status.Usage)
	}
	if !sameSetting(release, w.release) {
		return false, fmt.Errorf("the stored release is %q, want %q all the time", release, w.release)
	}
	if err := lifetimeIs(g, w.lifetime); err != nil {
		return false, err
	}
	if fine == nil {
		if at := g.Status.Usage.SampledAt; at != nil {
			w.saw(at.Time)
		}
	} else {
		for i, used := range fine.UtilizationPercent {
			if used == 0 {
				w.saw(slotStart(fine, i))
			}
		}
	}
	if end := g.Status.ExpiresAt; end != nil && (!end.After(w.until) || !end.After(w.last)) {
		return false, fmt.Errorf("its own end %s lies within the step until %s", end, w.until)
	}
	return w.last.Sub(w.first) > w.apart, nil
}

// lifetimeIs is an error unless the request, its approval and the condition Lifetime all
// say the same as the reason: none asked, one that waits for its approval, or an approved one.
func lifetimeIs(g *v1alpha1.GPUReservation, reason string) error {
	asked, a := g.Spec.Kind == v1alpha1.KindLifetime, g.Spec.Approval
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionLifetime)
	right := false
	switch reason {
	case "":
		right = !asked && a == nil && c == nil
	case v1alpha1.ReasonAwaitingApproval:
		right = asked && a == nil && c != nil && c.Status == metav1.ConditionFalse && c.Reason == reason
	case v1alpha1.ReasonLifetimeActive:
		right = asked && a != nil && a.Decision == v1alpha1.DecisionApproved && c != nil && c.Status == metav1.ConditionTrue && c.Reason == reason
	}
	if !right {
		return fmt.Errorf("the kind is %q, the approval %+v and the condition Lifetime %+v, want what %q means all the time", g.Spec.Kind, a, c, reason)
	}
	return nil
}

func (w *idleWatch) saw(at time.Time) {
	if !at.After(w.until) {
		return
	}
	if w.first.IsZero() {
		w.first = at
	}
	w.last = at
}

// holding names what a reservation of one device holds: itself, its present
// claim with the device, and the running pod that uses it. Two equal answers
// mean that none was replaced meanwhile.
func holding(g *v1alpha1.GPUReservation, claim *resourcev1.ResourceClaim, pod *corev1.Pod) (string, error) {
	switch {
	case claim.Name != g.Status.ClaimName:
		return "", fmt.Errorf("claim %s, the reservation has %q", claim.Name, g.Status.ClaimName)
	case !claim.DeletionTimestamp.IsZero():
		return "", fmt.Errorf("claim %s is being deleted", claim.Name)
	case claim.Status.Allocation == nil || len(claim.Status.Allocation.Devices.Results) != 1:
		return "", fmt.Errorf("claim %s: allocation %+v, want one device", claim.Name, claim.Status.Allocation)
	}
	d := claim.Status.Allocation.Devices.Results[0]
	if d.Device == "" || d.Device != g.Status.Device {
		return "", fmt.Errorf("claim %s has device %q, the reservation %q", claim.Name, d.Device, g.Status.Device)
	}
	if pod.UID == "" || pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() {
		return "", fmt.Errorf("pod %s %q: phase %s, deletion %v; want it running", pod.Name, pod.UID, pod.Status.Phase, pod.DeletionTimestamp)
	}
	if !slices.ContainsFunc(claim.Status.ReservedFor, func(r resourcev1.ResourceClaimConsumerReference) bool {
		return r.Resource == "pods" && r.UID == pod.UID
	}) {
		return "", errors.New("the claim is not reserved for pod " + pod.Name)
	}
	return fmt.Sprintf("reservation %s until %s, claim %s with %s/%s/%s, pod %s",
		g.UID, g.Status.ExpiresAt, claim.UID, d.Driver, d.Pool, d.Device, pod.UID), nil
}
