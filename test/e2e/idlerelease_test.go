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
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// Idle release (decision 25, step 8b): with the simulated activity source,
// the idle threshold at 1m and the release delay at 2m, the shortest the
// product accepts (so the warning lead is 1m), an idle Timed reservation is
// warned and then released. The
// settings are restored when each test ends; the suite's default (48h)
// releases nothing in the other scenarios. The scenarios with the release
// On share one switch and run in parallel; Off is a global switch, so
// TestIdleReleaseOff runs on its own.
//
// On a real card the threshold and the delay are the run's settings
// (realcard_usage_test.go), a pod holds the slice, and the use is a real load
// that starts and stops in it: to be honest proof every scenario must see the
// exporter agree before it waits for the product. With one slice of the asked
// size they run one after the other (TestMain). The settings are then the
// session's for the whole run (setParam); TestIdleReleaseOff, which changes them
// on the way, runs in the group that may (changeSettingsEnv).

// releaseSlack covers the poll interval (10s in the development component),
// the status write and the requeue around a date.
const releaseSlack = 40 * time.Second

// podStop is the time a released reservation's pod takes to stop.
const podStop = 80 * time.Second

// setIdleRelease sets the idle settings of these tests: threshold 1m, the
// release On or Off after 2m.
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

// idleAssignment reserves a slice of the asked size in a new namespace and has
// its device read 0 %.
func idleAssignment(t *testing.T, prefix string) (*v1alpha1.GPUReservation, *deviceUse) {
	t.Helper()
	_, ga := reservedAssignment(t, prefix)
	u := useOf(t, ga)
	u.idle(t)
	return ga, u
}

// reservedIdleable reserves a slice and leaves its simulated device
// unlisted (usage unknown, no idle clock) until the test writes its series.
func reservedIdleable(t *testing.T, prefix string) (*v1alpha1.GPUReservation, string, string) {
	t.Helper()
	_, ga := reservedAssignment(t, prefix)
	uuid, instance := simDevice(t, ga)
	return ga, uuid, instance
}

// waitScheduled waits for the warning: IdleReleaseScheduled True with a
// release date about the delay after idleSince (at least the lead after the
// warning), and the Warning event.
func waitScheduled(t *testing.T, ga *v1alpha1.GPUReservation, set usageSettings) *v1alpha1.GPUReservation {
	t.Helper()
	// The warning comes at idleSince + delay - lead, half the delay; the wait
	// allows for the idle threshold and a loaded controller.
	got := waitForAssignment(t, ga, set.delay/2+set.judged, "IdleReleaseScheduled True with releaseAt", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, v1alpha1.ReasonReleaseScheduled) &&
			g.Status.Usage != nil && g.Status.Usage.ReleaseAt != nil && g.Status.Usage.IdleSince != nil
	})
	u := got.Status.Usage
	if want := u.IdleSince.Add(set.delay); u.ReleaseAt.Before(&metav1.Time{Time: want}) || u.ReleaseAt.Time.After(want.Add(set.slack)) {
		t.Errorf("releaseAt %s, want about idleSince %s + %s", u.ReleaseAt, u.IdleSince, set.delay)
	}
	want := "it will be released after " + u.ReleaseAt.UTC().Format(time.RFC3339) + " if its GPU stays unused"
	if msg := conditionMessage(got, v1alpha1.ConditionIdleReleaseScheduled); !strings.Contains(msg, want) {
		t.Errorf("warning message %q, want %q in it", msg, want)
	}
	if card.real {
		// The condition turns True once, when the date is first published.
		c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled)
		if err := set.fullNotice(c.LastTransitionTime.Time, u.ReleaseAt.Time); err != nil {
			t.Error(err)
		}
	}
	waitForReservationEvent(t, ga, corev1.EventTypeWarning, "IdleReleaseScheduled", time.Minute)
	return got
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
// cluster's clock, that the reservation is still Reserved, not deleted and
// has no release scheduled.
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
		if clusterNow(t).After(until) {
			return &cur
		}
		time.Sleep(5 * time.Second)
	}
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

