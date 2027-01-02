package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// cardsAssignment asks for whole cards (n 0: spec.cards absent, one card).
func cardsAssignment(n int32) *v1alpha1.GPUReservation {
	ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}}
	if n > 0 {
		ga.Spec.Cards = &n
	}
	return ga
}

// TestWholeCardClaimShape: one exact request of N devices of the class,
// selected on the card memory, with no alternatives, constraints or
// configuration; the card memory is recorded on the claim, which is checked
// against it later (verifyClaim), whatever the pool's cards say by then.
func TestWholeCardClaimShape(t *testing.T) {
	const driver = "gpu-c.example.com"
	for _, tt := range []struct {
		n    int32
		want int64
	}{{2, 2}, {0, 1}, {v1alpha1.MaxWholeCards, v1alpha1.MaxWholeCards}} {
		claim := buildWholeCardClaim(cardsAssignment(tt.n), "pool-c", driver, "type", resource.MustParse("80Gi"))
		d := claim.Spec.Devices
		if len(d.Requests) != 1 || len(d.Constraints) != 0 || len(d.Config) != 0 ||
			!reflect.DeepEqual(claim.Annotations, map[string]string{AnnotationCardMemory: "80Gi"}) {
			t.Fatalf("cards %d: claim %+v, want one request and the card memory annotation only", tt.n, claim)
		}
		r := d.Requests[0]
		ex := r.Exactly
		if r.Name != RequestName || len(r.FirstAvailable) != 0 || ex == nil {
			t.Fatalf("cards %d: request %+v, want the exact request %s", tt.n, r, RequestName)
		}
		if ex.DeviceClassName != "pool-c" || ex.AllocationMode != resourcev1.DeviceAllocationModeExactCount || ex.Count != tt.want ||
			ex.AdminAccess != nil || len(ex.Selectors) != 1 ||
			ex.Selectors[0].CEL.Expression != claimText(driver, "type", resource.MustParse("80Gi"), true) {
			t.Errorf("cards %d: exact request %+v, want ExactCount %d on the card memory, no slice", tt.n, ex, tt.want)
		}
		if claim.Name != ClaimName("a") || claim.Namespace != "ns" || !reflect.DeepEqual(claim.Labels, objectLabels(cardsAssignment(tt.n))) {
			t.Errorf("cards %d: claim metadata %+v", tt.n, claim.ObjectMeta)
		}
	}
}

// TestWholeCardClaimRebuiltFromItsAnnotation: an existing whole-card claim is
// checked against the card memory recorded on it, in the form it was
// written (80Gi or 85899345920), so a card memory read again since, unknown
// or written differently, neither holds it back nor fails it; a claim whose
// record is missing or garbled does not match.
func TestWholeCardClaimRebuiltFromItsAnnotation(t *testing.T) {
	const driver = "gpu-c.example.com"
	for _, size := range []string{"80Gi", "85899345920"} {
		have := buildWholeCardClaim(cardsAssignment(2), "pool-c", driver, "type", resource.MustParse(size))
		want := buildWholeCardClaim(cardsAssignment(2), "pool-c", driver, "type", recordedCardMemory(have))
		if diff := claimMismatch(have, want, driver, "uuid"); diff != "" {
			t.Errorf("%s: %s", size, diff)
		}
	}
	for _, record := range []string{"", "lots"} {
		have := buildWholeCardClaim(cardsAssignment(2), "pool-c", driver, "type", resource.MustParse("80Gi"))
		have.Annotations[AnnotationCardMemory] = record
		want := buildWholeCardClaim(cardsAssignment(2), "pool-c", driver, "type", recordedCardMemory(have))
		if diff := claimMismatch(have, want, driver, "uuid"); diff == "" {
			t.Errorf("record %q: the claim matches", record)
		}
	}
}

// TestClaimMismatchWholeCards: a claim matches only with the count and the
// selector the reservation asks for.
func TestClaimMismatchWholeCards(t *testing.T) {
	const driver = "gpu-c.example.com"
	want := buildWholeCardClaim(cardsAssignment(2), "pool-c", driver, "type", resource.MustParse("80Gi"))
	for _, tt := range []struct {
		name     string
		mutate   func(*resourcev1.ResourceClaim)
		mismatch bool
	}{
		{"identical", func(*resourcev1.ResourceClaim) {}, false},
		{"count one", func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Exactly.Count = 1 }, true},
		{"count three", func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Exactly.Count = 3 }, true},
		{"a slice size", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression = CELSelector(driver, resource.MustParse("20Gi"))
		}, true},
		{"all devices", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.AllocationMode = resourcev1.DeviceAllocationModeAll
		}, true},
		{"a constraint", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{Requests: []string{RequestName}}}
		}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			have := want.DeepCopy()
			tt.mutate(have)
			if diff := claimMismatch(have, want, driver, "uuid"); (diff != "") != tt.mismatch {
				t.Errorf("claimMismatch = %q, want mismatch %v", diff, tt.mismatch)
			}
		})
	}
}

