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
//
// On a real card TestIdleFlag shows it, in the life of one reservation with a
// real load: the scenarios here write the figures, or need several slices alone of
// their size.

// releaseSlack covers the poll interval (10s in the development component),
// the status write and the requeue around a date.
const releaseSlack = 40 * time.Second

// setIdleRelease sets the idle settings of these tests, threshold 1m and the
// release On or Off after 2m, which has no effect, and returns their times. On a
// real card they are the run's settings (realcard_usage_test.go).
func setIdleRelease(t *testing.T, release string) usageSettings {
	t.Helper()
	set := requireActivitySource(t)
	setParam(t, usage.ParamIdleThreshold, set.threshold.String())
	setParam(t, usage.ParamIdleReleaseDelay, set.delay.String())
	setParam(t, usage.ParamIdleRelease, release)
	return set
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
	requireWrittenFigures(t)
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

// idleAssignment reserves a slice in a new namespace and makes the simulated
// source report its device at 0 %.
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
func waitFlagged(t *testing.T, ga *v1alpha1.GPUReservation, set usageSettings) time.Time {
	t.Helper()
	got := waitForAssignment(t, ga, set.threshold+set.wait, "Idle True (NoActivity)", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})
	return got.Status.Usage.IdleSince.Add(set.delay + set.slack)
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
	for {
		cur := stillUnreleased(t, ga)
		if clusterNow(t).After(until) {
			return cur
		}
		time.Sleep(5 * time.Second)
	}
}

// stillUnreleased reads the reservation and checks that it is unreleased.
func stillUnreleased(t *testing.T, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	t.Helper()
	var cur v1alpha1.GPUReservation
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
		t.Fatalf("read %s: %v", ga.Name, err)
	}
	if err := unreleased(&cur); err != nil {
		t.Fatal(err)
	}
	return &cur
}

// staysIdle holds the reservation until the time given (staysUnreleased) and on
// to a reading later than that which still says idle; it returns the
// reservation with that reading, unreleased in the same read. Figures alone are
// stored every 5 minutes, a new peak at once, so the source then reports gib of
// memory, more than before, and still no activity.
func staysIdle(t *testing.T, ga *v1alpha1.GPUReservation, until time.Time, uuid, instance string, gib int) *v1alpha1.GPUReservation {
	t.Helper()
	staysUnreleased(t, ga, until)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0, gib*1024))
	for give := time.Now().Add(7 * time.Minute); ; time.Sleep(5 * time.Second) {
		cur := stillUnreleased(t, ga)
		err := idleAfter(cur, until)
		if err == nil {
			return cur
		}
		if time.Now().After(give) {
			t.Fatalf("%s: %v", ga.Name, err)
		}
	}
}

// runConsumer starts a pod on the reservation's claim and waits until it runs.
func runConsumer(t *testing.T, ga *v1alpha1.GPUReservation) *corev1.Pod {
	t.Helper()
	pod := consumerPod(ga.Namespace, "user", ga.Status.ClaimName)
	startPod(t, pod)
	return pod
}

// held is what the reservation, as read in cur, holds with its pod (holding),
// by its present claim.
func held(t *testing.T, cur *v1alpha1.GPUReservation, pod *corev1.Pod) string {
	t.Helper()
	var p corev1.Pod
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(pod), &p); err != nil {
		t.Fatalf("read pod %s: %v", pod.Name, err)
	}
	names, err := holding(cur, getClaim(t, cur.Namespace, cur.Status.ClaimName), &p)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// controllerMetrics binds a ServiceAccount of ns to the reader role once and
// returns what opens the controller's /metrics: each opening has a token of its
// own, as a token lasts 15 minutes and a scenario on a real card longer. On a real
// card it binds nothing and reads as the session's reader.
func controllerMetrics(t *testing.T, ns string) func() func() (string, error) {
	t.Helper()
	newToken := func() string { return readerToken(t) }
	if !card.real {
		const reader = "idle-metrics-reader"
		serviceAccountToken(t, ns, reader) // makes the account
		bindMetricsReader(t, ns, reader)
		newToken = func() string { return serviceAccountToken(t, ns, reader) }
	}
	ca := serviceCA(t)
	ep := metricsEndpoints[0]
	return func() func() (string, error) {
		t.Helper()
		token := newToken()
		addr := portForward(t, ep.service, ep.port)
		return func() (string, error) {
			code, body := metricsGet(t, ca, ep.service, addr, token)
			if code != http.StatusOK {
				return "", fmt.Errorf("status %d", code)
			}
			return body, nil
		}
	}
}

// waitInUse waits until the product has read the use that began: in use, no
// idle time running and no release date.
func waitInUse(t *testing.T, ga *v1alpha1.GPUReservation, set usageSettings) {
	t.Helper()
	waitForAssignment(t, ga, set.wait, "Idle False (Active), no idle time and no release", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive) && g.Status.Usage != nil && g.Status.Usage.LastActivity != nil &&
			g.Status.Usage.IdleSince == nil && g.Status.Usage.ReleaseAt == nil
	})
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
	set := setIdleRelease(t, "On")
	t.Run("scenarios", func(t *testing.T) {
		t.Run("NotReleased", func(t *testing.T) { t.Parallel(); idleNotReleased(t, set) })
		t.Run("ClearedByActivity", func(t *testing.T) { t.Parallel(); idleClearedByActivity(t, set) })
		t.Run("SourceDown", func(t *testing.T) { t.Parallel(); idleSourceDown(t, set) })
		t.Run("Lifetime", func(t *testing.T) { t.Parallel(); idleLifetime(t, set) })
	})
}

