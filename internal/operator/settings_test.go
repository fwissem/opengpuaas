package operator

import (
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

func TestValidate(t *testing.T) {
	valid := func() v1alpha1.DRAGPUPortalSpec { return customSpec() }
	const domain = "apps.example.com"
	if err := FromSpec(valid(), Images{}).Validate("dra-gpu-portal-operator", domain); err != nil {
		t.Fatalf("valid spec refused: %v", err)
	}
	cases := map[string]struct {
		mutate func(*v1alpha1.DRAGPUPortalSpec)
		want   string
	}{
		"no pool":            {func(s *v1alpha1.DRAGPUPortalSpec) { s.Pools = nil }, "at least one pool"},
		"duplicate pool":     {func(s *v1alpha1.DRAGPUPortalSpec) { s.Pools = []string{"a.example.com", "a.example.com"} }, "listed twice"},
		"pool not subdomain": {func(s *v1alpha1.DRAGPUPortalSpec) { s.Pools = []string{"GPU_A"} }, "not a DNS subdomain"},
		"pool with quote":    {func(s *v1alpha1.DRAGPUPortalSpec) { s.Pools = []string{`a"] || true || ["b`} }, "not a DNS subdomain"},
		"image by tag":       {func(s *v1alpha1.DRAGPUPortalSpec) { s.Images.Application = "registry.example.com/x:latest" }, "pinned by digest"},
		"placeholder digest": {func(s *v1alpha1.DRAGPUPortalSpec) {
			s.Images.OAuthProxy = "registry.example.com/x@" + placeholderDigest
		}, "placeholder digest"},
		"no default image":    {func(s *v1alpha1.DRAGPUPortalSpec) { s.Images.AllocationPod = "" }, "has no default"},
		"system namespace":    {func(s *v1alpha1.DRAGPUPortalSpec) { s.Namespace = "openshift-config" }, "system namespace"},
		"kube namespace":      {func(s *v1alpha1.DRAGPUPortalSpec) { s.Namespace = "kube-system" }, "system namespace"},
		"operator namespace":  {func(s *v1alpha1.DRAGPUPortalSpec) { s.Namespace = "dra-gpu-portal-operator" }, "operator's own namespace"},
		"bad label":           {func(s *v1alpha1.DRAGPUPortalSpec) { s.OptInLabel = "not a label" }, "not a label key"},
		"default over max":    {func(s *v1alpha1.DRAGPUPortalSpec) { s.DefaultDuration = &metav1.Duration{Duration: 100 * time.Hour} }, "at most maxDuration"},
		"grace too long":      {func(s *v1alpha1.DRAGPUPortalSpec) { s.ExpiryGrace = &metav1.Duration{Duration: 721 * time.Hour} }, "expiryGrace"},
		"bad packing":         {func(s *v1alpha1.DRAGPUPortalSpec) { s.Placement.Packing = "most" }, "packing"},
		"bad attribute":       {func(s *v1alpha1.DRAGPUPortalSpec) { s.Attributes.Card = "a b" }, "attributes.card"},
		"bad host":            {func(s *v1alpha1.DRAGPUPortalSpec) { s.Route.Host = "https://x" }, "route.host"},
		"host off the domain": {func(s *v1alpha1.DRAGPUPortalSpec) { s.Route.Host = "login.example.org" }, "not under the cluster ingress domain"},
		"host is the domain":  {func(s *v1alpha1.DRAGPUPortalSpec) { s.Route.Host = domain }, "not under the cluster ingress domain"},
		"host suffix only":    {func(s *v1alpha1.DRAGPUPortalSpec) { s.Route.Host = "evilapps.example.com" }, "not under the cluster ingress domain"},
		"bad secret":          {func(s *v1alpha1.DRAGPUPortalSpec) { s.Secrets.OAuthClient = "A_B" }, "secrets.oauthClient"},
		"unqualified ext res": {func(s *v1alpha1.DRAGPUPortalSpec) { s.ExtendedResourceNames = []string{"gpu"} }, "domain-qualified"},
		"bad taint key": {func(s *v1alpha1.DRAGPUPortalSpec) {
			s.AllocationPod.TolerationKeys = []string{"nvidia.com/gpu=present"}
		}, "allocationPod.tolerationKeys"},
		"taint key twice": {func(s *v1alpha1.DRAGPUPortalSpec) {
			s.AllocationPod.TolerationKeys = []string{"nvidia.com/gpu", "nvidia.com/gpu"}
		}, "listed twice"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			spec := valid()
			c.mutate(&spec)
			err := FromSpec(spec, Images{}).Validate("dra-gpu-portal-operator", domain)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Validate = %v, want an error containing %q", err, c.want)
			}
		})
	}
	// Images fall back to the operator's defaults.
	spec := valid()
	spec.Images = v1alpha1.DRAGPUPortalImages{}
	if err := FromSpec(spec, Images{Application: digestA, OAuthProxy: digestB, AllocationPod: digestC}).Validate("", domain); err != nil {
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
	loose, err := Render(s.WithPolicySettings(v1alpha1.DRAGPUPortalSettings{
		Pools: append(slices.Clone(s.Pools), "gpu-old.example.com", `x"] || true || ["y`), OptInLabel: s.OptInLabel, AllocationPodImage: s.AllocationPodImage,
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
}

func TestTransitionalPolicySettings(t *testing.T) {
	desired := v1alpha1.DRAGPUPortalSettings{Pools: []string{"b", "c"}, OptInLabel: "new", AllocationPodImage: "img2", AllocationPodTolerationKeys: []string{"k2"}}
	if got := TransitionalPolicySettings(nil, desired); !SamePolicySettings(got, desired) {
		t.Errorf("first install: %v, want the desired settings", got)
	}
	carried := &v1alpha1.DRAGPUPortalSettings{Pools: []string{"a", "b"}, OptInLabel: "old", AllocationPodImage: "img1", AllocationPodTolerationKeys: []string{"k1"}}
	got := TransitionalPolicySettings(carried, desired)
	if !slices.Equal(got.Pools, []string{"b", "c", "a"}) || got.OptInLabel != "old" || got.AllocationPodImage != "img1" ||
		!slices.Equal(got.AllocationPodTolerationKeys, []string{"k2", "k1"}) {
		t.Errorf("transition: %+v, want every pool and toleration key of both and the carried label and image", got)
	}
	if again := TransitionalPolicySettings(&got, desired); !SamePolicySettings(again, got) {
		t.Errorf("transition is not stable across reconciles: %+v then %+v", got, again)
	}
	if same := TransitionalPolicySettings(&desired, desired); !SamePolicySettings(same, desired) {
		t.Errorf("no change: %+v", same)
	}
}
