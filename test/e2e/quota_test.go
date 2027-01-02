//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The team quota of step 6 (docs/architecture.md section 5): a team's limit
// per pool, shared by its namespaces, set on the GPUPool (teamQuota) or the
// team's GPUTeam (spec.pools), decided by the controller alone.

// newTeam is a team value no other test uses, so that team-wide settings
// never couple two tests.
func newTeam(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random suffix: %v", err)
	}
	return prefix + "-" + hex.EncodeToString(b)
}

// teamNamespaces creates n namespaces of the team.
func teamNamespaces(t *testing.T, team string, n int) []string {
	t.Helper()
	var out []string
	for range n {
		ns := newTestNamespace(t, team)
		labelTeam(t, ns, team)
		out = append(out, ns)
	}
	return out
}

// quotaPool is a team's setting for a pool: a quota ("" for none) and caps
// as namespace, memory pairs.
func quotaPool(pool, quota string, caps ...string) v1alpha1.TeamPool {
	tp := v1alpha1.TeamPool{Pool: pool}
	if quota != "" {
		q := resource.MustParse(quota)
		tp.Quota = &q
	}
	for i := 0; i+1 < len(caps); i += 2 {
		tp.NamespaceCaps = append(tp.NamespaceCaps, v1alpha1.NamespaceCap{Namespace: caps[i],
			Memory: resource.MustParse(caps[i+1])})
	}
	return tp
}

// setTeamPools sets spec.pools of the team's GPUTeam as a cluster
// administrator does with oc, creating the object when it is missing. The
// cleanup deletes an object it created and restores the pools of one that
// existed.
func setTeamPools(t *testing.T, team string, pools ...v1alpha1.TeamPool) {
	t.Helper()
	ctx := opCtx(t)
	var gt v1alpha1.GPUTeam
	err := k8sClient.Get(ctx, client.ObjectKey{Name: team}, &gt)
	if apierrors.IsNotFound(err) {
		gt = v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team}, Spec: v1alpha1.GPUTeamSpec{Team: team,
			Enabled: true, Pools: pools}}
		if err := k8sClient.Create(ctx, &gt); err != nil {
			t.Fatalf("create GPUTeam %s: %v", team, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := k8sClient.Delete(ctx,
				&v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team}}); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete GPUTeam %s: %v", team, err)
			}
		})
		return
	}
	if err != nil {
		t.Fatalf("get GPUTeam %s: %v", team, err)
	}
	previous := gt.Spec.Pools
	update := func(ctx context.Context, pools []v1alpha1.TeamPool) error {
		return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			var cur v1alpha1.GPUTeam
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: team}, &cur); err != nil {
				return err
			}
			cur.Spec.Pools = pools
			return k8sClient.Update(ctx, &cur)
		})
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := update(ctx, previous); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("restore the pools of GPUTeam %s: %v", team, err)
		}
	})
	if err := update(ctx, pools); err != nil {
		t.Fatalf("set the pools of GPUTeam %s: %v", team, err)
	}
}

// condition reports whether the reservation's condition has the status and
// reason.
func condition(g *v1alpha1.GPUReservation, typ string, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(g.Status.Conditions, typ)
	return c != nil && c.Status == status && c.Reason == reason
}

func conditionMessage(g *v1alpha1.GPUReservation, typ string) string {
	if c := meta.FindStatusCondition(g.Status.Conditions, typ); c != nil {
		return c.Message
	}
	return ""
}

