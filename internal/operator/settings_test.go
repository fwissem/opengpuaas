package operator

import (
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

func TestValidate(t *testing.T) {
	valid := func() v1alpha1.DRAGPUPortalSpec { return customSpec() }
	if err := FromSpec(valid(), Images{}).Validate("dra-gpu-portal-operator"); err != nil {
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
		"bad secret":          {func(s *v1alpha1.DRAGPUPortalSpec) { s.Secrets.OAuthClient = "A_B" }, "secrets.oauthClient"},
		"unqualified ext res": {func(s *v1alpha1.DRAGPUPortalSpec) { s.ExtendedResourceNames = []string{"gpu"} }, "domain-qualified"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			spec := valid()
			c.mutate(&spec)
			err := FromSpec(spec, Images{}).Validate("dra-gpu-portal-operator")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Validate = %v, want an error containing %q", err, c.want)
			}
		})
	}
	// Images fall back to the operator's defaults.
	spec := valid()
	spec.Images = v1alpha1.DRAGPUPortalImages{}
	if err := FromSpec(spec, Images{Application: digestA, OAuthProxy: digestB, AllocationPod: digestC}).Validate(""); err != nil {
		t.Fatalf("default images refused: %v", err)
	}
}

func TestTransitionalPolicySettings(t *testing.T) {
	desired := v1alpha1.DRAGPUPortalSettings{Pools: []string{"b", "c"}, OptInLabel: "new", AllocationPodImage: "img2"}
	if got := TransitionalPolicySettings(nil, desired); !SamePolicySettings(got, desired) {
		t.Errorf("first install: %v, want the desired settings", got)
	}
	carried := &v1alpha1.DRAGPUPortalSettings{Pools: []string{"a", "b"}, OptInLabel: "old", AllocationPodImage: "img1"}
	got := TransitionalPolicySettings(carried, desired)
	if !slices.Equal(got.Pools, []string{"b", "c", "a"}) || got.OptInLabel != "old" || got.AllocationPodImage != "img1" {
		t.Errorf("transition: %+v, want every pool of both and the carried label and image", got)
	}
	if again := TransitionalPolicySettings(&got, desired); !SamePolicySettings(again, got) {
		t.Errorf("transition is not stable across reconciles: %+v then %+v", got, again)
	}
	if same := TransitionalPolicySettings(&desired, desired); !SamePolicySettings(same, desired) {
		t.Errorf("no change: %+v", same)
	}
}
