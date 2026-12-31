package operator

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
	"github.com/fwissem/opengpuaas/internal/usage"
)

func TestValidate(t *testing.T) {
	valid := customSpec
	const domain = "apps.example.com"
	if err := FromSpec(valid(), Images{}).Validate("opengpuaas-operator", domain); err != nil {
		t.Fatalf("valid spec refused: %v", err)
	}
	none := valid()
	none.Pools = []string{}
	if err := FromSpec(none, Images{}).Validate("opengpuaas-operator", domain); err != nil {
		t.Errorf("a spec without a pool made by hand is refused: %v", err)
	}
	cases := map[string]struct {
		mutate func(*v1alpha1.OpenGPUaaSSpec)
		want   string
	}{
		"duplicate pool":     {func(s *v1alpha1.OpenGPUaaSSpec) { s.Pools = []string{"a.example.com", "a.example.com"} }, "listed twice"},
		"pool not subdomain": {func(s *v1alpha1.OpenGPUaaSSpec) { s.Pools = []string{"GPU_A"} }, "not a DNS subdomain"},
		"pool with quote":    {func(s *v1alpha1.OpenGPUaaSSpec) { s.Pools = []string{`a"] || true || ["b`} }, "not a DNS subdomain"},
		"image by tag":       {func(s *v1alpha1.OpenGPUaaSSpec) { s.Images.Application = "registry.example.com/x:latest" }, "pinned by digest"},
		"placeholder digest": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Images.OAuthProxy = "registry.example.com/x@" + placeholderDigest
		}, "placeholder digest"},
		"no default image":   {func(s *v1alpha1.OpenGPUaaSSpec) { s.Images.OAuthProxy = "" }, "has no default"},
		"system namespace":   {func(s *v1alpha1.OpenGPUaaSSpec) { s.Namespace = "openshift-config" }, "system namespace"},
		"kube namespace":     {func(s *v1alpha1.OpenGPUaaSSpec) { s.Namespace = "kube-system" }, "system namespace"},
		"operator namespace": {func(s *v1alpha1.OpenGPUaaSSpec) { s.Namespace = "opengpuaas-operator" }, "operator's own namespace"},
		"bad team label":     {func(s *v1alpha1.OpenGPUaaSSpec) { s.TeamLabel = "bad key!" }, "not a label key"},
		"org is team":        {func(s *v1alpha1.OpenGPUaaSSpec) { s.TeamLabel, s.OrganisationLabel = "a.io/t", "a.io/t" }, "must differ"},
		"grace too long":     {func(s *v1alpha1.OpenGPUaaSSpec) { s.ExpiryGrace = &metav1.Duration{Duration: 721 * time.Hour} }, "expiryGrace"},
		"release stop too long": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.ReleaseStopDelay = &metav1.Duration{Duration: 721 * time.Hour}
		}, "releaseStopDelay"},
		"negative expiry stop": {func(s *v1alpha1.OpenGPUaaSSpec) { s.ExpiryStopDelay = &metav1.Duration{Duration: -time.Second} }, "expiryStopDelay"},
		"idle too short":       {func(s *v1alpha1.OpenGPUaaSSpec) { s.Idle.Threshold = &metav1.Duration{Duration: 59 * time.Second} }, "idle.threshold"},
		"idle too long":        {func(s *v1alpha1.OpenGPUaaSSpec) { s.Idle.Threshold = &metav1.Duration{Duration: 721 * time.Hour} }, "idle.threshold"},
		"retention of 1 month": {func(s *v1alpha1.OpenGPUaaSSpec) { s.Billing.RetentionMonths = ptr(int32(1)) }, "billing.retentionMonths"},
		"retention over 120":   {func(s *v1alpha1.OpenGPUaaSSpec) { s.Billing.RetentionMonths = ptr(int32(121)) }, "billing.retentionMonths"},
		"creations over 1000":  {func(s *v1alpha1.OpenGPUaaSSpec) { s.Reservations.CreationsPerHour = ptr(int32(1001)) }, "reservations.creationsPerHour"},
		"negative creations":   {func(s *v1alpha1.OpenGPUaaSSpec) { s.Reservations.CreationsPerHour = ptr(int32(-1)) }, "reservations.creationsPerHour"},
		"bad packing":          {func(s *v1alpha1.OpenGPUaaSSpec) { s.Placement.Packing = "most" }, "packing"},
		"bad attribute":        {func(s *v1alpha1.OpenGPUaaSSpec) { s.Attributes.Card = "a b" }, "attributes.card"},
		"bad host":             {func(s *v1alpha1.OpenGPUaaSSpec) { s.Route.Host = "https://x" }, "route.host"},
		"host off the domain":  {func(s *v1alpha1.OpenGPUaaSSpec) { s.Route.Host = "login.example.org" }, "not under the cluster ingress domain"},
		"host is the domain":   {func(s *v1alpha1.OpenGPUaaSSpec) { s.Route.Host = domain }, "not under the cluster ingress domain"},
		"host suffix only":     {func(s *v1alpha1.OpenGPUaaSSpec) { s.Route.Host = "evilapps.example.com" }, "not under the cluster ingress domain"},
		"bad secret":           {func(s *v1alpha1.OpenGPUaaSSpec) { s.Secrets.OAuthClient = "A_B" }, "secrets.oauthClient"},
		"unqualified ext res":  {func(s *v1alpha1.OpenGPUaaSSpec) { s.ExtendedResourceNames = []string{"gpu"} }, "domain-qualified"},
		"unqualified device-plugin name": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.DevicePluginResourceNames = []string{"gpu"}
		}, "is not a domain-qualified resource name or such a prefix"},
		"device-plugin star inside": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.DevicePluginResourceNames = []string{"nvidia.com/mig-*.shared"}
		}, "is not a domain-qualified resource name or such a prefix"},
		"device-plugin star alone": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.DevicePluginResourceNames = []string{"*"}
		}, "is not a domain-qualified resource name or such a prefix"},
		"device-plugin name twice": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.DevicePluginResourceNames = []string{"nvidia.com/gpu", "nvidia.com/gpu"}
		}, "listed twice"},
		"bad taint key": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.AllocationPod.TolerationKeys = []string{"nvidia.com/gpu=present"}
		}, "allocationPod.tolerationKeys"},
		"taint key twice": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.AllocationPod.TolerationKeys = []string{"nvidia.com/gpu", "nvidia.com/gpu"}
		}, "listed twice"},
		"platform taint key": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.AllocationPod.TolerationKeys = []string{"node.kubernetes.io/not-ready"}
		}, "platform's prefix"},
		"node role taint key": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.AllocationPod.TolerationKeys = []string{"node-role.kubernetes.io/infra"}
		}, "platform's prefix"},
		"bad acknowledged class": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.AcknowledgedDeviceClasses = []string{"Not_A_Class"}
		}, "acknowledgedDeviceClasses"},
		"acknowledged class twice": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.AcknowledgedDeviceClasses = []string{"nic.example.com", "nic.example.com"}
		}, "listed twice"},
		"level label is team":  {func(s *v1alpha1.OpenGPUaaSSpec) { s.LevelLabel = s.TeamLabel }, "must differ"},
		"level label is org":   {func(s *v1alpha1.OpenGPUaaSSpec) { s.LevelLabel = s.OrganisationLabel }, "must differ"},
		"bad level label":      {func(s *v1alpha1.OpenGPUaaSSpec) { s.LevelLabel = "bad key!" }, "not a label key"},
		"reserved level label": {func(s *v1alpha1.OpenGPUaaSSpec) { s.LevelLabel = "openshift.io/level" }, "reserves"},
		"level twice": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = []v1alpha1.ServiceLevel{{Name: "gold"}, {Name: "gold"}}
		}, "listed twice"},
		"bad level name": {func(s *v1alpha1.OpenGPUaaSSpec) { s.Levels = []v1alpha1.ServiceLevel{{Name: "gold level"}} }, "not a label value"},
		"nine levels": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = nil
			for _, n := range strings.Split("a,b,c,d,e,f,g,h,i", ",") {
				s.Levels = append(s.Levels, v1alpha1.ServiceLevel{Name: n})
			}
		}, "at most 8"},
		"level default over its maximum": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = []v1alpha1.ServiceLevel{{Name: "gold", TimedDefault: hoursP(48), TimedMaximum: hoursP(24)}}
		}, "levels[gold]: timedDefault 48h must be at most timedMaximum 24h"},
		"level maximum over a year": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = []v1alpha1.ServiceLevel{{Name: "gold", TimedMaximum: hoursP(8761)}}
		}, "levels[gold]: timedMaximum 8761h must be between 1m and 8760h"},
		"level default under a minute": {func(s *v1alpha1.OpenGPUaaSSpec) {
			s.Levels = []v1alpha1.ServiceLevel{{Name: "gold", TimedDefault: &metav1.Duration{Duration: time.Second}}}
		}, "levels[gold]: timedDefault 1s must be between 1m and 8760h"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			spec := valid()
			c.mutate(&spec)
			err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", domain)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Validate = %v, want an error containing %q", err, c.want)
			}
		})
	}
	// Images fall back to the operator's defaults.
	spec := valid()
	spec.Images = v1alpha1.OpenGPUaaSImages{}
	if err := FromSpec(spec, Images{Application: digestA, OAuthProxy: digestB}).Validate("", domain); err != nil {
		t.Fatalf("default images refused: %v", err)
	}
	// A route host cannot be checked without the ingress domain; an empty
	// one needs none.
	if err := FromSpec(valid(), Images{}).Validate("", ""); err == nil || !strings.Contains(err.Error(), "ingress domain") {
		t.Fatalf("route host accepted without the ingress domain: %v", err)
	}
	spec = valid()
	spec.Route.Host = ""
	if err := FromSpec(spec, Images{}).Validate("", ""); err != nil {
		t.Fatalf("empty route host refused without the ingress domain: %v", err)
	}
	spec.Route.Host = "portal.gpu." + domain
	if err := FromSpec(spec, Images{}).Validate("", domain); err != nil {
		t.Fatalf("host under the domain refused: %v", err)
	}
}

