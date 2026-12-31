package inventory

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestStaysOff (decision 90, (7)): only a DaemonSet whose every required node
// affinity term excludes a node at whole cards keeps its plugin off it. A
// rule that would do the same in another way counts as missing.
func TestStaysOff(t *testing.T) {
	const stack = v1alpha1.LabelGPUStack
	req := func(key string, op corev1.NodeSelectorOperator, values ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: key, Operator: op, Values: values}
	}
	term := func(r ...corev1.NodeSelectorRequirement) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: r}
	}
	rule := req(stack, corev1.NodeSelectorOpNotIn, v1alpha1.GPUStackWhole)
	other := req("nvidia.com/gpu.present", corev1.NodeSelectorOpIn, "true")
	tests := []struct {
		name  string
		terms []corev1.NodeSelectorTerm
		want  bool
	}{
		{"the rule of the guide", []corev1.NodeSelectorTerm{term(rule)}, true},
		{"beside another expression", []corev1.NodeSelectorTerm{term(other, rule)}, true},
		{"among other values", []corev1.NodeSelectorTerm{term(req(stack, corev1.NodeSelectorOpNotIn, "x", "whole"))}, true},
		{"the label absent", []corev1.NodeSelectorTerm{term(req(stack, corev1.NodeSelectorOpDoesNotExist))}, true},
		{"in every term", []corev1.NodeSelectorTerm{term(other, rule), term(rule)}, true},
		{"in one term of two", []corev1.NodeSelectorTerm{term(rule), term(other)}, false},
		{"no term", nil, false},
		{"an empty term", []corev1.NodeSelectorTerm{{}}, false},
		{"another value", []corev1.NodeSelectorTerm{term(req(stack, corev1.NodeSelectorOpNotIn, "Whole"))}, false},
		{"another key", []corev1.NodeSelectorTerm{term(req("example.com/gpu-stack", corev1.NodeSelectorOpNotIn, "whole"))}, false},
		{"In another value", []corev1.NodeSelectorTerm{term(req(stack, corev1.NodeSelectorOpIn, "dra"))}, false},
		{"In whole", []corev1.NodeSelectorTerm{term(req(stack, corev1.NodeSelectorOpIn, "whole"))}, false},
		{"Exists", []corev1.NodeSelectorTerm{term(req(stack, corev1.NodeSelectorOpExists))}, false},
		{"matchFields only", []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{rule}}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := &appsv1.DaemonSet{}
			ds.Spec.Template.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: tt.terms}}}
			if got := StaysOff(ds); got != tt.want {
				t.Errorf("StaysOff = %v, want %v", got, tt.want)
			}
		})
	}
	ds := &appsv1.DaemonSet{}
	for _, a := range []*corev1.Affinity{nil, {}, {NodeAffinity: &corev1.NodeAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 100, Preference: term(rule)}}}}} {
		ds.Spec.Template.Spec.Affinity = a
		if StaysOff(ds) {
			t.Errorf("StaysOff without a required term: %+v", a)
		}
	}
	ds.Spec.Template.Spec.NodeSelector = map[string]string{stack: "dra"}
	if StaysOff(ds) {
		t.Error("a plain node selector counts as the rule")
	}
}
