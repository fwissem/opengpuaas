//go:build e2e && !dynamic

// Card health (Part B) on the simulated driver's static MIG base: pool B is
// card 0 cut 2 x 40Gi and card 1 cut as one 80Gi slice. The driver reports a
// card unhealthy with a NoSchedule taint on its devices (UNHEALTHY_CARDS
// <card>=memoryErrors|offBus) or stops publishing it (<card>=gone). Each
// scenario restarts pool B's driver and restores the setting it read when it
// ends (after a killed run: make sim-mode MODE=static). They run serially.

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// skipNoTaints is the skip message when the API server drops Device.Taints
// (the DRADeviceTaints feature gate is off), recorded for the owner.
const skipNoTaints = "DRA device taints are not served by this API server"

// setSimHealth sets UNHEALTHY_CARDS of pool b's simulated driver, restarts
// it and waits for the restart to finish. The value read first is put back
// when the test ends.
func setSimHealth(t *testing.T, value string) {
	t.Helper()
	var cm corev1.ConfigMap
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: simNamespace, Name: "sim-driver-b-config"}, &cm); err != nil {
		t.Fatalf("read the settings of pool b: %v", err)
	}
	before := cm.Data["UNHEALTHY_CARDS"]
	t.Cleanup(func() {
		var now corev1.ConfigMap
		err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: simNamespace, Name: "sim-driver-b-config"}, &now)
		if err == nil && now.Data["UNHEALTHY_CARDS"] == before {
			return // the scenario restored it already
		}
		setSimSetting(t, "UNHEALTHY_CARDS", before)
		waitSimRestarted(t)
		waitUnhealthyCards(t, 0)
		waitPoolBSizes(t, "40Gi,80Gi") // the cards a gone setting dropped are back
	})
	setSimSetting(t, "UNHEALTHY_CARDS", value)
	waitSimRestarted(t)
}

// waitSimRestarted waits until pool b's DaemonSet has rolled out its new
// pods and they are ready.
func waitSimRestarted(t *testing.T) {
	t.Helper()
	waitDriverRestarted(t, "dra-sim-driver-b")
}

// waitDriverRestarted is waitSimRestarted for the DaemonSet of any pool.
func waitDriverRestarted(t *testing.T, name string) {
	t.Helper()
	poll(t, 5*time.Minute, name+" restarted", func(ctx context.Context) (bool, string) {
		var ds appsv1.DaemonSet
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: simNamespace, Name: name}, &ds); err != nil {
			return false, err.Error()
		}
		s := ds.Status
		return s.ObservedGeneration >= ds.Generation && s.DesiredNumberScheduled > 0 &&
				s.UpdatedNumberScheduled == s.DesiredNumberScheduled && s.NumberReady == s.DesiredNumberScheduled,
			fmt.Sprintf("generation %d/%d, updated %d, ready %d of %d", s.ObservedGeneration, ds.Generation,
				s.UpdatedNumberScheduled, s.NumberReady, s.DesiredNumberScheduled)
	})
}

// poolBSlices returns pool b's driver slices.
func poolBSlices(ctx context.Context) ([]resourcev1.ResourceSlice, error) {
	var list resourcev1.ResourceSliceList
	if err := k8sClient.List(ctx, &list); err != nil {
		return nil, err
	}
	var out []resourcev1.ResourceSlice
	for _, s := range list.Items {
		if s.Spec.Driver == secondPoolDriver {
			out = append(out, s)
		}
	}
	return out, nil
}

