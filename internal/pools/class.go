package pools

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// ManagedByLabel with the value ManagedByOperator marks what the operator
	// makes. The DeviceClass of a pool made by hand has another value.
	ManagedByLabel    = "app.kubernetes.io/managed-by"
	ManagedByOperator = "opengpuaas-operator"
	// AnnotationPoolClassUID, on the DeviceClass of a managed pool, is the UID
	// of its GPUPoolClass. A name alone would also fit a later pool.
	AnnotationPoolClassUID = "opengpuaas.io/pool-class-uid"
)

// ProductSelector is the CEL selector of the cards of one model: the driver
// and the product name. A device of the driver without a product name is no
// match: without the test in the middle it would be an error, and an error on
// one device stops every request of the pool. The driver comes first, so that
// Pins finds it. attribute may be written with its own domain; without one it
// is in the driver's. Nothing is escaped: the caller knows that no text leaves
// its quotes (ManagedPool.DeviceClass checks it).
func ProductSelector(driver, attribute, model string) string {
	domain, id := attributeDomain(driver, attribute)
	return fmt.Sprintf(`device.driver == "%[1]s" && "%[3]s" in device.attributes["%[2]s"] && device.attributes["%[2]s"].%[3]s == "%[4]s"`,
		driver, domain, id, model)
}

func attributeDomain(driver, attribute string) (domain, id string) {
	if d, a, ok := strings.Cut(attribute, "/"); ok {
		return d, a
	}
	return driver, attribute
}

// ManagedPool is what the DeviceClass of a managed pool is made of.
type ManagedPool struct {
	// Name and UID are those of the GPUPoolClass.
	Name string
	UID  types.UID
	// Driver publishes the cards, Attribute holds their product name, and
	// Model is that name.
	Driver, Attribute, Model string
}

// attributeID is the part of an attribute name behind the domain. The regexp
// is never modified after compilation.
var attributeID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// DeviceClass is the DeviceClass the pool must have, exactly. The texts come
// from the cluster, so it refuses one that would change the selector.
func (p ManagedPool) DeviceClass() (*resourcev1.DeviceClass, error) {
	if p.Name == "" || p.UID == "" {
		return nil, errors.New("a managed pool needs a name and the UID of its GPUPoolClass")
	}
	domain, id := attributeDomain(p.Driver, p.Attribute)
	for what, text := range map[string]string{"driver": p.Driver, "attribute domain": domain, "model": p.Model} {
		if text == "" || strconv.Quote(text) != `"`+text+`"` {
			return nil, fmt.Errorf("the %s %q of pool %s cannot stand in a selector", what, text, p.Name)
		}
	}
	if !attributeID.MatchString(id) {
		return nil, fmt.Errorf("the product attribute %q of pool %s cannot stand in a selector", p.Attribute, p.Name)
	}
	return &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:        p.Name,
			Labels:      map[string]string{ManagedByLabel: ManagedByOperator},
			Annotations: map[string]string{AnnotationPoolClassUID: string(p.UID)},
		},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{
			{CEL: &resourcev1.CELDeviceSelector{Expression: ProductSelector(p.Driver, p.Attribute, p.Model)}},
		}},
	}, nil
}

// DeviceClassDifference names the first part of live that is not as want
// (ManagedPool.DeviceClass); empty: none. The whole spec counts, so also a
// field that a later Kubernetes adds. More labels and annotations are no
// difference: other tools add them, and they select nothing.
func DeviceClassDifference(live, want *resourcev1.DeviceClass) string {
	switch {
	case live.Labels[ManagedByLabel] != want.Labels[ManagedByLabel]:
		return "label"
	case live.Annotations[AnnotationPoolClassUID] != want.Annotations[AnnotationPoolClassUID]:
		return "annotation"
	case !apiequality.Semantic.DeepEqual(live.Spec.Selectors, want.Spec.Selectors):
		return "selector"
	case !apiequality.Semantic.DeepEqual(live.Spec, want.Spec):
		return "spec"
	case len(live.Finalizers) > 0:
		return "finalizer " + live.Finalizers[0]
	case len(live.OwnerReferences) > 0:
		return "owner"
	}
	return ""
}
