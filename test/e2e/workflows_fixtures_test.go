//go:build e2e && !dynamic

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// The fixtures of the browser journeys that need more than a namespace: each
// function makes its objects with the helpers of this package and leaves the
// cleanup to the test's t.Cleanup, so a journey leaves nothing behind.

// slicesOfFirstPool is how many slices the simulated driver's first pool
// offers (2 cards of 4 slices of 20 GB, docs/test-workflows.md section 1).
const slicesOfFirstPool = 8

// workflowReservedGA is workflowReserved with the reservation itself.
func workflowReservedGA(t *testing.T, id workflowIdentity) (workflowFixtures, *v1alpha1.GPUReservation) {
	t.Helper()
	fx := workflowUser(t, id)
	fx.Reservation = newTeam(t, "wf-r") // a unique name, not a team
	return fx, reservedBy(t, id.user, fx.Namespace, fx.Reservation, v1alpha1.KindTimed)
}

// reservedBy is reservedAs for user: it creates user's reservation of kind
// in ns, naming user as the requester, and waits until it runs.
func reservedBy(t *testing.T, user, ns, name string, kind v1alpha1.ReservationKind) *v1alpha1.GPUReservation {
	t.Helper()
	ga := newAssignment(ns, name)
	ga.Spec.Kind, ga.Spec.Requester = kind, user
	createAs(t, clientAs(t, user), ga)
	waitForAssignment(t, ga, 3*time.Minute, name+" Reserved as Timed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil
	})
	return ga
}

// lifetimeTeamOf is lifetimeTeam for user: a team of one namespace where user
// may edit, with the given lifetime limit on the first pool ("" for none).
func lifetimeTeamOf(t *testing.T, user, prefix, limit string) string {
	t.Helper()
	team := newTeam(t, prefix)
	ns := teamNamespaces(t, team, 1)[0]
	grantRole(t, ns, user, "edit")
	tp := v1alpha1.TeamPool{Pool: firstPool()}
	if limit != "" {
		q := resource.MustParse(limit)
		tp.LifetimeLimit = &q
	}
	setTeamPools(t, team, tp)
	return ns
}

// bindWorkflowAdmin is bindPortalAdmin for user, without its checks of the
// binding (TestPortal's scenarios hold those): scripts/grant-admin.sh --user
// user, a wait for the admin marker, and --remove at the end only when the
// test added user.
func bindWorkflowAdmin(t *testing.T, user string) {
	t.Helper()
	holds := func() bool {
		crb := readAdminBinding(t)
		return crb != nil && slices.ContainsFunc(crb.Subjects, func(s rbacv1.Subject) bool {
			return s.Kind == rbacv1.UserKind && s.Name == user
		})
	}
	if holds() {
		t.Logf("%s was already a subject of %s: the cleanup keeps it", user, adminBinding)
	} else {
		// Before the grant: the script can add the subject and still fail.
		t.Cleanup(func() {
			out, err := grantAdminScript(t, "--remove", "--user", user)
			t.Logf("grant-admin.sh --remove --user %s:\n%s", user, out)
			if err != nil {
				t.Errorf("grant-admin.sh --remove --user %s: %v", user, err)
			}
		})
	}
	out, err := grantAdminScript(t, "--user", user)
	t.Logf("grant-admin.sh --user %s:\n%s", user, out)
	if err != nil {
		t.Fatalf("grant-admin.sh --user %s: %v", user, err)
	}
	if !holds() {
		t.Fatalf("grant-admin.sh --user %s left %s without the user", user, adminBinding)
	}
	poll(t, time.Minute, user+" holds the admin marker", func(ctx context.Context) (bool, string) {
		sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   user,
			Groups: []string{"system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb: "administer", Group: "opengpuaas.io", Resource: "gpureservations", Subresource: "admin",
			},
		}}
		if err := k8sClient.Create(ctx, sar); err != nil {
			return false, err.Error()
		}
		return sar.Status.Allowed, fmt.Sprintf("allowed=%v reason=%q", sar.Status.Allowed, sar.Status.Reason)
	})
}

