package operator

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
)

// onePass is one reconcile of the option, not the two of runOption.
func onePass(r *Reconciler, cr *v1alpha1.OpenGPUaaS, on bool) (ctrl.Result, metav1.Condition) {
	spec := customSpec()
	spec.OpenShiftAI.Enabled = on
	res := r.openShiftAI(context.Background(), cr, FromSpec(spec, Images{}), ctrl.Result{RequeueAfter: resyncPeriod})
	c := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartOpenShiftAI))
	if c == nil {
		return res, metav1.Condition{}
	}
	return res, *c
}

// TestOfferedProfilesOutOfTime: no answer to the second page is an error that
// says so, and all pages have one limit of time together. The status shows this
// error, and never the address of the request.
func TestOfferedProfilesOutOfTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newAIKube()
		k.blank, k.countTo, k.noCount = claimPage, claimPage, errHangs
		began := time.Now()
		offered, err := (&Reconciler{Kube: k}).offeredProfiles(t.Context(), optionRemoval{})
		if offered != "" || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "within its limit of time") || time.Since(began) != usesLimit || showsRequest(err.Error()) {
			t.Errorf("%q, %v after %s", offered, err, time.Since(began))
		}
		k.noCount = noAnswer(io.ErrUnexpectedEOF)
		if _, err := (&Reconciler{Kube: k}).offeredProfiles(t.Context(), optionRemoval{}); !errors.Is(err, io.ErrUnexpectedEOF) || showsRequest(err.Error()) {
			t.Errorf("the connection broke: %v", err)
		}
	})
}

