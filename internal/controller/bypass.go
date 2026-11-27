package controller

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	resourcev1 "k8s.io/api/resource/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// classBypass is a DeviceClass outside --pools that can select the devices
// of a pool's driver. A claim through it gets a GPU without the portal, its
// quota or its admission policies.
type classBypass struct {
	class, driver string
}

func (b classBypass) message() string {
	return fmt.Sprintf("DeviceClass %s selects devices of pool driver %s but is not a pool; claims through it bypass the GPU portal", b.class, b.driver)
}

// bypassingClasses returns the classes that are not pools but whose CEL
// selectors name the driver of a pool, as device.driver == "<driver>" or as
// the driver's attribute or capacity domain ("<driver>/..." or
// ["<driver>"]), and the classes without any CEL selector, which select every
// device. It is a string match: a selector that builds the driver name from
// pieces is not seen.
func bypassingClasses(classes []resourcev1.DeviceClass, pools []string) []classBypass {
	var drivers []string
	for i := range classes {
		if slices.Contains(pools, classes[i].Name) {
			if d := DriverName(&classes[i]); !slices.Contains(drivers, d) {
				drivers = append(drivers, d)
			}
		}
	}
	slices.Sort(drivers)
	var found []classBypass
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
				found = append(found, classBypass{class: c.Name, driver: d})
			}
		}
	}
	return found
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

// warnBypassingClasses runs once when the manager starts and logs a warning
// for every DeviceClass that lets claims reach a pool's devices around the
// portal. It never fails the start.
func (r *GPUAssignmentReconciler) warnBypassingClasses(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("deviceclass-check")
	var list resourcev1.DeviceClassList
	if err := r.apiReader.List(ctx, &list); err != nil {
		log.Error(err, "list device classes to check for classes that bypass the pools")
		return nil
	}
	warn := slog.New(logr.ToSlogHandler(log))
	for _, b := range bypassingClasses(list.Items, r.cfg.Pools) {
		warn.WarnContext(ctx, b.message(), "deviceClass", b.class, "driver", b.driver)
	}
	return nil
}
