//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// The idle flag (decision 128): with the simulated activity source, the idle
// threshold at 1m, and the release of idle reservations On after 2m in the
// stored settings, which have no effect, an unused reservation is flagged,
// told once, and never released.

const (
	idleReleaseDelay = usage.MinReleaseDelay
	// releaseSlack covers the poll interval (10s in the development
	// component), the status write and the requeue around a date.
	releaseSlack = 40 * time.Second
)

// setIdleRelease sets the idle settings of these tests: threshold 1m, and the
// release On or Off after 2m, which has no effect.
func setIdleRelease(t *testing.T, release string) {
	t.Helper()
	requireSimulatedActivity(t)
	setParam(t, usage.ParamIdleThreshold, "1m")
	setParam(t, usage.ParamIdleReleaseDelay, idleReleaseDelay.String())
	setParam(t, usage.ParamIdleRelease, release)
}

// simDevices are the simulated series of the devices the running tests
// drive, so that parallel tests each set their own device's series in the
// one ConfigMap; unlisted devices are unknown. original is what the
// ConfigMap held before the first test set a device (nil: none existed).
var simDevices = struct {
	sync.Mutex
	series   map[string]string
	original map[string]string
	existed  bool
}{series: map[string]string{}}

// setSimDevice sets the simulated activity of one device (series "" removes
// it, so the device reads unknown) and removes it when the test ends; once
// no test drives a device, the ConfigMap is restored.
func setSimDevice(t *testing.T, uuid, instance, series string) {
	t.Helper()
	key := uuid + "/" + instance
	update := func(series string) error {
		simDevices.Lock()
		defer simDevices.Unlock()
		if len(simDevices.series) == 0 {
			if err := saveSimActivity(); err != nil {
				return err
			}
		}
		if series == "" {
			delete(simDevices.series, key)
		} else {
			simDevices.series[key] = series
		}
		return writeSimActivity()
	}
	if err := update(series); err != nil {
		t.Fatalf("write %s: %v", simActivity, err)
	}
	t.Cleanup(func() {
		if err := update(""); err != nil {
			t.Errorf("remove the series of %s from %s: %v", key, simActivity, err)
		}
	})
}

// saveSimActivity records what the ConfigMap holds; simDevices must be locked.
func saveSimActivity() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cm corev1.ConfigMap
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: simActivity}, &cm)
	switch {
	case apierrors.IsNotFound(err):
		simDevices.original, simDevices.existed = nil, false
		return nil
	case err != nil:
		return err
	}
	simDevices.original, simDevices.existed = maps.Clone(cm.Data), true
	return nil
}

// writeSimActivity writes every driven device's series, unlisted devices
// unknown; with none left it restores the ConfigMap as it was. simDevices
// must be locked.
func writeSimActivity() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	key := client.ObjectKey{Namespace: policyNamespace, Name: simActivity}
	if len(simDevices.series) == 0 && !simDevices.existed {
		err := k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}})
		return client.IgnoreNotFound(err)
	}
	data := simDevices.original
	if len(simDevices.series) > 0 {
		keys := slices.Sorted(maps.Keys(simDevices.series))
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(simDevices.series[k])
		}
		data = map[string]string{"series": b.String(), "unlisted": "unknown"}
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cm corev1.ConfigMap
		err := k8sClient.Get(ctx, key, &cm)
		if apierrors.IsNotFound(err) {
			cm = corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Data: data}
			return k8sClient.Create(ctx, &cm)
		}
		if err != nil {
			return err
		}
		cm.Data = data
		return k8sClient.Update(ctx, &cm)
	})
}

// idleAssignment reserves a 20Gi slice in a new namespace and makes the
// simulated source report its device at 0 %.
func idleAssignment(t *testing.T, prefix string) (*v1alpha1.GPUReservation, string, string) {
	t.Helper()
	ga, uuid, instance := reservedIdleable(t, prefix)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0, 0))
	return ga, uuid, instance
}

