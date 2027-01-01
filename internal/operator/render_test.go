package operator

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// baseImages are the images deploy/base carries.
var baseImages = Images{
	Application: "example.invalid/opengpuaas:latest",
	OAuthProxy:  "example.invalid/oauth-proxy:latest",
}

const (
	digestA = "registry.example.com/opengpuaas@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digestB = "registry.example.com/ose-oauth-proxy-rhel9@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// TestEmbeddedBaseIsCurrent checks that the embedded render equals what
// kustomize renders from deploy/base now (run make operator-manifests when it
// fails). It needs kubectl or oc on PATH and fails without them.
func TestEmbeddedBaseIsCurrent(t *testing.T) {
	var tool string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			tool = p
			break
		}
	}
	if tool == "" {
		t.Fatal("neither kubectl nor oc on PATH: the gate cannot render the kustomization without one (make verify requires them)")
	}
	out, err := exec.Command(tool, "kustomize", filepath.Join("..", "..", "deploy", "base")).Output()
	if err != nil {
		t.Fatalf("%s kustomize deploy/base: %v", tool, err)
	}
	// kubectl 1.38 no longer writes a namespace on cluster-scoped objects.
	objects := func(data []byte) []*unstructured.Unstructured {
		objs, err := embeddedObjects("base", data)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			if clusterScoped[o.GetKind()] {
				unstructured.RemoveNestedField(o.Object, "metadata", "namespace")
			}
		}
		return objs
	}
	if want := objects(baseYAML); len(want) == 0 || !reflect.DeepEqual(objects(out), want) {
		t.Fatal("internal/operator/manifests/base.yaml is stale: run make operator-manifests")
	}
}

// TestRenderBaseSettingsReproducesBase renders with the defaults and the
// base's pools and images: the result must be deploy/base itself (but for
// the CRD, which OLM installs, the namespace kustomize writes on
// cluster-scoped objects, and the operator's labels: managed-by on every
// object, application-namespace on the namespace). This keeps the defaults
// of FromSpec equal to the base.
func TestRenderBaseSettingsReproducesBase(t *testing.T) {
	r, err := Render(FromSpec(baseSpec(), baseImages))
	if err != nil {
		t.Fatal(err)
	}
	base, err := baseObjects()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, want := range base {
		if want.GetKind() == "CustomResourceDefinition" {
			continue
		}
		n++
		if clusterScoped[want.GetKind()] {
			unstructured.RemoveNestedField(want.Object, "metadata", "namespace")
		}
		got := r.Find(want.GetKind(), want.GetName())
		if got == nil {
			t.Errorf("%s %s is not rendered", want.GetKind(), want.GetName())
			continue
		}
		got = got.DeepCopy()
		labels := got.GetLabels()
		if !IsManaged(labels) {
			t.Errorf("%s %s does not carry %s=%s", want.GetKind(), want.GetName(), ManagedByLabel, ManagedByValue)
		}
		delete(labels, ManagedByLabel)
		if want.GetKind() == "Namespace" {
			if labels[ApplicationNamespaceLabel] != "true" {
				t.Errorf("the namespace does not carry %s=true", ApplicationNamespaceLabel)
			}
			delete(labels, ApplicationNamespaceLabel)
		}
		got.SetLabels(labels)
		if want.GetKind() == "ConfigMap" && want.GetName() == PolicyParamsConfigMap {
			// deploy/base leaves minimumDuration out (decision 66); the
			// operator writes the default its levels give.
			if v, _, _ := unstructured.NestedString(got.Object, "data", reservation.ParamMinimumDuration); v != "10m" {
				t.Errorf("rendered %s = %q, want 10m", reservation.ParamMinimumDuration, v)
			}
			unstructured.RemoveNestedField(got.Object, "data", reservation.ParamMinimumDuration)
		}
		// The scope of the pool editor role (decision 123) is the operator's.
		if want.GetKind() == "OAuthClient" {
			if err := addPoolRole(want); err != nil {
				t.Fatal(err)
			}
		}
		// deploy/base has no managed pools, so its portal reads no used names.
		if want.GetKind() == "ClusterRole" && want.GetName() == PortalRole {
			if err := addPoolGuardRead(want); err != nil {
				t.Fatal(err)
			}
		}
		if want.GetName() == PortalDeployment && want.GetKind() == "Deployment" {
			containers, _, _ := unstructured.NestedSlice(got.Object, "spec", "template", "spec", "containers")
			c := containers[0].(map[string]any)
			args := c["args"].([]any)
			c["args"] = slices.DeleteFunc(args, func(a any) bool {
				return a == "--also-accepted-token-scopes="+auth.PoolScopes || a == "--managed-pools="
			})
			if len(c["args"].([]any)) != len(args)-2 {
				t.Error("the portal is not told the second set of scopes, or that there can be managed pools")
			}
			if err := unstructured.SetNestedSlice(got.Object, containers, "spec", "template", "spec", "containers"); err != nil {
				t.Fatal(err)
			}
		}
		if !reflect.DeepEqual(got.Object, want.Object) {
			g, _ := yaml.Marshal(got.Object)
			w, _ := yaml.Marshal(want.Object)
			t.Errorf("%s %s differs from the base:\n--- rendered\n%s\n--- base\n%s", want.GetKind(), want.GetName(), g, w)
		}
	}
	total := 0
	for _, objs := range r {
		total += len(objs)
	}
	if total != n {
		t.Errorf("rendered %d objects, the base has %d (without the CRD)", total, n)
	}
}