// requireTaintsServed is the precondition of the taint scenarios: once the
// driver has republished, its slices carry the taint. When they do not, the
// driver is first proven to apply UNHEALTHY_CARDS at all (card 1 set gone
// must disappear); a driver that ignores it (an image without patch 0004)
// fails the test, and only then is the scenario skipped as an API server that
// drops the taints (feature gate off). The cleanup restores the setting.
func requireTaintsServed(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		sl, err := poolBSlices(opContext(t))
		if err != nil {
			t.Fatalf("list the slices of %s: %v", secondPool, err)
		}
		for _, s := range sl {
			for _, d := range s.Spec.Devices {
				if len(d.Taints) > 0 {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Second)
	}
	setSimSetting(t, "UNHEALTHY_CARDS", "1=gone")
	waitSimRestarted(t)
	waitCardGone(t, 1)
	t.Skip(skipNoTaints)
}

// waitCardGone waits until pool b's driver publishes no device of card i
// (gpu-<i>-...), as UNHEALTHY_CARDS <i>=gone makes it do, and fails with the
// likely cause when it keeps publishing them.
func waitCardGone(t *testing.T, i int) {
	t.Helper()
	prefix := fmt.Sprintf("gpu-%d-", i)
	deadline := time.Now().Add(3 * time.Minute)
	for {
		sl, err := poolBSlices(opContext(t))
		if err != nil {
			t.Fatalf("list the slices of %s: %v", secondPool, err)
		}
		left, devices := 0, 0
		for _, s := range sl {
			for _, d := range s.Spec.Devices {
				devices++
				if strings.HasPrefix(d.Name, prefix) {
					left++
				}
			}
		}
		if devices > 0 && left == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pool b's simulated driver still publishes %d devices of card %d with UNHEALTHY_CARDS %d=gone: "+
				"its image lacks patch 0004 (rebuild it with hack/sim-driver/build.sh)", left, i, i)
		}
		time.Sleep(5 * time.Second)
	}
}

// poolBNodes is the number of nodes (resource pools) of pool b's driver: the
// sim driver repeats its cards on every node.
func poolBNodes(t *testing.T) int32 {
	t.Helper()
	sl, err := poolBSlices(opContext(t))
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]bool{}
	for _, s := range sl {
		nodes[s.Spec.Pool.Name] = true
	}
	return int32(len(nodes)) //nolint:gosec // a handful of nodes
}

// waitUnhealthyCards waits until pool b's GPUPool counts n unhealthy cards,
// CardsHealthy saying the same.
func waitUnhealthyCards(t *testing.T, n int32) *v1alpha1.GPUPool {
	t.Helper()
	var gp v1alpha1.GPUPool
	poll(t, 3*time.Minute, fmt.Sprintf("pool b with %d unhealthy cards", n), func(ctx context.Context) (bool, string) {
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: secondPool}, &gp); err != nil {
			return false, err.Error()
		}
		c := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionCardsHealthy)
		healthy := c != nil && c.Status == metav1.ConditionTrue
		return gp.Status.UnhealthyCards == n && healthy == (n == 0), fmt.Sprintf("unhealthyCards %d, CardsHealthy %+v", gp.Status.UnhealthyCards, c)
	})
	return &gp
}

// controllerScraper returns a scrape of the controller's /metrics as a
// reader in the namespace.
func controllerScraper(t *testing.T, ns string) func() (int, string) {
	t.Helper()
	reader := serviceAccountToken(t, ns, "metrics-reader")
	bindMetricsReader(t, ns, "metrics-reader")
	ca := serviceCA(t)
	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	return func() (int, string) { return metricsGet(t, ca, ep.service, addr, reader) }
}

// metricValue reads the series of the family with the labels; -1 when it is
// not served.
func metricValue(scrape func() (int, string), name string, labels map[string]string) float64 {
	code, body := scrape()
	if code != http.StatusOK {
		return -1
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(body))
	if err != nil {
		return -1
	}
	m := findSeries(families[name], labels)
	switch {
	case m == nil:
		return -1
	case m.GetCounter() != nil:
		return m.GetCounter().GetValue()
	}
	return m.GetGauge().GetValue()
}

// waitMetric waits until the series has the value.
func waitMetric(t *testing.T, scrape func() (int, string), name string, labels map[string]string, want float64) {
	t.Helper()
	poll(t, 2*time.Minute, fmt.Sprintf("%s%v = %g", name, labels, want), func(context.Context) (bool, string) {
		got := metricValue(scrape, name, labels)
		return got == want, fmt.Sprint(got)
	})
}

