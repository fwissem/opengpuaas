package controller

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

// policySettings lists, per policy in deploy/base/policies, the literal
// variables it must start with, in this order: the example overlay patches
// them by index. A policy with none reads its settings from the parameter
// ConfigMap or needs none.
var policySettings = map[string][]string{
	"policy-params-protection":            nil,
	"gpu-claim-write-protection":          {"controllerServiceAccount", "pools", "protectedDeviceClasses"},
	"gpu-claim-template-write-protection": {"controllerServiceAccount", "pools", "protectedDeviceClasses"},
	"claim-label-protection":              {"controllerServiceAccount"},
	"gpu-extended-resource-protection":    {"pools", "extendedResourceNames", "protectedDeviceClasses", "devicePluginResourceNames", "teamLabel"},
	"allocation-pod-write-protection":     {"controllerServiceAccount"},
	"pod-access-protection":               {"controllerServiceAccount"},
	"gpureservation-policy":               nil,
	"gpureservation-static-policy":        {"controllerServiceAccount", "portalServiceAccount"},
	"gpureservation-pool-policy":          nil,
	"gpureservation-team-policy":          {"teamLabel"},
	"gpureservation-orphan-delete":        nil,
	"gpureservation-ended-claim":          nil,
	"gpunodelayout-write-protection":      {"controllerServiceAccount"},
	"gpupool-write-protection":            {"controllerServiceAccount", "pools", "portalServiceAccount", "managedPools"},
	"gputeam-write-protection":            {"portalServiceAccount", "controllerServiceAccount"},
	"gpuusagerecord-write-protection":     {"controllerServiceAccount", "applicationNamespace"},
	"gpuusagehistory-write-protection":    {"controllerServiceAccount", "applicationNamespace"},
	"controller-restrictions-pods":        {"controllerServiceAccount", "teamLabel", "allocationPodImage", "allocationPodTolerationKeys"},
	"controller-restrictions-claims":      {"controllerServiceAccount", "teamLabel", "pools"},
	"controller-restrictions-assignments": {"controllerServiceAccount"},
	"controller-restrictions-quotas":      {"controllerServiceAccount"},
	// Decision 24: the three label keys a portal token may change.
	"namespace-label-fence": fenceKeys,
	"unmanaged-node-claims": nil,
	"chosen-node-claims":    nil,
	// Decision 90: the GPU stack switch's node writes, and who may write
	// opengpuaas.io/managed.
	"gpu-stack-node-writes":          {"controllerServiceAccount"},
	"managed-label-protection":       {"allowedServiceAccounts"},
	"managed-node-delete-protection": nil,
}

// fenceKeys are the literal label keys of namespace-label-fence, each named
// as the parameter ConfigMap key it must equal.
var fenceKeys = []string{teams.ParamTeamLabel, teams.ParamOrgLabel, teams.ParamLevelLabel}

