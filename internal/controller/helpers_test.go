package controller

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/usage"
)

func TestClaimAndPodNames(t *testing.T) {
	long := strings.Repeat("a", 70)
	longDots := strings.Repeat("b", 52) + "...." + strings.Repeat("c", 20)
	tests := []struct {
		name, assignment, wantClaim, wantPod string
	}{
		{name: "short", assignment: "demo", wantClaim: "gpur-demo", wantPod: "gpur-demo-alloc"},
		{name: "claim fits exactly", assignment: strings.Repeat("x", 58), wantClaim: "gpur-" + strings.Repeat("x", 58)},
		{name: "long", assignment: long},
		{name: "long with dots at the cut", assignment: longDots},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claim, pod := ClaimName(tt.assignment), AllocationPodName(tt.assignment)
			if tt.wantClaim != "" && claim != tt.wantClaim {
				t.Errorf("ClaimName = %q, want %q", claim, tt.wantClaim)
			}
			if tt.wantPod != "" && pod != tt.wantPod {
				t.Errorf("AllocationPodName = %q, want %q", pod, tt.wantPod)
			}
			for _, n := range []string{claim, pod} {
				if len(n) > maxNameLength {
					t.Errorf("%q is %d characters, want at most %d", n, len(n), maxNameLength)
				}
				if errs := validation.IsDNS1123Subdomain(n); len(errs) > 0 {
					t.Errorf("%q is not a valid name: %v", n, errs)
				}
				if !strings.HasPrefix(n, namePrefix) {
					t.Errorf("%q lacks the prefix %q", n, namePrefix)
				}
			}
			if !strings.HasSuffix(pod, "-alloc") {
				t.Errorf("pod name %q lacks the -alloc suffix", pod)
			}
			if errs := validation.IsValidLabelValue(assignmentLabelValue(tt.assignment)); len(errs) > 0 {
				t.Errorf("label value %q is invalid: %v", assignmentLabelValue(tt.assignment), errs)
			}
		})
	}

	// Two long names sharing a prefix must not collide.
	a, b := ClaimName(long+"-one"), ClaimName(long+"-two")
	if a == b {
		t.Errorf("ClaimName collides for distinct long names: %q", a)
	}
	if again := ClaimName(long); again != ClaimName(strings.Clone(long)) {
		t.Errorf("ClaimName is not deterministic: %q", again)
	}
}

