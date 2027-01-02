package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/pools"
)

var (
	policyGR  = schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}
	bindingGR = schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicybindings"}
	installGR = schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: resourceOpenGPUaaS}
)

// proposeSite is a cluster with cards of a model on two nodes and one pool on
// the first. It answers every read of the proposer; fail replaces an answer.
type proposeSite struct {
	classes         []v1alpha1.GPUPoolClass
	install         *unstructured.Unstructured
	policy, binding *unstructured.Unstructured
	deviceClasses   resourcev1.DeviceClassList
	slices          resourcev1.ResourceSliceList
	nodes           metav1.PartialObjectMetadataList
	fail            map[string]error
	reads           []string
}

func newProposeSite(t *testing.T) *proposeSite {
	t.Helper()
	s := &proposeSite{fail: map[string]error{}}
	pc := pools.NewPoolClass("a.example.com", "NVIDIA L4", onNodes("n1"))
	pc.UID, pc.Generation, pc.Finalizers = "uid-a", 1, []string{pools.PoolClassFinalizer}
	pc.Status.ObservedGeneration, pc.Status.Accepted = 1, &v1alpha1.PoolClassNodes{Nodes: []string{"n1"}}
	s.classes = []v1alpha1.GPUPoolClass{*pc}
	s.install = &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(), "kind": "OpenGPUaaS",
		"metadata": map[string]any{"name": v1alpha1.OpenGPUaaSName, "uid": "uid-install", "generation": int64(2)},
		"spec":     map[string]any{},
		"status":   map[string]any{"appliedSpec": map[string]any{}, "untrustedGeneration": int64(1)},
	}}
	names := `[{"name":"a.example.com","uid":"uid-a","model":"NVIDIA L4","driver":"gpu.example.com"}]`
	guard := func(kind string, notes map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "admissionregistration.k8s.io/v1", "kind": kind}}
		u.SetName(poolguard.Policy)
		u.SetUID("uid-guard")
		u.SetGeneration(1)
		u.SetAnnotations(notes)
		return u
	}
	record := `{"policy":"uid-guard/1","binding":"uid-guard/1","repairedAt":"2026-12-26T00:00:00Z","settled":true,"untrusted":{}}`
	s.policy = guard("ValidatingAdmissionPolicy", map[string]string{pools.AnnotationUsedPoolNames: names, poolguard.AnnotationRecord: record})
	s.binding = guard("ValidatingAdmissionPolicyBinding", map[string]string{pools.AnnotationUsedPoolNames: names})
	for _, n := range []string{"n1", "n2"} {
		s.slices.Items = append(s.slices.Items, resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: n}, Spec: resourcev1.ResourceSliceSpec{
			Driver: "gpu.example.com", NodeName: ptr.To(n), Pool: resourcev1.ResourcePool{Name: n, Generation: 1, ResourceSliceCount: 1},
			Devices: []resourcev1.Device{{Name: "gpu-0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"model": {StringValue: ptr.To("NVIDIA L4")}}}},
		}})
	}
	s.deviceClasses.ResourceVersion, s.slices.ResourceVersion, s.nodes.ResourceVersion = "1", "1", "1"
	return s
}

func (s *proposeSite) answer(what string) error {
	s.reads = append(s.reads, what)
	return s.fail[what]
}

type siteList struct{ *proposeSite }

func (s siteList) List(_ context.Context, token string) ([]v1alpha1.GPUPoolClass, error) {
	if token != classToken {
		return nil, apierrors.NewUnauthorized("token")
	}
	return s.classes, s.answer("pools")
}

type siteInstall struct{ *proposeSite }

func (s siteInstall) Get(_ context.Context, token string) (*unstructured.Unstructured, error) {
	if token != classToken {
		return nil, apierrors.NewUnauthorized("token")
	}
	return s.install, s.answer("install")
}
func (siteInstall) Patch(context.Context, string, []byte) error { return errors.New("no write here") }

