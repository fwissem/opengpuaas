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
// deleted, and without any date of a stop, a release or a deletion.
func unreleased(g *v1alpha1.GPUReservation) error {
	st := &g.Status
	if !g.DeletionTimestamp.IsZero() || st.Phase != v1alpha1.PhaseReserved || st.DeleteAfter != nil || st.PodsStopAt != nil ||
		st.Usage != nil && st.Usage.ReleaseAt != nil || meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionIdleReleaseScheduled) != nil ||
		meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionExpired) {
		return fmt.Errorf("%s: phase %s, deletion %v, deleteAfter %v, podsStopAt %v, usage %+v, conditions %+v; want it Reserved with no release",
			g.Name, st.Phase, g.DeletionTimestamp, st.DeleteAfter, st.PodsStopAt, st.Usage, st.Conditions)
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