// bindNamespacePatcherOf is bindNamespacePatcher for user, under a name of
// its own so two workers never replace each other's binding.
func bindNamespacePatcherOf(t *testing.T, user string) {
	t.Helper()
	name := "e2e-namespace-patcher-" + user
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "patch"}}}}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}}}
	for _, obj := range []client.Object{role, binding} {
		// A run that was aborted leaves the fixed-name objects: replace them.
		if err := k8sClient.Delete(opCtx(t), obj.DeepCopyObject().(client.Object)); err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("delete a leftover %s: %v", obj.GetName(), err)
		}
		if err := k8sClient.Create(opCtx(t), obj); err != nil {
			t.Fatalf("create %s: %v", obj.GetName(), err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := k8sClient.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete %s: %v", obj.GetName(), err)
			}
		})
	}
}

// cardsOfThirdPool is how many whole cards the simulated driver's third pool
// offers (docs/test-workflows.md section 1).
const cardsOfThirdPool = 2

// requirePoolHeadroom fails the parallel phase before it starts when a
// leftover or standing reservation holds what its journeys need at once:
// each worker's journey may hold 2 slices of the first pool, and
// U-reserve-whole-card one of the third pool's cards. Without the check a
// journey would wait on the waiting list and time out.
func requirePoolHeadroom(t *testing.T, workers int) {
	t.Helper()
	for _, p := range []struct {
		pool       string
		size, need int
		unit       string
	}{
		{pool: firstPool(), size: slicesOfFirstPool, need: 2 * workers, unit: "20 GB slices"},
		{pool: thirdPool, size: cardsOfThirdPool, need: 2, unit: "whole cards"},
	} {
		what := fmt.Sprintf("%d free %s of %s for %d workers (a leftover or standing reservation holds them: release it, or lower %s)",
			p.need, p.unit, p.pool, workers, workflowsWorkersEnv)
		poll(t, time.Minute, what, func(ctx context.Context) (bool, string) {
			held, err := poolAllocations(ctx, p.pool)
			if err != nil {
				return false, err.Error()
			}
			return p.size-len(held) >= p.need, fmt.Sprintf("%d of %d held: %s", len(held), p.size, strings.Join(held, ", "))
		})
	}
}

// workflowFull holds every slice of the first pool with another team.
func workflowFull(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx := workflowNamed(t, id)
	holder := newTestNamespace(t, "e2e-wf-holder")
	labelTeam(t, holder)
	fx.OtherNamespace = holder
	var held []*v1alpha1.GPUReservation
	for i := range slicesOfFirstPool {
		ga := newAssignment(holder, fmt.Sprintf("hold-%d", i))
		createAssignment(t, ga)
		held = append(held, ga)
	}
	for _, ga := range held {
		waitReserved(t, ga)
	}
	return fx
}

// minGraceForExpired is the least the expiry grace may be for U-extend-expired:
// the journey signs in and opens My reservations after the fixture, while the
// reservation must still be there to be extended.
const minGraceForExpired = 45 * time.Second

// workflowExpired is a reservation of the user whose time is over and that
// is not deleted yet. The fixture waits the few seconds of its own duration.
func workflowExpired(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	if grace := deployedExpiryGrace(t); grace < minGraceForExpired {
		t.Fatalf("U-extend-expired needs the controller's --expiry-grace to be at least %s, it is %s: the reservation would be deleted before the journey has signed in", minGraceForExpired, grace)
	}
	fx := workflowUser(t, id)
	fx.Reservation = newTeam(t, "wf-x")
	ga := newAssignment(fx.Namespace, fx.Reservation)
	ga.Spec.Requester = id.user
	ga.Spec.Duration = &metav1.Duration{Duration: 5 * time.Second}
	createAs(t, clientAs(t, id.user), ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "the short reservation placed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil
	})
	time.Sleep(untilCluster(t, got.Status.ExpiresAt.Time) + 3*time.Second)
	return fx
}

// workflowConsumer is workflowReserved with a pod that uses the claim.
func workflowConsumer(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx, ga := workflowReservedGA(t, id)
	placed := waitForAssignment(t, ga, time.Minute, "the claim named", func(g *v1alpha1.GPUReservation) bool { return g.Status.ClaimName != "" })
	pod := consumerPod(fx.Namespace, "user", placed.Status.ClaimName)
	if err := k8sClient.Create(opCtx(t), pod); err != nil {
		t.Fatalf("create the consumer pod: %v", err)
	}
	waitForAssignment(t, ga, 3*time.Minute, "the pod listed as a consumer", func(g *v1alpha1.GPUReservation) bool {
		return slices.Contains(g.Status.Consumers, pod.Name)
	})
	fx.Pod = pod.Name
	return fx
}