// TestOpenShiftAIProfilesGoFirst: a profile that OpenShift AI still offers
// while no helper attaches a GPU starts workloads without one, in silence. So
// the profiles are switched off first, and as long as one reservation names
// its profile the helper, its webhook, the policies and the controller's
// right stay. A policy that no longer fits is the exception: it could refuse
// every workload, so it goes at once, and the right alone waits.
func TestOpenShiftAIProfilesGoFirst(t *testing.T) {
	all := kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)
	for name, tc := range map[string]struct {
		on     bool
		change func(k *aiKube, r *Reconciler)
		reason string // once the profiles are off
	}{
		"off":     {false, func(*aiKube, *Reconciler) {}, ""},
		"gone":    {true, func(_ *aiKube, r *Reconciler) { r.Discovery = kindsServed() }, ReasonOpenShiftAINotFound},
		"too old": {true, func(k *aiKube, _ *Reconciler) { k.dsc = []string{"3.4.0"} }, ReasonOpenShiftAITooOld},
	} {
		k := newAIKube()
		r, cr := aiReconciler(k, all), readyCR()
		onePass(r, cr, true)
		tc.change(k, r)
		waits := func(when, reason, message string) {
			t.Helper()
			res, c := onePass(r, cr, tc.on)
			if c.Reason != reason || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, message) || res.RequeueAfter > waitAssignment {
				t.Errorf("%s, %s: condition %+v, %+v", name, when, c, res)
			}
			if n := len(k.optional()); n != optionObjects || k.profilesOn() {
				t.Errorf("%s, %s: %d objects, want %d; profiles on %v", name, when, n, optionObjects, k.profilesOn())
			}
		}
		// Nobody asks whether a profile is offered before none can be any more:
		// no reservation names one here, and still nothing goes.
		k.behind = 2
		waits("the API server does not know the closed fence yet", ReasonDisablingProfiles, "does not refuse new offers")
		waits("nor now", ReasonDisablingProfiles, "does not refuse new offers")
		k.unasked = apierrors.NewForbidden(schema.GroupResource{Resource: "hardwareprofiles"}, "opengpuaas-switch-probe", errors.New("no right"))
		waits("another refusal proves nothing", ReasonDisablingProfiles, "refused the question")
		waits("and is told", ReasonDisablingProfiles, "no right")
		k.unasked = nil
		k.unmarked = true
		waits("offered for a reservation without the mark", ReasonDisablingProfiles, "team-a/gpur-late")
		k.unmarked = false
		k.named = 2
		waits("two profiles", ReasonDisablingProfiles, "2 ")
		waits("still two profiles", ReasonDisablingProfiles, "2 ")
		right := k.objs[profileRight]
		delete(k.objs, profileRight)
		if _, c := onePass(r, cr, tc.on); c.Reason != ReasonDisablingProfiles || !strings.Contains(c.Message, profileRight+" is missing") || !strings.Contains(c.Message, "on and off again") {
			t.Errorf("%s, the controller has lost its right: %+v", name, c)
		}
		k.objs[profileRight] = right
		k.named, k.noCount = 0, errors.New("timeout")
		waits("they cannot be counted", "RemoveFailed", "timeout")
		// A page that has none says nothing of the next one.
		k.noCount, k.blank, k.named = nil, 2*claimPage, 1
		waits("named on the last page", ReasonDisablingProfiles, "1 hardware")
		k.named, k.unmarked = 0, true
		waits("offered on the last page", ReasonDisablingProfiles, "team-a/gpur-late")
		k.noCount, k.countTo = errors.New("timeout"), claimPage
		waits("the second page cannot be read", "RemoveFailed", "timeout")
		k.noCount = apierrors.NewResourceExpired("the continue token is too old")
		waits("the second page has expired", "RemoveFailed", "too old")
		k.noCount = apierrors.NewNotFound(schema.GroupResource{Resource: "gpureservations"}, "")
		waits("the second page is not found", "RemoveFailed", "not found")
		k.unmarked, k.blank, k.noCount, k.countTo = false, 0, nil, 0
		if _, c := onePass(r, cr, tc.on); c.Reason != tc.reason || len(k.optional()) > 0 {
			t.Errorf("%s: reason %q, want %q; left %v", name, c.Reason, tc.reason, k.optional())
		}
	}

	// On again before the last profile went: nothing was removed, all is on,
	// and the fence is open again.
	k := newAIKube()
	r, cr := aiReconciler(k, all), readyCR()
	onePass(r, cr, true)
	k.named = 1
	onePass(r, cr, false)
	if err := k.TryCreate(context.Background(), hwprofile.Probe()); err == nil {
		t.Error("the fence was not closed")
	}
	if _, c := onePass(r, cr, true); c.Status != metav1.ConditionTrue || !k.profilesOn() {
		t.Errorf("on again: %+v, profiles on %v", c, k.profilesOn())
	}
	if err := k.TryCreate(context.Background(), hwprofile.Probe()); err != nil {
		t.Errorf("on again, and the fence is closed: %v", err)
	}

	// A policy in force that no longer fits goes at once, whatever is known of
	// the profiles: they are still offered, or nobody can tell.
	want := []string{
		"ClusterRole/" + profileRole, "ClusterRoleBinding/" + profileRole,
		"ValidatingAdmissionPolicy/" + profileFence, "ValidatingAdmissionPolicyBinding/" + profileFence,
	}
	for name, tc := range map[string]struct{ set, clear func(k *aiKube) }{
		"one profile left": {func(k *aiKube) { k.named = 1 }, func(k *aiKube) { k.named = 0 }},
		"one turns up":     {func(k *aiKube) { k.late = 1 }, func(k *aiKube) { k.named = 0 }},
		"the question fails": {
			func(k *aiKube) { k.unasked = apierrors.NewInternalError(errors.New("failed calling webhook")) },
			func(k *aiKube) { k.unasked = nil },
		},
		"the reservations cannot be read": {func(k *aiKube) { k.noCount = errors.New("timeout") }, func(k *aiKube) { k.noCount = nil }},
		"their second page cannot be read": {
			func(k *aiKube) { k.blank, k.countTo, k.noCount = claimPage, claimPage, errors.New("timeout") },
			func(k *aiKube) { k.noCount = nil },
		},
	} {
		k := newAIKube()
		r, cr := aiReconciler(k, all), readyCR()
		onePass(r, cr, true)
		k.warn = "openshift-ai-workbenches"
		tc.set(k)
		for range 2 {
			if _, c := onePass(r, cr, true); c.Reason != ReasonExpressionError || k.profilesOn() {
				t.Errorf("a policy that does not fit, %s: %+v, profiles on %v", name, c, k.profilesOn())
			}
			if left := k.optional(); !slices.Equal(left, want) {
				t.Errorf("a policy that does not fit, %s: left %v, want the controller's right and its fence", name, left)
			}
		}
		tc.clear(k)
		if _, c := onePass(r, cr, true); c.Reason != ReasonExpressionError || len(k.optional()) > 0 {
			t.Errorf("a policy that does not fit, no more %s: %+v, %v", name, c, k.optional())
		}
	}

	// A profile that another API server let through turns up during the
	// removal: the controller keeps its right, and takes it back; the policies
	// stay meanwhile, and refuse a workload that would start without its GPU.
	k = newAIKube()
	r, cr = aiReconciler(k, all), readyCR()
	onePass(r, cr, true)
	want = slices.DeleteFunc(k.optional(), func(key string) bool { return key == "MutatingWebhookConfiguration/"+OpenShiftAIName })
	k.late = 1
	for range 2 {
		if _, c := onePass(r, cr, false); c.Reason != ReasonDisablingProfiles || !strings.HasPrefix(c.Message, "the option is off; 1 ") {
			t.Errorf("a profile that turned up: %+v", c)
		}
		if left := k.optional(); !slices.Equal(left, want) {
			t.Errorf("a profile that turned up: left %v, want all but the webhook", left)
		}
	}
	k.named = 0
	if _, c := onePass(r, cr, false); c.Reason != "" || len(k.optional()) > 0 {
		t.Errorf("once it is disabled: %+v, %v", c, k.optional())
	}
	// The right went before the fence that narrows it.
	right, fence := slices.Index(k.order, "-ClusterRoleBinding/"+profileRole), slices.Index(k.order, "-ValidatingAdmissionPolicyBinding/"+profileFence)
	if right < 0 || fence < right {
		t.Errorf("the order of the removal: %v", k.order)
	}
}

