package operator

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

func routeWith(host string, ingress ...any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata":   map[string]any{"name": RouteName, "namespace": DefaultNamespace},
		"spec":       map[string]any{"host": host},
	}}
	if len(ingress) > 0 {
		u.Object["status"] = map[string]any{"ingress": ingress}
	}
	return u
}

func ingressEntry(router, host, status, reason string) any {
	cond := map[string]any{"type": "Admitted", "status": status}
	if reason != "" {
		cond["reason"] = reason
		cond["message"] = "route other/claimer already exposes " + host + " and is older"
	}
	return map[string]any{"routerName": router, "host": host, "conditions": []any{cond}}
}

// TestRouteAdmission: the redirect URI is written only for a host the
// routers admitted this Route for.
func TestRouteAdmission(t *testing.T) {
	const host = "gpu-portal.apps.example.com"
	for name, c := range map[string]struct {
		route  *unstructured.Unstructured
		host   string
		ok     bool
		reason string
	}{
		"admitted":                {routeWith(host, ingressEntry("default", host, "True", "")), host, true, "Admitted"},
		"no route":                {nil, host, false, ReasonRouteNotYetAdmitted},
		"no status yet":           {routeWith(host), host, false, ReasonRouteNotYetAdmitted},
		"entry without condition": {routeWith(host, map[string]any{"routerName": "default", "host": host}), host, false, ReasonRouteNotYetAdmitted},
		"host already claimed":    {routeWith(host, ingressEntry("default", host, "False", "HostAlreadyClaimed")), host, false, "HostAlreadyClaimed"},
		// A router that admitted an earlier host says nothing of this one.
		"admitted for another host": {routeWith(host, ingressEntry("default", "old.apps.example.com", "True", "")), host, false, ReasonRouteNotYetAdmitted},
		// One shard refuses: users routed through it reach the other Route.
		"one router refuses":     {routeWith(host, ingressEntry("default", host, "True", ""), ingressEntry("shard-b", host, "False", "HostAlreadyClaimed")), host, false, "HostAlreadyClaimed"},
		"reason not a condition": {routeWith(host, ingressEntry("default", host, "False", "bad reason!")), host, false, "NotAdmitted"},
		"status Unknown":         {routeWith(host, ingressEntry("default", host, "Unknown", "Pending")), host, false, "Pending"},
	} {
		t.Run(name, func(t *testing.T) {
			ok, reason, msg := RouteAdmission(c.route, c.host)
			if ok != c.ok || reason != c.reason {
				t.Fatalf("RouteAdmission = %v, %s (%s); want %v, %s", ok, reason, msg, c.ok, c.reason)
			}
			if c.reason == "HostAlreadyClaimed" && (!strings.Contains(msg, "choose a host nobody has claimed") || !strings.Contains(msg, "already exposes")) {
				t.Errorf("message %q does not carry the router's message and the remedy", msg)
			}
		})
	}
}

// TestRouterOwnership: the redirect URI is written only when every router
// that admitted the Route keeps a host to one namespace.
func TestRouterOwnership(t *testing.T) {
	const host = "gpu-portal.apps.example.com"
	ic := func(ownership string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "operator.openshift.io/v1", "kind": "IngressController", "spec": map[string]any{}}}
		if ownership != "" {
			u.Object["spec"] = map[string]any{"routeAdmission": map[string]any{"namespaceOwnership": ownership}}
		}
		return u
	}
	controllers := map[string]*unstructured.Unstructured{
		"default": ic(""), "strict": ic("Strict"), "shared": ic("InterNamespaceAllowed"),
	}
	get := func(name string) (*unstructured.Unstructured, error) {
		if u, ok := controllers[name]; ok {
			return u, nil
		}
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "operator.openshift.io", Resource: "ingresscontrollers"}, name)
	}
	for name, c := range map[string]struct {
		route  *unstructured.Unstructured
		ok     bool
		reason string
	}{
		"default router, unset":       {routeWith(host, ingressEntry("default", host, "True", "")), true, "Admitted"},
		"Strict":                      {routeWith(host, ingressEntry("strict", host, "True", "")), true, "Admitted"},
		"InterNamespaceAllowed":       {routeWith(host, ingressEntry("shared", host, "True", "")), false, ReasonInterNamespaceAllowed},
		"one of two routers shares":   {routeWith(host, ingressEntry("default", host, "True", ""), ingressEntry("shared", host, "True", "")), false, ReasonInterNamespaceAllowed},
		"unknown router":              {routeWith(host, ingressEntry("third-party", host, "True", "")), false, ReasonRouterUnverified},
		"sharing router not admitted": {routeWith(host, ingressEntry("default", host, "True", ""), ingressEntry("shared", host, "False", "HostAlreadyClaimed")), true, "Admitted"},
		"sharing router, other host":  {routeWith(host, ingressEntry("default", host, "True", ""), ingressEntry("shared", "old.apps.example.com", "True", "")), true, "Admitted"},
	} {
		t.Run(name, func(t *testing.T) {
			ok, reason, msg := RouterOwnership(c.route, host, get)
			if ok != c.ok || reason != c.reason {
				t.Fatalf("RouterOwnership = %v, %s (%s); want %v, %s", ok, reason, msg, c.ok, c.reason)
			}
			if reason == ReasonInterNamespaceAllowed && !strings.Contains(msg, "openshift-ingress-operator/shared") {
				t.Errorf("message %q does not name the IngressController", msg)
			}
		})
	}
}

