package portal

import (
	"context"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
)

// The user's part of the OpenShift AI option (docs/architecture.md, decision
// 127): a box on Reserve and one line on My reservations. The option and the
// pools it works with stay an administrator's, outside the portal.

// openShiftAIOn tells whether the option works, by the policy parameters data
// read with err; not known is off.
func openShiftAIOn(data map[string]string, err error) bool {
	on, bad := hwprofile.ParseProfiles(data[hwprofile.ParamProfiles])
	return err == nil && bad == nil && on
}

// notOpenToAI says why the request of p may not be marked for OpenShift AI,
// "" when it may; open are the pools that may. It reads the pool now: the
// form's box may be old or made by hand.
func (s *Server) notOpenToAI(ctx context.Context, facts *teamFacts, p *assignPage, open []string) (string, error) {
	if !openShiftAIOn(facts.data, facts.dataErr) {
		return "OpenShift AI support is off. Reserve without it.", nil
	}
	var pool v1alpha1.GPUPool
	if err := s.kube.Get(ctx, client.ObjectKey{Name: p.Pool}, &pool); err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if pool.Spec.OpenShiftAI {
		return "", nil
	}
	why := "Pool " + p.PoolTitle + " is not open to OpenShift AI. "
	if len(open) == 0 {
		return why + "Reserve without it.", nil
	}
	return why + "Choose a size of " + strings.Join(open, " or ") + `, or clear the box "Use with OpenShift AI".`, nil
}

// aiLine is where a marked reservation stands with OpenShift AI. Profile is
// the hardware profile to choose, when OpenShift AI offers it.
type aiLine struct{ Text, Profile string }

// openShiftAILine words the condition OpenShiftAIReady of a, whose pool is
// titled pool; nil when a is not marked or was refused. The controller's
// message is not shown: it names the pool by its object.
func openShiftAILine(a *v1alpha1.GPUReservation, pool string) *aiLine {
	if !a.Spec.OpenShiftAI || a.Status.Phase == v1alpha1.PhaseFailed {
		return nil
	}
	const keeps = " You keep the GPU, and running work goes on."
	c := meta.FindStatusCondition(a.Status.Conditions, v1alpha1.ConditionOpenShiftAIReady)
	switch {
	case c == nil:
		return &aiLine{Text: "The hardware profile is being prepared. This takes a moment."}
	case c.Status == metav1.ConditionTrue:
		return &aiLine{Text: "Offered. In OpenShift AI, choose the hardware profile", Profile: "GPU reservation " + a.Name}
	case c.Status != metav1.ConditionFalse:
		return &aiLine{Text: "Not offered now."}
	}
	text := "Not offered now."
	switch c.Reason {
	case v1alpha1.ReasonProfilePending:
		text = "The hardware profile is being prepared. This takes a moment."
	case v1alpha1.ReasonProfileNotReserved:
		text = "Offered as soon as the reservation has its GPU."
	case v1alpha1.ReasonProfileEnded:
		text = "The reservation has ended, so OpenShift AI no longer offers it."
	case v1alpha1.ReasonOptionOff:
		text = "OpenShift AI support is off: ask your administrator." + keeps
	case v1alpha1.ReasonProfilePoolNotOpen:
		text = "Not offered now. Pool " + pool + " is not open to OpenShift AI: ask your administrator." + keeps
	case v1alpha1.ReasonKueueProject:
		text = "Kueue manages this project, so OpenShift AI lists only its queues. Use the GPU in a pod, or reserve in a project without Kueue."
	case v1alpha1.ReasonProfileNameTaken:
		text = "This project already has another hardware profile with that name. Ask your administrator to delete it."
	case v1alpha1.ReasonProfileWriteFailed:
		text = "OpenShift AI does not accept the hardware profile now. This is tried again by itself."
	}
	return &aiLine{Text: text}
}