// The counters of the idle release (internal/controller/metrics.go).
const (
	idleReleasedTotal = "opengpuaas_reservations_idle_released_total"
	idleProofsTotal   = "opengpuaas_idle_proofs_total"
)

// controllerCounter returns a reader of a counter of the controller's metrics
// with the labels given (controllerMetrics).
func controllerCounter(t *testing.T, ns string) func(name string, labels map[string]string) counterRead {
	t.Helper()
	metrics := controllerMetrics(t, ns)
	return func(name string, labels map[string]string) counterRead {
		t.Helper()
		read := metrics()
		var v counterRead
		poll(t, 2*time.Minute, fmt.Sprintf("the counter %s of %v", name, labels), func(context.Context) (bool, string) {
			body, err := read()
			if err != nil {
				return false, err.Error()
			}
			v, err = readCounter(body, name, labels)
			return err == nil, fmt.Sprint(err)
		})
		return v
	}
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
// the warning on My reservations and the Usage cell of the Admin table (each
// time a <time> with the UTC value, decision 33).
func (p portalPages) showRelease(t *testing.T, ga *v1alpha1.GPUReservation, releaseAt time.Time) {
	t.Helper()
	stamp := func(at time.Time) string {
		return `<time datetime="` + at.UTC().Format(time.RFC3339) + `" title="` + at.UTC().Format("2006-01-02 15:04 UTC") + `">`
	}
	for _, c := range []struct {
		c          *http.Client
		path, want string
	}{
		// The warning's sentence carries the time to the minute.
		{p.user, "/namespaces", "Your reservation will be released after " + stamp(releaseAt.Truncate(time.Minute))},
		{p.admin, "/admin?namespace=" + ga.Namespace, `<span class="label label-red">Release at ` + stamp(releaseAt)},
	} {
		// After releaseAt the row shows the expiry instead: a check then
		// would fail for the wrong reason. Measured on the cluster's clock,
		// less the second it rounds down.
		left := untilCluster(t, releaseAt) - time.Second
		if left <= 0 {
			t.Fatalf("the release date %s passed before the portal check of %s", releaseAt, c.path)
		}
		poll(t, left, c.path+" shows the release of "+ga.Name, func(context.Context) (bool, string) {
			code, _, b, err := portalDo(c.c, http.MethodGet, p.host, c.path, nil)
			if err != nil {
				return false, err.Error()
			}
			return code == http.StatusOK && strings.Contains(string(b), c.want), fmt.Sprintf("status %d", code)
		})
	}
}

// TestIdleRelease runs the scenarios with the release On in parallel, each
// on its own device and namespace.
func TestIdleRelease(t *testing.T) {
	set := setIdleRelease(t, "On")
	// One more part than the places of the simulated labs (E2E_PARALLEL, 4):
	// the last one waits for a place.
	t.Run("scenarios", func(t *testing.T) {
		t.Run("Released", func(t *testing.T) { t.Parallel(); idleReleased(t, set) })
		t.Run("CancelledOnActivity", func(t *testing.T) { t.Parallel(); idleReleaseCancelledOnActivity(t, set) })
		t.Run("SourceDown", func(t *testing.T) { t.Parallel(); idleReleaseSourceDown(t, set) })
		t.Run("Lifetime", func(t *testing.T) { t.Parallel(); idleReleaseLifetime(t, set) })
		t.Run("Busy", func(t *testing.T) { t.Parallel(); idleReleaseBusy(t, set) })
	})
}

// idleReleased: an idle reservation with a running pod on its claim gets the Warning
// IdleReleaseScheduled with releaseAt about idleSince + the delay, which the portal
// shows (the user's warning, the Admin State column); at that date it is
// released (IdleReleased, DeletedAfterIdleRelease), the pod is stopped and the
// counter rises by one. Then the user reserves again under the same name and
// gets a GPU (the team quota bounds it). On a real card the pod ran a load
// first: to be honest proof the product must have seen it, and count the idle
// time from its end, not from the reservation.
func idleReleased(t *testing.T, set usageSettings) {
	_, ga := reservedAssignment(t, "idle-release")
	counter := controllerCounter(t, ga.Namespace)
	pool := map[string]string{"pool": ga.Spec.Pool}
	before := counter(idleReleasedTotal, pool)
	u := useOf(t, ga)
	pod := u.holder(t)
	if card.real {
		u.busy(t)
		waitInUse(t, ga, set)
	}
	pages := releasePages(t, ga.Namespace)
	// The slow setup is done: only now does the device read idle, so the
	// whole lead is left for the portal checks.
	u.idle(t)
	scheduled := waitScheduled(t, ga, set)
	stillRunning(t, pod)
	if err := set.idleAfterLoad(scheduled.Status.Usage.IdleSince.Time, u.started, u.stopped); err != nil {
		t.Error(err)
	}
	releaseAt := scheduled.Status.Usage.ReleaseAt.Time
	// The counter is the pool's: a proof from now on is the one of this release
	// only because no other reservation is there, now or after it. The warning
	// rests on one already.
	proved := map[string]string{"pool": ga.Spec.Pool, "result": "proved"}
	var proofs counterRead
	if card.real {
		onlyReservations(t, ga.UID)
		proofs = counter(idleProofsTotal, proved)
	}
	pages.showRelease(t, ga, releaseAt)

	poll(t, untilCluster(t, releaseAt)+set.slack+podStop, "the reservation and its claim gone", func(ctx context.Context) (bool, string) {
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: ga.Status.ClaimName}, &resourcev1.ResourceClaim{})
		return apierrors.IsNotFound(gerr) && apierrors.IsNotFound(cerr), fmt.Sprintf("reservation: %v, claim: %v", gerr, cerr)
	})
	// Both the release event and releaseAt are the controller's clock.
	released := waitForReservationEvent(t, ga, corev1.EventTypeNormal, "IdleReleased", time.Minute)
	t.Logf("released %s after its date", eventAt(released).Sub(releaseAt))
	if err := set.releasedInTime(releaseAt, eventAt(released)); err != nil {
		t.Error(err)
	}
	if card.real {
		onlyReservations(t)
		if more, err := counter(idleProofsTotal, proved).since(proofs); err != nil || more < 1 {
			t.Errorf("%s%v rose by %v between the warning and the release, want a proof for it: %v", idleProofsTotal, proved, more, err)
		}
	}
	waitForReservationEvent(t, ga, corev1.EventTypeNormal, "DeletedAfterIdleRelease", time.Minute)
	// On a real card a pod that is only marked may still use the GPU: it must be
	// gone or ended, and the slice, the one of its size, is reserved again below.
	stop := time.Minute
	if card.real {
		stop = podStop
	}
	poll(t, stop, "the consumer pod stopped", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &cur)
		ended := cur.Status.Phase == corev1.PodSucceeded || cur.Status.Phase == corev1.PodFailed
		return apierrors.IsNotFound(err) || err == nil && (ended || !card.real && !cur.DeletionTimestamp.IsZero()), fmt.Sprintf("%v %s", err, cur.Status.Phase)
	})
	after := counter(idleReleasedTotal, pool)
	if after.value-before.value != 1 {
		t.Errorf("opengpuaas_reservations_idle_released_total{pool=%s} rose by %v, want 1", ga.Spec.Pool, after.value-before.value)
	}
	if card.real {
		if _, err := after.since(before); err != nil {
			t.Errorf("%s: %v", idleReleasedTotal, err)
		}
	}

	// Reserve again (formerly TestReserveAgainAfterIdleRelease).
	again := newAssignment(ga.Namespace, ga.Name)
	createAssignment(t, again)
	got := waitForAssignment(t, again, 3*time.Minute, "Reserved again", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && g.Status.Device != ""
	})
	if got.UID == ga.UID || meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionIdleReleaseScheduled) != nil {
		t.Errorf("reserved again: uid %s (was %s), conditions %v", got.UID, ga.UID, got.Status.Conditions)
	}
}

