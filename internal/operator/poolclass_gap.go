package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// AnnotationPoolClassRecord, on the policy that guards the GPUPoolClasses,
// holds the poolClassRecord. Only cluster administrators and the operator may
// write a ValidatingAdmissionPolicy; the status of a class, by contrast, could
// have been written by anybody with a right on it while the policy was missing.
const AnnotationPoolClassRecord = "opengpuaas.io/pool-class-record"

// poolClassRecord is for the GPUPoolClasses what FenceRecord is for the
// OpenGPUaaS: how the operator left their protection, and which generations of
// which classes may have been written while it was not like that.
type poolClassRecord struct {
	// Policy and Binding are the two objects as the operator last applied
	// them (AppliedObject). Found otherwise, they let anybody write a class
	// for a while, even when they are right again now.
	Policy  string `json:"policy"`
	Binding string `json:"binding"`
	// RepairedAt is when the operator found them otherwise and put them
	// right. The API server enforces a policy a moment later, so until the
	// record is Settled every generation the operator sees is untrusted too.
	RepairedAt time.Time `json:"repairedAt"`
	Settled    bool      `json:"settled"`
	// Untrusted is the highest untrusted generation of each class that was
	// there. A class that is not in it was made after the record was settled.
	Untrusted map[types.UID]int64 `json:"untrusted"`
}

// poolClassGuard are the policy and the binding that guard the
// GPUPoolClasses, as the API server has them; nil: missing.
type poolClassGuard struct{ policy, binding *unstructured.Unstructured }

func (r *Reconciler) readPoolClassGuard(ctx context.Context) (poolClassGuard, error) {
	var g poolClassGuard
	for _, want := range PoolClassProtection(r.identity(), "") {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(want.GroupVersionKind())
		err := r.Kube.Get(ctx, client.ObjectKeyFromObject(want), live)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return poolClassGuard{}, fmt.Errorf("get %s %s: %w", want.GetKind(), want.GetName(), err)
		case want.GetKind() == vapGVK.Kind:
			g.policy = live
		default:
			g.binding = live
		}
	}
	return g, nil
}

// record is the one the policy carries; nil when there is none that can be
// understood: then nothing says that the protection was always there.
func (g poolClassGuard) record() *poolClassRecord {
	if g.policy == nil {
		return nil
	}
	var rec poolClassRecord
	if err := strictJSON(g.policy.GetAnnotations()[AnnotationPoolClassRecord], &rec); err != nil {
		return nil
	}
	return &rec
}

// left tells whether the two objects are as the record says the operator left
// them.
func (rec *poolClassRecord) left(g poolClassGuard) bool {
	return g.policy != nil && g.binding != nil && rec.Policy == appliedOf(g.policy).String() && rec.Binding == appliedOf(g.binding).String()
}

// strictJSON reads one JSON value and nothing behind it, with no field that
// into does not have.
func strictJSON(text string, into any) error {
	d := json.NewDecoder(strings.NewReader(text))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("text behind the value")
	}
	return nil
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

func (r *Reconciler) writePoolClassRecord(ctx context.Context, g poolClassGuard, rec poolClassRecord) error {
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
	gap := old == nil || !old.left(before) || !onlyOwnChange(want[0], before.policy, after.policy) || !onlyOwnChange(want[1], before.binding, after.binding)
	next := poolClassRecord{Untrusted: map[types.UID]int64{}}
	if old != nil {
		next = *old
	}
	if gap {
		next.RepairedAt, next.Settled = r.now().UTC(), false
	}
	next.Policy, next.Binding = appliedOf(after.policy).String(), appliedOf(after.binding).String()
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
	if err := r.Kube.List(ctx, &classes); err != nil {
		return fmt.Errorf("list the GPUPoolClasses: %w", err)
	}
	seen := next
	seen.Untrusted = next.untrusted(classes.Items)
	seen.Settled = FenceRecord{RepairedAt: next.RepairedAt}.Due(now, r.fenceSettle())
	if !seen.Settled && maps.Equal(seen.Untrusted, next.Untrusted) {
		return nil
	}
	return r.writePoolClassRecord(ctx, after, seen)
}

// untrusted are the untrusted generations of these classes. Until the record
// is settled, the present one of each is among them. A class that is gone is
// left out: its UID never comes back.
func (rec *poolClassRecord) untrusted(classes []v1alpha1.GPUPoolClass) map[types.UID]int64 {
	out := map[types.UID]int64{}
	for i := range classes {
		c := &classes[i]
		generation, was := rec.Untrusted[c.UID]
		if !rec.Settled {
			generation, was = max(generation, c.Generation), true
		}
		if was {
			out[c.UID] = generation
		}
	}
	return out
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
