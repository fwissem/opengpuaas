//go:build e2e && !dynamic

// Static MIG only (decision 26), on the simulated driver's base (static MIG,
// the default; make sim-mode MODE=static): pool A is two cards cut 4 x 20Gi,
// pool B one card cut 2 x 40Gi and one cut as a single 80Gi slice, pool C two
// cards not in MIG mode. The dynamic-only scenarios carry the build tag
// dynamic.

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// driverSlices returns the memories of the driver's devices of type "mig"
// (sorted, one per device), and whether the driver publishes a counter set
// or a device that consumes one.
func driverSlices(t *testing.T, driver string) (migs []resource.Quantity, counters bool) {
	t.Helper()
	var list resourcev1.ResourceSliceList
	if err := k8sClient.List(opContext(t), &list); err != nil {
		t.Fatalf("list resource slices: %v", err)
	}
	attr := func(d resourcev1.Device, name string) string {
		if a, ok := d.Attributes[resourcev1.QualifiedName(driver+"/"+name)]; ok && a.StringValue != nil {
			return *a.StringValue
		}
		if a, ok := d.Attributes[resourcev1.QualifiedName(name)]; ok && a.StringValue != nil {
			return *a.StringValue
		}
		return ""
	}
	for _, s := range list.Items {
		if s.Spec.Driver != driver {
			continue
		}
		counters = counters || len(s.Spec.SharedCounters) > 0
		for _, d := range s.Spec.Devices {
			counters = counters || len(d.ConsumesCounters) > 0
			if c, ok := d.Capacity["memory"]; ok && attr(d, "type") == "mig" {
				migs = append(migs, c.Value)
			}
		}
	}
	slices.SortFunc(migs, func(a, b resource.Quantity) int { return a.Cmp(b) })
	return migs, counters
}

// distinct returns the distinct quantities of a sorted list, comma-separated.
// It works on a copy: CompactFunc clears the tail of the slice it compacts,
// so a second call on the caller's slice would read zero quantities.
func distinct(qs []resource.Quantity) string {
	qs = slices.CompactFunc(slices.Clone(qs), func(a, b resource.Quantity) bool { return a.Cmp(b) == 0 })
	names := make([]string, len(qs))
	for i, q := range qs {
		names[i] = q.String()
	}
	return strings.Join(names, ",")
}

// TestStaticSizesAreCutSlices: the drivers of pools A and B publish pre-cut
// slices and no counter, and the sizes each GPUPool publishes (what admission
// accepts) are exactly the sizes of those slices.
func TestStaticSizesAreCutSlices(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	published := waitPublishedSizes(t)
	if got := firstPool(); got != card.first.name {
		t.Errorf("the first pool of the policies is %s, want %s", got, card.first.name)
	}
	for _, want := range []testPool{card.first, card.second} {
		migs, counters := driverSlices(t, want.driver)
		if counters {
			t.Errorf("driver %s publishes counters: not static MIG", want.driver)
		}
		if got := distinct(migs); got != want.sizes {
			t.Errorf("driver %s cuts slices of %s, want %s (the static overlay, or %s)", want.driver, got, want.sizes, cardLayoutEnv)
		}
		if got := published[want.name]; got != distinct(migs) {
			t.Errorf("GPUPool %s publishes sizes %s, want the cut slices %s", want.name, got, distinct(migs))
		}
	}
}

