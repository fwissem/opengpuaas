//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// Idle release (decision 25, step 8b): with the simulated activity source,
// the idle threshold at 1m and the release delay at 4m (so the warning lead
// is 2m), an idle Timed reservation is warned and then released. The
// settings are restored when each test ends; the suite's default (48h)
// releases nothing in the other scenarios.

const (
	idleReleaseDelay = 4 * time.Minute
	idleReleaseLead  = 2 * time.Minute
	// releaseSlack covers the poll interval (10s in the development
	// component), the status write and the requeue around a date.
	releaseSlack = 40 * time.Second
)

// setIdleRelease sets the idle settings of these tests: threshold 1m, the
// release On or Off after 4m.
func setIdleRelease(t *testing.T, release string) {
	t.Helper()
	requireSimulatedActivity(t)
	setParam(t, usage.ParamIdleThreshold, "1m")
	setParam(t, usage.ParamIdleReleaseDelay, idleReleaseDelay.String())
	setParam(t, usage.ParamIdleRelease, release)
}

// idleAssignment reserves a 20Gi slice in a new namespace and makes the
// simulated source report its device at 0 %.
func idleAssignment(t *testing.T, prefix string) (*v1alpha1.GPUReservation, string, string) {
	t.Helper()
	_, ga := reservedAssignment(t, prefix)
	uuid, instance := simDevice(t, ga)
	setSimActivity(t, simSeries(uuid, instance, 0, 0), "unknown")
	return ga, uuid, instance
}

// waitScheduled waits for the warning: IdleReleaseScheduled True with a
// release date about the delay after idleSince (at least the lead after the
// warning), and the Warning event.
func waitScheduled(t *testing.T, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	t.Helper()
	got := waitForAssignment(t, ga, idleReleaseDelay, "IdleReleaseScheduled True with releaseAt", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, v1alpha1.ReasonReleaseScheduled) &&
			g.Status.Usage != nil && g.Status.Usage.ReleaseAt != nil && g.Status.Usage.IdleSince != nil
	})
	u := got.Status.Usage
	if want := u.IdleSince.Add(idleReleaseDelay); u.ReleaseAt.Before(&metav1.Time{Time: want}) || u.ReleaseAt.Time.After(want.Add(releaseSlack)) {
		t.Errorf("releaseAt %s, want about idleSince %s + %s", u.ReleaseAt, u.IdleSince, idleReleaseDelay)
	}
	if msg := conditionMessage(got, v1alpha1.ConditionIdleReleaseScheduled); !strings.Contains(msg, "unless its GPU is used") {
		t.Errorf("warning message %q", msg)
	}
	waitForReservationEvent(t, ga, corev1.EventTypeWarning, "IdleReleaseScheduled", time.Minute)
	return got
}

// waitForReservationEvent waits for an event of the reason on the
// reservation (by UID, so a reservation made again under the name is not it).
func waitForReservationEvent(t *testing.T, ga *v1alpha1.GPUReservation, eventType, reason string, timeout time.Duration) {
	t.Helper()
	poll(t, timeout, eventType+" event "+reason+" on "+ga.Name, func(ctx context.Context) (bool, string) {
		var list corev1.EventList
		if err := k8sClient.List(ctx, &list, client.InNamespace(ga.Namespace)); err != nil {
			return false, err.Error()
		}
		var seen []string
		for _, e := range list.Items {
			if e.InvolvedObject.UID == ga.UID {
				if e.Type == eventType && e.Reason == reason {
					return true, ""
				}
				seen = append(seen, e.Reason)
			}
		}
		return false, fmt.Sprintf("events %v", seen)
	})
}

// staysUnreleased checks, until the time given, that the reservation is
// still Reserved, not deleted and has no release scheduled.
func staysUnreleased(t *testing.T, ga *v1alpha1.GPUReservation, until time.Time) *v1alpha1.GPUReservation {
	t.Helper()
	var cur v1alpha1.GPUReservation
	for {
		if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
			t.Fatalf("read %s: %v", ga.Name, err)
		}
		if !cur.DeletionTimestamp.IsZero() || cur.Status.Phase != v1alpha1.PhaseReserved ||
			condition(&cur, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, v1alpha1.ReasonReleaseScheduled) {
			t.Fatalf("%s: phase %s, deletion %v, IdleReleaseScheduled %q; want it Reserved with no release",
				ga.Name, cur.Status.Phase, cur.DeletionTimestamp, conditionMessage(&cur, v1alpha1.ConditionIdleReleaseScheduled))
		}
		if time.Now().After(until) {
			return &cur
		}
		time.Sleep(5 * time.Second)
	}
}