type siteReader struct{ *proposeSite }

func (s siteReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || key.Name != poolguard.Policy {
		return fmt.Errorf("unexpected get of %T %s", obj, key.Name)
	}
	live, what := s.policy, "policy"
	if strings.HasSuffix(u.GetKind(), "Binding") {
		live, what = s.binding, "binding"
	}
	if err := s.answer(what); err != nil {
		return err
	}
	u.Object = live.DeepCopy().Object
	return nil
}

func (s siteReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	var what string
	var copyInto func()
	switch l := list.(type) {
	case *resourcev1.DeviceClassList:
		what, copyInto = "deviceclasses", func() { s.deviceClasses.DeepCopyInto(l) }
	case *resourcev1.ResourceSliceList:
		what, copyInto = "slices", func() { s.slices.DeepCopyInto(l) }
	case *metav1.PartialObjectMetadataList:
		what, copyInto = "nodes", func() { s.nodes.DeepCopyInto(l) }
	default:
		return fmt.Errorf("unexpected list of %T", list)
	}
	if err := s.answer(what); err != nil {
		return err
	}
	copyInto()
	return nil
}

func (s *proposeSite) propose(ctx context.Context, c pools.PoolCandidate) (pools.PoolProposal, error) {
	return NewPoolProposer(siteList{s}, siteInstall{s}, siteReader{s}, inventory.Options{}).Propose(ctx, classToken, c)
}

func newL4(nodes ...string) pools.PoolCandidate {
	return pools.PoolCandidate{Name: "b.example.com", Model: "NVIDIA L4", Nodes: onNodes(nodes...)}
}

// TestPoolProposer: what is read reaches the judge, each part of it.
func TestPoolProposer(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change func(*proposeSite)
		ask    pools.PoolCandidate
		reason string
		cards  int
	}{
		"new":                {nil, newL4("n2"), pools.ReasonPoolPreparing, 1},
		"change":             {nil, pools.PoolCandidate{UID: "uid-a", Name: "a.example.com", Nodes: onNodes("n1", "n2")}, pools.ReasonPoolPreparing, 2},
		"the pools":          {nil, newL4("n1"), pools.ReasonPoolNodeTaken, 0},
		"the install object": {func(s *proposeSite) { setNested(s.install, []any{"b.example.com"}, "spec", "pools") }, newL4("n2"), pools.ReasonPoolNameTaken, 0},
		"its trust":          {func(s *proposeSite) { setNested(s.install, int64(2), "status", "untrustedGeneration") }, newL4("n2"), pools.ReasonPoolInstallUntrusted, 0},
		"no install object": {func(s *proposeSite) {
			s.fail["install"] = apierrors.NewNotFound(installGR, v1alpha1.OpenGPUaaSName)
		}, newL4("n2"), pools.ReasonPoolWaitingForInstall, 0},
		"the policy":  {func(s *proposeSite) { s.fail["policy"] = apierrors.NewNotFound(policyGR, poolguard.Policy) }, newL4("n2"), pools.ReasonPoolUnprotectedWrite, 0},
		"the binding": {func(s *proposeSite) { s.fail["binding"] = apierrors.NewNotFound(bindingGR, poolguard.Policy) }, newL4("n2"), pools.ReasonPoolUnprotectedWrite, 0},
		"the names, on the binding alone": {func(s *proposeSite) {
			s.binding.SetAnnotations(map[string]string{pools.AnnotationUsedPoolNames: `[{"name":"b.example.com","uid":"uid-gone"}]`})
		}, newL4("n2"), pools.ReasonPoolNameUsedBefore, 0},
		"the DeviceClasses": {func(s *proposeSite) {
			s.deviceClasses.Items = []resourcev1.DeviceClass{{ObjectMeta: metav1.ObjectMeta{Name: "b.example.com"}}}
		}, newL4("n2"), pools.ReasonPoolNameTaken, 0},
		"the cards": {func(s *proposeSite) { s.slices.Items = nil }, newL4("n2"), pools.ReasonPoolModelNotPublished, 0},
		"the nodes outside OpenGPUaaS": {func(s *proposeSite) {
			s.nodes.Items = []metav1.PartialObjectMetadata{{ObjectMeta: metav1.ObjectMeta{Name: "n2", Labels: map[string]string{v1alpha1.LabelManaged: v1alpha1.LabelManagedFalse}}}}
		}, newL4("n2"), pools.ReasonPoolPreparing, 0},
	} {
		s := newProposeSite(t)
		if tt.change != nil {
			tt.change(s)
		}
		got, err := s.propose(t.Context(), tt.ask)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		cards := 0
		if got.Cards != nil {
			cards = len(got.Cards.Cards)
		}
		if got.Verdict.Reason != tt.reason || cards != tt.cards {
			t.Errorf("%s: %+v with %d cards, want %s with %d", name, got.Verdict, cards, tt.reason, tt.cards)
		}
		// Gone or changed meanwhile, the protection must be seen as such.
		if i, j := slices.Index(s.reads, "pools"), slices.Index(s.reads, "policy"); i < 0 || j < i || slices.Index(s.reads, "binding") < i {
			t.Errorf("%s: read in the order %q", name, s.reads)
		}
	}
}

