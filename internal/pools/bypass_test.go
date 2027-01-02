package pools

import (
	"fmt"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
)

func TestPoolBypass(t *testing.T) {
	t.Parallel()
	const driver = "gpu.nvidia.com"
	pinned := func(name, driver string) resourcev1.DeviceClass {
		return class(name, fmt.Sprintf("device.driver == %q", driver))
	}
	claim := func(change func(*resourcev1.ResourceClaim), requests ...resourcev1.DeviceRequest) resourcev1.ResourceClaim {
		c := resourcev1.ResourceClaim{Spec: resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: requests}}}
		if change != nil {
			change(&c)
		}
		return c
	}
	exact := func(class string, admin *bool) resourcev1.DeviceRequest {
		return resourcev1.DeviceRequest{Name: "r", Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: class, AdminAccess: admin}}
	}
	alternative := resourcev1.DeviceRequest{Name: "r", FirstAvailable: []resourcev1.DeviceSubRequest{{Name: "a", DeviceClassName: "other"}, {Name: "b", DeviceClassName: "gpu.nvidia.com"}}}
	withCard := func(c *resourcev1.ResourceClaim) {
		c.Status.Allocation = &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{{Request: "r", Driver: driver, Pool: "n", Device: "gpu-0"}}}}
	}
	protected := []string{"gpu.nvidia.com"}
	for _, tc := range []struct {
		name    string
		classes []resourcev1.DeviceClass
		in      BypassInput
		want    string
	}{
		{name: "only pools", classes: []resourcev1.DeviceClass{pinned("a100", driver), pinned("hand", driver)}},
		{name: "a class of another driver", classes: []resourcev1.DeviceClass{pinned("nic", "nic.example.com")}},
		{
			name: "the driver's own class", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			want: "The DeviceClass gpu.nvidia.com can give the cards of this pool without a reservation. Add it to protectedDeviceClasses in the installation, or remove it.",
		},
		{
			name: "two classes, one without a driver", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver), class("any", "true")},
			want: "The DeviceClasses any, gpu.nvidia.com can give the cards of this pool without a reservation. Add them to protectedDeviceClasses in the installation, or remove them.",
		},
		{name: "protected", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)}, in: BypassInput{Protected: protected}},
		{name: "acknowledged, no driver", classes: []resourcev1.DeviceClass{class("any", "true")}, in: BypassInput{Acknowledged: []string{"any"}}},
		{
			name: "acknowledged but of the pool's driver", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)}, in: BypassInput{Acknowledged: protected},
			want: "The DeviceClass gpu.nvidia.com can give the cards of this pool without a reservation. Add it to protectedDeviceClasses in the installation, or remove it.",
		},
		{
			name: "an older claim through a protected class", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			in:   BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{claim(nil, exact("gpu.nvidia.com", nil))}},
			want: "1 claim through gpu.nvidia.com can take cards of this pool: an administrator must delete it.",
		},
		{
			name: "with a card, as an alternative, and beside a request for monitoring", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{
				claim(withCard, exact("gpu.nvidia.com", nil)), claim(nil, alternative), claim(nil, exact("gpu.nvidia.com", new(true)), exact("gpu.nvidia.com", new(false))),
			}},
			want: "3 claims through gpu.nvidia.com can take cards of this pool: an administrator must delete them.",
		},
		{
			name: "the protected class is gone: it may come back", in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{claim(nil, exact("gpu.nvidia.com", nil))}},
			want: "1 claim through gpu.nvidia.com can take cards of this pool: an administrator must delete it.",
		},
		{
			name: "a protected class of another driver", classes: []resourcev1.DeviceClass{pinned("nic", "nic.example.com")},
			in: BypassInput{Protected: []string{"nic"}, Claims: []resourcev1.ResourceClaim{claim(nil, exact("nic", nil))}},
		},
		{
			name: "monitoring", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{claim(withCard, exact("gpu.nvidia.com", new(true)))}},
		},
		{
			name: "monitoring with a configuration, and with a constraint", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver)},
			in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{
				claim(func(c *resourcev1.ResourceClaim) {
					c.Spec.Devices.Config = []resourcev1.DeviceClaimConfiguration{{}}
				}, exact("gpu.nvidia.com", new(true))),
				claim(func(c *resourcev1.ResourceClaim) {
					c.Spec.Devices.Constraints = []resourcev1.DeviceConstraint{{}}
				}, exact("gpu.nvidia.com", new(true))),
			}},
			want: "2 claims through gpu.nvidia.com can take cards of this pool: an administrator must delete them.",
		},
		{
			name: "claims of the pools and of others", classes: []resourcev1.DeviceClass{pinned("gpu.nvidia.com", driver), pinned("a100", driver)},
			in: BypassInput{Protected: protected, Claims: []resourcev1.ResourceClaim{claim(withCard, exact("a100", nil)), claim(nil, exact("nic", nil)), claim(nil)}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := tc.in
			in.Driver, in.Pools, in.Classes = driver, []string{"a100", "hand"}, tc.classes
			if got := PoolBypass(in); got != tc.want {
				t.Errorf("PoolBypass = %q\nwant         %q", got, tc.want)
			}
			in.Claims = KeepClaims(nil, in.Claims, append([]string{"a100"}, in.Protected...))
			if got := PoolBypass(in); got != tc.want {
				t.Errorf("PoolBypass of what is kept = %q\nwant         %q", got, tc.want)
			}
		})
	}
}
