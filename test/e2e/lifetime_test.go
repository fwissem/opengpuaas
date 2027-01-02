//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Lifetime reservations (step 7k3, docs/architecture.md section 5): a
// Lifetime request runs as Timed until an administrator approves it and it
// fits its team's lifetime limit in the pool; then it never expires.

// lifetimeRequest is a Lifetime request of 20Gi on the first pool by the
// kubeconfig user: nobody decides a request that names no requester.
func lifetimeRequest(t *testing.T, ns, name string) *v1alpha1.GPUReservation {
	t.Helper()
	ga := newAssignment(ns, name)
	ga.Spec.Kind, ga.Spec.Requester = v1alpha1.KindLifetime, clusterAdminName(t)
	return ga
}

// lifetimePool is a team's lifetime limit on the first pool.
func lifetimePool(limit string) v1alpha1.TeamPool {
	l := resource.MustParse(limit)
	return v1alpha1.TeamPool{Pool: firstPool(), LifetimeLimit: &l}
}

// clusterAdminName is the kubeconfig user's name, a cluster administrator.
func clusterAdminName(t *testing.T) string {
	t.Helper()
	review := &authenticationv1.SelfSubjectReview{}
	if err := k8sClient.Create(opCtx(t), review); err != nil {
		t.Fatalf("who is the kubeconfig user: %v", err)
	}
	return review.Status.UserInfo.Username
}

// approveAs approves the request as c, the client of the user by: an approval
// names its author (gpureservation-static-policy, rule f2).
func approveAs(t *testing.T, c client.Client, by string, ga *v1alpha1.GPUReservation, opts ...client.UpdateOption) error {
	t.Helper()
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(opCtx(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
			return err
		}
		cur.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: by}
		return c.Update(opCtx(t), &cur, opts...)
	})
}

// approveAsClusterAdmin approves the request with oc as a second cluster
// administrator: the kubeconfig user made it, and nobody decides his own
// (rule f3).
func approveAsClusterAdmin(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	const second = "e2e-second-admin"
	if err := approveAs(t, clientAs(t, second, "system:masters"), second, ga); err != nil {
		t.Fatalf("approve %s as %s: %v", ga.Name, second, err)
	}
}

// waitActive waits until the reservation is an active Lifetime: Reserved,
// with no expiry.
func waitActive(t *testing.T, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	t.Helper()
	return waitForAssignment(t, ga, 2*time.Minute, ga.Name+" LifetimeActive, Reserved, no expiry", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive) &&
			g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt == nil
	})
}

// TestLifetimeWaitsForApproval: a Lifetime request is reserved with an
// expiry and stays AwaitingApproval while nobody decides; the cluster
// administrator who made it cannot approve it with oc; approved by another
// one within the team's lifetime limit, it loses its expiry.
func TestLifetimeWaitsForApproval(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	team := newTeam(t, "lt-wait")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, lifetimePool(card.first.times(2)))
	ga := lifetimeRequest(t, ns, "requested")
	reserved(t, ga)
	waitForAssignment(t, ga, time.Minute, "AwaitingApproval with an expiry", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval) &&
			g.Status.ExpiresAt != nil
	})
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(pollInterval) {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(opCtx(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
			t.Fatal(err)
		}
		if !condition(&cur, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval) ||
			cur.Status.ExpiresAt == nil {
			t.Fatalf("an undecided request changed: Lifetime %q, expiresAt %v", conditionMessage(&cur, v1alpha1.ConditionLifetime),
				cur.Status.ExpiresAt)
		}
	}
	wantPolicyDenial(t, "a cluster administrator approves his own Lifetime",
		approveAs(t, k8sClient, clusterAdminName(t), ga, client.DryRunAll),
		"You requested this reservation. Another administrator must decide.")
	approveAsClusterAdmin(t, ga)
	waitActive(t, ga)
}

