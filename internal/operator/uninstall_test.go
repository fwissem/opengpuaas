package operator

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// fakeKube records deletes and serves the reads uninstall makes. objects
// holds "Kind/name" of the live objects and whether each carries the
// operator's label.
type fakeKube struct {
	assignments int
	// countErr fails the list of the reservations after this many of them, or
	// gives no answer (errHangs).
	countErr   error
	countErrAt int
	// records is the number of GPUUsageRecords, recordsListedIn the
	// namespace they were listed in.
	records         int
	recordsListedIn string
	// recordsErr fails the count of the records.
	recordsErr error
	objects    map[string]bool
	// keepNamespace makes the namespace outlive its delete (terminating).
	keepNamespace bool
	// terminating holds the namespaces deleted but kept.
	terminating   map[string]bool
	adminsRoleRef string
	deleted       []string
	// applyErr fails Apply of the kinds it names.
	applyErr map[string]error
	applied  []string
	// order holds every apply (+) and delete (-) in the order made.
	order []string
	// marker is the install marker the namespaces carry; "" stands for
	// testCRUID, the UID of deletingCR.
	marker string
	// webhookCalls are the namespaces of the services that the webhook
	// configuration calls, one for each of its webhooks.
	webhookCalls []string
}

const testCRUID = "cr-uid"