// reserved creates the reservation and waits for it to be Reserved.
func reserved(t *testing.T, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	t.Helper()
	createAssignment(t, ga)
	return waitForAssignment(t, ga, 3*time.Minute, ga.Name+" Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}

// waitOverQuota waits for Failed with reason OverQuota and a message holding
// every part.
func waitOverQuota(t *testing.T, ga *v1alpha1.GPUReservation, parts ...string) {
	t.Helper()
	waitRefused(t, ga, v1alpha1.ReasonOverQuota, parts...)
}

// waitRefused waits for Failed with the reason and a message holding every
// part.
func waitRefused(t *testing.T, ga *v1alpha1.GPUReservation, reason string, parts ...string) {
	t.Helper()
	what := ga.Name + " Failed " + reason + " with " + strings.Join(parts, " | ")
	waitForAssignment(t, ga, 2*time.Minute, what, func(g *v1alpha1.GPUReservation) bool {
		msg := conditionMessage(g, v1alpha1.ConditionReserved)
		for _, p := range parts {
			if !strings.Contains(msg, p) {
				return false
			}
		}
		return g.Status.Phase == v1alpha1.PhaseFailed && condition(g, v1alpha1.ConditionReserved,
			metav1.ConditionFalse, reason)
	})
}

// waitPoolNotOpen waits for Pending with reason PoolNotOpen.
func waitPoolNotOpen(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	waitForAssignment(t, ga, 2*time.Minute, ga.Name+" Pending PoolNotOpen", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && condition(g, v1alpha1.ConditionReserved,
			metav1.ConditionFalse, v1alpha1.ReasonPoolNotOpen)
	})
}

// renewHeld asks for a longer duration as the cluster administrator and
// waits until the controller has seen it and holds the renewal, with the
// condition typ saying so; the expiry does not move.
func renewHeld(t *testing.T, ga *v1alpha1.GPUReservation, typ string) {
	t.Helper()
	before := waitForAssignment(t, ga, time.Minute, "current state",
		func(*v1alpha1.GPUReservation) bool { return true })
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(opCtx(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
			return err
		}
		cur.Spec.Duration = &metav1.Duration{Duration: cur.Spec.Duration.Duration + time.Hour}
		return k8sClient.Update(opCtx(t), &cur)
	})
	if err != nil {
		t.Fatalf("renew %s: %v", ga.Name, err)
	}
	got := waitForAssignment(t, ga, 90*time.Second, "renewal held by "+typ, func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Generation > before.Generation &&
			strings.Contains(conditionMessage(g, typ), "renewal pending")
	})
	if !got.Status.ExpiresAt.Equal(before.Status.ExpiresAt) {
		t.Errorf("expiresAt of %s moved to %s while the renewal is held, want %s", ga.Name,
			got.Status.ExpiresAt, before.Status.ExpiresAt)
	}
}

// TestTeamQuotaSharedAcrossNamespaces: two namespaces of one team share its
// 40Gi on the first pool: 20Gi and 20Gi are reserved, a third 20Gi is Failed
// OverQuota naming both namespaces.
func TestTeamQuotaSharedAcrossNamespaces(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	team := newTeam(t, "tq-shared")
	nss := teamNamespaces(t, team, 2)
	setTeamPools(t, team, quotaPool(firstPool(), card.first.times(2)))
	reserved(t, newAssignment(nss[0], "first"))
	reserved(t, newAssignment(nss[1], "second"))
	third := newAssignment(nss[0], "third")
	createAssignment(t, third)
	waitOverQuota(t, third, "team "+team+" is over its GPU quota in pool "+firstPool(), nss[0]+" "+card.first.slice, nss[1]+" "+card.first.slice)
}

// TestTeamQuotaConcurrent: with a limit of 20Gi, two reservations created at
// once from two goroutines in two namespaces of the team: exactly one is
// Reserved, the other Failed OverQuota.
func TestTeamQuotaConcurrent(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	team := newTeam(t, "tq-race")
	nss := teamNamespaces(t, team, 2)
	setTeamPools(t, team, quotaPool(firstPool(), card.first.slice))
	gas := []*v1alpha1.GPUReservation{newAssignment(nss[0], "racer"), newAssignment(nss[1], "racer")}
	var wg sync.WaitGroup
	for _, ga := range gas {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := k8sClient.Create(ctx, ga); err != nil {
				t.Errorf("create %s/%s: %v", ga.Namespace, ga.Name, err)
			}
		})
	}
	wg.Wait()
	for _, ga := range gas {
		t.Cleanup(func() { deleteAssignment(t, ga) })
	}
	if t.Failed() {
		return
	}
	poll(t, 3*time.Minute, "one Reserved, one OverQuota", func(ctx context.Context) (bool, string) {
		var phases []string
		ok, refused := 0, 0
		for _, ga := range gas {
			var g v1alpha1.GPUReservation
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &g); err != nil {
				return false, err.Error()
			}
			phases = append(phases, string(g.Status.Phase))
			switch {
			case g.Status.Phase == v1alpha1.PhaseReserved:
				ok++
			case g.Status.Phase == v1alpha1.PhaseFailed && condition(&g, v1alpha1.ConditionReserved,
				metav1.ConditionFalse, v1alpha1.ReasonOverQuota):
				refused++
			}
		}
		return ok == 1 && refused == 1, fmt.Sprintf("phases %v", phases)
	})
}

