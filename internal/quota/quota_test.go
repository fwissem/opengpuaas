package quota

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func q(s string) resource.Quantity { return resource.MustParse(s) }
func qp(s string) *resource.Quantity {
	v := q(s)
	return &v
}
func hold(ns, mem string) Holding { return Holding{Namespace: ns, Memory: q(mem)} }
func req(ns, mem string) Request {
	return Request{Team: "NXPRJ", Pool: "gpu-a.example.com", Namespace: ns, Memory: q(mem)}
}

func TestCheckTeamLimit(t *testing.T) {
	held := []Holding{hold("a", "20Gi"), hold("b", "10Gi")}
	for _, c := range []struct {
		name    string
		limit   *resource.Quantity
		memory  string
		allowed bool
		reason  string
	}{
		{"under the limit", qp("40Gi"), "5Gi", true, ""},
		{"exactly at the limit passes", qp("40Gi"), "10Gi", true, ""},
		{"over the limit is refused", qp("40Gi"), "11Gi", false, v1alpha1.ReasonOverQuota},
		{"no limit passes whatever the size", nil, "1000Gi", true, ""},
		{"a limit of zero refuses any request", qp("0"), "1Gi", false, v1alpha1.ReasonOverQuota},
		{"already over the limit refuses", qp("20Gi"), "1Gi", false, v1alpha1.ReasonOverQuota},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := Check(req("a", c.memory), Limits{Team: c.limit}, held)
			if d.Allowed != c.allowed || d.Reason != c.reason {
				t.Errorf("allowed %v reason %q, want %v %q", d.Allowed, d.Reason, c.allowed, c.reason)
			}
		})
	}
}

func TestCheckLimitZeroWithNoHoldings(t *testing.T) {
	if d := Check(req("a", "1Gi"), Limits{Team: qp("0")}, nil); d.Allowed {
		t.Error("a limit of 0 must refuse even the first request")
	}
}

func TestCheckRefusalReportsUsageAndLimit(t *testing.T) {
	d := Check(req("a", "20Gi"), Limits{Team: qp("40Gi")}, []Holding{hold("a", "20Gi"), hold("b", "20Gi")})
	if d.Used.Cmp(q("40Gi")) != 0 || d.Limit.Cmp(q("40Gi")) != 0 {
		t.Errorf("used %s limit %s", d.Used.String(), d.Limit.String())
	}
}

func TestCheckNamespaceCap(t *testing.T) {
	held := []Holding{hold("a", "20Gi"), hold("b", "5Gi")}
	l := Limits{Team: qp("100Gi"), Caps: map[string]resource.Quantity{"a": q("24Gi")}}
	for _, c := range []struct {
		name    string
		ns, mem string
		allowed bool
		reason  string
	}{
		{"the capped namespace within its cap", "a", "4Gi", true, ""},
		{"the capped namespace over its cap", "a", "5Gi", false, v1alpha1.ReasonOverNamespaceCap},
		{"another namespace is not held by the cap", "b", "50Gi", true, ""},
		{"a namespace without cap", "c", "50Gi", true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := Check(req(c.ns, c.mem), l, held)
			if d.Allowed != c.allowed || d.Reason != c.reason {
				t.Errorf("allowed %v reason %q", d.Allowed, d.Reason)
			}
		})
	}
}

func TestCheckCapReportsTheNamespacesOwnFigures(t *testing.T) {
	l := Limits{Caps: map[string]resource.Quantity{"a": q("20Gi")}}
	d := Check(req("a", "20Gi"), l, []Holding{hold("a", "20Gi"), hold("b", "30Gi")})
	if d.Reason != v1alpha1.ReasonOverNamespaceCap || d.Used.Cmp(q("20Gi")) != 0 || d.Limit.Cmp(q("20Gi")) != 0 {
		t.Errorf("%+v", d)
	}
}

func TestCheckTeamLimitComesFirst(t *testing.T) {
	l := Limits{Team: qp("10Gi"), Caps: map[string]resource.Quantity{"a": q("5Gi")}}
	if d := Check(req("a", "20Gi"), l, nil); d.Reason != v1alpha1.ReasonOverQuota {
		t.Errorf("reason %q", d.Reason)
	}
}

func TestBreakdownLargestFirstThenByName(t *testing.T) {
	held := []Holding{hold("c", "1Gi"), hold("b", "2Gi"), hold("a", "2Gi"), hold("c", "1Gi")}
	_, _, by := Usage(Limits{}, held)
	var got []string
	for _, n := range by {
		got = append(got, n.Namespace+" "+n.Used.String())
	}
	if want := "a 2Gi,b 2Gi,c 2Gi"; strings.Join(got, ",") != want {
		t.Errorf("got %v, want %s", got, want)
	}
	held = []Holding{hold("x", "1Gi"), hold("y", "3Gi"), hold("z", "2Gi")}
	_, _, by = Usage(Limits{}, held)
	if by[0].Namespace != "y" || by[1].Namespace != "z" || by[2].Namespace != "x" {
		t.Errorf("order %v", by)
	}
}

