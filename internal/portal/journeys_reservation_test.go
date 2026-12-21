package portal

import (
	"fmt"
	"testing"
	"time"

	v1alpha1 "github.com/fwissem/opengpuaas/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestJourneyReservation(t *testing.T) {
	s := newTestServer(t)
	fx := map[string]string{"namespace": "team-b", "reservation": "ci-reservation"}
	seedJourneyReservation(s, fx)
	a := s.kube.get(fx["namespace"], fx["reservation"])
	if a == nil || a.Status.Phase != v1alpha1.PhaseReserved || len(a.Status.Conditions) != 1 {
		t.Fatal("missing reserved status")
	}
	c := a.Status.Conditions[0]
	if c.Type != v1alpha1.ConditionReserved || c.Reason != v1alpha1.ReasonReserved || c.Status != metav1.ConditionTrue || c.Message != fmt.Sprintf("claim %s is reserved, device %s", a.Status.ClaimName, a.Status.Device) {
		t.Error("wrong reservation condition")
	}
	verifyJourneyHours(1)(t, s, fx)
}

func seedJourneyReservation(s testServer, fx map[string]string) {
	now := time.Now().UTC().Truncate(time.Second)
	a := reservedAssignment(fx["namespace"], fx["reservation"], now, now.Add(time.Hour))
	a.Status = v1alpha1.GPUReservationStatus{}
	s.kube.put(a)
	syncJourneyReservations(s, false)
}

func verifyJourneyHours(hours int) func(*testing.T, testServer, map[string]string) {
	return func(t *testing.T, s testServer, fx map[string]string) {
		a := s.kube.get(fx["namespace"], fx["reservation"])
		if a == nil || a.Status.ExpiresAt == nil || !a.Status.ExpiresAt.Time.Equal(a.CreationTimestamp.Add(time.Duration(hours)*time.Hour)) {
			t.Errorf("want expiry %d hours after creation", hours)
		}
	}
}

// Reflect completed writes before the browser follows the redirect. Keep
// other namespaces' inventory fixtures separate from the user's objects.
func syncJourneyReservations(s testServer, full bool) {
	k := s.kube
	k.mu.Lock()
	defer k.mu.Unlock()
	s.invr.mu.Lock()
	defer s.invr.mu.Unlock()
	held := s.invr.assignments[:0]
	for _, a := range s.invr.assignments {
		if a.Namespace != "team-b" {
			held = append(held, a)
		}
	}
	for _, a := range k.assignments {
		if a.UID == "" {
			a.UID = k.newUID()
			a.ResourceVersion = "1"
		}
		if a.CreationTimestamp.IsZero() {
			a.CreationTimestamp = metav1.NewTime(time.Now().UTC().Truncate(time.Second))
		}
		if a.Status.Phase == "" {
			if full {
				a.Status = waitingAssignment(s, a.Name, 1, 1).Status
			} else {
				a.Status = reservedAssignment(a.Namespace, a.Name, a.CreationTimestamp.Time, a.CreationTimestamp.Add(time.Hour)).Status
				a.Status.Consumers = nil
				a.Status.ResourcePool = "node-a"
				a.Status.Team = a.Namespace
				a.Status.Conditions[0].Message = fmt.Sprintf("claim %s is reserved, device %s", a.Status.ClaimName, a.Status.Device)
			}
		}
		if a.Spec.Duration != nil {
			at := metav1.NewTime(a.CreationTimestamp.Add(a.Spec.Duration.Duration))
			// The fake API advances resourceVersion only. A changed duration
			// also invalidates forms holding the previous generation.
			if a.Status.ExpiresAt != nil && !a.Status.ExpiresAt.Equal(&at) {
				a.Generation++
			}
			a.Status.ExpiresAt = &at
		}
		held = append(held, *a.DeepCopy())
	}
	s.invr.assignments = held
}
