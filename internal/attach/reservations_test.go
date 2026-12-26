package attach

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

// lister is a client.Reader that answers List with items, after wait.
type lister struct {
	client.Reader
	items     []v1alpha1.GPUReservation
	err       error
	hang      bool
	more      string // the answer is only a part of the list
	namespace string
	options   client.ListOptions
}

func (l *lister) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := client.ListOptions{}
	o.ApplyOptions(opts)
	l.namespace, l.options = o.Namespace, o
	if l.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	out := list.(*v1alpha1.GPUReservationList)
	out.Items, out.Continue = l.items, l.more
	return l.err
}

func reservation(marked bool, phase v1alpha1.GPUReservationPhase) v1alpha1.GPUReservation {
	r := v1alpha1.GPUReservation{}
	r.Spec.OpenShiftAI = marked
	r.Status.ClaimName, r.Status.Phase = "gpur-x", phase
	return r
}

func TestFromCluster(t *testing.T) {
	t.Parallel()
	deleted := reservation(true, v1alpha1.PhaseReserved)
	deleted.DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)}
	tests := []struct {
		name string
		item v1alpha1.GPUReservation
		want openshiftai.Reservation
	}{
		{"reserved", reservation(true, v1alpha1.PhaseReserved), openshiftai.Reservation{ClaimName: "gpur-x", Marked: true, Reserved: true}},
		{"not marked", reservation(false, v1alpha1.PhaseReserved), openshiftai.Reservation{ClaimName: "gpur-x", Reserved: true}},
		{"pending", reservation(true, v1alpha1.PhasePending), openshiftai.Reservation{ClaimName: "gpur-x", Marked: true}},
		{"failed", reservation(true, v1alpha1.PhaseFailed), openshiftai.Reservation{ClaimName: "gpur-x", Marked: true}},
		{"expired", reservation(true, v1alpha1.PhaseExpired), openshiftai.Reservation{ClaimName: "gpur-x", Marked: true, Deleted: true}},
		{"releasing", reservation(true, v1alpha1.PhaseReleasing), openshiftai.Reservation{ClaimName: "gpur-x", Marked: true, Deleted: true}},
		{"released, still shown as reserved", deleted, openshiftai.Reservation{ClaimName: "gpur-x", Marked: true, Reserved: true, Deleted: true}},
		{"not admitted", v1alpha1.GPUReservation{}, openshiftai.Reservation{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := &lister{items: []v1alpha1.GPUReservation{tt.item}}
			got, err := FromCluster(l, time.Minute)(t.Context(), "a", "gpur-x")
			if err != nil || !reflect.DeepEqual(got, []openshiftai.Reservation{tt.want}) || l.namespace != "a" {
				t.Errorf("got %+v, %v from namespace %q, want %+v from a", got, err, l.namespace, tt.want)
			}
			if s := l.options.FieldSelector; s == nil || s.String() != "status.claimName=gpur-x" || l.options.Limit != maxPerClaim {
				t.Errorf("asked with the selector %v and the limit %d", s, l.options.Limit)
			}
		})
	}
}

// TestFromClusterOffered: offered is what the controller last said twice, the
// profile's name in the status and the condition: the name alone stays until
// the profile could be disabled.
func TestFromClusterOffered(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "gpur-x", "gpur-old"} {
		for _, status := range []metav1.ConditionStatus{"", metav1.ConditionFalse, metav1.ConditionUnknown, metav1.ConditionTrue} {
			for _, condition := range []string{v1alpha1.ConditionOpenShiftAIReady, "Reserved"} {
				r := reservation(true, v1alpha1.PhaseReserved)
				r.Status.OpenShiftAIProfile = name
				if status != "" {
					r.Status.Conditions = []metav1.Condition{{Type: condition, Status: status}}
				}
				got, err := FromCluster(&lister{items: []v1alpha1.GPUReservation{r}}, time.Minute)(t.Context(), "a", "gpur-x")
				if err != nil || len(got) != 1 {
					t.Fatalf("%+v, %v", got, err)
				}
				want := name == "gpur-x" && status == metav1.ConditionTrue && condition == v1alpha1.ConditionOpenShiftAIReady
				if got[0].Offered != want {
					t.Errorf("name %q, condition %s %q: offered %t, want %t", name, condition, status, got[0].Offered, want)
				}
			}
		}
	}
	// Neither a claim nor a name: nothing is offered.
	none := reservation(true, v1alpha1.PhasePending)
	none.Status.ClaimName = ""
	none.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionOpenShiftAIReady, Status: metav1.ConditionTrue}}
	got, err := FromCluster(&lister{items: []v1alpha1.GPUReservation{none}}, time.Minute)(t.Context(), "a", "gpur-x")
	if err != nil || len(got) != 1 || got[0].Offered {
		t.Errorf("no claim: %+v, %v", got, err)
	}
}

func TestFromClusterFails(t *testing.T) {
	t.Parallel()
	if got, err := FromCluster(&lister{err: errors.New("no")}, time.Minute)(t.Context(), "a", "gpur-x"); err == nil || got != nil {
		t.Errorf("a failed list: %v, %v, want an error", got, err)
	}
	// Late: ended by its own deadline, not by the caller's.
	if _, err := FromCluster(&lister{hang: true}, time.Millisecond)(t.Context(), "a", "gpur-x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a late list: %v, want its deadline", err)
	}
	l := &lister{items: []v1alpha1.GPUReservation{reservation(true, v1alpha1.PhaseReserved)}, more: "next"}
	// A part of the list is no answer, whatever it holds.
	if got, err := FromCluster(l, time.Minute)(t.Context(), "a", "gpur-x"); err == nil || got != nil {
		t.Errorf("a part of the list: %v, %v, want an error", got, err)
	}
	// Without a namespace or a claim it would list them all.
	l.more = ""
	for _, of := range [][2]string{{"", "gpur-x"}, {"a", ""}} {
		if _, err := FromCluster(l, time.Minute)(t.Context(), of[0], of[1]); err == nil {
			t.Errorf("listed with the namespace and claim %q", of)
		}
	}
}
