package pools

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// InitialPoolSpec resolves settings for a validated pool identity. A newly
// managed class starts closed, regardless of the legacy newPoolsDefault
// setting. A legacy class without configured settings keeps its existing
// bootstrap behavior. Already configured settings are copied unchanged.
//
// existing must belong to this current pool lifecycle, not a retained record
// from a deleted pool. The caller must establish that distinction and keep the
// admission fence closed until creation is complete. Creation and any fallback
// for a missing GPUPool must use the same authoritative managed-new decision;
// neither this function nor a nil existing value proves that a pool is new.
//
// The settings returned with an error are closed, whatever they are read as.
func InitialPoolSpec(name string, existing *v1alpha1.GPUPoolSpec, managedNew, legacyDefault bool) (v1alpha1.GPUPoolSpec, error) {
	closed := v1alpha1.GPUPoolSpec{Enabled: new(false), Default: new(false)}
	if problems := validation.IsDNS1123Subdomain(name); len(problems) != 0 {
		return closed, fmt.Errorf("invalid pool name: %s", strings.Join(problems, "; "))
	}
	if existing != nil {
		if existing.DeviceClassName != name {
			return closed, fmt.Errorf("pool settings name a different DeviceClass")
		}
		return *existing.DeepCopy(), nil
	}
	enabled, everyTeam := !managedNew, !managedNew && legacyDefault
	return v1alpha1.GPUPoolSpec{DeviceClassName: name, Enabled: &enabled, Default: &everyTeam}, nil
}
