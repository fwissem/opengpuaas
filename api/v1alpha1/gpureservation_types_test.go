package v1alpha1_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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

// TestAdministratorQuantitiesRefuseUnparseable: the quantities of GPUPool and
// GPUTeam are written by administrators, the portal and the controller, but
// one unparseable value stops every typed list of the kind the same way as
// F2: each carries a rule with isQuantity besides its pattern.
func TestAdministratorQuantitiesRefuseUnparseable(t *testing.T) {
	for _, tc := range []struct {
		file string
		path []string // property names; "[]" steps into a list's items
	}{
		{"opengpuaas.io_gpupools.yaml", []string{"spec", "teamQuota"}},
		{"opengpuaas.io_gpupools.yaml", []string{"spec", "lifetimeLimit"}},
		{"opengpuaas.io_gpupools.yaml", []string{"status", "cardMemory"}},
		{"opengpuaas.io_gputeams.yaml", []string{"spec", "pools", "[]", "quota"}},
		{"opengpuaas.io_gputeams.yaml", []string{"spec", "pools", "[]", "lifetimeLimit"}},
		{"opengpuaas.io_gputeams.yaml", []string{"spec", "pools", "[]", "namespaceCaps", "[]", "memory"}},
	} {
		t.Run(tc.file+" "+strings.Join(tc.path, "."), func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "crd", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(data, &crd); err != nil {
				t.Fatal(err)
			}
			field := *crd.Spec.Versions[0].Schema.OpenAPIV3Schema
			for _, p := range tc.path {
				if p == "[]" {
					field = *field.Items.Schema
				} else {
					field = field.Properties[p]
				}
			}
			if field.Pattern != "" && !regexp.MustCompile(field.Pattern).MatchString("1e1.5") {
				t.Errorf("the pattern refuses 1e1.5; the evidence is gone")
			}
			if !slices.ContainsFunc(field.XValidations, func(r apiextensionsv1.ValidationRule) bool {
				return strings.Contains(r.Rule, "isQuantity(")
			}) {
				t.Error("no isQuantity rule: the CRD admits a value the typed clients cannot decode")
			}
			if field.MaxLength == nil && !slices.ContainsFunc(field.XValidations, func(r apiextensionsv1.ValidationRule) bool {
				return strings.Contains(r.Rule, "size(string(self)) <= 64")
			}) {
				t.Error("neither maxLength nor a size bound: the cost of the rule is unbounded")
			}
		})
	}
}