// onlyReservations fails the test unless the cluster has these reservations and no
// other.
func onlyReservations(t *testing.T, want ...types.UID) {
	t.Helper()
	var list v1alpha1.GPUReservationList
	if err := k8sClient.List(opContext(t), &list); err != nil {
		t.Fatalf("list the reservations: %v", err)
	}
	for _, g := range list.Items {
		if !slices.Contains(want, g.UID) {
			t.Fatalf("the reservation %s/%s is on the cluster too: the pool's counters are then not of this scenario alone", g.Namespace, g.Name)
		}
	}
}

// TestIdleReleaseOff: with idleRelease Off an idle reservation is flagged and
// still there after the delay plus the slack of a few polls (one short
// window). The positive control: with the release switched On, the same
// reservation, whose delay has long passed, is warned at once, so the Off
// setting is what held it back.
func TestIdleReleaseOff(t *testing.T) {
	set := setIdleRelease(t, "Off")
	ga, _ := idleAssignment(t, "idle-off")
	idle := waitForAssignment(t, ga, set.threshold+set.judged, "Idle True (NoActivity)", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})
	got := staysUnreleased(t, ga, idle.Status.Usage.IdleSince.Add(set.delay+set.slack))
	if got.Status.Usage == nil || got.Status.Usage.ReleaseAt != nil || !idleIs(got, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) {
		t.Errorf("after the delay with the release off: usage %+v, Idle %q", got.Status.Usage, conditionMessage(got, v1alpha1.ConditionIdle))
	}

	setParam(t, usage.ParamIdleRelease, "On")
	waitForAssignment(t, ga, set.judged, "IdleReleaseScheduled True once the release is On", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionTrue, v1alpha1.ReasonReleaseScheduled)
	})
}

