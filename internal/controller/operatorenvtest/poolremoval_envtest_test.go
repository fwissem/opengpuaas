package operatorenvtest

import (
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// TestPoolRemovedByOperator is the whole life of a managed pool with exactly
// the operator's rights: its finalizer before the verdict, put back when it is
// lost, a delete that waits for what uses the pool, and the end of it.
func TestPoolRemovedByOperator(t *testing.T) {
	judgeRig(t)
	installNamePolicies(t)
	settings := operator.FromSpec(namesSpec, rec.Images).PolicySettings()
	rec.Kube = installedKube{Kube: rec.Kube.(installedKube).Kube, cr: &v1alpha1.OpenGPUaaS{
		Spec: namesSpec, Status: v1alpha1.OpenGPUaaSStatus{AppliedSpec: namesSpec.DeepCopy(), PolicySettings: &settings}}}
	var ahead time.Duration
	rec.Now = func() time.Time { return time.Now().Add(ahead) }
	t.Cleanup(func() { rec.Now = nil })

	const pool, ns = "removed.example.com", "pool-removal"
	teamNamespace(t, ns)
	createdPoolClass(t, pool)
	judge(t)
	wantVerdict(t, "made", pool, metav1.ConditionTrue, operator.ReasonPoolAccepted)
	held := func() bool { return slices.Contains(judged(t, pool).Finalizers, operator.PoolClassFinalizer) }
	if !held() {
		t.Fatal("accepted without the finalizer")
	}
	if err := mergePatch(opClient, pool, `{"metadata":{"finalizers":null}}`); err != nil {
		t.Fatal(err)
	}
	judge(t)
	if !held() {
		t.Fatal("the finalizer that was lost is not back")
	}

	waiting := reservationIn(ns, "waiting", pool)
	installObjects(t, waiting)
	if err := admin.Delete(ctx, newPoolClass(pool)); err != nil {
		t.Fatal(err)
	}
	says := func(when, text string) {
		t.Helper()
		wantVerdict(t, when, pool, metav1.ConditionFalse, operator.ReasonPoolBeingRemoved)
		if c := meta.FindStatusCondition(judged(t, pool).Status.Conditions, operator.ConditionPoolAccepted); c == nil || !strings.Contains(c.Message, text) {
			t.Fatalf("%s: the class says %+v, want %q", when, c, text)
		}
	}
	judge(t) // closes the name
	judge(t)
	says("in use", "It still has: 1 waiting.")
	ahead += time.Hour
	judge(t)
	says("an hour later", "It still has: 1 waiting.")

	if err := admin.Delete(ctx, waiting); err != nil {
		t.Fatal(err)
	}
	empty := ahead
	for exists(t, &v1alpha1.GPUPoolClass{}, client.ObjectKey{Name: pool}) {
		if ahead-empty > 10*time.Minute {
			t.Fatalf("the pool is still there: %+v", judged(t, pool).Status.Conditions)
		}
		judge(t)
		ahead += 20 * time.Second
	}
	if ahead-empty < 2*time.Minute {
		t.Errorf("removed %s after it was empty", ahead-empty)
	}
	if got := nameList(t, "gpureservation-static-policy"); got != celList(pool) {
		t.Errorf("closed after the removal: %s", got)
	}
	createdPoolClass(t, pool)
	judge(t)
	wantVerdict(t, "made again", pool, metav1.ConditionFalse, operator.ReasonPoolNameUsedBefore)
	if held() {
		t.Error("a pool that was never accepted has the finalizer")
	}
}

// TestPoolBreakGlass: without the operator a cluster administrator takes a pool
// away in the order the guide gives, and the names are kept.
func TestPoolBreakGlass(t *testing.T) {
	judgeRig(t)
	const pool = "break-glass.example.com"
	createdPoolClass(t, pool)
	judge(t)
	if err := admin.Delete(ctx, newPoolClass(pool)); err != nil {
		t.Fatal(err)
	}
	const off = `{"metadata":{"finalizers":null}}`
	if err := refusedByPoolClassPolicy(mergePatch(admin, pool, off)); err != nil {
		t.Errorf("the finalizer taken off under the policy: %v", err)
	}
	_, binding := judgeObjects()
	if err := admin.Delete(ctx, binding); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the finalizer is taken off", func() error { return mergePatch(admin, pool, off) })
	if exists(t, &v1alpha1.GPUPoolClass{}, client.ObjectKey{Name: pool}) {
		t.Fatal("the class is still there")
	}
	restartOperator() // installed again
	settleJudge(t)
	wantUsedNames(t, "installed again", pool)
	createdPoolClass(t, pool)
	judge(t)
	wantVerdict(t, "made again", pool, metav1.ConditionFalse, operator.ReasonPoolNameUsedBefore)
}
