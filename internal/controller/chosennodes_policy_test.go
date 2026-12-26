package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	celconfig "k8s.io/apiserver/pkg/apis/cel"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
)

const (
	chosenNodeDenial = "not one of the nodes chosen for the pool"
	affinityDenial   = "a required node affinity whose terms each name one node"
)

// nodeTerm names the nodes as a term of a node selector; with none it is empty.
func nodeTerm(names ...string) corev1.NodeSelectorTerm {
	if len(names) == 0 {
		return corev1.NodeSelectorTerm{}
	}
	return corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{
		{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: names}}}
}

// chosenClaim is a claim of the controller made for the nodes, and the same one
// allocated with these terms; nil terms: allocated without a node.
func chosenClaim(nodes *string, terms []corev1.NodeSelectorTerm) (before, after *resourcev1.ResourceClaim) {
	before = &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "gpur-x", Labels: map[string]string{LabelPartOf: PartOfValue}}}
	if nodes != nil {
		before.Annotations = map[string]string{AnnotationNodes: *nodes}
	}
	after = before.DeepCopy()
	after.Status.Allocation = &resourcev1.AllocationResult{}
	if terms != nil {
		after.Status.Allocation.NodeSelector = &corev1.NodeSelector{NodeSelectorTerms: terms}
	}
	return before, after
}

// TestChosenNodeClaims: the claim of a pool of chosen nodes is allocated on one
// of its nodes or not at all, whichever pod it is allocated for. The list is
// the one of the stored claim, not the one the write brings.
func TestChosenNodeClaims(t *testing.T) {
	policy := newCELPolicy(t, basePolicy(t, "chosen-node-claims"))
	list := new("n1,n2")
	byLabel := nodeTerm("n1")
	byLabel.MatchExpressions = []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpExists}}
	twoFields := nodeTerm("n1")
	twoFields.MatchFields = append(twoFields.MatchFields, twoFields.MatchFields[0])
	otherKey, notIn := nodeTerm("n1"), nodeTerm("n1")
	otherKey.MatchFields[0].Key = "metadata.namespace"
	notIn.MatchFields[0].Operator = corev1.NodeSelectorOpNotIn
	terms := func(t ...corev1.NodeSelectorTerm) []corev1.NodeSelectorTerm { return t }
	for _, tt := range []struct {
		name            string
		list            *string
		terms           []corev1.NodeSelectorTerm
		judged, refused bool
	}{
		{"a listed node", list, terms(nodeTerm("n1")), true, false},
		{"the other listed node", list, terms(nodeTerm("n2")), true, false},
		{"two terms, both listed", list, terms(nodeTerm("n1"), nodeTerm("n2")), true, false},
		{"another node", list, terms(nodeTerm("n3")), true, true},
		{"part of a listed name", list, terms(nodeTerm("n")), true, true},
		{"the list as a name", list, terms(nodeTerm("n1,n2")), true, true},
		{"one term listed, one not", list, terms(nodeTerm("n1"), nodeTerm("n3")), true, true},
		{"one term with two names", list, terms(nodeTerm("n1", "n2")), true, true},
		{"an empty term", list, terms(nodeTerm()), true, true},
		{"no term", list, terms(), true, true},
		{"no node", list, nil, true, true},
		{"by label too", list, terms(byLabel), true, true},
		{"by label only", list, terms(corev1.NodeSelectorTerm{MatchExpressions: byLabel.MatchExpressions}), true, true},
		{"two fields", list, terms(twoFields), true, true},
		{"another field", list, terms(otherKey), true, true},
		{"not in", list, terms(notIn), true, true},
		{"an empty list", new(""), terms(nodeTerm("n1")), true, true},
		{"no list", nil, terms(nodeTerm("n3")), false, false},
		{"no list and no node", nil, nil, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before, after := chosenClaim(tt.list, tt.terms)
			judged, refusals, _ := policy.judge(t, map[string]any{"object": celObject(t, after), "oldObject": celObject(t, before)})
			if judged != tt.judged || (len(refusals) > 0) != tt.refused {
				t.Errorf("judged %t, refused %q; want judged %t, refused %t", judged, refusals, tt.judged, tt.refused)
			}
			for _, r := range refusals {
				if !strings.Contains(r, chosenNodeDenial) {
					t.Errorf("message %q", r)
				}
			}
		})
	}

	t.Run("the list the write brings", func(t *testing.T) {
		before, after := chosenClaim(list, terms(nodeTerm("n3")))
		after.Annotations[AnnotationNodes] = "n3"
		if _, refusals, _ := policy.judge(t, map[string]any{"object": celObject(t, after), "oldObject": celObject(t, before)}); len(refusals) == 0 {
			t.Error("allocated on a node that only the write itself lists")
		}
		after.Annotations = nil
		if judged, refusals, _ := policy.judge(t, map[string]any{"object": celObject(t, after), "oldObject": celObject(t, before)}); !judged || len(refusals) == 0 {
			t.Error("allocated on another node by taking the list off in the same write")
		}
	})
	t.Run("other writes", func(t *testing.T) {
		before, after := chosenClaim(list, terms(nodeTerm("n3")))
		consumed := after.DeepCopy()
		consumed.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{{Resource: "pods", Name: "p", UID: "u"}}
		for name, w := range map[string][2]*resourcev1.ResourceClaim{"a consumer of an allocated claim": {after, consumed}, "the release": {after, before}, "not allocated": {before, before}} {
			if judged, _, _ := policy.judge(t, map[string]any{"object": celObject(t, w[1]), "oldObject": celObject(t, w[0])}); judged {
				t.Errorf("%s is judged", name)
			}
		}
	})
	t.Run("the longest list", func(t *testing.T) {
		names := longNames(256)
		before, after := chosenClaim(new(nodesText(names)), terms(nodeTerm(names[255])))
		_, refusals, cost := policy.judge(t, map[string]any{"object": celObject(t, after), "oldObject": celObject(t, before)})
		if len(refusals) != 0 || cost > celconfig.PerCallLimit/2 {
			t.Errorf("refused %q at a cost of %d, want admitted within half of %d", refusals, cost, celconfig.PerCallLimit)
		}
		t.Logf("cost %d", cost)
	})
}