// celStringList is how the policies write a list of strings: ["a", "b"].
func celStringList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// TestPolicyManifestsAgreeWithDeployment checks that the settings written
// into the policies, as literal variables and in the parameter ConfigMap,
// are those the controller runs with in deploy/base/controller: a renamed
// ServiceAccount, a changed pool list or image, or a variable moved out of
// its place fails here instead of on a cluster.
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
	pools := ParsePools(args["pools"])
	if len(pools) == 0 {
		t.Fatalf("no --pools in the Deployment's args %v", dep.Spec.Template.Spec.Containers[0].Args)
	}
	checkArgPositions(t, dep.Spec.Template.Spec.Containers[0].Args)
	// The Timed maxima are per level, in the policy parameters: the
	// controller has no --max-duration any more and would not start with one.
	if _, ok := args["max-duration"]; ok {
		t.Error("the Deployment passes --max-duration, which the controller no longer has")
	}
	// --allocation-pod-image: the controller's own image, as written, which
	// the example overlay's replacements find by this value.
	if img := dep.Spec.Template.Spec.Containers[0].Image; args["allocation-pod-image"] != img {
		t.Errorf("the Deployment's --allocation-pod-image=%q, want the controller's image %q", args["allocation-pod-image"], img)
	}
	// --packing: a valid mode, the default; the claim shapes of both modes
	// are what controller-restrictions-claims admits.
	cfg := Config{Pools: pools, AllocationPodImage: "x", Packing: args["packing"]}
	if args["packing"] == "" {
		t.Error("no --packing in the Deployment's args")
	} else if err := cfg.Validate(); err != nil {
		t.Errorf("the Deployment's --packing=%s: %v", args["packing"], err)
	} else if args["packing"] != PackingLeastRemaining {
		t.Errorf("the Deployment's --packing=%s, want the default %s", args["packing"], PackingLeastRemaining)
	}
	// --serialize-per-pool: on, the default.
	if v := args["serialize-per-pool"]; v != "true" {
		t.Errorf("the Deployment's --serialize-per-pool=%q, want the default true", v)
	}
	if d, err := time.ParseDuration(args["serialize-timeout"]); err != nil || d != DefaultSerializeTimeout {
		t.Errorf("the Deployment's --serialize-timeout=%q (%v), want the default %s", args["serialize-timeout"], err, DefaultSerializeTimeout)
	}
	// --position-attribute and --position-preference: the simulated
	// driver's partition, which the suite's controller reads too, and off,
	// as the preference is verified on the simulated driver only (an
	// overlay turns it on; controller-restrictions-claims admits the
	// three-alternative shape either way).
	if v := args["position-attribute"]; v != testPositionAttribute {
		t.Errorf("the Deployment's --position-attribute=%q, want %s (the suite's)", v, testPositionAttribute)
	} else if err := validateAttributeName(v); err != nil {
		t.Errorf("the Deployment's --position-attribute=%s: %v", v, err)
	}
	if v := args["position-preference"]; v != "false" {
		t.Errorf("the Deployment's --position-preference=%q, want false: base must not turn the unverified preference on", v)
	}
	// --allocation-pod-tolerations: present, empty in base (the development
	// cluster's nodes are not tainted), and valid.
	tolerationArg, hasTolerations := args["allocation-pod-tolerations"]
	tolerationKeys := ParseTolerationKeys(tolerationArg)
	if !hasTolerations {
		t.Error("no --allocation-pod-tolerations in the Deployment's args (an overlay patches it by index)")
	} else if len(tolerationKeys) != 0 {
		t.Errorf("the Deployment's --allocation-pod-tolerations=%q, want empty: base tolerates no taint", tolerationArg)
	}
	if err := (&Config{Pools: pools, AllocationPodImage: "x", AllocationPodTolerationKeys: tolerationKeys}).Validate(); err != nil {
		t.Errorf("the Deployment's --allocation-pod-tolerations=%q: %v", tolerationArg, err)
	}
	if !slices.Equal(pools, testPools) {
		t.Errorf("the Deployment offers pools %v, the suite's controller %v", pools, testPools)
	}
	// The literal each variable must have. The kustomization puts the
	// controller in namespace opengpuaas.
	literal := map[string]string{
		"controllerServiceAccount": strconv.Quote("system:serviceaccount:opengpuaas:" + dep.Spec.Template.Spec.ServiceAccountName),
		"pools":                    celStringList(pools),
		"allocationPodImage":       strconv.Quote(args["allocation-pod-image"]),
		"portalServiceAccount":     strconv.Quote(portalServiceAccount(t, base)),
		// The keys of --allocation-pod-tolerations, in the same order.
		"allocationPodTolerationKeys": celStringList(tolerationKeys),
		"teamLabel":                   strconv.Quote(teams.DefaultTeamKey),
		// The kustomization's namespace, where the billing records live.
		"applicationNamespace": strconv.Quote("opengpuaas"),
		// None in base: a class's spec.extendedResourceName, and the
		// protected classes (decision 48), whose [] leaves the policies as
		// they were before them.
		"extendedResourceNames":  "[]",
		"protectedDeviceClasses": "[]",
		// The GPU Operator device plugin's names, refused in team
		// namespaces by default (C3-1, decision 55).
		"devicePluginResourceNames": `["nvidia.com/gpu", "nvidia.com/gpu.shared", "nvidia.com/mig-*"]`,
		// No ServiceAccount may write opengpuaas.io/managed (decision 90).
		"allowedServiceAccounts": "[]",
	}
	// The values the parameter ConfigMap must have.
	param := map[string]string{
		"controllerServiceAccount":   "system:serviceaccount:opengpuaas:" + dep.Spec.Template.Spec.ServiceAccountName,
		"pools":                      args["pools"],
		"teamLabel":                  teams.DefaultTeamKey,
		"portalServiceAccount":       portalServiceAccount(t, base),
		teams.ParamNewPoolsDefault:   "true",
		usage.ParamIdleThreshold:     "4h", // usage.DefaultThreshold, as deploy/base writes it
		usage.ParamIdleRelease:       usage.ReleaseOff,
		usage.ParamIdleReleaseDelay:  "48h", // usage.DefaultReleaseDelay
		billing.ParamRetentionMonths: "13",  // billing.DefaultRetentionMonths
		// The churn limit (decision 32): reservation.DefaultCreationsPerHour.
		reservation.ParamCreationsPerHour: "30",
		// Decision 85: both defaults switch on in 0.3.
		billing.ParamPauseWhileCardUnhealthy: "true",
		reservation.ParamDurationFrom:        reservation.DurationFromReserved,
		// The MIG mode (decision 26): Static, the default, unacknowledged.
		inventory.ParamMIGMode:                          string(inventory.ModeStatic),
		inventory.ParamMIGTechnologyPreviewAcknowledged: "false",
		// The GPU stack switch (decision 90): off, the phases only published.
		"switchGPUStack": "false", // pools.ParamSwitchGPUStack (pools is a list here)
		// The OpenShift AI option's profiles (decision 102): off without it.
		hwprofile.ParamProfiles: "false",
		// The service levels of the install: the level key and the three
		// levels, each 72h by default and 720h at most.
		teams.ParamLevelLabel: teams.DefaultLevelKey,
		teams.ParamLevels:     "default,gold,premium",
	}
	for _, l := range []string{"default", "gold", "premium"} {
		param[reservation.DefaultKeyPrefix+l], param[reservation.MaximumKeyPrefix+l] = "72h", "720h"
	}
	// The level and organisation key literals of the decision-24 fence, as
	// the operator renders them (organisations are off in base).
	literal["levelLabel"] = strconv.Quote(teams.DefaultLevelKey)
	literal["organisationLabel"] = strconv.Quote("")
	// No pool of deploy/base has a GPUPoolClass (no --managed-pools).
	literal["managedPools"] = "[]"
	// The fence's literal keys, to compare with the parameter ConfigMap's.
	fence := map[string]string{}
	if param["controllerServiceAccount"] != controllerSA {
		t.Errorf("the Deployment runs as %s, the suite impersonates %s", param["controllerServiceAccount"], controllerSA)
	}
	for k, v := range param {
		if v == "" {
			t.Fatalf("no value for %s in the Deployment's args %v", k, dep.Spec.Template.Spec.Containers[0].Args)
		}
	}

	files, err := filepath.Glob(filepath.Join(base, "policies", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var params *corev1.ConfigMap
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
				var gotKind string
				if o.Spec.ParamKind != nil {
					gotKind = o.Spec.ParamKind.Kind
				}
				paramKinds := map[string]string{"gpureservation-policy": "ConfigMap", "gpureservation-pool-policy": "GPUPool",
					"gpureservation-team-policy": "GPUTeam", "gpureservation-ended-claim": "GPUReservation", "unmanaged-node-claims": "Node"}
				if want := paramKinds[o.Name]; gotKind != want {
					t.Errorf("policy %s: paramKind %q, want %q; only the three GPUReservation policies, gpureservation-ended-claim and unmanaged-node-claims take parameters", o.Name, gotKind, want)
				}
				// The API server fetches a binding's parameters before the
				// match conditions: a policy that reads them and matches more
				// than GPUReservations fails open, or a parameter it cannot
				// read would refuse everything it matches.
				for _, r := range o.Spec.MatchConstraints.ResourceRules {
					wide := slices.ContainsFunc(r.Resources, func(res string) bool { return res != "gpureservations" })
					if gotKind != "" && wide && (o.Spec.FailurePolicy == nil || *o.Spec.FailurePolicy != admissionregistrationv1.Ignore) {
						t.Errorf("policy %s reads %s parameters and matches %v: failurePolicy must be Ignore", o.Name, gotKind, r.Resources)
					}
				}
				for i, name := range settings {
					if i >= len(o.Spec.Variables) || o.Spec.Variables[i].Name != name {
						t.Errorf("policy %s: variables[%d] must be %s", o.Name, i, name)
						continue
					}
					if got, want := o.Spec.Variables[i].Expression, literal[name]; got != want {
						t.Errorf("policy %s: variable %s = %s, want %s", o.Name, name, got, want)
					}
					if o.Name == "namespace-label-fence" {
						fence[name] = o.Spec.Variables[i].Expression
					}
				}
			case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
				// gpureservation-ended-claim reads the reservations of the
				// pod's namespace (no namespace in paramRef) and admits a pod
				// in a namespace without any.
				if o.Name == "gpureservation-ended-claim" {
					ref := o.Spec.ParamRef
					if ref == nil || ref.Namespace != "" || ref.Name != "" || ref.Selector == nil ||
						ref.ParameterNotFoundAction == nil || *ref.ParameterNotFoundAction != admissionregistrationv1.AllowAction {
						t.Errorf("binding %s: paramRef %+v, want a selector, no name or namespace, parameterNotFoundAction Allow", o.Name, ref)
					}
				}
				// unmanaged-node-claims reads the Nodes labelled managed=false
				// only and admits everything with none: Deny, a name or another
				// selector would refuse every GPU allocation (review L4).
				if o.Name == "unmanaged-node-claims" {
					ref := o.Spec.ParamRef
					wantSel := map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}
					if ref == nil || ref.Name != "" || ref.Namespace != "" || ref.Selector == nil ||
						!maps.Equal(ref.Selector.MatchLabels, wantSel) || len(ref.Selector.MatchExpressions) != 0 ||
						ref.ParameterNotFoundAction == nil || *ref.ParameterNotFoundAction != admissionregistrationv1.AllowAction {
						t.Errorf("binding %s: paramRef %+v, want the selector %v only, no name or namespace, parameterNotFoundAction Allow",
							o.Name, ref, wantSel)
					}
				}
			case *corev1.ConfigMap:
				params = o
				for k := range o.Data {
					if strings.HasPrefix(k, "sizes.") {
						t.Errorf("ConfigMap %s sets %s; sizes are published in GPUPool.status", o.Name, k)
					}
				}
				for k, want := range param {
					if o.Data[k] != want {
						t.Errorf("ConfigMap %s: %s = %q, want %q", o.Name, k, o.Data[k], want)
					}
				}
				if _, stale := o.Data["deviceClass"]; stale {
					t.Errorf("ConfigMap %s still has the key deviceClass; the pools replace it", o.Name)
				}
				// Exactly these keys: a key left behind (the 0.1 opt-out
				// label's among them) or one added without a check fails.
				// The protected classes: none in base, as in the literals.
				if v, ok := o.Data[ParamProtectedDeviceClasses]; !ok || v != "" {
					t.Errorf("ConfigMap %s: %s = %q (set %v), want \"\"", o.Name, ParamProtectedDeviceClasses, v, ok)
				}
				// No currency in base: the prices are cost units.
				if v, ok := o.Data[billing.ParamCurrency]; !ok || v != "" {
					t.Errorf("ConfigMap %s: %s = %q (set %v), want \"\"", o.Name, billing.ParamCurrency, v, ok)
				}
				wantKeys := append(slices.Collect(maps.Keys(param)), teams.ParamOrgLabel, ParamProtectedDeviceClasses, billing.ParamCurrency)
				if got := slices.Sorted(maps.Keys(o.Data)); !slices.Equal(got, slices.Sorted(slices.Values(wantKeys))) {
					t.Errorf("ConfigMap %s has the keys %v, want %v", o.Name, got, slices.Sorted(slices.Values(wantKeys)))
				}
			}
		}
	}
	for name := range policySettings {
		if !seen[name] {
			t.Errorf("policy %s is listed in policySettings but not in deploy/base/policies", name)
		}
	}
	if params == nil {
		t.Fatal("no parameter ConfigMap in deploy/base/policies")
	}
	// The fence's literal keys equal the parameter ConfigMap's keys: a
	// portal token may change exactly the labels the controller and the
	// portal read.
	for _, k := range fenceKeys {
		if got, want := fence[k], strconv.Quote(params.Data[k]); got != want {
			t.Errorf("namespace-label-fence: literal %s = %s, the parameter ConfigMap's %s is %s", k, got, k, want)
		}
	}
	checkSizesPublisherTarget(t, base, dep, args["policy-params"], params)
}

