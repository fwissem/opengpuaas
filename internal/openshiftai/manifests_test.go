package openshiftai_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"sigs.k8s.io/yaml"
)

func manifest[T any](t *testing.T, file string) *T {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "components", "openshift-ai", file)) //nolint:gosec // G304: a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := bytes.Cut(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), []byte("\n---\n"))
	out := new(T)
	if err := yaml.UnmarshalStrict(first, out); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return out
}

// TestPoliciesShareTheirRules: the three policies are one policy written
// once per kind, since the API server type-checks an expression against
// every kind a policy matches. Whatever does not read the kind's own spec is
// the same text in the three, and the webhook looks at the objects the
// policies judge, no more and no fewer.
func TestPoliciesShareTheirRules(t *testing.T) {
	type policy = admissionregistrationv1.ValidatingAdmissionPolicy
	want := manifest[policy](t, "policy-workbenches.yaml")
	vars := func(p *policy) map[string]string {
		out := map[string]string{}
		for _, v := range p.Spec.Variables {
			out[v.Name] = v.Expression
		}
		return out
	}
	// The third policy refuses every profile of ours (the helper never serves
	// its kind), so it needs neither oldOurs nor the workload's containers.
	for file, shared := range map[string][]string{
		"policy-model-servers.yaml": {"isUpdate", "annotations", "oldAnnotations", "profile", "oldProfile", "profileNamespace", "oldProfileNamespace", "changed", "ours", "oldOurs"},
		"policy-llm-services.yaml":  {"isUpdate", "annotations", "oldAnnotations", "profile", "oldProfile", "profileNamespace", "oldProfileNamespace", "changed", "ours"},
	} {
		got := manifest[policy](t, file)
		for _, name := range shared {
			if g, w := vars(got)[name], vars(want)[name]; g != w || g == "" {
				t.Errorf("%s: the variable %s is\n%s\nwant\n%s", file, name, g, w)
			}
		}
		if !slices.Equal(got.Spec.MatchConditions, want.Spec.MatchConditions) {
			t.Errorf("%s: match conditions %v, want %v", file, got.Spec.MatchConditions, want.Spec.MatchConditions)
		}
		if *got.Spec.FailurePolicy != *want.Spec.FailurePolicy {
			t.Errorf("%s: failure policy %s", file, *got.Spec.FailurePolicy)
		}
		if file == "policy-llm-services.yaml" {
			continue
		}
		if len(got.Spec.Validations) != len(want.Spec.Validations) {
			t.Errorf("%s: %d validations, want %d", file, len(got.Spec.Validations), len(want.Spec.Validations))
			continue
		}
		for i, v := range got.Spec.Validations {
			if w := want.Spec.Validations[i]; v.Expression != w.Expression || *v.Reason != *w.Reason {
				t.Errorf("%s: validation %d is\n%s\nwant\n%s", file, i, v.Expression, w.Expression)
			}
		}
	}
	hook := manifest[admissionregistrationv1.MutatingWebhookConfiguration](t, "webhook.yaml").Webhooks[0]
	if !slices.Equal(hook.MatchConditions, want.Spec.MatchConditions) {
		t.Errorf("the webhook's match conditions %v, want the policies' %v", hook.MatchConditions, want.Spec.MatchConditions)
	}
}
