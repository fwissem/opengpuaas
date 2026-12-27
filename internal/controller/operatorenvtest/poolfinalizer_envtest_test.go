package operatorenvtest

import (
	"fmt"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// TestPoolClassOwnFinalizer: with its own rights and no more, the operator
// puts its finalizer on a pool and takes it off, and writes nothing else of
// it; nobody else takes it off, also not by replacing the whole object.
func TestPoolClassOwnFinalizer(t *testing.T) {
	protectPoolClasses(t)
	const name = "own-finalizer.example.com"
	createdPoolClass(t, name)
	finalizers := func(list ...string) string {
		return fmt.Sprintf(`{"metadata":{"finalizers":%s}}`, asJSON(t, list))
	}
	for what, body := range map[string]string{
		"the nodes": someNodes, "the review": `{"spec":{"reviewed":"x"}}`, "a label": `{"metadata":{"labels":{"example.com/a":"b"}}}`,
		"an annotation":       `{"metadata":{"annotations":{"example.com/a":"b"}}}`,
		"another finalizer":   finalizers("example.com/keep"),
		"ours and another":    finalizers(operator.PoolClassFinalizer, "example.com/keep"),
		"ours and the review": `{"metadata":{"finalizers":["` + operator.PoolClassFinalizer + `"]},"spec":{"reviewed":"x"}}`,
	} {
		if err := refusedByPoolClassPolicy(mergePatch(opClient, name, body, client.DryRunAll)); err != nil {
			t.Errorf("the operator writes %s: %v", what, err)
		}
	}
	for what, err := range map[string]error{
		"creates": opClient.Create(ctx, newPoolClass("made-by-operator.example.com"), client.DryRunAll),
		"updates": opClient.Update(ctx, judged(t, name), client.DryRunAll),
		"deletes": opClient.Delete(ctx, newPoolClass(name), client.DryRunAll),
	} {
		if !apierrors.IsForbidden(err) || refusedByPoolClassPolicy(err) == nil {
			t.Errorf("the operator %s a pool: %v, want no right to", what, err)
		}
	}
	if err := mergePatch(opClient, name, finalizers(operator.PoolClassFinalizer)); err != nil {
		t.Fatalf("the operator puts its finalizer on: %v", err)
	}

	replaced := judged(t, name)
	replaced.Finalizers = nil
	if err := refusedByPoolClassPolicy(admin.Update(ctx, replaced)); err != nil {
		t.Errorf("an administrator replaces the object by one without the finalizer: %v", err)
	}
	if err := admin.Delete(ctx, newPoolClass(name), client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		t.Fatal(err)
	}
	if got := judged(t, name).Finalizers; len(got) != 2 || !slices.Contains(got, operator.PoolClassFinalizer) {
		t.Fatalf("finalizers after a delete in the foreground: %v", got)
	}
	if err := refusedByPoolClassPolicy(mergePatch(opClient, name, finalizers())); err != nil {
		t.Errorf("the operator takes its finalizer and the garbage collector's off in one write: %v", err)
	}
	if err := mergePatch(opClient, name, finalizers(metav1.FinalizerDeleteDependents)); err != nil {
		t.Errorf("the operator takes its finalizer off: %v", err)
	}
	if err := mergePatch(admin, name, finalizers()); err != nil {
		t.Errorf("the garbage collector's finalizer: %v", err)
	}
	if exists(t, &v1alpha1.GPUPoolClass{}, client.ObjectKey{Name: name}) {
		t.Error("the class is still there")
	}
}