// placementsNone reads opengpuaas_placements_total{pool,result="none"} from
// the controller's /metrics; 0 when the series is not there yet.
func placementsNone(t *testing.T, scrape func() (int, string), pool string) (float64, error) {
	t.Helper()
	code, body := scrape()
	if code != http.StatusOK {
		return 0, fmt.Errorf("status %d", code)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	m := findSeries(families["opengpuaas_placements_total"], map[string]string{"pool": pool, "result": "none"})
	return m.GetCounter().GetValue(), nil
}

// TestStaticNoPacking: on static MIG the controller packs nothing. Two 20Gi
// reservations on the empty first pool each get the exact claim (one request,
// no alternatives, no preferred card), are counted as placement "none", and
// no PlacementFallback event is recorded.
func TestStaticNoPacking(t *testing.T) {
	requireAssignmentAPI(t)
	pool := waitFirstPoolFree(t)
	ns := newTestNamespace(t, "static-nopack")
	joinTeam(t, ns)
	reader := metricsToken(t, ns, "metrics-reader")
	ca := serviceCA(t)
	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	scrape := func() (int, string) { return metricsGet(t, ca, ep.service, addr, reader) }
	var before float64
	poll(t, 2*time.Minute, "the controller's /metrics", func(context.Context) (bool, string) {
		v, err := placementsNone(t, scrape, pool)
		before = v
		return err == nil, fmt.Sprint(err)
	})

	const n = 2
	for i := range n {
		ga := reserveOne(t, ns, fmt.Sprintf("e2e-static-%d", i))
		claim := getClaim(t, ga.Namespace, ga.Status.ClaimName)
		req := claim.Spec.Devices.Requests[0]
		if len(claim.Spec.Devices.Requests) != 1 || req.Exactly == nil || len(req.FirstAvailable) != 0 {
			t.Errorf("%s: claim requests %+v, want the exact request alone", ga.Name, claim.Spec.Devices.Requests)
		}
		if p := claim.Annotations[preferredCardAnnotation]; p != "" {
			t.Errorf("%s: claim prefers card %q, want none", ga.Name, p)
		}
		t.Logf("%s: device %s on card %s", ga.Name, ga.Status.Device, ga.Status.Card)
	}
	poll(t, 2*time.Minute, fmt.Sprintf("placement none counted %d more times for %s", n, pool), func(context.Context) (bool, string) {
		v, err := placementsNone(t, scrape, pool)
		return err == nil && v >= before+n, fmt.Sprintf("%g (before %g), %v", v, before, err)
	})
	if fallbacks := eventsWithReason(t, ns, "PlacementFallback"); len(fallbacks) > 0 {
		t.Errorf("PlacementFallback events: %v, want none", fallbacks)
	}
}

// TestStaticMIGCardOffersNoWholeCard: a MIG card offers only its slices, even
// card 2 of pool B, cut as one 80Gi slice. With pool B switched to whole
// cards, it publishes no card per node, and a request of one whole card waits
// (CardMemoryUnknown) with the message that a card publishes no whole device,
// and gets no claim.
func TestStaticMIGCardOffersNoWholeCard(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	migs, _ := driverSlices(t, secondPoolDriver)
	sizes := card.second.sizeList()
	largest := resource.MustParse(sizes[len(sizes)-1])
	if n := slices.IndexFunc(migs, func(q resource.Quantity) bool { return q.Cmp(largest) == 0 }); n < 0 {
		t.Fatalf("driver %s publishes slices %v, want one of %s (80Gi, card 2 of the static overlay)", secondPoolDriver, migs, largest.String())
	}
	setPoolSpec(t, secondPool, map[string]any{"mode": string(v1alpha1.PoolModeWholeCard)})
	poll(t, 2*time.Minute, "pool B in whole cards, no card per node", func(ctx context.Context) (bool, string) {
		var gp v1alpha1.GPUPool
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: secondPool}, &gp); err != nil {
			return false, err.Error()
		}
		return gp.Spec.IsWholeCard() && gp.Status.ObservedGeneration == gp.Generation && gp.Status.CardsPerNode == 0,
			fmt.Sprintf("mode %q, cardsPerNode %d", gp.Spec.Mode, gp.Status.CardsPerNode)
	})

	ns := newTestNamespace(t, "static-whole")
	joinTeam(t, ns)
	one := int32(1)
	ga := newAssignment(ns, "one-card")
	ga.Spec.Pool, ga.Spec.Memory, ga.Spec.Cards = secondPool, nil, &one
	createAssignment(t, ga)
	got := waitForAssignment(t, ga, time.Minute, "phase Pending, reason CardMemoryUnknown", func(g *v1alpha1.GPUReservation) bool {
		reason, _ := reservedReason(g)
		return g.Status.Phase == v1alpha1.PhasePending && reason == v1alpha1.ReasonCardMemoryUnknown
	})
	if _, msg := reservedReason(got); !strings.Contains(msg, "publishes no device that takes the whole card") {
		t.Errorf("message %q, want it to say that a card publishes no whole device", msg)
	}
	assertNoClaim(t, ga)
}

// setSimLayout sets MIG_LAYOUT of the simulated driver's pool b and restarts
// its DaemonSet, as an administrator re-cuts a card and restarts the
// driver's plugin.
func setSimLayout(t *testing.T, layout string) {
	t.Helper()
	setSimSetting(t, "MIG_LAYOUT", layout)
}