func customSpec() v1alpha1.OpenGPUaaSSpec {
	pos := "slot"
	grace := metav1.Duration{Duration: 48 * time.Hour}
	return v1alpha1.OpenGPUaaSSpec{
		Namespace:             "gpu-apps",
		Images:                v1alpha1.OpenGPUaaSImages{Application: digestA, OAuthProxy: digestB},
		Route:                 v1alpha1.OpenGPUaaSRoute{Host: "gpu-portal.apps.example.com"},
		Pools:                 []string{"gpu-x.example.com", "gpu-y.example.com", "gpu-z.example.com"},
		ExtendedResourceNames: []string{"example.com/gpu"},
		// Not the default (decision 55), and names the GPU stack switch counts.
		DevicePluginResourceNames: []string{"nvidia.com/gpu", "nvidia.com/mig-1g*"},
		Attributes:                v1alpha1.OpenGPUaaSAttributes{Product: "productName", Card: "parentUUID", Position: &pos},
		TeamLabel:                 "example.com/squad",
		OrganisationLabel:         "example.com/division",
		LevelLabel:                "example.com/tier",
		// Renamed levels: the base carries default, gold and premium.
		Levels: []v1alpha1.ServiceLevel{
			{Name: "bronze", TimedDefault: &metav1.Duration{Duration: time.Hour}, TimedMaximum: &metav1.Duration{Duration: 8 * time.Hour}},
			{Name: "silver"},
		},
		NewPoolsDefault:  ptr(false),
		ExpiryGrace:      &grace,
		ReleaseStopDelay: &metav1.Duration{Duration: 20 * time.Minute},
		ExpiryStopDelay:  &metav1.Duration{Duration: 6 * time.Hour},
		Idle: v1alpha1.OpenGPUaaSIdle{Threshold: &metav1.Duration{Duration: 30 * time.Minute},
			Release: v1alpha1.IdleReleaseOff, ReleaseDelay: &metav1.Duration{Duration: 6 * time.Hour}},
		Billing:        v1alpha1.OpenGPUaaSBilling{RetentionMonths: ptr(int32(24)), PauseWhileCardUnhealthy: ptr(true), Currency: "EUR"},
		UnmanagedNodes: v1alpha1.OpenGPUaaSUnmanagedNodes{SwitchGPUStack: true},
		Reservations: v1alpha1.OpenGPUaaSReservations{CreationsPerHour: ptr(int32(5)), MinimumDuration: &metav1.Duration{Duration: 2 * time.Minute},
			DurationFrom: "Reserved"},
		Placement: v1alpha1.OpenGPUaaSPlacement{
			Packing: "none", SerializePerPool: ptr(false), SerializeTimeout: &metav1.Duration{Duration: 10 * time.Minute},
			PositionPreference: ptr(true),
		},
		Secrets: v1alpha1.OpenGPUaaSSecrets{Session: "my-session", OAuthClient: "my-oauth"},
		Resources: v1alpha1.OpenGPUaaSResources{Controller: &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
		}},
		AllocationPod: v1alpha1.OpenGPUaaSAllocationPod{TolerationKeys: []string{"nvidia.com/gpu", "example.com/dedicated"}},
		NodePlacement: v1alpha1.OpenGPUaaSNodePlacement{
			NodeSelector: map[string]string{"node-role.kubernetes.io/infra": ""},
			Tolerations:  []corev1.Toleration{{Key: "node-role.kubernetes.io/infra", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		},
	}
}

func ptr[T any](v T) *T { return &v }

func renderCustom(t *testing.T) (Settings, Rendered) {
	t.Helper()
	s := FromSpec(customSpec(), Images{})
	s.PublicURL = "https://" + s.RouteHost
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
		t.Fatal(err)
	}
	r, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	return s, r
}

