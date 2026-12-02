package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// TestJudgeTeam: the TeamAccess condition for each reason, from what the
// reconcile read.
func TestJudgeTeam(t *testing.T) {
	for name, tc := range map[string]struct {
		known             bool
		current, recorded string
		enabled           bool
		status            metav1.ConditionStatus
		reason            string
	}{
		"member":                     {true, "vision", "vision", true, metav1.ConditionTrue, v1alpha1.ReasonTeamMember},
		"label removed or emptied":   {true, "", "vision", true, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel},
		"moved to another team":      {true, "speech", "vision", true, metav1.ConditionFalse, v1alpha1.ReasonTeamChanged},
		"moved, the new team is off": {true, "speech", "vision", false, metav1.ConditionFalse, v1alpha1.ReasonTeamChanged},
		"team switched off":          {true, "vision", "vision", false, metav1.ConditionFalse, v1alpha1.ReasonTeamDisabled},
		"keys unreadable":            {false, "", "vision", true, metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable},
		"keys unreadable, team off":  {false, "vision", "vision", false, metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			got := judgeTeam(tc.known, tc.current, tc.recorded, tc.enabled)
			if got.status != tc.status || got.reason != tc.reason || got.current != tc.current {
				t.Errorf("judgeTeam = %+v, want %s/%s with current %q", got, tc.status, tc.reason, tc.current)
			}
		})
	}
}

// TestTeamStateSettingsUnreadable: while the publisher has read no valid
// keys, the state is Unknown/SettingsUnreadable, status.team is not recorded,
// nothing is read from the namespace's labels, and applyTeamState flags
// nothing as broken.
func TestTeamStateSettingsUnreadable(t *testing.T) {
	r := &GPUReservationReconciler{recorder: record.NewFakeRecorder(4), teamPublisher: NewTeamPublisher(nil, nil, policyParamsKey)}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{testTeamLabel: "vision"}}}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	st := r.teamState(context.Background(), ga, ns)
	if st.status != metav1.ConditionUnknown || st.reason != v1alpha1.ReasonSettingsUnreadable || st.err != nil {
		t.Fatalf("teamState = %+v, want Unknown/SettingsUnreadable", st)
	}
	if ga.Status.Team != "" {
		t.Errorf("status.team = %q recorded without keys", ga.Status.Team)
	}
	r.applyTeamState(ga, st, nil)
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionTeamAccess)
	if c == nil || c.Status != metav1.ConditionUnknown || c.Reason != v1alpha1.ReasonSettingsUnreadable {
		t.Fatalf("TeamAccess = %+v, want Unknown/SettingsUnreadable", c)
	}
	if ga.Status.Phase != "" {
		t.Errorf("phase %q set by an unreadable key", ga.Status.Phase)
	}
	select {
	case e := <-r.recorder.(*record.FakeRecorder).Events:
		t.Errorf("event %q for unreadable keys, want none (nothing is broken)", e)
	default:
	}
}

// TestApplyTeamStateUnknownKeepsOff: access lost, then a reconcile that
// cannot read the keys, then the same loss read again is one Warning: an
// unreadable state keeps the last verdict (False, its reason), with a message
// saying it cannot be checked now, so reading it again is no transition.
func TestApplyTeamStateUnknownKeepsOff(t *testing.T) {
	rec := record.NewFakeRecorder(4)
	r := &GPUReservationReconciler{recorder: rec}
	at := metav1.NewTime(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC))
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Status:     v1alpha1.GPUReservationStatus{Team: "vision", ExpiresAt: &at},
	}
	off := judgeTeam(true, "", "vision", true)
	off.key = testTeamLabel

	r.applyTeamState(ga, off, nil)
	r.applyTeamState(ga, judgeTeam(false, "", "vision", true), nil)
	if c := teamAccess(ga); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonNoTeamLabel ||
		c.Message != settingsUnreadableMessage {
		t.Errorf("TeamAccess while the keys cannot be read = %+v, want False/NoTeamLabel kept, saying the key cannot be read", c)
	}
	r.applyTeamState(ga, off, nil)
	if c := teamAccess(ga); c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "has no team") {
		t.Errorf("TeamAccess once read again = %+v, want False/NoTeamLabel", c)
	}
	if n := len(rec.Events); n != 1 {
		t.Errorf("%d events, want one Warning for the one loss of access", n)
	}
}