// TestChosenNodeClaimsFailsClosed: without a parameter there is nothing the API
// server might fail to read, so an error refuses; and only the controller's
// claims, by their label, ever come to the policy.
func TestChosenNodeClaimsFailsClosed(t *testing.T) {
	spec := basePolicy(t, "chosen-node-claims")
	if spec.ParamKind != nil || spec.FailurePolicy == nil || *spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("paramKind %v, failurePolicy %v; want none and Fail", spec.ParamKind, spec.FailurePolicy)
	}
	if s := spec.MatchConstraints.ObjectSelector; s == nil || len(s.MatchLabels) != 1 || s.MatchLabels[LabelPartOf] != PartOfValue {
		t.Errorf("object selector %v, want the controller's label", s)
	}
}

// affinityShapes are node affinities of the controller's pod and whether it may
// have them.
func affinityShapes() map[string]struct {
	affinity *corev1.Affinity
	admitted bool
} {
	type shape = struct {
		affinity *corev1.Affinity
		admitted bool
	}
	required := func(terms ...corev1.NodeSelectorTerm) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms}}}
	}
	change := func(f func(*corev1.Affinity)) *corev1.Affinity {
		a := required(nodeTerm("n1"))
		f(a)
		return a
	}
	term := func(a *corev1.Affinity) *corev1.NodeSelectorTerm {
		return &a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0]
	}
	podTerm := corev1.PodAffinityTerm{TopologyKey: "kubernetes.io/hostname"}
	return map[string]shape{
		"none":                {nil, true},
		"one node":            {nodeAffinity([]string{"n1"}), true},
		"two nodes":           {nodeAffinity([]string{"n1", "n2"}), true},
		"empty":               {&corev1.Affinity{}, false},
		"empty node affinity": {&corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{}}, false},
		"no term":             {required(), false},
		"an empty term":       {required(nodeTerm("n1"), nodeTerm()), false},
		"two names in a term": {required(nodeTerm("n1", "n2")), false},
		"by label":            {required(corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "k", Operator: corev1.NodeSelectorOpExists}}}), false},
		"by name and label": {change(func(a *corev1.Affinity) {
			term(a).MatchExpressions = []corev1.NodeSelectorRequirement{{Key: "k", Operator: corev1.NodeSelectorOpExists}}
		}), false},
		"not that node": {change(func(a *corev1.Affinity) { term(a).MatchFields[0].Operator = corev1.NodeSelectorOpNotIn }), false},
		"another field": {change(func(a *corev1.Affinity) { term(a).MatchFields[0].Key = "metadata.uid" }), false},
		"preferred too": {change(func(a *corev1.Affinity) {
			a.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = []corev1.PreferredSchedulingTerm{{Weight: 1, Preference: nodeTerm("n1")}}
		}), false},
		"pod affinity too": {change(func(a *corev1.Affinity) {
			a.PodAffinity = &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{podTerm}}
		}), false},
		"pod anti-affinity too": {change(func(a *corev1.Affinity) {
			a.PodAntiAffinity = &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{podTerm}}
		}), false},
	}
}