// TestLifetimeBeyondTeamLimit: with a lifetime limit of 20Gi and one active
// Lifetime, a second approved request stays Timed (OverLifetimeLimit, its
// expiry unchanged); the limit raised to 40Gi activates it.
func TestLifetimeBeyondTeamLimit(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	team := newTeam(t, "lt-limit")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, lifetimePool(card.first.slice))
	first := lifetimeRequest(t, ns, "first")
	reserved(t, first)
	approveAsClusterAdmin(t, first)
	waitActive(t, first)

	second := lifetimeRequest(t, ns, "second")
	before := reserved(t, second)
	approveAsClusterAdmin(t, second)
	got := waitForAssignment(t, second, 2*time.Minute, "OverLifetimeLimit", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonOverLifetimeLimit)
	})
	if msg := conditionMessage(got, v1alpha1.ConditionLifetime); !strings.Contains(msg, "lifetime limit in pool "+firstPool()) {
		t.Errorf("OverLifetimeLimit message %q does not name the pool's lifetime limit", msg)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || !got.Status.ExpiresAt.Equal(before.Status.ExpiresAt) {
		t.Errorf("over the limit: phase %s, expiresAt %v, want Reserved with the expiry %v", got.Status.Phase,
			got.Status.ExpiresAt, before.Status.ExpiresAt)
	}

	setTeamPools(t, team, lifetimePool(card.first.times(2)))
	waitActive(t, second)
}

// TestLifetimeNeverExpires: an active Lifetime whose duration is shortened to
// a second outlives the deployed grace (one minute): still Reserved, no
// expiry, not deleted.
func TestLifetimeNeverExpires(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	grace := deployedExpiryGrace(t)
	if grace > maxE2EGrace {
		t.Fatalf("the controller runs with --expiry-grace=%s, this test needs at most %s: add --expiry-grace=1m to the controller's arguments in the overlay you deploy from before running the suite", grace, maxE2EGrace)
	}
	team := newTeam(t, "lt-forever")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, lifetimePool(card.first.slice))
	ga := lifetimeRequest(t, ns, "forever")
	reserved(t, ga)
	approveAsClusterAdmin(t, ga)
	waitActive(t, ga)

	shortened := time.Now()
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(opCtx(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
			return err
		}
		cur.Spec.Duration = &metav1.Duration{Duration: time.Second}
		return k8sClient.Update(opCtx(t), &cur)
	})
	if err != nil {
		t.Fatalf("shorten the duration: %v", err)
	}
	// Treated as Timed, it would be Expired with its deletion date published
	// within seconds and deleted one grace later: the window is the grace plus
	// the slack of a few polls; each poll checks it is still there and not
	// being deleted, instead of one sleep. Other read errors (a timeout, a
	// 5xx) do not fail the test: the next poll reads again.
	var lastErr error
	for end := shortened.Add(grace + releaseSlack); time.Now().Before(end); time.Sleep(pollInterval) {
		var cur v1alpha1.GPUReservation
		err := k8sClient.Get(opCtx(t), client.ObjectKeyFromObject(ga), &cur)
		switch {
		case apierrors.IsNotFound(err):
			t.Fatalf("an active Lifetime with a one-second duration was deleted (last read error: %v)", lastErr)
		case err != nil:
			lastErr = err
		case !cur.DeletionTimestamp.IsZero():
			t.Fatalf("an active Lifetime with a one-second duration is being deleted since %s", cur.DeletionTimestamp)
		}
	}
	got := waitActive(t, ga)
	if got.Status.DeleteAfter != nil || !condition(got, v1alpha1.ConditionExpired, metav1.ConditionFalse, v1alpha1.ReasonNoExpiry) {
		t.Errorf("after the grace: deleteAfter %v, Expired %q, want none and NoExpiry", got.Status.DeleteAfter,
			conditionMessage(got, v1alpha1.ConditionExpired))
	}
}

// TestUserCannotApproveOwnLifetime: alice, with edit in her namespace, may
// request Lifetime but neither approve her request nor create one approved;
// the policy's message names the rule.
func TestUserCannotApproveOwnLifetime(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	ns := newTestNamespace(t, "lt-self")
	joinTeam(t, ns)
	grantEdit(t, ns)
	alice := userClient(t)
	const denial = "only an administrator approves or refuses a Lifetime request"
	approval := &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: testUser}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	approved := lifetimeRequest(t, ns, "pre-approved")
	approved.Spec.Requester, approved.Spec.Approval = testUser, approval
	wantPolicyDenial(t, "alice creates an approved Lifetime", alice.Create(ctx, approved, client.DryRunAll), denial)

	ga := lifetimeRequest(t, ns, "own")
	ga.Spec.Requester = testUser
	if err := alice.Create(ctx, ga); err != nil {
		t.Fatalf("alice requests a Lifetime: %v", err)
	}
	t.Cleanup(func() { deleteAssignment(t, ga) })
	// The controller writes the status of a fresh request at the same time:
	// re-read on a conflict so that the update reaches the admission policy.
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
			return err
		}
		cur.Spec.Approval = approval
		return alice.Update(ctx, &cur, client.DryRunAll)
	})
	wantPolicyDenial(t, "alice approves her own Lifetime", err, denial)
}