// idleNotReleased: an unused reservation with a pod on its claim is flagged,
// gets one Warning event, which the pages agree with, and keeps its GPU and
// its pod.
func idleNotReleased(t *testing.T, set usageSettings) {
	ga, uuid, instance := reservedIdleable(t, "idle-stays")
	pod := runConsumer(t, ga)
	before := held(t, stillUnreleased(t, ga), pod)
	pages := idlePages(t, ga.Namespace)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0, 0))
	until := waitFlagged(t, ga, set)
	told := waitForReservationEvent(t, ga, corev1.EventTypeWarning, "GPUIdle", time.Minute)
	if !strings.HasPrefix(told.Message, "no GPU use seen since ") {
		t.Errorf("warning %q", told.Message)
	}
	pages.showIdle(t, ga)
	if now := held(t, staysIdle(t, ga, until, uuid, instance, 1), pod); now != before {
		t.Errorf("%s\nwant %s", now, before)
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

// TestIdleReleaseOff: the same reservation, its claim and its running pod stay
// with the stored release Off, switched On while it has been idle longer than
// the delay, over an outage of the source longer than the delay, and over a
// restart of the controller. Each step ends with a reading later than the time
// at which a release would have been due. About 20 minutes; 40 when each
// reading waits for the 5 minutes of a write of figures alone.
func TestIdleReleaseOff(t *testing.T) {
	set := setIdleRelease(t, "Off")
	ga, uuid, instance := reservedIdleable(t, "idle-off")
	pod := runConsumer(t, ga)
	before := held(t, stillUnreleased(t, ga), pod)
	same := func(step string, cur *v1alpha1.GPUReservation) {
		t.Helper()
		if now := held(t, cur, pod); now != before {
			t.Fatalf("%s: %s\nwant %s", step, now, before)
		}
	}
	idle := simSeries(uuid, instance, 0, 0)
	setSimDevice(t, uuid, instance, idle)
	same("release Off", staysIdle(t, ga, waitFlagged(t, ga, set), uuid, instance, 1))

	setParam(t, usage.ParamIdleRelease, "On")
	same("release On", staysIdle(t, ga, clusterNow(t).Add(set.delay+set.slack), uuid, instance, 2))

	setSimDevice(t, uuid, instance, "")
	waitForAssignment(t, ga, usageWait, "Idle Unknown", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable)
	})
	same("the source down", staysUnreleased(t, ga, clusterNow(t).Add(set.delay+set.slack)))
	setSimDevice(t, uuid, instance, idle)
	// The outage started the idle clock again: a release is due after it.
	same("the source back", staysIdle(t, ga, waitFlagged(t, ga, set), uuid, instance, 3))

	restartController(t)
	same("the controller restarted", staysIdle(t, ga, clusterNow(t).Add(set.delay+set.slack), uuid, instance, 4))
}

// idleClearedByActivity: GPU activity clears the flag.
func idleClearedByActivity(t *testing.T, set usageSettings) {
	ga, uuid, instance := idleAssignment(t, "idle-used")
	until := waitFlagged(t, ga, set)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0.5, 1024))
	waitForAssignment(t, ga, usageWait, "Idle False (Active)", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive)
	})
	staysUnreleased(t, ga, until)
}

// idleSourceDown: readings that stop after the flag make the usage unknown,
// and nothing is released.
func idleSourceDown(t *testing.T, set usageSettings) {
	ga, uuid, instance := idleAssignment(t, "idle-down")
	until := waitFlagged(t, ga, set)
	setSimDevice(t, uuid, instance, "")
	waitForAssignment(t, ga, usageWait, "Idle Unknown", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable)
	})
	staysUnreleased(t, ga, until)
}

// idleLifetime: an active Lifetime reservation (approved as
// lifetime_test.go does) with no GPU activity is flagged idle and stays.
func idleLifetime(t *testing.T, set usageSettings) {
	requireAssignmentAPI(t)
	team := newTeam(t, "idle-lt")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, lifetimePool(card.first.slice))
	ga := lifetimeRequest(t, ns, "forever")
	reserved(t, ga)
	approveAsClusterAdmin(t, ga)
	active := waitActive(t, ga)
	uuid, instance := simDevice(t, active)
	setSimDevice(t, uuid, instance, simSeries(uuid, instance, 0, 0))

	got := staysIdle(t, ga, waitFlagged(t, ga, set), uuid, instance, 1)
	if !condition(got, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive) {
		t.Errorf("an idle active Lifetime: %q", conditionMessage(got, v1alpha1.ConditionLifetime))
	}
}