// workflowLifetime is a Lifetime request of the user, waiting, in a team
// whose lifetime limit on the first pool is limit ("" for none).
func workflowLifetime(limit string) func(*testing.T, workflowIdentity) workflowFixtures {
	return func(t *testing.T, id workflowIdentity) workflowFixtures {
		t.Helper()
		ns := lifetimeTeamOf(t, id.user, "wf-lt", limit)
		fx := workflowFixtures{Namespace: ns, Team: testTeamOf(t, ns), PoolSlice: firstPool(), Reservation: newTeam(t, "wf-l")}
		ga := reservedBy(t, id.user, ns, fx.Reservation, v1alpha1.KindLifetime)
		settled(t, ga)
		return fx
	}
}

// workflowTimedInLifetimeTeam is a Timed reservation of the user in a team
// with a lifetime limit that fits it, to be made Lifetime by an administrator.
func workflowTimedInLifetimeTeam(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	ns := lifetimeTeamOf(t, id.user, "wf-lt", "40Gi")
	fx := workflowFixtures{Namespace: ns, Team: testTeamOf(t, ns), PoolSlice: firstPool(), Reservation: newTeam(t, "wf-r")}
	reservedBy(t, id.user, ns, fx.Reservation, v1alpha1.KindTimed)
	return fx
}

// workflowOwnRequest is a Lifetime request of the administrator himself.
func workflowOwnRequest(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx := workflowUser(t, id)
	grantRole(t, fx.Namespace, id.admin, "edit")
	fx.Reservation = newTeam(t, "wf-o")
	ga := newAssignment(fx.Namespace, fx.Reservation)
	ga.Spec.Kind, ga.Spec.Requester = v1alpha1.KindLifetime, id.admin
	createAs(t, clientAs(t, id.admin), ga)
	waitForAssignment(t, ga, 3*time.Minute, "the administrator's request placed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	return fx
}

// workflowAtLimit is a reservation that fills the team's limit of 20 GB on the
// first pool.
func workflowAtLimit(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx, _ := workflowReservedGA(t, id)
	fx.Team = testTeamOf(t, fx.Namespace)
	fx.PoolSecond = secondPool
	setTeamPools(t, fx.Team, quotaPool(firstPool(), "20Gi"))
	return fx
}

// workflowNoAccess is a team that may not use the second pool.
func workflowNoAccess(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx := workflowUser(t, id)
	fx.PoolSecond = secondPool
	setTeamPools(t, testTeamOf(t, fx.Namespace), v1alpha1.TeamPool{Pool: secondPool, Access: v1alpha1.PoolAccessOff})
	return fx
}

// workflowOfflinePool takes both cards of the second pool offline (the
// simulated driver publishes none of their devices, as with its GPU node
// down): Reserve a GPU shows the pool as one greyed row (F15 d). setSimHealth
// brings the cards back when the journey ends; the journey runs serially, as
// every other journey that reads the second pool would see it offline.
func workflowOfflinePool(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	waitPoolBFree(t)
	fx := workflowUser(t, id)
	fx.PoolSecond = secondPool
	setSimHealth(t, "0=gone,1=gone")
	poll(t, 3*time.Minute, secondPool+" publishes no device", func(ctx context.Context) (bool, string) {
		sl, err := poolBSlices(ctx)
		if err != nil {
			return false, err.Error()
		}
		devices := 0
		for _, s := range sl {
			devices += len(s.Spec.Devices)
		}
		return devices == 0, fmt.Sprintf("%d devices published (an image without patch 0004 keeps them: rebuild it with hack/sim-driver/build.sh)", devices)
	})
	return fx
}

// workflowNoTeam adds a namespace of the user without a team.
func workflowNoTeam(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx := workflowUser(t, id)
	fx.NoTeamNamespace = newTestNamespace(t, "e2e-wf-noteam")
	grantRole(t, fx.NoTeamNamespace, id.user, "edit")
	return fx
}

// workflowNoLevel adds a namespace without a team and one with a team and no level.
func workflowNoLevel(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx := workflowNoTeam(t, id)
	fx.NoLevelNamespace = newTestNamespace(t, "e2e-wf-nolevel")
	labelNS(t, fx.NoLevelNamespace, map[string]string{teamKey(t): fx.NoLevelNamespace})
	grantRole(t, fx.NoLevelNamespace, id.user, "edit")
	return fx
}

// workflowTeam is a team of one namespace with a quota of 100 GB on the first
// pool, holding one reservation of 20 GB.
func workflowTeam(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	team := newTeam(t, "wf-team")
	ns := teamNamespaces(t, team, 1)[0]
	grantRole(t, ns, id.user, "edit")
	setTeamPools(t, team, quotaPool(firstPool(), "100Gi"))
	fx := workflowFixtures{Namespace: ns, Team: team, PoolSlice: firstPool(), Reservation: newTeam(t, "wf-r")}
	reservedBy(t, id.user, ns, fx.Reservation, v1alpha1.KindTimed)
	return fx
}

// workflowLabels is a namespace with a reservation, a second team to move it
// to, and the right for the administrator to patch namespaces.
func workflowLabels(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	bindNamespacePatcherOf(t, id.admin)
	fx, _ := workflowReservedGA(t, id)
	other := newTestNamespace(t, "e2e-wf-team")
	labelTeam(t, other)
	fx.OtherTeam = testTeamOf(t, other)
	return fx
}

// workflowPool restores the first pool's object when the journey ends.
func workflowPool(t *testing.T, _ workflowIdentity) workflowFixtures {
	t.Helper()
	restorePool(t, firstPool())
	return workflowFixtures{PoolSlice: firstPool()}
}

// workflowPoolSecond restores the second pool's object (its maintenance).
func workflowPoolSecond(t *testing.T, _ workflowIdentity) workflowFixtures {
	t.Helper()
	restorePool(t, secondPool)
	return workflowFixtures{PoolSecond: secondPool}
}

// workflowTwoReservations makes names for a second reservation a journey asks for.
func workflowTwoReservations(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	fx, _ := workflowReservedGA(t, id)
	fx.NewReservation = newTeam(t, "wf-n")
	return fx
}

// ---- what the cluster must look like afterwards ---------------------------

func inNoTeam(fx workflowFixtures) string  { return fx.NoTeamNamespace }
func inNoLevel(fx workflowFixtures) string { return fx.NoLevelNamespace }

func getReservation(t *testing.T, fx workflowFixtures) *v1alpha1.GPUReservation {
	t.Helper()
	var ga v1alpha1.GPUReservation
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: fx.Namespace, Name: fx.Reservation}, &ga); err != nil {
		t.Fatalf("read %s/%s: %v", fx.Namespace, fx.Reservation, err)
	}
	return &ga
}

