package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/internal/billing"
)

// liveCurrency reads the currency of the prices added now ("": cost units)
// from the policy parameters with reader, the API server and not the cache: a
// price keeps for good the unit it gets, and a cache can be behind a change.
// known is false when it cannot be read or is no currency: the price then
// waits, also when an earlier value was right. No params: no installation to
// ask, so cost units.
func liveCurrency(reader client.Reader, params types.NamespacedName) func(context.Context) (currency string, known bool) {
	return func(ctx context.Context) (string, bool) {
		if params.Name == "" {
			return "", true
		}
		var cm corev1.ConfigMap
		err := reader.Get(ctx, params, &cm)
		if err == nil {
			var c string
			if c, err = billing.ParseCurrency(cm.Data[billing.ParamCurrency]); err == nil {
				return c, true
			}
		}
		logf.FromContext(ctx).Error(err, "the currency of new prices is not known", "parameter", billing.ParamCurrency)
		return "", false
	}
}
