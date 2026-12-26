package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
)

// holdOfOperator stands for the operator's finalizer on a GPUPoolClass.
const holdOfOperator = "opengpuaas.io/pool"

// managedPoolRights are the rights the controller needs for the managed pools
// beside those of its ClusterRole, which has the read of their write protection
// already, and no others: the tests of managed pools run with them.
func managedPoolRights(t *testing.T) {
	t.Helper()
	const name = "envtest-controller-managed-pools"
	for _, obj := range []client.Object{
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpupoolclasses"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpupoolclasses/status"}, Verbs: []string{"patch"}},
		}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: controllerIdentity.UserName}}},
	} {
		if err := adminClient.Create(testCtx(t), obj); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
}

// newManagedClass creates the GPUPoolClass of a pool, held as the operator
// holds an accepted one, and lets it go when the test ends.
func newManagedClass(t *testing.T, pool string) {
	t.Helper()
	managedPoolRights(t)
	poolGuardAsLeft(t)
	class := &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: pool, Finalizers: []string{holdOfOperator}}, Spec: v1alpha1.GPUPoolClassSpec{Model: testModelA, AllNodes: true}}
	if err := adminClient.Create(testCtx(t), class); err != nil {
		t.Fatal(err)
	}
	judgeClass(t, pool)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = client.IgnoreNotFound(adminClient.Delete(ctx, &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: pool}}))
		_ = client.IgnoreNotFound(adminClient.Patch(ctx, &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: pool}},
			client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))))
	})
}

// poolGuardAsLeft puts the policy that guards the GPUPoolClasses, and its
// binding, in the cluster as the operator leaves them, but without an effect:
// here the tests write the classes. The policy itself is tested in
// operatorenvtest.
func poolGuardAsLeft(t *testing.T) {
	t.Helper()
	objs := guardObjects(poolguard.Record{})
	for _, obj := range objs {
		if err := adminClient.Create(testCtx(t), obj); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		if err := adminClient.Get(testCtx(t), client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
	}
	rec := poolguard.Record{Policy: poolguard.Applied(objs[0]), Binding: poolguard.Applied(objs[1]), Settled: true}
	setAnnotation(t, objs[0], poolguard.AnnotationRecord, recordText(rec))
}

func setAnnotation(t *testing.T, obj client.Object, key, value string) {
	t.Helper()
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{key: value}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := adminClient.Patch(testCtx(t), obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
}

// judgeClass accepts the class as it is, as the operator does.
func judgeClass(t *testing.T, pool string) {
	t.Helper()
	class := managedClass(t, pool)
	before := class.DeepCopy()
	accept(class)
	if err := adminClient.Status().Patch(testCtx(t), class, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
}

func managedClass(t *testing.T, pool string) *v1alpha1.GPUPoolClass {
	t.Helper()
	var class v1alpha1.GPUPoolClass
	if err := adminClient.Get(testCtx(t), client.ObjectKey{Name: pool}, &class); err != nil {
		t.Fatal(err)
	}
	return &class
}

func removeManagedClass(t *testing.T, pool string) {
	t.Helper()
	if err := adminClient.Delete(testCtx(t), &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: pool}}); err != nil {
		t.Fatal(err)
	}
}

// slotOf is the reservation that holds the slot of the pool on the API
// server, "" when it is free.
func slotOf(t *testing.T, pool string) types.UID {
	t.Helper()
	if a := managedClass(t, pool).Status.Allocation; a != nil && a.Slot != nil {
		return a.Slot.UID
	}
	return ""
}

// slotFree is a condition for eventually: nobody holds the slot of the pool.
func slotFree(pool string) func(context.Context) (bool, string) {
	return func(ctx context.Context) (bool, string) {
		var class v1alpha1.GPUPoolClass
		if err := adminClient.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
			return false, err.Error()
		}
		a := class.Status.Allocation
		return a == nil || a.Slot == nil, fmt.Sprintf("%+v", a)
	}
}

// slotController is one controller process as far as the slot goes, with the
// controller's own identity and rights.
type slotController struct {
	*poolSlots
	state slotState
	clock time.Time
}