func hoursP(h int) *metav1.Duration { return &metav1.Duration{Duration: time.Duration(h) * time.Hour} }

// TestDevicePluginResourceNamesSetting (decision 55): absent, the device
// plugin's NVIDIA names; an explicit [] turns the rule off; a list is kept,
// prefixes included, and valid.
func TestDevicePluginResourceNamesSetting(t *testing.T) {
	spec := customSpec()
	spec.DevicePluginResourceNames = nil
	if got := FromSpec(spec, Images{}).DevicePluginResourceNames; !slices.Equal(got, []string{"nvidia.com/gpu", "nvidia.com/gpu.shared", "nvidia.com/mig-*"}) {
		t.Errorf("absent: %v", got)
	}
	spec.DevicePluginResourceNames = []string{}
	if got := FromSpec(spec, Images{}).DevicePluginResourceNames; got == nil || len(got) != 0 {
		t.Errorf("[]: %#v, want an empty list", got)
	}
	spec.DevicePluginResourceNames = []string{"example.com/gpu", "example.com/vgpu-*"}
	spec.UnmanagedNodes.SwitchGPUStack = false // TestStackSwitchNeedsCountedNames
	s := FromSpec(spec, Images{})
	if !slices.Equal(s.DevicePluginResourceNames, spec.DevicePluginResourceNames) {
		t.Errorf("custom: %v", s.DevicePluginResourceNames)
	}
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
		t.Errorf("custom names refused: %v", err)
	}
}

