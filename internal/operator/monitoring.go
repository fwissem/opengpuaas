package operator

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// ReasonUserWorkloadMonitoringDisabled is the reason of MonitoringReady
// False in UserWorkload mode while user workload monitoring is not enabled:
// the objects are applied, nothing scrapes them.
const ReasonUserWorkloadMonitoringDisabled = "UserWorkloadMonitoringDisabled"

// The cluster monitoring configuration (enableUserWorkload).
const (
	clusterMonitoringNamespace = "openshift-monitoring"
	clusterMonitoringConfig    = "cluster-monitoring-config"
)

// switchMonitoring removes what the other monitoring mode leaves, which
// server-side apply does not (decision 84). UserWorkload: the platform label
// on the namespace, also when another manager set it (install.sh, an
// administrator), and the platform Prometheus' Role and binding. Platform:
// the scraper's token Secret and ServiceAccount, so no unused long-lived
// token stays behind. The names are the product's own, in its namespace.
func (r *Reconciler) switchMonitoring(ctx context.Context, s Settings) error {
	ns := s.Namespace
	if s.MonitoringMode != v1alpha1.MonitoringUserWorkload {
		for _, obj := range []client.Object{
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: MetricsScraperSecret}},
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: MetricsScraperSA}},
		} {
			if err := r.Kube.Delete(ctx, obj); err != nil {
				return fmt.Errorf("delete %T %s: %w", obj, obj.GetName(), err)
			}
		}
		return nil
	}
	var current corev1.Namespace
	if err := r.Kube.Get(ctx, client.ObjectKey{Name: ns}, &current); err != nil {
		return err
	}
	if _, ok := current.Labels[PlatformMonitoringLabel]; ok {
		patch := fmt.Appendf(nil, `{"metadata":{"labels":{%q:null}}}`, PlatformMonitoringLabel)
		if err := r.Kube.Patch(ctx, &current, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return fmt.Errorf("remove the label %s from the namespace %s: %w", PlatformMonitoringLabel, ns, err)
		}
	}
	for _, obj := range []client.Object{
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: PlatformPrometheusRole}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: PlatformPrometheusRole}},
	} {
		if err := r.Kube.Delete(ctx, obj); err != nil {
			return fmt.Errorf("delete %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

// userWorkloadDisabled returns why user workload monitoring is not enabled
// (enableUserWorkload: true in openshift-monitoring/cluster-monitoring-config),
// or "" when it is.
func (r *Reconciler) userWorkloadDisabled(ctx context.Context) string {
	where := clusterMonitoringNamespace + "/" + clusterMonitoringConfig
	var cm corev1.ConfigMap
	err := r.Kube.Get(ctx, client.ObjectKey{Namespace: clusterMonitoringNamespace, Name: clusterMonitoringConfig}, &cm)
	switch {
	case apierrors.IsNotFound(err):
		return "no ConfigMap " + where
	case err != nil:
		return "cannot read the ConfigMap " + where + ": " + string(apierrors.ReasonForError(err))
	}
	var cfg struct {
		EnableUserWorkload bool `json:"enableUserWorkload"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data["config.yaml"]), &cfg); err != nil {
		return "the key config.yaml of the ConfigMap " + where + " does not parse"
	}
	if !cfg.EnableUserWorkload {
		return "enableUserWorkload is not true in the ConfigMap " + where
	}
	return ""
}
