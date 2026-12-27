package controller

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// metricPolicyParamsPresent is 1 while the leader finds the parameter
// ConfigMap and 0 while it is missing (decision 67, audit R-2): without it
// gpureservation-policy refuses every GPUReservation create (decision 79:
// updates pass, judged by gpureservation-static-policy).
//
//	max(opengpuaas_policy_params_present) == 0  (alert OpenGPUaaSPolicyParamsMissing)
const metricPolicyParamsPresent = "opengpuaas_policy_params_present"

// policyParamsPresent has no series until the leader's first read: a
// replica that is not the leader never reads, so max() over the replicas
// is the leader's, and a rollout does not make it 0.
var policyParamsPresent = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: metricPolicyParamsPresent,
	Help: "1 while the parameter ConfigMap of gpureservation-policy exists, 0 while it is missing (every GPUReservation create is then refused); served by the leader once it has read it.",
}, nil)

// paramsPresence is what the reads of the parameter ConfigMap found, so
// that a change is logged once. The Kustomize route has nothing that
// re-creates the ConfigMap (decision 67: the controller may not create
// ConfigMaps), so the controller reports it: this log, the gauge and its
// alert, and preflight check 24.
type paramsPresence struct {
	gauge *prometheus.GaugeVec
	// state: 0 before a read that told, then presenceFound or presenceMissing.
	state int8
}

const (
	presenceFound int8 = iota + 1
	presenceMissing
)

// observe records the result of a read of the parameter ConfigMap key: err
// nil (found) or NotFound (missing). Any other error tells nothing and
// changes nothing.
func (pp *paramsPresence) observe(ctx context.Context, key types.NamespacedName, err error) {
	if err != nil && !apierrors.IsNotFound(err) {
		return
	}
	state, value := presenceFound, 1.0
	if err != nil {
		state, value = presenceMissing, 0
	}
	pp.gauge.WithLabelValues().Set(value)
	if state == pp.state {
		return
	}
	first := pp.state == 0
	pp.state = state
	log := logf.FromContext(ctx)
	switch {
	case state == presenceMissing:
		log.Error(err, "the policy parameter ConfigMap is missing: gpureservation-policy refuses every GPUReservation create until it is back; "+
			"run scripts/install.sh with the overlay again (the operator re-creates it by itself)", "configMap", key.String())
	case !first:
		log.Info("the policy parameter ConfigMap is back", "configMap", key.String())
	}
}
