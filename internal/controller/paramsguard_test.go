package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/teams"
)

// unavailableReader fails every read with an error that is not NotFound.
type unavailableReader struct{}

func (unavailableReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return apierrors.NewServiceUnavailable("injected failure")
}

func (unavailableReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("unexpected list")
}

// TestPolicyParamsPresence (decision 67, audit R-2): the gauge
// opengpuaas_policy_params_present has no series before the first read
// (a replica that is not the leader never reads, so max() over the replicas
// is the leader's), is 0 while the parameter ConfigMap is missing and 1
// while it is there; a read that fails for another reason changes nothing.
func TestPolicyParamsPresence(t *testing.T) {
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: metricPolicyParamsPresent, Help: "test"}, nil)
	reg := prometheus.NewRegistry()
	reg.MustRegister(gauge)
	value := func() (float64, bool) {
		t.Helper()
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range families {
			if f.GetName() == metricPolicyParamsPresent && len(f.GetMetric()) == 1 {
				return f.GetMetric()[0].GetGauge().GetValue(), true
			}
		}
		return 0, false
	}
	want := func(what string, v float64) {
		t.Helper()
		if got, ok := value(); !ok || got != v {
			t.Errorf("%s: %s = %v (served %v), want %v", what, metricPolicyParamsPresent, got, ok, v)
		}
	}

	r := &paramsReader{}
	p := NewTeamPublisher(nil, nil, policyParamsKey)
	p.reader = r
	p.presence.gauge = gauge
	ctx := testCtx(t)
	if _, ok := value(); ok {
		t.Fatal("a series before the first read")
	}
	p.readSettings(ctx)
	want("missing at the first read", 0)
	r.data = map[string]string{teams.ParamTeamLabel: testTeamKey}
	p.readSettings(ctx)
	want("present", 1)
	p.reader = unavailableReader{}
	p.readSettings(ctx)
	want("a failed read", 1)
	r.data = nil
	p.reader = r
	p.readSettings(ctx)
	want("deleted", 0)
}
