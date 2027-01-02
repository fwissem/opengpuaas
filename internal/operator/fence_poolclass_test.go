package operator

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestPoolClassStatusHasOneWriterPerField: every status field of a
// GPUPoolClass is either the operator's or the controller's. A field in
// neither list could be changed by both without the policy seeing it.
func TestPoolClassStatusHasOneWriterPerField(t *testing.T) {
	var fields []string
	typ := reflect.TypeFor[v1alpha1.GPUPoolClassStatus]()
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		fields = append(fields, name)
	}
	listed := slices.Concat(poolClassReport, poolClassAllocation)
	slices.Sort(fields)
	slices.Sort(listed)
	if !slices.Equal(fields, listed) {
		t.Errorf("status fields %v, the policy knows %v", fields, listed)
	}
}
