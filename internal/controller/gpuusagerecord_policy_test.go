package controller

import (
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Envtest tests of gpuusagerecord-write-protection: the billing record is
// written only by the controller, in the application namespace, without an
// owner or a finalizer, and deleted by it only once ended; cluster
// administrators keep full control.

// Refusals of gpuusagerecord-write-protection.
const (
	usageRecordWriterDenial    = "GPU usage records are written only by the GPU portal controller and cluster administrators"
	usageRecordNamespaceDenial = "the GPU portal controller writes GPU usage records only in its own namespace"
	usageRecordMetadataDenial  = "the GPU portal controller may not set an owner reference or a finalizer on a GPU usage record"
	usageRecordDeleteDenial    = "the GPU portal controller deletes only a GPU usage record that has ended"
	usageRecordFinalDenial     = "an ended GPU usage record is final: its labels do not change"
)

// usageRecordsEditRole grants on GPUUsageRecords what OLM aggregates into
// edit (the kind's -edit role), and a write right the controller's Role
// does not give outside its namespace.
const usageRecordsEditRole = "envtest-gpuusagerecords-edit"

// recordIn is newUsageRecord in namespace ns.
func recordIn(ns, name string) *v1alpha1.GPUUsageRecord {
	r := newUsageRecord(name)
	r.Namespace = ns
	return r
}

// ended makes r an ended record: every interval closed, an end reason.
func ended(r *v1alpha1.GPUUsageRecord) *v1alpha1.GPUUsageRecord {
	last := &r.Spec.Intervals[len(r.Spec.Intervals)-1]
	last.End, last.CloseReason = recordAt(2*time.Hour), v1alpha1.UsageCloseReleased
	r.Spec.EndReason = v1alpha1.UsageEndDeleted
	return r
}

func TestPolicyGPUUsageRecordWrites(t *testing.T) {
	ctx := testCtx(t)
	dry := client.DryRunAll
	if err := adminClient.Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: usageRecordsEditRole},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{v1alpha1.GroupVersion.Group}, Resources: []string{"gpuusagerecords"}, Verbs: []string{"*"}}},
	}); err != nil {
		t.Fatalf("create role: %v", err)
	}
	t.Cleanup(func() {
		_ = adminClient.Delete(testCtx(t), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: usageRecordsEditRole}})
	})
	user := newNamespace(t, true)
	editor := rest.ImpersonationConfig{UserName: "rita", Groups: []string{"system:authenticated"}}
	for _, ns := range []string{user, "opengpuaas"} {
		bindClusterRole(t, ns, usageRecordsEditRole, userSubject(editor.UserName))
		waitForAccess(t, editor.UserName, ns, "create", v1alpha1.GroupVersion.Group, "gpuusagerecords")
	}
	// The controller holds a write right in the user namespace too, as a
	// stolen or widened role would: the policy alone keeps it out.
	bindClusterRole(t, user, usageRecordsEditRole, rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "opengpuaas-controller", Namespace: "opengpuaas"})
	waitForAccess(t, controllerSA, user, "create", v1alpha1.GroupVersion.Group, "gpuusagerecords")

	rita := clientAs(t, editor)
	controller := clientAs(t, controllerIdentity)

	// A namespace editor writes no record, in their namespace or the
	// application namespace.
	wantDeniedWith(t, "an editor creates a record in their namespace", rita.Create(ctx, recordIn(user, "rita-own"), dry), usageRecordWriterDenial)
	wantDeniedWith(t, "an editor creates a record in the application namespace",
		rita.Create(ctx, recordIn("opengpuaas", "rita-app"), dry), usageRecordWriterDenial)

	// The controller: in its namespace only, never with an owner or a
	// finalizer.
	wantAllowed(t, "the controller creates a record in its namespace", controller.Create(ctx, recordIn("opengpuaas", "ctl-ok"), dry))
	wantDeniedWith(t, "the controller creates a record in another namespace",
		controller.Create(ctx, recordIn(user, "ctl-elsewhere"), dry), usageRecordNamespaceDenial)
	owned := recordIn("opengpuaas", "ctl-owned")
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: "opengpuaas.io/v1alpha1", Kind: "GPUReservation", Name: "r1", UID: "1234"}}
	wantDeniedWith(t, "the controller creates a record with an owner", controller.Create(ctx, owned, dry), usageRecordMetadataDenial)
	held := recordIn("opengpuaas", "ctl-held")
	held.Finalizers = []string{"example.com/hold"}
	wantDeniedWith(t, "the controller creates a record with a finalizer", controller.Create(ctx, held, dry), usageRecordMetadataDenial)

	// Stored records: one open, one ended.
	open := recordIn("opengpuaas", "rec-open")
	createRecord(t, ctx, open)
	done := ended(recordIn("opengpuaas", "rec-ended"))
	createRecord(t, ctx, done)
	elsewhere := ended(recordIn(user, "rec-elsewhere"))
	createRecord(t, ctx, elsewhere)

	var stored v1alpha1.GPUUsageRecord
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(open), &stored); err != nil {
		t.Fatal(err)
	}
	stored.OwnerReferences = owned.OwnerReferences
	wantDeniedWith(t, "the controller adds an owner to a record", controller.Update(ctx, stored.DeepCopy(), dry), usageRecordMetadataDenial)
	wantDeniedWith(t, "an editor updates a record", rita.Update(ctx, stored.DeepCopy(), dry), usageRecordWriterDenial)

	wantDeniedWith(t, "the controller deletes a record with an open interval", controller.Delete(ctx, open.DeepCopy(), dry), usageRecordDeleteDenial)
	wantAllowed(t, "the controller deletes an ended record", controller.Delete(ctx, done.DeepCopy(), dry))
	wantDeniedWith(t, "the controller deletes a record in another namespace", controller.Delete(ctx, elsewhere.DeepCopy(), dry), usageRecordNamespaceDenial)
	wantDeniedWith(t, "an editor deletes a record", rita.Delete(ctx, done.DeepCopy(), dry), usageRecordWriterDenial)
	wantDeniedWith(t, "an editor deletes a record in their namespace", rita.Delete(ctx, elsewhere.DeepCopy(), dry), usageRecordWriterDenial)

	// An ended record is final for every writer, cluster administrators
	// included: no interval is added (the CRD), no label changes (the fence).
	var final v1alpha1.GPUUsageRecord
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(done), &final); err != nil {
		t.Fatal(err)
	}
	appended := final.DeepCopy()
	appended.Spec.Intervals = append(appended.Spec.Intervals, usageInterval(3*time.Hour, hours(4)))
	if err := adminClient.Update(ctx, appended, dry); err == nil || !strings.Contains(err.Error(), "an ended record is final") {
		t.Errorf("a cluster administrator appends an interval to an ended record: %v, want refused", err)
	}
	relabelled := final.DeepCopy()
	relabelled.Labels = map[string]string{"billing.opengpuaas.io/end-month": "2020-01"}
	wantDeniedWith(t, "a cluster administrator relabels an ended record", adminClient.Update(ctx, relabelled, dry), usageRecordFinalDenial)

	// The namespace controller and the garbage collector pass, as for the
	// other fences: a namespace deleted by hand does not hang on its records.
	for _, user := range []string{"system:serviceaccount:kube-system:namespace-controller",
		"system:serviceaccount:kube-system:generic-garbage-collector"} {
		// RBAC as the role of each grants delete; no escalate, unlike system:masters.
		bindClusterRole(t, "opengpuaas", usageRecordsEditRole, userSubject(user))
		waitForAccess(t, user, "opengpuaas", "delete", v1alpha1.GroupVersion.Group, "gpuusagerecords")
		kube := clientAs(t, rest.ImpersonationConfig{UserName: user, Groups: []string{"system:authenticated"}})
		wantAllowed(t, user+" deletes an open record", kube.Delete(ctx, open.DeepCopy(), dry))
	}

	// A cluster administrator may delete any record, an open one included.
	wantAllowed(t, "a cluster administrator deletes an open record", adminClient.Delete(ctx, open.DeepCopy()))
}