// TestTeamDefaultsOverrideAndCap: a team without a GPUTeam takes the first
// pool's teamQuota of 20Gi, so its second request is refused; a GPUTeam
// override of 40Gi with a cap of 20Gi on one namespace refuses a new request
// there while another namespace of the team is admitted.
func TestTeamDefaultsOverrideAndCap(t *testing.T) {
	requireAssignmentAPI(t)
	team := newTeam(t, "tq-defaults")
	nss := teamNamespaces(t, team, 2)
	setPoolSpec(t, firstPool(), map[string]any{"teamQuota": card.first.slice})
	reserved(t, newAssignment(nss[0], "first"))
	second := newAssignment(nss[0], "second")
	createAssignment(t, second)
	waitOverQuota(t, second, "it holds "+card.first.slice+" of "+card.first.slice)

	setTeamPools(t, team, quotaPool(firstPool(), card.first.times(2), nss[0], card.first.slice))
	capped := newAssignment(nss[0], "capped")
	createAssignment(t, capped)
	waitRefused(t, capped, v1alpha1.ReasonOverNamespaceCap,
		"namespace "+nss[0]+" is capped at "+card.first.slice+" in pool "+firstPool()+" by team "+team)
	reserved(t, newAssignment(nss[1], "other"))
}

// TestDefaultPools: the dev cluster has three pools, so this is "one of three
// default" (open point O11): the others stay default. The second pool unmarked: a team without a
// GPUTeam waits PoolNotOpen there, and marking the pool default places it at
// once. Unmarked again, the reservation stays Reserved with
// PoolAccess=False/NotGranted and its renewal held; a grant (access On) for
// team X places X's request while team Y's waits.
func TestDefaultPools(t *testing.T) {
	requireAssignmentAPI(t)
	waitPublishedSizes(t)
	waitPoolBFree(t)
	nsY := newTestNamespace(t, "defpools-y")
	labelTeam(t, nsY)
	setPoolSpec(t, secondPool, map[string]any{"default": false})

	held := poolBAssignment(nsY, "waits", card.second.slice)
	createAssignment(t, held)
	waitPoolNotOpen(t, held)
	setPoolSpec(t, secondPool, map[string]any{"default": true})
	waitForAssignment(t, held, 3*time.Minute, "Reserved once the pool is default, PoolAccess=True",
		func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved && condition(g, v1alpha1.ConditionPoolAccess,
				metav1.ConditionTrue, v1alpha1.ReasonPoolOpen)
		})

	setPoolSpec(t, secondPool, map[string]any{"default": false})
	waitForAssignment(t, held, 90*time.Second, "still Reserved, PoolAccess=False/NotGranted",
		func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved && condition(g, v1alpha1.ConditionPoolAccess,
				metav1.ConditionFalse, v1alpha1.ReasonNotGranted)
		})
	renewHeld(t, held, v1alpha1.ConditionPoolAccess)

	teamX := newTeam(t, "defpools-x")
	nsX := teamNamespaces(t, teamX, 1)[0]
	setTeamPools(t, teamX, v1alpha1.TeamPool{Pool: secondPool, Access: v1alpha1.PoolAccessOn})
	reserved(t, poolBAssignment(nsX, "granted", card.second.slice))
	waiting := poolBAssignment(nsY, "not-granted", card.second.slice)
	createAssignment(t, waiting)
	waitPoolNotOpen(t, waiting)
}

