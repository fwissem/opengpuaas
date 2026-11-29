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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// baseImages are the images deploy/base carries.
var baseImages = Images{
	Application:   "example.invalid/dra-gpu-portal:latest",
	OAuthProxy:    "example.invalid/oauth-proxy:latest",
	AllocationPod: "registry.access.redhat.com/ubi9/ubi-micro@sha256:dbd325b96bcd432dd42816d31412bdf1dc0fb973b79ed310344bc23c76c068db",
}

const (
	digestA = "registry.example.com/dra-gpu-portal@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digestB = "registry.example.com/ose-oauth-proxy-rhel9@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	digestC = "registry.example.com/ubi9/ubi-micro@sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

// TestEmbeddedBaseIsCurrent checks that the embedded render equals what
// kustomize renders from deploy/base now (run make operator-manifests when it
// fails). It needs kubectl or oc on PATH and is skipped without them.
func TestEmbeddedBaseIsCurrent(t *testing.T) {
	var tool string
	for _, name := range []string{"kubectl", "oc"} {
		if p, err := exec.LookPath(name); err == nil {
			tool = p
			break
		}
	}
	if tool == "" {
		t.Skip("neither kubectl nor oc on PATH: cannot render deploy/base to compare")
	}
	out, err := exec.Command(tool, "kustomize", filepath.Join("..", "..", "deploy", "base")).Output()
	if err != nil {
		t.Fatalf("%s kustomize deploy/base: %v", tool, err)
	}
	norm := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }
	if !bytes.Equal(norm(out), norm(baseYAML)) {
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

func customSpec() v1alpha1.DRAGPUPortalSpec {
	pos := "slot"
	grace := metav1.Duration{Duration: 48 * time.Hour}
	return v1alpha1.DRAGPUPortalSpec{
		Namespace:             "gpu-apps",
		Images:                v1alpha1.DRAGPUPortalImages{Application: digestA, OAuthProxy: digestB, AllocationPod: digestC},
		Route:                 v1alpha1.DRAGPUPortalRoute{Host: "gpu-portal.apps.example.com"},
		Pools:                 []string{"gpu-x.example.com", "gpu-y.example.com", "gpu-z.example.com"},
		ExtendedResourceNames: []string{"example.com/gpu"},
		Attributes:            v1alpha1.DRAGPUPortalAttributes{Product: "productName", Card: "parentUUID", Position: &pos},
		OptInLabel:            "example.com/gpu-enabled",
		MaxDuration:           &metav1.Duration{Duration: 72 * time.Hour},
		DefaultDuration:       &metav1.Duration{Duration: 8 * time.Hour},
		ExpiryGrace:           &grace,
		Placement: v1alpha1.DRAGPUPortalPlacement{
			Packing: "none", SerializePerPool: ptr(false), SerializeTimeout: &metav1.Duration{Duration: 10 * time.Minute},
			PositionPreference: ptr(true), MoveUnusedReservations: ptr(true), MoveInterval: &metav1.Duration{Duration: 90 * time.Minute},
		},
		Secrets: v1alpha1.DRAGPUPortalSecrets{Session: "my-session", OAuthClient: "my-oauth"},
		Resources: v1alpha1.DRAGPUPortalResources{Controller: &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
		}},
		AllocationPod: v1alpha1.DRAGPUPortalAllocationPod{TolerationKeys: []string{"nvidia.com/gpu", "example.com/dedicated"}},
		NodePlacement: v1alpha1.DRAGPUPortalNodePlacement{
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
	if err := s.Validate("dra-gpu-portal-operator", "apps.example.com"); err != nil {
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

	ctrlSA := "system:serviceaccount:gpu-apps:dra-gpu-portal-controller"
	portalSA := "system:serviceaccount:gpu-apps:dra-gpu-portal-portal"
	pools := strings.Join(s.Pools, ",")

	c := argsOf(t, r, ControllerDeployment)
	for k, v := range map[string]string{
		"--pools": pools, "--allocation-pod-image": digestC, "--opt-in-label": s.OptInLabel, "--max-duration": "72h",
		"--product-attribute": "productName", "--card-attribute": "parentUUID", "--policy-params": "gpu-apps/dra-gpu-portal-policy-params",
		"--packing": "none", "--serialize-per-pool": "false", "--serialize-timeout": "10m", "--position-attribute": "slot",
		"--position-preference": "true", "--move-unused-reservations": "true", "--move-interval": "1h30m", "--expiry-grace": "48h",
		"--allocation-pod-tolerations": "nvidia.com/gpu,example.com/dedicated",
	} {
		if c[k] != v {
			t.Errorf("controller %s=%q, want %q", k, c[k], v)
		}
	}
	p := argsOf(t, r, PortalDeployment)
	for k, v := range map[string]string{
		"--pools": pools, "--opt-in-label": s.OptInLabel, "--max-duration": "72h", "--default-duration": "8h",
		"--product-attribute": "productName", "--card-attribute": "parentUUID",
	} {
		if p[k] != v {
			t.Errorf("portal %s=%q, want %q", k, p[k], v)
		}
	}
	if got := argsOf(t, r, ProxyDeployment)["--upstream"]; got != "https://dra-gpu-portal-portal.gpu-apps.svc:8443" {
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
	wantCM := map[string]string{"pools": pools, "optInLabel": s.OptInLabel, "maxDuration": "72h", "controllerServiceAccount": ctrlSA, "portalServiceAccount": portalSA}
	if !reflect.DeepEqual(cm.Data, wantCM) {
		t.Errorf("parameters %v, want %v", cm.Data, wantCM)
	}

	// The literals of every policy agree with the arguments and the ConfigMap.
	want := map[string]string{
		"controllerServiceAccount":    strconv.Quote(cm.Data["controllerServiceAccount"]),
		"portalServiceAccount":        strconv.Quote(cm.Data["portalServiceAccount"]),
		"optInLabel":                  strconv.Quote(c["--opt-in-label"]),
		"pools":                       celList(strings.Split(c["--pools"], ",")),
		"allocationPodImage":          strconv.Quote(c["--allocation-pod-image"]),
		"extendedResourceNames":       `["example.com/gpu"]`,
		"allocationPodTolerationKeys": celList(strings.Split(c["--allocation-pod-tolerations"], ",")),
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
	b := decode[admissionregistrationv1.ValidatingAdmissionPolicyBinding](t, r.Find("ValidatingAdmissionPolicyBinding", paramsPolicyBinding))
	if b.Spec.ParamRef.Namespace != "gpu-apps" {
		t.Errorf("gpuassignment-policy binding reads parameters from %s", b.Spec.ParamRef.Namespace)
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
			for _, leftover := range []string{":dra-gpu-portal:", ".dra-gpu-portal.svc", "namespace: dra-gpu-portal\n", "dra-gpu-portal/dra-gpu-portal-policy-params", `request.namespace == "dra-gpu-portal"`} {
				if bytes.Contains(data, []byte(leftover)) {
					t.Errorf("%s %s still contains %q", u.GetKind(), u.GetName(), leftover)
				}
			}
		}
	}
}

// TestConfigMapsCarryOnlyOperatorKeys checks the field-manager boundary:
// the operator applies only its five parameter keys and the public URL, so
// server-side apply never takes the controller's sizes.* keys or the
// administrators' fullCardOnly.* and move keys.
func TestConfigMapsCarryOnlyOperatorKeys(t *testing.T) {
	_, r := renderCustom(t)
	for _, u := range r[PartConfiguration] {
		data, _, _ := unstructured.NestedStringMap(u.Object, "data")
		var keys []string
		for k := range data {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		want := []string{"controllerServiceAccount", "maxDuration", "optInLabel", "pools", "portalServiceAccount"}
		if !slices.Equal(keys, want) {
			t.Errorf("ConfigMap %s applies keys %v, want %v", u.GetName(), keys, want)
		}
		for _, k := range keys {
			for _, foreign := range []string{"sizes.", "fullCardOnly.", "moveUnusedReservations", "moveInterval"} {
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
	saved := baseYAML
	t.Cleanup(func() { baseYAML = saved })
	baseYAML = append(slices.Clone(saved), []byte("---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: x\n")...)
	if _, err := Render(FromSpec(baseSpec(), baseImages)); err == nil || !strings.Contains(err.Error(), "Secret") {
		t.Fatalf("Render accepted an unknown kind: %v", err)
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
