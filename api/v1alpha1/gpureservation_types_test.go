package v1alpha1_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestMemoryRefusesUnparseableQuantity (F2): the pattern the CRD inherits
// from resource.Quantity admits strings resource.ParseQuantity refuses, and
// one stored GPUReservation with such a spec.memory makes every typed list
// of GPUReservations undecodable. The field's own rule is what refuses them.
func TestMemoryRefusesUnparseableQuantity(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_gpureservations.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	memory := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["memory"]
	pattern := regexp.MustCompile(memory.Pattern)

	for _, s := range []string{"1e1.5", "1e99999999999999999999"} {
		if !pattern.MatchString(s) {
			t.Errorf("the CRD pattern refuses %q; the evidence of F2 is gone", s)
		}
		if _, err := resource.ParseQuantity(s); err == nil {
			t.Errorf("resource.ParseQuantity(%q) succeeded, want an error", s)
		}
		var ga v1alpha1.GPUReservation
		if err := json.Unmarshal([]byte(`{"spec":{"pool":"p","memory":"`+s+`"}}`), &ga); err == nil {
			t.Errorf("a GPUReservation with spec.memory %q decodes, want an error", s)
		}
	}

	// controller-gen refuses maxLength on an int-or-string, so the rule
	// bounds the length itself, before parsing.
	const rule = "size(string(self)) <= 64 && isQuantity(string(self))"
	if !slices.ContainsFunc(memory.XValidations, func(r apiextensionsv1.ValidationRule) bool { return r.Rule == rule }) {
		t.Errorf("spec.memory has no rule %q: the CRD admits a value the typed clients cannot decode", rule)
	}
}
