package operator

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

// SecretRestrictionPolicy narrows the operator's create on Secrets, which
// RBAC cannot narrow by name (decision 84, review of #231).
const SecretRestrictionPolicy = "operator-restrictions-secrets"

// SecretRestriction returns the policy and binding that admit, from the
// operator's user alone, the creation or update of one Secret: the
// scraper's token Secret, of type kubernetes.io/service-account-token, for
// the scraper's ServiceAccount, in a namespace a cluster administrator marked
// for the application. The operator writes no other Secret (it only reads
// the OAuth client Secret). The match condition keeps every other user's
// Secret out of the policy, so it never fails for anyone else. Like the write
// protection, it is applied on every reconcile and kept by uninstall. It
// guards against operator defects, not against a stolen operator token:
// admission policies do not apply to writes of admission policies, so such a
// token could patch this one away (and it already creates pods cluster-wide).
func SecretRestriction(id Identity) []*unstructured.Unstructured {
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata":   map[string]any{"name": SecretRestrictionPolicy, "labels": managedLabels("operator")},
		"spec": map[string]any{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]any{
				"resourceRules": []any{map[string]any{
					"apiGroups":   []any{""},
					"apiVersions": []any{"v1"},
					"operations":  []any{"CREATE", "UPDATE"},
					"resources":   []any{"secrets"},
				}},
			},
			"matchConditions": []any{map[string]any{
				"name":       "is-the-operator",
				"expression": "request.userInfo.username == " + celString(id.User),
			}},
			"validations": []any{map[string]any{
				"expression": "has(object.metadata.name) && object.metadata.name == " + celString(MetricsScraperSecret) +
					" && has(object.type) && object.type == " + celString(string(corev1.SecretTypeServiceAccountToken)) +
					" && has(object.metadata.annotations) && " + celString(corev1.ServiceAccountNameKey) + " in object.metadata.annotations" +
					" && object.metadata.annotations[" + celString(corev1.ServiceAccountNameKey) + "] == " + celString(MetricsScraperSA) +
					" && has(namespaceObject.metadata.labels) && " + celString(ApplicationNamespaceLabel) + " in namespaceObject.metadata.labels" +
					" && namespaceObject.metadata.labels[" + celString(ApplicationNamespaceLabel) + "] == 'true'",
				"message": "the GPU portal operator may create only the Secret " + MetricsScraperSecret +
					" (type kubernetes.io/service-account-token, ServiceAccount " + MetricsScraperSA + ") in the application namespace",
				"reason": "Forbidden",
			}},
		},
	}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicyBinding",
		"metadata":   map[string]any{"name": SecretRestrictionPolicy, "labels": managedLabels("operator")},
		"spec":       map[string]any{"policyName": SecretRestrictionPolicy, "validationActions": []any{"Deny"}},
	}}
	return []*unstructured.Unstructured{policy, binding}
}

// switchMonitoring removes what the other monitoring mode leaves, which
// server-side apply does not (decision 84). UserWorkload: the platform label
// on the namespace, also when another manager set it (install.sh, an
// administrator), and the platform Prometheus' Role and binding. Platform:
// the scraper's token Secret and ServiceAccount, so no unused long-lived
// token stays behind. The names are the product's own, in its namespace.
func (r *Reconciler) switchMonitoring(ctx context.Context, s Settings) error {
	ns := s.Namespace
	if s.MonitoringMode != v1alpha1.MonitoringUserWorkload {
		// Only after a switch: the ServiceAccount is created with the Secret.
		err := r.Kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: MetricsScraperSA}, &corev1.ServiceAccount{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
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