func decode[T any](t *testing.T, u *unstructured.Unstructured) *T {
	t.Helper()
	if u == nil {
		t.Fatal("object not rendered")
	}
	out := new(T)
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func argsOf(t *testing.T, r Rendered, name string) map[string]string {
	t.Helper()
	d := decode[appsv1.Deployment](t, r.Find("Deployment", name))
	m := map[string]string{}
	for _, a := range d.Spec.Template.Spec.Containers[0].Args {
		k, v, _ := strings.Cut(a, "=")
		m[k] = v
	}
	return m
}

// TestRenderAppliesSettings renders with a spec that changes every value:
// each base object is there, with the spec's values, and the policy
// literals, the ConfigMap and the arguments agree.
func TestRenderAppliesSettings(t *testing.T) {
	s, r := renderCustom(t)
	base, _ := baseObjects()
	for _, b := range base {
		if b.GetKind() == "CustomResourceDefinition" {
			continue
		}
		name := b.GetName()
		if b.GetKind() == "Namespace" {
			name = s.Namespace
		}
		u := r.Find(b.GetKind(), name)
		if u == nil {
			t.Errorf("%s %s is missing", b.GetKind(), name)
			continue
		}
		if clusterScoped[b.GetKind()] && u.GetNamespace() != "" {
			t.Errorf("%s %s is cluster-scoped but carries namespace %s", b.GetKind(), name, u.GetNamespace())
		}
		if !clusterScoped[b.GetKind()] && u.GetNamespace() != s.Namespace {
			t.Errorf("%s %s is in %q, want %s", b.GetKind(), name, u.GetNamespace(), s.Namespace)
		}
	}

	ctrlSA := "system:serviceaccount:gpu-apps:opengpuaas-controller"
	portalSA := "system:serviceaccount:gpu-apps:opengpuaas-portal"
	pools := strings.Join(s.Pools, ",")

	c := argsOf(t, r, ControllerDeployment)
	for k, v := range map[string]string{
		// The allocation pod runs the application image (its /usr/local/bin/hold).
		"--pools": pools, "--allocation-pod-image": digestA,
		"--product-attribute": "productName", "--card-attribute": "parentUUID", "--policy-params": "gpu-apps/opengpuaas-policy-params",
		"--packing": "none", "--serialize-per-pool": "false", "--serialize-timeout": "10m", "--position-attribute": "slot",
		"--position-preference": "true", "--expiry-grace": "48h",
		"--release-stop-delay": "20m", "--expiry-stop-delay": "6h",
		"--allocation-pod-tolerations": "nvidia.com/gpu,example.com/dedicated",
	} {
		if c[k] != v {
			t.Errorf("controller %s=%q, want %q", k, c[k], v)
		}
	}
	p := argsOf(t, r, PortalDeployment)
	for k, v := range map[string]string{
		"--pools": pools, "--product-attribute": "productName", "--card-attribute": "parentUUID", "--expiry-grace": "48h",
		// The Release confirmation gives the stop date (decision 65).
		"--release-stop-delay": "20m",
	} {
		if p[k] != v {
			t.Errorf("portal %s=%q, want %q", k, p[k], v)
		}
	}
	if v, ok := p["--expiry-stop-delay"]; ok {
		t.Errorf("portal --expiry-stop-delay=%q, want no such argument (the portal shows the published date)", v)
	}
	// The Timed durations are per level, in the policy parameters (7k2).
	for _, flag := range []string{"--max-duration", "--default-duration"} {
		if v, ok := c[flag]; ok {
			t.Errorf("controller %s=%q, want no such argument", flag, v)
		}
		if v, ok := p[flag]; ok {
			t.Errorf("portal %s=%q, want no such argument", flag, v)
		}
	}
	if got := argsOf(t, r, ProxyDeployment)["--upstream"]; got != "https://opengpuaas-portal.gpu-apps.svc:8443" {
		t.Errorf("proxy --upstream=%s", got)
	}
	for name, img := range map[string]string{ControllerDeployment: digestA, PortalDeployment: digestA, ProxyDeployment: digestB} {
		d := decode[appsv1.Deployment](t, r.Find("Deployment", name))
		if d.Spec.Template.Spec.Containers[0].Image != img {
			t.Errorf("%s image %s, want %s", name, d.Spec.Template.Spec.Containers[0].Image, img)
		}
		if _, ok := d.Spec.Template.Spec.NodeSelector["node-role.kubernetes.io/infra"]; !ok || len(d.Spec.Template.Spec.Tolerations) != 1 {
			t.Errorf("%s: node placement not applied", name)
		}
	}
	cd := decode[appsv1.Deployment](t, r.Find("Deployment", ControllerDeployment))
	if q := cd.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu(); q.String() != "100m" || cd.Spec.Template.Spec.Containers[0].Resources.Limits != nil {
		t.Errorf("controller resources %v", cd.Spec.Template.Spec.Containers[0].Resources)
	}
	pd := decode[appsv1.Deployment](t, r.Find("Deployment", PortalDeployment))
	if pd.Spec.Template.Annotations[PublicURLAnnotation] != "https://gpu-portal.apps.example.com" {
		t.Errorf("portal template annotations %v", pd.Spec.Template.Annotations)
	}
	px := decode[appsv1.Deployment](t, r.Find("Deployment", ProxyDeployment))
	var secrets []string
	for _, v := range px.Spec.Template.Spec.Volumes {
		if v.Projected != nil {
			for _, src := range v.Projected.Sources {
				if src.Secret != nil {
					secrets = append(secrets, src.Secret.Name)
				}
			}
		}
	}
	if !slices.Equal(secrets, []string{"my-session", "my-oauth"}) {
		t.Errorf("proxy Secrets %v", secrets)
	}

	cm := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap))
	wantCM := map[string]string{"pools": pools, "teamLabel": s.TeamLabel, "organisationLabel": s.OrganisationLabel, "newPoolsDefault": "false", "idleThreshold": "30m",
		"idleRelease": "Off", "idleReleaseDelay": "6h", "controllerServiceAccount": ctrlSA, "portalServiceAccount": portalSA,
		"levelLabel": "example.com/tier", "levels": "bronze,silver", "billingRetentionMonths": "24", "reservationCreationsPerHour": "5",
		"minimumDuration": "2m", "billingCurrency": "EUR", "billingPauseWhileCardUnhealthy": "true", "reservationDurationFrom": "Reserved",
		"timedDefault.bronze": "1h", "timedMaximum.bronze": "8h", "timedDefault.silver": "72h", "timedMaximum.silver": "720h",
		"migMode": "Static", "migTechnologyPreviewAcknowledged": "false", "protectedDeviceClasses": "", "switchGPUStack": "true",
		// No setting of the spec: the option's stage moves it (TestProfilesSwitchIsKept).
		"openShiftAIProfiles": "false"}
	if !reflect.DeepEqual(cm.Data, wantCM) {
		t.Errorf("parameters %v, want %v", cm.Data, wantCM)
	}

	// The literals of every policy agree with the arguments and the ConfigMap.
	want := map[string]string{
		"controllerServiceAccount":    strconv.Quote(cm.Data["controllerServiceAccount"]),
		"portalServiceAccount":        strconv.Quote(cm.Data["portalServiceAccount"]),
		"teamLabel":                   strconv.Quote(s.TeamLabel),
		"organisationLabel":           strconv.Quote(cm.Data["organisationLabel"]),
		"levelLabel":                  strconv.Quote(cm.Data["levelLabel"]),
		"pools":                       celList(strings.Split(c["--pools"], ",")),
		"allocationPodImage":          strconv.Quote(c["--allocation-pod-image"]),
		"extendedResourceNames":       `["example.com/gpu"]`,
		"devicePluginResourceNames":   `["nvidia.com/gpu", "nvidia.com/mig-1g*"]`,
		"allocationPodTolerationKeys": celList(strings.Split(c["--allocation-pod-tolerations"], ",")),
		"applicationNamespace":        strconv.Quote("gpu-apps"), // gpuusagerecord-write-protection
	}
	seen := map[string]int{}
	for _, name := range r.Names("ValidatingAdmissionPolicy") {
		vap := decode[admissionregistrationv1.ValidatingAdmissionPolicy](t, r.Find("ValidatingAdmissionPolicy", name))
		for _, v := range vap.Spec.Variables {
			if w, ok := want[v.Name]; ok && isLiteral(v.Expression) {
				seen[v.Name]++
				if v.Expression != w {
					t.Errorf("policy %s variable %s = %s, want %s", name, v.Name, v.Expression, w)
				}
			}
		}
		if name == policyParamsProtection && !strings.Contains(vap.Spec.MatchConditions[0].Expression, `request.namespace == "gpu-apps"`) {
			t.Errorf("policy-params-protection does not match the namespace: %s", vap.Spec.MatchConditions[0].Expression)
		}
	}
	for k := range want {
		if seen[k] == 0 {
			t.Errorf("no policy carries the literal %s", k)
		}
	}
	// The team label literal of controller-restrictions-pods and -claims, of
	// gpureservation-team-policy, of gpu-extended-resource-protection
	// (decision 55) and of namespace-label-fence, which alone carries the
	// organisation and level keys (decision 24).
	if seen["teamLabel"] != 5 || seen["organisationLabel"] != 1 || seen["levelLabel"] != 1 {
		t.Errorf("policies carrying the literals: teamLabel %d, organisationLabel %d, levelLabel %d; want 5, 1 and 1",
			seen["teamLabel"], seen["organisationLabel"], seen["levelLabel"])
	}
	// Both bindings of gpureservation-policy, creates and updates (decision
	// 79), read the parameters of the namespace installed into.
	for _, name := range []string{paramsPolicyBinding, paramsPolicyBinding + "-updates"} {
		u := r.Find("ValidatingAdmissionPolicyBinding", name)
		if u == nil {
			t.Errorf("no binding %s in the render", name)
			continue
		}
		b := decode[admissionregistrationv1.ValidatingAdmissionPolicyBinding](t, u)
		if b.Spec.ParamRef == nil || b.Spec.ParamRef.Namespace != "gpu-apps" || b.Spec.ParamRef.Name != PolicyParamsConfigMap {
			t.Errorf("binding %s reads parameters from %+v, want gpu-apps/%s", name, b.Spec.ParamRef, PolicyParamsConfigMap)
		}
	}
	// The identities of gpureservation-static-policy (decision 79, R3).
	for name, sa := range map[string]string{"controllerServiceAccount": ctrlSA, "portalServiceAccount": portalSA} {
		if got, ok := policyLiteral(t, r, "gpureservation-static-policy", name); !ok || got != strconv.Quote(sa) {
			t.Errorf("gpureservation-static-policy %s = %q (found %v), want %q", name, got, ok, strconv.Quote(sa))
		}
	}

	route := r.Find("Route", RouteName)
	if h, _, _ := unstructured.NestedString(route.Object, "spec", "host"); h != s.RouteHost {
		t.Errorf("Route host %q", h)
	}
	oc := r.Find("OAuthClient", OAuthClientName)
	if uris, _, _ := unstructured.NestedStringSlice(oc.Object, "redirectURIs"); !slices.Equal(uris, []string{"https://gpu-portal.apps.example.com/oauth/callback"}) {
		t.Errorf("OAuthClient redirectURIs %v", uris)
	}
	if _, has := oc.Object["secret"]; has {
		t.Error("the render carries an OAuthClient secret; only the reconciler adds it")
	}

	// Nothing still names the base namespace.
	for _, objs := range r {
		for _, u := range objs {
			data, _ := yaml.Marshal(u.Object)
			for _, leftover := range []string{":opengpuaas:", ".opengpuaas.svc", "namespace: opengpuaas\n", "opengpuaas/opengpuaas-policy-params", `request.namespace == "opengpuaas"`} {
				if bytes.Contains(data, []byte(leftover)) {
					t.Errorf("%s %s still contains %q", u.GetKind(), u.GetName(), leftover)
				}
			}
		}
	}
}