// gpuTeamsUnreadable is a client whose GPUTeam list fails and that has no
// claim.
type gpuTeamsUnreadable struct{ client.Client }

func (gpuTeamsUnreadable) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("the cache is not synced")
}

func (gpuTeamsUnreadable) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(resourcev1.Resource("resourceclaims"), key.Name)
}

// TestTeamStateTeamUnreadable: a failed GPUTeam read is Unknown/TeamUnreadable,
// not SettingsUnreadable (the key was read), flags nothing, and a new
// assignment says why it waits (condition Reserved) instead of waiting
// silently.
func TestTeamStateTeamUnreadable(t *testing.T) {
	tp := NewTeamPublisher(nil, nil, policyParamsKey)
	tp.settings.Store(&Settings{Keys: teams.Keys{Team: testTeamLabel}, NewPoolsDefault: true})
	r := &GPUReservationReconciler{client: gpuTeamsUnreadable{}, recorder: record.NewFakeRecorder(4), teamPublisher: tp}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{testTeamLabel: "vision"}}}
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}, Status: v1alpha1.GPUReservationStatus{ClaimName: "gpur-a"}}
	st := r.teamState(context.Background(), ga, ns)
	if st.status != metav1.ConditionUnknown || st.reason != v1alpha1.ReasonTeamUnreadable || st.err == nil {
		t.Fatalf("teamState = %+v, want Unknown/TeamUnreadable with the error", st)
	}
	r.applyTeamState(ga, st, nil)
	if c := teamAccess(ga); c == nil || c.Status != metav1.ConditionUnknown || c.Reason != v1alpha1.ReasonTeamUnreadable {
		t.Fatalf("TeamAccess = %+v, want Unknown/TeamUnreadable", c)
	}
	if claim, _, _, err := r.ensureClaim(context.Background(), ga, false, st, true, v1alpha1.PoolModeSliced, nil,
		&poolRulesState{}); claim != nil || err != nil {
		t.Fatalf("ensureClaim = %v, %v; want no claim", claim, err)
	}
	c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved)
	if ga.Status.Phase != v1alpha1.PhasePending || c == nil || c.Reason != v1alpha1.ReasonTeamUnreadable || !strings.Contains(c.Message, "vision") {
		t.Errorf("new assignment with its team unreadable: phase %q, Reserved %+v", ga.Status.Phase, c)
	}
	select {
	case e := <-r.recorder.(*record.FakeRecorder).Events:
		t.Errorf("event %q for an unreadable GPUTeam, want none", e)
	default:
	}
}

// TestApplyDurationHeldWithoutTeamAccess: a renewal is not applied while the
// assignment is not renewable (TeamAccess False or Unknown, or the pool off),
// and the expiry it asks for is returned; shortening applies.
func TestApplyDurationHeldWithoutTeamAccess(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := &GPUReservationReconciler{apiReader: paramsReader{nil}, recorder: record.NewFakeRecorder(4), cfg: Config{
		MaxDuration: 168 * time.Hour, PolicyParams: types.NamespacedName{Namespace: "opengpuaas", Name: "params"},
	}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}
	at := metav1.NewTime(created.Add(2 * time.Hour))
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.GPUReservationSpec{Duration: &metav1.Duration{Duration: 5 * time.Hour}},
		Status:     v1alpha1.GPUReservationStatus{ExpiresAt: &at},
	}
	pending := r.applyDuration(context.Background(), ga, ns, false)
	if pending == nil || !pending.Equal(created.Add(5*time.Hour)) || !ga.Status.ExpiresAt.Equal(&at) {
		t.Fatalf("renewal while not renewable: pending %v, expiry %s", pending, ga.Status.ExpiresAt)
	}
	ga.Spec.Duration.Duration = time.Hour
	if pending := r.applyDuration(context.Background(), ga, ns, false); pending != nil || !ga.Status.ExpiresAt.Time.Equal(created.Add(time.Hour)) {
		t.Errorf("shortening while not renewable: pending %v, expiry %s", pending, ga.Status.ExpiresAt)
	}
}