// TestPlaceWholeCardsIgnoresPacking: packing and the position preference do
// not apply to whole cards: the claim is created as built (O11).
func TestPlaceWholeCardsIgnoresPacking(t *testing.T) {
	ga := cardsAssignment(2)
	want := buildWholeCardClaim(ga, testPoolB, testDriverB, "type", resource.MustParse("80Gi"))
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: testPoolB}}
	pool := &inventory.Pool{Name: testPoolB, Cards: []inventory.Card{{ID: "n/gpu-0", Attribute: testCardB, FullSize: resource.MustParse("80Gi"),
		Sizes: []inventory.Size{{Memory: resource.MustParse("80Gi"), Total: 1, Free: 1}}}}}
	r := &GPUReservationReconciler{cfg: Config{Packing: PackingLeastRemaining, CardAttribute: testCardAttribute, PositionAttribute: testPositionAttribute},
		position: &atomic.Bool{}}
	r.setPositionPreference(true)
	got, preferred := r.place(context.Background(), ga, class, pool, want)
	if got != want || preferred != "" {
		t.Errorf("place = %+v, %q; want the whole-card claim unchanged and no preferred card", got.Spec, preferred)
	}
}

// TestListedPoolStatusCardsPerNode: the GPUPool publishes the most cards one
// node holds; cards published for all nodes are not counted; a protected
// pool keeps the stored figure.
func TestListedPoolStatusCardsPerNode(t *testing.T) {
	class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "pool-x"}}
	build := func(node string) *inventory.Pool {
		sl := testSlice("x.example.com", "node-x",
			testDevice("a-0", testModelB, "GPU-0", "80Gi"), testDevice("b-0", testModelB, "GPU-1", "80Gi"))
		if node != "" {
			sl.Spec.AllNodes, sl.Spec.NodeName = nil, &node
		}
		p, err := inventory.Build(context.Background(), class, "x.example.com", []resourcev1.ResourceSlice{*sl}, nil,
			inventory.Options{ProductAttribute: testProductAttribute, CardAttribute: testCardAttribute})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if st := listedStatus(gpuPool("pool-x", "", 1), build("node-x")); st.CardsPerNode != 2 {
		t.Errorf("node-local: cardsPerNode %d, want 2", st.CardsPerNode)
	}
	if st := listedStatus(gpuPool("pool-x", "", 1), build("")); st.CardsPerNode != 0 {
		t.Errorf("all nodes: cardsPerNode %d, want 0", st.CardsPerNode)
	}
	obj := gpuPool("pool-x", "", 1)
	obj.Status.CardsPerNode = 4
	if st := protectedStatus(obj, nil); st.CardsPerNode != 4 {
		t.Errorf("protected: cardsPerNode %d, want the stored 4", st.CardsPerNode)
	}
}

// TestHoldingsCardMemoryUnknown: a whole-card holding whose pool has no card
// memory is never counted 0 where quota is decided (strict: an error the
// placement waits on and the renewal is held on); where only shown, it counts
// 0; with the card memory known it counts cards times the card memory.
func TestHoldingsCardMemoryUnknown(t *testing.T) {
	whole := *cardsAssignment(2)
	whole.Spec.Pool, whole.Namespace = "pool-c", "ns-a"
	slice := v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "ns-a"},
		Spec: v1alpha1.GPUReservationSpec{Pool: "pool-c", Memory: sliceOf("20Gi")}}
	gas := []v1alpha1.GPUReservation{whole, slice}
	teamOf := func(string) (string, error) { return "t", nil }
	held := func(*v1alpha1.GPUReservation) (bool, error) { return true, nil }

	_, err := holdings(teamOf, "", gas, "", held, map[string]*resource.Quantity{}, true)
	if !errors.Is(err, errCardMemoryUnknown) {
		t.Errorf("strict, card memory unknown: error %v, want errCardMemoryUnknown", err)
	}
	for _, tt := range []struct {
		name       string
		cardMemory map[string]*resource.Quantity
		want       string
	}{
		{"shown, card memory unknown", map[string]*resource.Quantity{}, "20Gi"},
		{"card memory known", map[string]*resource.Quantity{"pool-c": sliceOf("80Gi")}, "180Gi"},
	} {
		out, err := holdings(teamOf, "", gas, "", held, tt.cardMemory, tt.want == "180Gi")
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		var sum resource.Quantity
		for _, h := range out["pool-c"]["t"] {
			sum.Add(h.Memory)
		}
		if sum.Cmp(resource.MustParse(tt.want)) != 0 {
			t.Errorf("%s: team holds %s, want %s", tt.name, sum.String(), tt.want)
		}
	}
}

