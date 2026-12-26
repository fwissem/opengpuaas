// Package poolguard says whether the verdict on a GPUPoolClass can be relied
// on. The operator writes that verdict, but while the policy that guards the
// GPUPoolClasses is missing or loosened anybody with a right on them can write
// one too, also for a generation still to come. The operator keeps, on the
// policy itself, a record of such gaps; whoever acts on a verdict reads the
// record and the two guarding objects for itself.
package poolguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	// Policy names the ValidatingAdmissionPolicy that guards the GPUPoolClasses,
	// and its binding.
	Policy = "gpupoolclass-write-protection"
	// AnnotationRecord, on the policy, holds the Record. Only cluster
	// administrators and the operator may write a ValidatingAdmissionPolicy.
	AnnotationRecord = "opengpuaas.io/pool-class-record"

	// ConditionAccepted is the condition of a GPUPoolClass that says whether its
	// present spec is in force.
	ConditionAccepted = "Accepted"
	// ReasonWrittenUnprotected and ReasonUsedNamesLost are the two reasons not to
	// be Accepted with which status.accepted itself may be a stranger's.
	ReasonWrittenUnprotected = "WrittenUnprotected"
	ReasonUsedNamesLost      = "UsedNamesLost"
)

// Record is how the operator left the protection of the GPUPoolClasses, and
// which generations of which classes may have been written while it was not like
// that.
type Record struct {
	// Policy and Binding are the two objects as the operator last applied them
	// (Applied). Found otherwise, they let anybody write a class for a while,
	// even when they are right again now.
	Policy  string `json:"policy"`
	Binding string `json:"binding"`
	// RepairedAt is when the operator found them otherwise and put them right.
	// The API server enforces a policy a moment later, so until the record is
	// Settled every generation is untrusted.
	RepairedAt time.Time `json:"repairedAt"`
	Settled    bool      `json:"settled"`
	// Untrusted is the highest untrusted generation of each class that was
	// there. A class that is not in it was made after the record was settled.
	Untrusted map[types.UID]int64 `json:"untrusted"`
}

// Parse reads the Record of the policy, nil when there is none that can be
// understood: then nothing says that the protection was always there.
func Parse(policy metav1.Object) *Record {
	var rec Record
	if err := StrictJSON(policy.GetAnnotations()[AnnotationRecord], &rec); err != nil {
		return nil
	}
	return &rec
}

// Applied is one state of an object as the Record names it: its UID and its
// generation, which the API server raises on every change of the spec.
func Applied(o metav1.Object) string {
	return string(o.GetUID()) + "/" + strconv.FormatInt(o.GetGeneration(), 10)
}

// Left tells whether the two objects are as the operator left them.
func (r *Record) Left(policy, binding metav1.Object) bool {
	return r.Policy == Applied(policy) && r.Binding == Applied(binding)
}

// UntrustedClasses are the untrusted generations of these classes. Until the
// record is settled, the present one of each is among them. A class that is
// gone is left out: its UID never comes back.
func (r *Record) UntrustedClasses(classes []v1alpha1.GPUPoolClass) map[types.UID]int64 {
	out := map[types.UID]int64{}
	for i := range classes {
		c := &classes[i]
		generation, was := r.Untrusted[c.UID]
		if !r.Settled {
			generation, was = max(generation, c.Generation), true
		}
		if was {
			out[c.UID] = generation
		}
	}
	return out
}

// ErrNotTrusted: the protection of the GPUPoolClasses is not as the operator
// left it, or the class may have been written while it was not.
var ErrNotTrusted = errors.New("the verdict on the pool cannot be relied on")

// Check returns nil when the status of class can be relied on, ErrNotTrusted
// when not, and any other error when that cannot be told. class must have been
// read before the call, from the API server, as live reads: a gap that let
// somebody write it then shows in what is read here. Of the policy and its
// binding it reads the metadata only.
func Check(ctx context.Context, live client.Reader, class *v1alpha1.GPUPoolClass) error {
	policy, err := metadata(ctx, live, "ValidatingAdmissionPolicy")
	if err != nil {
		return err
	}
	binding, err := metadata(ctx, live, "ValidatingAdmissionPolicyBinding")
	if err != nil {
		return err
	}
	rec := Parse(policy)
	switch {
	case rec == nil:
		return fmt.Errorf("%w: policy %s has no record that can be read", ErrNotTrusted, Policy)
	case !rec.Left(policy, binding):
		return fmt.Errorf("%w: policy %s or its binding was changed", ErrNotTrusted, Policy)
	case !rec.Settled || class.Generation <= rec.Untrusted[class.UID]:
		return fmt.Errorf("%w: it may have been written while policy %s was not in force", ErrNotTrusted, Policy)
	}
	return nil
}

func metadata(ctx context.Context, live client.Reader, kind string) (*metav1.PartialObjectMetadata, error) {
	o := &metav1.PartialObjectMetadata{}
	o.SetGroupVersionKind(admissionregistrationv1.SchemeGroupVersion.WithKind(kind))
	err := live.Get(ctx, client.ObjectKey{Name: Policy}, o)
	switch {
	case apierrors.IsNotFound(err):
		return nil, fmt.Errorf("%w: %s %s is missing", ErrNotTrusted, kind, Policy)
	case err != nil:
		return nil, fmt.Errorf("get %s %s: %w", kind, Policy, err)
	}
	return o, nil
}

// StrictJSON reads one JSON value and nothing behind it, with no field that
// into does not have.
func StrictJSON(text string, into any) error {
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