func newSlotController(t *testing.T, pool string) *slotController {
	t.Helper()
	c, err := impersonatingClient(controllerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	sc := &slotController{poolSlots: newPoolSlots(Config{ManagedPools: []string{pool}, PoolCards: map[string]PoolCards{pool: {Driver: "d.example.com", Model: "m"}}}, c, c), clock: time.Now()}
	sc.now = func() time.Time { return sc.clock }
	return sc
}

// enter is poolSlots.enter, tried again while the copy is behind, as the
// controller does, but without the second between two looks: an object of
// another test deleted between the two lists of the first look counts as
// missing until the next look.
func (c *slotController) enter(ctx context.Context, st *slotState, pool string) (*v1alpha1.GPUPoolClass, error) {
	for {
		class, err := c.poolSlots.enter(ctx, st, pool)
		if !errors.Is(err, errCopyBehind) || ctx.Err() != nil {
			return class, err
		}
		time.Sleep(20 * time.Millisecond)
		st.fresh.mu.Lock()
		st.fresh.looked = time.Time{}
		st.fresh.mu.Unlock()
	}
}

// take enters the pool and takes its slot for ga.
func (c *slotController) take(ctx context.Context, pool string, ga *v1alpha1.GPUReservation) (*v1alpha1.GPUPoolClass, error) {
	class, err := c.enter(ctx, &c.state, pool)
	if err != nil {
		return nil, err
	}
	return class, c.takeSlot(ctx, class, ga)
}

// reservationOf creates a reservation that no controller of the suite places:
// its pool is not listed.
func reservationOf(t *testing.T, ns, name, pool string) *v1alpha1.GPUReservation {
	t.Helper()
	return createAssignment(t, ns, name, time.Hour, func(ga *v1alpha1.GPUReservation) { ga.Spec.Pool = pool })
}

// claimOf creates the claim the controller would make for the reservation.
func claimOf(t *testing.T, ga *v1alpha1.GPUReservation) *resourcev1.ResourceClaim {
	t.Helper()
	claim := buildClaim(ga, ga.Spec.Pool, ga.Spec.Pool, nil)
	claim.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ga, v1alpha1.GroupVersion.WithKind("GPUReservation"))}
	if err := k8sClient.Create(testCtx(t), claim); err != nil {
		t.Fatal(err)
	}
	return claim
}

func wantWait(t *testing.T, what string, err error) {
	t.Helper()
	var wait *slotWaitError
	if !errors.As(err, &wait) {
		t.Fatalf("%s: %v, want to wait", what, err)
	}
	if wait.after <= 0 {
		t.Errorf("%s: waits %s, want a time to look again", what, wait.after)
	}
}

func slotPool(t *testing.T) string {
	t.Helper()
	pool := "slot-" + randomSuffix(t) + ".example.com"
	newManagedClass(t, pool)
	return pool
}

// TestPoolSlotTakenBeforeTheClaim: the slot is on the API server before the
// claim is made, with the controller that took it, and free again after.
func TestPoolSlotTakenBeforeTheClaim(t *testing.T) {
	pool, ns, ctx := slotPool(t), newNamespace(t, true), testCtx(t)
	ga := reservationOf(t, ns, "one", pool)
	c := newSlotController(t, pool)
	class, err := c.take(ctx, pool, ga)
	if err != nil {
		t.Fatal(err)
	}
	got := managedClass(t, pool).Status.Allocation
	if got == nil || got.Controller != c.id || got.Slot == nil || got.Slot.UID != ga.UID || got.Slot.Name != ga.Name || got.Slot.Namespace != ns || got.Slot.Since.IsZero() {
		t.Fatalf("allocation %+v, want the slot of %s/%s taken by %s", got, ns, ga.Name, c.id)
	}
	claimOf(t, ga)
	if err := c.leaveSlot(ctx, class, ga); err != nil {
		t.Fatal(err)
	}
	if got := managedClass(t, pool).Status.Allocation; got == nil || got.Controller != c.id || got.Slot != nil {
		t.Errorf("allocation %+v, want the slot free and the controller kept", got)
	}
	// The write of tendSlot after one that failed: it changes nothing, and asks
	// for the same right.
	now := managedClass(t, pool)
	if err := c.write(ctx, now, func(*v1alpha1.PoolAllocation) {}); err != nil {
		t.Errorf("a write without a change: %v", err)
	}
	stranger, err := impersonatingClient(rest.ImpersonationConfig{UserName: "envtest-nobody", Groups: []string{"system:authenticated"}})
	if err != nil {
		t.Fatal(err)
	}
	c.client = stranger
	if err := c.write(ctx, now, func(*v1alpha1.PoolAllocation) {}); !apierrors.IsForbidden(err) {
		t.Errorf("a write without a change and without the right: %v, want it refused", err)
	}
}

