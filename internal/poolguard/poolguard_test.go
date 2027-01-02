package poolguard

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

var errRefused = errors.New("the API server gives no answer")

// guard is an API server that has the two objects and nothing else.
type guard struct {
	client.Reader
	t     *testing.T
	objs  map[string]*metav1.PartialObjectMetadata
	fails string
}

func (g guard) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if key.Name != Policy {
		g.t.Errorf("asks for %s: the right is on %s only", key.Name, Policy)
	}
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	if kind == g.fails {
		return errRefused
	}
	have, ok := g.objs[kind]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: kind}, key.Name)
	}
	into, ok := obj.(*metav1.PartialObjectMetadata)
	if !ok {
		g.t.Fatalf("asks for a whole %T, want its metadata", obj)
	}
	have.DeepCopyInto(into)
	return nil
}

// TestCheck: the status of a class is relied on only while the policy, its
// binding and the record on the policy are as the operator left them, and the
// record does not name the class's generation. Whatever else is found or not
// found is a reason not to.
func TestCheck(t *testing.T) {
	t.Parallel()
	const uid = types.UID("class-uid")
	left := func() Record {
		return Record{Policy: "policy-uid/3", Binding: "binding-uid/1", Settled: true, Untrusted: map[types.UID]int64{uid: 4}}
	}
	tests := []struct {
		name       string
		generation int64
		record     func(*Record)
		change     func(policy, binding *metav1.PartialObjectMetadata)
		text       string // instead of the record
		missing    string
		fails      string
		trusted    bool
		unknown    bool
	}{
		{name: "reviewed since the gap", generation: 5, trusted: true},
		{name: "never in a gap", generation: 1, record: func(r *Record) { r.Untrusted = nil }, trusted: true},
		{name: "written in the gap", generation: 4},
		{name: "written in the gap, before the last change there", generation: 3},
		{name: "the gap is not over", generation: 9, record: func(r *Record) { r.Settled = false }},
		{name: "a new class while the gap is not over", generation: 1, record: func(r *Record) { r.Settled, r.Untrusted = false, nil }},
		{name: "no record", generation: 5, text: "none"},
		{name: "a record that cannot be read", generation: 5, text: `{"settled":true}{}`},
		{name: "a record with an unknown field", generation: 5, text: `{"settled":true,"more":1}`},
		{name: "an empty record", generation: 5, text: `{}`},
		{name: "policy loosened", generation: 5, change: func(p, _ *metav1.PartialObjectMetadata) {
			p.Generation++
		}},
		{name: "policy made again", generation: 5, change: func(p, _ *metav1.PartialObjectMetadata) {
			p.UID = "other-uid"
		}},
		{name: "binding changed", generation: 5, change: func(_, b *metav1.PartialObjectMetadata) {
			b.Generation++
		}},
		{name: "binding made again", generation: 5, change: func(_, b *metav1.PartialObjectMetadata) {
			b.UID = "other-uid"
		}},
		{name: "policy deleted", generation: 5, missing: "ValidatingAdmissionPolicy"},
		{name: "binding deleted", generation: 5, missing: "ValidatingAdmissionPolicyBinding"},
		{name: "policy not readable", generation: 5, fails: "ValidatingAdmissionPolicy", unknown: true},
		{name: "binding not readable", generation: 5, fails: "ValidatingAdmissionPolicyBinding", unknown: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := left()
			if tt.record != nil {
				tt.record(&rec)
			}
			text, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			policy := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: Policy, UID: "policy-uid", Generation: 3,
				Annotations: map[string]string{AnnotationRecord: string(text)}}}
			switch tt.text {
			case "":
			case "none":
				policy.Annotations = nil
			default:
				policy.Annotations[AnnotationRecord] = tt.text
			}
			binding := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: Policy, UID: "binding-uid", Generation: 1}}
			if tt.change != nil {
				tt.change(policy, binding)
			}
			live := guard{t: t, fails: tt.fails, objs: map[string]*metav1.PartialObjectMetadata{
				"ValidatingAdmissionPolicy": policy, "ValidatingAdmissionPolicyBinding": binding,
			}}
			delete(live.objs, tt.missing)
			err = Check(t.Context(), live, &v1alpha1.GPUPoolClass{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: uid, Generation: tt.generation}})
			switch {
			case tt.trusted:
				if err != nil {
					t.Errorf("Check: %v, want nil", err)
				}
			case tt.unknown:
				if !errors.Is(err, errRefused) || errors.Is(err, ErrNotTrusted) {
					t.Errorf("Check: %v, want %v", err, errRefused)
				}
			case !errors.Is(err, ErrNotTrusted):
				t.Errorf("Check: %v, want %v", err, ErrNotTrusted)
			}
		})
	}
}