// setSimSetting sets one key of the simulated driver's pool b settings and
// restarts its DaemonSet, which reads them at start.
func setSimSetting(t *testing.T, key, value string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: simNamespace, Name: "sim-driver-b-config"}}
	body := fmt.Sprintf(`{"data":{%q:%q}}`, key, value)
	if err := k8sClient.Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(body))); err != nil {
		t.Fatalf("set %s of pool b: %v", key, err)
	}
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: simNamespace, Name: "dra-sim-driver-b"}}
	restart := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`,
		time.Now().Format(time.RFC3339Nano))
	if err := k8sClient.Patch(ctx, ds, client.RawPatch(types.MergePatchType, []byte(restart))); err != nil {
		t.Fatalf("restart the driver of pool b: %v", err)
	}
}

// waitPoolBSizes waits until pool b's GPUPool publishes the sizes.
func waitPoolBSizes(t *testing.T, want string) {
	t.Helper()
	poll(t, 5*time.Minute, "pool b sizes "+want, func(ctx context.Context) (bool, string) {
		var gp v1alpha1.GPUPool
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: secondPool}, &gp); err != nil {
			return false, err.Error()
		}
		var sizes []string
		for _, s := range gp.Status.Sizes {
			sizes = append(sizes, s.String())
		}
		return strings.Join(sizes, ",") == want, strings.Join(sizes, ",")
	})
}

// recutRealCard runs the command of the run (E2E_RECUT_COMMAND) with "away" or
// "back", while the node of the card is the one of the start of the run. One that fails,
// or takes more than 20 minutes, fails the test.
func recutRealCard(t *testing.T, to string) {
	t.Helper()
	node := identified(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: cardBefore.node}})
	if err := stillThere(k8sClient, node, &corev1.Node{}); err != nil {
		t.Fatalf("the card is not cut again (%s): %v", to, err)
	}
	bash := toolPath(t, bashEnv, "bash", "the re-cut of the real card")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, card.recutCommand, to) //nolint:gosec // G204: the operator's own command
	cmd.WaitDelay = 10 * time.Second                             // a child left behind must not hold the run
	out, err := cmd.CombinedOutput()
	t.Logf("%s %s: %v\n%s", card.recutCommand, to, err, out)
	if err != nil {
		t.Fatalf("the re-cut of the card (%s %s) failed: %v", card.recutCommand, to, err)
	}
}

// TestStaticLayoutChangeFlagsReservation: pool b's card 0 is re-cut from
// 40Gi,40Gi to 20Gi,20Gi,40Gi and the driver restarted. The 40Gi reservation
// held on card 0 (its device now 20Gi) is flagged DevicePublished False and
// kept, with its claim; the pool's sizes are recomputed. The layout is
// restored when the test ends (to the value read before; after a killed run
// or a -timeout panic the cleanup does not run: make sim-mode MODE=static
// restores it). It restarts a driver: it runs last in this file, serially.
func TestStaticLayoutChangeFlagsReservation(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	waitPoolBSizes(t, card.second.sizes)
	if card.real && card.recutCommand == "" {
		t.Fatalf("set %s and %s: this scenario cuts the real card again", recutCommandEnv, recutLayoutEnv)
	}
	ns := newTestNamespace(t, "static-recut")
	joinTeam(t, ns)
	ga := newAssignment(ns, "recut")
	ga.Spec.Pool, ga.Spec.Memory = secondPool, sliceOf(card.second.slice)
	createAssignment(t, ga)
	held := waitReserved(t, ga)
	t.Logf("%s held on %s", card.second.slice, held.Status.Device)
	claim := getClaim(t, ga.Namespace, held.Status.ClaimName)

	if card.real {
		t.Cleanup(func() {
			recutRealCard(t, "back")
			waitPoolBSizes(t, card.second.sizes)
		})
		recutRealCard(t, "away")
		waitPoolBSizes(t, card.recutSizes)
	} else {
		var cm corev1.ConfigMap
		if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: simNamespace, Name: "sim-driver-b-config"}, &cm); err != nil {
			t.Fatalf("read the layout of pool b: %v", err)
		}
		layout := cm.Data["MIG_LAYOUT"]
		t.Cleanup(func() {
			setSimLayout(t, layout)
			waitPoolBSizes(t, "40Gi,80Gi")
		})
		setSimLayout(t, "20Gi,20Gi,40Gi;80Gi")
		waitPoolBSizes(t, "20Gi,40Gi,80Gi")
	}

	got := waitForAssignment(t, ga, 3*time.Minute, "DevicePublished False", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDevicePublished)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonDeviceNotPublished
	})
	c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionDevicePublished)
	if !strings.Contains(c.Message, "is no longer published by the driver (a re-cut or a card fault); the reservation is kept and counted until you delete it") {
		t.Errorf("message %q", c.Message)
	}
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != held.Status.Device {
		t.Errorf("flagged reservation: phase %s on %s, want kept Reserved on %s", got.Status.Phase, got.Status.Device, held.Status.Device)
	}
	if after := getClaim(t, ga.Namespace, held.Status.ClaimName); after.UID != claim.UID || after.Status.Allocation == nil {
		t.Errorf("claim changed: %s, allocation %v; want the same, kept", after.UID, after.Status.Allocation)
	}
	deleteAssignment(t, ga)
}
