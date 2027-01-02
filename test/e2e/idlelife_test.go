//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// idleLife is the one reservation of TestIdleFlag: what it held at the start it
// must hold at every look.
type idleLife struct {
	set  usageSettings
	u    *deviceUse
	pod  *corev1.Pod
	want string // what it holds (holding)
	mib  int    // simulated: the memory it was last seen with

	release, lifetime string // what idleWatch wants of them in the steps that come
}

// TestIdleFlag is the life of one reservation with a pod on its claim. Under load
// it is never called idle. Unused, it is flagged and told once, and it keeps its
// GPU, claim and pod: with the stored release Off, with it set On meanwhile, as a
// Lifetime that waits for its approval, and as an approved one. Used again, the
// flag goes. Each step without load ends only when two readings lie behind the
// time at which a product that releases would have done it; TestIdleLifeRed shows
// that they find one. With the simulated source the readings also stop in between,
// and the controller restarts. About 30 minutes, on a real card an hour.
func TestIdleFlag(t *testing.T) {
	requireHistoryStep(t)
	requireAssignmentAPI(t)
	set := setIdleRelease(t, usage.ReleaseOff)
	team := newTeam(t, "idle")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, lifetimePool(card.first.slice))
	ga := lifetimeRequest(t, ns, "life")
	ga.Spec.Kind, ga.Spec.Duration = "", &metav1.Duration{Duration: idleLifeEnd}
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, 3*time.Minute, "phase Reserved with claim and device", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.ClaimName != "" && g.Status.Device != "" && g.Status.ExpiresAt != nil
	})
	l := &idleLife{set: set, u: loadOf(t, got), release: usage.ReleaseOff}
	if l.pod = l.u.pod; l.pod == nil {
		l.pod = runConsumer(t, got)
	}
	l.want = held(t, stillUnreleased(t, ga), l.pod)
	release := func() time.Time { return clusterNow(t).Add(set.delay + set.slack) }

	l.used(t, "under load")

	l.u.idle(t)
	until := waitFlagged(t, ga, set)
	flagged := stillUnreleased(t, ga)
	if err := set.idleAfterLoad(flagged.Status.Usage.IdleSince.Time, l.u.started, l.u.stopped); err != nil {
		t.Error(err)
	}
	waitTold(t, ga)
	l.stays(t, "release Off", until)

	setParam(t, usage.ParamIdleRelease, "On")
	l.release = "On"
	l.stays(t, "release On", release())
	toldOnce(t, ga)

	if !card.real {
		l.outages(t)
	}

	asked := got.DeepCopy()
	if err := changeSame(k8sClient, asked, map[string]any{"spec": map[string]any{"kind": "Lifetime"}}); err != nil {
		t.Fatalf("ask for a Lifetime: %v", err)
	}
	waitForAssignment(t, ga, time.Minute, "the Lifetime waiting for its approval", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionLifetime, metav1.ConditionFalse, v1alpha1.ReasonAwaitingApproval)
	})
	l.lifetime = v1alpha1.ReasonAwaitingApproval
	l.stays(t, "a Lifetime not approved", release())

	approveAsClusterAdmin(t, asked)
	active := waitActive(t, ga)
	l.lifetime = v1alpha1.ReasonLifetimeActive
	// Only its end is another one: it has none any more.
	l.want = strings.Replace(l.want, fmt.Sprintf(" until %s,", got.Status.ExpiresAt), fmt.Sprintf(" until %s,", active.Status.ExpiresAt), 1)
	l.stays(t, "an approved Lifetime", release())
	if card.real {
		toldOnce(t, ga)
	}

	l.used(t, "used again")
	l.away(t, got)
}

