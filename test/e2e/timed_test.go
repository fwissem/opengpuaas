//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// heldDurationAnchor finds the expected start independently of the expiry,
// on a freshly Reserved Timed reservation, using the installed policy and
// the controller's first Reserved duration anchor. Capture it before changing
// duration. TestDurationByThisNodesClock checks its independent clock selection.
func heldDurationAnchor(t *testing.T, ga *v1alpha1.GPUReservation) time.Time {
	t.Helper()
	mode, _ := paramValue(t, "reservationDurationFrom")
	switch mode {
	case "", "Creation":
		if ga.Status.ReservedAt != nil {
			t.Fatalf("reservation %s has a first-hold duration anchor with mode %q", ga.Name, mode)
		}
		return ga.CreationTimestamp.Time
	case "Reserved":
		for _, c := range ga.Status.Conditions {
			if c.Type == v1alpha1.ConditionReserved && c.Status == metav1.ConditionTrue {
				if ga.Status.ReservedAt == nil || ga.Status.ReservedAt.IsZero() || c.LastTransitionTime.IsZero() {
					t.Fatalf("reservation %s: reservedAt %v, first Reserved condition %v, creation %v", ga.Name, ga.Status.ReservedAt, c.LastTransitionTime, ga.CreationTimestamp)
				}
				return ga.Status.ReservedAt.Time
			}
		}
		t.Fatalf("reservation %s has no True Reserved condition", ga.Name)
	default:
		t.Fatalf("unexpected reservationDurationFrom %q", mode)
	}
	return time.Time{} // unreachable after Fatalf
}

// setTimed sets the Timed default and maximum of level default, the default
// first so that the controller never reads a default above the maximum;
// setParam restores both when the test ends.
func setTimed(t *testing.T, def, maximum string) {
	t.Helper()
	setParam(t, "timedDefault.default", def)
	setParam(t, "timedMaximum.default", maximum)
}

// setDuration sets spec.duration of ga as c, retried on a conflict (the
// controller writes the object too).
func setDuration(ctx context.Context, c client.Client, ga *v1alpha1.GPUReservation, d time.Duration, opts ...client.UpdateOption) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
			return err
		}
		cur.Spec.Duration = &metav1.Duration{Duration: d}
		return c.Update(ctx, &cur, opts...)
	})
}

// waitDenied retries the update do until the policy, which reads its
// parameters through an informer, refuses it with want.
func waitDenied(t *testing.T, what string, do func(context.Context) error, want string) {
	t.Helper()
	poll(t, time.Minute, what, func(ctx context.Context) (bool, string) {
		err := do(ctx)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), want), fmt.Sprint(err)
	})
}

// timedReservation creates a reservation of d as alice in a new namespace
// of her own team at level default and waits for its end date.
func timedReservation(t *testing.T, prefix string, d time.Duration) (client.Client, *v1alpha1.GPUReservation, *v1alpha1.GPUReservation) {
	t.Helper()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, prefix)
	joinTeam(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)
	ga := newAssignment(ns, "timed")
	ga.Spec.Duration = &metav1.Duration{Duration: d}
	if err := alice.Create(opCtx(t), ga); err != nil {
		t.Fatalf("create a %s reservation as %s: %v", d, testUser, err)
	}
	t.Cleanup(func() { deleteAssignment(t, ga) })
	got := waitForAssignment(t, ga, 2*time.Minute, "Reserved with an end date", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil && condition(g, v1alpha1.ConditionDurationAllowed, metav1.ConditionTrue, v1alpha1.ReasonWithinMaximum)
	})
	return alice, ga, got
}

// TestTimedExtensionStopsAtMaximum (decision 25, "extension stops at the
// maximum"): with timedMaximum.default at 4h, a 1h Timed reservation is
// extended to 4h (admitted, the end date moves) and 5h is refused with a
// message naming the level and 4h.
func TestTimedExtensionStopsAtMaximum(t *testing.T) {
	setTimed(t, "1h", "4h")
	alice, ga, first := timedReservation(t, "timed-ext", time.Hour)

	if err := setDuration(opCtx(t), alice, ga, 4*time.Hour); err != nil {
		t.Fatalf("extend to 4h: %v", err)
	}
	want := heldDurationAnchor(t, first).Add(4 * time.Hour)
	waitForAssignment(t, ga, time.Minute, "the end date at the duration start + 4h", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
	})
	waitDenied(t, "an extension to 5h", func(ctx context.Context) error {
		return setDuration(ctx, alice, ga, 5*time.Hour, client.DryRunAll)
	}, "spec.duration 5h0m0s exceeds the maximum of level default (4h; the default is 1h): request at most 4h in total")
}

// TestLevelMaximumLoweredKeepsEndDate (decision 20): a 4h reservation keeps
// its end date when the maximum of its level is lowered to 2h, with
// DurationAllowed False; an extension is refused and a shortening admitted.
func TestLevelMaximumLoweredKeepsEndDate(t *testing.T) {
	alice, ga, first := timedReservation(t, "timed-low", 4*time.Hour)

	setTimed(t, "1h", "2h")
	got := waitForAssignment(t, ga, 2*time.Minute, "DurationAllowed False, MaximumLowered", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionDurationAllowed, metav1.ConditionFalse, v1alpha1.ReasonMaximumLowered)
	})
	if !got.Status.ExpiresAt.Equal(first.Status.ExpiresAt) || got.Status.Phase == v1alpha1.PhaseExpired {
		t.Errorf("after the maximum was lowered: phase %s, expiresAt %s; want the end date %s kept",
			got.Status.Phase, got.Status.ExpiresAt, first.Status.ExpiresAt)
	}
	waitDenied(t, "an extension to 5h above the lowered maximum", func(ctx context.Context) error {
		return setDuration(ctx, alice, ga, 5*time.Hour, client.DryRunAll)
	}, "exceeds the maximum of level default (2h")
	if err := setDuration(opCtx(t), alice, ga, 3*time.Hour); err != nil {
		t.Fatalf("a shortening to 3h above the lowered maximum: %v", err)
	}
	want := heldDurationAnchor(t, first).Add(3 * time.Hour)
	waitForAssignment(t, ga, time.Minute, "the shortening applied", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(want)
	})
}
