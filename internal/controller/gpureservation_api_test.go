package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func newAssignment(name string) *v1alpha1.GPUReservation {
	return &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1alpha1.GPUReservationSpec{
			Pool:     testDeviceClass,
			Memory:   sliceOf("20Gi"),
			Duration: &metav1.Duration{Duration: 72 * time.Hour},
		},
	}
}

// updateAssignment applies mutate to the latest version of ga and updates it,
// retrying on conflicts with the controller's own writes.
func updateAssignment(ctx context.Context, ga *v1alpha1.GPUReservation, mutate func(*v1alpha1.GPUReservation)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), ga); err != nil {
			return err
		}
		mutate(ga)
		return k8sClient.Update(ctx, ga)
	})
}

// The assignments of these tests live in the default namespace, which is not
// opted in: the controller marks them Failed and creates nothing.

func TestGPUReservationCreateAndRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("valid")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	var got v1alpha1.GPUReservation
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if want := resource.MustParse("20Gi"); got.Spec.Memory.Cmp(want) != 0 {
		t.Errorf("memory = %s, want 20Gi", got.Spec.Memory.String())
	}
	if got.Spec.Duration.Duration != 72*time.Hour {
		t.Errorf("duration = %s, want 72h", got.Spec.Duration.Duration)
	}
}

func TestGPUReservationRejectsMissingMemory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUReservation",
		"metadata":   map[string]any{"name": "no-memory", "namespace": "default"},
		"spec":       map[string]any{"duration": "72h"},
	}}
	err := k8sClient.Create(ctx, ga)
	if !apierrors.IsInvalid(err) {
		t.Fatalf("create without memory: got %v, want an invalid error", err)
	}
}

func TestGPUReservationRejectsNonPositiveDuration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("zero-duration")
	ga.Spec.Duration = &metav1.Duration{}
	err := k8sClient.Create(ctx, ga)
	if !apierrors.IsInvalid(err) {
		t.Fatalf("create with zero duration: got %v, want an invalid error", err)
	}
}

// wantInvalid fails unless err is the API server's invalid error carrying msg.
func wantInvalid(t *testing.T, what string, err error, msg string) {
	t.Helper()
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), msg) {
		t.Fatalf("%s: got %v, want an invalid error with %q", what, err, msg)
	}
}

// TestGPUReservationRejectsMissingDuration: duration is optional in the
// schema but required by a rule on the spec, for both kinds.
func TestGPUReservationRejectsMissingDuration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, kind := range []v1alpha1.ReservationKind{v1alpha1.KindTimed, v1alpha1.KindLifetime} {
		ga := newAssignment("no-duration-" + strings.ToLower(string(kind)))
		ga.Spec.Kind, ga.Spec.Duration = kind, nil
		wantInvalid(t, "create of a "+string(kind)+" without duration", k8sClient.Create(ctx, ga), "a reservation needs a duration")
	}
}

// TestGPUReservationKindDefaultsToTimed: a manifest without a kind is Timed,
// an unknown kind is refused, and before a decision the kind may change both
// ways (a Lifetime request, then withdrawn).
func TestGPUReservationKindDefaultsToTimed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("default-kind")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}
	if ga.Spec.Kind != v1alpha1.KindTimed {
		t.Errorf("kind = %q, want Timed", ga.Spec.Kind)
	}
	for _, kind := range []v1alpha1.ReservationKind{v1alpha1.KindLifetime, v1alpha1.KindTimed} {
		if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) { g.Spec.Kind = kind }); err != nil {
			t.Fatalf("change of kind to %s before a decision: %v", kind, err)
		}
	}

	unknown := newAssignment("unknown-kind")
	unknown.Spec.Kind = "Production"
	if err := k8sClient.Create(ctx, unknown); !apierrors.IsInvalid(err) {
		t.Fatalf("create with kind Production: got %v, want an invalid error", err)
	}
}

// TestGPUReservationApprovalOnlyOnLifetime: a Timed reservation carries no
// approval, on create or on update.
func TestGPUReservationApprovalOnlyOnLifetime(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const msg = "only a Lifetime request is approved or refused"
	ga := newAssignment("approved-timed")
	ga.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	wantInvalid(t, "create of an approved Timed", k8sClient.Create(ctx, ga), msg)

	ga = newAssignment("timed-then-approved")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}
	err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	})
	wantInvalid(t, "approval of a Timed", err, msg)
}

// TestGPUReservationApprovalIsFinal: once decided, the approval can be neither
// changed nor removed, and the kind no longer changes.
func TestGPUReservationApprovalIsFinal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("lifetime-decided")
	ga.Spec.Kind = v1alpha1.KindLifetime
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}
	}); err != nil {
		t.Fatalf("approval of a Lifetime request: %v", err)
	}
	const final = "an approval decision is final"
	for _, c := range []struct {
		what   string
		mutate func(*v1alpha1.GPUReservation)
		msg    string
	}{
		{"refusal after approval", func(g *v1alpha1.GPUReservation) {
			g.Spec.Approval = &v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: "no"}
		}, final},
		{"another approver", func(g *v1alpha1.GPUReservation) { g.Spec.Approval.By = "other" }, final},
		{"approval removed", func(g *v1alpha1.GPUReservation) { g.Spec.Approval = nil }, final},
		{"kind changed after the decision", func(g *v1alpha1.GPUReservation) { g.Spec.Kind = v1alpha1.KindTimed },
			"the kind cannot change after an administrator decided"},
	} {
		wantInvalid(t, c.what, updateAssignment(ctx, ga, c.mutate), c.msg)
	}
}

