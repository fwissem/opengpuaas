//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// The messages of portal-namespace-protection's rules.
const (
	namespaceFence       = "portal-namespace-protection"
	namespaceFenceLabel  = "the GPU portal may change no label of a namespace other than the opt-in label"
	namespaceFenceAnno   = "the GPU portal may change no annotation of a namespace other than " + maxDurationAnnotation
	namespaceFenceSystem = "the GPU portal may not write the system namespaces"
)

// TestPortalAdminEnablesNamespace walks gpu-admin, bound to gaas-admin for
// the time of the test, through the namespace actions of the Admin view as a
// browser without JavaScript, every write through the Route with the
// browser's Origin and Referer: a fresh namespace is enabled and given a
// maximum duration of 2h on /admin/quotas, which the cluster then holds;
// alice (edit there) gets an assignment within the limit and is refused one
// above it; the namespace is disabled, which refuses new assignments and
// stops nothing. Then, as the portal's ServiceAccount by impersonation and
// with server dry runs, portal-namespace-protection refuses by name any
// other label or annotation change and any change of a system namespace.
func TestPortalAdminEnablesNamespace(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	pool := firstPool()
	alice := userClient(t)

	fresh := newTestNamespace(t, "e2e-portal-ns")
	grantEdit(t, fresh)
	grantPool(t, fresh, pool)

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)

	page := func() string {
		t.Helper()
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin/quotas?all=1", nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("GET /admin/quotas?all=1: %d (%v)", code, err)
		}
		return string(b)
	}
	// post submits the page's form of action with the fields set replaced.
	post := func(action string, set url.Values) {
		t.Helper()
		f := adminForm(t, page(), action, "", "")
		for k, v := range set {
			f.fields[k] = v
		}
		code, loc, resp, err := portalPost(admin, host, action, f.fields)
		if err != nil || code != http.StatusSeeOther || loc != "/admin/quotas#"+fresh {
			t.Fatalf("POST %s: %d Location %q (%v); body %.500s", action, code, loc, err, resp)
		}
	}
	namespace := func() *corev1.Namespace {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var n corev1.Namespace
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: fresh}, &n); err != nil {
			t.Fatalf("get namespace %s: %v", fresh, err)
		}
		return &n
	}

	// The namespace fence check passed on this install.
	if p := page(); strings.Contains(p, "Namespace writes are disabled") {
		t.Fatalf("/admin/quotas: namespace writes are disabled; the portal's namespace fence check failed (see its log)")
	}
	before := namespace()

	// Enable, then set the maximum duration, through the page.
	post("/admin/namespaces/"+fresh+"/enable", nil)
	if n := namespace(); n.Labels[optInLabel] != "true" {
		t.Fatalf("after Enable namespace: labels %v", n.Labels)
	}
	post("/admin/namespaces/"+fresh+"/max-duration", url.Values{"maxDuration": {"2h"}})
	after := namespace()
	if after.Annotations[maxDurationAnnotation] != "2h" {
		t.Fatalf("after the maximum duration: annotations %v", after.Annotations)
	}
	// Nothing else of the namespace changed.
	for k, v := range before.Labels {
		if after.Labels[k] != v {
			t.Errorf("label %s changed from %q to %q", k, v, after.Labels[k])
		}
	}
	for k, v := range before.Annotations {
		if after.Annotations[k] != v {
			t.Errorf("annotation %s changed from %q to %q", k, v, after.Annotations[k])
		}
	}
	// Each write is recorded as an event in the namespace.
	poll(t, time.Minute, "the portal's events in "+fresh, func(ctx context.Context) (bool, string) {
		var list corev1.EventList
		if err := k8sClient.List(ctx, &list, client.InNamespace(fresh)); err != nil {
			return false, err.Error()
		}
		seen := map[string]bool{}
		for _, e := range list.Items {
			if e.InvolvedObject.Kind == "Namespace" && e.InvolvedObject.Name == fresh && e.Source.Component == "dra-gpu-portal-portal" &&
				strings.Contains(e.Message, adminTestUser) {
				seen[e.Reason] = true
			}
		}
		return seen["AdminNamespaceEnabled"] && seen["AdminMaxDurationSet"], fmt.Sprintf("events %v", seen)
	})

	// alice may assign there within the limit, and not above it.
	within := newAssignment(fresh, "within-limit")
	within.Spec.Duration = metav1.Duration{Duration: time.Hour}
	createAs(t, alice, within)
	waitForAssignment(t, within, 3*time.Minute, "alice's assignment in "+fresh+" Reserved", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved
	})
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		above := newAssignment(fresh, "above-limit")
		above.Spec.Duration = metav1.Duration{Duration: 3 * time.Hour}
		wantPolicyDenial(t, "an assignment of 3h in "+fresh, alice.Create(ctx, above, client.DryRunAll), "exceeds the maximum of 2h")
	}()

	// Disable through the page: the label goes, the maximum stays, new
	// assignments are refused, and the admitted one keeps its GPU.
	post("/admin/namespaces/"+fresh+"/disable", nil)
	if n := namespace(); n.Labels[optInLabel] != "" || n.Annotations[maxDurationAnnotation] != "2h" {
		t.Fatalf("after Disable namespace: labels %v annotations %v", n.Labels, n.Annotations)
	}
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		wantPolicyDenial(t, "an assignment after Disable namespace", alice.Create(ctx, newAssignment(fresh, "after-disable"), client.DryRunAll),
			"is not enabled for GPU assignments")
	}()
	waitForAssignment(t, within, 2*time.Minute, "the assignment kept Reserved, NamespaceEnabled False", func(g *v1alpha1.GPUAssignment) bool {
		return g.Status.Phase == v1alpha1.PhaseReserved && meta.IsStatusConditionFalse(g.Status.Conditions, v1alpha1.ConditionNamespaceEnabled)
	})

	// A system namespace is refused by the portal itself, with a valid
	// CSRF token from the page.
	f := adminForm(t, page(), "/admin/namespaces/"+fresh+"/enable", "", "")
	if code, _, resp, err := portalPost(admin, host, "/admin/namespaces/default/enable", f.fields); err != nil || code != http.StatusForbidden ||
		!strings.Contains(resp, "does not change system namespaces") {
		t.Errorf("POST /admin/namespaces/default/enable: %d (%v); body %.500s", code, err, resp)
	}

	// The fence, as the portal's ServiceAccount: server dry runs, by
	// impersonation, as oc --as does.
	portalSA := policyParameters(t)["portalServiceAccount"]
	if portalSA == "" {
		t.Fatal("the policy parameters name no portalServiceAccount")
	}
	sa := clientAs(t, portalSA)
	dry := client.DryRunAll
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// Positive control: the one label the portal may write.
	if err := sa.Patch(ctx, namespaceRef(fresh), metadataPatch("labels", optInLabel, "true"), dry); err != nil {
		t.Fatalf("as the portal, the opt-in label on %s: %v; the refusals below would prove nothing", fresh, err)
	}
	for _, tt := range []struct {
		name string
		do   func(context.Context) error
		want refusal
	}{
		{"another label", func(ctx context.Context) error {
			return sa.Patch(ctx, namespaceRef(fresh), metadataPatch("labels", "example.com/other", "x"), dry)
		}, refusal{policy: namespaceFence, messages: []string{namespaceFenceLabel}}},
		{"remove a label", func(ctx context.Context) error {
			return sa.Patch(ctx, namespaceRef(fresh), metadataPatch("labels", "dra-gpu-portal/test", ""), dry)
		}, refusal{policy: namespaceFence, messages: []string{namespaceFenceLabel}}},
		{"another annotation", func(ctx context.Context) error {
			return sa.Patch(ctx, namespaceRef(fresh), metadataPatch("annotations", "example.com/other", "x"), dry)
		}, refusal{policy: namespaceFence, messages: []string{namespaceFenceAnno}}},
		{"default", func(ctx context.Context) error {
			return sa.Patch(ctx, namespaceRef("default"), metadataPatch("labels", optInLabel, "true"), dry)
		}, refusal{policy: namespaceFence, messages: []string{namespaceFenceSystem}}},
		{"kube-system", func(ctx context.Context) error {
			return sa.Patch(ctx, namespaceRef("kube-system"), metadataPatch("annotations", maxDurationAnnotation, "1h"), dry)
		}, refusal{policy: namespaceFence, messages: []string{namespaceFenceSystem}}},
		{"openshift-config", func(ctx context.Context) error {
			return sa.Patch(ctx, namespaceRef("openshift-config"), metadataPatch("labels", optInLabel, "true"), dry)
		}, refusal{policy: namespaceFence, messages: []string{namespaceFenceSystem}}},
		// RBAC refuses a delete before admission runs (the portal holds only
		// patch on namespaces); the policy's DELETE rule is behind it, and
		// the envtest suite shows it refusing by name.
		{"delete", func(ctx context.Context) error {
			return sa.Delete(ctx, namespaceRef(fresh), dry)
		}, refusal{messages: []string{`User "` + portalSA + `" cannot delete resource "namespaces"`}}},
	} {
		wantRefusal(t, "as the portal, "+tt.name, tt.do(ctx), tt.want)
	}
}