// TestPoolSlotAndDelete: a delete that comes first refuses the slot, also one
// that comes between the read and the write; one that comes after leaves the
// slot in place for the operator to see.
func TestPoolSlotAndDelete(t *testing.T) {
	ns := newNamespace(t, true)
	t.Run("before", func(t *testing.T) {
		pool := slotPool(t)
		ga := reservationOf(t, ns, "before", pool)
		c := newSlotController(t, pool)
		removeManagedClass(t, pool)
		if _, err := c.take(testCtx(t), pool, ga); !errors.Is(err, errPoolRemoved) {
			t.Fatalf("%v, want %v", err, errPoolRemoved)
		}
	})
	t.Run("between the read and the write", func(t *testing.T) {
		pool := slotPool(t)
		ga := reservationOf(t, ns, "between", pool)
		c := newSlotController(t, pool)
		class, err := c.enter(testCtx(t), &c.state, pool)
		if err != nil {
			t.Fatal(err)
		}
		removeManagedClass(t, pool)
		wantWait(t, "the slot of a class deleted meanwhile", c.takeSlot(testCtx(t), class, ga))
		if uid := slotOf(t, pool); uid != "" {
			t.Errorf("the slot is held by %s after the delete", uid)
		}
		if _, err := c.take(testCtx(t), pool, ga); !errors.Is(err, errPoolRemoved) {
			t.Errorf("the next try: %v, want %v", err, errPoolRemoved)
		}
	})
	t.Run("after", func(t *testing.T) {
		pool := slotPool(t)
		ga := reservationOf(t, ns, "after", pool)
		c := newSlotController(t, pool)
		class, err := c.take(testCtx(t), pool, ga)
		if err != nil {
			t.Fatal(err)
		}
		removeManagedClass(t, pool)
		if uid := slotOf(t, pool); uid != ga.UID {
			t.Fatalf("the slot is held by %q, want %s: the operator must see the claim being made", uid, ga.UID)
		}
		claimOf(t, ga)
		if err := c.leaveSlot(testCtx(t), class, ga); err != nil {
			// The delete changed the class: the next look frees it.
			wantWait(t, "leaving the slot after the delete", err)
			if _, err := c.enter(testCtx(t), &c.state, pool); !errors.Is(err, errPoolRemoved) {
				t.Errorf("the next look: %v, want %v", err, errPoolRemoved)
			}
		}
		if uid := slotOf(t, pool); uid != "" {
			t.Errorf("the slot is held by %s although its claim exists", uid)
		}
	})
	t.Run("the class is gone", func(t *testing.T) {
		pool := "gone-" + randomSuffix(t) + ".example.com"
		managedPoolRights(t)
		c := newSlotController(t, pool)
		if _, err := c.enter(testCtx(t), &c.state, pool); !errors.Is(err, errPoolRemoved) {
			t.Errorf("%v, want %v", err, errPoolRemoved)
		}
	})
}