// renewRefused asks for a longer duration and checks that the controller saw
// it and moved nothing.
func renewRefused(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	before := waitForAssignment(t, ga, time.Minute, "current state", func(*v1alpha1.GPUReservation) bool { return true })
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var cur v1alpha1.GPUReservation
		if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(ga), &cur); err != nil {
			return err
		}
		cur.Spec.Duration = &metav1.Duration{Duration: cur.Spec.Duration.Duration + time.Hour}
		return k8sClient.Update(opContext(t), &cur)
	})
	if err != nil {
		t.Fatalf("renew %s: %v", ga.Name, err)
	}
	got := waitForAssignment(t, ga, 90*time.Second, "the renewal observed", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.ObservedGeneration == g.Generation && g.Generation > before.Generation
	})
	if !got.Status.ExpiresAt.Equal(before.Status.ExpiresAt) {
		t.Errorf("expiresAt of %s moved to %s on an unhealthy card, want %s kept", ga.Name, got.Status.ExpiresAt, before.Status.ExpiresAt)
	}
}

// TestUnhealthyFreeCardLeavesThePool: pool b's card 1 (its only 80Gi slice)
// reports memory errors. The GPUPool counts it and says so, the metrics count
// it, the Admin view's Pools page shows it; an 80Gi request waits NoCapacity
// while a 40Gi one lands on card 0. Once the card is healthy again the
// waiting request is placed, and each transition was counted once.
func TestUnhealthyFreeCardLeavesThePool(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	waitPoolBSizes(t, "40Gi,80Gi")
	ns := newTestNamespace(t, "e2e-health-free")
	joinTeam(t, ns)
	scrape := controllerScraper(t, ns)
	transitions := func(to string) float64 {
		return metricValue(scrape, "opengpuaas_card_health_transitions_total", map[string]string{"pool": secondPool, "to": to})
	}
	poll(t, 2*time.Minute, "the controller's /metrics", func(context.Context) (bool, string) {
		return transitions("unhealthy") >= 0, "no transitions series"
	})
	sickBefore, healthyBefore := transitions("unhealthy"), transitions("healthy")

	setSimHealth(t, "1=memoryErrors")
	requireTaintsServed(t)
	nodes := poolBNodes(t)
	gp := waitUnhealthyCards(t, nodes)
	if c := meta.FindStatusCondition(gp.Status.Conditions, v1alpha1.PoolConditionCardsHealthy); !strings.Contains(c.Message, "(memory errors)") {
		t.Errorf("CardsHealthy message %q, want the reason", c.Message)
	}
	unhealthy := map[string]string{"pool": secondPool, "reason": "memory_errors"}
	waitMetric(t, scrape, "opengpuaas_cards_unhealthy", unhealthy, float64(nodes))

	full := newAssignment(ns, "full")
	full.Spec.Pool, full.Spec.Memory = secondPool, sliceOf("80Gi")
	createAssignment(t, full)
	waitNoCapacity(t, full)
	half := newAssignment(ns, "half")
	half.Spec.Pool, half.Spec.Memory = secondPool, sliceOf("40Gi")
	createAssignment(t, half)
	if got := waitReserved(t, half); !strings.HasPrefix(got.Status.Device, "gpu-0-") {
		t.Errorf("40Gi placed on %s, want card 0", got.Status.Device)
	}

	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	poll(t, 2*time.Minute, "/admin/pools shows the unhealthy card", func(context.Context) (bool, string) {
		code, _, body, err := portalDo(admin, http.MethodGet, host, "/admin/pools", nil)
		return err == nil && code == http.StatusOK && strings.Contains(string(body), "Unhealthy: memory errors"),
			fmt.Sprintf("GET /admin/pools: %d (%v)", code, err)
	})

	// Recovery.
	setSimSetting(t, "UNHEALTHY_CARDS", "")
	waitSimRestarted(t)
	waitUnhealthyCards(t, 0)
	waitMetric(t, scrape, "opengpuaas_cards_unhealthy", unhealthy, 0)
	waitReserved(t, full)
	poll(t, 2*time.Minute, "one transition each way per node", func(context.Context) (bool, string) {
		s, h := transitions("unhealthy"), transitions("healthy")
		return s == sickBefore+float64(nodes) && h == healthyBefore+float64(nodes), fmt.Sprintf("unhealthy %g, healthy %g", s, h)
	})
	deleteAssignment(t, full)
	deleteAssignment(t, half)
}