func TestUsageCarriesCapsAndListsCappedNamespaces(t *testing.T) {
	l := Limits{Caps: map[string]resource.Quantity{"a": q("4Gi"), "idle": q("1Gi")}}
	used, over, by := Usage(l, []Holding{hold("a", "2Gi"), hold("b", "1Gi")})
	if used.Cmp(q("3Gi")) != 0 || over {
		t.Errorf("used %s over %v", used.String(), over)
	}
	caps := map[string]string{}
	for _, n := range by {
		c := "-"
		if n.Cap != nil {
			c = n.Cap.String()
		}
		caps[n.Namespace] = c
	}
	if fmt.Sprint(caps) != "map[a:4Gi b:- idle:1Gi]" {
		t.Errorf("%v", caps)
	}
}

func TestUsageOverIsStrictlyGreater(t *testing.T) {
	held := []Holding{hold("a", "40Gi")}
	for _, c := range []struct {
		name  string
		limit *resource.Quantity
		over  bool
	}{
		{"at the limit", qp("40Gi"), false},
		{"over the limit", qp("39Gi"), true},
		{"under the limit", qp("41Gi"), false},
		{"no limit", nil, false},
		{"a limit of zero", qp("0"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, over, _ := Usage(Limits{Team: c.limit}, held); over != c.over {
				t.Errorf("over %v", over)
			}
		})
	}
}

func TestMessageTeamForm(t *testing.T) {
	held := []Holding{hold("nxprj-dev", "20Gi"), hold("nxprj-train", "20Gi")}
	d := Check(req("nxprj-dev", "20Gi"), Limits{Team: qp("40Gi")}, held)
	want := "team NXPRJ is over its GPU quota in pool gpu-a.example.com: it holds 40Gi of 40Gi " +
		"(nxprj-dev 20Gi, nxprj-train 20Gi); this request of 20Gi would bring it to 60Gi. " +
		"No reservation is queued for quota: release one, or ask an administrator to raise the quota, then request again."
	if got := d.Message(req("nxprj-dev", "20Gi")); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestMessageCapForm(t *testing.T) {
	l := Limits{Team: qp("100Gi"), Caps: map[string]resource.Quantity{"nxprj-dev": q("20Gi")}}
	r := req("nxprj-dev", "20Gi")
	d := Check(r, l, []Holding{hold("nxprj-dev", "20Gi")})
	want := "namespace nxprj-dev is capped at 20Gi in pool gpu-a.example.com by team NXPRJ: it holds 20Gi; " +
		"this request of 20Gi would bring it to 40Gi."
	if got := d.Message(r); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestMessageUsesCanonicalQuantities(t *testing.T) {
	r := req("a", "20480Mi")
	d := Check(r, Limits{Team: qp("0")}, nil)
	if m := d.Message(r); !strings.Contains(m, "request of 20Gi") || !strings.Contains(m, "of 0;") {
		t.Errorf("%s", m)
	}
}

func TestMessageBreakdownBoundedAtTen(t *testing.T) {
	var held []Holding
	for i := 0; i < 13; i++ {
		held = append(held, hold(fmt.Sprintf("ns-%02d", i), "1Gi"))
	}
	r := req("ns-00", "1Gi")
	m := Check(r, Limits{Team: qp("13Gi")}, held).Message(r)
	if !strings.Contains(m, "ns-09 1Gi, and 3 more)") || strings.Contains(m, "ns-10") {
		t.Errorf("%s", m)
	}
	// Exactly ten are listed in full.
	held = held[:10]
	m = Check(r, Limits{Team: qp("10Gi")}, held).Message(r)
	if strings.Contains(m, "more") || !strings.Contains(m, "ns-09 1Gi)") {
		t.Errorf("%s", m)
	}
}

// TestMemoryOf: a slice counts its size; whole cards count cards (absent:
// one) times the card memory, which must be known.
func TestMemoryOf(t *testing.T) {
	spec := func(memory *resource.Quantity, cards *int32) *v1alpha1.GPUReservation {
		return &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Memory: memory, Cards: cards}}
	}
	two := int32(2)
	for _, c := range []struct {
		name       string
		ga         *v1alpha1.GPUReservation
		cardMemory *resource.Quantity
		want       string
		ok         bool
	}{
		{"slice", spec(qp("20Gi"), nil), qp("80Gi"), "20Gi", true},
		{"slice, card memory unknown", spec(qp("20Gi"), nil), nil, "20Gi", true},
		{"two cards", spec(nil, &two), qp("80Gi"), "160Gi", true},
		{"cards absent: one", spec(nil, nil), qp("80Gi"), "80Gi", true},
		{"cards, card memory unknown", spec(nil, &two), nil, "0", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := MemoryOf(c.ga, c.cardMemory)
			if ok != c.ok || got.Cmp(q(c.want)) != 0 {
				t.Errorf("MemoryOf = %s, %v; want %s, %v", got.String(), ok, c.want, c.ok)
			}
		})
	}
}