// TestTeamPoolSwitches: the first pool switched off for a team refuses its
// new request at admission and flags its running reservation
// PoolAccess=False/SwitchedOff, whose renewal is refused; every pool off
// refuses both pools; switched back on, both are admitted. A team switched
// off entirely is TestTeamDisabled.
func TestTeamPoolSwitches(t *testing.T) {
	t.Parallel()
	s := newTeamScenario(t, "poolswitch")
	team := s.ns
	request := func(pool string) func(context.Context) error {
		return func(ctx context.Context) error {
			ga := newAssignment(s.ns, "second")
			if pool == secondPool {
				ga = poolBAssignment(s.ns, "second", card.second.slice)
			}
			ga.Spec.Requester = testUser
			return s.alice.Create(ctx, ga, client.DryRunAll)
		}
	}
	off := func(pool string) v1alpha1.TeamPool {
		return v1alpha1.TeamPool{Pool: pool, Access: v1alpha1.PoolAccessOff}
	}
	offMessage := func(pool string) string {
		return "pool " + pool + " is switched off for team " + team + " by an administrator"
	}

	setTeamPools(t, team, off(firstPool()))
	waitForAssignment(t, s.ga, 90*time.Second, "PoolAccess=False/SwitchedOff, still Reserved",
		func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseReserved && condition(g, v1alpha1.ConditionPoolAccess,
				metav1.ConditionFalse, v1alpha1.ReasonSwitchedOff)
		})
	denied(t, "new request on the pool switched off", request(firstPool()), offMessage(firstPool()))
	denied(t, "renewal on the pool switched off", s.renew, offMessage(firstPool()))
	allowed(t, "new request on the other pool", request(secondPool))

	var all []v1alpha1.TeamPool
	for _, p := range paramPools(t, policyParameters(t)) {
		all = append(all, off(p))
	}
	setTeamPools(t, team, all...)
	denied(t, "new request with every pool off", request(firstPool()), offMessage(firstPool()))
	denied(t, "new request on the other pool with every pool off", request(secondPool), offMessage(secondPool))

	setTeamPools(t, team)
	allowed(t, "new request once switched back on", request(firstPool()))
	allowed(t, "new request on the other pool once switched back on", request(secondPool))
	allowed(t, "renewal once switched back on", s.renew)
	s.release(t)
}

// TestQuotaLoweredKeepsRunning: two reservations held, the team's limit
// lowered below what it holds: both stay Reserved with
// WithinQuota=False/OverQuota, a renewal is held and a new request refused;
// the limit restored clears the flag.
func TestQuotaLoweredKeepsRunning(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	team := newTeam(t, "tq-lowered")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, quotaPool(firstPool(), card.first.times(2)))
	first := reserved(t, newAssignment(ns, "first"))
	second := reserved(t, newAssignment(ns, "second"))

	setTeamPools(t, team, quotaPool(firstPool(), card.first.slice))
	for _, ga := range []*v1alpha1.GPUReservation{first, second} {
		got := waitForAssignment(t, ga, 90*time.Second, ga.Name+" WithinQuota=False/OverQuota, still Reserved",
			func(g *v1alpha1.GPUReservation) bool {
				return g.Status.Phase == v1alpha1.PhaseReserved && condition(g, v1alpha1.ConditionWithinQuota,
					metav1.ConditionFalse, v1alpha1.ReasonOverQuota)
			})
		if got.Status.Device != ga.Status.Device {
			t.Errorf("%s device %q after the quota was lowered, want %q kept", ga.Name, got.Status.Device,
				ga.Status.Device)
		}
	}
	renewHeld(t, first, v1alpha1.ConditionWithinQuota)
	refused := newAssignment(ns, "refused")
	createAssignment(t, refused)
	waitOverQuota(t, refused, "it holds "+card.first.times(2)+" of "+card.first.slice)

	setTeamPools(t, team, quotaPool(firstPool(), card.first.times(2)))
	for _, ga := range []*v1alpha1.GPUReservation{first, second} {
		waitForAssignment(t, ga, 90*time.Second, ga.Name+" WithinQuota=True once restored",
			func(g *v1alpha1.GPUReservation) bool {
				return g.Status.Phase == v1alpha1.PhaseReserved && condition(g, v1alpha1.ConditionWithinQuota,
					metav1.ConditionTrue, v1alpha1.ReasonWithinQuota)
			})
	}
}