func setNested(u *unstructured.Unstructured, value any, fields ...string) {
	if err := unstructured.SetNestedField(u.Object, value, fields...); err != nil {
		panic(err)
	}
}

// TestPoolProposerUnread: each read that fails, or is not whole, ends without
// a verdict, in words that name neither the portal's account nor an address.
func TestPoolProposerUnread(t *testing.T) {
	t.Parallel()
	const secret = "system:serviceaccount:app:portal"
	const proxy = `Get "https://api.internal.example.com:6443/x": connection refused`
	what := map[string]string{
		"pools": "The list of the pools", "install": "The OpenGPUaaS", "policy": "The protection of the pools", "binding": "The protection of the pools",
		"deviceclasses": "The DeviceClasses", "slices": "The cards", "nodes": "The nodes outside OpenGPUaaS",
	}
	check := func(name, read string, s *proposeSite, words string) {
		t.Helper()
		got, err := s.propose(t.Context(), newL4("n2"))
		var none *pools.NoVerdictError
		if !errors.As(err, &none) || got.Good() || got.Cards != nil || got.Verdict.Reason != "" {
			t.Errorf("%s: %+v, %v, want no verdict", name, got, err)
			return
		}
		if !strings.HasPrefix(none.Why, what[read]+" cannot be read") || !strings.Contains(none.Why, words) || strings.Contains(none.Why, secret) || strings.Contains(none.Why, "internal.example.com") {
			t.Errorf("%s: %q", name, none.Why)
		}
		if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
			t.Errorf("%s: %v passes for an answer to the administrator's write", name, err)
		}
	}
	for read := range what {
		for name, answer := range map[string]struct {
			err   error
			words string
		}{
			"forbidden":         {apierrors.NewForbidden(policyGR, "x", errors.New(secret)), "Forbidden"},
			"no answer":         {errors.New(proxy), "no answer"},
			"a proxy's 404":     {apierrors.NewGenericServerResponse(http.StatusNotFound, "get", policyGR, "", "", 0, true), "NotFound"},
			"another kind gone": {apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, poolguard.Policy), "NotFound"},
		} {
			s := newProposeSite(t)
			s.fail[read] = answer.err
			check(read+", "+name, read, s, answer.words)
		}
	}
	for name, tt := range map[string]struct {
		read  string
		spoil func(*proposeSite)
	}{
		"an install object without UID":    {"install", func(s *proposeSite) { s.install.SetUID("") }},
		"another object for the install":   {"install", func(s *proposeSite) { s.install.SetKind("Status") }},
		"no install object and no error":   {"install", func(s *proposeSite) { s.install = nil }},
		"an install object of wrong shape": {"install", func(s *proposeSite) { setNested(s.install, "x", "spec", "pools") }},
		"a policy without UID":             {"policy", func(s *proposeSite) { s.policy.SetUID("") }},
		"a binding that is a policy":       {"binding", func(s *proposeSite) { s.binding.SetKind("ValidatingAdmissionPolicy") }},
		"a part of the DeviceClasses":      {"deviceclasses", func(s *proposeSite) { s.deviceClasses.Continue = "more" }},
		"DeviceClasses of a cache":         {"deviceclasses", func(s *proposeSite) { s.deviceClasses.ResourceVersion = "" }},
		"a part of the cards":              {"slices", func(s *proposeSite) { s.slices.Continue = "more" }},
		"a part of the nodes":              {"nodes", func(s *proposeSite) { s.nodes.Continue = "more" }},
		"nodes of a cache":                 {"nodes", func(s *proposeSite) { s.nodes.ResourceVersion = "" }},
		"no list of cards":                 {"slices", func(s *proposeSite) { s.slices = resourcev1.ResourceSliceList{} }},
	} {
		s := newProposeSite(t)
		tt.spoil(s)
		check(name, tt.read, s, "not complete")
	}
}