// argPositions are the args the example overlay patches by index.
var argPositions = map[string]int{"--pools=": 3, "--packing=": 10, "--serialize-per-pool=": 11, "--serialize-timeout=": 12,
	"--position-attribute=": 13, "--position-preference=": 14,
	"--allocation-pod-tolerations=": 15}

// checkArgPositions checks that the args the example overlay patches by
// index are where it expects them.
func checkArgPositions(t *testing.T, args []string) {
	t.Helper()
	for prefix, i := range argPositions {
		if i >= len(args) || !strings.HasPrefix(args[i], prefix) {
			t.Errorf("args[%d] must start with %s (deploy/overlays/example patches it by index), args are %v", i, prefix, args)
		}
	}
}

// checkSizesPublisherTarget checks that the controller reads the parameter
// ConfigMap, that the suite's controller does too, and that its Role grants
// get on that ConfigMap only.
func checkSizesPublisherTarget(t *testing.T, base string, dep *appsv1.Deployment, flag string, params *corev1.ConfigMap) {
	t.Helper()
	target, err := ParsePolicyParams(flag)
	if err != nil || flag == "" {
		t.Fatalf("the Deployment's --policy-params=%q: %v", flag, err)
	}
	if want := (types.NamespacedName{Namespace: params.Namespace, Name: params.Name}); target != want || policyParamsKey != want {
		t.Errorf("the controller reads %s (suite: %s), the parameter ConfigMap is %s", target, policyParamsKey, want)
	}
	if flag != DefaultPolicyParams {
		t.Errorf("--policy-params=%s in the Deployment, default %s: keep them equal", flag, DefaultPolicyParams)
	}

	objs, err := decodeManifests(filepath.Join(base, "controller", "policy-params-role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var role *rbacv1.Role
	var binding *rbacv1.RoleBinding
	for _, obj := range objs {
		switch o := obj.(type) {
		case *rbacv1.Role:
			role = o
		case *rbacv1.RoleBinding:
			binding = o
		}
	}
	if role == nil || binding == nil {
		t.Fatalf("policy-params-role.yaml must hold a Role and a RoleBinding, got %d objects", len(objs))
	}
	if len(role.Rules) != 1 {
		t.Fatalf("Role %s has %d rules, want 1", role.Name, len(role.Rules))
	}
	r := role.Rules[0]
	if !slices.Equal(r.APIGroups, []string{""}) || !slices.Equal(r.Resources, []string{"configmaps"}) ||
		!slices.Equal(r.ResourceNames, []string{params.Name}) {
		t.Errorf("Role %s rule = %+v, want configmaps with resourceNames [%s]", role.Name, r, params.Name)
	}
	if got := slices.Sorted(slices.Values(r.Verbs)); !slices.Equal(got, []string{"get", "list", "watch"}) {
		t.Errorf("Role %s verbs = %v, want get, list, watch (the controller reads the whole-card marking, the team publisher watches; it writes nothing)", role.Name, r.Verbs)
	}
	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != role.Name {
		t.Errorf("RoleBinding %s refers to %s %s, want Role %s", binding.Name, binding.RoleRef.Kind, binding.RoleRef.Name, role.Name)
	}
	sa := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: dep.Spec.Template.Spec.ServiceAccountName, Namespace: params.Namespace}
	if !slices.Equal(binding.Subjects, []rbacv1.Subject{sa}) {
		t.Errorf("RoleBinding %s subjects = %+v, want only %+v", binding.Name, binding.Subjects, sa)
	}
}

// portalServiceAccount is the identity the portal runs as once deploy/base
// is rendered: system:serviceaccount:<the namespace deploy/base/
// kustomization.yaml sets on every object>:<the ServiceAccount of the
// portal's Deployment>, which must be the ServiceAccount portal/
// serviceaccount.yaml defines. The parameter ConfigMap must name exactly it:
// gpureservation-policy admits the portal by that name.
func portalServiceAccount(t *testing.T, base string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(base, "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var kust struct {
		Namespace string `json:"namespace"`
	}
	if err := yaml.Unmarshal(data, &kust); err != nil || kust.Namespace == "" {
		t.Fatalf("deploy/base/kustomization.yaml sets no namespace (%v)", err)
	}
	objs, err := decodeManifests(filepath.Join(base, "portal", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 {
		t.Fatalf("portal/deployment.yaml has %d objects, want 1", len(objs))
	}
	dep, ok := objs[0].(*appsv1.Deployment)
	if !ok {
		t.Fatalf("portal/deployment.yaml holds a %T", objs[0])
	}
	saObjs, err := decodeManifests(filepath.Join(base, "portal", "serviceaccount.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	name := dep.Spec.Template.Spec.ServiceAccountName
	if len(saObjs) != 1 || saObjs[0].GetName() != name {
		t.Errorf("the portal Deployment runs as ServiceAccount %q, which portal/serviceaccount.yaml does not define", name)
	}
	sa := "system:serviceaccount:" + kust.Namespace + ":" + name
	if sa != portalSA {
		t.Errorf("the portal runs as %s, the suite impersonates %s", sa, portalSA)
	}
	return sa
}

// TestE2EPolicyListNamesEveryPolicy (audit R-7): the end-to-end
// TestPoliciesTypeChecked reads the type check of the policies in its list
// policyNames (test/e2e/policies_test.go, built only with the e2e tag), so
// that list names every shipped policy: those of policySettings, which
// TestPolicyManifestsAgreeWithDeployment holds to deploy/base/policies.
func TestE2EPolicyListNamesEveryPolicy(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "test", "e2e", "policies_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)\nvar policyNames = \[\]string\{\n(.*?)\n\}\n`).FindSubmatch(src)
	if block == nil {
		t.Fatal("test/e2e/policies_test.go declares no var policyNames = []string{...}")
	}
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s*"([a-z0-9-]+)",`).FindAllSubmatch(block[1], -1) {
		listed[string(m[1])] = true
	}
	for _, name := range slices.Sorted(maps.Keys(policySettings)) {
		if !listed[name] {
			t.Errorf("policy %s is missing from policyNames in test/e2e/policies_test.go: its type check is never read", name)
		}
	}
}

// TestControllerClusterRoleHasNoDeleteCollection: the controller deletes
// assignments, claims and pods one by one, each with preconditions, and
// controller-restrictions-assignments and controller-restrictions-pods
// judge each object. Its ClusterRole grants no deletecollection and no
// wildcard verb, so a stolen token cannot delete a whole namespace's worth
// in one request.
func TestControllerClusterRoleHasNoDeleteCollection(t *testing.T) {
	objs, err := decodeManifests(filepath.Join("..", "..", "deploy", "base", "controller", "clusterrole.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 {
		t.Fatalf("clusterrole.yaml has %d objects, want 1", len(objs))
	}
	role, ok := objs[0].(*rbacv1.ClusterRole)
	if !ok {
		t.Fatalf("clusterrole.yaml holds a %T", objs[0])
	}
	deletesAssignments := false
	for _, r := range role.Rules {
		if slices.Contains(r.Verbs, "deletecollection") || slices.Contains(r.Verbs, "*") {
			t.Errorf("ClusterRole %s grants %v on %v: no deletecollection or wildcard verb", role.Name, r.Verbs, r.Resources)
		}
		if slices.Contains(r.Resources, "gpureservations") && slices.Contains(r.Verbs, "delete") {
			deletesAssignments = true
		}
	}
	if !deletesAssignments {
		t.Errorf("ClusterRole %s does not grant delete on gpureservations (deletion after expiry)", role.Name)
	}
	// The usage histories are read by name and never cached (F3, F8): no
	// list or watch, so no informer could even sync (decision 38).
	for _, r := range role.Rules {
		for _, res := range []string{"gpuusagehistories", "gpupoolhistories"} {
			if slices.Contains(r.Resources, res) && (slices.Contains(r.Verbs, "list") || slices.Contains(r.Verbs, "watch")) {
				t.Errorf("ClusterRole %s grants %v on %s: get, create, patch and delete only", role.Name, r.Verbs, res)
			}
		}
	}
}

// TestPolicyMaxWholeCardsPinned: v1alpha1.MaxWholeCards is the literal
// maxWholeCards of controller-restrictions-claims and
// gpureservation-pool-policy, every "1 to N" their messages write, and the
// CRD's Maximum of spec.cards and MaxItems of status.devices.
func TestPolicyMaxWholeCardsPinned(t *testing.T) {
	want := strconv.Itoa(v1alpha1.MaxWholeCards)
	ranges := regexp.MustCompile(`1 to ([0-9]+)`)
	for _, name := range []string{"controller-restrictions-claims", "gpureservation-pool-policy"} {
		objs, err := decodeManifests(filepath.Join("..", "..", "deploy", "base", "policies", name+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, o := range objs {
			p, ok := o.(*admissionregistrationv1.ValidatingAdmissionPolicy)
			if !ok {
				continue
			}
			for _, v := range p.Spec.Variables {
				if v.Name == "maxWholeCards" {
					got = v.Expression
				}
			}
			for _, v := range p.Spec.Validations {
				for _, m := range ranges.FindAllStringSubmatch(v.Message+" "+v.MessageExpression, -1) {
					if m[1] != want {
						t.Errorf("%s: a message says %q, want 1 to %s (v1alpha1.MaxWholeCards)", name, m[0], want)
					}
				}
			}
		}
		if got != want {
			t.Errorf("%s maxWholeCards = %q, want %s (v1alpha1.MaxWholeCards)", name, got, want)
		}
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_gpureservations.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		root := v.Schema.OpenAPIV3Schema.Properties
		cards, devices := root["spec"].Properties["cards"], root["status"].Properties["devices"]
		if cards.Maximum == nil || strconv.Itoa(int(*cards.Maximum)) != want {
			t.Errorf("CRD %s: spec.cards maximum %v, want %s (v1alpha1.MaxWholeCards)", v.Name, cards.Maximum, want)
		}
		if devices.MaxItems == nil || strconv.FormatInt(*devices.MaxItems, 10) != want {
			t.Errorf("CRD %s: status.devices maxItems %v, want %s (v1alpha1.MaxWholeCards)", v.Name, devices.MaxItems, want)
		}
	}
}

// TestPolicyMinimumDurationPinned (decision 66): gpureservation-policy reads
// the key the controller and the operator read, with the controller's
// default bound (10m) when it is absent, and deploy/base leaves the key out,
// so a Kustomize install gets reservation.DefaultMinimum (TestPolicyMinimumDuration
// checks the policy's value against levels).
func TestPolicyMinimumDurationPinned(t *testing.T) {
	dir := filepath.Join("..", "..", "deploy", "base", "policies")
	def := reservation.Format(reservation.DefaultMinimumDuration)
	objs, err := decodeManifests(filepath.Join(dir, "gpureservation-policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var expr string
	for _, o := range objs {
		if p, ok := o.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok {
			for _, v := range p.Spec.Variables {
				if v.Name == "minimum" {
					expr = v.Expression
				}
			}
		}
	}
	key := `"` + reservation.ParamMinimumDuration + `" in params.data ? params.data.` + reservation.ParamMinimumDuration + ` :`
	if !strings.HasPrefix(expr, key) || !strings.Contains(expr, `(variables.maxima + ["`+def+`"])`) {
		t.Errorf("gpureservation-policy minimum = %q, want the key %s, else the smallest of the maxima and %s", expr, reservation.ParamMinimumDuration, def)
	}
	objs, err = decodeManifests(filepath.Join(dir, "params.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if cm, ok := o.(*corev1.ConfigMap); ok {
			if v, has := cm.Data[reservation.ParamMinimumDuration]; has {
				t.Errorf("params.yaml sets %s = %q, want it absent (its default follows the levels)", reservation.ParamMinimumDuration, v)
			}
		}
	}
}

// TestPolicyMinStopGracePinned: the shortest forced stop the policy admits
// is the lowest stopGracePeriod the controller accepts, so a valid setting is
// never refused by admission (F4).
func TestPolicyMinStopGracePinned(t *testing.T) {
	want := strconv.Itoa(int(MinStopGracePeriod / time.Second))
	objs, err := decodeManifests(filepath.Join("..", "..", "deploy", "base", "policies", "controller-restrictions-pods.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got, message := "", ""
	for _, o := range objs {
		p, ok := o.(*admissionregistrationv1.ValidatingAdmissionPolicy)
		if !ok {
			continue
		}
		for _, v := range p.Spec.Variables {
			if v.Name == "minStopGracePeriodSeconds" {
				got = v.Expression
			}
		}
		for _, v := range p.Spec.Validations {
			if strings.Contains(v.Expression, "minStopGracePeriodSeconds") {
				message = v.Message
			}
		}
	}
	if got != want {
		t.Errorf("controller-restrictions-pods minStopGracePeriodSeconds = %q, want %s (MinStopGracePeriod)", got, want)
	}
	if !strings.Contains(message, want+" seconds") {
		t.Errorf("the grace rule's message %q does not name %s seconds", message, want)
	}
}

// TestPolicyGPUPoolCreateNamesEverySpecField: the controller creates a
// GPUPool only with an empty spec, so the create rule of
// gpupool-write-protection names every field of GPUPoolSpec but
// deviceClassName and default (either value is allowed); a new
// administrator field (spec.maintenance, Part B) must be added there.
func TestPolicyGPUPoolCreateNamesEverySpecField(t *testing.T) {
	objs, err := decodeManifests(filepath.Join("..", "..", "deploy", "base", "policies", "gpupool-write-protection.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rule := ""
	for _, o := range objs {
		if p, ok := o.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok {
			for _, v := range p.Spec.Validations {
				// The rule of every pool, not the one of managed pools.
				if strings.Contains(v.Expression, "object.metadata.name in variables.pools") {
					rule = v.Expression
				}
			}
		}
	}
	if rule == "" {
		t.Fatal("gpupool-write-protection: no create rule")
	}
	fields := reflect.TypeFor[v1alpha1.GPUPoolSpec]()
	for i := range fields.NumField() {
		name, _, _ := strings.Cut(fields.Field(i).Tag.Get("json"), ",")
		if name == "deviceClassName" || name == "default" {
			continue
		}
		if !strings.Contains(rule, "object.spec."+name) {
			t.Errorf("the create rule of gpupool-write-protection does not name spec.%s", name)
		}
	}
}

// TestPolicyRenewalGuardsDuration: the renewal of gpureservation-policy,
// gpureservation-team-policy and gpureservation-pool-policy calls duration() only on durations checked first
// (present and of the duration form, new and old), so an unparsable or
// missing duration is no renewal rather than an evaluation error, which
// failurePolicy Fail would turn into a denial of any update, the release
// finalizer's removal included.
func TestPolicyRenewalGuardsDuration(t *testing.T) {
	const form = `matches(r'^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$')`
	for _, name := range []string{"gpureservation-policy", "gpureservation-team-policy", "gpureservation-pool-policy"} {
		objs, err := decodeManifests(filepath.Join("..", "..", "deploy", "base", "policies", name+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		vars := map[string]string{}
		for _, o := range objs {
			if p, ok := o.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok {
				for _, v := range p.Spec.Variables {
					vars[v.Name] = v.Expression
				}
			}
		}
		if r := vars["renewal"]; !strings.Contains(r, "variables.durationValid && variables.oldDurationValid &&") {
			t.Errorf("%s: renewal %q does not check both durations before duration()", name, r)
		}
		for v, field := range map[string]string{"durationValid": "object.spec.duration", "oldDurationValid": "oldObject.spec.duration"} {
			if e := vars[v]; !strings.Contains(e, "has("+field+") && "+field+"."+form) {
				t.Errorf("%s: %s = %q, want has(%s) and the duration form", name, v, e, field)
			}
		}
		// spec.duration is a pointer: comparing a missing one fails to
		// evaluate, so durationChanged compares presence first.
		if e, ok := vars["durationChanged"]; ok && !strings.Contains(e, "has(object.spec.duration) != has(oldObject.spec.duration)") {
			t.Errorf("%s: durationChanged = %q, want the presence of both durations compared first", name, e)
		}
	}
}

// TestParamsPolicyBindings (decision 79): gpureservation-policy, which reads
// the parameter ConfigMap, is bound twice to the same ConfigMap: for creates
// with parameterNotFoundAction Deny, for updates with Allow, so a missing
// ConfigMap refuses every new reservation but no update, the release
// finalizer's removal included. Every identity rule is in
// gpureservation-static-policy, which takes no parameters and therefore
// holds without the ConfigMap; gpureservation-policy judges no identity.
func TestParamsPolicyBindings(t *testing.T) {
	dir := filepath.Join("..", "..", "deploy", "base", "policies")
	objs, err := decodeManifests(filepath.Join(dir, "gpureservation-policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		op     admissionregistrationv1.OperationType
		action admissionregistrationv1.ParameterNotFoundActionType
	}{
		"gpureservation-policy":         {admissionregistrationv1.Create, admissionregistrationv1.DenyAction},
		"gpureservation-policy-updates": {admissionregistrationv1.Update, admissionregistrationv1.AllowAction},
	}
	var refs []admissionregistrationv1.ParamRef
	for _, o := range objs {
		switch o := o.(type) {
		case *admissionregistrationv1.ValidatingAdmissionPolicy:
			exprs := []string{}
			for _, v := range o.Spec.Variables {
				exprs = append(exprs, v.Expression)
			}
			for _, v := range o.Spec.Validations {
				exprs = append(exprs, v.Expression, v.MessageExpression)
			}
			for _, e := range exprs {
				if strings.Contains(e, "request.userInfo") || strings.Contains(e, "authorizer") {
					t.Errorf("gpureservation-policy judges an identity (%q): that rule belongs in gpureservation-static-policy", e)
				}
			}
		case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
			w, ok := want[o.Name]
			if !ok {
				t.Errorf("unexpected binding %s", o.Name)
				continue
			}
			delete(want, o.Name)
			if o.Spec.PolicyName != "gpureservation-policy" || o.Spec.ParamRef == nil || o.Spec.ParamRef.ParameterNotFoundAction == nil ||
				*o.Spec.ParamRef.ParameterNotFoundAction != w.action {
				t.Errorf("binding %s: policy %s, paramRef %+v, want gpureservation-policy and parameterNotFoundAction %s", o.Name, o.Spec.PolicyName, o.Spec.ParamRef, w.action)
				continue
			}
			refs = append(refs, *o.Spec.ParamRef)
			mr := o.Spec.MatchResources
			if mr == nil || len(mr.ResourceRules) != 1 || !slices.Equal(mr.ResourceRules[0].Operations, []admissionregistrationv1.OperationType{w.op}) ||
				!slices.Equal(mr.ResourceRules[0].APIGroups, []string{v1alpha1.GroupVersion.Group}) || !slices.Equal(mr.ResourceRules[0].Resources, []string{"gpureservations"}) {
				t.Errorf("binding %s: matchResources %+v, want gpureservations %s only", o.Name, mr, w.op)
			}
		}
	}
	for name := range want {
		t.Errorf("no binding %s", name)
	}
	if len(refs) == 2 && (refs[0].Name != refs[1].Name || refs[0].Namespace != refs[1].Namespace) {
		t.Errorf("the two bindings read different parameters: %s/%s and %s/%s", refs[0].Namespace, refs[0].Name, refs[1].Namespace, refs[1].Name)
	}

	objs, err = decodeManifests(filepath.Join(dir, "gpureservation-static-policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		switch o := o.(type) {
		case *admissionregistrationv1.ValidatingAdmissionPolicy:
			mc := o.Spec.MatchConstraints
			if o.Spec.ParamKind != nil || o.Spec.FailurePolicy == nil || *o.Spec.FailurePolicy != admissionregistrationv1.Fail ||
				mc == nil || len(mc.ResourceRules) != 1 || !slices.Equal(mc.ResourceRules[0].Resources, []string{"gpureservations"}) ||
				!slices.Equal(mc.ResourceRules[0].Operations, []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}) {
				t.Errorf("gpureservation-static-policy: paramKind %v, failurePolicy %v, matchConstraints %+v; want no parameters, Fail, gpureservations CREATE and UPDATE",
					o.Spec.ParamKind, o.Spec.FailurePolicy, mc)
			}
		case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
			if o.Spec.ParamRef != nil || o.Spec.PolicyName != "gpureservation-static-policy" {
				t.Errorf("binding %s: policy %s, paramRef %+v; want gpureservation-static-policy, no parameters", o.Name, o.Spec.PolicyName, o.Spec.ParamRef)
			}
		}
	}
}

// TestReservationDeletesReadNoParameter (decision 54, review of #170): no
// policy that judges a GPUReservation DELETE has a paramKind. The API server
// fetches a binding's parameters before it evaluates the match conditions,
// so a missing parameter ConfigMap would refuse every delete of a
// reservation, the controller's and the portal's included.
func TestReservationDeletesReadNoParameter(t *testing.T) {
	dir := filepath.Join("..", "..", "deploy", "base", "policies")
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	judged := 0
	for _, f := range files {
		if b := filepath.Base(f); b == "kustomization.yaml" || b == "params.yaml" {
			continue
		}
		objs, err := decodeManifests(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			p, ok := o.(*admissionregistrationv1.ValidatingAdmissionPolicy)
			if !ok || p.Spec.MatchConstraints == nil {
				continue
			}
			for _, r := range p.Spec.MatchConstraints.ResourceRules {
				deletes := slices.Contains(r.Operations, admissionregistrationv1.Delete) ||
					slices.Contains(r.Operations, admissionregistrationv1.OperationAll)
				if !deletes || !slices.Contains(r.Resources, "gpureservations") {
					continue
				}
				judged++
				if p.Spec.ParamKind != nil {
					t.Errorf("%s judges GPUReservation deletes with paramKind %v: a missing parameter object would refuse them all", p.Name, p.Spec.ParamKind)
				}
			}
		}
	}
	if judged == 0 {
		t.Error("no policy judges GPUReservation deletes: rule h (orphan propagation) is missing")
	}
}

// TestDurationRegexOfCRDAndPolicyAgree (decision 51): the CRD refuses a
// spec.duration that is no duration in the policy's words, so its pattern must
// accept exactly what the policy's does.
func TestDurationRegexOfCRDAndPolicyAgree(t *testing.T) {
	t.Parallel()
	re := regexp.MustCompile(`matches\(r?'(\^\(\[0-9\]\+[^']*)'\)`)
	// Every occurrence in the CRD and in the three policies is one pattern.
	seen := map[string][]string{}
	for _, path := range []string{
		"deploy/base/crd/opengpuaas.io_gpureservations.yaml",
		"deploy/base/policies/gpureservation-policy.yaml",
		"deploy/base/policies/gpureservation-team-policy.yaml",
		"deploy/base/policies/gpureservation-pool-policy.yaml",
	} {
		b, err := os.ReadFile(filepath.Join("..", "..", path))
		if err != nil {
			t.Fatal(err)
		}
		ms := re.FindAllStringSubmatch(string(b), -1)
		if ms == nil {
			t.Fatalf("%s: no duration pattern found", path)
		}
		for _, m := range ms {
			p := strings.ReplaceAll(m[1], "[.]", `\.`)
			seen[p] = append(seen[p], path)
		}
	}
	if len(seen) != 1 {
		t.Errorf("the duration patterns differ, by pattern and file: %v", seen)
	}
}