// used has the GPU used, and fails the test when the reservation is called idle, or
// an idle time runs, once the product has read the use, for longer than the
// threshold.
func (l *idleLife) used(t *testing.T, step string) {
	t.Helper()
	l.u.busy(t)
	waitInUse(t, l.u.ga, l.set)
	for end := clusterNow(t).Add(l.set.threshold + l.set.slack); !clusterNow(t).After(end); time.Sleep(5 * time.Second) {
		cur := stillUnreleased(t, l.u.ga)
		if !idleIs(cur, metav1.ConditionFalse, v1alpha1.ReasonActive) || cur.Status.Usage == nil || cur.Status.Usage.IdleSince != nil {
			t.Fatalf("%s: usage %+v, Idle %q; want it never called idle", step, cur.Status.Usage, conditionMessage(cur, v1alpha1.ConditionIdle))
		}
		l.same(t, step, cur)
	}
	if card.real {
		l.u.seenBusy(t)
		stillRunning(t, l.pod)
	}
}

// stays looks at the unused reservation until two readings lie behind until
// (idleWatch).
func (l *idleLife) stays(t *testing.T, step string, until time.Time) {
	t.Helper()
	w := idleWatch{until: until, apart: l.set.apart, release: l.release, lifetime: l.lifetime}
	for give := time.Now().Add(untilCluster(t, until) + l.set.wait + historyWait); ; time.Sleep(5 * time.Second) {
		var fine *v1alpha1.UsageSeries
		if card.real {
			var h v1alpha1.GPUUsageHistory
			if err := again(func(ctx context.Context) error { return k8sClient.Get(ctx, client.ObjectKeyFromObject(l.u.ga), &h) }); err != nil || h.Spec.Fine == nil {
				t.Fatalf("%s: the history: %v, %+v", step, err, h.Spec)
			}
			fine = h.Spec.Fine
		} else if clusterNow(t).After(until) {
			// Figures alone are stored every 5 minutes, a higher peak at once.
			l.mib += 16
			setSimDevice(t, l.u.uuid, l.u.instance, simSeries(l.u.uuid, l.u.instance, 0, 1024+l.mib))
		}
		var cur v1alpha1.GPUReservation
		if err := again(func(ctx context.Context) error { return same(k8sClient, l.u.ga).into(ctx, &cur) }); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		stored, _ := paramValue(t, usage.ParamIdleRelease)
		over, err := w.look(&cur, fine, stored)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		l.same(t, step, &cur)
		if over {
			return
		}
		if time.Now().After(give) {
			t.Fatalf("%s: the readings after %s are from %s to %s, want two", step, until, w.first, w.last)
		}
	}
}

// same fails the test unless the reservation has what it had.
func (l *idleLife) same(t *testing.T, step string, cur *v1alpha1.GPUReservation) {
	t.Helper()
	if now := held(t, cur, l.pod); now != l.want {
		t.Fatalf("%s: %s\nwant %s", step, now, l.want)
	}
}

// outages takes the simulated readings away for longer than a release would have
// taken, gives them back and restarts the controller.
func (l *idleLife) outages(t *testing.T) {
	t.Helper()
	setSimDevice(t, l.u.uuid, l.u.instance, "")
	waitForAssignment(t, l.u.ga, usageWait, "Idle Unknown", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable)
	})
	l.same(t, "the source down", staysUnreleased(t, l.u.ga, clusterNow(t).Add(l.set.delay+l.set.slack)))
	l.u.idle(t)
	// The outage started the idle clock again: a release is due after it.
	l.stays(t, "the source back", waitFlagged(t, l.u.ga, l.set))

	restartController(t)
	l.stays(t, "the controller restarted", clusterNow(t).Add(l.set.delay+l.set.slack))
}

// away releases the reservation and waits until it, its claim and its pod are gone.
func (l *idleLife) away(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	if card.real {
		settleLoad(t, l.pod)
	}
	deleteAssignment(t, ga)
	for _, obj := range []client.Object{ga, getClaimObject(ga), l.pod} {
		waitDeleted(t, obj)
	}
}

// getClaimObject names the reservation's claim.
func getClaimObject(ga *v1alpha1.GPUReservation) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ga.Namespace, Name: ga.Status.ClaimName}}
}

// waitDeleted waits until the object is not there.
func waitDeleted(t *testing.T, obj client.Object) {
	t.Helper()
	obj = obj.DeepCopyObject().(client.Object)
	poll(t, 2*time.Minute, obj.GetName()+" gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		return apierrors.IsNotFound(err), fmt.Sprintf("%T: %v", obj, err)
	})
}
