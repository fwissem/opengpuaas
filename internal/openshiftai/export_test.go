package openshiftai

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Write is a case of the tables for the tests that run it through an API
// server (apiserver_test.go), in a namespace of its own.
type Write struct {
	Name      string
	Namespace string
	New, Old  *unstructured.Unstructured // Old is nil on a create
	// Reservations are what the helper reads in the namespace.
	Reservations []Reservation
	// PolicyRefuses is the answer with the helper down.
	PolicyRefuses bool
	// Refusal is the answer with the helper up, for a workload it serves;
	// Want the stored object when it is empty.
	Refusal Refusal
	Want    *unstructured.Unstructured
	Served  bool
}

// Writes returns the cases of TestDecide and TestPolicyModel that an API
// server can receive: it sets a deletion date itself, and a kind of another
// API group does not exist there.
func Writes() []Write {
	var out []Write
	add := func(name string, spec workloadSpec, old *workloadSpec, w Write) {
		w.Name, w.Namespace = name, fmt.Sprintf("case-%d", len(out))
		w.New = spec.object()
		if field(w.New.Object, "metadata", "deletionTimestamp") != nil || w.New.GroupVersionKind().Group == "example.com" {
			return
		}
		var before view
		if old != nil {
			w.Old = old.object()
			before, _ = read(w.Old)
		}
		now, _ := read(w.New)
		w.PolicyRefuses = policyRefuses(old == nil, now, before)
		w.Served = w.New.GetKind() != "LLMInferenceService"
		for _, o := range []*unstructured.Unstructured{w.New, w.Old, w.Want} {
			if o == nil {
				continue
			}
			o.SetNamespace(w.Namespace)
			if a := o.GetAnnotations(); a[ProfileNamespaceAnnotation] == "a" {
				a[ProfileNamespaceAnnotation] = w.Namespace
				o.SetAnnotations(a)
			}
		}
		out = append(out, w)
	}
	for _, c := range decideCases {
		w := Write{Reservations: c.known(), Refusal: c.refusal}
		if c.refusal == "" {
			want := c.new
			want.claims, want.containers = c.wantClaims, c.wantContainers
			w.Want = want.object()
		}
		add(c.name, c.new, c.old, w)
	}
	for _, c := range policyCases {
		w := Write{Reservations: []Reservation{reservedX, reservedY}}
		req := decideCase{new: c.new, old: c.old}.request()
		if d := Decide(req, w.Reservations); d.Refusal != "" {
			w.Refusal = d.Refusal
		}
		add("policy: "+c.name, c.new, c.old, w)
	}
	return out
}