// TestAllocationPodAffinityPolicy: of all affinities the controller's pod may
// have the one nodeAffinity builds, which only takes nodes away from it.
func TestAllocationPodAffinityPolicy(t *testing.T) {
	policy := newCELPolicy(t, basePolicy(t, "controller-restrictions-pods"))
	judge := func(t *testing.T, a *corev1.Affinity) ([]string, uint64) {
		t.Helper()
		ga := &v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "r", UID: "u"}}
		pod := buildAllocationPod(ga, "gpur-r", "example.invalid/opengpuaas:latest", nil)
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ga, v1alpha1.GroupVersion.WithKind("GPUReservation"))}
		pod.Spec.Affinity = a
		_, refusals, cost := policy.judge(t, map[string]any{
			"object":          celObject(t, pod),
			"request":         map[string]any{"operation": "CREATE", "namespace": "team-a", "userInfo": map[string]any{"username": "system:serviceaccount:opengpuaas:opengpuaas-controller"}},
			"namespaceObject": map[string]any{"metadata": map[string]any{"labels": map[string]any{"opengpuaas.io/team": "a"}}},
		})
		return refusals, cost
	}
	for name, s := range affinityShapes() {
		t.Run(name, func(t *testing.T) {
			refusals, _ := judge(t, s.affinity)
			if s.admitted != (len(refusals) == 0) || !s.admitted && !strings.Contains(strings.Join(refusals, ";"), affinityDenial) {
				t.Errorf("refused %q, want admitted %t", refusals, s.admitted)
			}
		})
	}
	refusals, cost := judge(t, nodeAffinity(longNames(256)))
	if len(refusals) != 0 || cost > celconfig.PerCallLimit/2 {
		t.Errorf("256 long names: refused %q at a cost of %d", refusals, cost)
	}
}

// TestLongerOnANodeThatLeft: with a list, a reservation that holds a card is
// made longer only on a node that is in it. Another pool, a pool of every node,
// a request that holds nothing, and what shortens or releases are left alone.
func TestLongerOnANodeThatLeft(t *testing.T) {
	var spec admissionregistrationv1.ValidatingAdmissionPolicySpec
	for _, u := range operator.PoolClosing() {
		if u.GetKind() == "ValidatingAdmissionPolicy" {
			var p admissionregistrationv1.ValidatingAdmissionPolicy
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &p); err != nil {
				t.Fatal(err)
			}
			spec = p.Spec
		}
	}
	policy := newCELPolicy(t, &spec)
	class := acceptedClass("p", 2, "n1", "n2")
	every := acceptedClass("p", 2)
	never := acceptedClass("p", 1, "n1")
	never.Status = v1alpha1.GPUPoolClassStatus{}
	other := acceptedClass("q", 1, "n1")
	const hour = time.Hour
	for _, tt := range []struct {
		name         string
		class        *v1alpha1.GPUPoolClass
		device, node string
		from, to     time.Duration
		refused      bool
	}{
		{"on a listed node", class, "d", "n2", hour, 2 * hour, false},
		{"on a node that left", class, "d", "n3", hour, 2 * hour, true},
		{"on a node not known", class, "d", "", hour, 2 * hour, true},
		{"holding nothing", class, "", "", hour, 2 * hour, false},
		{"every node", every, "d", "n3", hour, 2 * hour, false},
		{"every node, not known", every, "d", "", hour, 2 * hour, false},
		{"nothing accepted: the controller's to hold", never, "d", "n1", hour, 2 * hour, false},
		{"the class of another pool", other, "d", "n3", hour, 2 * hour, false},
		{"shorter", class, "d", "n3", 2 * hour, hour, false},
		{"as long", class, "d", "n3", hour, hour, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Pool: "p", Duration: &metav1.Duration{Duration: tt.from}},
				Status: v1alpha1.GPUReservationStatus{Device: tt.device, Node: tt.node}}
			after := before.DeepCopy()
			after.Spec.Duration.Duration = tt.to
			_, refusals, _ := policy.judge(t, map[string]any{"object": celObject(t, after), "oldObject": celObject(t, before), "params": celObject(t, tt.class),
				"request": map[string]any{"operation": "UPDATE"}})
			if (len(refusals) > 0) != tt.refused || tt.refused && !strings.Contains(refusals[0], nodeLeftHold) {
				t.Errorf("refused %q, want %t", refusals, tt.refused)
			}
		})
	}
	t.Run("a new request", func(t *testing.T) {
		ga := &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Pool: "p", Duration: &metav1.Duration{Duration: hour}}}
		if _, refusals, _ := policy.judge(t, map[string]any{"object": celObject(t, ga), "params": celObject(t, class), "request": map[string]any{"operation": "CREATE"}}); len(refusals) != 0 {
			t.Errorf("refused %q", refusals)
		}
	})
	t.Run("the longest list", func(t *testing.T) {
		names := longNames(256)
		ga := &v1alpha1.GPUReservation{Spec: v1alpha1.GPUReservationSpec{Pool: "p", Duration: &metav1.Duration{Duration: hour}},
			Status: v1alpha1.GPUReservationStatus{Device: "d", Node: names[slices.Index(names, slices.Max(names))]}}
		longer := ga.DeepCopy()
		longer.Spec.Duration.Duration = 2 * hour
		_, refusals, cost := policy.judge(t, map[string]any{"object": celObject(t, longer), "oldObject": celObject(t, ga), "params": celObject(t, acceptedClass("p", 1, names...)),
			"request": map[string]any{"operation": "UPDATE"}})
		if len(refusals) != 0 || cost > celconfig.PerCallLimit/2 {
			t.Errorf("refused %q at a cost of %d", refusals, cost)
		}
	})
}