func (f *fakeKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	managed := map[string]string{ManagedByLabel: ManagedByValue}
	switch o := obj.(type) {
	case *corev1.Namespace:
		if labelled, ok := f.objects["Namespace/"+key.Name]; ok {
			o.Name = key.Name
			if labelled {
				o.Labels = managed
			}
			marker := f.marker
			if marker == "" {
				marker = testCRUID
			}
			o.Annotations = map[string]string{InstallMarkerAnnotation: marker}
			if f.terminating[key.Name] {
				now := metav1.Now()
				o.DeletionTimestamp = &now
			}
			return nil
		}
	case *rbacv1.ClusterRoleBinding:
		if f.adminsRoleRef != "" && key.Name == AdminsBinding {
			o.Name = key.Name
			o.RoleRef = rbacv1.RoleRef{Kind: "ClusterRole", Name: f.adminsRoleRef}
			return nil
		}
	case *unstructured.Unstructured:
		if o.GetKind() == "OpenGPUaaS" {
			// What setFinalizer reads: the OpenGPUaaS of deletingCR.
			o.SetName(key.Name)
			o.SetUID(testCRUID)
			o.SetFinalizers([]string{Finalizer})
			return nil
		}
		if labelled, ok := f.objects[o.GetKind()+"/"+key.Name]; ok {
			o.SetName(key.Name)
			o.SetUID(types.UID("uid-" + key.Name))
			o.SetResourceVersion("1")
			if labelled {
				o.SetLabels(managed)
			}
			if o.GetKind() == "MutatingWebhookConfiguration" {
				var hooks []any
				for _, ns := range f.webhookCalls {
					hooks = append(hooks, map[string]any{"clientConfig": map[string]any{"service": map[string]any{"name": "s", "namespace": ns}}})
				}
				o.Object["webhooks"] = hooks
			}
			return nil
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}

// errHangs stands for no answer at all.
var errHangs = errors.New("hangs")

// noAnswer is how the client tells why a request had no answer: with its
// address, and so with the token of the page.
func noAnswer(why error) error {
	return &url.Error{Op: "Get", URL: "https://api.example/gpureservations?continue=page-token&limit=5", Err: why}
}

// showsRequest tells whether a text shows a part of that address.
func showsRequest(text string) bool {
	return strings.Contains(text, "api.example") || strings.Contains(text, "page-token")
}

// onePage gives the place of a page in a list of this many objects that users
// make, which nobody may ask for in one answer, and the token for the next.
func onePage(all int, opts []client.ListOption) (from, to int, next string, err error) {
	var o client.ListOptions
	o.ApplyOptions(opts)
	if o.Limit <= 0 || o.Limit > claimPage {
		return 0, 0, "", fmt.Errorf("a whole list with the limit %d", o.Limit)
	}
	if o.Continue != "" {
		if _, err := fmt.Sscan(o.Continue, &from); err != nil {
			return 0, 0, "", err
		}
	}
	if to = min(all, from+int(o.Limit)); to < all {
		next = fmt.Sprint(to)
	}
	return from, to, next, nil
}

func (f *fakeKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if l, ok := list.(*metav1.PartialObjectMetadataList); ok {
		n := 0
		if l.GetObjectKind().GroupVersionKind().Kind == "GPUReservationList" {
			from, to, next, err := onePage(f.assignments, opts)
			if err != nil {
				return err
			}
			if f.countErr != nil && from >= f.countErrAt {
				if errors.Is(f.countErr, errHangs) {
					<-ctx.Done()
					return noAnswer(ctx.Err())
				}
				return f.countErr
			}
			n = to - from
			l.SetContinue(next)
		}
		if l.GetObjectKind().GroupVersionKind().Kind == "GPUUsageRecordList" {
			var lo client.ListOptions
			lo.ApplyOptions(opts)
			f.recordsListedIn = lo.Namespace
			if f.recordsErr != nil {
				return f.recordsErr
			}
			n = f.records
		}
		l.Items = make([]metav1.PartialObjectMetadata, n)
	}
	return nil
}

func (f *fakeKube) Apply(_ context.Context, u *unstructured.Unstructured) error {
	if err := f.applyErr[u.GetKind()]; err != nil {
		return err
	}
	f.applied = append(f.applied, u.GetKind()+"/"+u.GetName())
	f.order = append(f.order, "+"+u.GetKind()+"/"+u.GetName())
	return nil
}

func (f *fakeKube) Create(context.Context, client.Object) error { return nil }

func (f *fakeKube) TryCreate(context.Context, client.Object) error { return nil }

func (f *fakeKube) Patch(context.Context, client.Object, client.Patch) error { return nil }

func (f *fakeKube) Delete(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	switch obj.(type) {
	case *corev1.Namespace:
		kind = "Namespace"
		if !f.keepNamespace {
			delete(f.objects, "Namespace/"+obj.GetName())
		} else {
			if f.terminating == nil {
				f.terminating = map[string]bool{}
			}
			f.terminating[obj.GetName()] = true
		}
	case *rbacv1.ClusterRoleBinding:
		kind = "ClusterRoleBinding"
		f.adminsRoleRef = ""
	default:
		var do client.DeleteOptions
		do.ApplyOptions(opts)
		if do.Preconditions == nil || do.Preconditions.UID == nil || *do.Preconditions.UID != obj.GetUID() {
			return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), nil)
		}
		delete(f.objects, kind+"/"+obj.GetName())
	}
	f.deleted = append(f.deleted, kind+"/"+obj.GetName())
	f.order = append(f.order, "-"+kind+"/"+obj.GetName())
	return nil
}

// installed returns the live objects of a full install in namespace ns,
// every one labelled.
func installed(ns string) map[string]bool {
	spec := baseSpec()
	spec.Namespace = ns
	r, _ := Render(FromSpec(spec, Images{}))
	objs := map[string]bool{}
	for _, p := range InstallOrder {
		for _, u := range r[p] {
			objs[u.GetKind()+"/"+u.GetName()] = true
		}
	}
	return objs
}

// crClient stands in for the manager's client: uninstall only updates the
// OpenGPUaaS to remove its finalizer.
type crClient struct {
	client.Client
	updates int
}

func (c *crClient) Update(context.Context, client.Object, ...client.UpdateOption) error {
	c.updates++
	return nil
}

func deletingCR() *v1alpha1.OpenGPUaaS {
	now := metav1.Now()
	return &v1alpha1.OpenGPUaaS{
		ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, UID: testCRUID, DeletionTimestamp: &now, Finalizers: []string{Finalizer}},
		Spec:       v1alpha1.OpenGPUaaSSpec{Pools: []string{"gpu-a.example.com"}},
		Status:     v1alpha1.OpenGPUaaSStatus{Namespace: "gpu-apps"},
	}
}

