package inventory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/utils/ptr"
)

// NodeModel says that a node publishes cards of a model.
type NodeModel struct {
	Model string
	// Node is empty for cards published for several nodes.
	Node string
	// Driver is the DRA driver that publishes these cards; another driver
	// with cards of the model there has an entry of its own.
	Driver string
	// Classes are the DeviceClasses, of those asked about, that select at
	// least one of these cards; sorted.
	Classes []string
}

// NodeModels lists the card models that the nodes publish, sorted by model,
// node and driver, and which of the classes select cards of them. Every driver counts of
// which a device carries the product attribute; the slices of any other are
// not looked at. As in Build, only the newest generation of a resource pool
// counts. One still being published is an error (BeingPublishedError), and so
// is a class with a selector that does not compile: what is missing is never
// read as absent.
func NodeModels(ctx context.Context, classes []resourcev1.DeviceClass, all []resourcev1.ResourceSlice, productAttribute string) ([]NodeModel, error) {
	compiled := make([][]dracel.CompilationResult, len(classes))
	for i := range classes {
		var err error
		if compiled[i], err = compile(&classes[i]); err != nil {
			return nil, err
		}
	}
	drivers := map[string]bool{}
	for i := range all {
		s := &all[i].Spec
		if slices.ContainsFunc(s.Devices, func(d resourcev1.Device) bool {
			_, ok := attribute(d.Attributes, s.Driver, productAttribute)
			return ok
		}) {
			drivers[s.Driver] = true
		}
	}
	type key struct{ model, node, driver string }
	found := map[key]map[string]bool{}
	for driver := range drivers {
		current, err := newestSlices(all, driver)
		if err != nil {
			return nil, err
		}
		for _, s := range current {
			for i := range s.Spec.Devices {
				d := &s.Spec.Devices[i]
				model, ok := attribute(d.Attributes, driver, productAttribute)
				if !ok {
					continue
				}
				k := key{model, cmp.Or(ptr.Deref(s.Spec.NodeName, ""), ptr.Deref(d.NodeName, "")), driver}
				if found[k] == nil {
					found[k] = map[string]bool{}
				}
				for c := range classes {
					if name := classes[c].Name; !found[k][name] && matches(ctx, compiled[c], driver, d) {
						found[k][name] = true
					}
				}
			}
		}
	}
	// A look that was cut short selects nothing: that is not an answer.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []NodeModel
	for k, by := range found {
		out = append(out, NodeModel{Model: k.model, Node: k.node, Driver: k.driver, Classes: slices.Sorted(maps.Keys(by))})
	}
	slices.SortFunc(out, func(a, b NodeModel) int {
		return cmp.Or(cmp.Compare(a.Model, b.Model), cmp.Compare(a.Node, b.Node), cmp.Compare(a.Driver, b.Driver))
	})
	return out, nil
}

// TrySelector tries a DeviceClass on every device that the driver publishes.
// It must select one of them at least, and give no error on any: one device
// that it fails on stops every request that uses the class.
func TrySelector(ctx context.Context, class *resourcev1.DeviceClass, all []resourcev1.ResourceSlice, driver string) error {
	compiled, err := compile(class)
	if err != nil {
		return err
	}
	current, err := newestSlices(all, driver)
	if err != nil {
		return err
	}
	selected := false
	for _, s := range current {
		for i := range s.Spec.Devices {
			ok, err := evaluate(ctx, compiled, driver, &s.Spec.Devices[i])
			if err != nil {
				return fmt.Errorf("device %s of resource pool %s: %w", s.Spec.Devices[i].Name, s.Spec.Pool.Name, err)
			}
			selected = selected || ok
		}
	}
	if !selected {
		return errors.New("it selects none of the cards")
	}
	return nil
}

// compile compiles the CEL selectors of a DeviceClass.
func compile(class *resourcev1.DeviceClass) ([]dracel.CompilationResult, error) {
	var compiled []dracel.CompilationResult
	for i, sel := range class.Spec.Selectors {
		if sel.CEL == nil {
			continue
		}
		c := selectors.GetOrCompile(sel.CEL.Expression)
		if c.Error != nil {
			return nil, fmt.Errorf("device class %s, selector %d: %s", class.Name, i, c.Error.Error())
		}
		compiled = append(compiled, c)
	}
	return compiled, nil
}