// TestPoolSlotControllerStopped: a controller stops after each step. The next
// one never takes the pool over while a claim may still be on its way, and
// always gets there in the end.
func TestPoolSlotControllerStopped(t *testing.T) {
	ns := newNamespace(t, true)
	t.Run("before the claim", func(t *testing.T) {
		pool := slotPool(t)
		first, second := reservationOf(t, ns, "first", pool), reservationOf(t, ns, "second", pool)
		if _, err := newSlotController(t, pool).take(testCtx(t), pool, first); err != nil {
			t.Fatal(err)
		}
		c := newSlotController(t, pool)
		_, err := c.take(testCtx(t), pool, second)
		wantWait(t, "while the old claim may still arrive", err)
		c.clock = c.clock.Add(slotSettle - time.Second)
		_, err = c.take(testCtx(t), pool, second)
		wantWait(t, "a second before the end", err)
		if uid := slotOf(t, pool); uid != first.UID {
			t.Fatalf("the slot is held by %q, want still %s", uid, first.UID)
		}
		c.clock = c.clock.Add(time.Second)
		if _, err := c.take(testCtx(t), pool, second); err != nil {
			t.Fatalf("once nothing can arrive any more: %v", err)
		}
	})
	t.Run("before the claim, and the pool is deleted", func(t *testing.T) {
		pool := slotPool(t)
		if _, err := newSlotController(t, pool).take(testCtx(t), pool, reservationOf(t, ns, "deleted", pool)); err != nil {
			t.Fatal(err)
		}
		removeManagedClass(t, pool)
		c := newSlotController(t, pool)
		_, err := c.enter(testCtx(t), &c.state, pool)
		wantWait(t, "while the old claim may still arrive", err)
		c.clock = c.clock.Add(slotSettle)
		if _, err := c.enter(testCtx(t), &c.state, pool); !errors.Is(err, errPoolRemoved) {
			t.Fatalf("%v, want %v", err, errPoolRemoved)
		}
		if uid := slotOf(t, pool); uid != "" {
			t.Errorf("the slot is held by %s: the removal would wait for ever", uid)
		}
	})
	t.Run("after the claim", func(t *testing.T) {
		pool := slotPool(t)
		first, second := reservationOf(t, ns, "claimed", pool), reservationOf(t, ns, "next", pool)
		if _, err := newSlotController(t, pool).take(testCtx(t), pool, first); err != nil {
			t.Fatal(err)
		}
		claimOf(t, first)
		if _, err := newSlotController(t, pool).take(testCtx(t), pool, second); err != nil {
			t.Fatalf("the claim exists, nothing to wait for: %v", err)
		}
	})
	t.Run("the same reservation comes back", func(t *testing.T) {
		pool := slotPool(t)
		ga := reservationOf(t, ns, "again", pool)
		if _, err := newSlotController(t, pool).take(testCtx(t), pool, ga); err != nil {
			t.Fatal(err)
		}
		c := newSlotController(t, pool)
		_, err := c.take(testCtx(t), pool, ga)
		wantWait(t, "a second request while the first may still arrive", err)
		c.clock = c.clock.Add(slotSettle)
		if _, err := c.take(testCtx(t), pool, ga); err != nil {
			t.Fatalf("once nothing can arrive any more: %v", err)
		}
	})
}