// idleReleaseCancelledOnActivity: GPU activity after the warning withdraws
// the release (IdleReleaseCancelled) and nothing is released at the date that
// was announced. On a real card the activity is a load that starts in the pod
// that was idle, and the same pod runs on past the date.
func idleReleaseCancelledOnActivity(t *testing.T, set usageSettings) {
	ga, u := idleAssignment(t, "idle-cancel")
	releaseAt := waitScheduled(t, ga, set).Status.Usage.ReleaseAt.Time

	u.busy(t)
	waitForAssignment(t, ga, set.wait, "IdleReleaseScheduled False (IdleReleaseCancelled) and Idle False", func(g *v1alpha1.GPUReservation) bool {
		return condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled) &&
			idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive) && g.Status.Usage != nil && g.Status.Usage.ReleaseAt == nil
	})
	waitForReservationEvent(t, ga, corev1.EventTypeNormal, "IdleReleaseCancelled", time.Minute)
	staysUnreleased(t, ga, releaseAt.Add(set.slack))
	if u.pod != nil {
		stillRunning(t, u.pod)
	}
}

// idleReleaseBusy: a reservation whose pod uses the GPU from the start is never
// called idle and never scheduled, past the delay, and its pod runs on. (An idle
// time that runs unseen is not in the status until the reservation is called
// idle.) To be honest proof the use must still be there at the end: in the
// status, as young as the product keeps it, and on a real card in the exporter.
func idleReleaseBusy(t *testing.T, set usageSettings) {
	_, ga := reservedAssignment(t, "idle-busy")
	u := useOf(t, ga)
	pod := u.holder(t)
	u.busy(t)
	waitInUse(t, ga, set)
	until := clusterNow(t).Add(set.delay + set.slack)
	for {
		got := staysUnreleased(t, ga, time.Time{})
		if idleIs(got, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) || got.Status.Usage == nil || got.Status.Usage.IdleSince != nil {
			t.Fatalf("a busy reservation: usage %+v, Idle %q; want it never called idle and never scheduled", got.Status.Usage, conditionMessage(got, v1alpha1.ConditionIdle))
		}
		if now := clusterNow(t); now.After(until) {
			last := got.Status.Usage.LastActivity
			if !idleIs(got, metav1.ConditionFalse, v1alpha1.ReasonActive) || last == nil || !set.writtenLately(last.Time, now) {
				t.Errorf("Idle %q, last activity %v at %s: the use was not read up to the end", conditionMessage(got, v1alpha1.ConditionIdle), last, now)
			}
			break
		}
		time.Sleep(5 * time.Second)
	}
	if card.real {
		u.seenBusy(t)
	}
	stillRunning(t, pod)
}