// reservedIdleable reserves as idleAssignment does but leaves the device
// unlisted (usage unknown, no idle clock) until the test writes its series.
func reservedIdleable(t *testing.T, prefix string) (*v1alpha1.GPUReservation, string, string) {
	t.Helper()
	_, ga := reservedAssignment(t, prefix)
	uuid, instance := simDevice(t, ga)
	return ga, uuid, instance
}

// waitFlagged waits for the idle flag and returns the time, well past the
// stored release delay, until which the reservation must stay.
func waitFlagged(t *testing.T, ga *v1alpha1.GPUReservation) time.Time {
	t.Helper()
	got := waitForAssignment(t, ga, 3*time.Minute, "Idle True (NoActivity)", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})
	return got.Status.Usage.IdleSince.Add(idleReleaseDelay + releaseSlack)
}

// waitForReservationEvent waits for an event of the reason on the
// reservation (by UID, so a reservation made again under the name is not it)
// and returns it.
func waitForReservationEvent(t *testing.T, ga *v1alpha1.GPUReservation, eventType, reason string, timeout time.Duration) corev1.Event {
	t.Helper()
	var found corev1.Event
	poll(t, timeout, eventType+" event "+reason+" on "+ga.Name, func(ctx context.Context) (bool, string) {
		var list corev1.EventList
		if err := k8sClient.List(ctx, &list, client.InNamespace(ga.Namespace)); err != nil {
			return false, err.Error()
		}
		var seen []string
		for _, e := range list.Items {
			if e.InvolvedObject.UID == ga.UID {
				if e.Type == eventType && e.Reason == reason {
					found = e
					return true, ""
				}
				seen = append(seen, e.Reason)
			}
		}
		return false, fmt.Sprintf("events %v", seen)
	})
	return found
}

// staysUnreleased checks, until the time given (a cluster time) on the
// cluster's clock, that the reservation is still Reserved and not deleted,
// with no date of a release or a deletion.
func staysUnreleased(t *testing.T, ga *v1alpha1.GPUReservation, until time.Time) *v1alpha1.GPUReservation {
	t.Helper()
	var cur v1alpha1.GPUReservation
	for {
		if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
			t.Fatalf("read %s: %v", ga.Name, err)
		}
		if !cur.DeletionTimestamp.IsZero() || cur.Status.Phase != v1alpha1.PhaseReserved || cur.Status.DeleteAfter != nil ||
			cur.Status.Usage != nil && cur.Status.Usage.ReleaseAt != nil ||
			meta.FindStatusCondition(cur.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled) != nil {
			t.Fatalf("%s: phase %s, deletion %v, deleteAfter %v, usage %+v; want it Reserved with no release",
				ga.Name, cur.Status.Phase, cur.DeletionTimestamp, cur.Status.DeleteAfter, cur.Status.Usage)
		}
		if clusterNow(t).After(until) {
			return &cur
		}
		time.Sleep(5 * time.Second)
	}
}

// portalPages are the portal sessions of the namespace's user and of an
// administrator.
type portalPages struct {
	host        string
	user, admin *http.Client
}