// TestConfigMapsCarryOnlyOperatorKeys checks the field-manager boundary:
// the operator applies only its parameter keys (the timedDefault.* and
// timedMaximum.* families for the spec's levels) and the public URL, so
// server-side apply never takes the controller's sizes.* keys or the
// administrators' fullCardOnly.* keys.
func TestConfigMapsCarryOnlyOperatorKeys(t *testing.T) {
	_, r := renderCustom(t)
	for _, u := range r[PartConfiguration] {
		data, _, _ := unstructured.NestedStringMap(u.Object, "data")
		var keys []string
		for k := range data {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		want := []string{"billingCurrency", "billingPauseWhileCardUnhealthy", "billingRetentionMonths", "controllerServiceAccount", "idleRelease", "idleReleaseDelay", "idleThreshold",
			"levelLabel", "levels", "migMode", "migTechnologyPreviewAcknowledged", "minimumDuration", "newPoolsDefault", "openShiftAIProfiles", "organisationLabel", "pools",
			"portalServiceAccount", "protectedDeviceClasses", "reservationCreationsPerHour", "reservationDurationFrom", "switchGPUStack", "teamLabel",
			"timedDefault.bronze", "timedDefault.silver", "timedMaximum.bronze", "timedMaximum.silver"}
		if !slices.Equal(keys, want) {
			t.Errorf("ConfigMap %s applies keys %v, want %v", u.GetName(), keys, want)
		}
		for _, k := range keys {
			for _, foreign := range []string{"sizes.", "fullCardOnly."} {
				if strings.HasPrefix(k, foreign) {
					t.Errorf("ConfigMap %s applies %s", u.GetName(), k)
				}
			}
		}
		if _, has := u.Object["binaryData"]; has {
			t.Errorf("ConfigMap %s applies binaryData", u.GetName())
		}
	}
	pub := PublicURLConfig("gpu-apps", "https://h.example.com")
	if data, _, _ := unstructured.NestedStringMap(pub.Object, "data"); !reflect.DeepEqual(data, map[string]string{"publicURL": "https://h.example.com"}) {
		t.Errorf("public URL ConfigMap data %v", data)
	}
}

// TestInstallOrder pins the order of M3: the namespace and the
// ServiceAccounts, then the policies and their bindings, then the roles
// and their bindings, then the rest; and that each kind is in its part.
func TestInstallOrder(t *testing.T) {
	want := []Part{PartNamespace, PartPolicies, PartRBAC}
	if !slices.Equal(InstallOrder[:3], want) {
		t.Fatalf("install order starts with %v, want %v", InstallOrder[:3], want)
	}
	for kind, part := range map[string]Part{
		"Namespace": PartNamespace, "ServiceAccount": PartNamespace,
		"ValidatingAdmissionPolicy": PartPolicies, "ValidatingAdmissionPolicyBinding": PartPolicies,
		"Role": PartRBAC, "RoleBinding": PartRBAC, "ClusterRole": PartRBAC, "ClusterRoleBinding": PartRBAC,
	} {
		if partOf[kind] != part {
			t.Errorf("%s is in part %s, want %s", kind, partOf[kind], part)
		}
	}
}

func TestRenderRefusesUnknownBaseKind(t *testing.T) {
	saved := decodedBase
	t.Cleanup(func() { decodedBase = saved })
	decodedBase = func() ([]*unstructured.Unstructured, error) {
		return embeddedObjects("base", append(slices.Clone(baseYAML), []byte("---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: x\n")...))
	}
	if _, err := Render(FromSpec(baseSpec(), baseImages)); err == nil || !strings.Contains(err.Error(), "Secret") {
		t.Fatalf("Render accepted an unknown kind: %v", err)
	}
}

// TestSetParamsKeyFamilies: the base must carry exactly the operator's keys,
// but the timedDefault.* and timedMaximum.* keys are one family each, owned
// by the operator whatever the level names: renamed levels replace the
// base's, an unknown key or a missing levels key is still refused.
func TestSetParamsKeyFamilies(t *testing.T) {
	s := FromSpec(customSpec(), Images{})
	baseCM := func(edit func(map[string]any)) *unstructured.Unstructured {
		data := map[string]any{}
		for k, v := range paramsData(FromSpec(baseSpec(), baseImages)) {
			data[k] = v
		}
		if edit != nil {
			edit(data)
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "data": data}}
	}
	u := baseCM(func(d map[string]any) { d["timedMaximum.retired"] = "1h" })
	if err := setParams(u, s); err != nil {
		t.Fatalf("renamed levels: %v", err)
	}
	data, _, _ := unstructured.NestedStringMap(u.Object, "data")
	if _, has := data["timedMaximum.default"]; has || data["timedMaximum.bronze"] != "8h" || data["levels"] != "bronze,silver" {
		t.Errorf("rendered %v", data)
	}
	if err := setParams(baseCM(func(d map[string]any) { d["maxLifetime"] = "1h" }), s); err == nil || !strings.Contains(err.Error(), "maxLifetime") {
		t.Errorf("an unknown base key: %v", err)
	}
	if err := setParams(baseCM(func(d map[string]any) { delete(d, "levels") }), s); err == nil || !strings.Contains(err.Error(), "levels") {
		t.Errorf("a base without levels: %v", err)
	}
	if err := setParams(baseCM(func(d map[string]any) { delete(d, "levelLabel") }), s); err == nil || !strings.Contains(err.Error(), "levelLabel") {
		t.Errorf("a base without levelLabel: %v", err)
	}
}