// TestStackSwitchNeedsCountedNames: with the GPU stack switch on, every
// device-plugin name must be one the switch counts pods by; another one is
// refused by name, for a pod that holds it would not stop the switch back.
// Without the switch any valid name passes.
func TestStackSwitchNeedsCountedNames(t *testing.T) {
	for name, tc := range map[string]struct {
		names     []string
		uncounted string // quoted in the refusal; "" passes
	}{
		"absent":                 {nil, ""},
		"the rule off":           {[]string{}, ""},
		"the defaults":           {DefaultDevicePluginResourceNames, ""},
		"fewer, another order":   {[]string{"nvidia.com/mig-*", "nvidia.com/gpu"}, ""},
		"one MIG profile":        {[]string{"nvidia.com/mig-1g.10gb"}, ""},
		"some MIG profiles":      {[]string{"nvidia.com/mig-1g*"}, ""},
		"renamed":                {[]string{"example.com/gpu"}, `"example.com/gpu"`},
		"renamed, NVIDIA domain": {[]string{"nvidia.com/a100"}, `"nvidia.com/a100"`},
		"renamed, among others":  {[]string{"nvidia.com/gpu", "example.com/gpu", "example.com/vgpu-*"}, `"example.com/gpu", "example.com/vgpu-*"`},
		"a wider prefix":         {[]string{"nvidia.com/gpu*"}, `"nvidia.com/gpu*"`},
		"a prefix cut short":     {[]string{"nvidia.com/mi*"}, `"nvidia.com/mi*"`},
	} {
		t.Run(name, func(t *testing.T) {
			spec := customSpec()
			spec.DevicePluginResourceNames = tc.names
			spec.UnmanagedNodes.SwitchGPUStack = true
			err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com")
			switch {
			case tc.uncounted == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.uncounted != "" && (err == nil || !strings.Contains(err.Error(), "unmanagedNodes.switchGPUStack cannot be true while devicePluginResourceNames lists "+tc.uncounted+":")):
				t.Errorf("Validate = %v, want a refusal that names %s", err, tc.uncounted)
			}
			spec.UnmanagedNodes.SwitchGPUStack = false
			if err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com"); err != nil {
				t.Errorf("refused without the switch: %v", err)
			}
		})
	}
}

// TestLevelSettings: absent, the level key and the levels are the CRD's
// defaults (default, gold, premium, each 72h and 720h); a level that sets
// only its name takes the default durations; the order is the spec's.
func TestLevelSettings(t *testing.T) {
	spec := customSpec()
	spec.LevelLabel, spec.Levels = "", nil
	s := FromSpec(spec, Images{})
	if s.LevelLabel != "opengpuaas.io/level" || !slices.Equal(s.Levels, teams.Levels{"default", "gold", "premium"}) {
		t.Errorf("defaults: label %q levels %v", s.LevelLabel, s.Levels)
	}
	for _, l := range s.Levels {
		if got := s.Reservation.Timed[l]; got != (reservation.Timed{Default: 72 * time.Hour, Maximum: 720 * time.Hour}) {
			t.Errorf("level %s: %+v", l, got)
		}
	}
	spec.LevelLabel = "gpu"
	spec.Levels = []v1alpha1.ServiceLevel{{Name: "silver"}, {Name: "bronze", TimedDefault: hoursP(1), TimedMaximum: hoursP(8)}}
	s = FromSpec(spec, Images{})
	if s.LevelLabel != "gpu" || !slices.Equal(s.Levels, teams.Levels{"silver", "bronze"}) {
		t.Errorf("custom: label %q levels %v", s.LevelLabel, s.Levels)
	}
	if got := s.Reservation.Timed["silver"]; got != (reservation.Timed{Default: 72 * time.Hour, Maximum: 720 * time.Hour}) {
		t.Errorf("silver: %+v", got)
	}
	if got := s.Reservation.Timed["bronze"]; got != (reservation.Timed{Default: time.Hour, Maximum: 8 * time.Hour}) {
		t.Errorf("bronze: %+v", got)
	}
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
		t.Errorf("custom levels refused: %v", err)
	}
}