// TestGPUReservationRefusalNeedsReason: a refusal carries a reason, and a
// reason holds no control or bidirectional characters and at most 200.
func TestGPUReservationRefusalNeedsReason(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for i, c := range []struct {
		approval v1alpha1.Approval
		msg      string // empty: accepted
	}{
		{v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin"}, "a refusal needs a reason"},
		{v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: "bad\xe2\x80\xaereason"}, "spec.approval.reason"}, // U+202E
		{v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: "bad\nreason"}, "spec.approval.reason"},
		{v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: strings.Repeat("x", 201)}, "spec.approval.reason"},
		{v1alpha1.Approval{Decision: v1alpha1.DecisionApproved}, "spec.approval.by"},
		{v1alpha1.Approval{Decision: "Maybe", By: "admin"}, "spec.approval.decision"},
		{v1alpha1.Approval{Decision: v1alpha1.DecisionRefused, By: "admin", Reason: "the pool is for the course only"}, ""},
	} {
		ga := newAssignment("lifetime-refused-" + strconv.Itoa(i))
		ga.Spec.Kind = v1alpha1.KindLifetime
		ga.Spec.Approval = c.approval.DeepCopy()
		err := k8sClient.Create(ctx, ga)
		if c.msg == "" {
			if err != nil {
				t.Errorf("create with %+v: %v", c.approval, err)
			}
			continue
		}
		wantInvalid(t, "create with approval "+strconv.Itoa(i), err, c.msg)
	}
}

func TestGPUReservationMemoryIsImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("immutable-memory")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	// The controller writes the assignment concurrently, so update the
	// latest version.
	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Memory = sliceOf("40Gi")
	})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("update of memory: got %v, want an invalid error", err)
	}
}

func TestGPUReservationDurationIsMutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("mutable-duration")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}

	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Duration = &metav1.Duration{Duration: 96 * time.Hour}
	})
	if err != nil {
		t.Fatalf("update of duration: %v", err)
	}

	var got v1alpha1.GPUReservation
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Duration.Duration != 96*time.Hour {
		t.Errorf("duration = %s, want 96h", got.Spec.Duration.Duration)
	}
}

func TestGPUReservationRejectsMissingPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       "GPUReservation",
		"metadata":   map[string]any{"name": "no-pool", "namespace": "default"},
		"spec":       map[string]any{"memory": "20Gi", "duration": "72h"},
	}}
	if err := k8sClient.Create(ctx, ga); !apierrors.IsInvalid(err) {
		t.Fatalf("create without pool: got %v, want an invalid error", err)
	}
}

func TestGPUReservationPoolIsImmutable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ga := newAssignment("immutable-pool")
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create: %v", err)
	}
	err := updateAssignment(ctx, ga, func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Pool = testPoolB
	})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "pool is immutable") {
		t.Fatalf("update of pool: got %v, want the immutability error", err)
	}
}

// memoryNotQuantity is the CRD's refusal of a spec.memory that is not a
// quantity.
const memoryNotQuantity = "memory must be a quantity, for example 40Gi"

// TestGPUReservationRefusesUnparseableMemory (F2): a spec.memory that the
// quantity pattern admits but resource.ParseQuantity refuses would make every
// typed list of GPUReservations undecodable; the CRD refuses it, whoever
// writes it.
func TestGPUReservationRefusesUnparseableMemory(t *testing.T) {
	alice := clientAs(t, aliceIdentity)
	ns := policyNamespace(t, true, nil)
	for _, memory := range []string{"1e1.5", "1e99999999999999999999", strings.Repeat("1", 65)} {
		err := alice.Create(testCtx(t), unstructuredAssignment(ns, "unparseable", testPoolB, memory), client.DryRunAll)
		wantInvalid(t, "spec.memory "+memory, err, memoryNotQuantity)
	}
}

// sliceOf is a spec.memory of the given size.
func sliceOf(size string) *resource.Quantity { return ptr.To(resource.MustParse(size)) }

// wholeCards asks for n whole cards instead of a size.
func wholeCards(n int32) func(*v1alpha1.GPUReservation) {
	return func(ga *v1alpha1.GPUReservation) {
		ga.Spec.Memory = nil
		ga.Spec.Cards = &n
	}
}