// TestSetPolicyLevelLabelLiteral: a policy variable named levelLabel carries
// the level label key as a literal (the decision-24 fence's, 7k7); no base
// policy has one yet.
func TestSetPolicyLevelLabelLiteral(t *testing.T) {
	s := FromSpec(customSpec(), Images{})
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicy",
		"metadata": map[string]any{"name": "namespace-label-fence"},
		"spec": map[string]any{"variables": []any{
			map[string]any{"name": "levelLabel", "expression": `"opengpuaas.io/level"`},
			map[string]any{"name": "level", "expression": `object.metadata.labels[variables.levelLabel]`},
		}},
	}}
	if err := setPolicy(u, s); err != nil {
		t.Fatal(err)
	}
	vars, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
	if got := vars[0].(map[string]any)["expression"]; got != `"example.com/tier"` {
		t.Errorf("levelLabel literal %v", got)
	}
	if got := vars[1].(map[string]any)["expression"]; got != `object.metadata.labels[variables.levelLabel]` {
		t.Errorf("a computed variable was replaced: %v", got)
	}
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		168 * time.Hour: "168h", 5 * time.Minute: "5m", 90 * time.Minute: "1h30m", 30 * time.Second: "30s", 0: "0s",
		time.Hour + time.Second: "1h0m1s",
	} {
		if got := formatDuration(d); got != want {
			t.Errorf("formatDuration(%s) = %s, want %s", d, got, want)
		}
	}
}