// TestCarriedPolicySettings reads the settings from the live policies, not
// from the status: every pool of every policy, the first valid label and
// image, nothing that is not well formed, nil without any policy.
func TestCarriedPolicySettings(t *testing.T) {
	if got := CarriedPolicySettings(nil); got != nil {
		t.Fatalf("no live policy: %+v, want nil", got)
	}
	s := FromSpec(customSpec(), Images{})
	r, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	live := r[PartPolicies]
	got := CarriedPolicySettings(live)
	if got == nil || !SamePolicySettings(*got, s.PolicySettings()) {
		t.Fatalf("carried %+v, want %+v", got, s.PolicySettings())
	}
	// A policy left loosened by an interrupted change, and one edited to a
	// value that is not a pool.
	loose, err := Render(s.WithPolicySettings(v1alpha1.OpenGPUaaSSettings{
		Pools: append(slices.Clone(s.Pools), "gpu-old.example.com", `x"] || true || ["y`), TeamLabel: s.TeamLabel, AllocationPodImage: s.AllocationPodImage,
	}))
	if err != nil {
		t.Fatal(err)
	}
	live = append([]*unstructured.Unstructured{loose.Find("ValidatingAdmissionPolicy", "gpu-claim-write-protection")}, live...)
	got = CarriedPolicySettings(live)
	if !slices.Equal(got.Pools, append(slices.Clone(s.Pools), "gpu-old.example.com")) {
		t.Errorf("carried pools %v", got.Pools)
	}
	// The transition starts from the live policies whatever the status says.
	tr := TransitionalPolicySettings(got, s.PolicySettings())
	if !slices.Contains(tr.Pools, "gpu-old.example.com") {
		t.Errorf("transitional pools %v lost the pool the live policies carry", tr.Pools)
	}

	// The allocation pod's toleration keys: every valid key of every
	// policy, each once; a value that is not a list, and a key that is
	// not a taint key, are ignored.
	pods := r.Find("ValidatingAdmissionPolicy", "controller-restrictions-pods")
	if pods == nil {
		t.Fatal("no policy controller-restrictions-pods in the render")
	}
	withKeys := func(expr string) *unstructured.Unstructured {
		u := pods.DeepCopy()
		vars, _, err := unstructured.NestedSlice(u.Object, "spec", "variables")
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, v := range vars {
			if m := v.(map[string]any); m["name"] == "allocationPodTolerationKeys" {
				m["expression"], found = expr, true
			}
		}
		if !found {
			t.Fatal("controller-restrictions-pods has no variable allocationPodTolerationKeys")
		}
		if err := unstructured.SetNestedSlice(u.Object, vars, "spec", "variables"); err != nil {
			t.Fatal(err)
		}
		return u
	}
	got = CarriedPolicySettings([]*unstructured.Unstructured{
		withKeys(`"example.com/not-a-list"`),
		withKeys(`["nvidia.com/gpu", "not a key", "example.com/b"]`),
		withKeys(`["example.com/b", "example.com/c", "node.kubernetes.io/not-ready", "node-role.kubernetes.io/infra"]`),
	})
	if want := []string{"nvidia.com/gpu", "example.com/b", "example.com/c"}; got == nil || !slices.Equal(got.AllocationPodTolerationKeys, want) {
		t.Errorf("carried toleration keys %+v, want %q", got, want)
	}
}

func TestTransitionalMessage(t *testing.T) {
	desired := v1alpha1.OpenGPUaaSSettings{Pools: []string{"b"}, AllocationPodTolerationKeys: []string{"k2"}}
	same := TransitionalPolicySettings(&v1alpha1.OpenGPUaaSSettings{Pools: []string{"a"}, AllocationPodTolerationKeys: []string{"k2"}}, desired)
	if got := transitionalMessage(same, desired); got != "the policies carry pools b,a until the Deployments are rolled out" {
		t.Errorf("pools only: %q", got)
	}
	keys := TransitionalPolicySettings(&v1alpha1.OpenGPUaaSSettings{Pools: []string{"b"}, AllocationPodTolerationKeys: []string{"k1"}}, desired)
	if got := transitionalMessage(keys, desired); !strings.Contains(got, "allocation pod toleration keys k2,k1") {
		t.Errorf("toleration keys: %q", got)
	}
}

