package controller

import (
	"context"
	"log/slog"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/internal/pools"
)

// ParamProtectedDeviceClasses is the parameter ConfigMap key of the
// protected DeviceClasses (decision 48), comma-separated.
const ParamProtectedDeviceClasses = "protectedDeviceClasses"

// warnBypassingClasses runs once when the manager starts and logs a warning
// for every DeviceClass that lets claims reach a pool's devices around the
// portal (pools.Bypassing), and for every pool class whose driver cannot
// be determined (pools.PoolDrivers). The protected classes of the parameter
// ConfigMap are covered by the users' write protection and are not
// reported as bypassing, only logged as skipped (audit C-6); when the
// ConfigMap cannot be read, none is skipped. It never
// fails the start: the preflight and the operator refuse such a cluster
// before the install, and a controller that crash-looped at run time would
// stop releasing and expiring assignments.
func (r *GPUReservationReconciler) warnBypassingClasses(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("deviceclass-check")
	var list resourcev1.DeviceClassList
	if err := r.apiReader.List(ctx, &list); err != nil {
		log.Error(err, "list device classes to check for classes that bypass the pools")
		return nil
	}
	var protected []string
	if r.cfg.PolicyParams.Name != "" {
		var cm corev1.ConfigMap
		if err := r.apiReader.Get(ctx, r.cfg.PolicyParams, &cm); err != nil {
			log.Error(err, "read the protected DeviceClasses from the policy parameters; every class outside the pools is checked")
		} else {
			protected = ParsePools(cm.Data[ParamProtectedDeviceClasses])
		}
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
	for _, b := range pools.Bypassing(list.Items, r.cfg.Pools, nil, drivers) {
		if slices.Contains(protected, b.Class) {
			// Audit C-6: the protection is the policies' own literal, which the
			// controller cannot read; the skip is logged so that a class added
			// to the ConfigMap only can be found.
			log.Info("a DeviceClass that reaches the pools' devices is not reported because the policy parameters list it as protected; "+
				"it is protected only if the protectedDeviceClasses literal of gpu-claim-write-protection, "+
				"gpu-claim-template-write-protection and gpu-extended-resource-protection lists it too (preflight check 15 compares them)",
				"deviceClass", b.Class, "driver", b.Driver)
			continue
		}
		warn.WarnContext(ctx, b.Message(), "deviceClass", b.Class, "driver", b.Driver)
	}
	return nil
}