// TestPoolSlotTwoControllers: once a second controller works on the pool, the
// first can take no slot any more, whatever it read before.
func TestPoolSlotTwoControllers(t *testing.T) {
	pool, ns := slotPool(t), newNamespace(t, true)
	a, b := newSlotController(t, pool), newSlotController(t, pool)
	ga := reservationOf(t, ns, "raced", pool)
	class, err := a.enter(testCtx(t), &a.state, pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.enter(testCtx(t), &b.state, pool); err != nil {
		t.Fatal(err)
	}
	wantWait(t, "the first controller, overtaken", a.takeSlot(testCtx(t), class, ga))
	if uid := slotOf(t, pool); uid != "" {
		t.Errorf("the overtaken controller holds the slot for %s", uid)
	}

	// Many at once: never two slots at the same time.
	var wg sync.WaitGroup
	var mu sync.Mutex
	inside, most := 0, 0
	for i, c := range []*slotController{a, b, newSlotController(t, pool)} {
		mine := reservationOf(t, ns, fmt.Sprintf("many-%d", i), pool)
		wg.Go(func() {
			for range 15 {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				class, err := c.take(ctx, pool, mine)
				if err == nil {
					mu.Lock()
					inside++
					most = max(most, inside)
					mu.Unlock()
					time.Sleep(time.Millisecond)
					mu.Lock()
					inside--
					mu.Unlock()
					_ = c.leaveSlot(ctx, class, mine)
					c.freeOvertaken(ctx, pool, mine)
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if most > 1 {
		t.Errorf("%d controllers held the slot at the same moment", most)
	}
}

// freeOvertaken frees the slot of ga that c could not free because another
// controller has the pool by now. The product waits until the claim is known;
// here there is none, and the race goes on.
func (c *slotController) freeOvertaken(ctx context.Context, pool string, ga *v1alpha1.GPUReservation) {
	for ctx.Err() == nil {
		var class v1alpha1.GPUPoolClass
		if err := c.live.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
			continue
		}
		a := class.Status.Allocation
		if a == nil || a.Slot == nil || a.Slot.UID != ga.UID || c.write(ctx, &class, func(a *v1alpha1.PoolAllocation) { a.Slot = nil }) == nil {
			return
		}
	}
}

// lateReader is a controller's copy of the cluster that is behind: it does
// not show one claim yet.
type lateReader struct {
	client.Client
	mu     sync.Mutex
	hidden types.NamespacedName
}

func (l *lateReader) show() { l.hide(types.NamespacedName{}) }

func (l *lateReader) hide(claim types.NamespacedName) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hidden = claim
}

// List shows every claim but the hidden one.
func (l *lateReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	l.mu.Lock()
	hidden := l.hidden
	l.mu.Unlock()
	err := l.Client.List(ctx, list, opts...)
	if claims, ok := list.(*resourcev1.ResourceClaimList); ok {
		claims.Items = slices.DeleteFunc(claims.Items, func(c resourcev1.ResourceClaim) bool { return client.ObjectKeyFromObject(&c) == hidden })
	}
	return err
}

func (l *lateReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	l.mu.Lock()
	hidden := l.hidden
	l.mu.Unlock()
	if _, ok := obj.(*resourcev1.ResourceClaim); ok && key == hidden {
		return apierrors.NewNotFound(resourcev1.Resource("resourceclaims"), key.Name)
	}
	return l.Client.Get(ctx, key, obj, opts...)
}

// TestPoolSlotLateCopy: a new controller whose copy does not show yet a claim
// the old one made decides nothing in the pool: it would count the team's
// holdings without it and give a GPU too many.
func TestPoolSlotLateCopy(t *testing.T) {
	pool, ns := slotPool(t), newNamespace(t, true)
	held := reservationOf(t, ns, "held", pool)
	claim := claimOf(t, held)
	c := newSlotController(t, pool)
	late := &lateReader{Client: c.client, hidden: client.ObjectKeyFromObject(claim)}
	c.client = late
	if _, err := c.poolSlots.enter(testCtx(t), &c.state, pool); !errors.Is(err, errCopyBehind) {
		t.Fatalf("while the copy is behind: %v, want %v", err, errCopyBehind)
	}
	late.show()
	if _, err := c.enter(testCtx(t), &c.state, pool); err != nil {
		t.Fatalf("once the copy shows every claim: %v", err)
	}

	// Another controller works on the pool in between and makes a claim: the
	// first one takes the pool back, and must see that claim before it decides.
	if _, err := newSlotController(t, pool).enter(testCtx(t), &slotState{}, pool); err != nil {
		t.Fatal(err)
	}
	late.hide(client.ObjectKeyFromObject(claimOf(t, reservationOf(t, ns, "between", pool))))
	if _, err := c.poolSlots.enter(testCtx(t), &c.state, pool); !errors.Is(err, errCopyBehind) {
		t.Fatalf("back after another controller: %v, want %v", err, errCopyBehind)
	}
	if got := managedClass(t, pool).Status.Allocation; got == nil || got.Controller != c.id {
		t.Errorf("allocation %+v, want the pool taken back by %s", got, c.id)
	}
	late.show()
	if _, err := c.enter(testCtx(t), &c.state, pool); err != nil {
		t.Errorf("once it sees that claim too: %v", err)
	}
}

// brokenWriter answers the status patches of a GPUPoolClass with err after
// doing, or not, what was asked.
type brokenWriter struct {
	client.Client
	err  error
	does bool
}

func (b brokenWriter) Status() client.SubResourceWriter {
	return brokenStatus{SubResourceWriter: b.Client.Status(), b: b}
}

type brokenStatus struct {
	client.SubResourceWriter
	b brokenWriter
}

func (s brokenStatus) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if s.b.does {
		if err := s.SubResourceWriter.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
	}
	return s.b.err
}

// TestPoolSlotUnknownAnswer: the write of the slot gets no answer. Written or
// not, no claim is made on it, and the next try goes on.
func TestPoolSlotUnknownAnswer(t *testing.T) {
	ns := newNamespace(t, true)
	for _, done := range []bool{true, false} {
		t.Run(fmt.Sprintf("written %v", done), func(t *testing.T) {
			pool := slotPool(t)
			ga := reservationOf(t, ns, fmt.Sprintf("unknown-%v", done), pool)
			c := newSlotController(t, pool)
			class, err := c.enter(testCtx(t), &c.state, pool)
			if err != nil {
				t.Fatal(err)
			}
			whole := c.client
			c.client = brokenWriter{Client: whole, err: errors.New("no answer"), does: done}
			if err := c.takeSlot(testCtx(t), class, ga); err == nil {
				t.Fatal("the slot counts as taken without an answer")
			}
			c.client = whole
			if done { // the slot is there, and nobody can tell from it that no claim was asked for
				_, err := c.take(testCtx(t), pool, ga)
				wantWait(t, "the slot is written", err)
				c.clock = c.clock.Add(slotSettle)
			}
			if _, err := c.take(testCtx(t), pool, ga); err != nil {
				t.Fatalf("the next try: %v", err)
			}
			if uid := slotOf(t, pool); uid != ga.UID {
				t.Errorf("the slot is held by %q, want %s", uid, ga.UID)
			}
		})
	}
}

// useManagedPool replaces the suite's controller by one that manages the
// pool, and puts the usual one back at the end. The pool is open to every team,
// and free.
func useManagedPool(t *testing.T, pool string) {
	t.Helper()
	manageUnpricedPool(t, pool)
	setPricing(t, pool, v1alpha1.PriceWeight{From: metav1.NewTime(time.Now().Add(-time.Hour)), CostPerGBHour: "0", CostPerCardHour: "0"})
	waitForPool(t, pool, "open", func(p *v1alpha1.GPUPool) bool {
		return meta.IsStatusConditionTrue(p.Status.Conditions, v1alpha1.PoolConditionOpen)
	})
}

// manageUnpricedPool is useManagedPool without the price, so the pool is closed.
// The administrator makes the settings when this test is the first to use the
// pool: the controller would make them closed to all, and the policy does not know
// the managed pools here.
func manageUnpricedPool(t *testing.T, pool string) {
	t.Helper()
	newManagedClass(t, pool)
	settings := &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}, Spec: v1alpha1.GPUPoolSpec{DeviceClassName: pool, Enabled: new(true), Default: new(true)}}
	if err := adminClient.Create(testCtx(t), settings); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	testManagedPools = []string{pool}
	restartManager(t)
	testReconciler.setSerializePerPool(false)
	managedPoolsWired(t, testManagedPools)
	t.Cleanup(func() {
		testManagedPools = nil
		restartManager(t)
	})
}

func reasonOf(ga *v1alpha1.GPUReservation) string {
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionReserved); c != nil {
		return c.Reason
	}
	return ""
}

