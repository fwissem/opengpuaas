//go:build e2e

package e2e

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The simulated driver's second pool (hack/sim-driver/deploy/base): one card
// with two 40Gi partitions and the full 80Gi device, which share the card's
// counters. Its DeviceClass selects the driver of the same name.
const (
	secondPoolDriver = secondPool
	// reasonNoCapacity is the controller's reason.
	reasonNoCapacity = v1alpha1.ReasonNoCapacity
)

// poolBAssignment asks for memory on the second pool.
func poolBAssignment(ns, name, memory string) *v1alpha1.GPUReservation {
	ga := newAssignment(ns, name)
	ga.Spec.Pool = secondPool
	ga.Spec.Memory = sliceOf(memory)
	return ga
}

func reservedReason(g *v1alpha1.GPUReservation) (string, string) {
	c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
	if c == nil {
		return "", ""
	}
	return c.Reason, c.Message
}

// poolBAllocations returns the devices of the second pool's driver held by
// the portal's claims, as "namespace/claim=device".
func poolBAllocations(ctx context.Context) ([]string, error) {
	var claims resourcev1.ResourceClaimList
	if err := k8sClient.List(ctx, &claims, client.MatchingLabels{"app.kubernetes.io/part-of": "opengpuaas"}); err != nil {
		return nil, err
	}
	var held []string
	for _, c := range claims.Items {
		if c.Status.Allocation == nil {
			continue
		}
		for _, r := range c.Status.Allocation.Devices.Results {
			if r.Driver == secondPoolDriver {
				held = append(held, c.Namespace+"/"+c.Name+"="+r.Device)
			}
		}
	}
	slices.Sort(held)
	return held, nil
}

// waitPoolBFree waits until no claim of the portal holds a device of the
// second pool, for instance one an earlier test is still releasing.
func waitPoolBFree(t *testing.T) {
	t.Helper()
	poll(t, 3*time.Minute, "no device of "+secondPool+" allocated", func(ctx context.Context) (bool, string) {
		held, err := poolBAllocations(ctx)
		if err != nil {
			return false, err.Error()
		}
		return len(held) == 0, strings.Join(held, ", ")
	})
}

func waitReserved(t *testing.T, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	t.Helper()
	return waitForAssignment(t, ga, 3*time.Minute, "phase Reserved", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
}

func waitNoCapacity(t *testing.T, ga *v1alpha1.GPUReservation) string {
	t.Helper()
	got := waitForAssignment(t, ga, time.Minute, "phase Pending, reason NoCapacity", func(g *v1alpha1.GPUReservation) bool {
		reason, _ := reservedReason(g)
		return g.Status.Phase == v1alpha1.PhasePending && reason == reasonNoCapacity
	})
	_, msg := reservedReason(got)
	return msg
}

// assertNoClaim checks that the assignment's claim was not created.
func assertNoClaim(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var cur v1alpha1.GPUReservation
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &cur); err != nil {
		t.Fatalf("get assignment: %v", err)
	}
	if cur.Status.ClaimName == "" {
		return
	}
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ga.Namespace, Name: cur.Status.ClaimName}, &resourcev1.ResourceClaim{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("claim %s: got %v, want not found", cur.Status.ClaimName, err)
	}
}

// poolPolicy is the policy that refuses a size a pool does not offer and any
// request on a pool switched off, reading the pool's GPUPool.
const poolPolicy = "gpureservation-pool-policy"

// waitPublishedSizes waits until the controller has published the sizes of
// every pool it offers in the status of the pool's GPUPool, and returns them
// by pool, comma-separated.
func waitPublishedSizes(t *testing.T) map[string]string {
	t.Helper()
	pools := deployedPools(t)
	var published map[string]string
	poll(t, 2*time.Minute, "sizes of every pool published in its GPUPool", func(ctx context.Context) (bool, string) {
		published = map[string]string{}
		var missing []string
		for _, p := range pools {
			var gp v1alpha1.GPUPool
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: p}, &gp); err != nil || len(gp.Status.Sizes) == 0 {
				missing = append(missing, p)
				continue
			}
			var sizes []string
			for _, s := range gp.Status.Sizes {
				sizes = append(sizes, s.String())
			}
			published[p] = strings.Join(sizes, ",")
		}
		return len(missing) == 0, fmt.Sprintf("published %v, missing %v", published, missing)
	})
	return published
}

// wantSizeDenial checks that err is the policy refusing with want.
func wantSizeDenial(t *testing.T, err error, policy, want string) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("admitted, want denied by %s with %q", policy, want)
	case !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+policy+"'") ||
		!strings.HasSuffix(err.Error(), want):
		t.Errorf("got %v, want the %s denial %q", err, policy, want)
	default:
		t.Logf("denied: %v", err)
	}
}