func TestUninstallRefusedWhileAssignmentsExist(t *testing.T) {
	kube := &fakeKube{assignments: 3, objects: installed("gpu-apps")}
	c := &crClient{}
	r := &Reconciler{Client: c, Kube: kube}
	cr := deletingCR()
	res, err := r.uninstall(context.Background(), cr)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("uninstall = %v, %v; want a requeue", res, err)
	}
	if len(kube.deleted) > 0 || c.updates > 0 {
		t.Fatalf("deleted %v and updated %d times while assignments exist", kube.deleted, c.updates)
	}
	cond := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting)
	if cond == nil || cond.Reason != ReasonAssignmentsExist || !strings.Contains(cond.Message, "3 GPUReservation") || cr.Status.RemainingAssignments != 3 {
		t.Fatalf("condition %+v, remaining %d", cond, cr.Status.RemainingAssignments)
	}
}

// TestUninstallRefusedWhileRecordsExist: the billing records of the
// application namespace would go with it (N5): uninstall refuses while any
// exists, says how to export them, and proceeds once the OpenGPUaaS carries
// the discard annotation.
func TestUninstallRefusedWhileRecordsExist(t *testing.T) {
	kube := &fakeKube{records: 2, objects: installed("gpu-apps")}
	c := &crClient{}
	r := &Reconciler{Client: c, Kube: kube}
	cr := deletingCR()
	res, err := r.uninstall(context.Background(), cr)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("uninstall = %v, %v; want a requeue", res, err)
	}
	if len(kube.deleted) > 0 || c.updates > 0 {
		t.Fatalf("deleted %v and updated %d times while billing records exist", kube.deleted, c.updates)
	}
	if kube.recordsListedIn != "gpu-apps" {
		t.Errorf("records listed in %q, want the application namespace", kube.recordsListedIn)
	}
	cond := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting)
	if cond == nil || cond.Reason != ReasonBillingRecordsExist || !strings.Contains(cond.Message, "2 GPUUsageRecord") ||
		!strings.Contains(cond.Message, "oc get gpuusagerecords.opengpuaas.io -n gpu-apps -o yaml") ||
		!strings.Contains(cond.Message, DiscardBillingRecordsAnnotation) {
		t.Fatalf("condition %+v", cond)
	}

	cr = deletingCR()
	cr.Annotations = map[string]string{DiscardBillingRecordsAnnotation: "true"}
	if _, err := r.uninstall(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	if len(kube.deleted) == 0 {
		t.Error("nothing removed although the records are to be discarded")
	}
}

// TestUninstallRecordCountFails: a count of the billing records that fails
// refuses the pass even with the discard annotation set, without an error
// (logged once), and the next reconcile counts again.
func TestUninstallRecordCountFails(t *testing.T) {
	kube := &fakeKube{records: 2, recordsErr: apierrors.NewServiceUnavailable("etcd"), objects: installed("gpu-apps")}
	r := &Reconciler{Client: &crClient{}, Kube: kube}
	cr := deletingCR()
	cr.Annotations = map[string]string{DiscardBillingRecordsAnnotation: "true"}
	res, err := r.uninstall(context.Background(), cr)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("uninstall = %v, %v; want a requeue without an error", res, err)
	}
	if len(kube.deleted) > 0 {
		t.Fatalf("deleted %v although the records could not be counted", kube.deleted)
	}
	if cond := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting); cond == nil || cond.Reason != "CountFailed" {
		t.Fatalf("condition %+v, want CountFailed", cond)
	}

	kube.recordsErr = nil
	if _, err := r.uninstall(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	if len(kube.deleted) == 0 {
		t.Error("nothing removed once the records were counted and the discard is set")
	}
}

// TestUninstallScriptExportCommand: scripts/uninstall.sh prints the
// operator's export command, so both uninstall paths give the same one.
func TestUninstallScriptExportCommand(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "scripts", "uninstall.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if want := BillingExportCommand("$ns"); !strings.Contains(string(data), want) {
		t.Errorf("scripts/uninstall.sh does not print the export command %q", want)
	}
}

