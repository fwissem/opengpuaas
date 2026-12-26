package operatorenvtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// TestDeviceClassFenceKept: with exactly its own rights the operator applies
// the fence when it takes a pool, makes and deletes the DeviceClass of that
// pool and changes none, leaves a fence in place alone, and puts back one that
// lost its condition, without which other products can still write theirs.
func TestDeviceClassFenceKept(t *testing.T) {
	judgeRig(t)
	installNamePolicies(t)
	fence := []client.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: operator.DeviceClassProtectionPolicy}},
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: operator.DeviceClassProtectionPolicy}},
	}
	const pool = "kept.example.com"
	t.Cleanup(func() {
		for _, o := range fence {
			_ = admin.Delete(context.Background(), o)
		}
		eventually(t, "the fence is gone", func() error {
			_ = admin.Delete(context.Background(), poolClass(pool))
			return admin.Create(context.Background(), poolClass(pool), client.DryRunAll)
		})
	})
	versions := func() (out [2]string) {
		t.Helper()
		for i, o := range fence {
			live := o.DeepCopyObject().(client.Object)
			if err := admin.Get(ctx, client.ObjectKeyFromObject(o), live); err != nil {
				t.Fatal(err)
			}
			out[i] = fmt.Sprintf("%s/%d", live.GetUID(), live.GetGeneration())
		}
		return out
	}
	createdPoolClass(t, pool)
	judge(t)
	wantVerdict(t, "made", pool, metav1.ConditionTrue, operator.ReasonPoolAccepted)
	made := versions()
	judge(t)
	if now := versions(); now != made {
		t.Errorf("a fence in place was written: %v, then %v", made, now)
	}

	class, err := pools.ManagedPool{Name: pool, UID: judged(t, pool).UID, Driver: "cards.example.com", Attribute: operator.DefaultProductAttribute, Model: realModel}.DeviceClass()
	if err != nil {
		t.Fatal(err)
	}
	git := asMaster(t, "system:serviceaccount:gitops:sync-cluster")
	eventually(t, "the fence is enforced", func() error { return refusedWith(git.Create(ctx, class.DeepCopy(), client.DryRunAll), fenceDenial) })
	if err := opClient.Create(ctx, class); err != nil {
		t.Fatalf("the operator makes the DeviceClass: %v", err)
	}
	if err := refusedWith(opClient.Create(ctx, poolClass(fencedFreely), client.DryRunAll), fenceOfPool); err != nil {
		t.Errorf("the operator makes another DeviceClass: %v", err)
	}
	// The right that another test gave may be known for a moment more.
	eventually(t, "the operator may patch no DeviceClass", func() error {
		return refusedWith(opClient.Patch(ctx, class.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"selectors":null}}`))), `cannot patch resource "deviceclasses"`)
	})
	if err := refusedWith(opClient.Update(ctx, class.DeepCopy()), `cannot update resource "deviceclasses"`); err != nil {
		t.Errorf("the operator may update a DeviceClass: %v", err)
	}

	policy := fence[1].DeepCopyObject().(client.Object)
	if err := admin.Patch(ctx, policy, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"matchConditions":null}}`))); err != nil {
		t.Fatal(err)
	}
	driver := asMaster(t, "system:serviceaccount:gpu-operator:gpu-operator")
	others := func(when string) {
		t.Helper()
		c := poolClass(fencedFreely)
		if err := driver.Create(ctx, c); err != nil {
			t.Fatalf("%s: another product makes its class: %v", when, err)
		}
		c.Labels = map[string]string{"release": "2"}
		if err := driver.Update(ctx, c); err != nil {
			t.Errorf("%s: another product changes its class: %v", when, err)
		}
		if err := driver.Delete(ctx, c); err != nil {
			t.Errorf("%s: another product deletes its class: %v", when, err)
		}
	}
	// Until the API server follows, the fence with its condition judges; both
	// let these pass, so a while of them is needed.
	for range 10 {
		others("without the condition")
		time.Sleep(200 * time.Millisecond)
	}
	judge(t)
	var live admissionregistrationv1.ValidatingAdmissionPolicy
	if err := admin.Get(ctx, client.ObjectKeyFromObject(policy), &live); err != nil {
		t.Fatal(err)
	}
	if len(live.Spec.MatchConditions) != 1 {
		t.Errorf("conditions after the look: %v", live.Spec.MatchConditions)
	}
	others("put back")
	if err := opClient.Delete(ctx, class); err != nil {
		t.Errorf("the operator deletes the DeviceClass: %v", err)
	}
}