// nsKube serves an existing application namespace with its ServiceAccounts
// absent, no RoleBinding, and the workloads it holds (metadata only),
// "Kind/name" with their labels.
type nsKube struct {
	ns        corev1.Namespace
	workloads map[string]map[string]string // <Kind>/<name>, ServiceAccounts too: labels
}

func (k *nsKube) Get(_ context.Context, key client.ObjectKey, obj client.Object) error {
	if n, ok := obj.(*corev1.Namespace); ok && key.Name == k.ns.Name {
		k.ns.DeepCopyInto(n)
		return nil
	}
	if sa, ok := obj.(*corev1.ServiceAccount); ok {
		if labels, ok := k.workloads["ServiceAccount/"+key.Name]; ok {
			sa.Name, sa.Namespace, sa.Labels = key.Name, key.Namespace, labels
			return nil
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
}

func (k *nsKube) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	l, ok := list.(*metav1.PartialObjectMetadataList)
	if !ok {
		return nil // RoleBindings: none
	}
	kind := strings.TrimSuffix(l.GroupVersionKind().Kind, "List")
	for key, labels := range k.workloads {
		if kd, name, _ := strings.Cut(key, "/"); kd == kind {
			l.Items = append(l.Items, metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}})
		}
	}
	return nil
}

func (k *nsKube) Apply(context.Context, *unstructured.Unstructured) error             { return nil }
func (k *nsKube) Create(context.Context, client.Object) error                         { return nil }
func (k *nsKube) TryCreate(context.Context, client.Object) error                      { return nil }
func (k *nsKube) Delete(context.Context, client.Object, ...client.DeleteOption) error { return nil }
func (k *nsKube) Patch(context.Context, client.Object, client.Patch) error            { return nil }