// teamAccess returns the TeamAccess condition of ga, or nil.
func teamAccess(g *v1alpha1.GPUReservation) *metav1.Condition {
	return meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionTeamAccess)
}

// TestAssignmentRejectedWithoutTeam: in a namespace without a team label, or
// with an empty one, an assignment is refused (Failed, NoTeamLabel) and never
// admitted; once the namespace has a team the namespace watch re-evaluates
// it, and the controller records the team.
func TestAssignmentRejectedWithoutTeam(t *testing.T) {
	ns := newNamespace(t, false)
	ga := createAssignment(t, ns, "rejected", time.Hour)

	rejected := func(what string) *v1alpha1.GPUReservation {
		return waitForAssignment(t, ga, what, func(g *v1alpha1.GPUReservation) bool {
			return g.Status.Phase == v1alpha1.PhaseFailed &&
				hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel)
		})
	}
	got := rejected("phase Failed, reason NoTeamLabel")
	want := fmt.Sprintf("namespace %s has no team: ask a cluster administrator to set the label %s", ns, testTeamLabel)
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; msg != want {
		t.Errorf("rejection message %q, want %q", msg, want)
	}
	if controllerutil.ContainsFinalizer(got, Finalizer) {
		t.Error("rejected assignment carries the finalizer")
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	if c := teamAccess(got); c != nil || got.Status.Team != "" {
		t.Errorf("rejected assignment has TeamAccess %+v and team %q, want neither", c, got.Status.Team)
	}
	waitForEvent(t, got, corev1.EventTypeWarning, eventRejected)
	assertNoClaim(t, ga)

	// An empty value is no team either.
	// Once the controller's cache holds the empty label, a spec edit makes a
	// reconcile that reads it, observed as observedGeneration catching up.
	setTeam(t, ns, "")
	eventually(t, waitTimeout, "the controller's cache holds the empty team label", func(ctx context.Context) (bool, string) {
		var obj corev1.Namespace
		if err := testReconciler.client.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
			return false, err.Error()
		}
		v, ok := obj.Labels[testTeamLabel]
		return ok && v == "", fmt.Sprintf("labels %v", obj.Labels)
	})
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	got = waitForAssignment(t, ga, "still Failed with an empty team label, reconciled after the edit", func(g *v1alpha1.GPUReservation) bool {
		return g.Generation > got.Generation && g.Status.ObservedGeneration == g.Generation && g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel)
	})
	assertNoClaim(t, ga)

	// A team re-evaluates the assignment through the namespace watch.
	setTeam(t, ns, ns)
	got = waitForAssignment(t, ga, "phase Pending once the namespace has a team", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending && g.Status.ClaimName != ""
	})
	if got.Status.Team != ns {
		t.Errorf("status.team = %q, want %q", got.Status.Team, ns)
	}
	waitForPod(t, ga)
}