// setPoolSpec merge-patches the spec of the pool's GPUPool as the kubeconfig
// user (a cluster administrator) does with oc, and restores the fields it
// changed when the test ends.
func setPoolSpec(t *testing.T, pool string, spec map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var gp v1alpha1.GPUPool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool}, &gp); err != nil {
		t.Fatalf("get GPUPool %s: %v", pool, err)
	}
	restore := map[string]any{}
	for k := range spec {
		switch k {
		case "enabled":
			restore[k] = gp.Spec.Enabled
		case "displayName":
			restore[k] = gp.Spec.DisplayName
			if gp.Spec.DisplayName == "" {
				restore[k] = nil
			}
		case "default":
			restore[k] = gp.Spec.Default
		case "mode":
			restore[k] = string(cmp.Or(gp.Spec.Mode, v1alpha1.PoolModeSliced))
		case "teamQuota":
			restore[k] = nil
			if gp.Spec.TeamQuota != nil {
				restore[k] = gp.Spec.TeamQuota.String()
			}
		case "wholeCardOnlyCards":
			restore[k] = nil
			if len(gp.Spec.WholeCardOnlyCards) > 0 {
				restore[k] = gp.Spec.WholeCardOnlyCards
			}
		case "level":
			restore[k] = nil
			if gp.Spec.Level != "" {
				restore[k] = gp.Spec.Level
			}
		default:
			t.Fatalf("setPoolSpec: no restore for spec.%s", k)
		}
	}
	patch := func(ctx context.Context, spec map[string]any) error {
		body, err := json.Marshal(map[string]any{"spec": spec})
		if err != nil {
			return err
		}
		return k8sClient.Patch(ctx, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}}, client.RawPatch(types.MergePatchType, body))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := patch(ctx, restore); err != nil {
			t.Errorf("restore the spec of GPUPool %s: %v", pool, err)
		}
	})
	if err := patch(ctx, spec); err != nil {
		t.Fatalf("patch the spec of GPUPool %s: %v", pool, err)
	}
}

// TestUnknownSizeRejectedAtApply checks that a size the second pool does not
// offer is refused at admission, so that oc apply itself fails, with the
// sizes the driver publishes and the nearest larger size. The controller
// publishes the sizes in the status of the pool's GPUPool first.
func TestUnknownSizeRejectedAtApply(t *testing.T) {
	requireAssignmentAPI(t)
	published := waitPublishedSizes(t)
	if got, want := published[secondPool], "40Gi,80Gi"; got != want {
		t.Fatalf("published sizes of %s = %q, want %q (the simulated driver's second pool)", secondPool, got, want)
	}
	ns := newTestNamespace(t, "size-apply")
	joinTeam(t, ns)

	tests := []struct {
		memory      string
		wantNearest string // "" when no larger size exists
	}{
		{"30Gi", "40Gi"},
		{"120Gi", ""},
	}
	for _, tt := range tests {
		t.Run(tt.memory, func(t *testing.T) {
			ga := poolBAssignment(ns, "e2e-apply-"+strings.ToLower(tt.memory), tt.memory)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err := k8sClient.Create(ctx, ga)
			if err == nil {
				t.Cleanup(func() { deleteAssignment(t, ga) })
			}
			want := fmt.Sprintf("pool %s does not offer %s; sizes: 40Gi, 80Gi", secondPool, tt.memory)
			if tt.wantNearest != "" {
				want += " (nearest larger: " + tt.wantNearest + ")"
			}
			wantSizeDenial(t, err, poolPolicy, want)
		})
	}
}

// TestPoolDisabled switches the second pool off as an administrator does
// (oc patch gpupool ... enabled: false): a new request is refused at
// admission naming the pool, an assignment already reserved keeps its device
// with PoolEnabled=False, and its renewal is refused. Switched on again, a
// request is admitted. The cleanup switches the pool on whatever happens.
func TestPoolDisabled(t *testing.T) {
	requireAssignmentAPI(t)
	waitPublishedSizes(t)
	waitPoolBFree(t)
	ns := newTestNamespace(t, "pool-off")
	joinTeam(t, ns)

	held := poolBAssignment(ns, "e2e-pool-off-held", "40Gi")
	createAssignment(t, held)
	reserved := waitReserved(t, held)

	setPoolSpec(t, secondPool, map[string]any{"enabled": false})
	off := fmt.Sprintf("pool %s is switched off by an administrator", secondPool)
	probe := poolBAssignment(ns, "e2e-pool-off-new", "40Gi")
	poll(t, time.Minute, "a new request on "+secondPool+" refused", func(ctx context.Context) (bool, string) {
		err := k8sClient.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		return err != nil && strings.HasSuffix(err.Error(), off), fmt.Sprint(err)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wantSizeDenial(t, k8sClient.Create(ctx, probe.DeepCopy()), poolPolicy, off)

	got := waitForAssignment(t, held, time.Minute, "PoolEnabled=False", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionPoolEnabled)
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1alpha1.ReasonPoolDisabled
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != reserved.Status.Device {
		t.Errorf("after the pool was switched off: phase %s device %s, want Reserved on %s", got.Status.Phase, got.Status.Device, reserved.Status.Device)
	}

	longer := held.DeepCopy()
	longer.Spec.Duration = &metav1.Duration{Duration: 2 * time.Hour}
	wantSizeDenial(t, k8sClient.Patch(opContext(t), longer, client.MergeFrom(held)), poolPolicy, off)

	setPoolSpec(t, secondPool, map[string]any{"enabled": true})
	poll(t, time.Minute, "a request on "+secondPool+" admitted again", func(ctx context.Context) (bool, string) {
		err := k8sClient.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		return err == nil, fmt.Sprint(err)
	})
	waitForAssignment(t, held, time.Minute, "PoolEnabled=True", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionPoolEnabled)
		return c != nil && c.Status == metav1.ConditionTrue
	})
}

