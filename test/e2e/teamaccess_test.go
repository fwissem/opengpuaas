//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// removeTeam removes the team label of the namespace, as a cluster admin does.
func removeTeam(t *testing.T, ns string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:null}}}`, teamKey(t))))
	if err := k8sClient.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, patch); err != nil {
		t.Fatalf("remove the team label of %s: %v", ns, err)
	}
}

func teamAccess(g *v1alpha1.GPUReservation, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionTeamAccess)
	return c != nil && c.Status == status && c.Reason == reason
}

// opCtx gives each API call its own deadline: the waits between them are long.
func opCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// teamScenario is a reservation of alice's, reserved in a namespace with a
// team (its own name), with a consumer pod running on its claim.
type teamScenario struct {
	ns    string
	alice client.Client
	ga    *v1alpha1.GPUReservation
	got   *v1alpha1.GPUReservation
	pod   *corev1.Pod
}

func newTeamScenario(t *testing.T, prefix string) *teamScenario {
	t.Helper()
	requireAssignmentAPI(t)
	s := &teamScenario{ns: newTestNamespace(t, prefix)}
	joinTeam(t, s.ns)
	grantEdit(t, s.ns)
	s.alice = userClient(t)
	s.ga = newAssignment(s.ns, "running")
	s.ga.Spec.Requester = testUser
	if err := s.alice.Create(opCtx(t), s.ga); err != nil {
		t.Fatalf("create a GPUReservation as %s: %v", testUser, err)
	}
	t.Cleanup(func() { deleteAssignment(t, s.ga) })
	s.got = waitForAssignment(t, s.ga, 3*time.Minute, "phase Reserved, TeamAccess=True", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != "" &&
			teamAccess(g, metav1.ConditionTrue, v1alpha1.ReasonTeamMember)
	})
	if s.got.Status.Team != s.ns {
		t.Errorf("status.team = %q, want %q", s.got.Status.Team, s.ns)
	}
	s.pod = consumerPod(s.ns, "consumer", s.got.Status.ClaimName)
	if err := k8sClient.Create(opCtx(t), s.pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, s.pod); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete consumer pod: %v", err)
		}
	})
	poll(t, 3*time.Minute, "consumer pod Running", s.podRunning)
	return s
}

func (s *teamScenario) podRunning(ctx context.Context) (bool, string) {
	var p corev1.Pod
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(s.pod), &p); err != nil {
		return false, err.Error()
	}
	return p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil,
		fmt.Sprintf("phase=%s deleting=%v conditions=%v containers=[%s]", p.Status.Phase, p.DeletionTimestamp != nil, p.Status.Conditions, containerStates(&p))
}

// lostAccess waits for TeamAccess False with the reason and checks that
// nothing was stopped: Reserved, same claim and device, the pod Running, the
// team recorded at admission kept. It returns the condition's message.
func (s *teamScenario) lostAccess(t *testing.T, reason string) string {
	t.Helper()
	got := waitForAssignment(t, s.ga, 90*time.Second, "TeamAccess=False/"+reason, func(g *v1alpha1.GPUReservation) bool {
		return teamAccess(g, metav1.ConditionFalse, reason)
	})
	msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionTeamAccess).Message
	t.Logf("TeamAccess: %s", msg)
	if want := s.got.Status.ExpiresAt.UTC().Format(time.RFC3339); !strings.Contains(msg, want) {
		t.Errorf("TeamAccess message %q does not give the expiry %s", msg, want)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.ClaimName != s.got.Status.ClaimName || got.Status.Device != s.got.Status.Device {
		t.Errorf("after losing access: phase=%s claim=%s device=%s, want Reserved with claim %s and device %s",
			got.Status.Phase, got.Status.ClaimName, got.Status.Device, s.got.Status.ClaimName, s.got.Status.Device)
	}
	if got.Status.Team != s.ns {
		t.Errorf("status.team = %q, want %q kept", got.Status.Team, s.ns)
	}
	if ok, seen := s.podRunning(opCtx(t)); !ok {
		t.Errorf("consumer pod after losing access: %s, want it still Running", seen)
	}
	return msg
}

// renew asks, as alice, for a longer duration (dry run).
func (s *teamScenario) renew(ctx context.Context) error {
	var cur v1alpha1.GPUReservation
	if err := s.alice.Get(ctx, client.ObjectKeyFromObject(s.ga), &cur); err != nil {
		return err
	}
	cur.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	return s.alice.Update(ctx, &cur, client.DryRunAll)
}

// request asks, as alice, for a new reservation (dry run).
func (s *teamScenario) request(ctx context.Context) error {
	ga := newAssignment(s.ns, "second")
	ga.Spec.Requester = testUser
	return s.alice.Create(ctx, ga, client.DryRunAll)
}

// denied polls until do is refused with want (the API server's namespace
// informer lags a label change by a moment).
func denied(t *testing.T, what string, do func(context.Context) error, want string) {
	t.Helper()
	poll(t, time.Minute, what+" denied", func(ctx context.Context) (bool, string) {
		err := do(ctx)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), want), fmt.Sprint(err)
	})
}

// allowed polls until do succeeds.
func allowed(t *testing.T, what string, do func(context.Context) error) {
	t.Helper()
	poll(t, time.Minute, what+" allowed", func(ctx context.Context) (bool, string) {
		err := do(ctx)
		return err == nil, fmt.Sprint(err)
	})
}

// release deletes the pod, then the reservation as alice, and waits for
// both: a release works whatever the team access.
func (s *teamScenario) release(t *testing.T) {
	t.Helper()
	if err := k8sClient.Delete(opCtx(t), s.pod); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete consumer pod: %v", err)
	}
	poll(t, 2*time.Minute, "consumer pod gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(s.pod), &corev1.Pod{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	if err := s.alice.Delete(opCtx(t), s.ga); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("release the assignment as %s: %v", testUser, err)
	}
	poll(t, 2*time.Minute, "assignment gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(s.ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

// TestTeamLabelRemovedKeepsRunning (rewrites TestOptOutKeepsRunningAssignments):
// removing the team label stops nothing; the reservation reports
// TeamAccess=False/NoTeamLabel, cannot be renewed and a new request is
// refused; it is released while the label is gone.
func TestTeamLabelRemovedKeepsRunning(t *testing.T) {
	t.Parallel()
	s := newTeamScenario(t, "noteam")
	removeTeam(t, s.ns)
	s.lostAccess(t, v1alpha1.ReasonNoTeamLabel)
	denied(t, "renewal without a team", s.renew, "has no team")
	denied(t, "new request without a team", s.request, "has no team")

	labelTeam(t, s.ns)
	waitForAssignment(t, s.ga, 90*time.Second, "TeamAccess=True once the label is back", func(g *v1alpha1.GPUReservation) bool {
		return teamAccess(g, metav1.ConditionTrue, v1alpha1.ReasonTeamMember) && g.Status.Phase == v1alpha1.PhaseReserved
	})
	allowed(t, "renewal with the team back", s.renew)
	removeTeam(t, s.ns)
	s.lostAccess(t, v1alpha1.ReasonNoTeamLabel)
	s.release(t)
}

// TestNamespaceMovedToAnotherTeam (rewrites TestOptOutKeepsRunningAssignments):
// a namespace moved to another team keeps its reservation running, bound to
// its first team: TeamAccess=False/TeamChanged naming both teams, no renewal
// (rule a2), while a new request is admitted under the new team.
func TestNamespaceMovedToAnotherTeam(t *testing.T) {
	t.Parallel()
	s := newTeamScenario(t, "moved")
	other := s.ns + "-other"
	labelTeam(t, s.ns, other)
	msg := s.lostAccess(t, v1alpha1.ReasonTeamChanged)
	if !strings.Contains(msg, "from team "+s.ns+" to team "+other) {
		t.Errorf("TeamChanged message %q does not name both teams", msg)
	}
	denied(t, "renewal after the move", s.renew,
		"namespace "+s.ns+" moved from team "+s.ns+" to team "+other+": this reservation cannot be renewed; request a new one")
	allowed(t, "new request under the new team", s.request)

	labelTeam(t, s.ns)
	waitForAssignment(t, s.ga, 90*time.Second, "TeamAccess=True once moved back", func(g *v1alpha1.GPUReservation) bool {
		return teamAccess(g, metav1.ConditionTrue, v1alpha1.ReasonTeamMember)
	})
	allowed(t, "renewal once moved back", s.renew)
	s.release(t)
}

// setTeamEnabled creates or updates the GPUTeam of the team as the cluster
// administrator; the object is deleted when the test ends.
func setTeamEnabled(t *testing.T, team string, on bool) {
	t.Helper()
	ctx := opCtx(t)
	var gt v1alpha1.GPUTeam
	err := k8sClient.Get(ctx, client.ObjectKey{Name: team}, &gt)
	if apierrors.IsNotFound(err) {
		gt = v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team}, Spec: v1alpha1.GPUTeamSpec{Team: team, Enabled: on}}
		if err := k8sClient.Create(ctx, &gt); err != nil {
			t.Fatalf("create GPUTeam %s: %v", team, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := k8sClient.Delete(ctx, &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: team}}); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete GPUTeam %s: %v", team, err)
			}
		})
		return
	}
	if err != nil {
		t.Fatalf("get GPUTeam %s: %v", team, err)
	}
	before := gt.DeepCopy()
	gt.Spec.Enabled = on
	if err := k8sClient.Patch(ctx, &gt, client.MergeFrom(before)); err != nil {
		t.Fatalf("switch GPUTeam %s: %v", team, err)
	}
}

// TestTeamDisabled: a team switched off by its GPUTeam refuses a new request
// and a renewal, and flags its running reservation (TeamAccess=False/
// TeamDisabled) without stopping it; switched on, both are admitted again.
func TestTeamDisabled(t *testing.T) {
	t.Parallel()
	s := newTeamScenario(t, "teamoff")
	setTeamEnabled(t, s.ns, false)
	s.lostAccess(t, v1alpha1.ReasonTeamDisabled)
	want := "team " + s.ns + " is switched off by an administrator"
	denied(t, "new request with the team off", s.request, want)
	denied(t, "renewal with the team off", s.renew, want)

	setTeamEnabled(t, s.ns, true)
	waitForAssignment(t, s.ga, 90*time.Second, "TeamAccess=True once switched on", func(g *v1alpha1.GPUReservation) bool {
		return teamAccess(g, metav1.ConditionTrue, v1alpha1.ReasonTeamMember)
	})
	allowed(t, "new request with the team on", s.request)
	allowed(t, "renewal with the team on", s.renew)
	s.release(t)
}