// idleReleasedTotal reads opengpuaas_reservations_idle_released_total of the
// pool from the controller's /metrics.
func idleReleasedTotal(t *testing.T, ns, pool string) float64 {
	t.Helper()
	token := serviceAccountToken(t, ns, "idle-metrics-reader")
	bindMetricsReader(t, ns, "idle-metrics-reader")
	ca := serviceCA(t)
	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	var v float64
	poll(t, 2*time.Minute, "the idle release counter of "+pool, func(context.Context) (bool, string) {
		code, body := metricsGet(t, ca, ep.service, addr, token)
		if code != http.StatusOK {
			return false, fmt.Sprintf("status %d", code)
		}
		parser := expfmt.NewTextParser(model.UTF8Validation)
		families, err := parser.TextToMetricFamilies(strings.NewReader(body))
		if err != nil {
			return false, "parse: " + err.Error()
		}
		m := findSeries(families["opengpuaas_reservations_idle_released_total"], map[string]string{"pool": pool})
		if m == nil {
			return false, "no series for pool " + pool
		}
		v = m.GetCounter().GetValue()
		return true, ""
	})
	return v
}

// portalPages are the portal sessions of the namespace's user and of an
// administrator, opened before the warning so that the checks fit in its
// lead.
type portalPages struct {
	host        string
	user, admin *http.Client
}

// releasePages gives the test user edit on ns and logs both in.
func releasePages(t *testing.T, ns string) portalPages {
	t.Helper()
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	grantEdit(t, ns)
	bindPortalAdmin(t)
	return portalPages{
		host:  host,
		user:  portalLogin(t, host, tr, oauth, testUser, password),
		admin: portalLogin(t, host, tr, oauth, adminTestUser, password),
	}
}

// showRelease checks the pages of step 8b-2 while the release is scheduled:
// the warning on My namespaces and the State column of the Admin table.
func (p portalPages) showRelease(t *testing.T, ga *v1alpha1.GPUReservation, releaseAt time.Time) {
	t.Helper()
	at := releaseAt.UTC().Format("2006-01-02 15:04 UTC")
	for _, c := range []struct {
		c          *http.Client
		path, want string
	}{
		{p.user, "/namespaces", "This reservation will be released at " + at},
		{p.admin, "/admin?namespace=" + ga.Namespace, `<span class="label label-red">Release at ` + at + `</span>`},
	} {
		poll(t, time.Minute, c.path+" shows the release of "+ga.Name, func(context.Context) (bool, string) {
			code, _, b, err := portalDo(c.c, http.MethodGet, p.host, c.path, nil)
			if err != nil {
				return false, err.Error()
			}
			return code == http.StatusOK && strings.Contains(string(b), c.want), fmt.Sprintf("status %d", code)
		})
	}
}

// TestIdleRelease: an idle reservation with a pod on its claim gets the
// Warning IdleReleaseScheduled with releaseAt about idleSince + 4m, which
// the portal shows (the user's warning, the Admin State column); at that
// date it is released (IdleReleased, DeletedAfterExpiry), the pod is stopped
// and the counter rises by one.
func TestIdleRelease(t *testing.T) {
	setIdleRelease(t, "On")
	ga, _, _ := idleAssignment(t, "idle-release")
	before := idleReleasedTotal(t, ga.Namespace, ga.Spec.Pool)
	pod := consumerPod(ga.Namespace, "user", ga.Status.ClaimName)
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	pages := releasePages(t, ga.Namespace)
	scheduled := waitScheduled(t, ga)
	releaseAt := scheduled.Status.Usage.ReleaseAt.Time
	pages.showRelease(t, ga, releaseAt)

	poll(t, time.Until(releaseAt)+2*time.Minute, "the reservation and its claim gone", func(ctx context.Context) (bool, string) {
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ga.Status.ClaimName}, &resourcev1.ResourceClaim{})
		return apierrors.IsNotFound(gerr) && apierrors.IsNotFound(cerr), fmt.Sprintf("reservation: %v, claim: %v", gerr, cerr)
	})
	if early := time.Until(releaseAt); early > 0 {
		t.Errorf("released %s before its release date %s", early, releaseAt)
	}
	waitForReservationEvent(t, ga, corev1.EventTypeNormal, "IdleReleased", time.Minute)
	waitForReservationEvent(t, ga, corev1.EventTypeNormal, "DeletedAfterExpiry", time.Minute)
	poll(t, time.Minute, "the consumer pod stopped", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &cur)
		return apierrors.IsNotFound(err) || !cur.DeletionTimestamp.IsZero(), fmt.Sprint(err)
	})
	if after := idleReleasedTotal(t, ga.Namespace, ga.Spec.Pool); after-before != 1 {
		t.Errorf("opengpuaas_reservations_idle_released_total{pool=%s} rose by %v, want 1", ga.Spec.Pool, after-before)
	}
}

