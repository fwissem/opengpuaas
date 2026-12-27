package operator

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestOperatorAggregatesMIGStatus: the install object's status.mig is the
// setting applied and what the listed pools' drivers publish, read from each
// GPUPool's status.migMode (the controller writes it; the operator has no
// other source and gives the controller no right on the OpenGPUaaS). The
// condition MIGModeMismatch is True when a listed pool's driver disagrees
// with the setting or publishes both; a pool outside the list is ignored.
func TestOperatorAggregatesMIGStatus(t *testing.T) {
	pool := func(name, mode string) v1alpha1.GPUPool {
		return v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1alpha1.GPUPoolStatus{MIGMode: mode}}
	}
	listed := []string{"a", "b", "c"}
	for _, tt := range []struct {
		name              string
		setting           string
		pools             []v1alpha1.GPUPool
		detected          string
		mismatch          bool
		reason, inMessage string
		note              bool
	}{
		{name: "nothing read yet", setting: "Static", detected: "", reason: v1alpha1.MIGReasonAligned},
		{name: "static everywhere, whole GPUs beside", setting: "Static",
			pools: []v1alpha1.GPUPool{pool("a", "Static"), pool("b", "Static"), pool("c", "None")}, detected: "Static", reason: v1alpha1.MIGReasonAligned},
		{name: "whole GPUs only", setting: "Dynamic", pools: []v1alpha1.GPUPool{pool("c", "None")}, detected: "None", reason: v1alpha1.MIGReasonAligned, note: true},
		{name: "static setting, dynamic drivers", setting: "Static",
			pools: []v1alpha1.GPUPool{pool("a", "Dynamic"), pool("b", "Dynamic"), pool("c", "None")}, detected: "Dynamic",
			mismatch: true, reason: v1alpha1.MIGReasonSettingStatic, inMessage: "a, b"},
		{name: "dynamic setting, static driver", setting: "Dynamic",
			pools: []v1alpha1.GPUPool{pool("a", "Static")}, detected: "Static", mismatch: true, reason: v1alpha1.MIGReasonSettingDynamic, inMessage: "a", note: true},
		{name: "drivers that disagree", setting: "Static",
			pools: []v1alpha1.GPUPool{pool("a", "Static"), pool("b", "Dynamic")}, detected: "Mixed", mismatch: true, reason: v1alpha1.MIGReasonSettingStatic, inMessage: "b"},
		{name: "a mixed driver", setting: "Dynamic",
			pools: []v1alpha1.GPUPool{pool("a", "Dynamic"), pool("b", "Mixed")}, detected: "Mixed", mismatch: true, reason: v1alpha1.MIGReasonMixed, inMessage: "b", note: true},
		{name: "a pool outside the list", setting: "Static",
			pools: []v1alpha1.GPUPool{pool("a", "Static"), pool("x", "Dynamic")}, detected: "Static", reason: v1alpha1.MIGReasonAligned},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st, c := MIGStatus(tt.setting, listed, tt.pools, 4)
			if st.Mode != tt.setting || st.Detected != tt.detected {
				t.Errorf("status.mig = %+v, want mode %s detected %q", st, tt.setting, tt.detected)
			}
			if (st.Note == v1alpha1.MIGTechnologyPreviewNote) != tt.note || (st.Note != "" && !tt.note) {
				t.Errorf("note = %q, want the Technology Preview wording: %v", st.Note, tt.note)
			}
			want := metav1.ConditionFalse
			if tt.mismatch {
				want = metav1.ConditionTrue
			}
			if c.Type != v1alpha1.ConditionMIGModeMismatch || c.Status != want || c.Reason != tt.reason || c.ObservedGeneration != 4 {
				t.Errorf("condition = %+v, want %s %s at generation 4", c, want, tt.reason)
			}
			if !strings.Contains(c.Message, tt.inMessage) {
				t.Errorf("message %q does not name %q", c.Message, tt.inMessage)
			}
		})
	}
}
