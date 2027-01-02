//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// paramsDeleteLabel, "true" on the parameter ConfigMap, is the break-glass
// that lets whoever may change the parameters delete it (decision 67).
const paramsDeleteLabel = "opengpuaas.io/allow-delete"

// TestPolicyParamsGuard (decision 67, audit R-2): a cluster administrator
// cannot delete the parameter ConfigMap; once it carries the break-glass
// label the same delete is admitted, and refused again once the label is
// gone. Every delete is a dry run: the shared cluster never loses the
// ConfigMap, without which every reservation is refused (the gauge's 0 is
// TestPolicyParamsPresence's, in the envtest suite). The controller serves
// opengpuaas_policy_params_present 1. The label is removed in every case.
func TestPolicyParamsGuard(t *testing.T) {
	requireAssignmentAPI(t)
	key := client.ObjectKey{Namespace: policyNamespace, Name: policyParams}
	params := &corev1.ConfigMap{}
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Get(ctx, key, params); err != nil {
			t.Fatalf("read %s (install deploy/base first): %v", key, err)
		}
	}()
	dryDelete := func(ctx context.Context) error {
		return k8sClient.Delete(ctx, params.DeepCopy(), client.DryRunAll)
	}
	refused := func(what string) {
		t.Helper()
		poll(t, time.Minute, what, func(ctx context.Context) (bool, string) {
			err := dryDelete(ctx)
			return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "policy parameters cannot be deleted"), fmt.Sprint(err)
		})
	}
	label := func(value any) error {
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]any{paramsDeleteLabel: value}}})
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return k8sClient.Patch(ctx, params.DeepCopy(), client.RawPatch(types.MergePatchType, patch))
	}

	refused("a cluster administrator's delete of " + key.String() + " refused")
	// Registered before the label is set: removed in every case.
	t.Cleanup(func() {
		if err := label(nil); err != nil {
			t.Errorf("COULD NOT REMOVE the label %s from %s: %v; remove it with oc -n %s label configmap %s %s-",
				paramsDeleteLabel, key, err, key.Namespace, key.Name, paramsDeleteLabel)
		}
	})
	if err := label("true"); err != nil {
		t.Fatalf("set the break-glass label: %v", err)
	}
	poll(t, time.Minute, "the labelled ConfigMap's delete admitted (dry run)", func(ctx context.Context) (bool, string) {
		err := dryDelete(ctx)
		return err == nil, fmt.Sprint(err)
	})
	if err := label(nil); err != nil {
		t.Fatalf("remove the break-glass label: %v", err)
	}
	refused("the delete refused again once the label is gone")

	ns := newTestNamespace(t, "e2e-params-guard")
	reader := serviceAccountToken(t, ns, "metrics-reader")
	bindMetricsReader(t, ns, "metrics-reader")
	pool := serviceCA(t)
	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	poll(t, 2*time.Minute, "opengpuaas_policy_params_present 1", func(context.Context) (bool, string) {
		code, body := metricsGet(t, pool, ep.service, addr, reader)
		if code != http.StatusOK {
			return false, fmt.Sprintf("status %d", code)
		}
		parser := expfmt.NewTextParser(model.UTF8Validation)
		families, err := parser.TextToMetricFamilies(strings.NewReader(body))
		if err != nil {
			return false, "parse: " + err.Error()
		}
		f := families["opengpuaas_policy_params_present"]
		if f == nil || len(f.GetMetric()) != 1 {
			return false, "no series"
		}
		got := f.GetMetric()[0].GetGauge().GetValue()
		return got == 1, fmt.Sprint(got)
	})
}