// notExtended fails when a refused request moved the end of the reservation.
func notExtended(t *testing.T, fx workflowFixtures) {
	t.Helper()
	ga := getReservation(t, fx)
	want := fx.durationAnchor.Add(time.Hour)
	if ga.Status.ExpiresAt == nil || !ga.Status.ExpiresAt.Time.Equal(want) {
		t.Errorf("the end is %v, want %v: a refused request changed the reservation", ga.Status.ExpiresAt, want)
	}
}

// stillUndecided fails when a refused request decided the Lifetime request.
func stillUndecided(t *testing.T, fx workflowFixtures) {
	t.Helper()
	if ga := getReservation(t, fx); ga.Spec.Approval != nil {
		t.Errorf("the Lifetime request carries a decision %s after a refused request", ga.Spec.Approval.Decision)
	}
}

func decided(want v1alpha1.ApprovalDecision) func(*testing.T, workflowFixtures) {
	return func(t *testing.T, fx workflowFixtures) {
		t.Helper()
		poll(t, time.Minute, "the decision on the request", func(ctx context.Context) (bool, string) {
			var ga v1alpha1.GPUReservation
			if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: fx.Namespace, Name: fx.Reservation}, &ga); err != nil {
				return false, err.Error()
			}
			return ga.Spec.Approval != nil && ga.Spec.Approval.Decision == want, fmt.Sprintf("approval %v", ga.Spec.Approval)
		})
	}
}

// quotaUnchanged fails when a refused value reached the GPUTeam.
func quotaUnchanged(t *testing.T, fx workflowFixtures) {
	t.Helper()
	var gt v1alpha1.GPUTeam
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: fx.Team}, &gt); err != nil {
		t.Fatalf("read GPUTeam %s: %v", fx.Team, err)
	}
	for _, p := range gt.Spec.Pools {
		if p.Pool == fx.PoolSlice && (p.Quota == nil || p.Quota.String() != "100Gi") {
			t.Errorf("the team's quota is %v, not the 100Gi the journey started with", p.Quota)
		}
	}
}