func life(ns, mem string) Holding { return Holding{Namespace: ns, Memory: q(mem), Lifetime: true} }

// TestLifetimeCheck: only the active Lifetime holdings count against the
// lifetime limit; equal passes, a limit of 0 refuses.
func TestLifetimeCheck(t *testing.T) {
	held := []Holding{life("a", "20Gi"), life("b", "20Gi"), hold("a", "40Gi")}
	for _, c := range []struct {
		name, limit, memory string
		allowed             bool
	}{
		{"timed holdings do not count", "60Gi", "20Gi", true},
		{"exactly at the limit passes", "40Gi", "0", true},
		{"over the limit", "40Gi", "20Gi", false},
		{"a limit of 0 refuses", "0", "1Gi", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := LifetimeCheck(req("a", c.memory), q(c.limit), held)
			if d.Allowed != c.allowed {
				t.Fatalf("allowed %v, want %v", d.Allowed, c.allowed)
			}
			if !c.allowed && (d.Reason != v1alpha1.ReasonOverLifetimeLimit || d.Used.Cmp(q("40Gi")) != 0 || d.Limit.Cmp(q(c.limit)) != 0) {
				t.Errorf("reason %s used %s limit %s", d.Reason, d.Used.String(), d.Limit.String())
			}
		})
	}
	if d := LifetimeCheck(req("a", "1Gi"), q("0"), nil); d.Allowed {
		t.Error("a lifetime limit of 0 must refuse the first activation")
	}
}

func TestMessageLifetimeForm(t *testing.T) {
	r := req("a", "20Gi")
	d := LifetimeCheck(r, q("40Gi"), []Holding{life("a", "20Gi"), life("b", "20Gi")})
	want := "team NXPRJ is at its lifetime limit in pool gpu-a.example.com: active Lifetime reservations hold 40Gi of 40Gi; " +
		"this one of 20Gi would bring them to 60Gi. It keeps running as Timed until an administrator raises the limit " +
		"or another Lifetime is released."
	if got := d.Message(r); got != want {
		t.Errorf("message %q\nwant %q", got, want)
	}
}

// TestCheckCountsLifetimeHoldings: Check is unchanged by Lifetime holdings,
// which count against the team quota as every holding does.
func TestCheckCountsLifetimeHoldings(t *testing.T) {
	plain := []Holding{hold("a", "20Gi"), hold("b", "20Gi")}
	mixed := []Holding{life("a", "20Gi"), hold("b", "20Gi")}
	for _, l := range []Limits{{Team: qp("40Gi")}, {Team: qp("60Gi")}, {Caps: map[string]resource.Quantity{"a": q("30Gi")}}} {
		p, m := Check(req("a", "20Gi"), l, plain), Check(req("a", "20Gi"), l, mixed)
		if p.Allowed != m.Allowed || p.Reason != m.Reason || p.Used.Cmp(m.Used) != 0 {
			t.Errorf("limits %+v: plain %+v, with a Lifetime %+v", l, p, m)
		}
	}
}

func TestHoldingOf(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: qp("20Gi")},
	}
	for _, lifetime := range []bool{false, true} {
		h, ok := HoldingOf(ga, lifetime, nil)
		if !ok || h.Namespace != "ns-a" || h.Memory.Cmp(q("20Gi")) != 0 || h.Lifetime != lifetime {
			t.Errorf("HoldingOf(_, %v) = %+v, %v", lifetime, h, ok)
		}
		h.Memory.Add(q("1Gi"))
		if ga.Spec.Memory.Cmp(q("20Gi")) != 0 {
			t.Error("HoldingOf shares the spec's quantity")
		}
	}
	// Whole cards count cards times the card memory; unknown, not ok.
	two := int32(2)
	cards := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a"}, Spec: v1alpha1.GPUReservationSpec{Cards: &two}}
	if h, ok := HoldingOf(cards, false, qp("80Gi")); !ok || h.Memory.Cmp(q("160Gi")) != 0 {
		t.Errorf("two whole cards of 80Gi: %+v, %v", h, ok)
	}
	if _, ok := HoldingOf(cards, false, nil); ok {
		t.Error("whole cards without a card memory: ok, want not")
	}
}

