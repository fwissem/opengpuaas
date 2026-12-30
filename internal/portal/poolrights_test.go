package portal

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/operator"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// portalRights are the rights of the portal's own account on an installation of
// the operator: what the roles that it renders give, and what was asked. A fake
// alone answers every read, so a right that is missing shows on a cluster only.
type portalRights struct {
	scheme *runtime.Scheme
	// rules by namespace; "" are those of the ClusterRoles.
	rules map[string][]rbacv1.PolicyRule

	mu             sync.Mutex
	asked, refused []string
}

func newPortalRights(t *testing.T, namespace string) *portalRights {
	t.Helper()
	known := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{scheme.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(known); err != nil {
			t.Fatal(err)
		}
	}
	rendered, err := operator.Render(operator.FromSpec(v1alpha1.OpenGPUaaSSpec{Namespace: namespace}, operator.Images{}))
	if err != nil {
		t.Fatal(err)
	}
	p := &portalRights{scheme: known, rules: map[string][]rbacv1.PolicyRule{}}
	for _, u := range rendered[operator.PartRBAC] {
		var binding rbacv1.RoleBinding // a ClusterRoleBinding has the same fields
		if !strings.HasSuffix(u.GetKind(), "Binding") || runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &binding) != nil ||
			!slices.ContainsFunc(binding.Subjects, func(s rbacv1.Subject) bool { return s.Kind == "ServiceAccount" && s.Name == "opengpuaas-portal" }) {
			continue
		}
		var role rbacv1.ClusterRole
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(rendered.Find(binding.RoleRef.Kind, binding.RoleRef.Name).Object, &role); err != nil {
			t.Fatal(err)
		}
		p.rules[u.GetNamespace()] = append(p.rules[u.GetNamespace()], role.Rules...)
	}
	if len(p.rules[""]) == 0 || len(p.rules) < 2 {
		t.Fatalf("roles of the portal in %d places", len(p.rules))
	}
	return p
}