// TestIdleReleaseOff: with idleRelease Off an idle reservation is flagged and
// still there after the delay plus two minutes.
func TestIdleReleaseOff(t *testing.T) {
	setIdleRelease(t, "Off")
	ga, _, _ := idleAssignment(t, "idle-off")
	idle := waitForAssignment(t, ga, 3*time.Minute, "Idle True (NoActivity)", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})
	got := staysUnreleased(t, ga, idle.Status.Usage.IdleSince.Add(idleReleaseDelay+2*time.Minute))
	if got.Status.Usage == nil || got.Status.Usage.ReleaseAt != nil || !idleIs(got, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) {
		t.Errorf("after the delay with the release off: usage %+v, Idle %q", got.Status.Usage, conditionMessage(got, v1alpha1.ConditionIdle))
	}
}

// TestIdleReleaseCancelledOnActivity: GPU activity after the warning
// withdraws the release (IdleReleaseCancelled) and nothing is released at
// the date that was announced.
func TestIdleReleaseCancelledOnActivity(t *testing.T) {
	setIdleRelease(t, "On")
	ga, uuid, instance := idleAssignment(t, "idle-cancel")
	releaseAt := waitScheduled(t, ga).Status.Usage.ReleaseAt.Time

	setSimActivity(t, simSeries(uuid, instance, 0.5, 1024), "unknown")
	waitForAssignment(t, ga, usageWait, "IdleReleaseScheduled False (IdleReleaseCancelled) and Idle False", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled) &&
			idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive) && g.Status.Usage != nil && g.Status.Usage.ReleaseAt == nil
	})
	waitForReservationEvent(t, ga, corev1.EventTypeNormal, "IdleReleaseCancelled", time.Minute)
	staysUnreleased(t, ga, releaseAt.Add(releaseSlack))
}

// TestIdleReleaseSourceDown: the device's readings removed after the warning
// make its usage unknown: the release is withdrawn and nothing is released
// at the announced date.
func TestIdleReleaseSourceDown(t *testing.T) {
	setIdleRelease(t, "On")
	ga, _, _ := idleAssignment(t, "idle-down")
	releaseAt := waitScheduled(t, ga).Status.Usage.ReleaseAt.Time

	setSimActivity(t, "", "unknown")
	got := waitForAssignment(t, ga, usageWait, "Idle Unknown, the release withdrawn", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) &&
			condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled) &&
			g.Status.Usage != nil && g.Status.Usage.ReleaseAt == nil
	})
	if msg := conditionMessage(got, v1alpha1.ConditionIdleReleaseScheduled); !strings.Contains(msg, "unknown") {
		t.Errorf("withdrawal message %q does not say the usage is unknown", msg)
	}
	staysUnreleased(t, ga, releaseAt.Add(releaseSlack))
}

// TestIdleReleaseLifetime: an active Lifetime reservation (approved as
// lifetime_test.go does) with no GPU activity is flagged idle and never
// scheduled or released.
func TestIdleReleaseLifetime(t *testing.T) {
	setIdleRelease(t, "On")
	requireAssignmentAPI(t)
	team := newTeam(t, "idle-lt")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, lifetimePool("20Gi"))
	ga := lifetimeRequest(ns, "forever")
	reserved(t, ga)
	approveAsClusterAdmin(t, ga)
	active := waitActive(t, ga)
	uuid, instance := simDevice(t, active)
	setSimActivity(t, simSeries(uuid, instance, 0, 0), "unknown")

	idle := waitForAssignment(t, ga, 3*time.Minute, "Idle True (NoActivity)", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})
	got := staysUnreleased(t, ga, idle.Status.Usage.IdleSince.Add(idleReleaseDelay+releaseSlack))
	if got.Status.Usage.ReleaseAt != nil || !condition(got, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive) {
		t.Errorf("an idle active Lifetime: releaseAt %v, Lifetime %q", got.Status.Usage.ReleaseAt, conditionMessage(got, v1alpha1.ConditionLifetime))
	}
}

// TestReserveAgainAfterIdleRelease: once an idle reservation is released,
// the user reserves again under the same name and gets a GPU (the team
// quota bounds it).
func TestReserveAgainAfterIdleRelease(t *testing.T) {
	setIdleRelease(t, "On")
	ga, _, _ := idleAssignment(t, "idle-again")
	releaseAt := waitScheduled(t, ga).Status.Usage.ReleaseAt.Time
	poll(t, time.Until(releaseAt)+2*time.Minute, "the released reservation gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})

	again := newAssignment(ga.Namespace, ga.Name)
	createAssignment(t, again)
	got := waitForAssignment(t, again, 3*time.Minute, "Reserved again", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != ""
	})
	if got.UID == ga.UID || meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled) != nil {
		t.Errorf("reserved again: uid %s (was %s), conditions %v", got.UID, ga.UID, got.Status.Conditions)
	}
}