// TestRenderMIGAttributes: attributes.type and attributes.parent (static MIG,
// decision 26) reach the controller and the portal, with the NVIDIA driver's
// names by default.
func TestRenderMIGAttributes(t *testing.T) {
	for _, tt := range []struct {
		name                string
		typ, parent         string
		wantTyp, wantParent string
	}{
		{name: "defaults", wantTyp: "type", wantParent: "parentUUID"},
		{name: "set", typ: "kind", parent: "gpu.example.com/parent", wantTyp: "kind", wantParent: "gpu.example.com/parent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := customSpec()
			spec.Attributes.Type, spec.Attributes.Parent = tt.typ, tt.parent
			s := FromSpec(spec, Images{})
			if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
				t.Fatal(err)
			}
			r, err := Render(s)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{ControllerDeployment, PortalDeployment} {
				a := argsOf(t, r, d)
				if a["--type-attribute"] != tt.wantTyp || a["--parent-attribute"] != tt.wantParent {
					t.Errorf("%s: --type-attribute=%q --parent-attribute=%q, want %q, %q", d, a["--type-attribute"], a["--parent-attribute"], tt.wantTyp, tt.wantParent)
				}
			}
		})
	}
	bad := customSpec()
	bad.Attributes.Type = "a b"
	if err := FromSpec(bad, Images{}).Validate("opengpuaas-operator", "apps.example.com"); err == nil || !strings.Contains(err.Error(), "attributes.type") {
		t.Errorf("attributes.type %q: %v, want refused", bad.Attributes.Type, err)
	}
}

// TestRenderVersionAttributes: attributes.driverVersion and
// attributes.cudaVersion (step 11d) reach the controller and the portal, with
// the NVIDIA driver's names by default; an invalid name is refused.
func TestRenderVersionAttributes(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		driver, cuda         string
		wantDriver, wantCUDA string
	}{
		{name: "defaults", wantDriver: "driverVersion", wantCUDA: "cudaDriverVersion"},
		{name: "set", driver: "drv", cuda: "gpu.example.com/cuda", wantDriver: "drv", wantCUDA: "gpu.example.com/cuda"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := customSpec()
			spec.Attributes.DriverVersion, spec.Attributes.CUDAVersion = tt.driver, tt.cuda
			s := FromSpec(spec, Images{})
			if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
				t.Fatal(err)
			}
			r, err := Render(s)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{ControllerDeployment, PortalDeployment} {
				a := argsOf(t, r, d)
				if a["--driver-version-attribute"] != tt.wantDriver || a["--cuda-version-attribute"] != tt.wantCUDA {
					t.Errorf("%s: --driver-version-attribute=%q --cuda-version-attribute=%q, want %q, %q",
						d, a["--driver-version-attribute"], a["--cuda-version-attribute"], tt.wantDriver, tt.wantCUDA)
				}
			}
		})
	}
	for _, tt := range []struct {
		name  string
		set   func(*v1alpha1.OpenGPUaaSAttributes)
		field string
	}{
		{name: "driver version", set: func(a *v1alpha1.OpenGPUaaSAttributes) { a.DriverVersion = "a b" }, field: "attributes.driverVersion"},
		{name: "cuda version", set: func(a *v1alpha1.OpenGPUaaSAttributes) { a.CUDAVersion = "a b" }, field: "attributes.cudaVersion"},
	} {
		t.Run("invalid "+tt.name, func(t *testing.T) {
			bad := customSpec()
			tt.set(&bad.Attributes)
			if err := FromSpec(bad, Images{}).Validate("opengpuaas-operator", "apps.example.com"); err == nil || !strings.Contains(err.Error(), tt.field) {
				t.Errorf("%s \"a b\": %v, want refused", tt.field, err)
			}
		})
	}
}