func TestSettingsDescription(t *testing.T) {
	desired := v1alpha1.OpenGPUaaSSettings{Pools: []string{"b"}, AllocationPodImage: "i", AllocationPodTolerationKeys: []string{"k"}}
	all := v1alpha1.OpenGPUaaSSettings{Pools: []string{"b", "a"}, AllocationPodImage: "i0", AllocationPodTolerationKeys: []string{"k", "k0"}}
	if got, want := settingsDescription(all, desired), "pools b,a, allocation pod image i0 and allocation pod toleration keys k,k0"; got != want {
		t.Errorf("settingsDescription = %q, want %q", got, want)
	}
	if got := settingsDescription(desired, desired); got != "the settings of the spec" {
		t.Errorf("same settings: %q", got)
	}
}

// TestWithFallbacks: a live policy whose team label literal cannot be read
// yields no label; the held render takes the spec's, never "".
func TestWithFallbacks(t *testing.T) {
	s := FromSpec(customSpec(), Images{})
	r, err := Render(s)
	if err != nil {
		t.Fatal(err)
	}
	live := r[PartPolicies]
	for _, u := range live {
		vars, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
		for _, v := range vars {
			if m := v.(map[string]any); m["name"] == "teamLabel" {
				m["expression"] = `"not a label!"`
			}
		}
		if err := unstructured.SetNestedSlice(u.Object, vars, "spec", "variables"); err != nil {
			t.Fatal(err)
		}
	}
	carried := CarriedPolicySettings(live)
	if carried == nil || carried.TeamLabel != "" {
		t.Fatalf("carried %+v, want no team label", carried)
	}
	desired := s.PolicySettings()
	got := WithFallbacks(*carried, desired)
	if got.TeamLabel != desired.TeamLabel || got.AllocationPodImage != desired.AllocationPodImage || !slices.Equal(got.Pools, desired.Pools) {
		t.Errorf("WithFallbacks = %+v, want the spec's label, image and pools", got)
	}
	// An empty list that was read stays empty: a held install gets no new
	// name. A literal that nobody can read is not an empty one.
	withPools := func(policy, expr string) {
		u := r.Find("ValidatingAdmissionPolicy", policy)
		vars, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables")
		for _, v := range vars {
			if m := v.(map[string]any); m["name"] == "pools" {
				m["expression"] = expr
			}
		}
		if err := unstructured.SetNestedSlice(u.Object, vars, "spec", "variables"); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		one, others string
		want        []string
	}{
		{"[]", "[]", []string{}},
		{"variables.other", "[]", []string{}},
		{"variables.other", "variables.other", desired.Pools},
		{`["a"]`, "[]", []string{"a"}},
		{"[]", `["a"]`, []string{"a"}},
		{`["not a name!"]`, `["not a name!"]`, desired.Pools},
	} {
		for _, u := range live {
			if vars, _, _ := unstructured.NestedSlice(u.Object, "spec", "variables"); slices.ContainsFunc(vars, func(v any) bool { return v.(map[string]any)["name"] == "pools" }) {
				withPools(u.GetName(), tc.others)
			}
		}
		withPools("gpu-claim-write-protection", tc.one)
		if held := heldPolicySettings(CarriedPolicySettings(live), nil, desired); !slices.Equal(held.Pools, tc.want) {
			t.Errorf("one policy %s, the others %s: held pools %q, want %q", tc.one, tc.others, held.Pools, tc.want)
		}
	}
	if empty := WithFallbacks(v1alpha1.OpenGPUaaSSettings{}, desired); !SamePolicySettings(empty, v1alpha1.OpenGPUaaSSettings{
		Pools: desired.Pools, TeamLabel: desired.TeamLabel, AllocationPodImage: desired.AllocationPodImage,
	}) {
		t.Errorf("nothing carried: %+v", empty)
	}
}

func TestTransitionalPolicySettings(t *testing.T) {
	desired := v1alpha1.OpenGPUaaSSettings{Pools: []string{"b", "c"}, TeamLabel: "example.com/new", AllocationPodImage: "img2", AllocationPodTolerationKeys: []string{"k2"}}
	if got := TransitionalPolicySettings(nil, desired); !SamePolicySettings(got, desired) {
		t.Errorf("first install: %v, want the desired settings", got)
	}
	carried := &v1alpha1.OpenGPUaaSSettings{Pools: []string{"a", "b"}, TeamLabel: "example.com/old", AllocationPodImage: "img1", AllocationPodTolerationKeys: []string{"k1"}}
	got := TransitionalPolicySettings(carried, desired)
	if !slices.Equal(got.Pools, []string{"b", "c", "a"}) || got.TeamLabel != "example.com/new" || got.AllocationPodImage != "img1" ||
		!slices.Equal(got.AllocationPodTolerationKeys, []string{"k2", "k1"}) {
		t.Errorf("transition: %+v, want every pool and toleration key of both, the carried image and the new team label (no Deployment carries it)", got)
	}
	if again := TransitionalPolicySettings(&got, desired); !SamePolicySettings(again, got) {
		t.Errorf("transition is not stable across reconciles: %+v then %+v", got, again)
	}
	if same := TransitionalPolicySettings(&desired, desired); !SamePolicySettings(same, desired) {
		t.Errorf("no change: %+v", same)
	}
}