// notReclaimed fails when Reclaim now without a reason stopped anything.
func notReclaimed(t *testing.T, fx workflowFixtures) {
	t.Helper()
	ga := getReservation(t, fx)
	if ga.Annotations[v1alpha1.AnnotationReclaim] != "" || !ga.DeletionTimestamp.IsZero() {
		t.Errorf("the reservation was reclaimed or deleted without a reason: %v", ga.Annotations)
	}
	var pod corev1.Pod
	err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: fx.Namespace, Name: fx.Pod}, &pod)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("read the pod: %v", err)
	}
	if err != nil || !pod.DeletionTimestamp.IsZero() {
		t.Errorf("the pod was stopped by a Reclaim now without a reason: %v", err)
	}
}

// settled waits until the controller has stopped writing to the reservation:
// the portal's Approve carries the version the page showed, and a write in
// between answers 409 "Changed since you looked".
func settled(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	var last string
	stable := 0
	poll(t, 2*time.Minute, "the reservation stops changing", func(ctx context.Context) (bool, string) {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
			return false, err.Error()
		}
		if cur.ResourceVersion == last {
			stable++
		} else {
			last, stable = cur.ResourceVersion, 0
		}
		return stable >= 3, "resourceVersion " + cur.ResourceVersion
	})
}

// endingAmberSpan is the span of the reservation of U-ending-amber: the chip
// turns amber for the last quarter, a window of a minute and a half. The
// journey signs in first and then waits for the window.
const endingAmberSpan = 6 * time.Minute

// workflowEndingSoon is a placed reservation of the user with a short span.
func workflowEndingSoon(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	// The journey goes on to the end of the span and the verify to the
	// deletion: the grace is a flag of the lab install, not a setting.
	if grace := deployedExpiryGrace(t); grace > maxE2EGrace {
		t.Fatalf("U-ending-amber needs the controller's --expiry-grace to be at most %s, it is %s: add --expiry-grace=1m to the controller's arguments in the overlay you deploy from", maxE2EGrace, grace)
	}
	fx := workflowUser(t, id)
	fx.Reservation = newTeam(t, "wf-e")
	ga := newAssignment(fx.Namespace, fx.Reservation)
	ga.Spec.Requester = id.user
	ga.Spec.Duration = &metav1.Duration{Duration: endingAmberSpan}
	createAs(t, clientAs(t, id.user), ga)
	waitForAssignment(t, ga, 3*time.Minute, "the reservation placed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ExpiresAt != nil
	})
	return fx
}

// The short settings of the usage journeys, for the lab test install only:
// the product defaults (an idle threshold of 24 h, a release after 48 h, the
// warning a day ahead) are not touched. Each fixture sets them through
// setParam, which restores them when the subtest ends.
const (
	// idleWarningDelay is the release delay of U-idle-warning: the warning
	// comes half of it, three minutes, before the release, which leaves the
	// journey time to sign in and read it.
	idleWarningDelay = 6 * time.Minute
	// seededHours is how many hourly figures of the past usage-range fixture
	// seeds: the controller writes an hourly figure only for a complete hour
	// of its slots, which no run can wait for.
	seededHours = 3
)

// workflowIdleWarning is a Timed reservation of alice whose device the
// simulated source reports at 0 %, with the idle threshold at 1 minute, the
// release On after idleWarningDelay: it returns when the controller has
// scheduled the release (the warning of My reservations), and tells the date.
func workflowIdleWarning(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	requireSimulatedActivity(t)
	setParam(t, usage.ParamIdleThreshold, "1m")
	setParam(t, usage.ParamIdleReleaseDelay, idleWarningDelay.String())
	setParam(t, usage.ParamIdleRelease, "On")
	fx, ga := workflowReservedGA(t, id)
	placed := waitForAssignment(t, ga, 3*time.Minute, "the reservation holds a device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ClaimName != "" && g.Status.Device != ""
	})
	uuid, instance := simDevice(t, placed)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0, 0))
	scheduled := waitForAssignment(t, ga, idleWarningDelay+2*time.Minute, "IdleReleaseScheduled True with releaseAt", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, v1alpha1.ReasonReleaseScheduled) &&
			g.Status.Usage != nil && g.Status.Usage.ReleaseAt != nil
	})
	// The banner names the date to the minute.
	fx.ReleaseAt = scheduled.Status.Usage.ReleaseAt.UTC().Truncate(time.Minute).Format(time.RFC3339)
	return fx
}