// idlePages gives the test user edit on ns and logs both in.
func idlePages(t *testing.T, ns string) portalPages {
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

// showIdle checks the pages while the GPU is unused: the warning on My
// reservations and the Usage cell of the Admin table. Neither names a release.
func (p portalPages) showIdle(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	for _, c := range []struct {
		c          *http.Client
		path, want string
	}{
		{p.user, "/namespaces", "No GPU use seen since "},
		{p.admin, "/admin?namespace=" + ga.Namespace, ">Idle since "},
	} {
		poll(t, time.Minute, c.path+" shows "+ga.Name+" idle", func(context.Context) (bool, string) {
			code, _, b, err := portalDo(c.c, http.MethodGet, p.host, c.path, nil)
			if err != nil {
				return false, err.Error()
			}
			page := string(b)
			if strings.Contains(page, "will be released") || strings.Contains(page, "Release at ") {
				t.Fatalf("%s promises a release", c.path)
			}
			return code == http.StatusOK && strings.Contains(page, c.want), fmt.Sprintf("status %d", code)
		})
	}
}

// TestIdleRelease: nothing is released for inactivity. The scenarios run in
// parallel, each on its own device and namespace.
func TestIdleRelease(t *testing.T) {
	setIdleRelease(t, "On")
	t.Run("scenarios", func(t *testing.T) {
		t.Run("NotReleased", func(t *testing.T) { t.Parallel(); idleNotReleased(t) })
		t.Run("ClearedByActivity", func(t *testing.T) { t.Parallel(); idleClearedByActivity(t) })
		t.Run("SourceDown", func(t *testing.T) { t.Parallel(); idleSourceDown(t) })
		t.Run("Lifetime", func(t *testing.T) { t.Parallel(); idleLifetime(t) })
	})
}

// idleNotReleased: an unused reservation with a pod on its claim is flagged,
// gets one Warning event, which the pages agree with, and keeps its GPU and
// its pod.
func idleNotReleased(t *testing.T) {
	ga, uuid, instance := reservedIdleable(t, "idle-stays")
	pod := consumerPod(ga.Namespace, "user", ga.Status.ClaimName)
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	pages := idlePages(t, ga.Namespace)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0, 0))
	until := waitFlagged(t, ga)
	told := waitForReservationEvent(t, ga, corev1.EventTypeWarning, "GPUIdle", time.Minute)
	if !strings.HasPrefix(told.Message, "no GPU use seen since ") {
		t.Errorf("warning %q", told.Message)
	}
	pages.showIdle(t, ga)
	got := staysUnreleased(t, ga, until)
	if !idleIs(got, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) || got.Status.Device != ga.Status.Device {
		t.Errorf("Idle %q on %s, want it flagged on %s", conditionMessage(got, v1alpha1.ConditionIdle), got.Status.Device, ga.Status.Device)
	}
	var cur corev1.Pod
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(pod), &cur); err != nil || !cur.DeletionTimestamp.IsZero() {
		t.Errorf("its pod: %v, deletion %v; want it untouched", err, cur.DeletionTimestamp)
	}
	var list corev1.EventList
	if err := k8sClient.List(opContext(t), &list, client.InNamespace(ga.Namespace)); err != nil {
		t.Fatal(err)
	}
	times := int32(0)
	for _, e := range list.Items {
		if e.InvolvedObject.UID == ga.UID && e.Reason == "GPUIdle" {
			times += max(e.Count, 1)
		}
	}
	if times != 1 {
		t.Errorf("told %d times, want once", times)
	}
}

// held names what a reservation with a running pod holds: itself, its claim
// with the device, and the pod, each by UID. A replacement of any shows.
func held(t *testing.T, ga *v1alpha1.GPUReservation, pod *corev1.Pod) string {
	t.Helper()
	var cur v1alpha1.GPUReservation
	var p corev1.Pod
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
		t.Fatalf("read %s: %v", ga.Name, err)
	}
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(pod), &p); err != nil {
		t.Fatalf("read pod %s: %v", pod.Name, err)
	}
	claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
	if claim.Status.Allocation == nil {
		t.Fatalf("claim %s has no device", claim.Name)
	}
	return fmt.Sprintf("reservation %s until %s, claim %s with %s, pod %s %s deleted %v", cur.UID, cur.Status.ExpiresAt, claim.UID,
		claim.Status.Allocation.Devices.Results[0].Device, p.UID, p.Status.Phase, p.DeletionTimestamp)
}