func TestCELSelector(t *testing.T) {
	tests := []struct {
		driver, memory, want string
	}{
		{"gpu.example.com", "20Gi", `"memory" in device.capacity["gpu.example.com"] && device.capacity["gpu.example.com"].memory == quantity("20Gi")`},
		{"gpu.nvidia.com", "10240Mi", `"memory" in device.capacity["gpu.nvidia.com"] && device.capacity["gpu.nvidia.com"].memory == quantity("10Gi")`},
		{"gpu.nvidia.com", "5G", `"memory" in device.capacity["gpu.nvidia.com"] && device.capacity["gpu.nvidia.com"].memory == quantity("5G")`},
	}
	for _, tt := range tests {
		t.Run(tt.driver+"/"+tt.memory, func(t *testing.T) {
			if got := CELSelector(tt.driver, resource.MustParse(tt.memory)); got != tt.want {
				t.Errorf("CELSelector = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestConsumers(t *testing.T) {
	pod := func(name string, uid types.UID) resourcev1.ResourceClaimConsumerReference {
		return resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: name, UID: uid}
	}
	ours := resourcev1.ResourceClaimConsumerReference{APIGroup: ReservationAPIGroup, Resource: ReservationResource, Name: "a", UID: "u"}
	const allocUID = types.UID("alloc-uid")
	tests := []struct {
		name     string
		refs     []resourcev1.ResourceClaimConsumerReference
		allocUID types.UID
		want     []string
	}{
		{"none", nil, allocUID, nil},
		{"only the assignment", []resourcev1.ResourceClaimConsumerReference{ours}, allocUID, nil},
		{"allocation pod left out by UID", []resourcev1.ResourceClaimConsumerReference{pod("gpur-a-alloc", allocUID), ours}, allocUID, nil},
		{"same name, other UID is a consumer", []resourcev1.ResourceClaimConsumerReference{pod("gpur-a-alloc", "impostor"), ours}, allocUID, []string{"gpur-a-alloc"}},
		{"unknown allocation pod UID drops nothing", []resourcev1.ResourceClaimConsumerReference{pod("gpur-a-alloc", allocUID)}, "", []string{"gpur-a-alloc"}},
		{"user pods sorted", []resourcev1.ResourceClaimConsumerReference{ours, pod("zeta", "1"), pod("alpha", "2")}, allocUID, []string{"alpha", "zeta"}},
		{"other group is not a pod", []resourcev1.ResourceClaimConsumerReference{{APIGroup: "x.example.com", Resource: "pods", Name: "p", UID: "1"}}, allocUID, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Consumers(tt.refs, tt.allocUID); !slices.Equal(got, tt.want) {
				t.Errorf("Consumers = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClaimMismatch(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: sliceOf("20Gi")},
	}
	want := buildClaim(ga, "gpu.example.com", "gpu.example.com", nil)
	tests := []struct {
		name     string
		mutate   func(*resourcev1.ResourceClaim)
		mismatch bool
	}{
		{"identical", func(*resourcev1.ResourceClaim) {}, false},
		{"other selector", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.Selectors[0].CEL.Expression = "true"
		}, true},
		{"no selector", func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Exactly.Selectors = nil }, true},
		{"two selectors", func(c *resourcev1.ResourceClaim) {
			ex := c.Spec.Devices.Requests[0].Exactly
			ex.Selectors = append(ex.Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}})
		}, true},
		{"other device class", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.DeviceClassName = "other.example.com"
		}, true},
		{"count two", func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Exactly.Count = 2 }, true},
		{"all devices", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.AllocationMode = resourcev1.DeviceAllocationModeAll
		}, true},
		{"admin access", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.AdminAccess = ptr.To(true)
		}, true},
		{"admin access false", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly.AdminAccess = ptr.To(false)
		}, false},
		{"renamed request", func(c *resourcev1.ResourceClaim) { c.Spec.Devices.Requests[0].Name = "other" }, true},
		{"second request", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests = append(c.Spec.Devices.Requests, *c.Spec.Devices.Requests[0].DeepCopy())
		}, true},
		{"first available instead of exactly", func(c *resourcev1.ResourceClaim) {
			r := &c.Spec.Devices.Requests[0]
			r.FirstAvailable = []resourcev1.DeviceSubRequest{{Name: "x", DeviceClassName: r.Exactly.DeviceClassName}}
			r.Exactly = nil
		}, true},
		{"constraint", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{Requests: []string{RequestName}}}
		}, true},
		{"configuration", func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{{}}
		}, true},
		{"labels do not matter", func(c *resourcev1.ResourceClaim) { c.Labels = nil }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			have := want.DeepCopy()
			tt.mutate(have)
			diff := claimMismatch(have, want, "gpu.example.com", "uuid")
			if (diff != "") != tt.mismatch {
				t.Errorf("claimMismatch = %q, want mismatch %v", diff, tt.mismatch)
			}
		})
	}
}

