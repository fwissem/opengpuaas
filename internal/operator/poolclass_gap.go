package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// AnnotationPoolClassRecord, on the policy that guards the GPUPoolClasses,
// holds the poolguard.Record, which the controller reads too: the status of a
// class could have been written by anybody with a right on it while the policy
// was missing.
const AnnotationPoolClassRecord = poolguard.AnnotationRecord

// poolClassGuard are the policy and the binding that guard the
// GPUPoolClasses, as the API server has them; nil: missing.
type poolClassGuard struct{ policy, binding *unstructured.Unstructured }

// readPoolClassGuard reads both. With an error it returns what it could read.
func (r *Reconciler) readPoolClassGuard(ctx context.Context) (poolClassGuard, error) {
	var g poolClassGuard
	var errs []error
	for _, want := range PoolClassProtection(r.identity(), "") {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(want.GroupVersionKind())
		err := r.Kube.Get(ctx, client.ObjectKeyFromObject(want), live)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			errs = append(errs, fmt.Errorf("get %s %s: %w", want.GetKind(), want.GetName(), err))
		case want.GetKind() == vapGVK.Kind:
			g.policy = live
		default:
			g.binding = live
		}
	}
	return g, errors.Join(errs...)
}

// record is the one the policy carries; nil when there is none that can be
// understood: then nothing says that the protection was always there.
func (g poolClassGuard) record() *poolguard.Record {
	if g.policy == nil {
		return nil
	}
	return poolguard.Parse(g.policy)
}

// left tells whether the two objects are as the record says the operator left
// them.
func (g poolClassGuard) left(rec *poolguard.Record) bool {
	return g.policy != nil && g.binding != nil && rec.Left(g.policy, g.binding)
}

// annotate changes annotations of one of the two objects, on the version read
// (nil removes one). It is a merge patch, so the regular apply, which sends no
// annotation, neither owns nor removes them. u becomes the new version.
//
// Kubernetes writes the status of a policy just after each change of it. That
// alone is no reason to give up: with the same generation and annotations,
// what the operator read still holds.
func (r *Reconciler) annotate(ctx context.Context, u *unstructured.Unstructured, changes map[string]any) error {
	const tries = 5
	for try := 1; ; try++ {
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": u.GetResourceVersion(), "annotations": changes}})
		if err != nil {
			return err
		}
		err = r.Kube.Patch(ctx, u, client.RawPatch(types.MergePatchType, body))
		if err == nil {
			return nil
		}
		err = fmt.Errorf("annotate %s %s: %w", u.GetKind(), u.GetName(), err)
		if !apierrors.IsConflict(err) || try == tries {
			return err
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(u.GroupVersionKind())
		if getErr := r.Kube.Get(ctx, client.ObjectKeyFromObject(u), live); getErr != nil {
			return errors.Join(err, getErr)
		}
		if appliedOf(live) != appliedOf(u) || !maps.Equal(live.GetAnnotations(), u.GetAnnotations()) {
			return err
		}
		live.DeepCopyInto(u)
	}
}

func (r *Reconciler) writePoolClassRecord(ctx context.Context, g poolClassGuard, rec poolguard.Record) error {
	text, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return r.annotate(ctx, g.policy, map[string]any{AnnotationPoolClassRecord: string(text)})
}

// recordPoolClassGap records how the operator left the protection, and the
// gap when it was not left alone since the last time. before are the two
// objects as they were just before the operator applied want.
//
// A repair raises a generation, or makes a new UID, so a gap that could not be
// recorded (the operator stopped, a write failed) is found at the next look
// too. So is, wrongly, a change of the operator's own that could not be
// recorded: then the pools wait for a review that nobody needed, and no pool
// is trusted that should not be.
func (r *Reconciler) recordPoolClassGap(ctx context.Context, want []*unstructured.Unstructured, before poolClassGuard) error {
	after, err := r.readPoolClassGuard(ctx)
	if err != nil {
		return err
	}
	if after.policy == nil || after.binding == nil {
		return fmt.Errorf("%s was deleted while the operator applied it", PoolClassProtectionPolicy)
	}
	old := before.record()
	gap := old == nil || !before.left(old) || !onlyOwnChange(want[0], before.policy, after.policy) || !onlyOwnChange(want[1], before.binding, after.binding)
	next := poolguard.Record{Untrusted: map[types.UID]int64{}}
	if old != nil {
		next = *old
	}
	if gap {
		next.RepairedAt, next.Settled = r.now().UTC(), false
	}
	next.Policy, next.Binding = poolguard.Applied(after.policy), poolguard.Applied(after.binding)
	if gap || !reflect.DeepEqual(*old, next) {
		if err := r.writePoolClassRecord(ctx, after, next); err != nil {
			return err
		}
	}
	if gap {
		ctrl.LoggerFrom(ctx).Info("put the write protection of the GPUPoolClasses in place; the classes that exist are untrusted until a cluster administrator changes them", "policy", PoolClassProtectionPolicy)
	}
	if next.Settled {
		return nil
	}
	// The time is taken before the read, as in Protect: a record settled at or
	// after its due time has every generation written before then.
	now := r.now()
	var classes v1alpha1.GPUPoolClassList
	if err := r.listServed(ctx, &classes, "GPUPoolClass"); err != nil {
		return fmt.Errorf("list the GPUPoolClasses: %w", err)
	}
	seen := next
	seen.Untrusted = next.UntrustedClasses(classes.Items)
	// Any verdict but the operator's own on an untrusted class may be a
	// stranger's, for a generation to come; a refusal too, which would make the
	// nodes beside it look like the operator's. The record would vouch for it
	// from the next review on, so it is settled only after this look, or the
	// next, has replaced it.
	seen.Settled = FenceRecord{RepairedAt: next.RepairedAt}.Due(now, r.fenceSettle()) &&
		!slices.ContainsFunc(classes.Items, func(c v1alpha1.GPUPoolClass) bool {
			return meta.IsStatusConditionTrue(c.Status.Conditions, ConditionPoolAccepted) || c.DeletionTimestamp.IsZero() && !pools.NodesNotVouched(&c)
		})
	if !seen.Settled && maps.Equal(seen.Untrusted, next.Untrusted) {
		return nil
	}
	return r.writePoolClassRecord(ctx, after, seen)
}

// onlyOwnChange: between the two reads the object had at most the one change
// that the operator's own apply makes when it renders something new.
func onlyOwnChange(want, before, after *unstructured.Unstructured) bool {
	generation := before.GetGeneration()
	if !fieldsMatch(want.Object["spec"], before.Object["spec"]) {
		generation++
	}
	return after.GetUID() == before.GetUID() && after.GetGeneration() == generation
}