// TestUninstallIgnoresForgedStatus: a status that claims removal has
// started does not skip the count.
func TestUninstallIgnoresForgedStatus(t *testing.T) {
	kube := &fakeKube{assignments: 1, objects: installed("gpu-apps")}
	c := &crClient{}
	r := &Reconciler{Client: c, Kube: kube}
	cr := deletingCR()
	setCondition(cr, ConditionDeleting, false, ReasonRemovingCluster, "forged")
	if _, err := r.uninstall(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	if len(kube.deleted) > 0 || c.updates > 0 {
		t.Fatalf("a forged status skipped the assignment count: deleted %v", kube.deleted)
	}
}

func TestUninstallOrder(t *testing.T) {
	kube := &fakeKube{objects: installed("gpu-apps"), keepNamespace: true, adminsRoleRef: AdminRole}
	c := &crClient{}
	r := &Reconciler{Client: c, Kube: kube}
	cr := deletingCR()
	ctx := context.Background()

	// First pass: bindings, then the namespace, which is still terminating.
	res, err := r.uninstall(ctx, cr)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("first pass = %v, %v; want a requeue while the namespace terminates", res, err)
	}
	if cond := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting); cond == nil || cond.Reason != ReasonNamespaceTerminating {
		t.Fatalf("condition %+v", cond)
	}
	for _, d := range kube.deleted {
		if strings.HasPrefix(d, "ValidatingAdmissionPolicy/") || strings.HasPrefix(d, "ClusterRole/") || strings.HasPrefix(d, "OAuthClient/") {
			t.Fatalf("%s deleted before the namespace is gone", d)
		}
	}

	// A GPUReservation created meanwhile does not stop a removal under way:
	// the namespace deletion has started.
	kube.assignments = 1
	deletedSoFar := len(kube.deleted)
	if res, err := r.uninstall(ctx, cr); err != nil || res.RequeueAfter == 0 {
		t.Fatalf("pass while the namespace terminates = %v, %v", res, err)
	}
	if cond := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting); cond == nil || cond.Reason != ReasonNamespaceTerminating {
		t.Fatalf("condition %+v while the namespace terminates", cond)
	}
	if len(kube.deleted) != deletedSoFar {
		t.Fatalf("deleted %v again while the namespace terminates", kube.deleted[deletedSoFar:])
	}
	kube.keepNamespace = false
	delete(kube.objects, "Namespace/gpu-apps")
	if _, err := r.uninstall(ctx, cr); !errors.Is(err, errFinalizerRemoved) {
		t.Fatalf("second pass = %v, want the finalizer removed", err)
	}
	if c.updates != 1 || slices.Contains(cr.Finalizers, Finalizer) {
		t.Fatalf("finalizer not removed: %d updates, %v", c.updates, cr.Finalizers)
	}

	step := func(entry string) int {
		kind, _, _ := strings.Cut(entry, "/")
		for i, kinds := range UninstallSteps {
			if slices.Contains(kinds, kind) {
				return i
			}
		}
		t.Fatalf("deleted a %s, which no step removes", kind)
		return -1
	}
	last := 0
	for _, d := range kube.deleted {
		s := step(d)
		if s < last {
			t.Errorf("%s deleted after a later step (order %v)", d, kube.deleted)
		}
		last = max(last, s)
	}
	r2, _ := Render(FromSpec(baseSpec(), Images{}))
	for _, kind := range []string{"ValidatingAdmissionPolicyBinding", "ClusterRoleBinding", "ValidatingAdmissionPolicy", "OAuthClient", "ClusterRole"} {
		for _, n := range r2.Names(kind) {
			if !slices.Contains(kube.deleted, kind+"/"+n) {
				t.Errorf("%s %s not deleted", kind, n)
			}
		}
	}
	for _, want := range []string{"ClusterRoleBinding/" + AdminsBinding, "Namespace/gpu-apps"} {
		if !slices.Contains(kube.deleted, want) {
			t.Errorf("%s not deleted (deleted %v)", want, kube.deleted)
		}
	}
	for _, d := range kube.deleted {
		if strings.HasPrefix(d, "CustomResourceDefinition/") || strings.Contains(d, WriteProtectionPolicy) {
			t.Errorf("%s deleted: OLM owns the CRDs and the write protection stays", d)
		}
	}
}