// TestManagedPoolRemovedWithReservations: the owner's case. A pool is removed
// while a reservation runs in it and another waits. The running one keeps its
// GPU, is not made longer, and can be made shorter and released; the waiting
// one and a new one are told to choose another pool; nothing gets a claim.
func TestManagedPoolRemovedWithReservations(t *testing.T) {
	useManagedPool(t, testDeviceClass)
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testDeviceClass, "20Gi"))
	ns := namespaceOfTeam(t, team)
	running := reserve(t, createAssignment(t, ns, "running", time.Hour))
	claim, err := getClaim(testCtx(t), running)
	if err != nil {
		t.Fatal(err)
	}
	if cards, _, ok := cardsNamed(claim); !ok || cards.driver != testDriver {
		t.Errorf("the claim the API server took names %+v, %t; want the cards of the pool", cards, ok)
	}
	setTeamPools(t, team, teamPool(testDeviceClass, "200Gi"))
	setPoolEnabled(t, testDeviceClass, false)
	waiting := createAssignment(t, ns, "waiting", time.Hour)
	waitForAssignment(t, waiting, "waits for the pool", func(g *v1alpha1.GPUReservation) bool { return reasonOf(g) == v1alpha1.ReasonPoolDisabled })

	removeManagedClass(t, testDeviceClass)
	patchPoolSpec(t, testDeviceClass, map[string]any{"enabled": true}) // switching it on again changes nothing
	late := createAssignment(t, ns, "late", time.Hour)
	const text = "This pool is being removed. Delete this request and choose another pool."
	for _, ga := range []*v1alpha1.GPUReservation{waiting, late} {
		got := waitForAssignment(t, ga, "told to choose another pool", func(g *v1alpha1.GPUReservation) bool {
			return reasonOf(g) == v1alpha1.ReasonPoolBeingRemoved
		})
		if got.Status.Phase != v1alpha1.PhasePending || reservedMessage(got) != text {
			t.Errorf("%s: phase %s, message %q, want Pending, %q", ga.Name, got.Status.Phase, reservedMessage(got), text)
		}
		assertNoClaim(t, ga)
	}

	got := waitForAssignment(t, running, "told that the pool goes", func(g *v1alpha1.GPUReservation) bool {
		return hasCondition(g, v1alpha1.ConditionPoolEnabled, metav1.ConditionFalse, v1alpha1.ReasonPoolBeingRemoved)
	})
	if got.Status.Phase != v1alpha1.PhaseReserved || got.Status.Device != running.Status.Device {
		t.Errorf("the running reservation: %s, want it untouched", describe(got))
	}
	setDuration := func(d time.Duration) *v1alpha1.GPUReservation {
		if err := updateAssignment(testCtx(t), running, func(g *v1alpha1.GPUReservation) { g.Spec.Duration = &metav1.Duration{Duration: d} }); err != nil {
			t.Fatalf("set the duration to %s: %v", d, err)
		}
		return waitForAssignment(t, running, "duration seen", func(g *v1alpha1.GPUReservation) bool { return g.Status.ObservedGeneration == g.Generation })
	}
	if got := setDuration(2 * time.Hour); !got.Status.ExpiresAt.Equal(running.Status.ExpiresAt) {
		t.Errorf("made longer, to %s, on a pool being removed", got.Status.ExpiresAt)
	}
	if got := setDuration(30 * time.Minute); !got.Status.ExpiresAt.Before(running.Status.ExpiresAt) {
		t.Errorf("not made shorter: ends at %s, was %s", got.Status.ExpiresAt, running.Status.ExpiresAt)
	}
	for _, ga := range []*v1alpha1.GPUReservation{running, waiting, late} {
		if err := k8sClient.Delete(testCtx(t), ga); err != nil {
			t.Fatal(err)
		}
	}
	for _, ga := range []*v1alpha1.GPUReservation{running, waiting, late} {
		eventually(t, waitTimeout, ga.Name+" released", func(ctx context.Context) (bool, string) {
			_, err := getAssignment(ctx, ga)
			return apierrors.IsNotFound(err), fmt.Sprint(err)
		})
	}
	if uid := slotOf(t, testDeviceClass); uid != "" {
		t.Errorf("the slot is held by %s at the end", uid)
	}
}

