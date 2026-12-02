package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// gpuTeamTeamField indexes GPUTeams by spec.team in the manager's cache, so
// that a reconcile reads the objects of one team.
const gpuTeamTeamField = "spec.team"

// gpuReservationTeamField indexes GPUReservations by status.team, so that a
// GPUTeam change maps to the reservations of its team only.
const gpuReservationTeamField = "status.team"

// teamAccessState is what the team label and the GPUTeams say of an
// assignment: the TeamAccess condition it gets, and the namespace's team now.
type teamAccessState struct {
	status  metav1.ConditionStatus
	reason  string
	current string // the namespace's team now; "" for none
	key     string // the team label key in force; "" when unreadable
	// err is a failed read (the namespace, or a GPUTeam: TeamUnreadable): the
	// condition is Unknown and the reconcile returns it.
	err error
}

// renewable reports whether a renewal may be applied and a claim created.
func (s teamAccessState) renewable() bool { return s.status == metav1.ConditionTrue }

// judgeTeam decides TeamAccess. known is false while the team label key
// cannot be read; recorded is status.team; enabled is the switch of the
// recorded team (teams.Lookup), read only when current == recorded.
func judgeTeam(known bool, current, recorded string, enabled bool) teamAccessState {
	st := teamAccessState{current: current}
	switch {
	case !known:
		st.status, st.reason = metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable
	case current == "":
		st.status, st.reason = metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel
	case current != recorded:
		st.status, st.reason = metav1.ConditionFalse, v1alpha1.ReasonTeamChanged
	case !enabled:
		st.status, st.reason = metav1.ConditionFalse, v1alpha1.ReasonTeamDisabled
	default:
		st.status, st.reason = metav1.ConditionTrue, v1alpha1.ReasonTeamMember
	}
	return st
}

// teamState reads the team of an admitted assignment's namespace with the
// keys in force and judges its access. It records status.team the first time
// the namespace has a team (an assignment admitted before status.team
// existed); a recorded team is never changed.
func (r *GPUReservationReconciler) teamState(ctx context.Context, ga *v1alpha1.GPUReservation, ns *corev1.Namespace) teamAccessState {
	keys, known := r.teamPublisher.Keys()
	if !known {
		return judgeTeam(false, "", ga.Status.Team, true)
	}
	current := keys.TeamOf(ns.Labels)
	if ga.Status.Team == "" {
		ga.Status.Team = current
	}
	enabled := true
	if current != "" && current == ga.Status.Team {
		var err error
		if enabled, err = r.teamEnabled(ctx, current); err != nil {
			return teamAccessState{status: metav1.ConditionUnknown, reason: v1alpha1.ReasonTeamUnreadable, current: current, key: keys.Team, err: err}
		}
	}
	st := judgeTeam(true, current, ga.Status.Team, enabled)
	st.key = keys.Team
	return st
}

// teamEnabled reads whether a team is switched on from its GPUTeams in the
// cache (most restrictive reading, teams.Lookup). No GPUTeam, or a GPUTeam
// kind the API server does not serve, means switched on.
func (r *GPUReservationReconciler) teamEnabled(ctx context.Context, team string) (bool, error) {
	var list v1alpha1.GPUTeamList
	if err := r.client.List(ctx, &list, client.MatchingFields{gpuTeamTeamField: team}); err != nil {
		if meta.IsNoMatchError(err) {
			return true, nil
		}
		return false, fmt.Errorf("list the GPUTeams of team %s: %w", team, err)
	}
	return teams.Lookup(list.Items, team).Enabled, nil
}

// teamPendingMessage says why an assignment without a claim waits for its
// team.
func teamPendingMessage(ga *v1alpha1.GPUReservation, st teamAccessState) string {
	switch st.reason {
	case v1alpha1.ReasonTeamDisabled:
		return fmt.Sprintf(v1alpha1.TeamDisabledMessage+": the request waits until it is switched on again", ga.Status.Team)
	case v1alpha1.ReasonNoTeamLabel:
		return fmt.Sprintf("namespace %s has no team (label %s): the request waits until it has its team again", ga.Namespace, st.key)
	case v1alpha1.ReasonTeamChanged:
		return fmt.Sprintf("namespace %s moved from team %s to team %s: the request waits until it is back in team %s; request a new one",
			ga.Namespace, ga.Status.Team, st.current, ga.Status.Team)
	case v1alpha1.ReasonTeamUnreadable:
		return teamUnreadableMessage(st) + ": the request waits until it can be read"
	default:
		return settingsUnreadableMessage
	}
}

