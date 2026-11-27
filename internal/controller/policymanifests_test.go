package controller

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// policySettings lists, per policy in deploy/base/policies, the literal
// variables it must start with, in this order: the example overlay patches
// them by index. A policy with none reads its settings from the parameter
// ConfigMap or needs none.
var policySettings = map[string][]string{
	"policy-params-protection":            nil,
	"gpu-claim-write-protection":          {"controllerServiceAccount", "deviceClass"},
	"gpu-claim-template-write-protection": {"controllerServiceAccount", "deviceClass"},
	"gpu-extended-resource-protection":    {"deviceClass"},
	"allocation-pod-write-protection":     {"controllerServiceAccount"},
	"pod-access-protection":               {"controllerServiceAccount"},
	"gpuassignment-policy":                nil,
	"controller-restrictions-pods":        {"controllerServiceAccount", "optInLabel", "allocationPodImage"},
	"controller-restrictions-claims":      {"controllerServiceAccount", "optInLabel", "deviceClass"},
}

// TestPolicyManifestsAgreeWithDeployment checks that the settings written
// into the policies, as literal variables and in the parameter ConfigMap,
// are those the controller runs with in deploy/base/controller: a renamed
// ServiceAccount, a changed device class or image, or a variable moved out
// of its place fails here instead of on a cluster.
func TestPolicyManifestsAgreeWithDeployment(t *testing.T) {
	base := filepath.Join("..", "..", "deploy", "base")
	objs, err := decodeManifests(filepath.Join(base, "controller", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 {
		t.Fatalf("deployment.yaml has %d objects, want 1", len(objs))
	}
	dep, ok := objs[0].(*appsv1.Deployment)
	if !ok {
		t.Fatalf("deployment.yaml holds a %T", objs[0])
	}
	args := map[string]string{}
	for _, a := range dep.Spec.Template.Spec.Containers[0].Args {
		if k, v, found := strings.Cut(strings.TrimPrefix(a, "--"), "="); found {
			args[k] = v
		}
	}
	// The kustomization puts the controller in namespace dra-gpu-portal.
	want := map[string]string{
		"controllerServiceAccount": "system:serviceaccount:dra-gpu-portal:" + dep.Spec.Template.Spec.ServiceAccountName,
		"deviceClass":              args["device-class"],
		"allocationPodImage":       args["allocation-pod-image"],
		"optInLabel":               args["opt-in-label"],
		"maxDuration":              args["max-duration"],
	}
	if want["controllerServiceAccount"] != controllerSA {
		t.Errorf("the Deployment runs as %s, the suite impersonates %s", want["controllerServiceAccount"], controllerSA)
	}
	for k, v := range want {
		if v == "" {
			t.Fatalf("no value for %s in the Deployment's args %v", k, dep.Spec.Template.Spec.Containers[0].Args)
		}
	}

	files, err := filepath.Glob(filepath.Join(base, "policies", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range files {
		if filepath.Base(f) == "kustomization.yaml" {
			continue
		}
		objs, err := decodeManifests(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, obj := range objs {
			switch o := obj.(type) {
			case *admissionregistrationv1.ValidatingAdmissionPolicy:
				seen[o.Name] = true
				settings, known := policySettings[o.Name]
				if !known {
					t.Errorf("policy %s is not listed in policySettings", o.Name)
					continue
				}
				if (o.Spec.ParamKind != nil) != (o.Name == "gpuassignment-policy") {
					t.Errorf("policy %s: paramKind %v; only gpuassignment-policy may take parameters", o.Name, o.Spec.ParamKind)
				}
				for i, name := range settings {
					if i >= len(o.Spec.Variables) || o.Spec.Variables[i].Name != name {
						t.Errorf("policy %s: variables[%d] must be %s", o.Name, i, name)
						continue
					}
					if got, exp := o.Spec.Variables[i].Expression, strconv.Quote(want[name]); got != exp {
						t.Errorf("policy %s: variable %s = %s, want %s", o.Name, name, got, exp)
					}
				}
			case *corev1.ConfigMap:
				for _, k := range []string{"controllerServiceAccount", "deviceClass", "optInLabel", "maxDuration"} {
					if o.Data[k] != want[k] {
						t.Errorf("ConfigMap %s: %s = %q, want %q", o.Name, k, o.Data[k], want[k])
					}
				}
			}
		}
	}
	for name := range policySettings {
		if !seen[name] {
			t.Errorf("policy %s is listed in policySettings but not in deploy/base/policies", name)
		}
	}
}