type unreadableParams struct{ *aiKube }

func (k unreadableParams) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	if _, ok := obj.(*corev1.ConfigMap); ok {
		return errors.New("timeout")
	}
	return k.aiKube.Get(ctx, key, obj)
}

// TestProfilesSwitchIsKept: the application is applied on every pass, before
// the option; it keeps the switch as it is, or each pass would disable and
// enable every profile. With the option off it is off at once, and a switch
// that cannot be read is not off.
func TestProfilesSwitchIsKept(t *testing.T) {
	k := newAIKube()
	r, cr := aiReconciler(k, kindsServed(notebookGVK, isvcGVK, profileGVK, dscGVK)), readyCR()
	on, off := FromSpec(optionOn(customSpec()), Images{}), FromSpec(customSpec(), Images{})
	switched := func(s Settings) bool {
		t.Helper()
		got, err := r.applicationSettings(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		want, err := Render(got)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(want[PartOpenShiftAI]); n > 0 {
			t.Errorf("the application renders %d objects of the option", n)
		}
		v, _, _ := unstructured.NestedString(want.Find("ConfigMap", PolicyParamsConfigMap).Object, "data", hwprofile.ParamProfiles)
		return v == "true"
	}
	if switched(on) {
		t.Error("on before the option is installed")
	}
	onePass(r, cr, true)
	if !switched(on) {
		t.Error("the application switches the profiles off again")
	}
	if switched(off) {
		t.Error("on although the option is off")
	}
	r.Kube = unreadableParams{k}
	if _, err := r.applicationSettings(context.Background(), on); err == nil {
		t.Error("a switch that cannot be read counts as off")
	}
	if _, err := r.applicationSettings(context.Background(), off); err != nil {
		t.Errorf("off needs no read: %v", err)
	}
}
