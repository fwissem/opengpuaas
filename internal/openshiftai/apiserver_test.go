//go:build envtest

package openshiftai_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/attach"
	"github.com/fwissem/opengpuaas/internal/openshiftai"
)

// The tests of this file run the option's policies, and its webhook with the
// real handler, on a real API server with the fixture kinds (testdata/crd):
// make test-openshift-ai. They run one after the other: the webhook is
// cluster-wide.

const (
	component = "../../deploy/components/openshift-ai"
	teamLabel = "opengpuaas.io/team"
)

var (
	kube       client.Client
	restConfig *rest.Config
	testEnv    *envtest.Environment
)

func TestMain(m *testing.M) {
	os.Exit(func() int {
		env := &envtest.Environment{
			BinaryAssetsDirectory: os.Getenv("KUBEBUILDER_ASSETS"),
			CRDDirectoryPaths:     []string{filepath.Join("testdata", "crd"), filepath.Join("..", "..", "deploy", "base", "crd")},
			ErrorIfCRDPathMissing: true,
		}
		cfg, err := env.Start()
		if err != nil {
			fmt.Fprintf(os.Stderr, "start envtest (is KUBEBUILDER_ASSETS set?): %v\n", err)
			return 1
		}
		defer func() { _ = env.Stop() }()
		cfg.QPS, cfg.Burst = 200, 400
		restConfig, testEnv = cfg, env
		if err := v1alpha1.AddToScheme(clientgoscheme.Scheme); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if kube, err = client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := installPolicies(); err != nil {
			fmt.Fprintf(os.Stderr, "install the policies: %v\n", err)
			return 1
		}
		return m.Run()
	}())
}

func documents(file string) ([]*unstructured.Unstructured, error) {
	data, err := os.ReadFile(filepath.Join(component, file)) //nolint:gosec // G304: a file of this repository
	if err != nil {
		return nil, err
	}
	var out []*unstructured.Unstructured
	d := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		u := &unstructured.Unstructured{}
		switch err := d.Decode(&u.Object); {
		case errors.Is(err, io.EOF):
			return out, nil
		case err != nil:
			return nil, fmt.Errorf("%s: %w", file, err)
		case len(u.Object) > 0:
			out = append(out, u)
		}
	}
}

// installPolicies applies the three policies and waits until each refuses.
func installPolicies() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	files, err := filepath.Glob(filepath.Join(component, "policy-*.yaml"))
	if err != nil || len(files) != 3 {
		return fmt.Errorf("policy files: %v, %w", files, err)
	}
	for _, f := range files {
		docs, err := documents(filepath.Base(f))
		if err != nil {
			return err
		}
		for _, u := range docs {
			if err := kube.Create(ctx, u); err != nil {
				return fmt.Errorf("%s %s: %w", u.GetKind(), u.GetName(), err)
			}
		}
	}
	if err := namespace(ctx, "ready", true); err != nil {
		return err
	}
	for _, w := range openshiftai.Writes() {
		if !strings.Contains(w.Name, "marked and reserved") && w.Name != "model server" && w.Name != "LLMInferenceService is the policy's alone" {
			continue
		}
		if err := untilRefused(ctx, w.New, "ready"); err != nil {
			return fmt.Errorf("%s: %w", w.New.GetKind(), err)
		}
	}
	return nil
}

func namespace(ctx context.Context, name string, team bool) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if team {
		ns.Labels = map[string]string{teamLabel: "red"}
	}
	return kube.Create(ctx, ns)
}

