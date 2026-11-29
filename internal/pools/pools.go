// Package pools holds what the controller, the operator and the portal share
// about the GPU pools' DeviceClasses: the driver a class selects, the
// classes outside the pools that may select a pool driver's devices, which
// the write protection does not cover (docs/architecture.md, section 5,
// "Every class of the GPU driver must be a pool"), and the allocation pod's
// toleration keys.
package pools

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// driverSelector matches `device.driver == "<x>"` or `device.driver == '<x>'`
// inside a CEL expression. The regexp is never modified after compilation.
var driverSelector = regexp.MustCompile(`(?:^|[^\w.])device\.driver\s*==\s*(?:"([^"\\]+)"|'([^'\\]+)')`)

// DriverName returns the DRA driver a DeviceClass selects, for building
// claims and reading inventories. It is read from the first CEL selector
// that compares device.driver with a string literal; when there is none,
// the class name is used (the simulated and the NVIDIA drivers use the same
// string for both). The bypass check never uses that fallback: it reads
// the pins of PoolDrivers, and refuses a pool class without any.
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

// exactPin matches a whole conjunct that compares device.driver with a
// string literal, in either operand order. The regexps are never modified
// after compilation.
var exactPin = []*regexp.Regexp{
	regexp.MustCompile(`^device\.driver[ \t\r\n]*==[ \t\r\n]*(?:"([^"]+)"|'([^']+)')$`),
	regexp.MustCompile(`^(?:"([^"]+)"|'([^']+)')[ \t\r\n]*==[ \t\r\n]*device\.driver$`),
}

// Pins returns the drivers the CEL selectors of a class are pinned to
// (AnchoredPins), in the order of the selectors and of the conjuncts, each
// once. Selectors are ANDed, so a class with a pin selects only devices of
// that driver. A pool reaches the devices of its pins; a pool class without
// any is refused, since the drivers it reaches cannot be told.
func Pins(class *resourcev1.DeviceClass) []string {
	var pins []string
	for _, sel := range class.Spec.Selectors {
		if sel.CEL == nil {
			continue
		}
		for _, d := range AnchoredPins(sel.CEL.Expression) {
			if !slices.Contains(pins, d) {
				pins = append(pins, d)
			}
		}
	}
	return pins
}

// literal returns the string literal of an exactPin match.
func literal(e string, m []int) string {
	if m[2] >= 0 {
		return e[m[2]:m[3]]
	}
	return e[m[4]:m[5]]
}

// PoolDrivers returns the drivers the pools' DeviceClasses pin (Pins),
// sorted, each once, and the pool classes, in the order of classes, that
// pin none. A pool without a DeviceClass in classes adds nothing.
func PoolDrivers(classes []resourcev1.DeviceClass, pools []string) (drivers, unknown []string) {
	for i := range classes {
		if !slices.Contains(pools, classes[i].Name) {
			continue
		}
		pins := Pins(&classes[i])
		if len(pins) == 0 {
			unknown = append(unknown, classes[i].Name)
		}
		for _, d := range pins {
			if !slices.Contains(drivers, d) {
				drivers = append(drivers, d)
			}
		}
	}
	slices.Sort(drivers)
	return drivers, unknown
}

