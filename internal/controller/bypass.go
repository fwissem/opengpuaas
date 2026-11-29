package controller

import (
	"context"
	"log/slog"

	"github.com/go-logr/logr"
	resourcev1 "k8s.io/api/resource/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/dra-gpu-portal/internal/pools"
)

// warnBypassingClasses runs once when the manager starts and logs a warning
// for every DeviceClass that lets claims reach a pool's devices around the
// portal (pools.Bypassing), and for every pool class whose driver cannot
// be determined (pools.PoolDrivers). It never fails the start: the preflight and the
// operator refuse such a cluster before the install, and a controller that
// crash-looped at run time would stop releasing and expiring assignments.
func (r *GPUAssignmentReconciler) warnBypassingClasses(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("deviceclass-check")
	var list resourcev1.DeviceClassList
	if err := r.apiReader.List(ctx, &list); err != nil {
		log.Error(err, "list device classes to check for classes that bypass the pools")
		return nil
	}
	warn := slog.New(logr.ToSlogHandler(log))
	drivers, unknown := pools.PoolDrivers(list.Items, r.cfg.Pools)
	for _, c := range unknown {
		warn.WarnContext(ctx, `the driver of a pool's DeviceClass cannot be determined: give it a selector device.driver == "<driver>"; until then the classes that bypass the pools cannot be found`, "deviceClass", c)
	}
	if len(unknown) > 0 {
		// Without every pool driver the bypass check means nothing.
		return nil
	}
	for _, b := range pools.Bypassing(list.Items, r.cfg.Pools, drivers) {
		warn.WarnContext(ctx, b.Message(), "deviceClass", b.Class, "driver", b.Driver)
	}
	return nil
}
