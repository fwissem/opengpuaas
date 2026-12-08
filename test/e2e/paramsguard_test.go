//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// paramsGuard is the policy, and its binding, that refuses the deletion of
// the parameter ConfigMap (decision 67).
const paramsGuard = "policy-params-protection"

// TestPolicyParamsGuard (decision 67, audit R-2): a cluster administrator
// cannot delete the parameter ConfigMap; after the break-glass (the binding
// of policy-params-protection deleted first) the ConfigMap can go, every
// reservation is then refused, and the controller serves
// opengpuaas_policy_params_present 0 until the ConfigMap is back, then 1.
// The ConfigMap and the binding are restored as they were, also when the
// scenario fails: the cluster refuses every reservation without them.
func TestPolicyParamsGuard(t *testing.T) {
	requireAssignmentAPI(t)
	key := client.ObjectKey{Namespace: policyNamespace, Name: policyParams}
	var saved corev1.ConfigMap
	var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Get(ctx, key, &saved); err != nil {
			t.Fatalf("read %s (install deploy/base first): %v", key, err)
		}
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: paramsGuard}, &binding); err != nil {
			t.Fatalf("read the binding %s (install deploy/base first): %v", paramsGuard, err)
		}
	}()
	deleteRefused := func(what string) {
		t.Helper()
		poll(t, time.Minute, what, func(ctx context.Context) (bool, string) {
			err := k8sClient.Delete(ctx, saved.DeepCopy(), client.DryRunAll)
			return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "policy parameters cannot be deleted"), fmt.Sprint(err)
		})
	}
	deleteRefused("a cluster administrator's delete of " + key.String() + " refused")

	// Registered before anything is removed: restored in every case.
	t.Cleanup(func() { restoreParamsGuard(t, &saved, &binding) })

	ns := newTestNamespace(t, "e2e-params-guard")
	joinTeam(t, ns)
	reader := serviceAccountToken(t, ns, "metrics-reader")
	bindMetricsReader(t, ns, "metrics-reader")
	pool := serviceCA(t)
	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	present := func(want float64) {
		t.Helper()
		poll(t, 2*time.Minute, fmt.Sprintf("opengpuaas_policy_params_present %g", want), func(context.Context) (bool, string) {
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
			return got == want, fmt.Sprint(got)
		})
	}
	present(1)

	// The break-glass: the binding first, then the ConfigMap.
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, binding.DeepCopy()); err != nil {
			t.Fatalf("delete the binding %s: %v", paramsGuard, err)
		}
	}()
	poll(t, time.Minute, "delete "+key.String()+" once its guard is unbound", func(ctx context.Context) (bool, string) {
		err := k8sClient.Delete(ctx, saved.DeepCopy())
		return err == nil || apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	poll(t, time.Minute, "a reservation refused without the parameters", func(ctx context.Context) (bool, string) {
		err := k8sClient.Create(ctx, newAssignment(ns, "e2e-params-guard"), client.DryRunAll)
		return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "gpureservation-policy"), fmt.Sprint(err)
	})
	present(0)

	restoreParamsGuard(t, &saved, &binding)
	present(1)
	deleteRefused("the delete refused again once the binding is back")
}

// restoreParamsGuard creates the parameter ConfigMap and the binding of
// paramsGuard again from the copies read before, unless they exist.
func restoreParamsGuard(t *testing.T, cm *corev1.ConfigMap, b *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	objs := []client.Object{
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: cm.Namespace, Name: cm.Name, Labels: cm.Labels, Annotations: cm.Annotations},
			Data:       cm.Data, BinaryData: cm.BinaryData,
		},
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: b.Name, Labels: b.Labels, Annotations: b.Annotations},
			Spec:       *b.Spec.DeepCopy(),
		},
	}
	for _, obj := range objs {
		deadline := time.Now().Add(2 * time.Minute)
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := k8sClient.Create(ctx, obj.DeepCopyObject().(client.Object))
			cancel()
			if err == nil || apierrors.IsAlreadyExists(err) {
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("COULD NOT RESTORE %T %s/%s: %v; every GPUReservation is refused until it is back: run scripts/install.sh with the overlay again", obj, obj.GetNamespace(), obj.GetName(), err)
				break
			}
			time.Sleep(2 * time.Second)
		}
	}
}