// TestUserPoolClassLister: the list is made once, with the administrator's
// token, and only a whole list of GPUPoolClasses is one.
func TestUserPoolClassLister(t *testing.T) {
	t.Parallel()
	item := func(uid string) map[string]any {
		pc := pools.NewPoolClass("a.example.com", "NVIDIA L4", onAll)
		pc.UID = "x"
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pc)
		if err != nil {
			t.Fatal(err)
		}
		obj["apiVersion"], obj["kind"] = v1alpha1.GroupVersion.String(), "GPUPoolClass"
		obj["metadata"].(map[string]any)["uid"] = uid
		return obj
	}
	list := func(kind string, meta map[string]any, items ...any) any {
		return map[string]any{"apiVersion": v1alpha1.GroupVersion.String(), "kind": kind, "metadata": meta, "items": items}
	}
	whole := map[string]any{"resourceVersion": "7"}
	for name, tt := range map[string]struct {
		code int
		body any
		ok   int
	}{
		"whole":              {200, list("GPUPoolClassList", whole, item("uid-a")), 1},
		"no pool":            {200, list("GPUPoolClassList", whole), 0},
		"a part":             {200, list("GPUPoolClassList", map[string]any{"resourceVersion": "7", "continue": "more"}, item("uid-a")), -1},
		"without version":    {200, list("GPUPoolClassList", map[string]any{}), -1},
		"another kind":       {200, list("PodList", whole), -1},
		"a pool without UID": {200, list("GPUPoolClassList", whole, item("")), -1},
		"an empty answer":    {200, map[string]any{}, -1},
		"refused":            {403, metav1.Status{Status: "Failure", Reason: metav1.StatusReasonForbidden, Code: 403}, -1},
		"sent elsewhere":     {307, map[string]any{}, -1},
	} {
		asked := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked++
			if r.Header.Get("Authorization") != "Bearer "+classToken || r.URL.Query().Get("limit") != "" {
				t.Errorf("%s: asked %s with %q", name, r.URL, r.Header)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", "/elsewhere")
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(tt.code)
			_ = json.NewEncoder(w).Encode(tt.body)
		}))
		got, err := UserPoolClassLister(&rest.Config{Host: srv.URL, BearerToken: "portals-own"}).List(t.Context(), classToken)
		srv.Close()
		if (err == nil) != (tt.ok >= 0) || len(got) != max(tt.ok, 0) || asked != 1 {
			t.Errorf("%s: %d pools, %v, asked %d times", name, len(got), err, asked)
		}
	}
	if _, err := UserPoolClassLister(&rest.Config{Host: "http://127.0.0.1:0"}).List(t.Context(), ""); !errors.Is(err, errNotSent) {
		t.Errorf("without a token: %v", err)
	}
}