// freshlyIdle waits for a reading after since that still says idle, so that a
// poller that stopped proves nothing.
func freshlyIdle(t *testing.T, ga *v1alpha1.GPUReservation, since time.Time) *v1alpha1.GPUReservation {
	t.Helper()
	// The figures are stored every 5 minutes at the latest.
	return waitForAssignment(t, ga, 7*time.Minute, "Idle True with a reading after "+since.Format(time.TimeOnly), func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.SampledAt != nil &&
			g.Status.Usage.SampledAt.After(since)
	})
}

// TestIdleReleaseOff: the same reservation, its claim and its running pod stay
// with the stored release Off, switched On while it has been idle longer than
// the delay, over an outage of the source longer than the delay, and over a
// restart of the controller. Each step sees fresh figures. About 15 minutes.
func TestIdleReleaseOff(t *testing.T) {
	setIdleRelease(t, "Off")
	ga, uuid, instance := reservedIdleable(t, "idle-off")
	pod := consumerPod(ga.Namespace, "user", ga.Status.ClaimName)
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create consumer pod: %v", err)
	}
	poll(t, 3*time.Minute, "the consumer pod running", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &cur)
		return err == nil && cur.Status.Phase == corev1.PodRunning, fmt.Sprintf("%s %v", cur.Status.Phase, err)
	})
	before := held(t, ga, pod)
	same := func(step string) {
		t.Helper()
		if now := held(t, ga, pod); now != before {
			t.Fatalf("%s: %s\nwant %s", step, now, before)
		}
	}
	idle := simSeries(uuid, instance, 0, 0)
	setSimDevice(t, uuid, instance, idle)
	staysUnreleased(t, ga, waitFlagged(t, ga))
	same("release Off")

	setParam(t, usage.ParamIdleRelease, "On")
	changed := clusterNow(t)
	staysUnreleased(t, ga, changed.Add(idleReleaseDelay+releaseSlack))
	freshlyIdle(t, ga, changed)
	same("release On")

	setSimDevice(t, uuid, instance, "")
	waitForAssignment(t, ga, usageWait, "Idle Unknown", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable)
	})
	staysUnreleased(t, ga, clusterNow(t).Add(idleReleaseDelay+releaseSlack))
	setSimDevice(t, uuid, instance, idle)
	freshlyIdle(t, ga, clusterNow(t))
	same("the source down and back")

	restartController(t)
	restarted := clusterNow(t)
	staysUnreleased(t, ga, restarted.Add(idleReleaseDelay+releaseSlack))
	freshlyIdle(t, ga, restarted)
	same("the controller restarted")
}

// idleClearedByActivity: GPU activity clears the flag.
func idleClearedByActivity(t *testing.T) {
	ga, uuid, instance := idleAssignment(t, "idle-used")
	until := waitFlagged(t, ga)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0.5, 1024))
	waitForAssignment(t, ga, usageWait, "Idle False (Active)", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive)
	})
	staysUnreleased(t, ga, until)
}

// idleSourceDown: readings that stop after the flag make the usage unknown,
// and nothing is released.
func idleSourceDown(t *testing.T) {
	ga, uuid, instance := idleAssignment(t, "idle-down")
	until := waitFlagged(t, ga)
	setSimDevice(t, uuid, instance, "")
	waitForAssignment(t, ga, usageWait, "Idle Unknown", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable)
	})
	staysUnreleased(t, ga, until)
}

// idleLifetime: an active Lifetime reservation (approved as
// lifetime_test.go does) with no GPU activity is flagged idle and stays.
func idleLifetime(t *testing.T) {
	requireAssignmentAPI(t)
	team := newTeam(t, "idle-lt")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, lifetimePool("20Gi"))
	ga := lifetimeRequest(t, ns, "forever")
	reserved(t, ga)
	approveAsClusterAdmin(t, ga)
	active := waitActive(t, ga)
	uuid, instance := simDevice(t, active)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0, 0))

	got := staysUnreleased(t, ga, waitFlagged(t, ga))
	if !condition(got, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive) {
		t.Errorf("an idle active Lifetime: %q", conditionMessage(got, v1alpha1.ConditionLifetime))
	}
}