// untilRefused waits until a policy judges writes in the namespace: it
// learns of a policy, and of a new label, a moment later. The write is a dry
// run of a workload no reservation completes.
func untilRefused(ctx context.Context, like *unstructured.Unstructured, ns string) error {
	for {
		probe := like.DeepCopy()
		probe.SetNamespace(ns)
		probe.SetName("probe")
		probe.SetAnnotations(map[string]string{openshiftai.ProfileNameAnnotation: "gpur-probe"})
		err := kube.Create(ctx, probe, client.DryRunAll)
		if apierrors.IsForbidden(err) {
			return nil
		}
		if err != nil && ctx.Err() == nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no policy refuses the probe: %w", errors.Join(err, ctx.Err()))
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// send makes the case's write in its namespace, prefix-<namespace>, and
// returns the stored object. The object it updates is made before the
// namespace has a team, when nothing judges it yet.
func send(t *testing.T, prefix string, w openshiftai.Write) (*unstructured.Unstructured, error) {
	t.Helper()
	ns := prefix + "-" + w.Namespace
	move := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		o = o.DeepCopy()
		o.SetNamespace(ns)
		if a := o.GetAnnotations(); a[openshiftai.ProfileNamespaceAnnotation] == w.Namespace {
			a[openshiftai.ProfileNamespaceAnnotation] = ns
			o.SetAnnotations(a)
		}
		return o
	}
	if err := namespace(t.Context(), ns, w.Old == nil); err != nil {
		t.Fatal(err)
	}
	next := move(w.New)
	if w.Old == nil {
		err := kube.Create(t.Context(), next)
		return next, err
	}
	stored := move(w.Old)
	if err := kube.Create(t.Context(), stored); err != nil {
		t.Fatalf("make the object to update: %v", err)
	}
	label := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	if err := kube.Patch(t.Context(), label, client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"`+teamLabel+`":"red"}}}`))); err != nil {
		t.Fatal(err)
	}
	if err := untilRefused(t.Context(), w.Old, ns); err != nil {
		t.Fatal(err)
	}
	next.SetResourceVersion(stored.GetResourceVersion())
	err := kube.Update(t.Context(), next)
	return next, err
}

// same compares what the case is about: the annotations and the spec.
func same(t *testing.T, got, want *unstructured.Unstructured) bool {
	t.Helper()
	of := func(u *unstructured.Unstructured) any {
		a := u.GetAnnotations()
		delete(a, openshiftai.ProfileNamespaceAnnotation)
		data, err := json.Marshal(map[string]any{"annotations": a, "spec": u.Object["spec"]})
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	return reflect.DeepEqual(of(got), of(want))
}

// TestPoliciesAlone: with no helper, each policy answers as the policy model
// that TestDecide holds Decide to.
func TestPoliciesAlone(t *testing.T) {
	for _, w := range openshiftai.Writes() {
		t.Run(w.Name, func(t *testing.T) {
			_, err := send(t, "alone", w)
			if w.PolicyRefuses != apierrors.IsForbidden(err) || (err != nil && !apierrors.IsForbidden(err)) {
				t.Errorf("answer %v, want a refusal: %t", err, w.PolicyRefuses)
			}
			if err != nil && !strings.Contains(err.Error(), "ValidatingAdmissionPolicy 'openshift-ai-") {
				t.Errorf("refused by something else: %v", err)
			}
		})
	}
}

// helper is the real handler behind TLS. The reservations are by namespace.
type helper struct {
	*httptest.Server
	mu           sync.Mutex
	reservations map[string][]openshiftai.Reservation
	calls        int
}

func newHelper(t *testing.T) *helper {
	t.Helper()
	h := &helper{reservations: map[string][]openshiftai.Reservation{}}
	handler := attach.NewHandler(func(_ context.Context, ns, _ string) ([]openshiftai.Reservation, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.reservations[ns], nil
	}, slog.New(slog.DiscardHandler), prometheus.NewRegistry())
	h.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.calls++
		h.mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *helper) set(ns string, r []openshiftai.Reservation) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reservations[ns] = r
}

// usable returns reservations that give their claims to new workloads.
func usable(claims ...string) []openshiftai.Reservation {
	out := make([]openshiftai.Reservation, 0, len(claims))
	for _, c := range claims {
		out = append(out, openshiftai.Reservation{ClaimName: c, Marked: true, Reserved: true, Offered: true})
	}
	return out
}

func (h *helper) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// certificate is the CA bundle of a test server.
func certificate(s *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

// installWebhook installs webhook.yaml as it is shipped, but for the address
// (the API server of envtest reaches no Service), until the test ends.
func installWebhook(t *testing.T, url string, ca []byte) {
	t.Helper()
	docs, err := documents("webhook.yaml")
	if err != nil || len(docs) != 1 {
		t.Fatalf("webhook.yaml: %d documents, %v", len(docs), err)
	}
	data, err := yaml.Marshal(docs[0].Object)
	if err != nil {
		t.Fatal(err)
	}
	config := &admissionregistrationv1.MutatingWebhookConfiguration{}
	if err := yaml.UnmarshalStrict(data, config); err != nil {
		t.Fatal(err)
	}
	config.Webhooks[0].ClientConfig = admissionregistrationv1.WebhookClientConfig{URL: ptr.To(url), CABundle: ca}
	install(t, config)
}

func install(t *testing.T, config *admissionregistrationv1.MutatingWebhookConfiguration) {
	t.Helper()
	if err := kube.Create(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := kube.Delete(context.WithoutCancel(t.Context()), config); err != nil {
			t.Error(err)
		}
	})
}

// workload returns a copy of a case's new object in a namespace.
func workload(t *testing.T, name, ns string) *unstructured.Unstructured {
	t.Helper()
	for _, w := range openshiftai.Writes() {
		if w.Name == name {
			o := w.New.DeepCopy()
			o.SetNamespace(ns)
			return o
		}
	}
	t.Fatalf("no case %q", name)
	return nil
}

// untilCalled waits until the API server calls the helper: it learns of the
// configuration a moment after it is made.
func (h *helper) untilCalled(t *testing.T) {
	t.Helper()
	probe := workload(t, "marked and reserved", "ready")
	for before := h.count(); h.count() == before; time.Sleep(50 * time.Millisecond) {
		if err := kube.Create(t.Context(), probe.DeepCopy(), client.DryRunAll); err != nil && !apierrors.IsForbidden(err) {
			t.Fatal(err)
		}
		if t.Context().Err() != nil {
			t.Fatal("the helper is never called")
		}
	}
}

// TestHelper runs every case through the webhook as shipped, the real
// handler and the policies: the stored object, or the refusal in words, is
// Decide's.
func TestHelper(t *testing.T) {
	h := newHelper(t)
	installWebhook(t, h.URL+attach.Path, certificate(h.Server))
	h.untilCalled(t)
	for _, w := range openshiftai.Writes() {
		if !w.Served {
			continue
		}
		t.Run(w.Name, func(t *testing.T) {
			h.set("helped-"+w.Namespace, w.Reservations)
			got, err := send(t, "helped", w)
			if w.Refusal != "" {
				if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "attach.openshift-ai.opengpuaas.io") {
					t.Errorf("answer %v, want the helper's refusal %s", err, w.Refusal)
				}
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if w.Want != nil && !same(t, got, w.Want) {
				t.Errorf("stored\n%v\nwant\n%v", got.Object["spec"], w.Want.Object["spec"])
			}
		})
	}
}

// TestHelperOutage: a helper that is down, late, wrong or without a trusted
// certificate blocks nothing but the workloads the policies refuse.
func TestHelperOutage(t *testing.T) {
	down := httptest.NewTLSServer(http.NotFoundHandler())
	downCA := certificate(down)
	downURL := down.URL
	down.Close()
	answer := func(f http.HandlerFunc) *httptest.Server {
		s := httptest.NewTLSServer(f)
		t.Cleanup(s.Close)
		return s
	}
	release := make(chan struct{})
	late := answer(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	rubbish := answer(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{") })
	failed := answer(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusInternalServerError) })
	tests := []struct {
		name, url string
		ca        []byte
	}{
		{"down", downURL, downCA},
		{"late", late.URL, certificate(late)},
		{"rubbish", rubbish.URL, certificate(rubbish)},
		{"http 500", failed.URL, certificate(failed)},
		// A name that is not in the certificate.
		{"certificate not trusted", strings.Replace(failed.URL, "127.0.0.1", "localhost", 1), certificate(failed)},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := fmt.Sprintf("outage-%d", i)
			if err := namespace(t.Context(), ns, true); err != nil {
				t.Fatal(err)
			}
			installWebhook(t, tt.url+attach.Path, tt.ca)
			time.Sleep(time.Second) // the API server learns of it; nothing tells when

			if err := kube.Create(t.Context(), workload(t, "marked and reserved", ns)); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "could not be attached") {
				t.Errorf("our profile: %v, want the policy's refusal", err)
			}
			begin := time.Now()
			other := workload(t, "an ordinary profile of another namespace", ns)
			if err := kube.Create(t.Context(), other); err != nil {
				t.Errorf("another profile: %v", err)
			}
			running := workload(t, "already complete", ns)
			running.SetName("wb2")
			if err := unstructured.SetNestedField(running.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any), "wb2", "name"); err != nil {
				t.Fatal(err)
			}
			if err := kube.Create(t.Context(), running); err != nil {
				t.Errorf("a complete workload: %v", err)
			}
			a := running.GetAnnotations()
			a["kubeflow-resource-stopped"] = "now"
			running.SetAnnotations(a)
			if err := kube.Update(t.Context(), running); err != nil {
				t.Errorf("a stop: %v", err)
			}
			if tt.name != "late" && time.Since(begin) > 20*time.Second {
				t.Errorf("the writes that pass took %s", time.Since(begin))
			}
		})
	}
}

// TestVendorWebhooks: OpenShift AI's own webhook, before and after ours, with
// what it does on a change of profile in 3.6 (it keeps claims it does not
// know) and in 3.5 (it drops the container's resources).
func TestVendorWebhooks(t *testing.T) {
	h := newHelper(t)
	installWebhook(t, h.URL+attach.Path, certificate(h.Server))
	h.untilCalled(t)
	i := 0
	for _, drops := range []bool{false, true} {
		vendor := httptest.NewTLSServer(vendorWebhook(t, drops))
		t.Cleanup(vendor.Close)
		for _, name := range []string{"a-vendor", "z-vendor"} {
			i++
			t.Run(fmt.Sprintf("%s, drops resources %t", name, drops), func(t *testing.T) {
				config := &admissionregistrationv1.MutatingWebhookConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Webhooks: []admissionregistrationv1.MutatingWebhook{{
						Name: "profile.vendor.example.com", AdmissionReviewVersions: []string{"v1"},
						ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: ptr.To(vendor.URL), CABundle: certificate(vendor)},
						Rules: []admissionregistrationv1.RuleWithOperations{{
							Operations: []admissionregistrationv1.OperationType{"CREATE", "UPDATE"},
							Rule:       admissionregistrationv1.Rule{APIGroups: []string{"kubeflow.org"}, APIVersions: []string{"v1"}, Resources: []string{"notebooks"}},
						}},
						FailurePolicy: ptr.To(admissionregistrationv1.Fail), SideEffects: ptr.To(admissionregistrationv1.SideEffectClassNone),
					}},
				}
				install(t, config)
				time.Sleep(time.Second) // the API server learns of it; nothing tells when
				w := openshiftai.Write{
					Namespace:    fmt.Sprintf("v%d", i),
					Old:          workload(t, "already complete", ""),
					New:          workload(t, "already complete", ""),
					Reservations: usable("gpur-x", "gpur-y"),
				}
				w.New.SetAnnotations(map[string]string{openshiftai.ProfileNameAnnotation: "gpur-y"})
				h.set("vendor-"+w.Namespace, w.Reservations)
				got, err := send(t, "vendor", w)
				if err != nil {
					t.Fatal(err)
				}
				pod := got.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
				claims := fmt.Sprint(pod["resourceClaims"])
				uses := fmt.Sprint(pod["containers"].([]any)[0].(map[string]any)["resources"].(map[string]any)["claims"])
				if claims != "[map[name:opengpuaas resourceClaimName:gpur-y]]" || uses != "[map[name:opengpuaas]]" {
					t.Errorf("claims %s used %s", claims, uses)
				}
				if got.GetAnnotations()["vendor"] != "seen" {
					t.Error("the vendor's webhook was not called")
				}
			})
		}
	}
}

// vendorWebhook marks the object and, on a change of profile, drops the
// container's resources when drops is set.
func vendorWebhook(t *testing.T, drops bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var review admissionv1.AdmissionReview
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			t.Error(err)
			return
		}
		var now, old unstructured.Unstructured
		if err := json.Unmarshal(review.Request.Object.Raw, &now.Object); err != nil {
			t.Error(err)
		}
		_ = json.Unmarshal(review.Request.OldObject.Raw, &old.Object)
		ops := []openshiftai.PatchOp{{Op: "add", Path: "/metadata/annotations/vendor", Value: "seen"}}
		profile := openshiftai.ProfileNameAnnotation
		// Only the first time, as the vendor's does nothing on an object it
		// has already changed.
		if drops && now.GetAnnotations()["vendor"] == "" && len(old.Object) > 0 && now.GetAnnotations()[profile] != old.GetAnnotations()[profile] {
			ops = append(ops, openshiftai.PatchOp{Op: "add", Path: "/spec/template/spec/containers/0/resources", Value: map[string]any{"requests": map[string]any{"cpu": "1"}}})
		}
		patch, _ := json.Marshal(ops)
		review.Response = &admissionv1.AdmissionResponse{UID: review.Request.UID, Allowed: true, Patch: patch, PatchType: ptr.To(admissionv1.PatchTypeJSONPatch)}
		review.Request = nil
		_ = json.NewEncoder(w).Encode(review)
	}
}

// TestNeverInTheWay: what the option must never touch, with the policies and
// a helper that would answer nothing.
func TestNeverInTheWay(t *testing.T) {
	h := newHelper(t)
	installWebhook(t, h.URL+attach.Path, certificate(h.Server))
	h.untilCalled(t)
	ctx := t.Context()
	if err := namespace(ctx, "team", true); err != nil {
		t.Fatal(err)
	}
	if err := namespace(ctx, "no-team", false); err != nil {
		t.Fatal(err)
	}
	before := h.count()

	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "x"}, Annotations: map[string]string{openshiftai.ProfileNameAnnotation: "gpur-x"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "example.com/image"}}},
	}
	big := workload(t, "marked and reserved", "no-team")
	big.SetAnnotations(map[string]string{openshiftai.ProfileNameAnnotation: "gpur-big"})
	bare := func(name string, spec any) *unstructured.Unstructured {
		o := map[string]any{"apiVersion": "kubeflow.org/v1", "kind": "Notebook", "metadata": map[string]any{"name": name, "namespace": "team"}}
		if spec != nil {
			o["spec"] = spec
		}
		return &unstructured.Unstructured{Object: o}
	}
	for name, o := range map[string]client.Object{
		"a pod with the profile's annotation": &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "team", Annotations: template.Annotations}, Spec: template.Spec},
		"a Deployment": &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "team", Annotations: template.Annotations}, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: template.Labels}, Template: template,
		}},
		"a gpur- profile where there is no team": big,
		"no spec":                                bare("a", nil),
		"no template":                            bare("b", map[string]any{}),
		"a null template":                        bare("c", map[string]any{"template": nil}),
		"no containers":                          bare("d", map[string]any{"template": map[string]any{"spec": map[string]any{}}}),
		"an ordinary profile":                    workload(t, "an ordinary profile of another namespace", "team"),
	} {
		if err := kube.Create(ctx, o); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := h.count() - before; n != 0 {
		t.Errorf("the helper was called %d times", n)
	}
	// Ours with nothing in it: refused in words, no evaluation error.
	for i, spec := range []any{nil, map[string]any{}, map[string]any{"template": map[string]any{"spec": map[string]any{"resourceClaims": []any{}, "containers": []any{}}}}} {
		o := bare(fmt.Sprintf("ours-%d", i), spec)
		o.SetAnnotations(map[string]string{openshiftai.ProfileNameAnnotation: "gpur-x"})
		h.set("team", usable("gpur-x"))
		if err := kube.Create(ctx, o); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "which container needs the GPU") {
			t.Errorf("our profile on an empty workload: %v", err)
		}
	}
}

// TestLifeOfAWorkbench: what the vendor's controllers and the user do to a
// complete workbench, and to one that cannot be completed any more.
func TestLifeOfAWorkbench(t *testing.T) {
	h := newHelper(t)
	installWebhook(t, h.URL+attach.Path, certificate(h.Server))
	h.untilCalled(t)
	ctx := t.Context()
	if err := namespace(ctx, "life", true); err != nil {
		t.Fatal(err)
	}
	h.set("life", usable("gpur-x"))

	// Made through an older version of the API: judged and completed as v1.
	older := workload(t, "marked and reserved", "life")
	older.SetAPIVersion("kubeflow.org/v1beta1")
	older.SetName("older")
	if err := kube.Create(ctx, older); err != nil || !strings.Contains(fmt.Sprint(older.Object["spec"]), "resourceClaimName:gpur-x") {
		t.Errorf("a v1beta1 workbench: %v, spec %v", err, older.Object["spec"])
	}

	wb := workload(t, "marked and reserved", "life")
	if err := kube.Create(ctx, wb); err != nil {
		t.Fatal(err)
	}
	h.set("life", nil) // the reservation is gone
	patch := func(what, body string) {
		t.Helper()
		if err := kube.Patch(ctx, wb, client.RawPatch("application/merge-patch+json", []byte(body))); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	patch("a finalizer", `{"metadata":{"finalizers":["vendor.example.com/cleanup"]}}`)
	patch("a stop", `{"metadata":{"annotations":{"kubeflow-resource-stopped":"now"}}}`)
	patch("a start", `{"metadata":{"annotations":{"kubeflow-resource-stopped":null}}}`)
	if err := kube.Status().Patch(ctx, wb, client.RawPatch("application/merge-patch+json", []byte(`{"status":{"readyReplicas":1}}`))); err != nil {
		t.Errorf("a status: %v", err)
	}
	// Being deleted: its controller may write anything, an incomplete object
	// included, and take its finalizer off.
	if err := kube.Delete(ctx, wb); err != nil {
		t.Fatal(err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(wb), wb); err != nil {
		t.Fatal(err)
	}
	patch("a write while it is deleted", `{"spec":{"template":{"spec":{"resourceClaims":null}}}}`)
	patch("the finalizer off", `{"metadata":{"finalizers":null}}`)
	if err := kube.Get(ctx, client.ObjectKeyFromObject(wb), wb); !apierrors.IsNotFound(err) {
		t.Errorf("the workbench is still there: %v", err)
	}
}

// counted counts the bytes of the answers of the API server.
type counted struct {
	next http.RoundTripper
	read *atomic.Int64
}

func (c counted) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := c.next.RoundTrip(r)
	if err == nil {
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(res.Body, countWriter{c.read}), res.Body}
	}
	return res, err
}

type countWriter struct{ n *atomic.Int64 }

func (w countWriter) Write(p []byte) (int, error) { w.n.Add(int64(len(p))); return len(p), nil }

// TestReadDoesNotGrowWithTheNamespace: the helper reads the reservation of
// the claim alone, whatever else the namespace's users keep there: a full
// list of large objects, by several requests at once, would take the memory
// of a helper that serves every team.
func TestReadDoesNotGrowWithTheNamespace(t *testing.T) {
	ctx := t.Context()
	if err := namespace(ctx, "crowded", true); err != nil {
		t.Fatal(err)
	}
	size := resource.MustParse("10Gi")
	large := strings.Repeat("x", 200<<10) // near the most annotations hold
	const others = 30
	for i := range others + 1 {
		r := &v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Namespace: "crowded", Name: fmt.Sprintf("r%d", i), Annotations: map[string]string{"example.com/note": large}},
			Spec: v1alpha1.GPUReservationSpec{
				Pool: "gpu-a.example.com", Memory: &size, Duration: &metav1.Duration{Duration: time.Hour}, OpenShiftAI: true,
			},
		}
		if i == others {
			r.Annotations = nil
		}
		if err := kube.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
		// The scripts' removal waits for every reservation that names a profile.
		t.Cleanup(func() { _ = kube.Delete(context.Background(), r) })
		r.Status.ClaimName, r.Status.Phase = "gpur-"+r.Name, v1alpha1.PhaseReserved
		r.Status.OpenShiftAIProfile = r.Status.ClaimName
		meta.SetStatusCondition(&r.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionOpenShiftAIReady, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonProfileReady,
		})
		if err := kube.Status().Update(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	var read atomic.Int64
	cfg := rest.CopyConfig(restConfig)
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper { return counted{next, &read} }
	reader, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme, Mapper: kube.RESTMapper()})
	if err != nil {
		t.Fatal(err)
	}
	list := attach.FromCluster(reader, attach.ReadTimeout)
	got, err := list(ctx, "crowded", fmt.Sprintf("gpur-r%d", others))
	if err != nil || len(got) != 1 || got[0] != usable(fmt.Sprintf("gpur-r%d", others))[0] {
		t.Errorf("read %+v, %v, want the one reservation of the claim", got, err)
	}
	if n := read.Load(); n == 0 || n > 20<<10 {
		t.Errorf("read %d bytes for one reservation among %d MiB of others", n, others*len(large)>>20)
	}
	if got, err := list(ctx, "crowded", "gpur-nobody"); err != nil || len(got) != 0 {
		t.Errorf("a claim nobody holds: %+v, %v", got, err)
	}
}