// TestTeamLabelRemovedKeepsAssignment: once admitted, an assignment is not
// admitted again: removing the namespace's team label keeps it running, and
// the TeamAccess condition and events report the change both ways. A renewal
// waits until access is back. Nothing is stopped.
func TestTeamLabelRemovedKeepsAssignment(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "label-removed", time.Hour)
	reserved := reserve(t, ga)

	memberMsg := fmt.Sprintf("namespace %s is in team %s", ns, ns)
	got := waitForAssignment(t, ga, "TeamAccess=True", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionTrue, v1alpha1.ReasonTeamMember)
	})
	if msg := teamAccess(got).Message; msg != memberMsg {
		t.Errorf("TeamAccess message = %q, want %q", msg, memberMsg)
	}
	if got.Status.Team != ns {
		t.Errorf("status.team = %q, want %q", got.Status.Team, ns)
	}
	// The recorder sends events in order: once Reserved is there, an event
	// for the first TeamAccess condition would be too.
	waitForEvent(t, reserved, corev1.EventTypeNormal, eventReserved)
	if n := countEvents(t, reserved, corev1.EventTypeNormal, v1alpha1.ReasonTeamMember); n != 0 {
		t.Errorf("%d TeamMember events on the first reconcile, want none", n)
	}

	removeTeam(t, ns)
	lostMsg := fmt.Sprintf("namespace %s has no team (label %s): this assignment keeps running until it expires at %s; "+
		"it cannot be renewed and new assignments are refused", ns, testTeamLabel, reserved.Status.ExpiresAt.UTC().Format(time.RFC3339))
	got = waitForAssignment(t, ga, "TeamAccess=False after the label went", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel)
	})
	if msg := teamAccess(got).Message; msg != lostMsg {
		t.Errorf("NoTeamLabel message = %q, want %q", msg, lostMsg)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved ||
		!hasCondition(got, v1alpha1.ConditionReserved, metav1.ConditionTrue, v1alpha1.ReasonReserved) ||
		got.Status.Device != reserved.Status.Device || !got.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("after the label went: %s, want Reserved as before", describe(got))
	}
	if got.Status.Team != ns {
		t.Errorf("status.team = %q after the label went, want %q kept", got.Status.Team, ns)
	}
	if !controllerutil.ContainsFinalizer(got, Finalizer) {
		t.Error("after the label went the assignment lost its finalizer")
	}
	waitForEvent(t, reserved, corev1.EventTypeWarning, v1alpha1.ReasonNoTeamLabel)

	// No renewal without a team: a longer duration (admission would refuse
	// it; the suite binds the policy to other namespaces) leaves the expiry.
	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	got = waitForAssignment(t, ga, "duration edit observed, renewal pending", func(g *v1alpha1.GPUReservation) bool {
		c := teamAccess(g)
		return g.Generation > reserved.Generation && g.Status.ObservedGeneration == g.Generation &&
			c != nil && strings.Contains(c.Message, "renewal pending")
	})
	if !got.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("expiresAt = %s after a renewal without a team, want %s", got.Status.ExpiresAt, reserved.Status.ExpiresAt)
	}
	if n := countEvents(t, ga, corev1.EventTypeWarning, v1alpha1.ReasonNoTeamLabel); n != 1 {
		t.Errorf("%d NoTeamLabel events after the pending renewal, want 1", n)
	}

	// A consumer appearing proves reconciles keep running after the label went.
	ctx := testCtx(t)
	uid := types.UID("user-pod-" + randomSuffix(t))
	updateClaimStatus(t, ga, func(c *resourcev1.ResourceClaim) {
		c.Status.ReservedFor = append(c.Status.ReservedFor, podEntry("user-pod", uid))
	})
	got = waitForAssignment(t, ga, "consumer listed without a team", func(g *v1alpha1.GPUReservation) bool {
		return slices.Equal(g.Status.Consumers, []string{"user-pod"})
	})
	if got.Status.Phase != v1alpha1.PhaseReserved ||
		!hasCondition(got, v1alpha1.ConditionTeamAccess, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel) {
		t.Errorf("without a team: %s, want Reserved with TeamAccess=False", describe(got))
	}
	claim, err := getClaim(ctx, ga)
	if err != nil || ourEntry(claim, ga) == nil || claim.Status.Allocation == nil {
		t.Errorf("without a team the reservation or allocation is gone: err=%v", err)
	}

	setTeam(t, ns, ns)
	got = waitForAssignment(t, ga, "TeamAccess=True once the label is back", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionTrue, v1alpha1.ReasonTeamMember)
	})
	if msg := teamAccess(got).Message; msg != memberMsg {
		t.Errorf("TeamAccess message = %q, want %q", msg, memberMsg)
	}
	renewed := reserved.CreationTimestamp.Add(2 * time.Hour)
	waitForAssignment(t, ga, "renewal applied once the label is back", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(renewed)
	})
	waitForEvent(t, reserved, corev1.EventTypeNormal, v1alpha1.ReasonTeamMember)
	if n := countEvents(t, reserved, corev1.EventTypeWarning, v1alpha1.ReasonNoTeamLabel); n != 1 {
		t.Errorf("%d NoTeamLabel events, want exactly one", n)
	}
}