// TestGPUReservationCardsRules: the CRD takes memory (a sliced pool) or cards
// (a whole-card pool, 1 to MaxWholeCards), never both; neither is one whole
// card; cards is immutable, and neither field can be added or removed after
// creation.
func TestGPUReservationCardsRules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	both := newAssignment("cards-and-memory")
	two := int32(2)
	both.Spec.Cards = &two
	if err := k8sClient.Create(ctx, both); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "not both") {
		t.Errorf("create with memory and cards: got %v, want the at-most-one error", err)
	}
	for _, n := range []int32{0, v1alpha1.MaxWholeCards + 1} {
		ga := newAssignment(fmt.Sprintf("cards-%d", n))
		wholeCards(n)(ga)
		if err := k8sClient.Create(ctx, ga); !apierrors.IsInvalid(err) {
			t.Errorf("create with cards %d: got %v, want an invalid error", n, err)
		}
	}
	neither := newAssignment("cards-absent")
	neither.Spec.Memory = nil
	if err := k8sClient.Create(ctx, neither); err != nil {
		t.Errorf("create with neither memory nor cards (one whole card): %v", err)
	}

	ga := newAssignment("cards-immutable")
	wholeCards(1)(ga)
	if err := k8sClient.Create(ctx, ga); err != nil {
		t.Fatalf("create with cards 1: %v", err)
	}
	for _, c := range []struct {
		what, want string
		mutate     func(*v1alpha1.GPUReservation)
	}{
		{"cards changed", "cards is immutable", func(g *v1alpha1.GPUReservation) { g.Spec.Cards = &two }},
		{"cards removed", "cannot be added or removed", func(g *v1alpha1.GPUReservation) { g.Spec.Cards = nil }},
		{"memory added", "cannot be added or removed", func(g *v1alpha1.GPUReservation) {
			g.Spec.Cards, g.Spec.Memory = nil, sliceOf("20Gi")
		}},
	} {
		err := updateAssignment(ctx, ga, c.mutate)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an invalid error containing %q", c.what, err, c.want)
		}
	}

	sliced := newAssignment("memory-removed")
	if err := k8sClient.Create(ctx, sliced); err != nil {
		t.Fatalf("create with memory: %v", err)
	}
	err := updateAssignment(ctx, sliced, func(g *v1alpha1.GPUReservation) { g.Spec.Memory = nil })
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "cannot be added or removed") {
		t.Errorf("memory removed: got %v, want the add-or-remove error", err)
	}
}

// TestGPUPoolMode: a GPUPool created without a mode is Sliced; only Sliced
// and WholeCard are accepted, and the mode may change (O9).
func TestGPUPoolMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	name := "gpu-mode-probe.example.com"
	gp := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: new(true), Default: new(false)}}
	if err := adminClient.Create(ctx, gp); err != nil {
		t.Fatalf("create GPUPool: %v", err)
	}
	t.Cleanup(func() { _ = adminClient.Delete(context.Background(), gp) })
	if gp.Spec.Mode != v1alpha1.PoolModeSliced {
		t.Errorf("mode = %q, want the default %q", gp.Spec.Mode, v1alpha1.PoolModeSliced)
	}
	gp.Spec.Mode = "Shared"
	if err := adminClient.Update(ctx, gp); !apierrors.IsInvalid(err) {
		t.Errorf("mode Shared: got %v, want an invalid error", err)
	}
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(gp), gp); err != nil {
		t.Fatalf("get GPUPool: %v", err)
	}
	gp.Spec.Mode = v1alpha1.PoolModeWholeCard
	if err := adminClient.Update(ctx, gp); err != nil {
		t.Errorf("mode WholeCard: %v", err)
	}
}

// TestGPUReservationMemoryAtLeastOneByte (C3-5): the CRD alone refuses a
// memory of zero, below zero or below one byte, whatever the pool publishes;
// a size the pool offers is the pool policy's to judge. The values go on the
// wire as written (raw objects, as oc apply sends them), because a Go client
// canonicalises 1.5Gi to 1536Mi and would never test the decimal forms.
func TestGPUReservationMemoryAtLeastOneByte(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	raw := func(name, memory string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": v1alpha1.GroupVersion.String(),
			"kind":       "GPUReservation",
			"metadata":   map[string]any{"name": name, "namespace": "default"},
			"spec":       map[string]any{"pool": testDeviceClass, "memory": memory, "duration": "72h"},
		}}
	}
	for i, size := range []string{"0", "-10Gi", "10m", "0.5", "-1"} {
		wantInvalid(t, "create with memory "+size, k8sClient.Create(ctx, raw("bad-memory-"+strconv.Itoa(i), size)),
			"memory must be at least one byte")
	}
	for i, size := range []string{"1", "1.5Gi", "20Gi", "1Ei", "2Ei", "7Ei", "1e9"} {
		ga := raw("good-memory-"+strconv.Itoa(i), size)
		if err := k8sClient.Create(ctx, ga); err != nil {
			t.Errorf("create with memory %s: %v", size, err)
			continue
		}
		if err := k8sClient.Delete(ctx, ga); err != nil {
			t.Errorf("delete %s: %v", size, err)
		}
	}
}