// TestManagedPoolRemovedUnderACrowd: the pool is removed while 36 requests
// are being decided. From the moment the class is deleted and its slot free,
// which is what the operator waits for, not one more claim appears; those that
// are there have no GPU yet and go, and every request is told.
func TestManagedPoolRemovedUnderACrowd(t *testing.T) {
	useManagedPool(t, testDeviceClass)
	team, ct := newCrowdTeam(t, testDeviceClass, "20Gi", 30, 36, 2)
	crowd := map[string]crowdTeam{team: ct}
	stop := watchLimits(t, crowd)
	sent := sendCrowd(t, "crowd", crowd)
	eventually(t, waitTimeout, "some claims", func(ctx context.Context) (bool, string) {
		n, err := claimsOf(ctx, ct)
		return n >= 3, fmt.Sprintf("claims %d, %v", n, err)
	})
	removeManagedClass(t, testDeviceClass)
	eventually(t, waitTimeout, "the slot free", slotFree(testDeviceClass))
	// In this order, as the operator will: the slot, then the claims.
	atRemoval, err := claimsOf(testCtx(t), ct)
	if err != nil {
		t.Fatal(err)
	}
	before := stop()[team]
	stop = watchLimits(t, crowd)
	eventually(t, time.Minute, "every request told, every claim gone", func(ctx context.Context) (bool, string) {
		claimed, told := 0, 0
		for _, ga := range sent[team] {
			got, err := getAssignment(ctx, ga)
			if err != nil {
				return false, err.Error()
			}
			if _, err := getClaim(ctx, ga); err == nil {
				claimed++
			}
			if reasonOf(got) == v1alpha1.ReasonPoolBeingRemoved {
				told++
			}
		}
		return claimed == 0 && told == ct.requests, fmt.Sprintf("claims %d, told %d of %d", claimed, told, ct.requests)
	})
	t.Logf("%d of %d requests had a claim when the pool was removed", before, ct.requests)
	if before >= ct.limit {
		t.Errorf("the crowd was decided before the removal (%d claims): the test shows nothing", before)
	}
	if most := stop()[team]; most > atRemoval {
		t.Errorf("%d claims later, %d when the class was deleted and its slot free", most, atRemoval)
	}
}

// TestManagedPoolCrowd: with the slot, a crowd still gets exactly its quota,
// also when the controller is replaced in the middle.
func TestManagedPoolCrowd(t *testing.T) {
	useManagedPool(t, testDeviceClass)
	team, ct := newCrowdTeam(t, testDeviceClass, "20Gi", 10, 30, 2)
	crowd := map[string]crowdTeam{team: ct}
	stop := watchLimits(t, crowd)
	sent := sendCrowd(t, "crowd", crowd)
	eventually(t, waitTimeout, "the first claim", func(ctx context.Context) (bool, string) {
		n, err := claimsOf(ctx, ct)
		return n > 0, fmt.Sprintf("claims %d, %v", n, err)
	})
	restartManager(t)
	testReconciler.setSerializePerPool(false)
	checkCrowd(t, crowd, waitDecided(t, sent), stop())
	eventually(t, waitTimeout, "the slot free", slotFree(testDeviceClass))
}