// TestNamespaceMovedToAnotherTeam: the assignment stays bound to the team it
// was admitted in (status.team, never changed): moved, it keeps running with
// TeamAccess=False/TeamChanged naming both teams and cannot be renewed; moved
// back, access and the renewal return.
func TestNamespaceMovedToAnotherTeam(t *testing.T) {
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "moved", time.Hour)
	reserved := reserve(t, ga)
	waitForAssignment(t, ga, "TeamAccess=True", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionTrue, v1alpha1.ReasonTeamMember)
	})

	other := "other-" + randomSuffix(t)
	setTeam(t, ns, other)
	got := waitForAssignment(t, ga, "TeamAccess=False/TeamChanged", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionFalse, v1alpha1.ReasonTeamChanged)
	})
	want := fmt.Sprintf("namespace %s moved from team %s to team %s: this assignment keeps running until it expires at %s; "+
		"it cannot be renewed: request a new one", ns, ns, other, reserved.Status.ExpiresAt.UTC().Format(time.RFC3339))
	if msg := teamAccess(got).Message; msg != want {
		t.Errorf("TeamChanged message = %q, want %q", msg, want)
	}
	if got.Status.Team != ns {
		t.Errorf("status.team = %q after the move, want %q", got.Status.Team, ns)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != reserved.Status.Device {
		t.Errorf("after the move: %s, want Reserved as before", describe(got))
	}
	waitForEvent(t, reserved, corev1.EventTypeWarning, v1alpha1.ReasonTeamChanged)

	if err := updateAssignment(testCtx(t), ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	}); err != nil {
		t.Fatalf("edit duration: %v", err)
	}
	got = waitForAssignment(t, ga, "renewal pending after the move", func(g *v1alpha1.GPUReservation) bool {
		c := teamAccess(g)
		return g.Status.ObservedGeneration == g.Generation && c != nil && strings.Contains(c.Message, "renewal pending")
	})
	if !got.Status.ExpiresAt.Equal(reserved.Status.ExpiresAt) {
		t.Errorf("expiresAt = %s after a renewal in another team, want %s", got.Status.ExpiresAt, reserved.Status.ExpiresAt)
	}

	setTeam(t, ns, ns)
	renewed := reserved.CreationTimestamp.Add(2 * time.Hour)
	got = waitForAssignment(t, ga, "access and renewal back once moved back", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionTrue, v1alpha1.ReasonTeamMember) &&
			g.Status.ExpiresAt != nil && g.Status.ExpiresAt.Time.Equal(renewed)
	})
	if got.Status.Team != ns {
		t.Errorf("status.team = %q, want %q", got.Status.Team, ns)
	}
}

// setTeamEnabled switches a GPUTeam on or off, as an administrator does.
func setTeamEnabled(t *testing.T, name string, on bool) {
	t.Helper()
	ctx := testCtx(t)
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var gt v1alpha1.GPUTeam
		if err := adminClient.Get(ctx, client.ObjectKey{Name: name}, &gt); err != nil {
			return err
		}
		gt.Spec.Enabled = on
		return adminClient.Update(ctx, &gt)
	}); err != nil {
		t.Fatalf("switch GPUTeam %s to %v: %v", name, on, err)
	}
}