// TestUnhealthyReservedCardKeepsRunning: a 40Gi reservation on card 0, used
// by a pod, when card 0 reports memory errors: it stays Reserved on the same
// allocated claim and the pod keeps running; it gets CardHealthy False
// (MemoryErrors) and one CardUnhealthy event, is counted by the metric, shows
// the chip on My reservations, and its renewal is refused. The free 40Gi slice
// of the same card is not used: a second 40Gi request waits. Once the card is
// healthy again the condition is True (Recovered), a CardRecovered event
// says so, and the waiting request is placed.
func TestUnhealthyReservedCardKeepsRunning(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	waitPoolBSizes(t, "40Gi,80Gi")
	ns := newTestNamespace(t, "e2e-health-held")
	joinTeam(t, ns)
	grantEdit(t, ns)
	scrape := controllerScraper(t, ns)
	ga := newAssignment(ns, "held")
	ga.Spec.Pool, ga.Spec.Memory = secondPool, sliceOf("40Gi")
	createAssignment(t, ga)
	held := waitReserved(t, ga)
	claim := getClaim(t, ns, held.Status.ClaimName)
	pod := consumerPod(ns, "user", held.Status.ClaimName)
	if err := k8sClient.Create(opContext(t), pod); err != nil {
		t.Fatalf("create the pod: %v", err)
	}
	podRunning := func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			return false, err.Error()
		}
		return p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil, podSeen(&p)
	}
	poll(t, 3*time.Minute, "the pod running", podRunning)

	setSimHealth(t, "0=memoryErrors")
	requireTaintsServed(t)
	got := waitForAssignment(t, ga, 3*time.Minute, "CardHealthy False", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionCardHealthy)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonCardMemoryErrors
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != held.Status.Device {
		t.Errorf("reservation on the unhealthy card: %s on %s, want kept Reserved on %s", got.Status.Phase, got.Status.Device, held.Status.Device)
	}
	if after := getClaim(t, ns, held.Status.ClaimName); after.UID != claim.UID || after.Status.Allocation == nil {
		t.Errorf("claim changed: %s, allocation %v; want the same, allocated", after.UID, after.Status.Allocation)
	}
	if ok, phase := podRunning(opContext(t)); !ok {
		t.Errorf("the pod on the unhealthy card is %s, want Running", phase)
	}
	waitEventsWithReason(t, ns, v1alpha1.EventCardUnhealthy, 1)
	waitMetric(t, scrape, "opengpuaas_reservations_card_unhealthy", map[string]string{"pool": secondPool}, 1)
	renewRefused(t, ga)

	// The free sibling slice of card 0 is not used.
	sibling := newAssignment(ns, "sibling")
	sibling.Spec.Pool, sibling.Spec.Memory = secondPool, sliceOf("40Gi")
	createAssignment(t, sibling)
	waitNoCapacity(t, sibling)

	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	session := portalLogin(t, host, tr, oauth, testUser, password)
	poll(t, 2*time.Minute, "My reservations shows the unhealthy card", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
		text := textOfHTML(string(b))
		return err == nil && code == http.StatusOK && strings.Contains(text, "Card unhealthy") &&
			strings.Contains(text, "is unhealthy (memory errors)"), fmt.Sprintf("GET /namespaces: %d (%v)", code, err)
	})

	// Recovery.
	setSimSetting(t, "UNHEALTHY_CARDS", "")
	waitSimRestarted(t)
	waitForAssignment(t, ga, 3*time.Minute, "CardHealthy True (Recovered)", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionCardHealthy)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonCardRecovered
	})
	poll(t, time.Minute, "a CardRecovered event", func(ctx context.Context) (bool, string) {
		var list corev1.EventList
		if err := k8sClient.List(ctx, &list, client.InNamespace(ns)); err != nil {
			return false, err.Error()
		}
		n := 0
		for _, e := range list.Items {
			if e.Reason == v1alpha1.EventCardRecovered {
				n++
			}
		}
		return n == 1, fmt.Sprint(n)
	})
	waitReserved(t, sibling)
	waitMetric(t, scrape, "opengpuaas_reservations_card_unhealthy", map[string]string{"pool": secondPool}, 0)
	if err := k8sClient.Delete(opContext(t), pod); err != nil {
		t.Errorf("delete the pod: %v", err)
	}
	deleteAssignment(t, sibling)
	deleteAssignment(t, ga)
}