// TestUninstallCountsWithoutBindings: the GPUReservations are counted on
// every pass until the namespace deletion has started, even when the
// bindings are already gone (an earlier pass, or someone else, removed
// them).
func TestUninstallCountsWithoutBindings(t *testing.T) {
	objs := installed("gpu-apps")
	for k := range objs {
		if strings.HasPrefix(k, "ValidatingAdmissionPolicyBinding/") || strings.HasPrefix(k, "ClusterRoleBinding/") {
			delete(objs, k)
		}
	}
	kube := &fakeKube{assignments: 2, objects: objs}
	c := &crClient{}
	r := &Reconciler{Client: c, Kube: kube}
	cr := deletingCR()
	res, err := r.uninstall(context.Background(), cr)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("uninstall = %v, %v; want a requeue", res, err)
	}
	if len(kube.deleted) > 0 || c.updates > 0 || cr.Status.RemainingAssignments != 2 {
		t.Fatalf("deleted %v, %d updates, remaining %d: the count was skipped without bindings", kube.deleted, c.updates, cr.Status.RemainingAssignments)
	}
	// A namespace left in place (not the operator's) never starts its
	// deletion: the count holds on every pass.
	objs["Namespace/gpu-apps"] = false
	if _, err := r.uninstall(context.Background(), cr); err != nil || len(kube.deleted) > 0 {
		t.Fatalf("uninstall with a foreign namespace = %v; deleted %v", err, kube.deleted)
	}
}