// refuse answers as the API server does when the account may not.
func (p *portalRights) refuse(verb string, obj runtime.Object, namespace, name string) error {
	gvk, err := apiutil.GVKForObject(obj, p.scheme)
	if err != nil {
		return err
	}
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	plural, _ := meta.UnsafeGuessKindToResource(gvk)
	allows := func(r rbacv1.PolicyRule) bool {
		return slices.Contains(r.APIGroups, plural.Group) && slices.Contains(r.Resources, plural.Resource) && slices.Contains(r.Verbs, verb) &&
			(len(r.ResourceNames) == 0 || slices.Contains(r.ResourceNames, name))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ask := fmt.Sprintf("%s %s %s/%s", verb, plural.Resource, namespace, name)
	p.asked = append(p.asked, ask)
	if slices.ContainsFunc(p.rules[""], allows) || namespace != "" && slices.ContainsFunc(p.rules[namespace], allows) {
		return nil
	}
	p.refused = append(p.refused, ask)
	return apierrors.NewForbidden(plural.GroupResource(), name, errNotComplete)
}

type rightsReader struct {
	client.Reader
	rights *portalRights
}

func (r rightsReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.rights.refuse("get", obj, key.Namespace, key.Name); err != nil {
		return err
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r rightsReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	var o client.ListOptions
	o.ApplyOptions(opts)
	if err := r.rights.refuse("list", list, o.Namespace, ""); err != nil {
		return err
	}
	return r.Reader.List(ctx, list, opts...)
}

type rightsKube struct {
	Kube
	reader rightsReader
}

func (k rightsKube) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return k.reader.Get(ctx, key, obj, opts...)
}

func (k rightsKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return k.reader.List(ctx, list, opts...)
}

// withPortalRights lets s read with the rights of the portal's account only.
func withPortalRights(t *testing.T, s testServer) *portalRights {
	t.Helper()
	p := newPortalRights(t, s.srv.cfg.PolicyParams.Namespace)
	s.srv.kube = rightsKube{Kube: s.srv.kube, reader: rightsReader{s.srv.kube, p}}
	s.srv.inventory.reader = rightsReader{s.srv.inventory.reader, p}
	s.srv.poolJudge.own = wholeReader{rightsReader{s.srv.poolJudge.own, p}}
	s.srv.poolWriter.own = rightsReader{s.srv.poolWriter.own, p}
	return p
}

// TestPortalRoleAllowsEveryReadOfThePoolPages: the pages of the managed pools
// read nothing that the portal's account, as the operator renders its roles, may
// not read.
func TestPortalRoleAllowsEveryReadOfThePoolPages(t *testing.T) {
	t.Parallel()
	s := managedPoolSite(t)
	p := withPortalRights(t, s)
	for path, want := range map[string]string{
		routeAdminPools:                  "Being prepared",
		"/admin/pools/pool-a":            "State Open",
		"/admin/pools/new.example.com":   "Being prepared",
		"/admin/pools/old.example.com":   "Being removed",
		"/admin/pools/a.example.com":     "Removed",
		"/admin/pools/never.example.com": "There is no managed pool of this name.",
	} {
		if text := textOf(mainContent(s.do("GET", path, "root").Body.String())); !strings.Contains(text, want) {
			t.Errorf("%s: no %q in\n%s", path, want, text)
		}
	}
	// The form, its confirmation, and the creation.
	site := newPoolSite(t)
	q := withPortalRights(t, site)
	if rec := site.do("GET", routeAdminNewPool, "root"); !strings.Contains(rec.Body.String(), newPoolCard) {
		t.Errorf("the form of a new pool:\n%s", textOf(mainContent(rec.Body.String())))
	}
	_, form, _ := askNewPool(t, site, newPoolForm())
	poolWrites(site).err, poolWrites(site).lands = context.DeadlineExceeded, true // so it is read back
	if text, _, code := askNewPool(t, site, form); code != http.StatusSeeOther {
		t.Errorf("a new pool: %d\n%s", code, text)
	}
	// The form to change its nodes, and the change.
	site = poolNodesSite(t, "node-a", "node-b")
	n := withPortalRights(t, site)
	if rec := site.do("GET", "/admin/pools/"+nodesPool, "root"); !strings.Contains(rec.Body.String(), nodesPath) {
		t.Errorf("no form to change the nodes:\n%s", textOf(mainContent(rec.Body.String())))
	}
	_, form, _ = askPool(t, site, nodesPath, nodesForm("node-b"))
	poolWrites(site).err, poolWrites(site).lands = context.DeadlineExceeded, true
	if text, _, code := askPool(t, site, nodesPath, form); code != http.StatusSeeOther {
		t.Errorf("a change of nodes: %d\n%s", code, text)
	}
	// The deletion.
	site = poolDeleteSite(t)
	d := withPortalRights(t, site)
	_, form, _ = askPool(t, site, deletePath, url.Values{})
	if text, _, code := askPool(t, site, deletePath, form); code != http.StatusSeeOther {
		t.Errorf("a deletion: %d\n%s", code, text)
	}
	if refused := slices.Concat(p.refused, q.refused, n.refused, d.refused); len(refused) > 0 {
		t.Errorf("the portal's account may not: %q", slices.Compact(slices.Sorted(slices.Values(refused))))
	}
	if !slices.Contains(q.asked, "get gpupoolclasses /"+newPoolNamed) || !slices.Contains(q.asked, "list deviceclasses /") {
		t.Errorf("the creation read only %q", q.asked)
	}
	for _, read := range []string{"get gpupoolclasses /pool-a", "get validatingadmissionpolicybindings /gpupoolclass-write-protection", "list gpupools /", "list resourceslices /"} {
		if !slices.Contains(p.asked, read) {
			t.Errorf("%q was not asked: the pages read in another way than this test sees", read)
		}
	}
}

// managedPoolSite is a server with an open pool, one being prepared that the
// running portal does not know yet, one that goes, and a removed one.
func managedPoolSite(t *testing.T) testServer {
	t.Helper()
	s, _ := newPoolServer(t, "pool-a")
	now := s.clk.Now()
	s.kube.poolClasses["pool-a"] = acceptedPool("pool-a")
	s.kube.poolClasses["new.example.com"] = poolClass("new.example.com", metav1.ConditionFalse, pools.ReasonPoolPreparing, "This pool is being prepared. This takes about five minutes.")
	going := poolClass("old.example.com", metav1.ConditionFalse, pools.ReasonPoolBeingRemoved, "1 reservation is left.")
	going.DeletionTimestamp = &metav1.Time{Time: now}
	s.kube.poolClasses[going.Name] = going
	last := reservedAssignment("team-b", "last", now.Add(-time.Hour), now.Add(time.Hour))
	last.Spec.Pool = going.Name
	s.kube.put(last)
	s.kube.gpuPools = []v1alpha1.GPUPool{*openSettings("pool-a", now), poolObject("pool-b")}
	return s
}