// AnchoredPins returns the drivers a CEL expression is pinned to: those of
// its top-level && conjuncts that are exactly device.driver == "<driver>"
// (either quote style, operands in either order), the whole expression
// being one conjunct when it has no top-level &&. An expression with a
// backslash or a triple quote, or with ||, ?, // or unbalanced brackets
// outside its string literals, has none: a device may then match it
// without matching the comparison. The scan is plain enough for awk to
// repeat it (scripts/preflight.sh).
func AnchoredPins(expr string) []string {
	if strings.Contains(expr, `\`) || strings.Contains(expr, `"""`) || strings.Contains(expr, `'''`) {
		return nil
	}
	var parts []string
	var quote byte
	depth, start := 0, 0
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		var next byte
		if i+1 < len(expr) {
			next = expr[i+1]
		}
		switch {
		case c == '"' || c == '\'':
			quote = c
		case c == '?', c == '|' && next == '|', c == '/' && next == '/':
			return nil
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			if depth--; depth < 0 {
				return nil
			}
		case c == '&' && next == '&' && depth == 0:
			parts = append(parts, expr[start:i])
			i++
			start = i + 1
		}
	}
	if quote != 0 || depth != 0 {
		return nil
	}
	parts = append(parts, expr[start:])
	var pins []string
	for _, p := range parts {
		p = strings.Trim(p, " \t\r\n")
		for _, re := range exactPin {
			if m := re.FindStringSubmatchIndex(p); m != nil {
				pins = append(pins, literal(p, m))
				break
			}
		}
	}
	return pins
}

// Bypass is a DeviceClass outside the pools that may select the devices of
// a pool's driver. A claim through it gets a GPU without the portal, its
// quota or its admission policies.
type Bypass struct {
	Class string
	// Driver is the pool driver a selector pins the class to, or empty
	// when no selector pins it to any driver.
	Driver string
}

// Message says what is wrong with the class.
func (b Bypass) Message() string {
	if b.Driver == "" {
		return fmt.Sprintf(`DeviceClass %s is not a pool and no selector pins it to a driver other than the pools' (device.driver == "<driver>"), so it may select their devices; claims through it bypass the GPU portal`, b.Class)
	}
	return fmt.Sprintf("DeviceClass %s selects devices of pool driver %s but is not a pool; claims through it bypass the GPU portal", b.Class, b.Driver)
}

// Bypassing returns the classes, in the order of classes, that are not
// pools and that no CEL selector proves to be outside the pool drivers
// (drivers, from PoolDrivers). The only proof is a selector pinned (AnchoredPins) to a
// driver that is not a pool driver; every other class bypasses, among them
// a class without selectors, a selector of true, device.driver != "x",
// startsWith or matches, and selectors on attributes only. A pool class
// that pins no driver adds no driver: callers refuse it first.
// scripts/preflight.sh ports the same rule to awk; keep them equal.
func Bypassing(classes []resourcev1.DeviceClass, pools, drivers []string) []Bypass {
	var found []Bypass
	for i := range classes {
		c := &classes[i]
		if slices.Contains(pools, c.Name) {
			continue
		}
		pins := Pins(c)
		if slices.ContainsFunc(pins, func(d string) bool { return !slices.Contains(drivers, d) }) {
			continue
		}
		b := Bypass{Class: c.Name}
		if len(pins) > 0 {
			b.Driver = pins[0]
		}
		found = append(found, b)
	}
	return found
}

// Unacknowledged returns bs without the classes an administrator listed as
// harmless (spec.acknowledgedDeviceClasses of the operator,
// PREFLIGHT_ACKNOWLEDGED_CLASSES of the preflight). An acknowledgement
// covers only a class the rule cannot prove either way (Driver empty): a
// class pinned to a pool driver selects pool devices and stays.
func Unacknowledged(bs []Bypass, acknowledged []string) []Bypass {
	return slices.DeleteFunc(slices.Clone(bs), func(b Bypass) bool { return b.Driver == "" && slices.Contains(acknowledged, b.Class) })
}

// Acknowledged returns the classes of bs whose acknowledgement is in
// force, sorted, each once: the exemptions, to be reported.
func Acknowledged(bs []Bypass, acknowledged []string) []string {
	return Classes(slices.DeleteFunc(slices.Clone(bs), func(b Bypass) bool { return b.Driver != "" || !slices.Contains(acknowledged, b.Class) }))
}

// AcknowledgementIgnored returns the acknowledged classes of bs that are
// pinned to a pool driver, sorted, each once: their acknowledgement is
// ignored.
func AcknowledgementIgnored(bs []Bypass, acknowledged []string) []string {
	return Classes(slices.DeleteFunc(slices.Clone(bs), func(b Bypass) bool { return b.Driver == "" || !slices.Contains(acknowledged, b.Class) }))
}

// Outside returns the classes, in the order of classes, that are neither
// pools nor acknowledged. While a pool has no DeviceClass its drivers are
// unknown, so none of them can be proved safe.
func Outside(classes []resourcev1.DeviceClass, pools, acknowledged []string) []string {
	var names []string
	for _, c := range classes {
		if !slices.Contains(pools, c.Name) && !slices.Contains(acknowledged, c.Name) {
			names = append(names, c.Name)
		}
	}
	return names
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

// MaxTolerationKeys is the largest number of taint keys the allocation pod
// may tolerate.
const MaxTolerationKeys = 16

// forbiddenTolerationPrefixes are the platform's taint key prefixes:
// tolerating one would let the allocation pod land on a node that is not
// ready, unreachable or being drained, or on one reserved for the control
// plane or the infrastructure. controller-restrictions-pods admits the
// platform's own node.kubernetes.io/ tolerations on its own terms.
var forbiddenTolerationPrefixes = []string{"node.kubernetes.io/", "node-role.kubernetes.io/"}

// ValidateTolerationKeys checks the allocation pod's toleration keys: at
// most MaxTolerationKeys, each a qualified name (the syntax of a taint
// key), none twice, none under a platform prefix (node.kubernetes.io/,
// node-role.kubernetes.io/).
func ValidateTolerationKeys(keys []string) error {
	var errs []error
	if len(keys) > MaxTolerationKeys {
		errs = append(errs, fmt.Errorf("at most %d toleration keys, got %d", MaxTolerationKeys, len(keys)))
	}
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		if bad := validation.IsQualifiedName(k); len(bad) > 0 {
			errs = append(errs, fmt.Errorf("toleration key %q is not a taint key: %s", k, strings.Join(bad, "; ")))
		} else if i := slices.IndexFunc(forbiddenTolerationPrefixes, func(p string) bool { return strings.HasPrefix(k, p) }); i >= 0 {
			errs = append(errs, fmt.Errorf("toleration key %q is under the platform's prefix %s", k, forbiddenTolerationPrefixes[i]))
		}
		if seen[k] {
			errs = append(errs, fmt.Errorf("toleration key %q is listed twice", k))
		}
		seen[k] = true
	}
	return errors.Join(errs...)
}