// TestNewPoolsDefaultSetting: absent in the spec is true; Validate accepts
// either value; the parameter ConfigMap carries it as "true" or "false".
func TestNewPoolsDefaultSetting(t *testing.T) {
	spec := customSpec()
	spec.NewPoolsDefault = nil
	if s := FromSpec(spec, Images{}); !s.NewPoolsDefault {
		t.Error("an absent spec.newPoolsDefault must be true")
	}
	for _, v := range []bool{true, false} {
		spec.NewPoolsDefault = &v
		s := FromSpec(spec, Images{})
		if s.NewPoolsDefault != v {
			t.Errorf("spec %v became %v", v, s.NewPoolsDefault)
		}
		if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
			t.Errorf("newPoolsDefault %v refused: %v", v, err)
		}
	}
}

// TestIdleThresholdSetting: absent in the spec is 4h; the spec's value is
// kept; the parameter ConfigMap carries it as deploy/base writes durations.
func TestIdleThresholdSetting(t *testing.T) {
	spec := customSpec()
	spec.Idle.Threshold = nil
	if s := FromSpec(spec, Images{}); s.IdleThreshold != 4*time.Hour {
		t.Errorf("an absent spec.idle.threshold became %s, want 4h", s.IdleThreshold)
	}
	spec.Idle.Threshold = &metav1.Duration{Duration: 90 * time.Minute}
	s := FromSpec(spec, Images{})
	if s.IdleThreshold != 90*time.Minute {
		t.Errorf("spec 90m became %s", s.IdleThreshold)
	}
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
		t.Errorf("idle.threshold 90m refused: %v", err)
	}
	r, err := Render(s)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	cm := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap))
	if got := cm.Data["idleThreshold"]; got != "1h30m" {
		t.Errorf("idleThreshold = %q, want 1h30m", got)
	}
}

// TestBillingRetentionSetting: absent is 13 months; the spec's value is kept
// and rendered as the parameter billingRetentionMonths; 2 and 120 are the
// bounds.
func TestBillingRetentionSetting(t *testing.T) {
	spec := customSpec()
	spec.Billing.RetentionMonths = nil
	if s := FromSpec(spec, Images{}); s.BillingRetentionMonths != 13 {
		t.Errorf("an absent spec.billing.retentionMonths became %d, want 13", s.BillingRetentionMonths)
	}
	for _, months := range []int32{2, 120} {
		spec.Billing.RetentionMonths = ptr(months)
		if err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com"); err != nil {
			t.Errorf("retentionMonths %d refused: %v", months, err)
		}
	}
	spec.Billing.RetentionMonths = ptr(int32(36))
	r, err := Render(FromSpec(spec, Images{}))
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	cm := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap))
	if got := cm.Data["billingRetentionMonths"]; got != "36" {
		t.Errorf("billingRetentionMonths = %q, want 36", got)
	}
}

// TestMinimumDurationSetting (decision 66): absent is 10m, rendered as the
// parameter minimumDuration; from 1s to 24h and at most every level's
// maximum.
func TestMinimumDurationSetting(t *testing.T) {
	spec := customSpec()
	spec.Reservations.MinimumDuration = nil
	r, err := Render(FromSpec(spec, Images{}))
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if got := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap)).Data["minimumDuration"]; got != "10m" {
		t.Errorf("an absent spec.reservations.minimumDuration rendered %q, want 10m", got)
	}
	// Absent with a level whose maximum is under 10m: that maximum, valid
	// (review of #192: an existing spec stays valid at the upgrade).
	short := customSpec()
	short.Reservations.MinimumDuration = nil
	short.Levels[0].TimedDefault, short.Levels[0].TimedMaximum = &metav1.Duration{Duration: 5 * time.Minute}, &metav1.Duration{Duration: 5 * time.Minute}
	s := FromSpec(short, Images{})
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil || s.MinimumDuration != 5*time.Minute {
		t.Errorf("absent minimum with a 5m level maximum: %s, %v; want 5m, valid", s.MinimumDuration, err)
	}
	for _, tc := range []struct {
		d  time.Duration
		ok bool
	}{{time.Second, true}, {time.Hour, true}, {0, false}, {25 * time.Hour, false}, {9 * time.Hour, false}} {
		spec.Reservations.MinimumDuration = &metav1.Duration{Duration: tc.d}
		err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com")
		if tc.ok != (err == nil) || (err != nil && !strings.Contains(err.Error(), "minimumDuration")) {
			t.Errorf("minimumDuration %s: %v, want accepted %v", tc.d, err, tc.ok)
		}
	}
}