// waitInUse waits until the product has read the use that began: in use, no
// idle time running and no release scheduled.
func waitInUse(t *testing.T, ga *v1alpha1.GPUReservation, set usageSettings) {
	t.Helper()
	waitForAssignment(t, ga, set.wait, "Idle False (Active), no idle time and no release", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionFalse, v1alpha1.ReasonActive) && g.Status.Usage != nil && g.Status.Usage.LastActivity != nil &&
			g.Status.Usage.IdleSince == nil && g.Status.Usage.ReleaseAt == nil
	})
}

// idleReleaseSourceDown: the device's readings removed after the warning
// make its usage unknown: the release is withdrawn and nothing is released
// at the announced date. It is left out on a real card: the readings stop
// there only with the exporter, which the GPU Operator owns and starts again,
// and which every other scenario reads. The suite has no way to stop it that is
// proven to be undone.
func idleReleaseSourceDown(t *testing.T, set usageSettings) {
	if card.real {
		t.Skip("left out on a real card: it needs the GPU exporter stopped for minutes, which the suite cannot do and undo safely; a step of its own shows it")
	}
	ga, u := idleAssignment(t, "idle-down")
	releaseAt := waitScheduled(t, ga, set).Status.Usage.ReleaseAt.Time

	setSimDevice(t, u.uuid, u.instance, "")
	got := waitForAssignment(t, ga, set.wait, "Idle Unknown, the release withdrawn", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionUnknown, v1alpha1.ReasonSourceUnavailable) &&
			condition(g, v1alpha1.ConditionIdleReleaseScheduled, metav1.ConditionFalse, v1alpha1.ReasonIdleReleaseCancelled) &&
			g.Status.Usage != nil && g.Status.Usage.ReleaseAt == nil
	})
	if msg := conditionMessage(got, v1alpha1.ConditionIdleReleaseScheduled); !strings.Contains(msg, "unknown") {
		t.Errorf("withdrawal message %q does not say the usage is unknown", msg)
	}
	staysUnreleased(t, ga, releaseAt.Add(set.slack))
}

// idleReleaseLifetime: an active Lifetime reservation (approved as
// lifetime_test.go does) with no GPU activity is flagged idle and never
// scheduled or released. On a real card a pod holds the slice, idle.
func idleReleaseLifetime(t *testing.T, set usageSettings) {
	requireAssignmentAPI(t)
	team := newTeam(t, "idle-lt")
	ns := teamNamespaces(t, team, 1)[0]
	setTeamPools(t, team, lifetimePool(card.first.slice))
	ga := lifetimeRequest(t, ns, "forever")
	reserved(t, ga)
	approveAsClusterAdmin(t, ga)
	active := waitActive(t, ga)
	u := useOf(t, active)
	u.idle(t)

	idle := waitForAssignment(t, ga, set.threshold+set.judged, "Idle True (NoActivity)", func(g *v1alpha1.GPUReservation) bool {
		return idleIs(g, metav1.ConditionTrue, v1alpha1.ReasonNoActivity) && g.Status.Usage != nil && g.Status.Usage.IdleSince != nil
	})
	got := staysUnreleased(t, ga, idle.Status.Usage.IdleSince.Add(set.delay+set.slack))
	if got.Status.Usage.ReleaseAt != nil || !condition(got, v1alpha1.ConditionLifetime, metav1.ConditionTrue, v1alpha1.ReasonLifetimeActive) {
		t.Errorf("an idle active Lifetime: releaseAt %v, Lifetime %q", got.Status.Usage.ReleaseAt, conditionMessage(got, v1alpha1.ConditionLifetime))
	}
}
