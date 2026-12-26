package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
)

// profileClient holds one GPUPool, or the error of its read, and one hardware
// profile.
type profileClient struct {
	client.Client
	pool    *v1alpha1.GPUPool
	poolErr error
	profile *unstructured.Unstructured
}

func (c *profileClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *v1alpha1.GPUPool:
		if c.pool == nil && c.poolErr == nil {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "gpupools"}, key.Name)
		}
		if c.poolErr != nil {
			return c.poolErr
		}
		*o = *c.pool.DeepCopy()
	case *unstructured.Unstructured:
		if c.profile == nil {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "hardwareprofiles"}, key.Name)
		}
		o.Object = c.profile.DeepCopy().Object
	}
	return nil
}

func (c *profileClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	c.profile = obj.(*unstructured.Unstructured).DeepCopy()
	return nil
}

func (c *profileClient) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	c.profile = obj.(*unstructured.Unstructured).DeepCopy()
	return nil
}

func profileReconciler(c *profileClient) (*GPUReservationReconciler, *record.FakeRecorder) {
	rec := record.NewFakeRecorder(16)
	p := &TeamPublisher{}
	p.settings.Store(&Settings{OpenShiftAIProfiles: true})
	return &GPUReservationReconciler{client: c, recorder: rec, teamPublisher: p}, rec
}

func markedReservation() *v1alpha1.GPUReservation {
	return &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "team", UID: "uid-1"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: "p", OpenShiftAI: true},
		Status:     v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseReserved, ClaimName: "gpur-x"},
	}
}

// keep is one reconcile of the profile; the status it changes is stored.
func keep(t *testing.T, r *GPUReservationReconciler, ga *v1alpha1.GPUReservation, ns *corev1.Namespace) string {
	t.Helper()
	r.keepProfile(t.Context(), ga.DeepCopy(), ga, ns)
	if c := meta.FindStatusCondition(ga.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady); c != nil {
		return c.Reason
	}
	return ""
}

// TestKeepProfileReadsPoolAndNamespace: what the controller makes of the
// reservation's pool and namespace. A pool without an object is not open, one
// that cannot be read changes nothing.
func TestKeepProfileReadsPoolAndNamespace(t *testing.T) {
	open := &v1alpha1.GPUPool{Spec: v1alpha1.GPUPoolSpec{OpenShiftAI: true}}
	plain := &corev1.Namespace{}
	labelled := func(k, v string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{k: v}}}
	}
	for _, tt := range []struct {
		name string
		c    *profileClient
		ns   *corev1.Namespace
		want string
	}{
		{"open", &profileClient{pool: open}, plain, v1alpha1.ReasonProfileReady},
		{"the field absent", &profileClient{pool: &v1alpha1.GPUPool{}}, plain, v1alpha1.ReasonProfilePoolNotOpen},
		{"no object", &profileClient{}, plain, v1alpha1.ReasonProfilePoolNotOpen},
		{"no kind", &profileClient{poolErr: &meta.NoKindMatchError{}}, plain, v1alpha1.ReasonProfilePoolNotOpen},
		{"unreadable", &profileClient{poolErr: errors.New("timeout")}, plain, ""},
		{"namespace not read", &profileClient{pool: open}, nil, ""},
		{"Kueue", &profileClient{pool: open}, labelled("kueue.openshift.io/managed", "true"), v1alpha1.ReasonKueueProject},
		{"Kueue off", &profileClient{pool: open}, labelled("kueue.openshift.io/managed", "false"), v1alpha1.ReasonProfileReady},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := profileReconciler(tt.c)
			ga := markedReservation()
			keep(t, r, ga, tt.ns)
			if got := keep(t, r, ga, tt.ns); got != tt.want {
				t.Errorf("reason %q, want %q", got, tt.want)
			}
			if made := tt.c.profile != nil; made != (tt.want == v1alpha1.ReasonProfileReady) {
				t.Errorf("a profile was made: %v", made)
			}
		})
	}
}

// TestProfileNameTakenEvent: a Warning when the name is found taken, not at
// every look at it.
func TestProfileNameTakenEvent(t *testing.T) {
	theirs := &unstructured.Unstructured{}
	theirs.SetGroupVersionKind(hwprofile.GroupVersionKind)
	theirs.SetName("gpur-x")
	c := &profileClient{pool: &v1alpha1.GPUPool{Spec: v1alpha1.GPUPoolSpec{OpenShiftAI: true}}, profile: theirs}
	r, rec := profileReconciler(c)
	ga := markedReservation()
	events := func() []string {
		var out []string
		for len(rec.Events) > 0 {
			out = append(out, <-rec.Events)
		}
		return out
	}
	for range 4 {
		keep(t, r, ga, &corev1.Namespace{})
	}
	if got := events(); len(got) != 1 || !strings.HasPrefix(got[0], "Warning NameTaken a hardware profile gpur-x ") {
		t.Errorf("events %q, want one", got)
	}
	// Free, then taken again: told again.
	c.profile = nil
	if got := keep(t, r, ga, &corev1.Namespace{}); got != v1alpha1.ReasonProfileReady {
		t.Errorf("the name is free: reason %q", got)
	}
	if got := events(); len(got) != 0 {
		t.Errorf("events %q, want none", got)
	}
	c.profile = theirs
	keep(t, r, ga, &corev1.Namespace{})
	keep(t, r, ga, &corev1.Namespace{})
	if got := events(); len(got) != 1 || !slices.ContainsFunc(got, func(e string) bool { return strings.HasPrefix(e, "Warning NameTaken ") }) {
		t.Errorf("events %q, want one", got)
	}
}