// TestInstallMarker: once the namespace carries the install marker of this
// OpenGPUaaS, the operator's own ReplicaSet and Pod do not stop the
// install; without it, or with the marker of another OpenGPUaaS, any
// workload does, a Deployment with the operator's label and a rendered name
// included, and so does a ServiceAccount with a name the operator applies now or
// later, with other settings.
func TestInstallMarker(t *testing.T) {
	ctx := context.Background()
	want, err := Render(FromSpec(baseSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	managed := map[string]string{ManagedByLabel: ManagedByValue}
	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: DefaultNamespace, UID: "ns-uid", ResourceVersion: "1", Labels: map[string]string{ApplicationNamespaceLabel: "true"}}}
	cr := &v1alpha1.OpenGPUaaS{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.OpenGPUaaSName, UID: "cr-uid"}}
	accept := func(marker string, workloads map[string]map[string]string) (bool, []string) {
		t.Helper()
		n := *ns.DeepCopy()
		if marker != "" {
			n.Annotations = map[string]string{InstallMarkerAnnotation: marker}
		}
		r := &Reconciler{Kube: &nsKube{ns: n, workloads: workloads}}
		c := cr.DeepCopy()
		ok, _, err := r.acceptNamespace(ctx, c, DefaultNamespace, want)
		if err != nil {
			t.Fatal(err)
		}
		return ok, c.Status.UnexpectedServiceAccountUse
	}
	own := map[string]map[string]string{
		"Deployment/" + PortalDeployment:                managed,
		"ReplicaSet/" + PortalDeployment + "-7d9f8b6c5": managed,
		"Pod/" + PortalDeployment + "-7d9f8b6c5-x2k4q":  {"app": "opengpuaas-portal"},
	}
	if ok, use := accept("cr-uid", own); !ok || len(use) != 0 {
		t.Errorf("with the marker, the operator's own workloads stop the install: %v", use)
	}
	planted := map[string]map[string]string{"Deployment/" + PortalDeployment: managed}
	if ok, use := accept("", planted); ok || !slices.Equal(use, []string{"Deployment/" + PortalDeployment}) {
		t.Errorf("without the marker, a labelled Deployment with a rendered name: accepted %v, %v", ok, use)
	}
	if ok, use := accept("another-uid", planted); ok || !slices.Equal(use, []string{"Deployment/" + PortalDeployment}) {
		t.Errorf("with another OpenGPUaaS's marker: accepted %v, %v", ok, use)
	}
	for _, name := range []string{ControllerSA, PortalSA, "opengpuaas-proxy", MetricsScraperSA, OpenShiftAIName} {
		sa := "ServiceAccount/" + name
		for _, marker := range []string{"", "another-uid"} {
			if ok, use := accept(marker, map[string]map[string]string{sa: managed}); ok || !slices.Equal(use, []string{sa}) {
				t.Errorf("marker %q, labelled %s: accepted %v, %v", marker, sa, ok, use)
			}
		}
		if ok, use := accept("cr-uid", map[string]map[string]string{sa: managed}); !ok || len(use) != 0 {
			t.Errorf("with the marker, the operator's own %s stops the install: %v", sa, use)
		}
		if !slices.Contains(want.Names("ServiceAccount"), name) {
			continue // applied later, by its own step, which looks at the label
		}
		if ok, use := accept("cr-uid", map[string]map[string]string{sa: nil}); ok || !slices.Equal(use, []string{sa}) {
			t.Errorf("with the marker, unlabelled %s: accepted %v, %v", sa, ok, use)
		}
	}
	rc := map[string]map[string]string{"ReplicationController/old": nil}
	if ok, use := accept("", rc); ok || !slices.Equal(use, []string{"ReplicationController/old"}) {
		t.Errorf("a ReplicationController: accepted %v, %v", ok, use)
	}
	for _, kind := range WorkloadKinds {
		name := kind.Kind + "/idle"
		if ok, use := accept("", map[string]map[string]string{name: nil}); ok || !slices.Equal(use, []string{name}) {
			t.Errorf("%s without any running pod: accepted %v, %v", name, ok, use)
		}
	}
	if ok, _ := accept("", nil); !ok {
		t.Error("an empty marked namespace refused")
	}
}

// TestSettleFenceLogsAFailingProtectOnce: with no OpenGPUaaS no condition
// reports a write protection that cannot be applied, so the log must, once
// per distinct message and not once per retry.
func TestSettleFenceLogsAFailingProtectOnce(t *testing.T) {
	var buf bytes.Buffer
	ctx, cancel := context.WithTimeout(logr.NewContext(context.Background(), logr.FromSlogHandler(slog.NewTextHandler(&buf, nil))), 300*time.Millisecond)
	defer cancel()
	r := &Reconciler{Kube: &memKube{applyErr: errors.New("policy refused")}, SettleRetry: 10 * time.Millisecond}
	if err := r.SettleFence(ctx); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(buf.String(), "level=ERROR"); n != 1 {
		t.Fatalf("the error was logged %d times, want once: %s", n, buf.String())
	}
}

type adoptionKube struct {
	nsKube
	binding *rbacv1.RoleBinding
	fail    string
	err     error
}

func (k *adoptionKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if new(client.ListOptions).ApplyOptions(opts).Namespace != k.ns.Name {
		return errors.New("list outside application namespace")
	}
	switch l := list.(type) {
	case *rbacv1.RoleBindingList:
		if k.binding != nil {
			l.Items = []rbacv1.RoleBinding{*k.binding}
		}
	case *metav1.PartialObjectMetadataList:
		if l.GroupVersionKind().Kind == k.fail+"List" {
			return k.err
		}
	}
	return k.nsKube.List(ctx, list, opts...)
}