// TestCreationsPerHourSetting (decision 32): absent is 30; the spec's value
// is kept and rendered as the parameter reservationCreationsPerHour; 0 (no
// limit) and 1000 are the bounds.
func TestCreationsPerHourSetting(t *testing.T) {
	spec := customSpec()
	spec.Reservations.CreationsPerHour = nil
	r, err := Render(FromSpec(spec, Images{}))
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if got := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap)).Data["reservationCreationsPerHour"]; got != "30" {
		t.Errorf("an absent spec.reservations.creationsPerHour rendered %q, want 30", got)
	}
	for _, n := range []int32{0, 1000} {
		spec.Reservations.CreationsPerHour = ptr(n)
		if err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com"); err != nil {
			t.Errorf("creationsPerHour %d refused: %v", n, err)
		}
	}
	spec.Reservations.CreationsPerHour = ptr(int32(0))
	if r, err = Render(FromSpec(spec, Images{})); err != nil {
		t.Fatalf("render: %v", err)
	}
	if got := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap)).Data["reservationCreationsPerHour"]; got != "0" {
		t.Errorf("reservationCreationsPerHour = %q, want 0", got)
	}
}

// TestBillingCurrencySetting: absent, the parameter billingCurrency is empty
// (cost units); a code is rendered as given; anything else is refused.
func TestBillingCurrencySetting(t *testing.T) {
	spec := customSpec()
	for _, currency := range []string{"", "EUR"} {
		spec.Billing.Currency = currency
		s := FromSpec(spec, Images{})
		if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
			t.Errorf("currency %q refused: %v", currency, err)
		}
		r, err := Render(s)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		got, set := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap)).Data["billingCurrency"]
		if !set || got != currency {
			t.Errorf("billingCurrency = %q (set %v), want %q", got, set, currency)
		}
	}
	for _, currency := range []string{"eur", "EURO", "=EU"} {
		spec.Billing.Currency = currency
		if err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com"); err == nil || !strings.Contains(err.Error(), "billing.currency") {
			t.Errorf("currency %q: %v, want refused", currency, err)
		}
	}
}

// TestRenderBillingAndDurationSettings pins the 0.3 defaults and checks
// that each explicit override survives independently.
func TestRenderBillingAndDurationSettings(t *testing.T) {
	spec := customSpec()
	spec.Billing.PauseWhileCardUnhealthy, spec.Reservations.DurationFrom = nil, ""
	for _, tc := range []struct {
		pause     *bool
		from      string
		wantPause string
		wantFrom  string
	}{
		{nil, "", "true", "Reserved"},
		{ptr(false), "", "false", "Reserved"},
		{nil, "Creation", "true", "Creation"},
		{ptr(false), "Creation", "false", "Creation"},
		{ptr(true), "Reserved", "true", "Reserved"},
	} {
		spec.Billing.PauseWhileCardUnhealthy, spec.Reservations.DurationFrom = tc.pause, tc.from
		r, err := Render(FromSpec(spec, Images{}))
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		data := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap)).Data
		if data["billingPauseWhileCardUnhealthy"] != tc.wantPause || data["reservationDurationFrom"] != tc.wantFrom {
			t.Errorf("%v, %q rendered %q, %q; want %q, %q", tc.pause, tc.from, data["billingPauseWhileCardUnhealthy"],
				data["reservationDurationFrom"], tc.wantPause, tc.wantFrom)
		}
	}
}

// TestIdleReleaseSettings: absent in the spec, the release is On after 48h;
// the spec's values are kept; the delay is bounded to 2m-720h; the parameter
// ConfigMap carries both keys.
func TestIdleReleaseSettings(t *testing.T) {
	spec := customSpec()
	spec.Idle.Release, spec.Idle.ReleaseDelay = "", nil
	s := FromSpec(spec, Images{})
	if !s.IdleRelease || s.IdleReleaseDelay != 48*time.Hour {
		t.Errorf("an absent spec.idle.release and releaseDelay became %v and %s, want On and 48h", s.IdleRelease, s.IdleReleaseDelay)
	}
	r, err := Render(s)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	cm := decode[corev1.ConfigMap](t, r.Find("ConfigMap", PolicyParamsConfigMap))
	if got := [2]string{cm.Data["idleRelease"], cm.Data["idleReleaseDelay"]}; got != [2]string{"On", "48h"} {
		t.Errorf("idleRelease, idleReleaseDelay = %q, want On and 48h", got)
	}

	spec.Idle.Release, spec.Idle.ReleaseDelay = v1alpha1.IdleReleaseOff, &metav1.Duration{Duration: 4 * time.Minute}
	s = FromSpec(spec, Images{})
	if s.IdleRelease || s.IdleReleaseDelay != 4*time.Minute {
		t.Errorf("spec Off and 4m became %v and %s", s.IdleRelease, s.IdleReleaseDelay)
	}
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
		t.Errorf("idle.releaseDelay 4m refused: %v", err)
	}
	for _, d := range []time.Duration{time.Minute, 721 * time.Hour} {
		s.IdleReleaseDelay = d
		if err := s.Validate("opengpuaas-operator", "apps.example.com"); err == nil || !strings.Contains(err.Error(), "idle.releaseDelay") {
			t.Errorf("idle.releaseDelay %s: %v, want refused", d, err)
		}
	}
}