// TestClaimShapes checks the two shapes buildClaim builds: one exact request
// without a preferred card (--packing=none, or no card to prefer), and the
// alternatives preferred then any with one.
func TestClaimShapes(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: sliceOf("20Gi")},
	}
	const size = `"memory" in device.capacity["gpu.example.com"] && device.capacity["gpu.example.com"].memory == quantity("20Gi")`

	exact := buildClaim(ga, "pool.example.com", "gpu.example.com", nil)
	if len(exact.Annotations) != 0 {
		t.Errorf("exact claim annotations = %v, want none", exact.Annotations)
	}
	r := exact.Spec.Devices.Requests
	if len(r) != 1 || r[0].Name != RequestName || r[0].Exactly == nil || len(r[0].FirstAvailable) != 0 ||
		r[0].Exactly.DeviceClassName != "pool.example.com" || r[0].Exactly.Count != 1 ||
		len(r[0].Exactly.Selectors) != 1 || r[0].Exactly.Selectors[0].CEL.Expression != size {
		t.Errorf("exact claim requests = %+v", r)
	}

	for _, tt := range []struct {
		name string
		pref cardPreference
		card string
	}{
		{"string attribute", cardPreference{Attribute: "uuid", Value: "GPU-1"}, `"uuid" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].uuid == "GPU-1"`},
		{"integer attribute", cardPreference{Attribute: "index", Value: "3", Int: true}, `"index" in device.attributes["gpu.example.com"] && device.attributes["gpu.example.com"].index == 3`},
		{"qualified attribute", cardPreference{Attribute: "example.com/parent", Value: "x\"y"}, `"parent" in device.attributes["example.com"] && device.attributes["example.com"].parent == "x\"y"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			packed := buildClaim(ga, "pool.example.com", "gpu.example.com", &tt.pref)
			if got := packed.Annotations[AnnotationPreferredCard]; got != tt.pref.Value {
				t.Errorf("annotation %s = %q, want %q", AnnotationPreferredCard, got, tt.pref.Value)
			}
			r := packed.Spec.Devices.Requests
			if len(r) != 1 || r[0].Name != RequestName || r[0].Exactly != nil || len(r[0].FirstAvailable) != 2 {
				t.Fatalf("packed claim requests = %+v, want one request with two alternatives", r)
			}
			for i, want := range []struct{ name, cel string }{
				{SubRequestPreferred, tt.card + " && " + size},
				{SubRequestAny, size},
			} {
				s := r[0].FirstAvailable[i]
				if s.Name != want.name || s.DeviceClassName != "pool.example.com" ||
					s.AllocationMode != resourcev1.DeviceAllocationModeExactCount || s.Count != 1 ||
					len(s.Selectors) != 1 || s.Selectors[0].CEL == nil || s.Selectors[0].CEL.Expression != want.cel {
					t.Errorf("alternative %d = %+v, want %s with selector %s", i, s, want.name, want.cel)
				}
			}
		})
	}
}

// TestClaimMismatchPacked checks that a claim with the alternatives the
// controller builds matches, whatever card it prefers, and that anything
// else does not.
func TestClaimMismatchPacked(t *testing.T) {
	ga := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"},
		Spec:       v1alpha1.GPUReservationSpec{Memory: sliceOf("20Gi")},
	}
	const driver, attr = "gpu.example.com", "uuid"
	want := buildClaim(ga, "pool.example.com", driver, nil)
	packed := buildClaim(ga, "pool.example.com", driver, &cardPreference{Attribute: attr, Value: "GPU-1"})
	intPacked := buildClaim(ga, "pool.example.com", driver, &cardPreference{Attribute: attr, Value: "7", Int: true})
	alt := func(c *resourcev1.ResourceClaim) []resourcev1.DeviceSubRequest {
		return c.Spec.Devices.Requests[0].FirstAvailable
	}
	tests := []struct {
		name     string
		base     *resourcev1.ResourceClaim
		mutate   func(*resourcev1.ResourceClaim)
		mismatch bool
	}{
		{"as built", packed, func(*resourcev1.ResourceClaim) {}, false},
		{"integer card as built", intPacked, func(*resourcev1.ResourceClaim) {}, false},
		{"integer card written as a string", intPacked, func(c *resourcev1.ResourceClaim) {
			alt(c)[0].Selectors[0].CEL.Expression = preferredSelector(driver, &cardPreference{Attribute: attr, Value: "7"}, CELSelector(driver, *ga.Spec.Memory))
		}, false},
		{"another card than the annotation", packed, func(c *resourcev1.ResourceClaim) { c.Annotations[AnnotationPreferredCard] = "GPU-2" }, true},
		{"no annotation", packed, func(c *resourcev1.ResourceClaim) { c.Annotations = nil }, true},
		{"third alternative", packed, func(c *resourcev1.ResourceClaim) {
			r := &c.Spec.Devices.Requests[0]
			r.FirstAvailable = append(r.FirstAvailable, *r.FirstAvailable[1].DeepCopy())
			r.FirstAvailable[2].Name = "more"
		}, true},
		{"one alternative", packed, func(c *resourcev1.ResourceClaim) {
			r := &c.Spec.Devices.Requests[0]
			r.FirstAvailable = r.FirstAvailable[:1]
		}, true},
		{"wrong alternative name", packed, func(c *resourcev1.ResourceClaim) { alt(c)[1].Name = "other" }, true},
		{"alternatives swapped", packed, func(c *resourcev1.ResourceClaim) {
			a := alt(c)
			a[0], a[1] = a[1], a[0]
		}, true},
		{"any on another class", packed, func(c *resourcev1.ResourceClaim) { alt(c)[1].DeviceClassName = "other.example.com" }, true},
		{"preferred on another class", packed, func(c *resourcev1.ResourceClaim) { alt(c)[0].DeviceClassName = "other.example.com" }, true},
		{"any selects everything", packed, func(c *resourcev1.ResourceClaim) { alt(c)[1].Selectors[0].CEL.Expression = "true" }, true},
		{"preferred without the presence guard", packed, func(c *resourcev1.ResourceClaim) {
			alt(c)[0].Selectors[0].CEL.Expression = `device.attributes["gpu.example.com"].uuid == "GPU-1" && ` + CELSelector(driver, *ga.Spec.Memory)
		}, true},
		{"preferred without the size", packed, func(c *resourcev1.ResourceClaim) {
			alt(c)[0].Selectors[0].CEL.Expression = CardSelector(driver, attr, "GPU-1", false)
		}, true},
		{"second selector", packed, func(c *resourcev1.ResourceClaim) {
			alt(c)[1].Selectors = append(alt(c)[1].Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: "true"}})
		}, true},
		{"two devices", packed, func(c *resourcev1.ResourceClaim) { alt(c)[0].Count = 2 }, true},
		{"toleration", packed, func(c *resourcev1.ResourceClaim) {
			alt(c)[1].Tolerations = []resourcev1.DeviceToleration{{Key: "k", Operator: resourcev1.DeviceTolerationOpExists}}
		}, true},
		{"capacity", packed, func(c *resourcev1.ResourceClaim) { alt(c)[0].Capacity = &resourcev1.CapacityRequirements{} }, true},
		{"exact request as well", packed, func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Requests[0].Exactly = want.Spec.Devices.Requests[0].Exactly.DeepCopy()
		}, true},
		{"constraint", packed, func(c *resourcev1.ResourceClaim) {
			c.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{Requests: []string{RequestName}}}
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			have := tt.base.DeepCopy()
			tt.mutate(have)
			diff := claimMismatch(have, want, driver, attr)
			if (diff != "") != tt.mismatch {
				t.Errorf("claimMismatch = %q, want mismatch %v", diff, tt.mismatch)
			}
		})
	}
}

func TestUsedFallback(t *testing.T) {
	for req, want := range map[string][2]bool{
		RequestName:                             {false, false},
		RequestName + "/" + SubRequestPreferred: {false, true},
		RequestName + "/" + SubRequestAny:       {true, true},
	} {
		fallback, packed := usedFallback(resourcev1.DeviceRequestAllocationResult{Request: req})
		if fallback != want[0] || packed != want[1] {
			t.Errorf("usedFallback(%s) = %v, %v, want %v, %v", req, fallback, packed, want[0], want[1])
		}
	}
}

func TestPackingSetting(t *testing.T) {
	base := Config{Pools: []string{"p.example.com"}, AllocationPodImage: "img"}
	c := base
	if err := c.Validate(); err != nil || c.Packing != PackingLeastRemaining {
		t.Errorf("default packing: %q, %v; want %s", c.Packing, err, PackingLeastRemaining)
	}
	c = base
	c.Packing = PackingNone
	if err := c.Validate(); err != nil || c.Packing != PackingNone {
		t.Errorf("packing none: %q, %v", c.Packing, err)
	}
	c = base
	c.Packing = "most-remaining"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "packing") {
		t.Errorf("unknown packing: %v, want an error", err)
	}
}

func TestReleasePatch(t *testing.T) {
	ours := resourcev1.ResourceClaimConsumerReference{APIGroup: ReservationAPIGroup, Resource: ReservationResource, Name: "a", UID: "u1"}
	other := resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: "p", UID: "u2"}
	alloc := &resourcev1.AllocationResult{}
	tests := []struct {
		name        string
		refs        []resourcev1.ResourceClaimConsumerReference
		index       int
		wantDealloc bool
	}{
		{"last entry clears the allocation", []resourcev1.ResourceClaimConsumerReference{ours}, 0, true},
		{"other entries keep it", []resourcev1.ResourceClaimConsumerReference{other, ours}, 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claim := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "42"}}
			claim.Status.ReservedFor = tt.refs
			claim.Status.Allocation = alloc
			data, err := releasePatch(claim, tt.index)
			if err != nil {
				t.Fatal(err)
			}
			var ops []jsonPatchOp
			if err := json.Unmarshal(data, &ops); err != nil {
				t.Fatal(err)
			}
			if ops[0].Op != "test" || ops[0].Path != "/metadata/resourceVersion" || ops[0].Value != "42" {
				t.Errorf("first op = %+v, want a resourceVersion test", ops[0])
			}
			dealloc := slices.ContainsFunc(ops, func(o jsonPatchOp) bool { return o.Path == "/status/allocation" })
			if dealloc != tt.wantDealloc {
				t.Errorf("patch %s: removes allocation = %v, want %v", data, dealloc, tt.wantDealloc)
			}
		})
	}
}

func TestUnschedulable(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	pending := func(since time.Duration) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p"},
			Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
				Message: "0/1 nodes are available", LastTransitionTime: metav1.NewTime(now.Add(-since)),
			}}},
		}
	}
	tests := []struct {
		name        string
		pod         *corev1.Pod
		wantMsg     bool
		wantRecheck time.Duration
	}{
		{"not yet long enough", pending(30 * time.Second), false, 90 * time.Second},
		{"long enough", pending(2 * time.Minute), true, 0},
		{"failed", &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Message: "boom"}}, true, 0},
		{"running", &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}, false, 0},
		{"pending and scheduled", &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, recheck := unschedulable(tt.pod, now, 2*time.Minute)
			if (msg != "") != tt.wantMsg || recheck != tt.wantRecheck {
				t.Errorf("unschedulable = (%q, %s), want message %v and recheck %s", msg, recheck, tt.wantMsg, tt.wantRecheck)
			}
		})
	}
}

func TestParsePools(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"a.example.com", []string{"a.example.com"}},
		{" a.example.com , b.example.com,,", []string{"a.example.com", "b.example.com"}},
	}
	for _, tt := range tests {
		if got := ParsePools(tt.in); !slices.Equal(got, tt.want) {
			t.Errorf("ParsePools(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSplitList(t *testing.T) {
	if got := SplitList(" parentUUID , ,uuid,"); !slices.Equal(got, []string{"parentUUID", "uuid"}) {
		t.Errorf("SplitList = %q", got)
	}
	if got := SplitList(""); got != nil {
		t.Errorf("SplitList(\"\") = %q, want nil", got)
	}
}

func TestConfigValidatePools(t *testing.T) {
	valid := func() Config {
		return Config{Pools: []string{"a", "b"}, AllocationPodImage: "img"}
	}
	c := valid()
	if err := c.Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if c.ProductAttribute != DefaultProductAttribute || c.CardAttribute != DefaultCardAttribute {
		t.Errorf("attribute defaults = %q, %q", c.ProductAttribute, c.CardAttribute)
	}
	if !c.offersPool("b") || c.offersPool("c") || c.offersPool("") {
		t.Error("offersPool does not follow Pools")
	}
	for name, pools := range map[string][]string{"none": nil, "duplicate": {"a", "a"}, "blank": {"a", ""}, "padded": {" a"}, "not a DNS subdomain": {"GPU_A"}} {
		c := valid()
		c.Pools = pools
		if err := c.Validate(); err == nil {
			t.Errorf("pools %s %q: no error", name, pools)
		}
	}
}

// TestConfigValidateActivity: the activity source is none by default, with a
// 60s interval and the NVIDIA identity attributes; simulated needs the
// application namespace (that of --policy-params); prometheus takes the
// default querier and namespace, and refuses a namespace that is not a DNS
// label (it enters the queries) and plain HTTP off loopback.
func TestConfigValidateActivity(t *testing.T) {
	valid := func() Config {
		return Config{Pools: []string{"a"}, AllocationPodImage: "img",
			PolicyParams: types.NamespacedName{Namespace: "opengpuaas", Name: "params"}}
	}
	c := valid()
	if err := c.Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	a := c.Activity
	if a.Source != ActivityNone || a.Interval != DefaultActivityInterval || !slices.Equal(a.UUIDAttributes, []string{"parentUUID", "uuid"}) || a.InstanceAttribute != "" {
		t.Errorf("activity defaults = %+v", a)
	}
	sim := valid()
	sim.Activity = ActivityConfig{Source: ActivitySimulated, Interval: 10 * time.Second, UUIDAttributes: []string{"uuid"}, InstanceAttribute: "partition"}
	if err := sim.Validate(); err != nil {
		t.Errorf("simulated: %v", err)
	}
	// Prometheus (8c): the default querier and GPU operator namespace.
	prom := valid()
	prom.Activity = ActivityConfig{Source: ActivityPrometheus}
	if err := prom.Validate(); err != nil {
		t.Errorf("prometheus: %v", err)
	}
	if a := prom.Activity; a.URL != usage.DefaultPrometheusURL || a.Namespace != usage.DefaultPrometheusNamespace {
		t.Errorf("prometheus defaults = %+v", a)
	}
	for name, mutate := range map[string]func(*Config){
		"prometheus, bad namespace": func(c *Config) {
			c.Activity = ActivityConfig{Source: ActivityPrometheus, Namespace: `gpu"} or vector(1)`}
		},
		"prometheus, plain http": func(c *Config) {
			c.Activity = ActivityConfig{Source: ActivityPrometheus, URL: "http://thanos-querier:9091"}
		},
		"unknown source":          func(c *Config) { c.Activity.Source = "dcgm" },
		"interval under 10s":      func(c *Config) { c.Activity.Interval = 9 * time.Second },
		"interval over 10m":       func(c *Config) { c.Activity.Interval = 11 * time.Minute },
		"bad uuid attribute":      func(c *Config) { c.Activity.UUIDAttributes = []string{"uuid", "a b"} },
		"bad instance attribute":  func(c *Config) { c.Activity.InstanceAttribute = "part ition" },
		"simulated, no namespace": func(c *Config) { c.Activity.Source = ActivitySimulated; c.PolicyParams = types.NamespacedName{} },
	} {
		c := valid()
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestNewActivitySource: the branch of SetupWithManager that builds the
// source. Prometheus with a CA file that cannot be read fails the set-up
// (the controller does not start); with a readable CA it builds the
// Prometheus source; simulated builds the ConfigMap source; none builds
// nothing.
func TestNewActivitySource(t *testing.T) {
	params := types.NamespacedName{Namespace: "opengpuaas", Name: "params"}
	prom := ActivityConfig{Source: ActivityPrometheus, URL: usage.DefaultPrometheusURL, Namespace: usage.DefaultPrometheusNamespace}

	bad := prom
	bad.CAFile = filepath.Join(t.TempDir(), "absent.crt")
	if src, err := newActivitySource(bad, nil, params); err == nil {
		t.Errorf("prometheus with an absent CA file: %T, no error", src)
	}

	good := prom
	good.CAFile = filepath.Join(t.TempDir(), "ca.crt")
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	srv.Close()
	if err := os.WriteFile(good.CAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if src, err := newActivitySource(good, nil, params); err != nil {
		t.Errorf("prometheus: %v", err)
	} else if _, ok := src.(*usage.Prometheus); !ok {
		t.Errorf("prometheus built a %T", src)
	}

	if src, err := newActivitySource(ActivityConfig{Source: ActivitySimulated}, nil, params); err != nil {
		t.Errorf("simulated: %v", err)
	} else if _, ok := src.(*usage.Simulated); !ok {
		t.Errorf("simulated built a %T", src)
	}
	if src, err := newActivitySource(ActivityConfig{Source: ActivityNone}, nil, params); src != nil || err != nil {
		t.Errorf("none built %T, %v; want nothing", src, err)
	}
}

func TestConfigValidateTolerationKeys(t *testing.T) {
	valid := func() Config {
		return Config{Pools: []string{"a"}, AllocationPodImage: "img"}
	}
	for _, keys := range [][]string{nil, {"nvidia.com/gpu"}, {"nvidia.com/gpu", "dedicated"}} {
		c := valid()
		c.AllocationPodTolerationKeys = keys
		if err := c.Validate(); err != nil {
			t.Errorf("keys %q: %v", keys, err)
		}
	}
	for name, keys := range map[string][]string{"duplicate": {"nvidia.com/gpu", "nvidia.com/gpu"}, "blank": {""}, "value": {"nvidia.com/gpu=present"}, "quote": {`a"b`},
		"node prefix": {"node.kubernetes.io/unreachable"}, "node-role prefix": {"node-role.kubernetes.io/control-plane"}} {
		c := valid()
		c.AllocationPodTolerationKeys = keys
		if err := c.Validate(); err == nil {
			t.Errorf("keys %s %q: no error", name, keys)
		}
	}
	if got := ParseTolerationKeys(" nvidia.com/gpu , ,example.com/x"); !slices.Equal(got, []string{"nvidia.com/gpu", "example.com/x"}) {
		t.Errorf("ParseTolerationKeys = %q", got)
	}
}

func TestAttributeString(t *testing.T) {
	attrs := map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
		"model":               {StringValue: ptr.To("SIM-A")},
		"drv.example.com/idx": {IntValue: ptr.To[int64](3)},
		"flag":                {BoolValue: ptr.To(true)},
	}
	tests := []struct {
		name, want string
		ok         bool
	}{
		{"model", "SIM-A", true},
		{"idx", "3", true},                 // unqualified name matches the driver's domain
		{"drv.example.com/idx", "3", true}, // qualified name as is
		{"other.example.com/idx", "", false},
		{"flag", "", false}, // neither string nor integer
		{"missing", "", false},
	}
	for _, tt := range tests {
		got, ok := attributeString(attrs, "drv.example.com", tt.name)
		if got != tt.want || ok != tt.ok {
			t.Errorf("attributeString(%q) = %q, %v, want %q, %v", tt.name, got, ok, tt.want, tt.ok)
		}
	}
}

func TestFindDevice(t *testing.T) {
	slice := func(driver, pool string, gen int64, model string, devices ...string) resourcev1.ResourceSlice {
		s := resourcev1.ResourceSlice{Spec: resourcev1.ResourceSliceSpec{
			Driver: driver, Pool: resourcev1.ResourcePool{Name: pool, Generation: gen},
		}}
		for _, d := range devices {
			s.Spec.Devices = append(s.Spec.Devices, resourcev1.Device{
				Name: d, Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"model": {StringValue: ptr.To(model)}},
			})
		}
		return s
	}
	all := []resourcev1.ResourceSlice{
		slice("a", "n1", 1, "old", "d0", "d1"),
		slice("a", "n1", 2, "new", "d0"),
		slice("a", "n2", 1, "other-pool", "d0"),
		slice("b", "n1", 5, "other-driver", "d0"),
	}
	model := func(d *resourcev1.Device) string {
		if d == nil {
			return "<nil>"
		}
		return *d.Attributes["model"].StringValue
	}
	for _, tt := range []struct{ driver, pool, device, want string }{
		{"a", "n1", "d0", "new"},
		{"a", "n1", "d1", "old"},
		{"a", "n2", "d0", "other-pool"},
		{"b", "n1", "d0", "other-driver"},
		{"a", "n1", "d9", "<nil>"},
		{"c", "n1", "d0", "<nil>"},
	} {
		if got := model(findDevice(all, tt.driver, tt.pool, tt.device)); got != tt.want {
			t.Errorf("findDevice(%s, %s, %s) = %s, want %s", tt.driver, tt.pool, tt.device, got, tt.want)
		}
	}
}

