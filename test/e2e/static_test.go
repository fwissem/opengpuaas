//go:build e2e && !dynamic

// Static MIG only (decision 26), on the simulated driver's static overlay
// (hack/sim-driver/deploy/overlays/static): pool A is two cards cut 4 x 20Gi,
// pool B one card cut 2 x 40Gi and one cut as a single 80Gi slice, pool C two
// cards not in MIG mode. The dynamic-only scenarios carry the build tag
// dynamic.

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
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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
	requireAssignmentAPI(t)
	published := waitPublishedSizes(t)
	for _, want := range []struct{ pool, sizes string }{{firstPool(), "20Gi"}, {secondPool, "40Gi,80Gi"}} {
		migs, counters := driverSlices(t, want.pool)
		if counters {
			t.Errorf("driver %s publishes counters: not static MIG", want.pool)
		}
		if got := distinct(migs); got != want.sizes {
			t.Errorf("driver %s cuts slices of %s, want %s (the static overlay)", want.pool, got, want.sizes)
		}
		if got := published[want.pool]; got != distinct(migs) {
			t.Errorf("GPUPool %s publishes sizes %s, want the cut slices %s", want.pool, got, distinct(migs))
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
	reader := serviceAccountToken(t, ns, "metrics-reader")
	bindMetricsReader(t, ns, "metrics-reader")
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
	migs, _ := driverSlices(t, secondPool)
	if n := slices.IndexFunc(migs, func(q resource.Quantity) bool { return q.Cmp(resource.MustParse("80Gi")) == 0 }); n < 0 {
		t.Fatalf("driver %s publishes slices %v, want one of 80Gi (card 2 of the static overlay)", secondPool, migs)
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