// TestRenewalHeldWhileCardMemoryUnknown: a renewal is not judged within
// quota while a holding of the pool cannot be counted.
func TestRenewalHeldWhileCardMemoryUnknown(t *testing.T) {
	s := poolRulesState{team: "t", usageRead: true, cardMemoryUnknown: true}
	s.access.Open = true
	if s.renewable() {
		t.Error("renewable while a whole-card holding cannot be counted")
	}
	s.cardMemoryUnknown = false
	if !s.renewable() {
		t.Error("not renewable once every holding is counted")
	}
}

// TestWholeCardMemory: whole cards count the memory every card shares, only
// when each card can be taken whole; otherwise the reason says which case.
func TestWholeCardMemory(t *testing.T) {
	whole := func(id, size string) inventory.Card {
		return inventory.Card{ID: id, WholeDevice: true, FullSize: resource.MustParse(size),
			Members: []inventory.Device{{Name: id + "-full"}, {Name: id + "-p0"}}}
	}
	parts := inventory.Card{ID: "p", FullSize: resource.MustParse("80Gi"), Members: []inventory.Device{{Name: "p0"}, {Name: "p1"}}}
	for _, tt := range []struct {
		name  string
		cards []inventory.Card
		want  string // "" for none
		why   string
	}{
		{"same memory", []inventory.Card{whole("a", "80Gi"), whole("b", "80Gi")}, "80Gi", ""},
		{"memories differ", []inventory.Card{whole("a", "80Gi"), whole("b", "40Gi")}, "", cardMemoryUnknownMessage("pool-c")},
		{"a card of partitions only", []inventory.Card{whole("a", "80Gi"), parts}, "", notWholeMessage("pool-c")},
	} {
		got, why := wholeCardMemory(&inventory.Pool{Name: "pool-c", Cards: tt.cards})
		switch {
		case tt.want == "" && (got != nil || why != tt.why):
			t.Errorf("%s: %v, %q; want none, %q", tt.name, got, why, tt.why)
		case tt.want != "" && (got == nil || got.Cmp(resource.MustParse(tt.want)) != 0):
			t.Errorf("%s: %v, want %s", tt.name, got, tt.want)
		}
	}
}

// TestTooManyCards: more cards than one node holds is said as such; a pool
// whose whole cards are published for several nodes (no spec.nodeName) is
// told apart: nothing promises one node there (O11).
func TestTooManyCards(t *testing.T) {
	card := func(id, node string) inventory.Card {
		return inventory.Card{ID: id, Node: node, WholeDevice: true, Members: []inventory.Device{{Name: id, Free: true}}}
	}
	for _, tt := range []struct {
		name  string
		cards []inventory.Card
		n     int32
		want  string // "": fits
	}{
		{"two on one node", []inventory.Card{card("a", "n1"), card("b", "n1")}, 2, ""},
		{"one per node", []inventory.Card{card("a", "n1"), card("b", "n2")}, 2, tooManyCardsMessage("pool-c", 2, 1)},
		{"no node", []inventory.Card{card("a", ""), card("b", "")}, 1, noNodeMessage("pool-c")},
	} {
		if got := tooManyCards(&inventory.Pool{Name: "pool-c", Cards: tt.cards}, tt.n); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
	if msg := noNodeMessage("pool-c"); !strings.Contains(msg, "one node") || strings.Contains(msg, "at most 0") {
		t.Errorf("no-node message %q", msg)
	}
}

// TestWholeCardMessages: the words of the whole-card reasons.
func TestWholeCardMessages(t *testing.T) {
	for _, tt := range []struct{ got, want string }{
		{tooManyCardsMessage("gpu-c", 3, 2), "pool gpu-c has at most 2 cards on one node; 3 cannot be reserved together"},
		{wholeCardsNoCapacityMessage("gpu-c", 2, 1),
			"Pool gpu-c is full, contact the administrator. No node has 2 free whole cards of pool gpu-c now; the most free on one node is 1. The request waits until cards are released."},
		{wholeCardsNoCapacityMessage("gpu-c", 1, 0),
			"Pool gpu-c is full, contact the administrator. No node has 1 free whole card of pool gpu-c now; the most free on one node is 0. The request waits until cards are released."},
		{modeMismatchMessage("gpu-c", true), "pool gpu-c takes whole cards: set spec.cards (1 to 8), not spec.memory"},
		{modeMismatchMessage("gpu-a", false), "pool gpu-a is sliced: set spec.memory to one of its sizes, not spec.cards"},
		{requestText(cardsAssignment(0)), "1 whole card"},
		{requestText(cardsAssignment(2)), "2 whole cards"},
	} {
		if tt.got != tt.want {
			t.Errorf("message %q, want %q", tt.got, tt.want)
		}
	}
	if msg := cardMemoryUnknownMessage("gpu-c"); !strings.Contains(msg, "pool gpu-c") || !strings.Contains(msg, "waits") {
		t.Errorf("CardMemoryUnknown message %q", msg)
	}
}