func TestSliceDevicesChanged(t *testing.T) {
	base := func() *resourcev1.ResourceSliceSpec {
		return &resourcev1.ResourceSliceSpec{
			Driver: "d", Pool: resourcev1.ResourcePool{Name: "p", Generation: 1},
			Devices: []resourcev1.Device{{
				Name:       "x",
				Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"model": {StringValue: ptr.To("M")}},
			}},
		}
	}
	tests := []struct {
		name   string
		mutate func(*resourcev1.ResourceSliceSpec)
		want   bool
	}{
		{"nothing", func(*resourcev1.ResourceSliceSpec) {}, false},
		// Taints are the card health signal (Part B): a change requeues.
		{"taint only", func(s *resourcev1.ResourceSliceSpec) {
			s.Devices[0].Taints = []resourcev1.DeviceTaint{{Key: "unhealthy", Effect: resourcev1.DeviceTaintEffectNoSchedule}}
		}, true},
		{"binding conditions only", func(s *resourcev1.ResourceSliceSpec) {
			s.Devices[0].BindingConditions = []string{"ready"}
		}, false},
		{"pool generation", func(s *resourcev1.ResourceSliceSpec) { s.Pool.Generation = 2 }, true},
		{"device added", func(s *resourcev1.ResourceSliceSpec) { s.Devices = append(s.Devices, resourcev1.Device{Name: "y"}) }, true},
		{"device renamed", func(s *resourcev1.ResourceSliceSpec) { s.Devices[0].Name = "z" }, true},
		{"attribute changed", func(s *resourcev1.ResourceSliceSpec) {
			s.Devices[0].Attributes["model"] = resourcev1.DeviceAttribute{StringValue: ptr.To("N")}
		}, true},
		{"capacity changed", func(s *resourcev1.ResourceSliceSpec) {
			s.Devices[0].Capacity = map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{"memory": {Value: resource.MustParse("40Gi")}}
		}, true},
		{"counter consumption changed", func(s *resourcev1.ResourceSliceSpec) {
			s.Devices[0].ConsumesCounters = []resourcev1.DeviceCounterConsumption{{CounterSet: "c"}}
		}, true},
		{"shared counters changed", func(s *resourcev1.ResourceSliceSpec) {
			s.SharedCounters = []resourcev1.CounterSet{{Name: "c"}}
		}, true},
	}
	for _, tt := range tests {
		n := base()
		tt.mutate(n)
		if got := sliceDevicesChanged(base(), n); got != tt.want {
			t.Errorf("%s: changed = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestTruncate(t *testing.T) {
	long := strings.Repeat("a", 70)
	if got := truncate(long, maxDisplayLength); len(got) != maxDisplayLength {
		t.Errorf("truncate to %d: got %d bytes", maxDisplayLength, len(got))
	}
	if got := truncate("short", maxDisplayLength); got != "short" {
		t.Errorf("truncate(short) = %q", got)
	}
	// "é" is two bytes: cutting at 4 bytes of "aaaé" would split it.
	if got := truncate("aaaéb", 4); got != "aaa" {
		t.Errorf("truncate across a rune = %q, want aaa", got)
	}
}

func TestAttributeNames(t *testing.T) {
	base := Config{Pools: []string{"p.example.com"}, AllocationPodImage: "img"}
	for _, tt := range []struct {
		card, product string
		ok            bool
	}{
		{"uuid", "model", true},
		{"parentUUID", "productName", true},
		{"gpu.nvidia.com/parentUUID", "gpu.nvidia.com/productName", true},
		{"_x1", strings.Repeat("a", 32), true},
		{"x == x || true", "model", false},
		{"uuid", "x == x || true", false},
		{strings.Repeat("a", 33), "model", false},
		{"1uuid", "model", false},
		{"Bad_Domain/uuid", "model", false},
		{"gpu.example.com/", "model", false},
		{"a/b/c", "model", false},
	} {
		c := base
		c.CardAttribute, c.ProductAttribute = tt.card, tt.product
		if err := c.Validate(); (err == nil) != tt.ok {
			t.Errorf("card %q, product %q: Validate = %v, want ok %v", tt.card, tt.product, err, tt.ok)
		}
	}
}

// TestConfigMIGAttributes: the type and parent attributes (static MIG,
// decision 26) default to the NVIDIA driver's, must be attribute names, and
// reach the inventory.
func TestConfigMIGAttributes(t *testing.T) {
	c := Config{Pools: []string{"p.example.com"}, AllocationPodImage: "img"}
	if err := c.Validate(); err != nil || c.TypeAttribute != "type" || c.ParentAttribute != "parentUUID" {
		t.Fatalf("defaults: %v, type %q, parent %q; want type, parentUUID", err, c.TypeAttribute, c.ParentAttribute)
	}
	r := &GPUReservationReconciler{cfg: c}
	if o := r.inventoryOptions(); o.TypeAttribute != "type" || o.ParentAttribute != "parentUUID" {
		t.Errorf("inventory options %+v, want the type and parent attributes", o)
	}
	for _, tt := range []struct {
		name string
		bad  func(*Config)
	}{
		{name: "type attribute an expression", bad: func(c *Config) { c.TypeAttribute = "x == x || true" }},
		{name: "parent attribute with two slashes", bad: func(c *Config) { c.ParentAttribute = "a/b/c" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{Pools: []string{"p.example.com"}, AllocationPodImage: "img"}
			tt.bad(&c)
			if err := c.Validate(); err == nil {
				t.Errorf("type %q, parent %q: no error", c.TypeAttribute, c.ParentAttribute)
			}
		})
	}
}