// TestUninstallCountsInPages: all pages are counted, and an uninstall never goes
// on with a count that is not known: neither with a part of it, nor with the
// reservations of a page called none because a later page was not found.
func TestUninstallCountsInPages(t *testing.T) {
	uninstall := func(kube *fakeKube) (*v1alpha1.OpenGPUaaS, metav1.Condition, error) {
		cr := deletingCR()
		c := &crClient{}
		_, err := (&Reconciler{Client: c, Kube: kube}).uninstall(t.Context(), cr)
		if len(kube.deleted) > 0 || c.updates > 0 {
			t.Fatalf("deleted %v and updated %d times", kube.deleted, c.updates)
		}
		cond := meta.FindStatusCondition(cr.Status.Conditions, ConditionDeleting)
		if cond == nil {
			t.Fatalf("no condition, %v", err)
		}
		return cr, *cond, err
	}
	const all = 2*claimPage + 2
	if cr, c, err := uninstall(&fakeKube{assignments: all, objects: installed("gpu-apps")}); err != nil || cr.Status.RemainingAssignments != all || c.Reason != ReasonAssignmentsExist {
		t.Errorf("remaining %d of %d, %+v, %v", cr.Status.RemainingAssignments, all, c, err)
	}
	notFound := apierrors.NewNotFound(schema.GroupResource{Resource: "gpureservations"}, "")
	for name, tc := range map[string]struct {
		failure error
		at      int
	}{
		"the second page fails":        {errors.New("not now"), claimPage},
		"the token expired":            {apierrors.NewResourceExpired("the continue token is too old"), claimPage},
		"the second page is not found": {notFound, claimPage},
		"the first page fails":         {errors.New("not now"), 0},
	} {
		cr, c, err := uninstall(&fakeKube{assignments: all, objects: installed("gpu-apps"), countErr: tc.failure, countErrAt: tc.at})
		if !errors.Is(err, tc.failure) || c.Reason != "CountFailed" || cr.Status.RemainingAssignments != 0 || strings.Contains(c.Message, "limit of time") {
			t.Errorf("%s: %+v, remaining %d, %v", name, c, cr.Status.RemainingAssignments, err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		_, c, err := uninstall(&fakeKube{assignments: all, objects: installed("gpu-apps"), countErr: errHangs, countErrAt: claimPage})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(began) != usesLimit || c.Reason != "CountFailed" || !strings.Contains(c.Message, "within its limit of time") || showsRequest(c.Message) {
			t.Errorf("no answer: %+v after %s, %v", c, time.Since(began), err)
		}
	})
	// Without the kind there are none.
	if n, err := (&Reconciler{Kube: &fakeKube{assignments: all, countErr: notFound}}).countAssignments(t.Context()); n != 0 || err != nil {
		t.Errorf("the kind is not served: %d, %v", n, err)
	}
}

// TestUninstallDeletesOnlyManaged: objects without the operator's label,
// the namespace included, are left in place.
func TestUninstallDeletesOnlyManaged(t *testing.T) {
	objs := installed("gpu-apps")
	for _, k := range []string{"Namespace/gpu-apps", "ClusterRoleBinding/opengpuaas-controller", "ClusterRole/opengpuaas-admin", "ValidatingAdmissionPolicy/gpureservation-policy"} {
		objs[k] = false
	}
	kube := &fakeKube{objects: objs}
	r := &Reconciler{Client: &crClient{}, Kube: kube}
	if _, err := r.uninstall(context.Background(), deletingCR()); !errors.Is(err, errFinalizerRemoved) {
		t.Fatal(err)
	}
	for _, k := range []string{"Namespace/gpu-apps", "ClusterRoleBinding/opengpuaas-controller", "ClusterRole/opengpuaas-admin", "ValidatingAdmissionPolicy/gpureservation-policy"} {
		if slices.Contains(kube.deleted, k) {
			t.Errorf("%s deleted without the operator's label", k)
		}
	}
	if !slices.Contains(kube.deleted, "ClusterRoleBinding/opengpuaas-portal") {
		t.Errorf("labelled ClusterRoleBinding not deleted: %v", kube.deleted)
	}
}

// TestUninstallWithoutStatusNamespace: without status.namespace nothing was
// installed by this resource and nothing is deleted, not even the
// namespace the spec names.
func TestUninstallWithoutStatusNamespace(t *testing.T) {
	kube := &fakeKube{objects: installed(DefaultNamespace), assignments: 2}
	c := &crClient{}
	r := &Reconciler{Client: c, Kube: kube}
	cr := deletingCR()
	cr.Status.Namespace = ""
	if _, err := r.uninstall(context.Background(), cr); !errors.Is(err, errFinalizerRemoved) {
		t.Fatal(err)
	}
	if len(kube.deleted) > 0 || c.updates != 1 {
		t.Fatalf("deleted %v, %d updates", kube.deleted, c.updates)
	}
}

func TestUninstallKeepsForeignAdminsBinding(t *testing.T) {
	kube := &fakeKube{adminsRoleRef: "cluster-admin", objects: map[string]bool{}}
	r := &Reconciler{Client: &crClient{}, Kube: kube}
	if _, err := r.uninstall(context.Background(), deletingCR()); !errors.Is(err, errFinalizerRemoved) {
		t.Fatal(err)
	}
	if slices.Contains(kube.deleted, "ClusterRoleBinding/"+AdminsBinding) {
		t.Error("deleted a opengpuaas-admins binding that does not bind opengpuaas-admin")
	}
}

// TestUninstallKeepsNamespaceOfAnotherMarker: a namespace with the
// operator's label but the install marker of another OpenGPUaaS is left in
// place; the cluster-scoped objects are removed.
func TestUninstallKeepsNamespaceOfAnotherMarker(t *testing.T) {
	kube := &fakeKube{objects: installed("gpu-apps"), marker: "another-uid"}
	r := &Reconciler{Client: &crClient{}, Kube: kube}
	if _, err := r.uninstall(context.Background(), deletingCR()); !errors.Is(err, errFinalizerRemoved) {
		t.Fatal(err)
	}
	if slices.Contains(kube.deleted, "Namespace/gpu-apps") {
		t.Errorf("the namespace of another OpenGPUaaS was deleted: %v", kube.deleted)
	}
	if !slices.Contains(kube.deleted, "ClusterRole/opengpuaas-admin") {
		t.Errorf("cluster-scoped objects not removed: %v", kube.deleted)
	}
}

// TestPruneObsoletePolicy: 0.1's portal-namespace-protection and
// portal-quota-protection, each with its binding, are deleted (binding first)
// when they carry the operator's label, and never when they do not.
func TestPruneObsoletePolicy(t *testing.T) {
	for name, labelled := range map[string]bool{"managed": true, "foreign": false} {
		t.Run(name, func(t *testing.T) {
			kube := &fakeKube{objects: map[string]bool{"ValidatingAdmissionPolicy/gpureservation-policy": true}}
			for _, p := range obsoletePolicies {
				kube.objects["ValidatingAdmissionPolicy/"+p] = labelled
				kube.objects["ValidatingAdmissionPolicyBinding/"+p] = labelled
			}
			r := &Reconciler{Kube: kube}
			for range 2 { // idempotent: the second run finds nothing
				if err := r.pruneObsoletePolicies(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			want := []string(nil)
			if labelled {
				want = obsoleteDeletions("")
			}
			if !slices.Equal(kube.deleted, want) {
				t.Errorf("deleted %v, want %v", kube.deleted, want)
			}
		})
	}
}

func obsoleteLive() map[string]bool {
	live := map[string]bool{}
	for _, p := range obsoletePolicies {
		live["ValidatingAdmissionPolicy/"+p] = true
		live["ValidatingAdmissionPolicyBinding/"+p] = true
	}
	return live
}

// obsoleteDeletions are the deletions of the obsolete policies, each binding
// before its policy, as the objects' keys in prefix's style ("" none, "-" the
// order log's).
func obsoleteDeletions(prefix string) []string {
	var out []string
	for _, p := range obsoletePolicies {
		out = append(out, prefix+"ValidatingAdmissionPolicyBinding/"+p, prefix+"ValidatingAdmissionPolicy/"+p)
	}
	return out
}

func roleObj() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"})
	u.SetName("opengpuaas-portal")
	return u
}

// TestObsoletePolicyGoesAfterTheRoles: the portal's ClusterRole, without
// the right the fence guarded, is applied before the fence goes; when the
// roles fail to apply, the fence stays.
func TestObsoletePolicyGoesAfterTheRoles(t *testing.T) {
	kube := &fakeKube{objects: obsoleteLive()}
	r := &Reconciler{Kube: kube}
	if err := r.applyRBAC(context.Background(), &v1alpha1.OpenGPUaaS{}, []*unstructured.Unstructured{roleObj()}); err != nil {
		t.Fatal(err)
	}
	want := append([]string{"+ClusterRole/opengpuaas-portal"}, obsoleteDeletions("-")...)
	if !slices.Equal(kube.order, want) {
		t.Errorf("order %v, want %v", kube.order, want)
	}

	kube = &fakeKube{objects: obsoleteLive(), applyErr: map[string]error{"ClusterRole": errors.New("refused")}}
	r = &Reconciler{Kube: kube}
	if err := r.applyRBAC(context.Background(), &v1alpha1.OpenGPUaaS{}, []*unstructured.Unstructured{roleObj()}); err == nil {
		t.Fatal("want the apply error")
	}
	if len(kube.deleted) != 0 {
		t.Errorf("deleted %v after the roles failed", kube.deleted)
	}
}

// TestObsoletePolicyPrunedOncePerProcess: the second pass does nothing.
func TestObsoletePolicyPrunedOncePerProcess(t *testing.T) {
	kube := &fakeKube{objects: obsoleteLive()}
	r := &Reconciler{Kube: kube}
	for range 2 {
		if err := r.applyRBAC(context.Background(), &v1alpha1.OpenGPUaaS{}, nil); err != nil {
			t.Fatal(err)
		}
		kube.objects = obsoleteLive() // created again: a second pass must leave it
	}
	if len(kube.deleted) != 2*len(obsoletePolicies) {
		t.Errorf("deleted %v, want one pass only", kube.deleted)
	}
}