// TestTeamDisabled: an administrator switches a team off. An assignment
// already reserved keeps its device, with TeamAccess=False/TeamDisabled; a new
// one is admitted (status.team recorded) and waits with TeamDisabled and no
// claim. Switching the team on clears the condition and lets the waiting one
// be placed. Nothing running is stopped.
func TestTeamDisabled(t *testing.T) {
	ns := newNamespace(t, true)
	held := createAssignment(t, ns, "team-off-held", time.Hour)
	reserved := reserve(t, held)
	newGPUTeam(t, ns, ns, false)

	got := waitForAssignment(t, held, "TeamAccess=False/TeamDisabled", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionFalse, v1alpha1.ReasonTeamDisabled)
	})
	want := fmt.Sprintf(v1alpha1.TeamDisabledMessage+": this assignment keeps running until it expires at %s; "+
		"it cannot be renewed and new assignments wait", ns, reserved.Status.ExpiresAt.UTC().Format(time.RFC3339))
	if msg := teamAccess(got).Message; msg != want {
		t.Errorf("TeamDisabled message = %q, want %q", msg, want)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != reserved.Status.Device {
		t.Errorf("team off: %s, want Reserved as before", describe(got))
	}
	waitForEvent(t, reserved, corev1.EventTypeWarning, v1alpha1.ReasonTeamDisabled)

	waiting := createAssignment(t, ns, "team-off-waiting", time.Hour)
	got = waitForAssignment(t, waiting, "Pending with TeamDisabled", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhasePending &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonTeamDisabled)
	})
	if got.Status.Team != ns || !controllerutil.ContainsFinalizer(got, Finalizer) {
		t.Errorf("waiting assignment: team %q, finalizer %v; want admitted in team %s", got.Status.Team, controllerutil.ContainsFinalizer(got, Finalizer), ns)
	}
	if msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message; msg != fmt.Sprintf(v1alpha1.TeamDisabledMessage+": the request waits until it is switched on again", ns) {
		t.Errorf("waiting message %q", msg)
	}
	assertNoClaim(t, waiting)

	setTeamEnabled(t, ns, true)
	waitForAssignment(t, held, "TeamAccess=True once switched on", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionTrue, v1alpha1.ReasonTeamMember) &&
			g.Status.Phase == v1alpha1.PhaseReserved
	})
	waitForPod(t, waiting)
}

// TestTeamKeyChangeRequeuesReservations: a new team key in the parameter
// ConfigMap, with no namespace event, re-evaluates every reservation: the
// namespace labelled with the old key only has no team under the new one.
// Nothing is deleted.
func TestTeamKeyChangeRequeuesReservations(t *testing.T) {
	restoreParams(t)
	ns := newNamespace(t, true)
	ga := createAssignment(t, ns, "key-change", time.Hour)
	waitForAssignment(t, ga, "TeamAccess=True", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionTrue, v1alpha1.ReasonTeamMember)
	})

	newKey := "example.com/requeue-" + randomSuffix(t)
	if err := patchParams(testCtx(t), adminClient, map[string]any{teams.ParamTeamLabel: newKey}); err != nil {
		t.Fatal(err)
	}
	got := waitForAssignment(t, ga, "TeamAccess=False under the new key", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionTeamAccess, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel)
	})
	if !strings.Contains(teamAccess(got).Message, newKey) {
		t.Errorf("message %q does not name the new key", teamAccess(got).Message)
	}
	if err := k8sClient.Get(testCtx(t), client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{}); err != nil {
		if apierrors.IsNotFound(err) {
			t.Fatal("the key change deleted the reservation")
		}
		t.Fatal(err)
	}
	if got.Status.Team != ns {
		t.Errorf("status.team = %q, want %q kept", got.Status.Team, ns)
	}
}