// TestRenderMIGMode: spec.mig reaches the controller through the policy
// parameters, next to the levels: migMode (default Static) and
// migTechnologyPreviewAcknowledged ("true" only when acknowledged).
// Validate refuses Dynamic without the acknowledgment, as the CRD does.
func TestRenderMIGMode(t *testing.T) {
	for _, tt := range []struct {
		name          string
		mig           v1alpha1.OpenGPUaaSMIG
		mode, ack     string
		wantRefused   bool
		refusedReason string
	}{
		{name: "default", mode: "Static", ack: "false"},
		{name: "static", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Static"}, mode: "Static", ack: "false"},
		{name: "dynamic acknowledged", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Dynamic", TechnologyPreviewAcknowledged: true}, mode: "Dynamic", ack: "true"},
		{name: "dynamic not acknowledged", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Dynamic"}, wantRefused: true, refusedReason: "Technology Preview"},
		{name: "unknown mode", mig: v1alpha1.OpenGPUaaSMIG{Mode: "Mixed"}, wantRefused: true, refusedReason: "mig.mode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := customSpec()
			spec.MIG = tt.mig
			s := FromSpec(spec, Images{})
			err := s.Validate("opengpuaas-operator", "apps.example.com")
			if tt.wantRefused {
				if err == nil || !strings.Contains(err.Error(), tt.refusedReason) {
					t.Fatalf("Validate = %v, want refused (%s)", err, tt.refusedReason)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r, err := Render(s)
			if err != nil {
				t.Fatal(err)
			}
			cm := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap))
			if cm.Data["migMode"] != tt.mode || cm.Data["migTechnologyPreviewAcknowledged"] != tt.ack {
				t.Errorf("migMode=%q migTechnologyPreviewAcknowledged=%q, want %q, %q",
					cm.Data["migMode"], cm.Data["migTechnologyPreviewAcknowledged"], tt.mode, tt.ack)
			}
		})
	}
}

// monitoringObjects are the objects the monitoring mode changes (decision
// 84), by kind and name.
var monitoringObjects = [][2]string{
	{"Namespace", "opengpuaas"},
	{"ServiceAccount", MetricsScraperSA},
	{"Secret", MetricsScraperSecret},
	{"ClusterRoleBinding", "opengpuaas-metrics-reader"},
	{"ServiceMonitor", "opengpuaas-controller"},
	{"ServiceMonitor", "opengpuaas-portal"},
	{"NetworkPolicy", "opengpuaas-controller-metrics"},
	{"NetworkPolicy", "opengpuaas-portal-metrics"},
}

// TestRenderMonitoringPlatformDefault pins the default (decision 84): an
// empty spec.monitoring renders today's platform scrape, the label, the
// platform Prometheus' Role and binding, its own token file, and no scraper
// ServiceAccount or token Secret.
func TestRenderMonitoringPlatformDefault(t *testing.T) {
	s := FromSpec(baseSpec(), baseImages)
	if s.MonitoringMode != v1alpha1.MonitoringPlatform {
		t.Errorf("default monitoring mode %q, want %q", s.MonitoringMode, v1alpha1.MonitoringPlatform)
	}
	r, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	ns := r.Find("Namespace", "opengpuaas")
	if ns.GetLabels()["openshift.io/cluster-monitoring"] != "true" || ns.GetAnnotations()[MonitoringAnnotation] != "" {
		t.Errorf("namespace labels %v annotations %v, want the platform label and no monitoring marker", ns.GetLabels(), ns.GetAnnotations())
	}
	if r.Find("Role", "prometheus-k8s") == nil || r.Find("RoleBinding", "prometheus-k8s") == nil {
		t.Error("the platform Prometheus' Role or RoleBinding is not rendered")
	}
	if r.Find("ServiceAccount", MetricsScraperSA) != nil || r.Find("Secret", MetricsScraperSecret) != nil {
		t.Error("the scraper ServiceAccount or its token Secret is rendered in Platform mode")
	}
	for _, name := range []string{"opengpuaas-controller", "opengpuaas-portal"} {
		eps, _, _ := unstructured.NestedSlice(r.Find("ServiceMonitor", name).Object, "spec", "endpoints")
		if eps[0].(map[string]any)["bearerTokenFile"] == nil {
			t.Errorf("ServiceMonitor %s lost bearerTokenFile in Platform mode", name)
		}
	}
}

// TestRenderMonitoringUserWorkload: spec.monitoring.mode UserWorkload
// renders what the Kustomize component user-workload-monitoring renders
// (decision 84), object for object, read from the test overlay; the
// platform Prometheus' Role and binding are left out, the ServiceAccount is
// applied with the namespace and the token Secret before the
// ServiceMonitors. In another namespace, the binding's subject and the
// Secret follow it.
func TestRenderMonitoringUserWorkload(t *testing.T) {
	spec := baseSpec()
	spec.Monitoring.Mode = v1alpha1.MonitoringUserWorkload
	r, err := Render(FromSpec(spec, baseImages))
	if err != nil {
		t.Fatal(err)
	}
	var tool string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			tool = p
			break
		}
	}
	if tool == "" {
		t.Fatal("neither kubectl nor oc on PATH: the overlay cannot be rendered")
	}
	out, err := exec.Command(tool, "kustomize", filepath.Join("..", "pools", "testdata", "overlay-user-workload")).Output()
	if err != nil {
		t.Fatalf("kustomize the user workload test overlay: %v", err)
	}
	want := map[[2]string]map[string]any{}
	for _, doc := range bytes.Split(bytes.ReplaceAll(out, []byte("\r\n"), []byte("\n")), []byte("\n---\n")) {
		var m map[string]any
		if err := yaml.Unmarshal(doc, &m); err != nil {
			t.Fatal(err)
		}
		u := unstructured.Unstructured{Object: m}
		want[[2]string{u.GetKind(), u.GetName()}] = m
	}
	for _, kn := range monitoringObjects {
		w := &unstructured.Unstructured{Object: want[kn]}
		if w.Object == nil {
			t.Fatalf("the test overlay has no %s %s", kn[0], kn[1])
		}
		if clusterScoped[kn[0]] {
			unstructured.RemoveNestedField(w.Object, "metadata", "namespace")
		}
		got := r.Find(kn[0], kn[1])
		if got == nil {
			t.Errorf("%s %s is not rendered", kn[0], kn[1])
			continue
		}
		got = got.DeepCopy()
		labels := got.GetLabels()
		delete(labels, ManagedByLabel)
		delete(labels, ApplicationNamespaceLabel)
		got.SetLabels(labels)
		if !reflect.DeepEqual(got.Object, w.Object) {
			g, _ := yaml.Marshal(got.Object)
			wy, _ := yaml.Marshal(w.Object)
			t.Errorf("%s %s differs from the component's:\n--- rendered\n%s\n--- component\n%s", kn[0], kn[1], g, wy)
		}
	}
	if r.Find("Role", "prometheus-k8s") != nil || r.Find("RoleBinding", "prometheus-k8s") != nil {
		t.Error("the platform Prometheus' Role or RoleBinding is rendered in UserWorkload mode")
	}
	if !slices.ContainsFunc(r[PartNamespace], func(u *unstructured.Unstructured) bool { return u.GetName() == MetricsScraperSA }) {
		t.Errorf("the scraper ServiceAccount is not in the part %s", PartNamespace)
	}
	if m := r[PartMonitoring]; len(m) == 0 || m[0].GetKind() != "Secret" {
		t.Errorf("the part %s does not start with the token Secret", PartMonitoring)
	}

	spec.Namespace = "gpu-apps"
	r, err = Render(FromSpec(spec, baseImages))
	if err != nil {
		t.Fatal(err)
	}
	crb := decode[rbacv1.ClusterRoleBinding](t, r.Find("ClusterRoleBinding", "opengpuaas-metrics-reader"))
	if want := []rbacv1.Subject{{Kind: "ServiceAccount", Name: MetricsScraperSA, Namespace: "gpu-apps"}}; !reflect.DeepEqual(crb.Subjects, want) {
		t.Errorf("metrics reader subjects %+v, want %+v", crb.Subjects, want)
	}
	if sec := r.Find("Secret", MetricsScraperSecret); sec == nil || sec.GetNamespace() != "gpu-apps" {
		t.Errorf("token Secret %v, want it in gpu-apps", sec)
	}
}

