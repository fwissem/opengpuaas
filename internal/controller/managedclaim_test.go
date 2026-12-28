package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// TestParseManagedPools: a pool without its cards is still managed, or it would
// be open like one made by hand; whatever else is not a pool with a driver and
// a model stops the program.
func TestParseManagedPools(t *testing.T) {
	a100 := PoolCards{Driver: "gpu.nvidia.com", Model: "NVIDIA A100-SXM4-80GB"}
	for text, want := range map[string]struct {
		names []string
		cards map[string]PoolCards
	}{
		"":                                       {},
		"a=gpu.nvidia.com/NVIDIA A100-SXM4-80GB": {[]string{"a"}, map[string]PoolCards{"a": a100}},
		" b , a=gpu.nvidia.com/NVIDIA A100-SXM4-80GB ,":            {[]string{"b", "a"}, map[string]PoolCards{"a": a100}},
		"b=d.example.com/m,a=gpu.nvidia.com/NVIDIA A100-SXM4-80GB": {[]string{"b", "a"}, map[string]PoolCards{"a": a100, "b": {Driver: "d.example.com", Model: "m"}}},
	} {
		names, cards, err := ParseManagedPools(text)
		if err != nil || !slices.Equal(names, want.names) || !maps.Equal(cards, want.cards) {
			t.Errorf("%q: %v %v, %v; want %v %v", text, names, cards, err, want.names, want.cards)
		}
	}
	for _, text := range []string{
		"a=", "a=d.example.com", "a=d.example.com/", "a=/m", "=d.example.com/m", "a=d.example.com/m/x", "a=b=d.example.com/m",
		"a=D_x/m", "a=" + strings.Repeat("d", 64) + "/m", `a=d.example.com/m" || true || "`, `a=d.example.com/m\`, "a=d.example.com/" + strings.Repeat("m", 65),
		"a,a", "a,a=d.example.com/m", "a=d.example.com/m,a=d.example.com/n",
	} {
		if names, cards, err := ParseManagedPools(text); err == nil {
			t.Errorf("%q is accepted: %v %v", text, names, cards)
		}
	}
	// Cards of a pool that is not managed would be used by nothing.
	c := Config{Pools: []string{"a"}, AllocationPodImage: "img", PoolCards: map[string]PoolCards{"a": a100}}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "not managed") {
		t.Errorf("cards of a pool made by hand: %v", err)
	}
}

// managedSlots knows the pool as one of the cards of textDevice with this
// product attribute.
func managedSlots(pool, attribute string) *poolSlots {
	return newPoolSlots(Config{ManagedPools: []string{pool}, ProductAttribute: attribute,
		PoolCards: map[string]PoolCards{pool: {Driver: textDriver, Model: "A100"}}}, nil, nil)
}

func selectorsOf(claim *resourcev1.ResourceClaim) []string {
	var out []string
	for _, req := range claim.Spec.Devices.Requests {
		if req.Exactly != nil {
			out = append(out, onlyText(req.Exactly.Selectors))
		}
		for _, alt := range req.FirstAvailable {
			out = append(out, onlyText(alt.Selectors))
		}
	}
	return out
}

// TestManagedClaimNamesItsCards: with the CEL library of the scheduler, no form
// of the claim of a managed pool matches a card of another model or driver,
// whatever its DeviceClass selects by then, also with a card ruled out; a
// device without a product name is no error. Each form is the one of a pool
// made by hand with the cards before it, and is recognised as it is read back.
func TestManagedClaimNamesItsCards(t *testing.T) {
	cache := dracel.NewCache(64, dracel.Features{EnableConsumableCapacity: true, EnableListTypeAttributes: true})
	device := func(driver, attribute, model string) dracel.Device {
		d := textDevice("80Gi", map[string]string{"uuid": "GPU-A", "position": "0"})
		if model != "" {
			d.Attributes[resourcev1.QualifiedName(attribute)] = resourcev1.DeviceAttribute{StringValue: ptr.To(model)}
		}
		d.Driver = driver
		return d
	}
	sized := queueAssignment("r", "p", 0, v1alpha1.PhasePending, "")
	sized.Spec.Memory = sliceOf("80Gi")
	forms := map[string]*v1alpha1.GPUReservation{"whole cards": cardsAssignment(2), "a size, packed": &sized}
	for name, ga := range forms {
		for _, attribute := range []string{"productName", "example.org/product"} {
			for _, nodes := range [][]string{nil, {"a"}} {
				t.Run(fmt.Sprintf("%s, %s, nodes %v", name, attribute, nodes), func(t *testing.T) {
					class := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "p"}} // changed: it selects any driver
					mem := resource.MustParse("80Gi")
					r := &GPUReservationReconciler{slots: managedSlots("p", attribute),
						cfg: Config{Packing: PackingLeastRemaining, CardAttribute: "uuid", TypeAttribute: "type"}}
					driver := r.driverOf(class)
					if driver != textDriver {
						t.Fatalf("driver %q, want the pool's own", driver)
					}
					_, whole := ga.Spec.WholeCards()
					want := buildClaim(ga, "p", driver, nil)
					if whole {
						want = buildWholeCardClaim(ga, "p", driver, "type", mem)
					}
					pool := textPool()
					made, _ := r.place(t.Context(), ga, class, pool, want.DeepCopy())
					chooseNodes(made, nodes, pool, mem, driver, "uuid")
					byHand := selectorsOf(made)
					nameCards(made, r.slots.cards["p"].text)

					start := pools.ProductSelector(textDriver, attribute, "A100") + " && "
					for i, text := range selectorsOf(made) {
						if text != start+byHand[i] {
							t.Fatalf("selector %q, want %q and then %q", text, start, byHand[i])
						}
						c := cache.GetOrCompile(text)
						if c.Error != nil {
							t.Fatal(c.Error)
						}
						full := dracel.GetCompiler(dracel.Features{EnableConsumableCapacity: true, EnableListTypeAttributes: true}).CompileCELExpression(text, dracel.Options{})
						if full.MaxCost > resourcev1.CELSelectorExpressionMaxCost {
							t.Errorf("the selector costs %d, more than the API server takes", full.MaxCost)
						}
						for who, tt := range map[string]struct {
							d    dracel.Device
							want bool
						}{
							"its own card":              {device(textDriver, attribute, "A100"), true},
							"another model":             {device(textDriver, attribute, "H100"), false},
							"no product name":           {device(textDriver, attribute, ""), false},
							"the model, another driver": {device("other.example.com", attribute, "A100"), false},
						} {
							if ok, _, err := c.DeviceMatches(t.Context(), tt.d); err != nil || ok != tt.want {
								t.Errorf("%s: matches %t, %v; want %t (%s)", who, ok, err, tt.want, text)
							}
						}
					}
					cards, rest, ok := cardsNamed(made)
					if !ok || cards != r.slots.cards["p"] || !slices.Equal(selectorsOf(rest), byHand) {
						t.Fatalf("read back as %+v, %t, %v", cards, ok, selectorsOf(rest))
					}
					if diff := claimMismatch(rest, want, driver, "uuid"); diff != "" {
						t.Errorf("not recognised: %s", diff)
					}
				})
			}
		}
	}
}

// TestCardsNamedInEveryAlternative: one selector without the cards, or with
// others, and the claim names none.
func TestCardsNamedInEveryAlternative(t *testing.T) {
	ga := queueAssignment("r", "p", 0, v1alpha1.PhasePending, "")
	ga.Spec.Memory = sliceOf("20Gi")
	text := managedSlots("p", "productName").cards["p"].text
	made := func() *resourcev1.ResourceClaim {
		c := buildClaim(&ga, "p", textDriver, &cardPreference{Attribute: "uuid", Value: "GPU-A", Position: &positionPreference{Attribute: "position", Value: "0"}})
		nameCards(c, text)
		return c
	}
	if _, _, ok := cardsNamed(made()); !ok {
		t.Fatal("the claim as it is made names no cards")
	}
	for i := range 3 {
		for name, spoil := range map[string]func(s string) string{
			"none":            func(s string) string { return strings.TrimPrefix(s, text+" && ") },
			"another model":   func(s string) string { return strings.Replace(s, "A100", "H100", 1) },
			"or":              func(s string) string { return strings.Replace(s, text+" && ", text+" || ", 1) },
			"another driver":  func(s string) string { return strings.Replace(s, textDriver, "other.example.com", 1) },
			"an escaped name": func(s string) string { return strings.Replace(s, "A100", `A\x31\x30\x30`, 1) },
		} {
			c := made()
			sel := c.Spec.Devices.Requests[0].FirstAvailable[i].Selectors[0].CEL
			sel.Expression = spoil(sel.Expression)
			if cards, _, ok := cardsNamed(c); ok {
				t.Errorf("alternative %d with %s: read as %+v", i, name, cards)
			}
		}
	}
	for name, c := range map[string]*resourcev1.ResourceClaim{"no request": {}, "a claim of a pool made by hand": buildClaim(&ga, "p", textDriver, nil)} {
		if _, _, ok := cardsNamed(c); ok {
			t.Errorf("%s names cards", name)
		}
	}
}

// TestManagedClaimLeavesRoom: the names of the cards are not counted by
// exclusionTooLarge either (TestExclusionLeavesRoomForTheType): the longest
// ones still fit before the 10 KiB of the API server.
func TestManagedClaimLeavesRoom(t *testing.T) {
	domain, name := strings.Repeat("d", 253), strings.Repeat("n", 32)
	cfg := Config{ManagedPools: []string{"p"}, ProductAttribute: domain + "/" + name,
		PoolCards: map[string]PoolCards{"p": {Driver: strings.Repeat("d", 63), Model: strings.Repeat("m", 64)}}}
	mem := resource.MustParse("80Gi")
	more := len(cfg.namedCards()["p"].text) + len(" && ") + len(claimText(domain, domain+"/"+name, mem, true)) - len(claimText(domain, "", mem, false))
	if most := maxSelectorBytes + more; most > 10<<10 {
		t.Errorf("a text may have %d bytes, more than the API server takes", most)
	}
}

// TestManagedClaimWithItsCard: a claim that has its card is handed over
// whatever became of its pool, or a pod could use the card without a bill and
// without an end; nothing of the pool is asked for it. The same claim without a
// card waits, with the reason, or is made again when a setting changed.
func TestManagedClaimWithItsCard(t *testing.T) {
	spoilt := func(change func(*Config)) func(*nodesWorld) {
		return func(n *nodesWorld) {
			cfg := slotConfig
			change(&cfg)
			n.slots.cards = cfg.namedCards()
		}
	}
	noClass := func(n *nodesWorld) {
		n.drop(&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}})
	}
	for _, tt := range []struct {
		name   string
		change func(*nodesWorld)
		again  bool   // without a card: made again
		told   string // without a card: waits, with this
	}{
		{name: "nothing changed", change: func(*nodesWorld) {}},
		{name: "the class is absent", change: noClass, told: poolPreparingText},
		{name: "the class is absent and the pool is prepared", change: func(n *nodesWorld) {
			noClass(n)
			c := n.class()
			refuse(c, poolReasonPreparing)
			n.put(c)
		}, told: poolPreparingText},
		{name: "the class is absent and the pool is closed", change: func(n *nodesWorld) {
			noClass(n)
			c := n.class()
			refuse(c, "DriverChanged")
			n.put(c)
		}, told: poolReviewText},
		{name: "the class selects another driver", change: func(n *nodesWorld) {
			n.put(&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}, Spec: resourcev1.DeviceClassSpec{
				Selectors: celSelectors(`device.driver == "other.example.com"`)}})
		}},
		{name: "the product attribute changed", change: spoilt(func(c *Config) { c.ProductAttribute = "example.org/product" }), again: true},
		{name: "the driver was noted anew", change: spoilt(func(c *Config) {
			c.PoolCards = map[string]PoolCards{slotModelPool: {Driver: "other.example.com", Model: "m"}}
		}), again: true},
		{name: "the cards are not known any more", change: spoilt(func(c *Config) { c.PoolCards = nil })},
	} {
		for _, card := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, card %t", tt.name, card), func(t *testing.T) {
				n := newNodesWorld(t, acceptedClass(slotModelPool, 1))
				n.cfg = slotConfig
				n.cfg.CardAttribute, n.cfg.TypeAttribute = "uuid", "type"
				if card {
					n.claim.Status.Allocation = &resourcev1.AllocationResult{}
				}
				n.put(n.claim, &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}})
				setCondition(n.ga, v1alpha1.ConditionReserved, metav1.ConditionFalse, v1alpha1.ReasonWaitingForAllocation, "x")
				tt.change(n)
				n.cached(t)
				ok, look, err := n.verifyClaim(t.Context(), n.ga, n.claim)
				if err != nil {
					t.Fatal(err)
				}
				told := ""
				if c := meta.FindStatusCondition(n.ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil && !tt.again {
					told = c.Message
				}
				gone, right := n.stored(t) == nil, card || !tt.again && tt.told == ""
				if ok != right || gone != (!card && tt.again) || n.ga.Status.Phase == v1alpha1.PhaseFailed {
					t.Errorf("handed over %t, made again %t, phase %s (%s)", ok, gone, n.ga.Status.Phase, told)
				}
				if !card && tt.told != "" && (told != tt.told || look == 0) {
					t.Errorf("told %q, looked at again in %s; want %q", told, look, tt.told)
				}
			})
		}
	}
	// A claim that names no cards is not one this controller makes here.
	n := newNodesWorld(t, acceptedClass(slotModelPool, 1))
	n.cfg = slotConfig
	c := buildClaim(n.ga, slotModelPool, slotModelPool, nil)
	c.OwnerReferences, c.UID, c.Status.Allocation = n.claim.OwnerReferences, n.claim.UID, &resourcev1.AllocationResult{}
	n.put(c)
	n.cached(t)
	if ok, _, err := n.verifyClaim(t.Context(), n.ga, n.claim); ok || err != nil || n.ga.Status.Phase != v1alpha1.PhaseFailed {
		t.Errorf("a claim that names no cards: right %t, %v, phase %s", ok, err, n.ga.Status.Phase)
	}
}

// TestReservedWithoutItsClass: with its card and no DeviceClass, the
// reservation is reserved all the same; the card only keeps the name it had.
func TestReservedWithoutItsClass(t *testing.T) {
	for name, before := range map[string]string{"the first time": "", "again": "m #1"} {
		t.Run(name, func(t *testing.T) {
			n := newNodesWorld(t, acceptedClass(slotModelPool, 1))
			n.cfg = slotConfig
			n.claim.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
				Results: []resourcev1.DeviceRequestAllocationResult{{Request: RequestName, Driver: slotModelPool, Pool: "a", Device: "gpu-0"}}}}
			n.put(n.claim)
			n.cached(t)
			if err := n.live.Get(t.Context(), client.ObjectKeyFromObject(n.ga), n.ga); err != nil { // reserve refuses an old copy
				t.Fatal(err)
			}
			if before != "" {
				n.ga.Status.Device, n.ga.Status.ReadableDevice = "gpu-0", before
			}
			n.slotProcess.client = patchedStatus{n.slotProcess.client}
			if ok, _, err := n.verifyClaim(t.Context(), n.ga, n.claim); !ok || err != nil {
				t.Fatalf("not handed over: %v", err)
			}
			if _, err := n.reserve(t.Context(), n.ga, n.claim); err != nil {
				t.Fatal(err)
			}
			if st := n.ga.Status; st.Phase != v1alpha1.PhaseReserved || st.Device != "gpu-0" || st.ReadableDevice != before || !isReserved(n.ga) {
				t.Errorf("phase %s, device %q named %q", st.Phase, st.Device, st.ReadableDevice)
			}
		})
	}
}

// TestNoClaimWithoutItsCards: a managed pool whose cards the operator has not
// written yet gives no claim, also when everything else is right, and what a
// repaired pool says is that it is prepared, not that somebody must check it.
func TestNoClaimWithoutItsCards(t *testing.T) {
	bare := newNodesWorld(t, acceptedClass(slotModelPool, 1))
	bare.slots.cards = nil
	turn, _, err := bare.enter(t.Context(), bare.ga)
	if err == nil {
		turn.done()
	}
	wantWait(t, "a request in a pool without its cards", err)
	if err.Error() != poolPreparingText {
		t.Errorf("told %q", err)
	}
	for _, reason := range []string{poolReasonPreparing, poolReasonClassChanged} {
		class := acceptedClass(slotModelPool, 1)
		refuse(class, reason)
		if err := newNodesWorld(t, class).slots.checkInForce(t.Context(), class); err == nil || err.Error() != poolPreparingText {
			t.Errorf("%s: told %v", reason, err)
		}
	}
}

// absentReader is a sizesReader without the DeviceClass.
type absentReader struct{ *sizesReader }

func (r absentReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*resourcev1.DeviceClass); ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "deviceclasses"}, key.Name)
	}
	return r.sizesReader.Get(ctx, key, obj, opts...)
}

// TestFiguresWithoutTheClass: while the operator makes the DeviceClass of a
// managed pool again, the pool keeps its figures, or a renewal of whole cards
// would be held and a size that does not exist let in. A pool being removed,
// and one made by hand, lose them as before.
func TestFiguresWithoutTheClass(t *testing.T) {
	const pool = "p.example.com"
	deleted := acceptedClass(pool, 1)
	deleted.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	for _, tt := range []struct {
		name    string
		managed bool
		class   *v1alpha1.GPUPoolClass
		err     error
		kept    bool
	}{
		{name: "managed", managed: true, class: acceptedClass(pool, 1), kept: true},
		{name: "being removed", managed: true, class: deleted},
		{name: "removed", managed: true},
		{name: "made by hand", class: acceptedClass(pool, 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Pools: []string{pool}}
			if tt.managed {
				cfg.ManagedPools = cfg.Pools
			}
			p := NewSizesPublisher(nil, nil, cfg)
			p.reader, p.nodeReader = absentReader{&sizesReader{class: tt.class, classErr: tt.err}}, &nodeMetaList{}
			invs, _, err := p.inventories(t.Context(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if inv, listed := invs[pool]; inv != nil || !listed || p.preparing[pool] != tt.kept {
				t.Fatalf("inventory %v, being prepared %t; want none, %t", inv, p.preparing[pool], tt.kept)
			}
		})
	}
	p := NewSizesPublisher(nil, nil, Config{Pools: []string{pool}, ManagedPools: []string{pool}})
	p.reader, p.nodeReader = absentReader{&sizesReader{classErr: errNoAnswer}}, &nodeMetaList{}
	if _, _, err := p.inventories(t.Context(), nil, nil); err == nil {
		t.Error("a class that cannot be read: the figures would be cleared")
	}

	mem := resource.MustParse("80Gi")
	stored := v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}, Status: v1alpha1.GPUPoolStatus{Model: "A100", Cards: 2, CardMemory: &mem, Sizes: []resource.Quantity{mem}}}
	st := protectedStatus(&stored, nil)
	condition(t, st, v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionFalse, v1alpha1.PoolReasonDeviceClassPreparing)
	if st.Cards != 2 || st.CardMemory == nil || len(st.Sizes) != 1 {
		t.Errorf("figures not kept: %+v", st)
	}
	condition(t, protectedStatus(&stored, &inventory.Pool{Name: pool}), v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionTrue, v1alpha1.PoolReasonDeviceClassFound)
	condition(t, listedStatus(&stored, nil), v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionFalse, v1alpha1.PoolReasonDeviceClassNotFound)
}

// placingWorld is a controller process with one admitted request of 20Gi, no
// claim, and two free cards of 20Gi: everything a claim needs is there.
func placingWorld(t *testing.T) *nodesWorld {
	t.Helper()
	n := newNodesWorld(t, acceptedClass(slotModelPool, 1))
	n.drop(n.claim)
	n.cfg = slotConfig
	n.cfg.CardAttribute, n.cfg.TypeAttribute = "parentUUID", "type"
	n.put(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{teams.DefaultTeamKey: "t", teams.DefaultLevelKey: teams.DefaultLevels()[0]}}})
	n.put(&resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: slotModelPool}, Spec: resourcev1.DeviceClassSpec{Selectors: celSelectors(`device.driver == "` + slotModelPool + `"`)}},
		openSettings(slotModelPool),
		&v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: "t"}, Spec: v1alpha1.GPUTeamSpec{Team: "t", Enabled: true,
			Pools: []v1alpha1.TeamPool{{Pool: slotModelPool, Access: v1alpha1.PoolAccessOn}}}})
	for _, node := range []string{"a", "b"} {
		text := func(v string) resourcev1.DeviceAttribute { return resourcev1.DeviceAttribute{StringValue: ptr.To(v)} }
		s := testSlice(slotModelPool, node, resourcev1.Device{Name: "gpu-0",
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"product": text("m"), "type": text("gpu"), "parentUUID": text("GPU-" + node)},
			Capacity:   map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("20Gi")}}})
		s.Spec.AllNodes, s.Spec.NodeName = nil, ptr.To(node)
		n.put(s)
	}
	n.ga.Status.Team, n.ga.Status.ClaimName = "t", ClaimName(n.ga.Name)
	n.ga.Status.Conditions = nil
	n.copy.catchUp(n.slotWorld.memCluster)
	return n
}

// place asks for the claim of the request, as a reconcile does.
func (n *nodesWorld) place(t *testing.T, on bool) *resourcev1.ResourceClaim {
	t.Helper()
	if err := n.ask(t, on); err != nil {
		t.Fatal(err)
	}
	n.claim = &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: n.ga.Namespace, Name: ClaimName(n.ga.Name)}}
	return n.stored(t)
}

func (n *nodesWorld) ask(t *testing.T, on bool) error {
	t.Helper()
	for _, f := range []*freshCopy{n.fresh, n.state.fresh} {
		if f != nil {
			f.looked = time.Time{}
		}
	}
	var ns corev1.Namespace
	if err := n.Get(t.Context(), client.ObjectKey{Name: n.ga.Namespace}, &ns); err != nil {
		t.Fatal(err)
	}
	team := teamAccessState{status: metav1.ConditionTrue, current: "t"}
	rules := n.poolRules(t.Context(), n.ga, &ns, team)
	var err error
	if rules.gate, err = n.poolGate(t.Context(), n.client, n.ga, ""); err != nil {
		t.Fatal(err)
	}
	on = on && rules.gate.closed == ""
	_, _, _, err = n.ensureClaim(t.Context(), n.ga, false, team, on, v1alpha1.PoolModeSliced, nil, &rules)
	return err
}

// TestManagedClaimAfterAStop: a controller is stopped just after it wrote the
// slot. Another one waits the whole time, frees the slot and takes it for a
// request of its own. The first one goes on then, and sends nothing: its claim
// would come beside the one the slot stands for.
func TestManagedClaimAfterAStop(t *testing.T) {
	n := placingWorld(t)
	w, b := n.slotWorld, n.slotWorld.start("b")
	next := w.request(1)
	n.copy.catchUp(w.memCluster)
	b.copy.catchUp(w.memCluster)
	turn, _, err := n.enter(t.Context(), n.ga) // its name in the class, so the next write is the slot
	if err != nil {
		t.Fatal(err)
	}
	turn.done()
	w.patch = func(do func() error) error {
		if err := do(); err != nil {
			return err
		}
		_, _, err := b.enter(t.Context(), next)
		wantWait(t, "the slot of the stopped controller", err)
		w.advance(slotSettle, func() {})
		b.take(t, next)
		return nil // and the first one goes on
	}
	if err := n.ask(t, true); !errors.Is(err, errClaimTooLate) {
		t.Errorf("the controller that was stopped: %v, want %v", err, errClaimTooLate)
	}
	if w.claims() != 0 || w.slot() != next.Name {
		t.Errorf("%d claims, the slot held by %q; want none, and %s", w.claims(), w.slot(), next.Name)
	}
}

// TestManagedClaimMade: the claim a request gets names the cards of its pool,
// and that of a pool made by hand does not.
func TestManagedClaimMade(t *testing.T) {
	n := placingWorld(t)
	c := n.place(t, true)
	if c == nil {
		t.Fatalf("no claim: %+v", n.ga.Status.Conditions)
	}
	if cards, _, ok := cardsNamed(c); !ok || cards != n.slots.cards[slotModelPool] {
		t.Errorf("the claim names %+v, %t: %v", cards, ok, selectorsOf(c))
	}
	hand := placingWorld(t)
	hand.slots, hand.cfg.ManagedPools, hand.cfg.Packing = nil, nil, PackingNone
	if c = hand.place(t, true); c == nil || !slices.Equal(selectorsOf(c), []string{CELSelector(slotModelPool, *hand.ga.Spec.Memory)}) {
		t.Errorf("a pool made by hand: %v, %+v", c, hand.ga.Status.Conditions)
	}
}

// absentPools also lists the settings, and keeps the status written.
type absentPools struct {
	absentReader
	stored v1alpha1.GPUPool
}

func (r absentPools) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if l, ok := list.(*v1alpha1.GPUPoolList); ok {
		l.Items = []v1alpha1.GPUPool{*r.stored.DeepCopy()}
		return nil
	}
	return r.absentReader.List(ctx, list, opts...)
}

type keptStatus struct {
	client.SubResourceWriter
	got *v1alpha1.GPUPoolStatus
}

// statusOnly is a client that writes nothing but the status.
type statusOnly struct {
	client.Client
	w *keptStatus
}

func (s statusOnly) Status() client.SubResourceWriter { return s.w }

func (k *keptStatus) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	k.got = &obj.(*v1alpha1.GPUPool).Status
	return nil
}

// TestPublishedWithoutTheClass: a whole pass over a pool whose DeviceClass is
// absent writes the reason and keeps the figures; one of a pool made by hand
// clears them.
func TestPublishedWithoutTheClass(t *testing.T) {
	const pool = "p.example.com"
	mem := resource.MustParse("80Gi")
	for _, managed := range []bool{true, false} {
		t.Run(fmt.Sprintf("managed %t", managed), func(t *testing.T) {
			cfg := Config{Pools: []string{pool}}
			if managed {
				cfg.ManagedPools = cfg.Pools
			}
			w := &keptStatus{}
			p := NewSizesPublisher(nil, nil, cfg)
			p.armGrace = func(time.Duration, func()) func() { return func() {} }
			p.reader, p.nodeReader, p.writer = absentPools{absentReader{&sizesReader{class: acceptedClass(pool, 1)}},
				v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}, Status: v1alpha1.GPUPoolStatus{Model: "A100", Cards: 2, CardMemory: &mem, Sizes: []resource.Quantity{mem}}}},
				&nodeMetaList{}, statusOnly{w: w}
			if err := p.publish(t.Context()); err != nil {
				t.Fatal(err)
			}
			if w.got == nil || (w.got.Cards == 2 && w.got.CardMemory != nil && len(w.got.Sizes) == 1) != managed {
				t.Fatalf("status %+v; want the figures kept: %t", w.got, managed)
			}
			want := map[bool]string{true: v1alpha1.PoolReasonDeviceClassPreparing, false: v1alpha1.PoolReasonDeviceClassNotFound}[managed]
			condition(t, *w.got, v1alpha1.PoolConditionDeviceClassFound, metav1.ConditionFalse, want)
		})
	}
}