func TestHeldByStatus(t *testing.T) {
	ga := func(phase v1alpha1.GPUReservationPhase, reason string) *v1alpha1.GPUReservation {
		g := &v1alpha1.GPUReservation{Status: v1alpha1.GPUReservationStatus{Phase: phase}}
		if reason != "" {
			meta.SetStatusCondition(&g.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: reason})
		}
		return g
	}
	for _, c := range []struct {
		name string
		ga   *v1alpha1.GPUReservation
		want bool
	}{
		{"reserved", ga(v1alpha1.PhaseReserved, ""), true},
		{"expired", ga(v1alpha1.PhaseExpired, ""), true},
		{"releasing", ga(v1alpha1.PhaseReleasing, ""), true},
		{"pending, waiting for allocation", ga(v1alpha1.PhasePending, v1alpha1.ReasonWaitingForAllocation), true},
		{"pending, unschedulable", ga(v1alpha1.PhasePending, v1alpha1.ReasonUnschedulable), true},
		{"pending, pod rejected", ga(v1alpha1.PhasePending, v1alpha1.ReasonPodRejected), true},
		{"failed", ga(v1alpha1.PhaseFailed, v1alpha1.ReasonRejected), false},
		{"pending, queued", ga(v1alpha1.PhasePending, v1alpha1.ReasonQueued), false},
		{"pending, pool disabled", ga(v1alpha1.PhasePending, v1alpha1.ReasonPoolDisabled), false},
		{"pending, pool not open", ga(v1alpha1.PhasePending, v1alpha1.ReasonPoolNotOpen), false},
		{"pending, no reason yet", ga(v1alpha1.PhasePending, ""), false},
		{"no phase", ga("", ""), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := HeldByStatus(c.ga); got != c.want {
				t.Errorf("got %v", got)
			}
		})
	}
}

// lost is a holding flagged DevicePublished False (decision 71).
func lost(ns, name, mem string) Holding {
	return Holding{Namespace: ns, Name: name, Memory: q(mem), Unpublished: true}
}

func TestHoldingOfUnpublished(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "r"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: qp("20Gi")},
	}
	if h, _ := HoldingOf(ga, false, nil); h.Unpublished || h.Name != "r" {
		t.Errorf("no DevicePublished condition: %+v, want published, named r", h)
	}
	for _, c := range []struct {
		status metav1.ConditionStatus
		want   bool
	}{{metav1.ConditionTrue, false}, {metav1.ConditionFalse, true}} {
		meta.SetStatusCondition(&ga.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDevicePublished,
			Status: c.status, Reason: v1alpha1.ReasonDeviceNotPublished})
		if h, _ := HoldingOf(ga, false, nil); h.Unpublished != c.want {
			t.Errorf("DevicePublished %s: Unpublished %v, want %v", c.status, h.Unpublished, c.want)
		}
	}
}

func TestUnpublishedWait(t *testing.T) {
	team := Limits{Team: qp("80Gi")}
	capped := Limits{Team: qp("200Gi"), Caps: map[string]resource.Quantity{"ns-a": q("40Gi")}}
	for _, c := range []struct {
		name  string
		l     Limits
		held  []Holding
		wait  bool
		parts []string
	}{
		{"over only because of flagged ones", team, []Holding{lost("ns-a", "l0", "40Gi"), lost("ns-b", "l1", "40Gi")}, true,
			[]string{"team T holds 80Gi of its GPU quota of 80Gi in pool p", "80Gi of it", "ns-a/l0",
				"1 in namespace ns-b (40Gi)", "This request of 40Gi may go ahead by itself"}},
		{"room once one flagged goes", team, []Holding{hold("ns-a", "40Gi"), lost("ns-b", "l1", "40Gi")}, true,
			[]string{"40Gi of it", "1 in namespace ns-b (40Gi)"}},
		{"over even without them", team, []Holding{hold("ns-a", "80Gi"), lost("ns-b", "l1", "40Gi")}, false, nil},
		{"none flagged", team, []Holding{hold("ns-a", "80Gi")}, false, nil},
		{"cap held by a flagged one of the namespace", capped, []Holding{lost("ns-a", "l0", "40Gi"), lost("ns-b", "l1", "40Gi")}, true,
			[]string{"namespace ns-a holds 40Gi of its cap of 40Gi", "40Gi of it", "ns-a/l0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := Request{Team: "T", Pool: "p", Namespace: "ns-a", Memory: q("40Gi")}
			d := Check(r, c.l, c.held)
			if d.Allowed {
				t.Fatal("Check allowed the request; the case needs a refusal")
			}
			msg, wait := UnpublishedWait(d, r, c.l, c.held)
			if wait != c.wait {
				t.Fatalf("wait %v, want %v (%q)", wait, c.wait, msg)
			}
			for _, p := range c.parts {
				if !strings.Contains(msg, p) {
					t.Errorf("message %q does not contain %q", msg, p)
				}
			}
			if strings.Contains(msg, "ns-b/l1") {
				t.Errorf("message names another namespace's reservation: %q", msg)
			}
		})
	}
}