// TestRenderMaintenanceWebhookVolume (decision 87): off by default, the
// controller gets no volume, mount or flag; spec.maintenanceWebhook.secret
// mounts that Secret read-only, optional, mode 0440, and passes the
// directory. The portal and the proxy never get it.
func TestRenderMaintenanceWebhookVolume(t *testing.T) {
	webhookVolume := func(d *appsv1.Deployment) (*corev1.Volume, *corev1.VolumeMount) {
		var v *corev1.Volume
		var m *corev1.VolumeMount
		for i := range d.Spec.Template.Spec.Volumes {
			if d.Spec.Template.Spec.Volumes[i].Name == MaintenanceWebhookVolume {
				v = &d.Spec.Template.Spec.Volumes[i]
			}
		}
		for i := range d.Spec.Template.Spec.Containers[0].VolumeMounts {
			if d.Spec.Template.Spec.Containers[0].VolumeMounts[i].Name == MaintenanceWebhookVolume {
				m = &d.Spec.Template.Spec.Containers[0].VolumeMounts[i]
			}
		}
		return v, m
	}
	_, off := renderCustom(t)
	for _, name := range []string{ControllerDeployment, PortalDeployment, ProxyDeployment} {
		if v, m := webhookVolume(decode[appsv1.Deployment](t, off.Find("Deployment", name))); v != nil || m != nil {
			t.Errorf("off: %s has the webhook volume %+v, mount %+v", name, v, m)
		}
		if _, ok := argsOf(t, off, name)["--maintenance-webhook-dir"]; ok {
			t.Errorf("off: %s has --maintenance-webhook-dir", name)
		}
	}

	spec := customSpec()
	spec.MaintenanceWebhook.Secret = "chat-hook"
	s := FromSpec(spec, Images{})
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
		t.Fatal(err)
	}
	r, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	d := decode[appsv1.Deployment](t, r.Find("Deployment", ControllerDeployment))
	v, m := webhookVolume(d)
	if v == nil || v.Secret == nil || v.Secret.SecretName != "chat-hook" || v.Secret.Optional == nil || !*v.Secret.Optional ||
		v.Secret.DefaultMode == nil || *v.Secret.DefaultMode != 0o440 {
		t.Errorf("volume %+v", v)
	}
	if m == nil || !m.ReadOnly || m.MountPath != MaintenanceWebhookDir {
		t.Errorf("mount %+v", m)
	}
	if got := argsOf(t, r, ControllerDeployment)["--maintenance-webhook-dir"]; got != MaintenanceWebhookDir {
		t.Errorf("--maintenance-webhook-dir=%q, want %s", got, MaintenanceWebhookDir)
	}
	for _, name := range []string{PortalDeployment, ProxyDeployment} {
		if v, m := webhookVolume(decode[appsv1.Deployment](t, r.Find("Deployment", name))); v != nil || m != nil {
			t.Errorf("on: %s has the webhook volume", name)
		}
	}

	// The Kustomize route renders the same pod: deploy/base with
	// deploy/components/maintenance-webhook equals the operator's render
	// with the component's Secret name.
	tool, err := exec.LookPath("kubectl")
	if err != nil {
		if tool, err = exec.LookPath("oc"); err != nil {
			t.Fatal("neither kubectl nor oc on PATH")
		}
	}
	out, err := exec.Command(tool, "kustomize", filepath.Join("testdata", "maintenance-webhook")).Output()
	if err != nil {
		t.Fatalf("kustomize the component: %v", err)
	}
	var fromComponent *appsv1.Deployment
	for _, doc := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n---\n") {
		var u unstructured.Unstructured
		if err := yaml.Unmarshal([]byte(doc), &u.Object); err != nil {
			t.Fatal(err)
		}
		if u.GetKind() == "Deployment" && u.GetName() == ControllerDeployment {
			fromComponent = decode[appsv1.Deployment](t, &u)
		}
	}
	base := baseSpec()
	base.MaintenanceWebhook.Secret = "opengpuaas-maintenance-webhook"
	rb, err := Render(FromSpec(base, baseImages))
	if err != nil {
		t.Fatal(err)
	}
	fromOperator := decode[appsv1.Deployment](t, rb.Find("Deployment", ControllerDeployment))
	if fromComponent == nil || !reflect.DeepEqual(fromComponent.Spec.Template.Spec, fromOperator.Spec.Template.Spec) {
		g, _ := yaml.Marshal(fromComponent)
		w, _ := yaml.Marshal(fromOperator.Spec.Template.Spec)
		t.Errorf("the component's controller pod differs from the operator's:\n--- component\n%s\n--- operator\n%s", g, w)
	}

	// A name that is no Secret name is refused.
	spec.MaintenanceWebhook.Secret = "Not_A_Name"
	if err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com"); err == nil || !strings.Contains(err.Error(), "maintenanceWebhook.secret") {
		t.Errorf("Validate = %v, want maintenanceWebhook.secret refused", err)
	}
}
