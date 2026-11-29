// Package pools holds what the controller, the operator and the portal share
// about the GPU pools' DeviceClasses: the driver a class selects, and the
// classes outside the pools that select a pool driver's devices, which the
// write protection does not cover (docs/architecture.md, section 5, "Every
// class of the GPU driver must be a pool").
package pools

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
)

// driverSelector matches `device.driver == "<x>"` or `device.driver == '<x>'`
// inside a CEL expression. The regexp is never modified after compilation.
var driverSelector = regexp.MustCompile(`(?:^|[^\w.])device\.driver\s*==\s*(?:"([^"\\]+)"|'([^'\\]+)')`)

// DriverName returns the DRA driver a DeviceClass selects. It is read from the
// first CEL selector that compares device.driver with a string literal; when
// there is none, the class name is used (the simulated and the NVIDIA drivers
// use the same string for both).
func DriverName(class *resourcev1.DeviceClass) string {
	for _, sel := range class.Spec.Selectors {
		if sel.CEL == nil {
			continue
		}
		if m := driverSelector.FindStringSubmatch(sel.CEL.Expression); m != nil {
			if m[1] != "" {
				return m[1]
			}
			return m[2]
		}
	}
	return class.Name
}

// Bypass is a DeviceClass outside the pools that can select the devices of
// a pool's driver. A claim through it gets a GPU without the portal, its
// quota or its admission policies.
type Bypass struct {
	Class, Driver string
}

// Message says what is wrong with the class.
func (b Bypass) Message() string {
	return fmt.Sprintf("DeviceClass %s selects devices of pool driver %s but is not a pool; claims through it bypass the GPU portal", b.Class, b.Driver)
}

// Bypassing returns the classes that are not pools but whose CEL selectors
// name the driver of a pool, as device.driver == "<driver>" or as the
// driver's attribute or capacity domain ("<driver>/..." or ["<driver>"]),
// and the classes without any CEL selector, which select every device. The
// drivers are those of the pools that have a DeviceClass in classes. It is a
// string match: a selector that builds the driver name from pieces is not
// seen. scripts/preflight.sh ports the same rule to awk; keep them equal.
func Bypassing(classes []resourcev1.DeviceClass, pools []string) []Bypass {
	var drivers []string
	for i := range classes {
		if slices.Contains(pools, classes[i].Name) {
			if d := DriverName(&classes[i]); !slices.Contains(drivers, d) {
				drivers = append(drivers, d)
			}
		}
	}
	slices.Sort(drivers)
	var found []Bypass
	for i := range classes {
		c := &classes[i]
		if slices.Contains(pools, c.Name) {
			continue
		}
		var exprs []string
		for _, s := range c.Spec.Selectors {
			if s.CEL != nil {
				exprs = append(exprs, s.CEL.Expression)
			}
		}
		for _, d := range drivers {
			if len(exprs) == 0 || slices.ContainsFunc(exprs, func(e string) bool { return mentionsDriver(e, d) }) {
				found = append(found, Bypass{Class: c.Name, Driver: d})
			}
		}
	}
	return found
}

// Classes returns the names of the classes of bs, sorted, each once.
func Classes(bs []Bypass) []string {
	var names []string
	for _, b := range bs {
		if !slices.Contains(names, b.Class) {
			names = append(names, b.Class)
		}
	}
	slices.Sort(names)
	return names
}

// mentionsDriver reports whether a CEL expression has the driver name as a
// string literal, or as the domain of a qualified name.
func mentionsDriver(expr, driver string) bool {
	for _, q := range []string{`"`, `'`} {
		if strings.Contains(expr, q+driver+q) || strings.Contains(expr, q+driver+"/") {
			return true
		}
	}
	return false
}