// TestActivitySettings: without spec.activity the controller measures
// nothing and the base's arguments are unchanged; with source prometheus
// the operator adds --activity-source, --activity-url and
// --activity-namespace, the defaults filled in; a namespace that is not a
// DNS label, plain HTTP and the simulated source (development only, O17)
// are refused.
func TestActivitySettings(t *testing.T) {
	spec := customSpec()
	s := FromSpec(spec, Images{})
	r, err := Render(s)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, flag := range []string{"--activity-source", "--activity-url", "--activity-namespace", "--activity-ca-file"} {
		if v, ok := argsOf(t, r, ControllerDeployment)[flag]; ok {
			t.Errorf("no spec.activity: controller %s=%q, want no such argument", flag, v)
		}
	}

	spec.Activity = v1alpha1.OpenGPUaaSActivity{Source: v1alpha1.ActivitySourcePrometheus}
	s = FromSpec(spec, Images{})
	if err := s.Validate("opengpuaas-operator", "apps.example.com"); err != nil {
		t.Errorf("activity prometheus refused: %v", err)
	}
	if r, err = Render(s); err != nil {
		t.Fatalf("render: %v", err)
	}
	c := argsOf(t, r, ControllerDeployment)
	for k, v := range map[string]string{
		"--activity-source": "prometheus", "--activity-url": usage.DefaultPrometheusURL, "--activity-namespace": usage.DefaultPrometheusNamespace,
	} {
		if c[k] != v {
			t.Errorf("controller %s=%q, want %q", k, c[k], v)
		}
	}
	// A Deployment that already carries the arguments (a base that gains
	// them) keeps one of each: they are replaced, not appended.
	d := r.Find("Deployment", ControllerDeployment)
	if err := setDeployment(d, s); err != nil {
		t.Fatalf("set the Deployment again: %v", err)
	}
	args := decode[appsv1.Deployment](t, d).Spec.Template.Spec.Containers[0].Args
	for _, flag := range []string{"--activity-source", "--activity-url", "--activity-namespace"} {
		if n := argIndex(args, flag); n < 0 || argIndex(args[n+1:], flag) >= 0 {
			t.Errorf("controller args %q: want %s once", args, flag)
		}
	}

	spec.Activity.URL, spec.Activity.Namespace = "https://thanos-querier.openshift-monitoring.svc:9091", "gpu-operator"
	if r, err = Render(FromSpec(spec, Images{})); err != nil {
		t.Fatalf("render: %v", err)
	}
	if c := argsOf(t, r, ControllerDeployment); c["--activity-url"] != spec.Activity.URL || c["--activity-namespace"] != "gpu-operator" {
		t.Errorf("controller --activity-url=%q --activity-namespace=%q, want the spec's", c["--activity-url"], c["--activity-namespace"])
	}

	for name, a := range map[string]v1alpha1.OpenGPUaaSActivity{
		"bad namespace": {Source: v1alpha1.ActivitySourcePrometheus, Namespace: `gpu"} or vector(1)`},
		"plain http":    {Source: v1alpha1.ActivitySourcePrometheus, URL: "http://thanos-querier.openshift-monitoring.svc:9091"},
		"simulated":     {Source: "simulated"},
	} {
		spec.Activity = a
		if err := FromSpec(spec, Images{}).Validate("opengpuaas-operator", "apps.example.com"); err == nil || !strings.Contains(err.Error(), "activity") {
			t.Errorf("%s: %v, want refused", name, err)
		}
	}
}

// TestCRDPatternsAreTheOperatorsOwn ties the copies of the image and attribute
// rules together: the patterns in the CRD (the one controller-gen wrote from the
// markers, and the one in the bundle) are the regular expressions Validate uses.
// The attribute fields also accept the empty string, which means the default.
func TestCRDPatternsAreTheOperatorsOwn(t *testing.T) {
	attribute := "^(" + strings.TrimSuffix(strings.TrimPrefix(attributeName.String(), "^"), "$") + ")?$"
	want := map[string]string{
		"images.application":  digestRef.String(),
		"images.oauthProxy":   digestRef.String(),
		"attributes.product":  attribute,
		"attributes.card":     attribute,
		"attributes.position": attribute,
	}
	for _, file := range []string{
		filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_opengpuaas.yaml"),
		filepath.Join("..", "..", "bundle", "manifests", "opengpuaas.io_opengpuaas.yaml"),
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
		for path, pattern := range want {
			group, field, _ := strings.Cut(path, ".")
			if got := spec.Properties[group].Properties[field].Pattern; got != pattern {
				t.Errorf("%s, spec.%s: pattern %q, want %q", filepath.Base(filepath.Dir(file))+"/"+filepath.Base(file), path, got, pattern)
			}
		}
	}
}

// TestDefaultPoolsEqualBaseParams: the pools the operator renders by default
// are the pools params.yaml of deploy/base lists.
func TestDefaultPoolsEqualBaseParams(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "policies", "params.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(DefaultPools, ","); cm.Data["pools"] != want {
		t.Errorf("params.yaml pools = %q, DefaultPools = %q", cm.Data["pools"], want)
	}
}