// workflowUsageRange is a Timed reservation of alice with a usage history for
// both windows of My reservations: the controller's own slots of the simulated
// 35 % and 9 GiB (the history step is 30 s, requireHistoryStep) for the last
// 24 hours, and hourly figures seeded as the cluster administrator, who may
// write a history, for the last 14 days.
func workflowUsageRange(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	requireHistoryStep(t)
	fx, ga := workflowReservedGA(t, id)
	placed := waitForAssignment(t, ga, 3*time.Minute, "the reservation holds a device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ClaimName != "" && g.Status.Device != ""
	})
	seedHourlyHistory(t, placed)
	uuid, instance := simDevice(t, placed)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0.35, 9216))
	waitForHistory(t, placed, historyWait, "a slot of 35 % and 9216 MiB", func(h *v1alpha1.GPUUsageHistory) bool {
		return slices.Contains(h.Spec.Fine.MemoryMiB, 9216)
	})
	return fx
}

// workflowCardProblem is a card with a problem: a reservation of the journey
// holds it, and the simulated source reports Xid 79 for it.
func workflowCardProblem(t *testing.T, id workflowIdentity) workflowFixtures {
	t.Helper()
	requireHistoryStep(t)
	fx, ga := workflowReservedGA(t, id)
	placed := waitForAssignment(t, ga, 3*time.Minute, "the reservation holds a device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ClaimName != "" && g.Status.Device != ""
	})
	key, _ := cardHistoryOf(t, placed)
	uuid, instance := simDevice(t, placed)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0.35, 9216)+xidSeries(uuid, 79))
	waitForCardErrors(t, key, "the newest slot with Xid 79", func(f *v1alpha1.UsageSeries) bool {
		return len(f.XidCode) > 0 && f.XidCode[len(f.XidCode)-1] == 79
	})
	fx.Problem, fx.Card = "Xid 79", "/admin/observe/cards/"+key.Name
	return fx
}

// seedHourlyHistory writes the reservation's history with seededHours hourly
// figures ending two hours ago, or adds them to the one the controller made
// first. The controller goes on from it: it never rewrites an hour that holds
// a reading.
func seedHourlyHistory(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	end := clusterNow(t).Truncate(time.Hour).Add(-2 * time.Hour)
	coarse := &v1alpha1.UsageSeries{StepSeconds: int32(v1alpha1.HistoryCoarseStep / time.Second), End: metav1.NewTime(end)}
	for i := range seededHours {
		coarse.MemoryMiB = append(coarse.MemoryMiB, int32(2048*(i+1)))
		coarse.UtilizationPercent = append(coarse.UtilizationPercent, int32(10*(i+1)))
	}
	var err error
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var h v1alpha1.GPUUsageHistory
		switch err = k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &h); {
		case apierrors.IsNotFound(err):
			h = v1alpha1.GPUUsageHistory{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ga.Namespace, Name: ga.Name,
					Labels: map[string]string{controller.LabelPartOf: controller.PartOfValue},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "GPUReservation",
						Name: ga.Name, UID: ga.UID, Controller: ptr.To(true)}},
				},
				Spec: v1alpha1.GPUUsageHistorySpec{Reservation: &v1alpha1.HistoryReservationRef{Name: ga.Name, UID: ga.UID}, Pool: ga.Spec.Pool, Coarse: coarse},
			}
			err = k8sClient.Create(ctx, &h)
		case err == nil:
			h.Spec.Coarse = coarse
			err = k8sClient.Update(ctx, &h)
		}
		cancel()
		if err == nil {
			return
		}
	}
	t.Fatalf("seed the hourly history of %s/%s: %v", ga.Namespace, ga.Name, err)
}

// endedThenReused runs after U-ending-amber: the reservation, whose time ran
// out while the journey watched, is deleted after the expiry grace, and the
// same name reserves again on the freed slice.
func endedThenReused(t *testing.T, fx workflowFixtures) {
	t.Helper()
	reservationGone(t, fx)
	user := clientAs(t, fx.id.user)
	again := newAssignment(fx.Namespace, fx.Reservation)
	again.Spec.Requester = fx.id.user
	poll(t, time.Minute, "the name reserved again", func(ctx context.Context) (bool, string) {
		err := user.Create(ctx, again)
		return err == nil, fmt.Sprint(err)
	})
	waitReserved(t, again)
}