// TestUnknownSizeRejected checks that a size the second pool does not offer
// never reaches the controller: admission refuses it and nothing is stored,
// while the same size as one offered, written otherwise (40960Mi for 40Gi),
// is admitted. The controller's own refusal (phase Failed, reason
// UnknownSize), the second line of defence for sizes not yet published, can
// be reached only by bypassing admission; the envtest suite covers it
// (TestAssignmentUnknownSize, TestPoolPolicyUnpublishedSizes).
func TestUnknownSizeRejected(t *testing.T) {
	requireAssignmentAPI(t)
	waitPublishedSizes(t)
	ns := newTestNamespace(t, "size-unknown")
	joinTeam(t, ns)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ga := poolBAssignment(ns, "e2e-size-10gi", "10Gi")
	err := k8sClient.Create(ctx, ga)
	if err == nil {
		t.Cleanup(func() { deleteAssignment(t, ga) })
	}
	wantSizeDenial(t, err, poolPolicy, fmt.Sprintf("pool %s does not offer 10Gi; sizes: 40Gi, 80Gi (nearest larger: 40Gi)", secondPool))
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{}); !apierrors.IsNotFound(err) {
		t.Errorf("get the refused assignment: got %v, want not found", err)
	}

	// A dry run: admitted without taking a device.
	same := poolBAssignment(ns, "e2e-size-40960mi", "40960Mi")
	if err := k8sClient.Create(ctx, same, client.DryRunAll); err != nil {
		t.Errorf("40960Mi (40Gi) on %s: %v, want admitted", secondPool, err)
	}
}

// TestNoCapacityThenRelease fills the second pool's two 40Gi partitions, then
// checks that a third 40Gi assignment waits with NoCapacity and is reserved
// once one of the first two is deleted. The assignments are created one at a
// time: claims not yet allocated are not counted, so three created at once
// would all get a claim.
func TestNoCapacityThenRelease(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	ns := newTestNamespace(t, "size-nocap")
	joinTeam(t, ns)

	first := poolBAssignment(ns, "e2e-40-a", "40Gi")
	createAssignment(t, first)
	waitReserved(t, first)
	second := poolBAssignment(ns, "e2e-40-b", "40Gi")
	createAssignment(t, second)
	waitReserved(t, second)

	third := poolBAssignment(ns, "e2e-40-c", "40Gi")
	createAssignment(t, third)
	msg := waitNoCapacity(t, third)
	if !strings.Contains(msg, "2 of 2 in use") {
		t.Errorf("NoCapacity message %q does not say 2 of 2 in use", msg)
	}
	assertNoClaim(t, third)

	deleteAssignment(t, first)
	got := waitReserved(t, third)
	t.Logf("after the release: %s reserved on device %s", third.Name, got.Status.Device)
}

// TestCountersBlockPartitions reserves the second pool's full 80Gi device,
// then checks that a 40Gi assignment waits with NoCapacity although no 40Gi
// device is allocated (the counters of the card are used up), and is
// reserved once the 80Gi assignment is released.
func TestCountersBlockPartitions(t *testing.T) {
	requireAssignmentAPI(t)
	waitPoolBFree(t)
	ns := newTestNamespace(t, "size-counters")
	joinTeam(t, ns)

	full := poolBAssignment(ns, "e2e-80", "80Gi")
	createAssignment(t, full)
	reservedFull := waitReserved(t, full)

	part := poolBAssignment(ns, "e2e-40", "40Gi")
	createAssignment(t, part)
	msg := waitNoCapacity(t, part)
	t.Logf("40Gi while the full device is reserved: %s", msg)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	held, err := poolBAllocations(ctx)
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	want := []string{ns + "/" + reservedFull.Status.ClaimName + "=" + reservedFull.Status.Device}
	if !slices.Equal(held, want) {
		t.Errorf("allocated devices of %s = %v, want only the full device %v", secondPool, held, want)
	}

	deleteAssignment(t, full)
	got := waitReserved(t, part)
	t.Logf("after the release: %s reserved on device %s", part.Name, got.Status.Device)
}