// teamUnreadableMessage says that the switch of the namespace's team is not
// known.
func teamUnreadableMessage(st teamAccessState) string {
	return fmt.Sprintf("whether team %s is switched on is not known: %v", st.current, st.err)
}

const settingsUnreadableMessage = "the team label key cannot be read from the policy parameters: " +
	"renewals are held and new placements wait until it can be read"

// applyTeamState sets the TeamAccess condition of an admitted assignment
// (applySwitch). Losing access stops nothing: the assignment keeps its phase,
// claim and consumers. pending is the expiry of a renewal held back; the
// condition says so while access is not True. Unknown (SettingsUnreadable:
// the key; TeamUnreadable: the team's GPUTeams) flags nothing: no event. A
// condition already False keeps its status and reason (the last verdict)
// and only says that it cannot be checked now, so that reading the same
// verdict again is no transition and no second Warning.
func (r *GPUReservationReconciler) applyTeamState(ga *v1alpha1.GPUReservation, st teamAccessState, pending *time.Time) {
	held := ""
	if pending != nil {
		held = fmt.Sprintf("; renewal pending: spec.duration asks for an expiry at %s, applied once team access is back", pending.Format(time.RFC3339))
	}
	if st.status == metav1.ConditionUnknown {
		msg := settingsUnreadableMessage
		if st.reason == v1alpha1.ReasonTeamUnreadable {
			msg = teamUnreadableMessage(st)
		}
		status, reason := metav1.ConditionUnknown, st.reason
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionTeamAccess); c != nil && c.Status == metav1.ConditionFalse {
			status, reason = c.Status, c.Reason
		}
		setCondition(ga, v1alpha1.ConditionTeamAccess, status, reason, msg+held)
		return
	}
	runs := fmt.Sprintf("this assignment keeps running until it expires at %s; it cannot be renewed", expiryText(ga))
	var off string
	switch st.reason {
	case v1alpha1.ReasonNoTeamLabel:
		off = fmt.Sprintf("namespace %s has no team (label %s): %s and new assignments are refused", ga.Namespace, st.key, runs)
	case v1alpha1.ReasonTeamChanged:
		off = fmt.Sprintf("namespace %s moved from team %s to team %s: %s: request a new one", ga.Namespace, ga.Status.Team, st.current, runs)
	case v1alpha1.ReasonTeamDisabled:
		off = fmt.Sprintf(v1alpha1.TeamDisabledMessage+": %s and new assignments wait", ga.Status.Team, runs)
		if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil && c.Reason == v1alpha1.ReasonTeamDisabled {
			off = teamPendingMessage(ga, st)
		}
	}
	r.applySwitch(ga, switchState{
		condition: v1alpha1.ConditionTeamAccess,
		onReason:  v1alpha1.ReasonTeamMember, offReason: st.reason,
		onEvent: v1alpha1.ReasonTeamMember, offEvent: st.reason,
		onMsg:  fmt.Sprintf("namespace %s is in team %s", ga.Namespace, ga.Status.Team),
		offMsg: off + held,
	}, st.status == metav1.ConditionTrue)
}

// assignmentsOfTeam maps a GPUTeam to the assignments admitted in its team
// (status.team, through the cache index), so that switching a team off or on
// re-evaluates them. A failed list, a timeout included, is logged: those
// assignments see the change on their next reconcile.
func (r *GPUReservationReconciler) assignmentsOfTeam(ctx context.Context, obj client.Object) []reconcile.Request {
	gt, ok := obj.(*v1alpha1.GPUTeam)
	if !ok || gt.Spec.Team == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list, client.MatchingFields{gpuReservationTeamField: gt.Spec.Team}); err != nil {
		logf.FromContext(ctx).Error(err, "list the assignments of a team: a GPUTeam change is not applied to them until their next reconcile", "team", gt.Spec.Team)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, ga := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
	}
	return reqs
}

// allAssignments maps a change of the team label keys to every assignment:
// each one's team is read again under the new keys.
func (r *GPUReservationReconciler) allAssignments(ctx context.Context, _ client.Object) []reconcile.Request {
	ctx, cancel := context.WithTimeout(ctx, mapTimeout)
	defer cancel()
	var list v1alpha1.GPUReservationList
	if err := r.client.List(ctx, &list); err != nil {
		logf.FromContext(ctx).Error(err, "list assignments after a change of the team label keys")
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, ga := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ga.Namespace, Name: ga.Name}})
	}
	return reqs
}