// TestPoolSlotAnswerOfTheClaim: the slot is freed only when it is certain
// what became of the claim. Without an answer, or after a server error, the
// claim may still be made.
func TestPoolSlotAnswerOfTheClaim(t *testing.T) {
	ns := newNamespace(t, true)
	claims := resourcev1.Resource("resourceclaims")
	for _, tc := range []struct {
		name   string
		answer error
		free   bool
	}{
		{"made", nil, true},
		{"refused", apierrors.NewForbidden(claims, "x", errors.New("a quota")), true},
		{"there already", apierrors.NewAlreadyExists(claims, "x"), true},
		{"no answer", context.DeadlineExceeded, false},
		{"server timeout", apierrors.NewTimeoutError("etcd", 1), false},
		{"server error", apierrors.NewInternalError(errors.New("x")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := slotPool(t)
			ga := reservationOf(t, ns, "answer-"+randomSuffix(t), pool)
			c := newSlotController(t, pool)
			class, err := c.take(testCtx(t), pool, ga)
			if err != nil {
				t.Fatal(err)
			}
			c.claimAnswered(testCtx(t), class, ga, tc.answer)
			if free := slotOf(t, pool) == ""; free != tc.free {
				t.Errorf("slot free %v, want %v", free, tc.free)
			}
		})
	}
}

// lateClaim is the controller's client, but that its first request for the claim
// of the reservation "late" gets no answer, and is carried out only when land is
// called. A request that another test left in the pool may ask before it: its claim
// is taken back while the pool has no price yet.
type lateClaim struct {
	client.Client
	mu   sync.Mutex
	land func() error
}

func (l *lateClaim) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	claim, ok := obj.(*resourcev1.ResourceClaim)
	l.mu.Lock()
	defer l.mu.Unlock()
	if !ok || l.land != nil || claim.Name != ClaimName("late") {
		return l.Client.Create(ctx, obj, opts...)
	}
	if ctx.Value(claimLimitKey{}) == nil {
		return errors.New("the request for the claim of a managed pool has no time limit of its own")
	}
	sent := claim.DeepCopy()
	l.land = func() error { return l.Client.Create(context.WithoutCancel(ctx), sent) }
	return apierrors.NewTimeoutError("request did not complete within the allotted timeout", 0)
}

func (l *lateClaim) sent() func() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.land
}

// TestManagedPoolRemovedBeforeALateClaim: the real controller asks for a claim
// and gets no answer, the pool is deleted, and the claim comes seconds later.
// The slot stays until then, and is freed although nobody asks for a GPU any
// more (tendSlots, dropClaim); the late claim has no GPU and goes.
func TestManagedPoolRemovedBeforeALateClaim(t *testing.T) {
	late := &lateClaim{}
	testClient = func(c client.Client) client.Client { late.Client = c; return late }
	useManagedPool(t, testDeviceClass)
	t.Cleanup(func() { testClient = nil }) // before the usual controller is started again
	team := newTeamName(t)
	setTeamPools(t, team, teamPool(testDeviceClass, "20Gi"))
	ga := createAssignment(t, namespaceOfTeam(t, team), "late", time.Hour)
	eventually(t, waitTimeout, "the claim asked for", func(context.Context) (bool, string) { return late.sent() != nil, "" })
	removeManagedClass(t, testDeviceClass)
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if uid := slotOf(t, testDeviceClass); uid != ga.UID {
			t.Fatalf("the slot is held by %q while the claim is on its way, want %s", uid, ga.UID)
		}
	}
	if err := late.sent()(); err != nil {
		t.Fatalf("the late claim: %v", err)
	}
	eventually(t, slotTend+waitTimeout, "the slot free", slotFree(testDeviceClass))
	eventually(t, waitTimeout, "told to choose another pool, without a claim", func(ctx context.Context) (bool, string) {
		got, err := getAssignment(ctx, ga)
		if err != nil {
			return false, err.Error()
		}
		_, err = getClaim(ctx, ga)
		return apierrors.IsNotFound(err) && reasonOf(got) == v1alpha1.ReasonPoolBeingRemoved, describe(got)
	})
}