func TestAdoptionAccess(t *testing.T) {
	const app = "custom-app"
	const op = "custom-operator"
	const grant = "opengpuaas-operator-adoption"
	k := &adoptionKube{}
	k.ns.Name = app
	k.ns.UID = "old"
	k.ns.ResourceVersion = "42"
	k.ns.Labels = map[string]string{ApplicationNamespaceLabel: "true"}
	r := &Reconciler{Kube: k, OperatorNamespace: op}
	settings := FromSpec(baseSpec(), Images{})
	settings.Namespace = app
	want, err := Render(settings)
	if err != nil {
		t.Fatal(err)
	}
	cr := &v1alpha1.OpenGPUaaS{}
	cr.UID = "current"
	ctx := t.Context()
	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: grant, Namespace: app}, RoleRef: rbacv1.RoleRef{Kind: "Role", Name: grant, APIGroup: rbacv1.GroupName}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: op, Name: "opengpuaas-operator"}}}
	k.workloads = map[string]map[string]string{"Pod/planted": nil}
	for i, kind := range []string{"Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "CronJob"} {
		if i == 3 {
			k.binding = rb
		}
		k.fail = kind
		k.err = apierrors.NewForbidden(schema.GroupResource{}, "", errors.New("denied"))
		ok, res, err := r.acceptNamespace(ctx, cr, app, want)
		c := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartNamespace))
		if ok || err != nil || res.RequeueAfter != 30*time.Second || c == nil || c.Reason != "AdoptionAccessRequired" || c.Status != metav1.ConditionFalse {
			t.Errorf("%s refusal: %v %+v %v %+v", kind, ok, res, err, c)
			continue
		}
		if !slices.Equal(cr.Status.UnexpectedServiceAccountUse, []string{"Pod/planted"}) || !strings.Contains(c.Message, "Pod/planted") {
			t.Errorf("lost planted pod on %s denial", kind)
		}
		for _, part := range []string{"oc -n custom-app create role " + grant + " --verb=list --resource=deployments.apps,replicasets.apps,statefulsets.apps,daemonsets.apps,jobs.batch,cronjobs.batch", "oc -n custom-app create rolebinding " + grant + " --role=" + grant + " --serviceaccount=custom-operator:opengpuaas-operator", "only the missing", "all RoleBindings", "other names", "Stop after any error", "Verify the Role before", "binding already exists"} {
			if !strings.Contains(c.Message, part) {
				t.Errorf("missing %q in %s", part, c.Message)
			}
		}
	}
	for _, invalid := range []string{"", app, "invalid;echo"} {
		r.OperatorNamespace = invalid
		k.binding = nil
		if ok, _, err := r.acceptNamespace(ctx, cr, app, want); ok || err == nil {
			t.Errorf("offered grant for unsafe operator namespace %q", invalid)
		}
	}
	r.OperatorNamespace = op
	k.binding = rb
	k.workloads = nil
	for _, gvk := range WorkloadKinds {
		k.fail = gvk.Kind
		k.err = apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, app)
		if _, err := r.workloads(ctx, app); err == nil {
			t.Errorf("%s skipped namespace failure", k.fail)
		}
		k.err = &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}
		if _, err := r.workloads(ctx, app); (err == nil) != (k.fail == "DeploymentConfig") {
			t.Errorf("%s discovery failure: %v", k.fail, err)
		}
	}
	k.fail = ""
	if ok, _, err := r.acceptNamespace(ctx, cr, app, want); !ok || err != nil {
		t.Fatalf("exact binding: %v %+v", err, cr.Status)
	}
	ns := want.Find("Namespace", app)
	if ns.GetUID() != k.ns.UID || ns.GetResourceVersion() != k.ns.ResourceVersion {
		t.Error("namespace write is not conditional")
	}
	for name, change := range map[string]func(*rbacv1.RoleBinding){
		"extra":         func(b *rbacv1.RoleBinding) { b.Subjects = append(b.Subjects, b.Subjects[0]) },
		"group":         func(b *rbacv1.RoleBinding) { b.Subjects[0].Kind = "Group" },
		"subject group": func(b *rbacv1.RoleBinding) { b.Subjects[0].APIGroup = rbacv1.GroupName },
		"namespace":     func(b *rbacv1.RoleBinding) { b.Subjects[0].Namespace = app },
		"account":       func(b *rbacv1.RoleBinding) { b.Subjects[0].Name = "other" },
		"cluster":       func(b *rbacv1.RoleBinding) { b.RoleRef.Kind = "ClusterRole" },
		"role":          func(b *rbacv1.RoleBinding) { b.RoleRef.Name = "other" },
		"group ref":     func(b *rbacv1.RoleBinding) { b.RoleRef.APIGroup = "other" },
		"name":          func(b *rbacv1.RoleBinding) { b.Name = "other" },
		"terminating":   func(b *rbacv1.RoleBinding) { now := metav1.Now(); b.DeletionTimestamp = &now },
	} {
		k.binding = rb.DeepCopy()
		change(k.binding)

		if ok, _, err := r.acceptNamespace(ctx, cr, app, want); ok || err != nil || len(cr.Status.UnexpectedRoleBindings) != 1 {
			t.Errorf("bad binding %s: %v %v", name, ok, err)
		}
		if c := meta.FindStatusCondition(cr.Status.Conditions, ConditionFor(PartNamespace)); name != "name" && (c == nil || !strings.Contains(c.Message, "custom-operator:opengpuaas-operator")) {
			t.Errorf("missing expected subject for %s", name)
		}
	}
}