// TestGoneCardFlagsReservation (the fallback, which needs no taint and never
// skips): card 0 stops being published under a 40Gi reservation. It stays
// Reserved on its claim, with DevicePublished False in the cause-neutral
// words and CardHealthy False (Gone: no device of the card is published),
// and no CardUnhealthy event (DeviceNotPublished told the team).
func TestGoneCardFlagsReservation(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	waitPoolBSizes(t, "40Gi,80Gi")
	ns := newTestNamespace(t, "e2e-health-gone")
	joinTeam(t, ns)
	ga := newAssignment(ns, "gone")
	ga.Spec.Pool, ga.Spec.Memory = secondPool, sliceOf("40Gi")
	createAssignment(t, ga)
	held := waitReserved(t, ga)
	claim := getClaim(t, ns, held.Status.ClaimName)

	setSimHealth(t, "0=gone")
	waitCardGone(t, 0)
	waitPoolBSizes(t, "80Gi")
	got := waitForAssignment(t, ga, 3*time.Minute, "DevicePublished False and CardHealthy False (Gone)", func(g *v1alpha1.GPUReservation) bool {
		p := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDevicePublished)
		h := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionCardHealthy)
		return p != nil && p.Status == metav1.ConditionFalse && h != nil && h.Status == metav1.ConditionFalse && h.Reason == v1alpha1.ReasonCardGone
	})
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionDevicePublished); !strings.Contains(c.Message,
		"is no longer published by the driver (a re-cut or a card fault); the reservation is kept and counted until you delete it") {
		t.Errorf("DevicePublished message %q", c.Message)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != held.Status.Device {
		t.Errorf("flagged reservation: %s on %s, want kept Reserved on %s", got.Status.Phase, got.Status.Device, held.Status.Device)
	}
	if after := getClaim(t, ns, held.Status.ClaimName); after.UID != claim.UID || after.Status.Allocation == nil {
		t.Errorf("claim changed: %s, allocation %v; want the same, kept", after.UID, after.Status.Allocation)
	}
	if events := eventsWithReason(t, ns, v1alpha1.EventCardUnhealthy); len(events) != 0 {
		t.Errorf("CardUnhealthy events %v, want none for a card no longer published", events)
	}
	deleteAssignment(t, ga)
}

// setPoolCCards sets UNHEALTHY_CARDS of pool c's simulated driver, restarts
// it, and waits until its new pods are ready and card 1 of every node is
// published (or not, as published says).
func setPoolCCards(t *testing.T, value string, published bool) {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: simNamespace, Name: "sim-driver-c-config"}}
	if err := k8sClient.Patch(opContext(t), cm, client.RawPatch(types.MergePatchType,
		fmt.Appendf(nil, `{"data":{"UNHEALTHY_CARDS":%q}}`, value))); err != nil {
		t.Fatalf("set UNHEALTHY_CARDS of pool c: %v", err)
	}
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: simNamespace, Name: "dra-sim-driver-c"}}
	if err := k8sClient.Patch(opContext(t), ds, client.RawPatch(types.MergePatchType,
		fmt.Appendf(nil, `{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`,
			time.Now().Format(time.RFC3339Nano)))); err != nil {
		t.Fatalf("restart the driver of pool c: %v", err)
	}
	waitDriverRestarted(t, ds.Name)
	poll(t, 3*time.Minute, fmt.Sprintf("card 1 of every node of pool c published: %v", published), func(ctx context.Context) (bool, string) {
		var list resourcev1.ResourceSliceList
		if err := k8sClient.List(ctx, &list); err != nil {
			return false, err.Error()
		}
		devices := map[string][]string{} // by node
		for _, s := range list.Items {
			if s.Spec.Driver != wholeCardPool {
				continue
			}
			for _, d := range s.Spec.Devices {
				devices[s.Spec.Pool.Name] = append(devices[s.Spec.Pool.Name], d.Name)
			}
		}
		ok := len(devices) > 0
		for _, names := range devices {
			ok = ok && slices.ContainsFunc(names, func(n string) bool { return n == "gpu-1" || strings.HasPrefix(n, "gpu-1-") }) == published
		}
		return ok, fmt.Sprintf("devices %v", devices)
	})
}

