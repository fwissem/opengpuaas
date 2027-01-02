package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// MIGStatus aggregates the install object's status.mig and its condition
// MIGModeMismatch (decision 26, O3) from the setting applied and the
// status.migMode the controller writes on the listed pools' GPUPools. The
// operator is the only writer of the OpenGPUaaS status; the controller gets
// no right on it. Informational: placement detects the mode from the slices.
func MIGStatus(
	setting string,
	listed []string,
	gpuPools []v1alpha1.GPUPool,
	generation int64,
) (*v1alpha1.OpenGPUaaSMIGStatus, metav1.Condition) {
	st := &v1alpha1.OpenGPUaaSMIGStatus{Mode: setting}
	if setting == v1alpha1.MIGModeDynamic {
		st.Note = v1alpha1.MIGTechnologyPreviewNote
	}
	seen := map[string]bool{}
	reason := v1alpha1.MIGReasonAligned
	var mismatched []string
	for _, p := range gpuPools {
		m := p.Status.MIGMode
		if !slices.Contains(listed, p.Name) || m == "" {
			continue
		}
		seen[m] = true
		var r string
		switch {
		case m == v1alpha1.MIGModeMixed:
			r = v1alpha1.MIGReasonMixed
		case (m == v1alpha1.MIGModeStatic || m == v1alpha1.MIGModeDynamic) && m != setting:
			r = v1alpha1.MIGReasonSettingStatic
			if setting == v1alpha1.MIGModeDynamic {
				r = v1alpha1.MIGReasonSettingDynamic
			}
		default:
			continue
		}
		if len(mismatched) == 0 || r == v1alpha1.MIGReasonMixed {
			reason = r
		}
		mismatched = append(mismatched, p.Name)
	}
	switch {
	case seen[v1alpha1.MIGModeMixed] || seen[v1alpha1.MIGModeStatic] && seen[v1alpha1.MIGModeDynamic]:
		st.Detected = v1alpha1.MIGModeMixed
	case seen[v1alpha1.MIGModeStatic]:
		st.Detected = v1alpha1.MIGModeStatic
	case seen[v1alpha1.MIGModeDynamic]:
		st.Detected = v1alpha1.MIGModeDynamic
	case seen[v1alpha1.MIGModeNone]:
		st.Detected = v1alpha1.MIGModeNone
	}
	c := metav1.Condition{Type: v1alpha1.ConditionMIGModeMismatch, Status: metav1.ConditionFalse, Reason: reason,
		ObservedGeneration: generation,
		Message:            fmt.Sprintf("the cluster is set to %s MIG and no listed pool's driver disagrees", setting)}
	if len(mismatched) > 0 {
		slices.Sort(mismatched)
		c.Status = metav1.ConditionTrue
		c.Message = fmt.Sprintf("the cluster is set to %s MIG but the drivers of the pools %s publish otherwise: "+
			"no new reservation on them until an administrator aligns the setting or the driver "+
			"(see each GPUPool's condition MIGModeMismatch). "+
			"Reservations already running are not affected.", setting, strings.Join(mismatched, ", "))
	}
	return st, c
}

// setMIGStatus writes status.mig and the condition MIGModeMismatch from the
// applied spec and the GPUPools. A failed list keeps what the status holds.
func (r *Reconciler) setMIGStatus(ctx context.Context, cr *v1alpha1.OpenGPUaaS) {
	if cr.Status.AppliedSpec == nil {
		return
	}
	s := FromSpec(*cr.Status.AppliedSpec, r.Images)
	var list v1alpha1.GPUPoolList
	if err := r.Kube.List(ctx, &list); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list GPUPools for status.mig; keeping it as it is")
		return
	}
	st, c := MIGStatus(s.MIGMode, s.Pools, list.Items, cr.Generation)
	cr.Status.MIG = st
	meta.SetStatusCondition(&cr.Status.Conditions, c)
}