type creatingNamespace struct {
	nsKube
	collision bool
}

func (k *creatingNamespace) Create(_ context.Context, obj client.Object) error {
	if k.collision {
		return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "namespaces"}, obj.GetName())
	}
	obj.SetUID("server-uid")
	obj.SetResourceVersion("12")
	return nil
}

func TestAdoptionCreate(t *testing.T) {
	want, err := Render(FromSpec(baseSpec(), Images{}))
	if err != nil {
		t.Fatal(err)
	}
	k := &creatingNamespace{collision: true}
	r := &Reconciler{Kube: k}
	cr := &v1alpha1.OpenGPUaaS{}
	cr.UID = "current"
	ns := want.Find("Namespace", DefaultNamespace)
	ns.SetAnnotations(map[string]string{InstallMarkerAnnotation: string(cr.UID)})
	if ok, res, err := r.acceptNamespace(t.Context(), cr, DefaultNamespace, want); ok || err != nil || res.RequeueAfter <= 0 || ns.GetUID() != "" {
		t.Fatalf("create collision: %v %+v %v", ok, res, err)
	}
	k.collision = false
	if ok, _, err := r.acceptNamespace(t.Context(), cr, DefaultNamespace, want); !ok || err != nil || ns.GetUID() != "server-uid" || ns.GetResourceVersion() != "12" {
		t.Fatalf("create response: %v %v %s %s", ok, err, ns.GetUID(), ns.GetResourceVersion())
	}
}

func TestAdoptionGuide(t *testing.T) {
	raw, err := os.ReadFile("../../docs/install.md")
	if err != nil {
		t.Fatal(err)
	}
	_, step, ok := strings.Cut(string(raw), "### 3. The namespace and the two Secrets")
	if !ok {
		t.Fatal("missing OLM grant instructions")
	}
	step, _, _ = strings.Cut(step, "Every value of the private overlay")
	for _, bad := range []string{"APP_NS=opengpuaas", "OP_NS=opengpuaas", "oc -n opengpuaas ", "oc create namespace opengpuaas"} {
		if strings.Contains(step, bad) {
			t.Errorf("overrides verified target: %s", bad)
		}
	}
	for _, part := range []string{"oc create namespace \"$APP_NS\"", "oc label namespace \"$APP_NS\"", "all RoleBindings", "other names", "Stop after any error", "namespace: <verified-application-namespace>", "oc auth can-i list", "--as-group=system:serviceaccounts", "--as-group=system:authenticated", "oc -n \"$APP_NS\" get pods,replicationcontrollers"} {
		if !strings.Contains(step, part) {
			t.Errorf("missing safety step %q", part)
		}
	}
	if !strings.Contains(string(raw), "oc -n \"$APP_NS\" delete rolebinding opengpuaas-operator-adoption") {
		t.Error("missing revocation command")
	}
	if strings.Count(step, "oc -n \"$APP_NS\"") < 6 {
		t.Error("use the verified application namespace throughout")
	}
}