// TestOneUnhealthyCardOfTwoIsNotBilled: a reservation of both cards of a node
// of pool c, with the billing pause on, when the driver stops publishing one
// card (it needs no device taint, so it never skips): from then on the record
// bills one card, and both again once the card is back. The reservation keeps
// its two cards. It needs pool c free (two cards on one node); one of two is
// the most a simulated node can show. While the driver restarts, an old and a
// new pod can publish together, so more pauses than one are no error.
func TestOneUnhealthyCardOfTwoIsNotBilled(t *testing.T) {
	requireWholeCardPool(t)
	setParam(t, billing.ParamPauseWhileCardUnhealthy, "true")
	ns := newTestNamespace(t, "e2e-health-cards")
	joinTeam(t, ns)
	ga := reserved(t, cardsAssignment(ns, "two-cards", 2))
	waitForRecord(t, ga, "one open interval", func(r billing.Record) bool { return len(r.Intervals) == 1 && r.Intervals[0].Open() })

	back := false
	t.Cleanup(func() { // the pool is shared: its card comes back also when the scenario fails
		if !back {
			setPoolCCards(t, "", true)
		}
	})
	setPoolCCards(t, "1=gone", false)
	sick := waitForAssignment(t, ga, 3*time.Minute, "one of two cards paused", func(g *v1alpha1.GPUReservation) bool {
		paused := 0
		for _, s := range g.Status.CardStates {
			if s.BillingPaused {
				paused++
			}
		}
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionCardHealthy)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonCardGone && paused == 1
	})
	if c := meta.FindStatusCondition(sick.Status.Conditions, v1alpha1.ConditionCardHealthy); !strings.Contains(c.Message, "1 of the 2 cards is unhealthy") ||
		!strings.Contains(c.Message, "the other one is billed") {
		t.Errorf("CardHealthy message %q, want one of two, the other billed", c.Message)
	}
	if sick.Status.Phase != v1alpha1.PhaseReserved || len(sick.Status.Devices) != 2 {
		t.Errorf("reservation %s on %v, want kept on two cards", sick.Status.Phase, sick.Status.Devices)
	}
	waitForRecord(t, ga, "one card billed", func(r billing.Record) bool {
		last := r.Intervals[len(r.Intervals)-1]
		return last.Open() && last.PausedCards == 1
	})
	// The card is away at least from here to its return, by the cluster's clock.
	away := clusterNow(t)
	time.Sleep(5 * time.Second)
	missed := int64(clusterNow(t).Sub(away) / time.Second)

	setPoolCCards(t, "", true)
	back = true
	waitForAssignment(t, ga, 3*time.Minute, "CardHealthy True (Recovered)", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionCardHealthy)
		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonCardRecovered
	})
	waitForRecord(t, ga, "both cards billed again", func(r billing.Record) bool {
		last := r.Intervals[len(r.Intervals)-1]
		return last.Open() && last.PausedCards == 0
	})
	deleteAssignment(t, ga)
	rec := waitForRecord(t, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	first, last := rec.Intervals[0], rec.Intervals[len(rec.Intervals)-1]
	if first.PausedCards != 0 || last.PausedCards != 0 {
		t.Errorf("intervals %+v, want both cards billed first and last", rec.Intervals)
	}
	for i, iv := range rec.Intervals[1:] {
		if !iv.Start.Equal(rec.Intervals[i].End) {
			t.Errorf("interval %+v does not begin where the one before ends, %s", iv, rec.Intervals[i].End)
		}
	}
	var billed int64 // card seconds
	now := clusterNow(t)
	for m := billing.MonthOf(first.Start); !m.Start().After(now); m = billing.MonthOf(m.End()) {
		for _, row := range billing.Rows([]billing.Record{rec}, m, now) {
			billed += row.Seconds * int64(row.Cards)
		}
	}
	held := int64(last.End.Sub(first.Start) / time.Second)
	if billed > 2*held-missed || billed <= held {
		t.Errorf("%d card seconds billed of two cards held %d s, one of them away %d s or more", billed, held, missed)
	}
}