// TestAssignmentsOfTeamByIndex: the GPUTeam mapper reads the reservations of
// one team through the status.team index of the cache, not every
// reservation.
func TestAssignmentsOfTeamByIndex(t *testing.T) {
	mine, other := newNamespace(t, true), newNamespace(t, true)
	ga := createAssignment(t, mine, "by-index", time.Hour)
	createAssignment(t, other, "by-index", time.Hour)
	waitForAssignment(t, ga, "status.team recorded", func(g *v1alpha1.GPUReservation) bool { return g.Status.Team == mine })
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: mine, Name: "by-index"}}}
	eventually(t, waitTimeout, "the index answers", func(ctx context.Context) (bool, string) {
		var list v1alpha1.GPUReservationList
		if err := testReconciler.client.List(ctx, &list, client.MatchingFields{gpuReservationTeamField: mine}); err != nil {
			return false, err.Error()
		}
		got := testReconciler.assignmentsOfTeam(ctx, &v1alpha1.GPUTeam{Spec: v1alpha1.GPUTeamSpec{Team: mine}})
		return len(list.Items) == 1 && slices.Equal(got, want), fmt.Sprintf("index %d items, mapper %v", len(list.Items), got)
	})
}

// TestReconcileWaitsForTeamKeys: until the publisher has attempted its first
// read of the keys (a start or a leader change), a reconcile leaves the
// assignment as it is and comes back in a second: no status write, no event,
// no metric. Once the read was attempted, a refusal is not repeated: with no
// keys a Failed assignment keeps its refusal, and the same refusal under the
// keys is no new event and no second count.
//
// The events and metric updates are read from the reconcile's own buffer
// before they are flushed, not from the package-global
// requests_rejected_total: the manager counts a refusal after it has written
// the status, so another assignment (this one, still being counted, or the
// suite's probe assignment) can move that counter inside the test's window.
func TestReconcileWaitsForTeamKeys(t *testing.T) {
	ns := newNamespace(t, false)
	ga := createAssignment(t, ns, "keys-wait", time.Hour)
	failed := waitForAssignment(t, ga, "phase Failed, reason NoTeamLabel", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseFailed &&
			hasCondition(g, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel)
	})

	pub := NewTeamPublisher(nil, nil, policyParamsKey)
	rec := record.NewFakeRecorder(8)
	r := *testReconciler
	r.teamPublisher = pub
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ga)}
	// reconcileOnce runs one reconcile of this assignment and returns what it
	// wanted to record, before Reconcile's flush would emit and count it.
	reconcileOnce := func() (res reconcile.Result, events, counts int, err error) {
		buf := &eventBuffer{target: rec}
		rr := r
		rr.recorder, rr.events = buf, buf
		res, err = rr.reconcile(testCtx(t), req)
		events, counts = len(buf.events), len(buf.counts)
		buf.flush(err)
		return res, events, counts, err
	}
	unchanged := func(what string, events, counts int) {
		t.Helper()
		var got v1alpha1.GPUReservation
		if err := k8sClient.Get(testCtx(t), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if got.ResourceVersion != failed.ResourceVersion {
			t.Errorf("%s: the assignment was written: %s", what, describe(&got))
		}
		if events != 0 || len(rec.Events) != 0 {
			t.Errorf("%s: %d events buffered, %d delivered, want none", what, events, len(rec.Events))
		}
		if counts != 0 {
			t.Errorf("%s: %d metric updates, want none", what, counts)
		}
	}

	res, events, counts, err := reconcileOnce()
	if err != nil || res.RequeueAfter != time.Second {
		t.Errorf("before the first read of the keys: Reconcile = %+v, %v; want a requeue after 1s", res, err)
	}
	unchanged("before the first read of the keys", events, counts)

	close(pub.ready) // the first read was attempted and found no valid keys
	if _, events, counts, err = reconcileOnce(); err != nil {
		t.Fatal(err)
	}
	unchanged("with no valid keys", events, counts)

	keys, _ := testReconciler.teamPublisher.Keys()
	pub.settings.Store(&Settings{Keys: keys, NewPoolsDefault: true})
	if _, events, counts, err = reconcileOnce(); err != nil {
		t.Fatal(err)
	}
	unchanged("once the keys are read", events, counts)
}
