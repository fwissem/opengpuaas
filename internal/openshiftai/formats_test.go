package openshiftai_test

import (
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

// TestStoredFormats pins what stays in users' objects and in OpenShift AI's:
// a later version must keep reading these, so a change here is a migration,
// never a rename.
func TestStoredFormats(t *testing.T) {
	t.Parallel()
	for got, want := range map[string]string{
		openshiftai.ProfileNameAnnotation:      "opendatahub.io/hardware-profile-name",
		openshiftai.ProfileNamespaceAnnotation: "opendatahub.io/hardware-profile-namespace",
		openshiftai.ProfilePrefix:              "gpur-",
		openshiftai.EntryName:                  "opengpuaas",
		// The profile has the claim's name.
		controller.ClaimName("x"): openshiftai.ProfilePrefix + "x",
	} {
		if got != want {
			t.Errorf("stored name %q, want %q", got, want)
		}
	}

	tests := []struct {
		name, object, patch string
	}{
		{
			name: "workbench",
			object: `{"apiVersion":"kubeflow.org/v1","kind":"Notebook","metadata":{"name":"wb","namespace":"a","annotations":{"opendatahub.io/hardware-profile-name":"gpur-x"}},
				"spec":{"template":{"spec":{"containers":[{"name":"wb"}]}}}}`,
			patch: `[{"op":"add","path":"/spec/template/spec/resourceClaims","value":[{"name":"opengpuaas","resourceClaimName":"gpur-x"}]},` +
				`{"op":"add","path":"/spec/template/spec/containers/0/resources","value":{"claims":[{"name":"opengpuaas"}]}}]`,
		},
		{
			name: "model server",
			object: `{"apiVersion":"serving.kserve.io/v1beta1","kind":"InferenceService","metadata":{"name":"m","namespace":"a","annotations":{"opendatahub.io/hardware-profile-name":"gpur-x"}},
				"spec":{"predictor":{"model":{"resources":{"limits":{"cpu":"2"}}}}}}`,
			patch: `[{"op":"add","path":"/spec/predictor/resourceClaims","value":[{"name":"opengpuaas","resourceClaimName":"gpur-x"}]},` +
				`{"op":"add","path":"/spec/predictor/model/resources/claims","value":[{"name":"opengpuaas"}]}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := &unstructured.Unstructured{}
			if err := json.Unmarshal([]byte(tt.object), &o.Object); err != nil {
				t.Fatal(err)
			}
			d := openshiftai.Decide(openshiftai.Request{Operation: admissionv1.Create, Object: o},
				[]openshiftai.Reservation{{ClaimName: "gpur-x", Marked: true, Reserved: true, Offered: true}})
			got, err := json.Marshal(d.Patch)
			if err != nil {
				t.Fatal(err)
			}
			if d.Refusal != "" || string(got) != tt.patch {
				t.Errorf("refusal %q, patch\n got %s\nwant %s", d.Refusal, got, tt.patch)
			}
		})
	}
}
