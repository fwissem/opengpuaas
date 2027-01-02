package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/quota"
	"github.com/fwissem/opengpuaas/internal/reservation"
	"github.com/fwissem/opengpuaas/internal/teams"
)

var gaResource = schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gpureservations"}

// fakeKube is the API behind the pages: namespaces, assignments and
// the policy parameters, with the writes recorded and errors injectable.
type fakeKube struct {
	mu          sync.Mutex
	namespaces  map[string]*corev1.Namespace
	assignments map[string]*v1alpha1.GPUReservation
	params      *corev1.ConfigMap
	createErr   error
	deleteErr   error
	patchErr    error
	created     []*v1alpha1.GPUReservation
	deleted     []client.DeleteOptions
	patches     []string
	uids        int
	// afterGet, when set, runs once after a Get of an assignment, with the
	// lock held: it stands for a change made between the handler's read and
	// its write.
	afterGet func(stored *v1alpha1.GPUReservation)
	// nsGetErr fails the Get of a Namespace.
	nsGetErr error

	// For the Admin view (admin_test.go).
	events    []corev1.Event
	eventsErr error
	// reservationsListErr fails the list of the reservations.
	reservationsListErr error
	recorded            []*corev1.Event
	listOpts            []*client.ListOptions
	// listKinds counts the lists by Go type and namespace ("" for all).
	listKinds map[string]int
	// listErrs makes the lists of a Go type ("%T" of the list) fail.
	listErrs map[string]error
	// onList, when set before the test starts goroutines, runs at the start
	// of every List, before the lock: a test holds lists there.
	onList func()
	// gets counts the Get calls, of any kind; paramGets those of the
	// policy parameters.
	gets      int
	paramGets int
	// paramsFailFrom, when set, makes the Get of the policy parameters fail from the nth on.
	paramsFailFrom int
	// nsPatches are the namespace patches the portal made: it makes none.
	nsPatches []string
	// gpuTeams are the GPUTeam objects (none: every team switched on).
	gpuTeams []v1alpha1.GPUTeam
	// For the Admin view's Pools and Teams writes (admin_write_fake_test.go).
	gpuPools []v1alpha1.GPUPool
	// poolGetErr fails the Get of a GPUPool.
	poolGetErr error
	updateErr  error
	// poolClasses are the GPUPoolClasses by name, poolGuard the policy that
	// guards them and its binding, by kind; poolClassErr and poolGuardErr fail
	// their reads.
	poolClasses                map[string]*v1alpha1.GPUPoolClass
	poolGuard                  map[string]*unstructured.Unstructured
	poolClassErr, poolGuardErr error
	// writes are the spec writes made, "create GPUTeam/name" or "update GPUPool/name".
	writes []string
	// fence and fenceBinding are namespace-label-fence as deploy/base ships
	// it; fenceMissing makes both absent.
	fence        *admissionregistrationv1.ValidatingAdmissionPolicy
	fenceBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	fenceMissing bool
	// writeProtection and its binding are the operator's
	// opengpuaas-write-protection, as it matches the OpenGPUaaS;
	// writeProtectionMissing makes both absent (a Kustomize install).
	writeProtection        *admissionregistrationv1.ValidatingAdmissionPolicy
	writeProtectionBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	writeProtectionMissing bool
	// histories are the usage histories by namespace/name; historyGets the
	// keys of their Gets, in the order they reached the fake; historyErr
	// fails them. A history Get waits historyPause outside the lock, so that
	// concurrent Gets overlap; historyInFlight and historyMaxInFlight count
	// them.
	histories          map[string]*v1alpha1.GPUUsageHistory
	historyGets        []string
	historyErr         error
	historyPause       time.Duration
	historyInFlight    int
	historyMaxInFlight int
	// poolHistories are the pool histories by name; poolHistoryGets the
	// names of their Gets, in order; poolHistoryErr fails them.
	poolHistories   map[string]*v1alpha1.GPUPoolHistory
	poolHistoryGets []string
	poolHistoryErr  error
	// nodeLabels are the nodes a list of node metadata returns, by name.
	nodeLabels map[string]map[string]string
	// nodes are the whole nodes a list of nodes returns, in pages of o.Limit.
	nodes []corev1.Node
}

// pageOf are the start and end of the page o asks of n objects, and the token
// of the next, the index it starts at.
func pageOf(o *client.ListOptions, n int) (start, end int, next string) {
	start, _ = strconv.Atoi(o.Continue)
	end = n
	if o.Limit > 0 && int64(end-start) > o.Limit {
		end = start + int(o.Limit)
		next = strconv.Itoa(end)
	}
	return start, end, next
}

// getHistory is Get for a usage history: the pause outside the lock (the
// overlap of concurrent Gets), then the stored object.
func (k *fakeKube) getHistory(key client.ObjectKey, o *v1alpha1.GPUUsageHistory) error {
	k.mu.Lock()
	k.gets++
	k.historyGets = append(k.historyGets, key.String())
	k.historyInFlight++
	k.historyMaxInFlight = max(k.historyMaxInFlight, k.historyInFlight)
	pause := k.historyPause
	k.mu.Unlock()
	time.Sleep(pause)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.historyInFlight--
	if k.historyErr != nil {
		return k.historyErr
	}
	h, ok := k.histories[key.String()]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gpuusagehistories"}, key.Name)
	}
	*o = *h.DeepCopy()
	return nil
}

// newUID returns a UID of the form the API server gives.
func (k *fakeKube) newUID() types.UID {
	k.uids++
	return types.UID(fmt.Sprintf("00000000-0000-4000-8000-%012d", k.uids))
}

// get returns the stored assignment, or nil.
func (k *fakeKube) get(ns, name string) *v1alpha1.GPUReservation {
	k.mu.Lock()
	defer k.mu.Unlock()
	if a, ok := k.assignments[ns+"/"+name]; ok {
		return a.DeepCopy()
	}
	return nil
}

// newFakeKube: team-a, team-b and team-c each in its own team, other without one.
// (The sizes the controller publishes for pool-a, 20Gi and 80Gi, are in its
// GPUPool, which the inventory reads: newInvReader.)
func newFakeKube() *fakeKube {
	k := &fakeKube{namespaces: map[string]*corev1.Namespace{}, assignments: map[string]*v1alpha1.GPUReservation{}}
	for _, n := range []string{"team-a", "team-b", "team-c"} {
		k.namespaces[n] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n, Labels: teamed(n)}}
	}
	k.namespaces["other"] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}}
	for _, n := range k.namespaces {
		n.UID, n.ResourceVersion = k.newUID(), "1"
	}
	k.params = &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "opengpuaas", Name: "opengpuaas-policy-params"},
		// premium has no Timed durations: the Settings page shows it "not configured".
		Data: map[string]string{"pools": "pool-a,pool-b", teams.ParamTeamLabel: teams.DefaultTeamKey,
			teams.ParamLevelLabel: teams.DefaultLevelKey, teams.ParamLevels: "default,gold,premium",
			"timedDefault.default": "24h", "timedMaximum.default": "168h",
			"timedDefault.gold": "12h", "timedMaximum.gold": "12h"},
	}
	k.fence = &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: fencePolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"namespaces", "nodes"}},
			}}},
		}}}
	k.fenceBinding = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: fencePolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: fencePolicy,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}}}
	k.writeProtection = &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: writeProtectionPolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{RuleWithOperations: admissionregistrationv1.RuleWithOperations{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete},
				Rule:       admissionregistrationv1.Rule{APIGroups: []string{"opengpuaas.io"}, APIVersions: []string{"*"}, Resources: []string{"opengpuaas", "opengpuaas/*"}},
			}}},
		}}}
	k.writeProtectionBinding = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: writeProtectionPolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: writeProtectionPolicy,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}}}
	return k
}

func (k *fakeKube) put(a *v1alpha1.GPUReservation) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if a.UID == "" {
		a.UID = k.newUID()
	}
	if a.ResourceVersion == "" {
		a.ResourceVersion = "1"
	}
	if a.Generation == 0 {
		a.Generation = 1
	}
	k.assignments[a.Namespace+"/"+a.Name] = a.DeepCopy()
}

func (k *fakeKube) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if h, ok := obj.(*v1alpha1.GPUUsageHistory); ok {
		return k.getHistory(key, h)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gets++
	switch o := obj.(type) {
	case *corev1.Namespace:
		if k.nsGetErr != nil {
			return k.nsGetErr
		}
		n, ok := k.namespaces[key.Name]
		if !ok {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, key.Name)
		}
		*o = *n.DeepCopy()
	case *corev1.ConfigMap:
		k.paramGets++
		if k.paramsFailFrom > 0 && k.paramGets >= k.paramsFailFrom {
			return errors.New("the policy parameters cannot be read")
		}
		if k.params == nil || key.Name != k.params.Name || key.Namespace != k.params.Namespace {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
		}
		*o = *k.params.DeepCopy()
	case *v1alpha1.GPUPool, *v1alpha1.GPUTeam, *v1alpha1.GPUPoolClass, *unstructured.Unstructured:
		return k.getCluster(key, obj)
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		switch {
		case key.Name == poolguard.Policy:
			return k.typedPoolGuard(key, "ValidatingAdmissionPolicy", o)
		case key.Name == writeProtectionPolicy && !k.writeProtectionMissing:
			*o = *k.writeProtection.DeepCopy()
		case k.fenceMissing || k.fence == nil || key.Name != k.fence.Name:
			return apierrors.NewNotFound(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}, key.Name)
		default:
			*o = *k.fence.DeepCopy()
		}
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		switch {
		case key.Name == poolguard.Policy:
			return k.typedPoolGuard(key, "ValidatingAdmissionPolicyBinding", o)
		case key.Name == writeProtectionPolicy && !k.writeProtectionMissing:
			*o = *k.writeProtectionBinding.DeepCopy()
		case k.fenceMissing || k.fenceBinding == nil || key.Name != k.fenceBinding.Name:
			return apierrors.NewNotFound(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicybindings"}, key.Name)
		default:
			*o = *k.fenceBinding.DeepCopy()
		}
	case *v1alpha1.GPUReservation:
		a, ok := k.assignments[key.Namespace+"/"+key.Name]
		if !ok {
			return apierrors.NewNotFound(gaResource, key.Name)
		}
		*o = *a.DeepCopy()
		if hook := k.afterGet; hook != nil {
			k.afterGet = nil
			hook(a)
		}
	case *v1alpha1.GPUPoolHistory:
		k.poolHistoryGets = append(k.poolHistoryGets, key.Name)
		if k.poolHistoryErr != nil {
			return k.poolHistoryErr
		}
		h, ok := k.poolHistories[key.Name]
		if !ok || key.Namespace != "" {
			return apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gpupoolhistories"}, key.Name)
		}
		*o = *h.DeepCopy()
	default:
		return fmt.Errorf("unexpected get of %T", obj)
	}
	return nil
}

func (k *fakeKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if k.onList != nil {
		k.onList()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	o := (&client.ListOptions{}).ApplyOptions(opts)
	k.listOpts = append(k.listOpts, o)
	if k.listKinds == nil {
		k.listKinds = map[string]int{}
	}
	k.listKinds[fmt.Sprintf("%T/%s", list, o.Namespace)]++
	if err := k.listErrs[fmt.Sprintf("%T", list)]; err != nil {
		return err
	}
	switch l := list.(type) {
	case *v1alpha1.GPUReservationList:
		if k.reservationsListErr != nil {
			return k.reservationsListErr
		}
		l.Items = nil
		for _, a := range k.assignments {
			if o.Namespace == "" || a.Namespace == o.Namespace {
				l.Items = append(l.Items, *a.DeepCopy())
			}
		}
	case *corev1.NamespaceList:
		l.Items = nil
		for _, n := range k.namespaces {
			l.Items = append(l.Items, *n.DeepCopy())
		}
	case *metav1.PartialObjectMetadataList:
		l.Items = nil
		if l.GroupVersionKind().Kind == "NodeList" {
			for n, labels := range k.nodeLabels {
				if o.LabelSelector == nil || o.LabelSelector.Matches(labelSet(labels)) {
					l.Items = append(l.Items, metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: n, Labels: labels}})
				}
			}
			return nil
		}
		if l.GroupVersionKind().Kind != "NamespaceList" {
			return fmt.Errorf("unexpected metadata list of %s", l.GroupVersionKind())
		}
		for _, n := range k.namespaces {
			if o.LabelSelector == nil || o.LabelSelector.Matches(labelSet(n.Labels)) {
				l.Items = append(l.Items, metav1.PartialObjectMetadata{ObjectMeta: *n.ObjectMeta.DeepCopy()})
			}
		}
	case *v1alpha1.GPUPoolList:
		l.Items = nil
		for i := range k.gpuPools {
			l.Items = append(l.Items, *k.gpuPools[i].DeepCopy())
		}
	case *v1alpha1.GPUTeamList:
		l.Items = nil
		for i := range k.gpuTeams {
			l.Items = append(l.Items, *k.gpuTeams[i].DeepCopy())
		}
	case *corev1.EventList:
		if k.eventsErr != nil {
			return k.eventsErr
		}
		events := k.events
		if o.Namespace != "" {
			events = nil
			for _, e := range k.events {
				if e.Namespace == o.Namespace {
					events = append(events, e)
				}
			}
		}
		// A list by source is selected as the API server does; the others get
		// every event, so that their handlers show what they leave out.
		if sel := o.FieldSelector; sel != nil {
			if _, bySource := sel.RequiresExactMatch("source"); bySource {
				events = slices.DeleteFunc(slices.Clone(events), func(e corev1.Event) bool {
					return !sel.Matches(fields.Set{"involvedObject.kind": e.InvolvedObject.Kind, "type": e.Type, "source": e.Source.Component})
				})
			}
		}
		start, end, next := pageOf(o, len(events))
		l.Continue = next
		l.Items = nil
		for _, e := range events[start:end] {
			l.Items = append(l.Items, *e.DeepCopy())
		}
	case *corev1.NodeList:
		start, end, next := pageOf(o, len(k.nodes))
		l.Continue, l.Items = next, nil
		for i := range k.nodes[start:end] {
			l.Items = append(l.Items, *k.nodes[start+i].DeepCopy())
		}
	case *v1alpha1.GPUUsageRecordList:
		// No billing record: the billing tests use billing.Memory.
		l.Items = nil
	default:
		return fmt.Errorf("unexpected list of %T", list)
	}
	return nil
}

func (k *fakeKube) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if ev, ok := obj.(*corev1.Event); ok {
		// As the API server validates an event: it lives in its object's namespace,
		// and an object that has none (cluster-scoped) has it in default or kube-system.
		switch in := ev.InvolvedObject.Namespace; {
		case in != "" && in != ev.Namespace:
			return apierrors.NewInvalid(schema.GroupKind{Kind: "Event"}, ev.Name, field.ErrorList{field.Invalid(field.NewPath("involvedObject", "namespace"), in, "does not match event.namespace")})
		case in == "" && ev.Namespace != metav1.NamespaceDefault && ev.Namespace != metav1.NamespaceSystem:
			return apierrors.NewInvalid(schema.GroupKind{Kind: "Event"}, ev.Name, field.ErrorList{field.Invalid(field.NewPath("involvedObject", "namespace"), in, "not set: the event of a cluster-scoped object lives in default or kube-system")})
		}
		k.recorded = append(k.recorded, ev.DeepCopy())
		return nil
	}
	if t, ok := obj.(*v1alpha1.GPUTeam); ok {
		return k.createTeam(t)
	}
	if k.createErr != nil {
		return k.createErr
	}
	a, ok := obj.(*v1alpha1.GPUReservation)
	if !ok {
		return fmt.Errorf("unexpected create of %T", obj)
	}
	if _, exists := k.assignments[a.Namespace+"/"+a.Name]; exists {
		return apierrors.NewAlreadyExists(gaResource, a.Name)
	}
	k.created = append(k.created, a.DeepCopy())
	k.assignments[a.Namespace+"/"+a.Name] = a.DeepCopy()
	return nil
}

func (k *fakeKube) Delete(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.deleteErr != nil {
		return k.deleteErr
	}
	key := obj.GetNamespace() + "/" + obj.GetName()
	stored, ok := k.assignments[key]
	if !ok {
		return apierrors.NewNotFound(gaResource, obj.GetName())
	}
	o := client.DeleteOptions{}
	o.ApplyOptions(opts)
	// As the API server: a UID precondition must match the stored object.
	if o.Preconditions != nil && o.Preconditions.UID != nil && *o.Preconditions.UID != stored.UID {
		return apierrors.NewConflict(gaResource, obj.GetName(), errors.New("the UID in the precondition does not match"))
	}
	if o.Preconditions != nil && o.Preconditions.ResourceVersion != nil && *o.Preconditions.ResourceVersion != stored.ResourceVersion {
		return apierrors.NewConflict(gaResource, obj.GetName(), errors.New("the resourceVersion in the precondition does not match"))
	}
	k.deleted = append(k.deleted, o)
	delete(k.assignments, key)
	return nil
}

func (k *fakeKube) Patch(_ context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if n, ok := obj.(*corev1.Namespace); ok {
		return k.patchNamespace(n, patch, opts)
	}
	if k.patchErr != nil {
		return k.patchErr
	}
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	a, ok := obj.(*v1alpha1.GPUReservation)
	if !ok {
		return fmt.Errorf("unexpected patch of %T", obj)
	}
	stored, ok := k.assignments[a.Namespace+"/"+a.Name]
	if !ok {
		return apierrors.NewNotFound(gaResource, a.Name)
	}
	// As the API server: the resourceVersion in a patch must be the
	// stored one.
	var p struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	if p.Metadata.ResourceVersion != "" && p.Metadata.ResourceVersion != stored.ResourceVersion {
		return apierrors.NewConflict(gaResource, a.Name, errors.New("the object has been modified"))
	}
	k.patches = append(k.patches, string(data))
	next := a.DeepCopy()
	rv, _ := strconv.Atoi(stored.ResourceVersion)
	next.ResourceVersion = strconv.Itoa(rv + 1)
	k.assignments[a.Namespace+"/"+a.Name] = next
	return nil
}

// postForm sends a form to path as user, with the CSRF cookie and token of
// that user (tok "" sends none), from the public origin. extra are header
// name and value pairs that replace those set, or delete them when the value
// is empty.
func (s testServer) postForm(t *testing.T, path, user string, values url.Values, withCSRF bool, extra ...string) *httptest.ResponseRecorder {
	t.Helper()
	token := map[string]string{"alice": tokenAlice, "root": tokenRoot, "mallory": tokenMallory}[user]
	form := url.Values{}
	for k, v := range values {
		form[k] = v
	}
	var cookie *http.Cookie
	if withCSRF {
		var tok string
		cookie, tok = csrfFor(t, s, token)
		form.Set(auth.CSRFFieldName, tok)
	}
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set(auth.DefaultTokenHeader, token)
	// As a browser on the portal's page does.
	r.Header.Set("Origin", testPublicURL)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] == "" {
			r.Header.Del(extra[i])
			continue
		}
		r.Header.Set(extra[i], extra[i+1])
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

func assignForm(ns, pool, size, duration, name string) url.Values {
	return url.Values{fieldNamespace: {ns}, fieldPool: {pool}, fieldSize: {size}, fieldDuration: {duration}, fieldName: {name}}
}

func TestAssignFormOffersTheTeamsPools(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do("GET", "/assign", "alice")
	if rec.Code != 200 {
		t.Fatalf("GET /assign: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// Only the writable namespace, chosen since it is the only one; the
	// read-only and the invisible ones are not offered.
	if !strings.Contains(body, `<input type="hidden" name="namespace" value="team-b">`) {
		t.Errorf("team-b not offered and chosen:\n%s", body)
	}
	for _, bad := range []string{`value="team-c"`, `value="team-a"`, `value="other"`} {
		if strings.Contains(body, bad) {
			t.Errorf("the form offers %s", bad)
		}
	}
	// Both pools are default and open to the team: the rows of both are
	// offered in the one list (F9 PR 3).
	for _, pool := range []string{"pool-a", "pool-b"} {
		if r := offeredRows(t, body, pool); r == "" || strings.Count(r, " disabled>") == strings.Count(r, "<option") {
			t.Errorf("%s is not offered: %s", pool, r)
		}
	}
	body = s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	// The published sizes, with the inventory's free counts.
	// 7k5: the duration in days, the level's default (24h) and maximum (168h).
	// An 80 GB device on an 80 GB card is the whole card (decision 42).
	for _, want := range []string{`<option value="pool-a/20Gi" selected>SIM-A 80` + nb + `GB - 20` + nb + `GB slice - `, `<option value="pool-a/80Gi">SIM-A 80` + nb + `GB - 1 whole card - `,
		`name="csrf_token" value="`, `action="/assign"`, `name="days" value="1"`, `<span class="label">1-7 days</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("form lacks %q", want)
		}
	}
	if strings.Contains(noPortalScript(body), "<script") {
		t.Error("the form has a script")
	}
	if len(rec.Result().Cookies()) == 0 {
		t.Error("no CSRF cookie set with the form")
	}

	// A namespace that is not one of hers.
	body = s.do("GET", "/assign?namespace=team-a", "alice").Body.String()
	if !strings.Contains(body, "Choose one of your namespaces.") || strings.Contains(mainContent(body), `method="post"`) {
		t.Errorf("team-a chosen:\n%s", body)
	}
}

// TestAssignSizesFromGPUPool: the sizes offered are those of the pool's
// GPUPool status, what admission accepts, with the inventory's free counts,
// even when the inventory has more. A GPUPool whose pool is not in the
// install list is never offered.
func TestAssignSizesFromGPUPool(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", true, "80Gi"), gpuPool("pool-z", true, "10Gi")}
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	if !strings.Contains(body, `<option value="pool-a/80Gi" selected>SIM-A 80`+nb+`GB - 1 whole card - `) || strings.Contains(body, `<option value="pool-a/20Gi"`) {
		t.Errorf("want 80Gi only, from the GPUPool status:\n%s", body)
	}
	// pool-b has no GPUPool here: only its sizes are said not published.
	if note := textOf(regexp.MustCompile(`<p class="muted">Sizes of [^<]* are not known yet[^<]*</p>`).FindString(body)); note == "" || strings.Contains(note, "SIM-A") {
		t.Errorf("the sizes of the GPUPool status are shown as not published: %q", note)
	}
	if strings.Contains(body, "pool-z") {
		t.Error("a GPUPool whose pool is not listed is offered")
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "offers only: 80"+nb+"GB.") || strings.Contains(rec.Body.String(), "pool pool-a offers") {
		t.Errorf("20Gi on pool-a: %d\n%s", rec.Code, rec.Body.String())
	}
	if n := len(s.kube.created); n != 0 {
		t.Errorf("%d assignments created", n)
	}
	if v, err := s.srv.inventory.View(context.Background(), false); err != nil || len(v.Pools) != 2 {
		t.Errorf("inventory = %+v, %v; want the two listed pools only", v, err)
	}
}

// TestAssignPoolSwitchedOff: a pool switched off by an administrator is
// listed, marked off with the reason, and cannot be chosen (O9).
func TestAssignPoolSwitchedOff(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", false, "20Gi", "80Gi"), gpuPool("pool-b", false)}
	off := "SIM-A 80" + nb + "GB: switched off by an administrator."
	body := s.do("GET", "/assign?namespace=team-b", "alice").Body.String()
	if !strings.Contains(body, `<li class="muted">SIM-A 80`+nb+`GB - Switched off</li>`) || !strings.Contains(body, off) {
		t.Errorf("pool-a not marked off:\n%s", body)
	}
	if strings.Contains(mainContent(body), `method="post"`) {
		t.Error("a request form is offered for a pool switched off")
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), off) {
		t.Errorf("request on pool-a: %d\n%s", rec.Code, rec.Body.String())
	}
	rec = s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-b", "20Gi", "1h", ""), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "80"+nb+"GB: switched off by an administrator.") {
		t.Errorf("request on pool-b, switched off: %d\n%s", rec.Code, rec.Body.String())
	}
	if n := len(s.kube.created); n != 0 {
		t.Errorf("%d assignments created on a pool switched off", n)
	}
}

// TestAssignRefusesMismatchedPool (decision 26): a pool whose driver
// disagrees with the cluster's MIG setting (GPUPool condition MIGModeMismatch
// True) is listed but cannot be chosen, with a sentence in the user's words
// (no MIG, no pool: the condition's message stays on the Admin pages), and a
// request on it is refused before anything is created; the other pool stays
// open, and a condition that is False closes nothing.
func TestAssignRefusesMismatchedPool(t *testing.T) {
	t.Parallel()
	const why = "SIM-A 80" + nb + "GB: closed until an administrator fixes it. Running reservations continue."
	s := newTestServer(t)
	a, b := gpuPool("pool-a", true, "20Gi", "80Gi"), gpuPool("pool-b", true, "20Gi", "80Gi")
	a.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionMIGModeMismatch, Status: metav1.ConditionTrue,
		Reason: v1alpha1.MIGReasonSettingStatic, Message: "pool pool-a: the cluster is set to Static MIG but the driver publishes dynamic MIG devices"}}
	b.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionMIGModeMismatch, Status: metav1.ConditionFalse,
		Reason: v1alpha1.MIGReasonAligned, Message: "aligned"}}
	s.invr.gpuPools = []v1alpha1.GPUPool{a, b}
	body := html.UnescapeString(s.do("GET", "/assign?namespace=team-b", "alice").Body.String())
	// A random hidden CSRF value can contain "MIG".
	body = csrfValue.ReplaceAllString(body, `name="csrf_token" value="TOKEN"`)
	if !strings.Contains(body, `<option value="" disabled>SIM-A 80`+nb+`GB - Closed for now</option>`) || strings.Contains(body, `<option value="pool-a/`) ||
		!strings.Contains(body, why) || strings.Contains(mainContent(body), "MIG") {
		t.Errorf("pool-a not marked closed by the MIG mode:\n%s", mainContent(body))
	}
	if !strings.Contains(body, `<option value="pool-b/`) {
		t.Errorf("pool-b, aligned, is closed:\n%s", mainContent(body))
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
	if got := html.UnescapeString(rec.Body.String()); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(got, why) {
		t.Errorf("request on pool-a: %d\n%s", rec.Code, mainContent(got))
	}
	if n := len(s.kube.created); n != 0 {
		t.Errorf("%d assignments created on a pool closed by the MIG mode", n)
	}
	if rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-b", "20Gi", "1h", ""), true); rec.Code != http.StatusSeeOther {
		t.Errorf("request on pool-b, aligned: %d\n%s", rec.Code, mainContent(rec.Body.String()))
	}
}

func TestAssignCreates(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "my-gpu"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/assign?namespace=team-b&reserved=my-gpu" {
		t.Fatalf("POST /assign: %d Location %q body %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if len(s.kube.created) != 1 {
		t.Fatalf("created %d objects", len(s.kube.created))
	}
	ga := s.kube.created[0]
	if ga.Namespace != "team-b" || ga.Name != "my-gpu" || ga.Spec.Pool != "pool-a" || ga.Spec.Memory.String() != "20Gi" ||
		ga.Spec.Duration.Duration != 2*time.Hour || ga.Spec.Requester != "alice" {
		t.Errorf("created %+v", ga)
	}
	if ga.Labels[LabelManagedBy] != "opengpuaas" || ga.Annotations[AnnotationRequestedBy] != "alice" || len(ga.Labels) != 1 || len(ga.Annotations) != 1 {
		t.Errorf("labels %v annotations %v", ga.Labels, ga.Annotations)
	}

	// An empty name is generated. (7k5: 20Gi, not 80Gi: the fixture has no
	// free 80Gi device, and a full size joins the waiting list.)
	rec = s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "24h", ""), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.created) != 2 {
		t.Fatalf("POST /assign without a name: %d %s", rec.Code, rec.Body.String())
	}
	if name := s.kube.created[1].Name; !regexp.MustCompile(`^gpu-[a-z0-9]{8}$`).MatchString(name) {
		t.Errorf("generated name %q", name)
	}
	// The form body is never logged.
	if strings.Contains(s.logs.String(), "csrf_token") || strings.Contains(s.logs.String(), "20480Mi") {
		t.Error("the log holds the form")
	}
}

// TestAssignSizeIsScreenedBeforeParsing (F1): a size in exponent form never
// reaches the quantity parser, on the GET form or the POST. The exponent form
// of 80Gi (85.89934592e9) proves the path cheaply: unscreened, the parser
// accepts it and it matches the offered size. Only then are the scan's inputs
// sent, which an unscreened parser turns into gigabytes.
func TestAssignSizeIsScreenedBeforeParsing(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a&size=85.89934592e9", "alice").Body.String()
	if strings.Contains(body, `<option value="pool-a/80Gi" selected>`) {
		t.Fatal("GET: a size in exponent form was parsed and chose 80Gi")
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "21.47483648e9", "1h", ""), true)
	if rec.Code != http.StatusUnprocessableEntity || len(s.kube.created) != 0 {
		t.Fatalf("POST: a size in exponent form (20Gi) was parsed: %d, %d created", rec.Code, len(s.kube.created))
	}
	for _, size := range []string{"1e-2000000000", "1e2000000000", "1E-2000000000", strings.Repeat("9", 1000) + "Gi"} {
		if rec := s.do("GET", "/assign?namespace=team-b&pool=pool-a&size="+url.QueryEscape(size), "alice"); rec.Code != http.StatusOK ||
			!strings.Contains(rec.Body.String(), `<option value="pool-a/20Gi" selected>`) {
			t.Errorf("GET size %.20s: %d, want the form with the default size", size, rec.Code)
		}
		if rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", size, "1h", ""), true); rec.Code/100 != 4 || len(s.kube.created) != 0 {
			t.Errorf("POST size %.20s: %d, %d created, want a refusal", size, rec.Code, len(s.kube.created))
		}
	}
	// A field longer than any page sends is refused whole, read or write.
	long := strings.Repeat("9", maxFieldBytes+1)
	if rec := s.do("GET", "/assign?namespace=team-b&pool=pool-a&size="+long, "alice"); rec.Code != http.StatusBadRequest {
		t.Errorf("GET with a %d-byte field: %d, want 400", len(long), rec.Code)
	}
	if rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", long), true); rec.Code != http.StatusBadRequest || len(s.kube.created) != 0 {
		t.Errorf("POST with a %d-byte field: %d, want 400", len(long), rec.Code)
	}
}

// TestAssignOfferedSizeInExponentForm: a size the pool offers is taken as the
// form sends it, unparsed, even in a form the screen refuses (a driver
// publishing 4e10, offered as its canonical 40e9).
func TestAssignOfferedSizeInExponentForm(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", true, "4e10")}
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a&size=40e9", "alice").Body.String()
	if !strings.Contains(body, `<option value="pool-a/40e9" selected>`) || !strings.Contains(mainContent(body), `method="post"`) {
		t.Errorf("the offered 40e9 is not chosen:\n%s", body)
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "40e9", "1h", ""), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 || s.kube.created[0].Spec.Memory.Cmp(qty("4e10")) != 0 {
		t.Errorf("POST the offered 40e9: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSizeInput(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{
		"20Gi": true, "20480Mi": true, "0.5Gi": true, "1500M": true, "21474836480": true, " 20Gi": false,
		"1e-2000000000": false, "1e2000000000": false, "1E-2000000000": false, "2e1Gi": false, "21.47483648e9": false,
		"": false, "-20Gi": false, "+20Gi": false, ".5Gi": false, "20Gib": false, "20 Gi": false, "0x14": false,
		strings.Repeat("9", 16): false,
	} {
		if _, ok := sizeInput(in); ok != want {
			t.Errorf("sizeInput(%.40q) ok = %v, want %v", in, ok, want)
		}
	}
	if q, ok := sizeInput("20480Mi"); !ok || q.Cmp(qty("20Gi")) != 0 {
		t.Errorf("sizeInput(20480Mi) = %v %v, want 20Gi", q.String(), ok)
	}
}

func TestAssignRefusals(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		form   url.Values
		csrf   bool
		extra  []string
		code   int
		inBody string
	}{
		"read-only namespace (SAR denies create pods)": {assignForm("team-c", "pool-b", "20Gi", "1h", ""), true, nil, 403, "You are not allowed to do this in namespace team-c."},
		"namespace without access":                     {assignForm("team-a", "pool-a", "20Gi", "1h", ""), true, nil, 403, "You are not allowed to do this in namespace team-a."},
		"namespace without a team":                     {assignForm("other", "pool-a", "20Gi", "1h", ""), true, nil, 422, textNoTeamYet},
		"bad namespace":                                {assignForm("Team_B", "pool-a", "20Gi", "1h", ""), true, nil, 403, "That is not a valid namespace name."},
		"no CSRF token":                                {assignForm("team-b", "pool-a", "20Gi", "1h", ""), false, nil, 403, textStale},
		"foreign Origin":                               {assignForm("team-b", "pool-a", "20Gi", "1h", ""), true, []string{"Origin", "https://evil.example.com"}, 403, textStale},
		"cross-site fetch":                             {assignForm("team-b", "pool-a", "20Gi", "1h", ""), true, []string{"Sec-Fetch-Site", "cross-site"}, 403, textStale},
		"pool not offered":                             {assignForm("team-b", "pool-z", "20Gi", "1h", ""), true, nil, 422, "Choose a size from the list."},
		"size not published":                           {assignForm("team-b", "pool-a", "40Gi", "1h", ""), true, nil, 422, "Pool SIM-A 80" + nb + "GB offers only: 20" + nb + "GB, 80" + nb + "GB."},
		"duration above the maximum":                   {assignForm("team-b", "pool-a", "20Gi", "200h", ""), true, nil, 422, "Too long: your level allows at most 7 days."},
		"duration below the minimum":                   {assignForm("team-b", "pool-a", "20Gi", "5m", ""), true, nil, 422, "Too short: at least 10m."},
		"bad duration":                                 {assignForm("team-b", "pool-a", "20Gi", "soon", ""), true, nil, 422, "enter a positive duration"},
		"bad name":                                     {assignForm("team-b", "pool-a", "20Gi", "1h", "My_GPU"), true, nil, 422, "Use lowercase letters, digits or hyphens."},
		"hostile name":                                 {assignForm("team-b", "pool-a", "20Gi", "1h", "<script>x</script>"), true, nil, 422, `value="&lt;script&gt;x&lt;/script&gt;"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			rec := s.postForm(t, routeAssign, "alice", tt.form, tt.csrf, tt.extra...)
			if rec.Code != tt.code || !strings.Contains(rec.Body.String(), tt.inBody) {
				t.Fatalf("code %d, want %d with %q; body %s", rec.Code, tt.code, tt.inBody, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "<script>x") {
				t.Error("a value is not escaped")
			}
			checkSecurityHeaders(t, rec.Header())
			if len(s.kube.created) != 0 {
				t.Fatalf("a refused request created %d objects", len(s.kube.created))
			}
		})
	}
}

// wholeCardServer is a test server whose pool-a is a whole-card pool with
// nothing held: two cards of 80Gi on node-a.
func wholeCardServer(t *testing.T) testServer {
	t.Helper()
	s := newTestServer(t)
	s.invr.assignments = nil
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Mode = v1alpha1.PoolModeWholeCard })
	return s
}

func cardsForm(ns, pool, cards, duration string) url.Values {
	return url.Values{fieldNamespace: {ns}, fieldPool: {pool}, fieldCards: {cards}, fieldDuration: {duration}}
}

// TestAssignWholeCards: on a whole-card pool the form offers a card count
// from 1 to the most cards one node holds, says how many are free together,
// and the request writes spec.cards and no spec.memory. On the one list
// (F9 PR 3) each count is a row of the pool.
func TestAssignWholeCards(t *testing.T) {
	t.Parallel()
	s := wholeCardServer(t)
	body := mainContent(s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String())
	for _, want := range []string{`<option value="pool-a/cards:1" selected>SIM-A 80` + nb + `GB - 1 whole card - 2 free on one node</option>`,
		`<option value="pool-a/cards:2">SIM-A 80` + nb + `GB - 2 whole cards - 2 free on one node</option>`, "More cards than are free wait in line."} {
		if !strings.Contains(body, want) {
			t.Errorf("form lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `<option value="pool-a/80Gi"`) || strings.Contains(body, `<option value="pool-a/cards:3"`) {
		t.Errorf("a whole-card pool offers a size or more cards than one node holds:\n%s", body)
	}

	rec := s.postForm(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "2", "1h"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 {
		t.Fatalf("POST two cards: %d %s", rec.Code, rec.Body.String())
	}
	if ga := s.kube.created[0]; ga.Spec.Memory != nil || ga.Spec.Cards == nil || *ga.Spec.Cards != 2 || ga.Spec.Pool != "pool-a" {
		t.Errorf("created spec %+v, want two cards and no memory", ga.Spec)
	}
	for _, bad := range []url.Values{cardsForm("team-b", "pool-a", "3", "1h"), cardsForm("team-b", "pool-a", "0", "1h"),
		cardsForm("team-b", "pool-a", "two", "1h"), cardsForm("team-b", "pool-a", "4294967297", "1h"), assignForm("team-b", "pool-a", "80Gi", "1h", "")} {
		rec := s.postForm(t, routeAssign, "alice", bad, true)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Choose 1 to 2 whole cards in pool SIM-A 80"+nb+"GB.") {
			t.Errorf("POST %v: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	if len(s.kube.created) != 1 {
		t.Errorf("%d assignments created, want only the valid one", len(s.kube.created))
	}
	// A sliced pool ignores a card count and keeps its sizes.
	if body := s.do("GET", "/assign?namespace=team-b&pool=pool-b", "alice").Body.String(); strings.Contains(body, `name="cards"`) {
		t.Error("a sliced pool offers a card count")
	}
}

// TestAssignWholeCardsQuota: a card count over the team's quota (counted as
// cards times the card memory) is disabled, and its request refused in the
// controller's words.
func TestAssignWholeCardsQuota(t *testing.T) {
	t.Parallel()
	s := wholeCardServer(t)
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { q := qty("80Gi"); sp.TeamQuota = &q })
	body := mainContent(s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String())
	if !strings.Contains(body, `<option value="pool-a/cards:2" disabled>SIM-A 80`+nb+`GB - 2 whole cards - over your team`) {
		t.Errorf("two cards over an 80Gi quota not disabled:\n%s", body)
	}
	rec := s.postForm(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "2", "1h"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "160"+nb+"GB") {
		t.Errorf("POST two cards over quota: %d %s", rec.Code, rec.Body.String())
	}
}

// TestAssignWholeCardsPoolFull (7k5; Part B decision 1): on a whole-card
// pool, more cards than are free together on one node join the pool's
// waiting list (the 409 of O14 is gone); as many as are free go through as
// a plain request.
func TestAssignWholeCardsPoolFull(t *testing.T) {
	t.Parallel()
	s := wholeCardServer(t)
	s.invr.mu.Lock()
	s.invr.assignments = append(s.invr.assignments, assignment("held", "pool-a", "node-a", "card-0-full", v1alpha1.PhaseReserved))
	s.invr.mu.Unlock()
	if body := mainContent(s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()); !strings.Contains(body, "1 free on one node") {
		t.Fatalf("one card held, the form does not say 1 free:\n%s", body)
	}
	rec := s.postForm(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "2", "1h"), true)
	if joined, ok := landedOnRequest(rec); !ok || !joined || len(s.kube.created) != 1 {
		t.Errorf("two cards with one free: %d (created %d) %s", rec.Code, len(s.kube.created), textOf(mainContent(rec.Body.String())))
	}
	rec = s.postForm(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "1", "1h"), true)
	if joined, ok := landedOnRequest(rec); !ok || joined || len(s.kube.created) != 2 {
		t.Errorf("one card with one free: %d %s", rec.Code, textOf(mainContent(rec.Body.String())))
	}
}

// TestAssignLevelKeyValidated (review code-review 7, Go L4): the level is
// read under a validated level key; one equal to the team key is refused,
// so a team value that happens to name a level gives no level.
func TestAssignLevelKeyValidated(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.params.Data[teams.ParamLevelLabel] = teams.DefaultTeamKey
	s.kube.params.Data[teams.ParamLevels] = "default,gold,team-b"
	s.kube.params.Data["timedDefault.team-b"], s.kube.params.Data["timedMaximum.team-b"] = "5h", "5h"
	body := s.do("GET", "/assign?pool=pool-a", "alice").Body.String()
	if strings.Contains(body, "at most 5h") {
		t.Errorf("the team label was read as the level:\n%s", body)
	}
}

// TestAssignLevelMaximum (replaces TestAssignNamespaceMaximum, the namespace
// annotation): the form proposes the default of the namespace's level and
// refuses a duration over its maximum, in reservation.Admit's words.
func TestAssignLevelMaximum(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "gold"
	body := s.do("GET", "/assign?pool=pool-a", "alice").Body.String()
	if !strings.Contains(body, "at most 12h") || !strings.Contains(body, `value="12h"`) {
		t.Errorf("the level's maximum is not applied:\n%s", body)
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "13h", ""), true)
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "Too long: your level allows at most 12h.") {
		t.Fatalf("13h in a 12h level: %d %s", rec.Code, rec.Body.String())
	}
}

// daysForm is an Assign request in whole days, as the form posts it.
func daysForm(ns, pool, size, days string) url.Values {
	return url.Values{fieldNamespace: {ns}, fieldPool: {pool}, fieldSize: {size}, fieldDays: {days}}
}

// TestAssignDaysFromTheLevel (7k5): the duration is asked in whole days, the
// level's default proposed and its maximum the bound; the server checks the
// maximum again in the policy's words.
func TestAssignDaysFromTheLevel(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.mu.Lock()
	s.kube.params.Data["timedDefault.default"], s.kube.params.Data["timedMaximum.default"] = "72h", "720h"
	s.kube.mu.Unlock()
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	for _, want := range []string{`name="days" value="3" min="1" max="30"`, `<span class="label">1-30 days</span> <span class="label">Default 3 days</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the form lacks %q:\n%s", want, textOf(mainContent(body)))
		}
	}
	for name, tt := range map[string]struct {
		days string
		code int
		text string
	}{
		"zero":         {"0", 422, "Duration: enter a whole number of days from 1 to 30."},
		"not a number": {"3d", 422, "Duration: enter a whole number of days from 1 to 30."},
		"over":         {"31", 422, "Too long: your level allows at most 30 days."},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server, checked after the rows
			rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", tt.days), true)
			if rec.Code != tt.code || !strings.Contains(html.UnescapeString(rec.Body.String()), tt.text) {
				t.Errorf("code %d, want %d with %q: %s", rec.Code, tt.code, tt.text, textOf(mainContent(rec.Body.String())))
			}
		})
	}
	if len(s.kube.created) != 0 {
		t.Fatalf("a refused request created %d objects", len(s.kube.created))
	}
	if rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "2"), true); rec.Code != http.StatusSeeOther ||
		len(s.kube.created) != 1 || s.kube.created[0].Spec.Duration.Duration != 48*time.Hour {
		t.Fatalf("2 days: %d %s", rec.Code, textOf(rec.Body.String()))
	}
}

// TestAssignLifetimeBox (7k5): the form offers Request Lifetime with the
// team's lifetime limit in the pool; checked, the request is kind Lifetime
// and never carries an approval.
func TestAssignLifetimeBox(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := textOf(mainContent(s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()))
	// Decision 42: with a limit of 0 the hint says what happens to the request.
	want := "Your team has no Lifetime room in this pool yet. An administrator can add it."
	if !strings.Contains(body, "Request Lifetime") || !strings.Contains(body, want) || strings.Contains(body, "none allowed") {
		t.Errorf("the form lacks the Lifetime box %q:\n%s", want, body)
	}
	s.kube.put(reservedAssignment("team-b", "timed", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(23*time.Hour)))
	if block := html.UnescapeString(assignmentOf(t, namespacesBody(t, s), "team-b", "timed")); !strings.Contains(block, "/assignments/timed/lifetime") || !strings.Contains(block, want) {
		t.Errorf("My reservations lacks Request Lifetime with the hint %q:\n%s", want, block)
	}
	// A fresh server: the inventory's snapshot is cached.
	limited := newTestServer(t)
	setPoolSpec(limited, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { q := qty("40Gi"); sp.LifetimeLimit = &q })
	if body := textOf(mainContent(limited.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String())); !strings.Contains(body, "SIM-A 80 GB Lifetime: 0 of 40 GB") ||
		strings.Contains(body, "must choose one") {
		t.Errorf("with a limit of 40Gi:\n%s", body)
	}
	form := daysForm("team-b", "pool-a", "20Gi", "1")
	form.Set(fieldLifetime, "yes")
	if rec := s.postForm(t, routeAssign, "alice", form, true); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST with the box: %d %s", rec.Code, textOf(rec.Body.String()))
	}
	if rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "1"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST without the box: %d %s", rec.Code, textOf(rec.Body.String()))
	}
	if len(s.kube.created) != 2 {
		t.Fatalf("created %d", len(s.kube.created))
	}
	if got := s.kube.created[0].Spec; got.Kind != v1alpha1.KindLifetime || got.Approval != nil || got.Duration.Duration != 24*time.Hour {
		t.Errorf("with the box: %+v", got)
	}
	if got := s.kube.created[1].Spec; got.Kind == v1alpha1.KindLifetime || got.Approval != nil {
		t.Errorf("without the box: %+v", got)
	}
}

// TestPortalPoolFullMessage (7k5; Part B decision 1): the controller's
// NoCapacity message still begins with the pool-full sentence; a request of
// a size the inventory shows no free device of is no longer refused (409,
// O14) but created, and joins the size's waiting list.
func TestPortalPoolFullMessage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	// Every 20Gi device of pool-b's one card is taken (part 2 by the fixture).
	fillPoolB(s, 0)
	rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-b", "20Gi", "1"), true)
	want := "Pool pool-b is full, contact the administrator."
	if got := fmt.Sprintf(pools.FullMessage, "pool-b"); got != want {
		t.Errorf("pools.FullMessage gives %q, want %q", got, want)
	}
	if joined, ok := landedOnRequest(rec); !ok || !joined || len(s.kube.created) != 1 {
		t.Errorf("POST: %d (created %d) %s", rec.Code, len(s.kube.created), textOf(mainContent(rec.Body.String())))
	}
	// A size with a free device still goes through.
	if rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", "1"), true); rec.Code != http.StatusSeeOther {
		t.Errorf("a free size: %d %s", rec.Code, textOf(rec.Body.String()))
	}
}

func TestAssignAPIRefusalShown(t *testing.T) {
	t.Parallel()
	hostile := `pool pool-a does not offer 20Gi <script>alert(1)</script>`
	for name, tt := range map[string]struct {
		err     error
		code    int
		noAlert bool
	}{
		"admission 403": {apierrors.NewForbidden(gaResource, "x", errors.New("ValidatingAdmissionPolicy 'gpureservation-policy' with binding 'b' denied request: "+hostile)), 403, false},
		"invalid 422":   {apierrors.NewInvalid(schema.GroupKind{Group: gaResource.Group, Kind: "GPUReservation"}, "x", field.ErrorList{field.Invalid(field.NewPath("spec", "memory"), "20Gi", hostile)}), 422, false},
		"name taken":    {apierrors.NewAlreadyExists(gaResource, "x"), 409, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			s.kube.createErr = tt.err
			rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "x"), true)
			body := rec.Body.String()
			if rec.Code != tt.code || strings.Contains(body, `class="alert alert-danger"`) == tt.noAlert {
				t.Fatalf("code %d, want %d; body %s", rec.Code, tt.code, body)
			}
			if strings.Contains(body, "<script>alert") {
				t.Error("the API message is not escaped")
			}
			if tt.code != 409 && !strings.Contains(body, "does not offer 20"+nb+"GB &lt;script&gt;") {
				t.Errorf("the policy message is not shown:\n%s", body)
			}
			if tt.code == 403 && strings.Contains(body, "binding") {
				t.Error("the policy prefix is shown")
			}
			// The form comes back filled, with a token.
			if !strings.Contains(body, `name="csrf_token" value="`) || !strings.Contains(body, `name="name" value="x"`) {
				t.Errorf("the form is not shown again:\n%s", body)
			}
		})
	}
	s := newTestServer(t)
	s.kube.createErr = errors.New("connection refused")
	if rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "x"), true); rec.Code != http.StatusBadGateway ||
		strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("API down: %d %s", rec.Code, rec.Body.String())
	}
}

// TestAssignQuotaRefusalReadable (decision 70): the API server's refusal by
// the reservation quota reads as a sentence on /assign, not as the quota's
// raw figures.
func TestAssignQuotaRefusalReadable(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		msg, want string
	}{
		"over the bound": {
			"exceeded quota: opengpuaas-reservations, requested: count/gpureservations.opengpuaas.io=1, " +
				"used: count/gpureservations.opengpuaas.io=130, limited: count/gpureservations.opengpuaas.io=130",
			"This namespace holds the most reservations it may (130). Release one, then try again. Refused ones go by themselves later; delete them to make room now.",
		},
		"another quota, other figures": {
			"exceeded quota: site-objects, requested: count/gpureservations.opengpuaas.io=1, used: count/gpureservations.opengpuaas.io=5, limited: count/gpureservations.opengpuaas.io=5",
			"This namespace holds the most reservations it may (5).",
		},
		"quota being set up": {
			"status unknown for quota: opengpuaas-reservations, resources: count/gpureservations.opengpuaas.io",
			"The reservation limit of this namespace is being set up; try again in a few seconds.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			s.kube.createErr = apierrors.NewForbidden(gaResource, "x", errors.New(tt.msg))
			rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "x"), true)
			body := rec.Body.String()
			if rec.Code != http.StatusForbidden || !strings.Contains(body, tt.want) {
				t.Fatalf("code %d, want 403 and %q; body %s", rec.Code, tt.want, textOf(body))
			}
			if strings.Contains(body, "count/gpureservations") {
				t.Errorf("the raw quota figures are shown: %s", textOf(body))
			}
		})
	}
}

// formControl matches each form, field, option and button of a page, with
// the text of an option or a button: the markup the e2e regexes read.
var formControl = regexp.MustCompile(`<form [^>]*>|<input [^>]*>|<select [^>]*>|<option [^>]*>[^<]*</option>|<button [^>]*>[^<]*</button>`)

// csrfValue is the token of a form, different on every page.
var csrfValue = regexp.MustCompile(`name="csrf_token" value="[^"]*"`)

// TestAssignFormMarkupUnchanged (10e): the layout of the Assign page never
// changes a form, a field, its attribute order, an option or a button text
// unnoticed. The wants are the markup of the one list (F9 PR 3), byte for
// byte: the one namespace of the user is a hidden field, each row's value is
// pool/size or pool/cards:N, its words the GPU, size and free count.
func TestAssignFormMarkupUnchanged(t *testing.T) {
	t.Parallel()
	const (
		post     = `<form method="post" action="/assign" class="form">`
		csrf     = `<input type="hidden" name="csrf_token" value="TOKEN">`
		hiddenNS = `<input type="hidden" name="namespace" value="team-b">`
		size     = `<select id="size" name="pick">`
		a        = `SIM-A 80` + nb + `GB - `
		b        = `&lt;script&gt;alert(1)&lt;/script&gt; 80` + nb + `GB - `
		// The rows' words in GB (decision 37); their value stays the quantity.
		a20 = `<option value="pool-a/20Gi" selected>` + a + `20` + nb + `GB slice - 3 of 8 free</option>`
		b20 = `<option value="pool-b/20Gi">` + b + `20` + nb + `GB slice - 3 of 4 free</option>`
		// A full size says who waits (F9 wording R9).
		a80      = `<option value="pool-a/80Gi">` + a + `1 whole card - full - nobody waiting</option>`
		b80      = `<option value="pool-b/80Gi">` + b + `1 whole card - full - nobody waiting</option>`
		days     = `<input type="number" id="days" name="days" value="1" min="1" max="7" step="1" required>`
		lifetime = `<input type="checkbox" id="lifetime" name="lifetime" value="yes" aria-describedby="lifetime-note">`
		name     = `<input type="text" id="name" name="name" value="" size="30" maxlength="63" ` +
			`pattern="[a-z0-9]([a-z0-9\-]*[a-z0-9])?">`
		assign = `<button type="submit" class="btn btn-primary">Reserve</button>`
	)
	for _, tt := range []struct {
		name  string
		setup func(testServer)
		path  string
		want  []string
	}{
		{name: "sizes in days", path: "/assign?namespace=team-b&pool=pool-a",
			want: []string{post, csrf, hiddenNS, size, a20, b20, a80, b80, days, lifetime, name, assign}},
		{name: "pool switched off", path: "/assign?namespace=team-b", setup: func(s testServer) {
			s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", false, "20Gi", "80Gi"), gpuPool("pool-b", true, "20Gi")}
		}, want: []string{post, csrf, hiddenNS, size,
			`<option value="pool-b/20Gi" selected>` + b + `20` + nb + `GB slice - 3 of 4 free</option>`,
			`<option value="" disabled>SIM-A 80` + nb + `GB - Switched off</option>`, days, lifetime, name, assign}},
		{name: "whole cards", path: "/assign?namespace=team-b&pool=pool-a", setup: func(s testServer) {
			s.invr.assignments = nil
			setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Mode = v1alpha1.PoolModeWholeCard })
		}, want: []string{post, csrf, hiddenNS, size,
			`<option value="pool-b/20Gi">` + b + `20` + nb + `GB slice - 4 of 4 free</option>`,
			`<option value="pool-a/cards:1" selected>` + a + `1 whole card - 2 free on one node</option>`,
			`<option value="pool-b/80Gi">` + b + `1 whole card - 1 of 1 free</option>`,
			`<option value="pool-a/cards:2">` + a + `2 whole cards - 2 free on one node</option>`, days, lifetime, name, assign}},
		{name: "duration under a day", path: "/assign?pool=pool-a", setup: func(s testServer) {
			s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "gold"
		}, want: []string{post, csrf, hiddenNS, size, a20, b20, a80, b80,
			`<input type="text" id="duration" name="duration" value="12h" size="10" maxlength="32" required>`,
			lifetime, name, assign}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			if tt.setup != nil {
				tt.setup(s)
			}
			body := mainContent(s.do("GET", tt.path, "alice").Body.String())
			body = csrfValue.ReplaceAllString(body, `name="csrf_token" value="TOKEN"`)
			got := formControl.FindAllString(body, -1)
			if !slices.Equal(got, tt.want) {
				t.Errorf("the form markup changed:\ngot  %q\nwant %q", got, tt.want)
			}
		})
	}
}

// TestAssignCardsInSequence (10e, F9 PR 3): the page is "Reserve a GPU"
// (decision 33) and holds one form in one card: the namespace, the one list,
// the duration, then Reserve (Q4 answer A: no step to choose a pool first).
func TestAssignCardsInSequence(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	wantInOrder(t, "the Assign page", body,
		`<title>Reserve a GPU - OpenGPUaaS</title>`, `<h1>Reserve a GPU</h1>`, `<section class="card">`,
		`Namespace <strong>team-b</strong>`, `method="post" action="/assign"`, `<select id="size" name="pick">`, `id="days"`, ">Reserve</button>", "</section>")
	if n := strings.Count(mainContent(body), "<form "); n != 1 || strings.Contains(body, "<h2>") {
		t.Errorf("%d forms or a numbered step, want one form:\n%s", n, textOf(mainContent(body)))
	}
}

// TestAssignStepsInOneRow (decision 34, F9 PR 3): no row of steps is left;
// with only whole-card pools open the one list still shows, their card
// counts as rows (no step to choose a pool first).
func TestAssignStepsInOneRow(t *testing.T) {
	t.Parallel()
	whole := wholeCardServer(t)
	setPoolSpec(whole, "pool-b", func(sp *v1alpha1.GPUPoolSpec) { sp.Mode = v1alpha1.PoolModeWholeCard })
	body := whole.do("GET", "/assign", "alice").Body.String()
	if strings.Contains(body, `<div class="steps-row">`) || !strings.Contains(body, `<option value="pool-a/cards:1"`) || !strings.Contains(body, `<option value="pool-b/cards:1"`) {
		t.Errorf("only whole-card pools: no one list of their cards:\n%s", textOf(mainContent(body)))
	}
}

// TestAssignWholeCardsNote (10e; Part B decision 1): the one line under the
// card count says that more cards than are free together join the waiting
// list.
func TestAssignWholeCardsNote(t *testing.T) {
	t.Parallel()
	s := wholeCardServer(t)
	body := mainContent(s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String())
	if want := "More cards than are free wait in line. Waiting counts towards your reserved time."; !strings.Contains(textOf(body), want) {
		t.Errorf("the cards note lacks %q:\n%s", want, textOf(body))
	}
}

func reservedAssignment(ns, name string, created, expires time.Time) *v1alpha1.GPUReservation {
	at := metav1.NewTime(expires)
	return &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.GPUReservationSpec{Pool: "pool-a", Memory: sliceOf("20Gi"), Duration: &metav1.Duration{Duration: expires.Sub(created)}, Requester: "alice"},
		Status: v1alpha1.GPUReservationStatus{
			Phase: v1alpha1.PhaseReserved, ClaimName: name + "-gpu", Device: "card-0-part-1", Card: "GPU-0", Model: "SIM-A-80GB",
			ExpiresAt: &at, Consumers: []string{"pod-1", "pod-2"},
			Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "True", Reason: v1alpha1.ReasonReserved, Message: "claim is reserved <b>x</b>"}},
		},
	}
}

func TestNamespacesPage(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour)))
	s.kube.put(reservedAssignment("team-b", "soon", now.Add(-time.Hour), now.Add(30*time.Minute)))
	old := reservedAssignment("team-b", "old", now.Add(-48*time.Hour), now.Add(-time.Hour))
	old.Status.Phase = v1alpha1.PhaseExpired
	deleteAfter := metav1.NewTime(now.Add(71 * time.Hour))
	old.Status.DeleteAfter = &deleteAfter
	s.kube.put(old)
	// Expired, its pods stopped a day after the expiry and before its
	// deletion date (decision 65).
	ending := reservedAssignment("team-b", "ending", now.Add(-48*time.Hour), now.Add(-time.Hour))
	ending.Status.Phase = v1alpha1.PhaseExpired
	endingDelete, endingStop := metav1.NewTime(now.Add(71*time.Hour)), metav1.NewTime(now.Add(23*time.Hour))
	ending.Status.DeleteAfter, ending.Status.PodsStopAt = &endingDelete, &endingStop
	s.kube.put(ending)
	// The same, its stop date passed.
	stopped := ending.DeepCopy()
	stopped.Name = "stopped"
	stoppedAt := metav1.NewTime(now.Add(-2 * time.Hour))
	stopped.Status.PodsStopAt = &stoppedAt
	s.kube.put(stopped)
	s.kube.put(reservedAssignment("team-c", "theirs", now.Add(-time.Hour), now.Add(5*time.Hour)))
	s.kube.put(reservedAssignment("team-a", "hidden-one", now.Add(-time.Hour), now.Add(5*time.Hour)))
	idle := reservedAssignment("team-b", "idle", now.Add(-time.Hour), now.Add(5*time.Hour))
	idle.Status.Consumers = nil
	idle.Status.Team = "team-b"
	idle.Status.Conditions = append(idle.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTeamAccess, Status: "False",
		Reason: v1alpha1.ReasonNoTeamLabel, Message: "namespace team-b has no team (label opengpuaas.io/team): ..."})
	s.kube.put(idle)
	// Released before its expiry while a pod still uses its claim: the
	// controller stored when it stops the pod.
	released := reservedAssignment("team-b", "released", now.Add(-time.Hour), now.Add(5*time.Hour))
	released.DeletionTimestamp = &metav1.Time{Time: now}
	released.Finalizers = []string{"opengpuaas.io/release"}
	released.Status.Phase = v1alpha1.PhaseReleasing
	stopAt := metav1.NewTime(now.Add(77 * time.Hour))
	released.Status.DeleteAfter = &stopAt
	s.kube.put(released)

	rec := s.do("GET", "/namespaces", "alice")
	if rec.Code != 200 {
		t.Fatalf("GET /namespaces: %d %s", rec.Code, rec.Body.String())
	}
	checkSecurityHeaders(t, rec.Header())
	body := rec.Body.String()
	for _, want := range []string{
		"<title>My reservations - OpenGPUaaS</title>",
		`<section class="card" id="team-b">`, `<section class="card" id="team-c">`,
		`id="team-b/long"`, "card-0-part-1", "GPU-0", ">Ready<", "<dt>Pods using it</dt><dd>2</dd>",
		"long-gpu", "resourceClaimName: long-gpu", `<pre class="snippet" id="pod-team-b/long" tabindex="0">`,
		// soon has a third of its span left: the normal tone; long too. The
		// time left follows the end date (decision 37).
		`</time>, in 30 min</span>`, `</time>, in 23 h</span>`, `<span class="status status-error-circle-o"><span class="label label-red">Ending</span></span>`,
		"Your reservation has ended. Pods can keep running until " + deleteAfter.UTC().Format("2006-01-02 15:04 UTC") +
			". Add days to extend access.",
		"<dt>Deleted on</dt><dd>" + deleteAfter.UTC().Format("2006-01-02 15:04 UTC") + "</dd>",
		"They are stopped on " + stopAt.UTC().Format("2006-01-02 15:04 UTC") + " if still running.",
		"<dt>Pods stopped on</dt><dd>" + stopAt.UTC().Format("2006-01-02 15:04 UTC") + "</dd>",
		// Adding days cancels the stop too (review of #191).
		"Pods can keep running until " + endingStop.UTC().Format("2006-01-02 15:04 UTC") + ". It is deleted on " +
			endingDelete.UTC().Format("2006-01-02 15:04 UTC") + " unless you add days. It counts in your team's limit until then.",
		"Its pods were stopped on " + stoppedAt.UTC().Format("2006-01-02 15:04 UTC") + ". It is deleted on " +
			endingDelete.UTC().Format("2006-01-02 15:04 UTC") + " unless you add days. It counts in your team's limit until then.",
		"<dt>Pods stopped on</dt><dd>" + endingStop.UTC().Format("2006-01-02 15:04 UTC") + "</dd>",
		`href="/namespaces/team-b/assignments/long/release?uid=` + string(s.kube.get("team-b", "long").UID) + `"`,
		`action="/namespaces/team-b/assignments/long/extend"`, `name="generation" value="1"`,
		`href="/namespaces/team-b/assignments/idle/release?uid=` + string(s.kube.get("team-b", "idle").UID) + `"`,
		`action="/namespaces/team-b/assignments/old/extend"`,
		"GPU access withdrawn: the namespace has no team. It ends " + idle.Status.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC") + "; you cannot add days.",
		"pool-a", `id="quota-team-b-pool-a"`,
		`name="csrf_token" value="`,
		`href="/namespaces" aria-current="page"`,
	} {
		if want = timesMarked(want); !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// No renewal without team access; the release stays.
	if strings.Contains(body, `action="/namespaces/team-b/assignments/idle/extend"`) {
		t.Error("Extend offered for an assignment that lost its team access")
	}
	// team-c is read only: its assignment has no button; team-a is not hers.
	if strings.Contains(body, "/namespaces/team-c/assignments/theirs/") {
		t.Error("buttons on a read-only namespace")
	}
	if !strings.Contains(body, `id="team-c/theirs"`) {
		t.Error("the read-only namespace's assignment is not listed")
	}
	if strings.Contains(body, "team-a") || strings.Contains(body, "hidden-one") {
		t.Error("a namespace alice has no access to is shown")
	}
	for _, bad := range []string{"<script", " style=", "http://", "https://"} {
		if strings.Contains(noPortalScript(body), bad) {
			t.Errorf("page contains %q", bad)
		}
	}
}

func TestAssignmentsAPI(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour)))
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	var got NamespaceView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Name != "team-b" || !got.Writable || len(got.Assignments) != 1 {
		t.Fatalf("got %+v", got)
	}
	a := got.Assignments[0]
	if a.Name != "long" || a.Device != "card-0-part-1" || a.ClaimName != "long-gpu" || a.Consumers != 2 || a.ExpiresAt == nil || a.Expired || a.Expiring || a.Phase != "Reserved" {
		t.Errorf("assignment %+v", a)
	}
	if strings.Contains(rec.Body.String(), "resourceClaims") {
		t.Error("the API carries the page's snippet")
	}
	for _, ns := range []string{"team-a", "nope", "Bad_Name"} {
		if rec := s.do("GET", "/api/v1/namespaces/"+ns+"/assignments", "alice"); rec.Code != 404 {
			t.Errorf("GET %s: %d, want 404", ns, rec.Code)
		}
	}
	// A namespace without a team is the user's too (decision 44).
	if rec := s.do("GET", "/api/v1/namespaces/other/assignments", "alice"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"noTeam":true`) {
		t.Errorf("GET other: %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", ""); rec.Code != 401 {
		t.Errorf("without identity: %d", rec.Code)
	}
	if rec := s.do("POST", "/api/v1/namespaces/team-b/assignments", "alice"); rec.Code != 405 {
		t.Errorf("POST: %d", rec.Code)
	}
}

// TestAssignmentsAPINode: a reservation's JSON names its device's node and
// lists its pods, each on that node (a pod is a consumer once scheduled
// there: no pod is read; decision 38).
func TestAssignmentsAPINode(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	a := reservedAssignment("team-b", "placed", now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Status.Node, a.Status.Consumers = "worker-gpu-1", []string{"train-0", "train-1"}
	s.kube.put(a)
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	var got NamespaceView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Assignments) != 1 {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	v := got.Assignments[0]
	want := []ConsumerPod{{Name: "train-0", Node: "worker-gpu-1"}, {Name: "train-1", Node: "worker-gpu-1"}}
	if v.Node != "worker-gpu-1" || !slices.Equal(v.ConsumerPods, want) || v.Consumers != 2 {
		t.Errorf("node %q, pods %+v, consumers %d; want worker-gpu-1, %+v, 2", v.Node, v.ConsumerPods, v.Consumers, want)
	}
}

// idleAssignment is a reserved assignment no pod uses.
func idleAssignment(s testServer, ns, name string) *v1alpha1.GPUReservation {
	now := s.clk.Now()
	a := reservedAssignment(ns, name, now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Status.Consumers = nil
	s.kube.put(a)
	return s.kube.get(ns, name)
}

// releaseForm is the form of the confirmation page of a release (decision
// 45: every release is confirmed): the uid, the version the page showed and
// confirm=yes.
func releaseForm(a *v1alpha1.GPUReservation) url.Values {
	return url.Values{fieldUID: {string(a.UID)}, formVersion: {a.ResourceVersion}, fieldConfirm: {confirmYes}}
}

// renewForm carries the confirmation a shortening asks for (the rule of 5
// Dec 2026), as the confirmation page's form does; unconfirmed removes it.
func renewForm(a *v1alpha1.GPUReservation, d string) url.Values {
	return url.Values{fieldUID: {string(a.UID)}, fieldGeneration: {strconv.FormatInt(a.Generation, 10)}, fieldDuration: {d}, fieldConfirm: {confirmYes}}
}

func TestRelease(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long")
	theirs := idleAssignment(s, "team-c", "theirs")

	for name, tt := range map[string]struct {
		path string
		form url.Values
		csrf bool
		code int
	}{
		"read-only namespace": {"/namespaces/team-c/assignments/theirs/release", releaseForm(theirs), true, 403},
		"no CSRF":             {"/namespaces/team-b/assignments/long/release", releaseForm(long), false, 403},
		"missing":             {"/namespaces/team-b/assignments/nope/release", releaseForm(long), true, 404},
		"no uid":              {"/namespaces/team-b/assignments/long/release", nil, true, 422},
		"malformed uid":       {"/namespaces/team-b/assignments/long/release", url.Values{fieldUID: {"uid-long"}}, true, 422},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server mutated by the rows, checked after them
			if rec := s.postForm(t, tt.path, "alice", tt.form, tt.csrf); rec.Code != tt.code {
				t.Errorf("code %d, want %d: %s", rec.Code, tt.code, rec.Body.String())
			}
		})
	}
	if len(s.kube.deleted) != 0 {
		t.Fatal("a refused release deleted")
	}
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(long), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/namespaces#team-b/long" {
		t.Fatalf("release: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if len(s.kube.deleted) != 1 || *s.kube.deleted[0].Preconditions.UID != long.UID || s.kube.get("team-b", "long") != nil {
		t.Fatalf("deleted %+v", s.kube.deleted)
	}
	// The exact right, on the object.
	if !s.sar.asked("delete", "team-b", "long") {
		t.Error("no access review of delete gpureservations named long")
	}

	// An API refusal is shown, escaped.
	again := idleAssignment(s, "team-b", "again")
	s.kube.deleteErr = apierrors.NewForbidden(gaResource, "again", errors.New("denied request: no <i>way</i>"))
	rec = s.postForm(t, "/namespaces/team-b/assignments/again/release", "alice", releaseForm(again), true)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "no &lt;i&gt;way&lt;/i&gt;") {
		t.Fatalf("refused release: %d %s", rec.Code, rec.Body.String())
	}
}

// TestReleaseOfAnotherVersion: the page showed an assignment that was then
// released and requested again under the same name; the release of the
// page is refused and deletes nothing, whether the new object is there
// when the handler reads it or appears between its read and the delete.
func TestReleaseOfAnotherVersion(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	seen := idleAssignment(s, "team-b", "long")
	s.kube.mu.Lock()
	delete(s.kube.assignments, "team-b/long")
	s.kube.mu.Unlock()
	idleAssignment(s, "team-b", "long")
	if s.kube.get("team-b", "long").UID == seen.UID {
		t.Fatal("the fixture did not make a new object")
	}
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(seen), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "changed since you opened the page") {
		t.Fatalf("release of the old version: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.deleted) != 0 || s.kube.get("team-b", "long") == nil {
		t.Fatal("the new assignment was deleted")
	}

	// Recreated after the handler read it: the UID precondition stops it.
	current := s.kube.get("team-b", "long")
	s.kube.mu.Lock()
	s.kube.afterGet = func(stored *v1alpha1.GPUReservation) {
		stored.UID, stored.ResourceVersion = s.kube.newUID(), "7"
	}
	s.kube.mu.Unlock()
	rec = s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(current), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "changed since you opened the page") {
		t.Fatalf("release recreated under the handler: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.deleted) != 0 || s.kube.get("team-b", "long") == nil {
		t.Fatal("the recreated assignment was deleted")
	}
}

// TestReleaseOfAnAssignmentThatGotAPod: no pod used it when the confirmation
// page was drawn, one started before the user pressed Release: the page's
// resourceVersion is the delete's precondition (security review of decision
// 45, L1), so the delete is refused and the confirmation is shown again with
// the pod; the page drawn then releases.
func TestReleaseOfAnAssignmentThatGotAPod(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	idle := idleAssignment(s, "team-b", "long")
	idle.Status.Consumers = nil
	s.kube.put(idle)
	path := "/namespaces/team-b/assignments/long/release"
	page := formTo(t, s.do("GET", path+"?uid="+string(idle.UID), "alice").Body.String(), path)
	if page.Fields.Get(formVersion) != idle.ResourceVersion || page.Fields.Get(fieldConfirm) != confirmYes {
		t.Fatalf("the confirmation form carries %v, want the version %s and confirm=yes", page.Fields, idle.ResourceVersion)
	}
	// A pod starts between the page and the click.
	late := s.kube.get("team-b", "long")
	late.ResourceVersion, late.Status.Consumers = "2", []string{"late-pod"}
	s.kube.put(late)
	rec := s.postForm(t, path, "alice", page.Fields, true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "late-pod") || !strings.Contains(rec.Body.String(), `name="confirm" value="yes"`) {
		t.Fatalf("release when a pod appeared: %d %s", rec.Code, rec.Body.String())
	}
	if again := formTo(t, rec.Body.String(), path); again.Fields.Get(formVersion) != "2" {
		t.Errorf("the page shown again carries version %q, want 2", again.Fields.Get(formVersion))
	} else if rec := s.postForm(t, path, "alice", again.Fields, true); rec.Code != http.StatusSeeOther || len(s.kube.deleted) != 1 {
		t.Errorf("the release confirmed on the page shown again: %d, deleted %d", rec.Code, len(s.kube.deleted))
	}
}

// TestExpiredWithoutDeviceNamesNoPods (C3-6, decision 66): a reservation that
// expired before it held a device never had pods on a claim; My reservations
// says when it is deleted and nothing about pods or a GPU to free.
func TestExpiredWithoutDeviceNamesNoPods(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "unplaced", now.Add(-time.Hour), now.Add(-time.Minute))
	ga.Status.Phase, ga.Status.Device, ga.Status.Card, ga.Status.Consumers = v1alpha1.PhaseExpired, "", "", nil
	deleteAfter := metav1.NewTime(now.Add(71 * time.Hour))
	ga.Status.DeleteAfter = &deleteAfter
	s.kube.put(ga)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	section := body[strings.Index(body, `id="team-b/unplaced"`):]
	section = section[:strings.Index(section, "</dl>")]
	if want := timesMarked("It is deleted on " + deleteAfter.UTC().Format("2006-01-02 15:04 UTC") + " unless you add days."); !strings.Contains(section, want) ||
		strings.Contains(section, "its pods") || strings.Contains(section, "GPU is freed") {
		t.Errorf("an expired reservation without a device, want %q and no pods:\n%s", want, textOf(section))
	}
	// Review L3: where the user cannot add days (team-c, read only), the
	// alert says who can.
	viewed := ga.DeepCopy()
	viewed.Namespace, viewed.UID = "team-c", "00000000-0000-4000-8000-00000000c0c0"
	s.kube.put(viewed)
	body = s.do("GET", "/namespaces", "alice").Body.String()
	section = body[strings.Index(body, `id="team-c/unplaced"`):]
	section = section[:strings.Index(section, "</dl>")]
	if want := timesMarked("It is deleted on " + deleteAfter.UTC().Format("2006-01-02 15:04 UTC") + " unless an administrator adds days."); !strings.Contains(section, want) ||
		strings.Contains(section, "unless you add days") {
		t.Errorf("a read-only expired reservation, want %q:\n%s", want, textOf(section))
	}
}

// TestEndedReservationPromisesOnlyWhatIsAccepted (review P266-1): an ended
// reservation says that an administrator can add days only when his renewal
// would be accepted. The same limits bind him: a namespace moved to another
// team, a pool switched off, a team over its limit, the maximum duration.
// Whoever reads the card, the user who may only read too, sees the cause.
func TestEndedReservationPromisesOnlyWhatIsAccepted(t *testing.T) {
	t.Parallel()
	condition := func(kind, reason string) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) {
			g.Status.Conditions = append(g.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionFalse, Reason: reason})
		}
	}
	lasted := func(d time.Duration, endedBefore time.Duration) func(*v1alpha1.GPUReservation) {
		return func(g *v1alpha1.GPUReservation) {
			g.Status.ExpiresAt = ptr.To(metav1.NewTime(g.Status.ExpiresAt.Add(-endedBefore)))
			g.CreationTimestamp = metav1.NewTime(g.Status.ExpiresAt.Add(-d))
			g.Spec.Duration.Duration = d
		}
	}
	for _, tt := range []struct {
		name, ns string
		change   func(*v1alpha1.GPUReservation)
		cause    string // "": an administrator can add days
	}{
		{"read only for the user", "team-c", func(*v1alpha1.GPUReservation) {}, ""},
		{"moved to another team", "team-b", condition(v1alpha1.ConditionTeamAccess, v1alpha1.ReasonTeamChanged), "GPU access withdrawn"},
		{"pool switched off", "team-b", condition(v1alpha1.ConditionPoolAccess, v1alpha1.ReasonSwitchedOff), "The pool is switched off for your team."},
		{"team over its limit", "team-b", condition(v1alpha1.ConditionWithinQuota, v1alpha1.ReasonOverQuota), "Your team is over its limit in this pool."},
		{"pool switched off, read only", "team-c", condition(v1alpha1.ConditionPoolAccess, v1alpha1.ReasonSwitchedOff), "The pool is switched off for your team."},
		// The level default allows 7 days.
		{"at the maximum", "team-b", lasted(7*day, 0), "At the maximum: 7 days."},
		{"at the maximum, read only", "team-c", lasted(7*day, 0), "At the maximum: 7 days."},
		{"above a lowered maximum, read only", "team-c", lasted(8*day, 0), "Your level's maximum was lowered."},
		{"ended too long ago", "team-b", lasted(5*day, 2*day), "The maximum of 7 days is over."},
		// 10 hours of the 7 days are left: no whole day fits.
		{"hours of the maximum left", "team-b", lasted(5*day+2*time.Hour, 36*time.Hour), "Less than a day left to add (maximum 7 days)."},
		{"ended too long ago, read only", "team-c", lasted(5*day, 2*day), "The maximum of 7 days is over."},
	} {
		for _, device := range []string{"card-0-part-1", ""} { // two sentences: with a GPU held, and without
			t.Run(tt.name+", device "+strconv.Quote(device), func(t *testing.T) {
				t.Parallel()
				s := newTestServer(t)
				now := s.clk.Now()
				ga := reservedAssignment(tt.ns, "ended", now.Add(-time.Hour), now.Add(-time.Minute))
				ga.Status.Phase, ga.Status.Device, ga.Status.Consumers = v1alpha1.PhaseExpired, device, nil
				ga.Status.DeleteAfter = ptr.To(metav1.NewTime(now.Add(71 * time.Hour)))
				tt.change(ga)
				s.kube.put(ga)
				block := assignmentOf(t, namespacesBody(t, s), tt.ns, "ended")
				text := textOf(block)
				if !strings.Contains(text, "Your reservation has ended.") || strings.Contains(text, "unless you add days") || strings.Contains(text, "Add days to extend") {
					t.Fatalf("not the case meant:\n%s", text)
				}
				if got := strings.Contains(text, "an administrator adds days") || strings.Contains(text, "An administrator can add days"); got != (tt.cause == "") {
					t.Errorf("promises days from an administrator: %v, want %v:\n%s", got, tt.cause == "", text)
				}
				if !strings.Contains(text, tt.cause) {
					t.Errorf("the card does not say why no days can be added, %q:\n%s", tt.cause, text)
				}
				if strings.Contains(block, "</time> .") || strings.Contains(block, "ends .") {
					t.Errorf("a space before a full stop:\n%s", text)
				}
			})
		}
	}
}

// TestRefusedForGoodDeletionDate (F3): a reservation refused for good
// carries the date the controller deletes it: the view shows it as its
// deletion date, and the confirmation never presents it as the date pods
// are stopped.
func TestRefusedForGoodDeletionDate(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	refused := reservedAssignment("team-b", "refused", now.Add(-time.Minute), now.Add(time.Hour))
	at := metav1.NewTime(now.Add(14 * time.Minute))
	refused.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseFailed, DeleteAfter: &at,
		Consumers: []string{"pod-1"}, // as a confirmation is asked only while pods use it
		Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonOverStock,
			Message: "namespace team-b holds 100 GPU reservations"}}}
	v := s.srv.assignmentView(refused, true, reservation.Timed{}, now, nil)
	if v.DeleteAfter == nil || !v.DeleteAfter.Equal(at.UTC()) || v.DeleteText == "" || v.StopText != "" {
		t.Errorf("view: deleteAfter %v, deleteText %q, stopText %q; want the deletion date", v.DeleteAfter, v.DeleteText, v.StopText)
	}
	s.kube.put(refused)
	refused = s.kube.get("team-b", "refused")
	rec := s.do("GET", "/namespaces/team-b/assignments/refused/release?uid="+string(refused.UID), "alice")
	if body := rec.Body.String(); rec.Code != 200 || strings.Contains(body, "the reservation's deletion date") {
		t.Errorf("confirmation of a refused reservation: %d, shows its deletion date as a stop date", rec.Code)
	}
}

func TestReleaseConfirmation(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(23*time.Hour)))
	busy := s.kube.get("team-b", "busy")

	// The page links to the confirmation, a GET that writes nothing.
	rec := s.do("GET", "/namespaces/team-b/assignments/busy/release?uid="+string(busy.UID), "alice")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "pod-1") || !strings.Contains(body, `name="confirm" value="yes"`) ||
		!strings.Contains(body, `name="uid" value="`+string(busy.UID)+`"`) || !strings.Contains(body, `name="csrf_token" value="`) {
		t.Fatalf("confirmation: %d %s", rec.Code, body)
	}
	// It says when the pods are stopped: the release delay after the
	// release, not the end date plus the grace (decision 65).
	stop := controller.ReleaseStopAt(busy, controller.DefaultReleaseStopDelay, now)
	if want := timesMarked("Pods still running on " + stop.UTC().Format("2006-01-02 15:04 UTC") + " (15 minutes after the release, if you confirm now) are stopped then."); !strings.Contains(body, want) ||
		strings.Contains(body, "does not stop them") || strings.Contains(body, "grace period") {
		t.Errorf("confirmation lacks %q: %s", want, body)
	}
	// An expired assignment whose stop date comes before the release
	// delay: that stored date is the stop date (decision 65).
	expired := reservedAssignment("team-b", "expired", now.Add(-48*time.Hour), now.Add(-time.Hour))
	expired.Status.Phase = v1alpha1.PhaseExpired
	deleteAfter, podsStopAt := metav1.NewTime(now.Add(71*time.Hour)), metav1.NewTime(now.Add(5*time.Minute))
	expired.Status.DeleteAfter, expired.Status.PodsStopAt = &deleteAfter, &podsStopAt
	s.kube.put(expired)
	expired = s.kube.get("team-b", "expired")
	rec = s.do("GET", "/namespaces/team-b/assignments/expired/release?uid="+string(expired.UID), "alice")
	if want := timesMarked("Pods still running on " + podsStopAt.UTC().Format("2006-01-02 15:04 UTC") + " are stopped then."); rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
		t.Errorf("confirmation of an expired assignment: %d, lacks %q", rec.Code, want)
	}
	if rec := s.do("GET", "/namespaces/team-b/assignments/busy/release?uid=00000000-0000-4000-8000-999999999999", "alice"); rec.Code != http.StatusConflict {
		t.Errorf("confirmation of another version: %d", rec.Code)
	}
	if rec := s.do("GET", "/namespaces/team-c/assignments/busy/release?uid="+string(busy.UID), "alice"); rec.Code != 404 {
		t.Errorf("confirmation in a read-only namespace: %d", rec.Code)
	}
	// Without get on the object, the portal does not read it for the user.
	s2 := newTestServer(t)
	s2.kube.put(busy.DeepCopy())
	s2.sar.revoke(rule{"group:team-b-devs", "get", auth.APIGroup, "gpureservations", "", "team-b"})
	if rec := s2.do("GET", "/namespaces/team-b/assignments/busy/release?uid="+string(busy.UID), "alice"); rec.Code != 404 || strings.Contains(rec.Body.String(), "pod-1") {
		t.Errorf("confirmation without get: %d", rec.Code)
	}
	if !s2.sar.asked("get", "team-b", "busy") {
		t.Error("no access review of get gpureservations named busy")
	}
	// A POST without the confirmation answers with the confirmation.
	rec = s.postForm(t, "/namespaces/team-b/assignments/busy/release", "alice", url.Values{fieldUID: {string(busy.UID)}}, true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `name="confirm" value="yes"`) || len(s.kube.deleted) != 0 {
		t.Fatalf("unconfirmed release: %d deleted %d", rec.Code, len(s.kube.deleted))
	}
	form := releaseForm(busy)
	form.Set(fieldConfirm, confirmYes)
	if rec := s.postForm(t, "/namespaces/team-b/assignments/busy/release", "alice", form, true); rec.Code != http.StatusSeeOther || len(s.kube.deleted) != 1 {
		t.Fatalf("confirmed release: %d deleted %d", rec.Code, len(s.kube.deleted))
	}
}

func TestRenew(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long")
	failed := reservedAssignment("team-b", "failed", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(23*time.Hour))
	failed.Status.Phase = v1alpha1.PhaseFailed
	s.kube.put(failed)
	failed = s.kube.get("team-b", "failed")
	theirs := idleAssignment(s, "team-c", "theirs")

	path := "/namespaces/team-b/assignments/long/renew"
	for name, tt := range map[string]struct {
		path string
		form url.Values
		code int
	}{
		"read-only namespace":  {"/namespaces/team-c/assignments/theirs/renew", renewForm(theirs, "48h"), 403},
		"above the maximum":    {path, renewForm(long, "169h"), 422},
		"not a duration":       {path, renewForm(long, "forever"), 422},
		"no version":           {path, url.Values{fieldDuration: {"48h"}}, 422},
		"malformed generation": {path, url.Values{fieldDuration: {"48h"}, fieldUID: {string(long.UID)}, fieldGeneration: {"1a"}}, 422},
		"refused assignment":   {"/namespaces/team-b/assignments/failed/renew", renewForm(failed, "48h"), 409},
		"missing":              {"/namespaces/team-b/assignments/nope/renew", renewForm(long, "48h"), 404},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server mutated by the rows, checked after them
			if rec := s.postForm(t, tt.path, "alice", tt.form, true); rec.Code != tt.code {
				t.Errorf("code %d, want %d: %s", rec.Code, tt.code, rec.Body.String())
			}
		})
	}
	if len(s.kube.patches) != 0 {
		t.Fatalf("a refused renewal patched: %v", s.kube.patches)
	}
	rec := s.postForm(t, path, "alice", renewForm(long, "48h"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/namespaces#team-b/long" {
		t.Fatalf("renew: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.patches) != 1 || !strings.Contains(s.kube.patches[0], `"duration":"48h0m0s"`) || !strings.Contains(s.kube.patches[0], `"resourceVersion":"1"`) {
		t.Fatalf("patches %v", s.kube.patches)
	}
	if strings.Contains(s.kube.patches[0], "requester") || strings.Contains(s.kube.patches[0], "memory") {
		t.Errorf("the patch changes more than the duration: %s", s.kube.patches[0])
	}
	if !s.sar.asked("patch", "team-b", "long") {
		t.Error("no access review of patch gpureservations named long")
	}
	// An admission refusal is shown.
	s.kube.patchErr = apierrors.NewForbidden(gaResource, "long", errors.New("denied request: spec.duration 72h exceeds the maximum of 48h"))
	rec = s.postForm(t, path, "alice", renewForm(s.kube.get("team-b", "long"), "72h"), true)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "exceeds the maximum of 48h") {
		t.Fatalf("refused renewal: %d %s", rec.Code, rec.Body.String())
	}
}

func extendForm(a *v1alpha1.GPUReservation, days string) url.Values {
	return url.Values{fieldUID: {string(a.UID)}, fieldGeneration: {strconv.FormatInt(a.Generation, 10)}, fieldDays: {days}}
}

// TestExtendStopsAtMaximum (7k5): My reservations offers Extend, whole days
// added to the duration, bounded by the creation plus the level's maximum;
// the server checks again with the policy's words (reservation.Admit), and
// a stale version is refused.
func TestExtendStopsAtMaximum(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long") // 24h of level default's 168h
	now := s.clk.Now()
	full := reservedAssignment("team-b", "full", now.Add(-time.Hour), now.Add(167*time.Hour)) // at the maximum
	s.kube.put(full)
	body := namespacesBody(t, s)
	block := assignmentOf(t, body, "team-b", "long")
	// Decision 42: the days still addable, in days.
	// F9 wording M55: what is left and the maximum, in chips.
	const left = "You can add at most 6 more days (7 days maximum in total)."
	for _, want := range []string{`action="/namespaces/team-b/assignments/long/extend"`, `name="days"`, `max="6"`,
		`<span class="label">Up to 6 more days</span> <span class="label">7 days maximum in total</span>`} {
		if !strings.Contains(block, want) {
			t.Errorf("the Extend form lacks %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "/renew") || strings.Contains(block, "in total at level") {
		t.Errorf("My reservations still offers Renew or the old bound:\n%s", block)
	}
	if block := assignmentOf(t, body, "team-b", "full"); strings.Contains(block, "/extend") || !strings.Contains(block, "At the maximum: 7 days.") {
		t.Errorf("a reservation at the maximum offers Extend or does not say why not:\n%s", block)
	}
	path := "/namespaces/team-b/assignments/long/extend"
	for name, tt := range map[string]struct {
		form url.Values
		code int
		text string
	}{
		"zero days":       {extendForm(long, "0"), 422, "enter a whole number of days, at least 1."},
		"not a number":    {extendForm(long, "two"), 422, "enter a whole number of days, at least 1."},
		"past the bound":  {extendForm(long, "7"), 422, left},
		"no version":      {url.Values{fieldDays: {"1"}}, 422, formOutOfDate},
		"stale version":   {extendForm(&v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{UID: long.UID, Generation: 9}}, "1"), 409, changedMessage},
		"read-only space": {extendForm(long, "1"), 403, "not allowed"},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server, checked after the rows
			p := path
			if name == "read-only space" {
				p = "/namespaces/team-c/assignments/long/extend"
			}
			rec := s.postForm(t, p, "alice", tt.form, true)
			if rec.Code != tt.code || !strings.Contains(html.UnescapeString(rec.Body.String()), tt.text) {
				t.Errorf("code %d, want %d with %q: %s", rec.Code, tt.code, tt.text, textOf(rec.Body.String()))
			}
		})
	}
	if len(s.kube.patches) != 0 {
		t.Fatalf("a refused extension patched: %v", s.kube.patches)
	}
	rec := s.postForm(t, path, "alice", extendForm(long, "2"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/namespaces#team-b/long" {
		t.Fatalf("extend: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.patches) != 1 || !strings.Contains(s.kube.patches[0], `"duration":"72h0m0s"`) || !strings.Contains(s.kube.patches[0], `"resourceVersion":"1"`) ||
		strings.Contains(s.kube.patches[0], "kind") || strings.Contains(s.kube.patches[0], "approval") {
		t.Fatalf("patches %v", s.kube.patches)
	}
	if !s.sar.asked("patch", "team-b", "long") {
		t.Error("no fresh access review of patch gpureservations named long")
	}
	// Now 72h: 4 more days reach the maximum, 5 pass it.
	if block := assignmentOf(t, namespacesBody(t, s), "team-b", "long"); !strings.Contains(block, `max="4"`) {
		t.Errorf("after 2 days the form does not stop at 4:\n%s", block)
	}
}

// TestExtendBoundedByMaintenance (Part B): on a card in maintenance from a
// date, Extend offers the whole days that keep the end at or before the
// date, and says so; the reservation shows the chip and the condition's
// words; none when the date leaves no whole day. Decision 42: the sentence
// is the portal's, with the card's display name and the date once (the chip
// carries no date, the facts no field); the Admin view's panel says it once.
func TestExtendBoundedByMaintenance(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	from := now.Add(72 * time.Hour)
	s.invr.mu.Lock()
	s.invr.gpuPools[0].Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(from)}}
	s.invr.mu.Unlock()
	a := reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Status.Consumers, a.Status.ResourcePool = nil, "node-a"
	msg := "the card of SIM (GPU-0) is in maintenance from " + from.UTC().Format(time.RFC3339) + "; your reservation keeps running until it ends"
	a.Status.Conditions = append(a.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionMaintenance, Status: "True",
		Reason: v1alpha1.ReasonMaintenanceScheduled, Message: msg})
	s.kube.put(a)
	past := reservedAssignment("team-b", "past", now.Add(-time.Hour), now.Add(100*time.Hour))
	past.Status.Consumers, past.Status.ResourcePool = nil, "node-a"
	past.Status.Conditions = append(past.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionMaintenance, Status: "True",
		Reason: v1alpha1.ReasonMaintenanceScheduled, Message: msg})
	s.kube.put(past)
	date := from.UTC().Format("2006-01-02 15:04 UTC")
	body := namespacesBody(t, s)
	block := assignmentOf(t, body, "team-b", "long")
	sentence := timesMarked("Card SIM-A-80GB #1 goes into maintenance on " + date + ". Days cannot go past that date.")
	for _, want := range []string{`max="2"`, timesMarked("Up to 2 more days (maintenance " + date + ")"),
		`<span class="label label-yellow">Maintenance scheduled</span>`, sentence} {
		if strings.Count(block, want) != 1 {
			t.Errorf("the reservation does not carry once %q:\n%s", want, block)
		}
	}
	for _, not := range []string{"the card of SIM", "Card in maintenance from", `Maintenance ` + timesMarked(date)} {
		if strings.Contains(block, not) {
			t.Errorf("the reservation carries %q:\n%s", not, block)
		}
	}
	runs := timesMarked("Card SIM-A-80GB #1 goes into maintenance on " + date + ". Release it before then.")
	if block := assignmentOf(t, body, "team-b", "past"); strings.Count(block, runs) != 1 {
		t.Errorf("a reservation running past the date lacks %q:\n%s", runs, block)
	}
	// The Admin view's panel: once, the portal's words.
	rows := adminRows(t, s.do(http.MethodGet, "/admin", "root").Body.String(), "team-b/long")
	if n := strings.Count(rows, "goes into maintenance on"); n != 1 || strings.Contains(rows, "the card of SIM") {
		t.Errorf("the Admin panel says the maintenance %d times, or in the controller's words:\n%s", n, rows)
	}
	s.invr.mu.Lock()
	s.invr.gpuPools[0].Spec.Maintenance[0].From = metav1.NewTime(now.Add(24 * time.Hour))
	s.invr.mu.Unlock()
	s.clk.Advance(time.Hour) // past the inventory's cache
	if block := assignmentOf(t, namespacesBody(t, s), "team-b", "long"); strings.Contains(block, "/extend") {
		t.Errorf("Extend offered with no whole day left before the maintenance:\n%s", block)
	}
}

// TestMaintenanceOnAnUnhealthyCard: "Card unhealthy" wins over the
// maintenance chip; the maintenance date stays in the reservation's facts.
func TestMaintenanceOnAnUnhealthyCard(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	from := now.Add(72 * time.Hour)
	s.invr.mu.Lock()
	s.invr.gpuPools[0].Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(from)}}
	s.invr.mu.Unlock()
	a := reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Status.ResourcePool = "node-a"
	a.Status.Conditions = append(a.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionMaintenance, Status: "True", Reason: v1alpha1.ReasonMaintenanceScheduled, Message: "its card GPU-0 is in maintenance"},
		metav1.Condition{Type: v1alpha1.ConditionCardHealthy, Status: "False", Reason: v1alpha1.ReasonCardMemoryErrors, Message: "the card is unhealthy"})
	s.kube.put(a)
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "long")
	if !strings.Contains(block, "Card unhealthy") || strings.Contains(block, `<span class="label label-yellow">Maintenance`) {
		t.Errorf("chips: want Card unhealthy only:\n%s", block)
	}
	if want := timesMarked("goes into maintenance on " + from.UTC().Format("2006-01-02 15:04 UTC")); !strings.Contains(block, want) || strings.Contains(block, "Card in maintenance from") {
		t.Errorf("the reservation lacks the sentence %q, or keeps the field:\n%s", want, block)
	}
}

// TestAssignShowsMaintenanceNote (Part B, decided point 3): the card a
// request lands on is not known before placement, so the Assign page says
// how many cards of the pool are in maintenance and from when.
func TestAssignShowsMaintenanceNote(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	from := s.clk.Now().Add(72 * time.Hour).UTC()
	s.invr.mu.Lock()
	s.invr.gpuPools[0].Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(from)}}
	s.invr.mu.Unlock()
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	if want := timesMarked("1 card in maintenance from " + from.Format(time.RFC3339)); !strings.Contains(body, want) {
		t.Errorf("the Assign page lacks %q", want)
	}
	if got := maintenanceNote([]CardView{{Maintenance: "2027-01-02T00:00:00Z"}, {Maintenance: "2027-01-01T00:00:00Z"}, {}}); !strings.HasPrefix(got,
		"2 cards in maintenance, the first from 2027-01-01T00:00:00Z. Longer reservations use another card or wait.") {
		t.Errorf("note %q", got)
	}
}

// TestExtendExpired (7k5 review, Go M1, code-review 5): an expired
// reservation (a) proposes the days that bring its end past now plus the
// level's default, from that minimum; (b) fewer days are refused, 422, and
// nothing changes; (c) one the maximum cannot bring past now offers no
// Extend.
func TestExtendExpired(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	late := reservedAssignment("team-b", "late", now.Add(-48*time.Hour), now.Add(-24*time.Hour)) // ended a day ago
	late.Status.Phase, late.Status.Consumers = v1alpha1.PhaseExpired, nil
	s.kube.put(late)
	gone := reservedAssignment("team-b", "gone", now.Add(-170*time.Hour), now.Add(-146*time.Hour)) // created + 168h is past
	gone.Status.Phase, gone.Status.Consumers = v1alpha1.PhaseExpired, nil
	s.kube.put(gone)
	body := namespacesBody(t, s)
	if block := assignmentOf(t, body, "team-b", "late"); !strings.Contains(block, `name="days" value="3" min="2" max="6"`) {
		t.Errorf("(a) the form does not propose 2 days to reach now plus the default day:\n%s", block)
	}
	if block := assignmentOf(t, body, "team-b", "gone"); strings.Contains(block, "/extend") {
		t.Errorf("(c) Extend offered although the maximum ends in the past:\n%s", block)
	}
	path := "/namespaces/team-b/assignments/late/extend"
	rec := s.postForm(t, path, "alice", extendForm(s.kube.get("team-b", "late"), "1"), true)
	if want := "Adding 1 day is not enough. Add at least 2 days."; rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(textOf(rec.Body.String()), want) || len(s.kube.patches) != 0 {
		t.Errorf("(b) 1 day: %d %s (patches %d)", rec.Code, textOf(rec.Body.String()), len(s.kube.patches))
	}
	if rec := s.postForm(t, path, "alice", extendForm(s.kube.get("team-b", "late"), "2"), true); rec.Code != http.StatusSeeOther {
		t.Errorf("2 days: %d %s", rec.Code, textOf(rec.Body.String()))
	}
}

// TestExtendExpiredFromReserved (decision 85): an expired reservation whose
// duration counts from its first reservation (status.reservedAt, 23h after
// its creation) ended an hour ago, not a day ago: the form asks for one day
// at least, and one day is accepted.
func TestExtendExpiredFromReserved(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	late := reservedAssignment("team-b", "late", now.Add(-48*time.Hour), now.Add(-24*time.Hour)) // 24h
	reservedAt := metav1.NewTime(now.Add(-25 * time.Hour))
	expires := metav1.NewTime(reservedAt.Add(24 * time.Hour))
	late.Status.ReservedAt, late.Status.ExpiresAt = &reservedAt, &expires
	late.Status.Phase, late.Status.Consumers = v1alpha1.PhaseExpired, nil
	s.kube.put(late)
	if block := assignmentOf(t, namespacesBody(t, s), "team-b", "late"); !strings.Contains(block, `name="days" value="2" min="1" max="6"`) {
		t.Errorf("the form does not propose 1 day to reach now plus the default day:\n%s", block)
	}
	if rec := s.postForm(t, "/namespaces/team-b/assignments/late/extend", "alice", extendForm(s.kube.get("team-b", "late"), "1"), true); rec.Code != http.StatusSeeOther {
		t.Errorf("1 day: %d %s", rec.Code, textOf(rec.Body.String()))
	}
}

// TestExtendUnreadableSettings (7k5 review, code-review 4): an extension
// while the service levels cannot be read answers 503, not "no level".
func TestExtendUnreadableSettings(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long")
	s.kube.mu.Lock()
	s.kube.params.Data[teams.ParamLevels] = ""
	s.kube.mu.Unlock()
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/extend", "alice", extendForm(long, "1"), true)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(textOf(rec.Body.String()), textLevelsUnreadable) || len(s.kube.patches) != 0 {
		t.Errorf("extend: %d %s", rec.Code, textOf(rec.Body.String()))
	}
}

// TestLoweredMaximumKeepsAdminRenew (7k5 review, code-review 6): above a
// lowered maximum the Admin view keeps Renew, so an administrator can
// shorten; an active Lifetime, which never expires, shows no such banner.
func TestLoweredMaximumKeepsAdminRenew(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.mu.Lock()
	s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "gold" // at most 12h
	s.kube.mu.Unlock()
	s.kube.put(reservedAssignment("team-b", "over", now.Add(-time.Hour), now.Add(19*time.Hour))) // 20h
	if body := s.do("GET", "/admin", "root").Body.String(); !strings.Contains(body, `action="/admin/assignments/team-b/over/renew"`) {
		t.Errorf("the Admin view hides Renew above a lowered maximum:\n%s", textOf(mainContent(body)))
	}
	if rec := s.adminPost(t, "/admin/assignments/team-b/over/renew", "root", renewForm(s.kube.get("team-b", "over"), "10h"), true); rec.Code != http.StatusSeeOther {
		t.Errorf("shortening to 10h: %d %s", rec.Code, textOf(rec.Body.String()))
	}
	active := lifetimeRequest(s, "active", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}, v1alpha1.ReasonLifetimeActive)
	s.kube.put(active) // 24h, above gold's 12h
	if block := assignmentOf(t, s.do("GET", "/namespaces", "alice").Body.String(), "team-b", "active"); strings.Contains(block, "was lowered") {
		t.Errorf("an active Lifetime shows the lowered-maximum banner:\n%s", block)
	}
}

// TestRenewRouteRefusesLikeExtend (7k5 review, security L1): the user's
// kept renew route refuses an active Lifetime and a DurationAllowed False
// reservation, as Extend does.
func TestRenewRouteRefusesLikeExtend(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.put(lifetimeRequest(s, "active", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}, v1alpha1.ReasonLifetimeActive))
	lowered := reservedAssignment("team-b", "lowered", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(23*time.Hour))
	lowered.Status.Conditions = append(lowered.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonMaximumLowered, Message: "keeps its end date"})
	s.kube.put(lowered)
	for _, name := range []string{"active", "lowered"} {
		rec := s.postForm(t, "/namespaces/team-b/assignments/"+name+"/renew", "alice", renewForm(s.kube.get("team-b", name), "30h"), true)
		if rec.Code != http.StatusConflict {
			t.Errorf("renew %s: %d %s", name, rec.Code, textOf(rec.Body.String()))
		}
	}
	if len(s.kube.patches) != 0 {
		t.Fatalf("a refused renewal patched: %v", s.kube.patches)
	}
}

// TestControllerWordsEscaped (7k5 review, security L3): the controller's
// words shown with the "not active yet" chip and a DurationAllowed False
// banner are escaped, and the page names no administrator.
func TestControllerWordsEscaped(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	held := lifetimeRequest(s, "held", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "boss-admin"}, v1alpha1.ReasonNotRenewable)
	held.Status.Conditions[len(held.Status.Conditions)-1].Message = "approved: <script>alert(1)</script>"
	s.kube.put(held)
	lowered := reservedAssignment("team-b", "lowered", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(23*time.Hour))
	lowered.Status.Conditions = append(lowered.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonMaximumLowered, Message: "lowered <img src=x>"})
	s.kube.put(lowered)
	body := namespacesBody(t, s)
	for _, want := range []string{"Lifetime approved: not active yet", "approved: &lt;script&gt;alert(1)&lt;/script&gt;", "lowered &lt;img src=x&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, bad := range []string{"<script>alert", "<img src=x>", "boss-admin"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page contains %q", bad)
		}
	}
}

// TestExtendHidden (7k5): no Extend for an active Lifetime (it never
// expires) nor while DurationAllowed is False (its banner says why); a POST
// by hand is refused.
func TestExtendHidden(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	active := lifetimeRequest(s, "active", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "admin"}, v1alpha1.ReasonLifetimeActive)
	s.kube.put(active)
	lowered := reservedAssignment("team-b", "lowered", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(23*time.Hour))
	lowered.Status.Conditions = append(lowered.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionFalse,
		Reason: v1alpha1.ReasonMaximumLowered, Message: "keeps its end date; the maximum of level default is now 15 days, so it cannot be extended"})
	s.kube.put(lowered)
	body := namespacesBody(t, s)
	for _, name := range []string{"active", "lowered"} {
		if strings.Contains(assignmentOf(t, body, "team-b", name), "/extend") {
			t.Errorf("Extend offered for %s", name)
		}
	}
	if !strings.Contains(assignmentOf(t, body, "team-b", "lowered"), "the maximum of level default is now 15 days, so it cannot be extended") {
		t.Error("no banner for DurationAllowed False")
	}
	for _, name := range []string{"active", "lowered"} {
		rec := s.postForm(t, "/namespaces/team-b/assignments/"+name+"/extend", "alice", extendForm(s.kube.get("team-b", name), "1"), true)
		if rec.Code != http.StatusConflict {
			t.Errorf("POST extend %s: %d %s", name, rec.Code, textOf(rec.Body.String()))
		}
	}
	if len(s.kube.patches) != 0 {
		t.Fatalf("a refused extension patched: %v", s.kube.patches)
	}
}

func lifetimeForm(a *v1alpha1.GPUReservation) url.Values {
	return url.Values{fieldUID: {string(a.UID)}, fieldGeneration: {strconv.FormatInt(a.Generation, 10)}}
}

// TestRequestLifetimeAfterAStatusWrite (7k5 review, code-review 3): the
// controller wrote the status since the page was shown (resourceVersion
// moved, generation not): the request goes through, with the update's
// optimistic lock on the version read.
func TestRequestLifetimeAfterAStatusWrite(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	seen := idleAssignment(s, "team-b", "long")
	status := seen.DeepCopy()
	status.ResourceVersion = "5"
	status.Status.Consumers = []string{"pod-1"}
	s.kube.put(status)
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/lifetime", "alice", lifetimeForm(seen), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 1 {
		t.Fatalf("request after a status write: %d %s (writes %v)", rec.Code, textOf(rec.Body.String()), s.kube.writes)
	}
}

// TestRequestLifetime (7k5): a Timed reservation offers Request Lifetime; the
// POST checks update gpureservations afresh, applies to the object and the
// version the page showed (uid, resourceVersion: 409 when stale) and writes
// kind Lifetime, never an approval. A Lifetime request offers it no more.
func TestRequestLifetime(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long")
	path := "/namespaces/team-b/assignments/long/lifetime"
	block := assignmentOf(t, namespacesBody(t, s), "team-b", "long")
	for _, want := range []string{`action="` + path + `"`, `name="uid" value="` + string(long.UID) + `"`, `name="generation" value="1"`, "Request Lifetime"} {
		if !strings.Contains(block, want) {
			t.Errorf("the Request Lifetime form lacks %q:\n%s", want, block)
		}
	}
	stale := long.DeepCopy()
	stale.Generation = 9
	for name, tt := range map[string]struct {
		path string
		form url.Values
		code int
	}{
		"no version":          {path, url.Values{fieldUID: {string(long.UID)}}, 422},
		"stale version":       {path, lifetimeForm(stale), 409},
		"another object":      {path, lifetimeForm(&v1alpha1.GPUReservation{ObjectMeta: metav1.ObjectMeta{UID: "00000000-0000-4000-8000-000000000999", Generation: 1}}), 409},
		"read-only namespace": {"/namespaces/team-c/assignments/long/lifetime", lifetimeForm(long), 403},
		"missing":             {"/namespaces/team-b/assignments/nope/lifetime", lifetimeForm(long), 404},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server, checked after the rows
			if rec := s.postForm(t, tt.path, "alice", tt.form, true); rec.Code != tt.code {
				t.Errorf("code %d, want %d: %s", rec.Code, tt.code, textOf(rec.Body.String()))
			}
		})
	}
	if len(s.kube.writes) != 0 {
		t.Fatalf("a refused request wrote: %v", s.kube.writes)
	}
	rec := s.postForm(t, path, "alice", lifetimeForm(long), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/namespaces#team-b/long" {
		t.Fatalf("request Lifetime: %d %s", rec.Code, textOf(rec.Body.String()))
	}
	got := s.kube.get("team-b", "long")
	if got.Spec.Kind != v1alpha1.KindLifetime || got.Spec.Approval != nil || got.Spec.Duration.Duration != long.Spec.Duration.Duration {
		t.Errorf("spec after the request: %+v", got.Spec)
	}
	if !s.sar.asked("update", "team-b", "long") {
		t.Error("no fresh access review of update gpureservations named long")
	}
	// Requested: the form is gone and a second POST is refused.
	if block := assignmentOf(t, namespacesBody(t, s), "team-b", "long"); strings.Contains(block, path) {
		t.Errorf("Request Lifetime offered on a Lifetime request:\n%s", block)
	}
	if rec := s.postForm(t, path, "alice", lifetimeForm(got), true); rec.Code != http.StatusConflict || len(s.kube.writes) != 1 {
		t.Errorf("second request: %d (writes %v)", rec.Code, s.kube.writes)
	}
}

// TestRequestLifetimeNeedsUpdate (7k5): patch gpureservations, without
// update, is not enough to request a Lifetime.
func TestRequestLifetimeNeedsUpdate(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long")
	s.sar.revoke(rule{"group:team-b-devs", "update", auth.APIGroup, "gpureservations", "", "team-b"})
	if rec := s.postForm(t, "/namespaces/team-b/assignments/long/lifetime", "alice", lifetimeForm(long), true); rec.Code != http.StatusForbidden || len(s.kube.writes) != 0 {
		t.Errorf("without update: %d (writes %v)", rec.Code, s.kube.writes)
	}
}

// TestRenewAfterAStatusWrite: the controller wrote the status since the
// page was shown (resourceVersion moved, generation not): the renewal goes
// through, with the optimistic lock on the version read.
func TestRenewAfterAStatusWrite(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	seen := idleAssignment(s, "team-b", "long")
	status := seen.DeepCopy()
	status.ResourceVersion = "5"
	status.Status.Consumers = []string{"pod-1"}
	s.kube.put(status)
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/renew", "alice", renewForm(seen, "48h"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.patches) != 1 || !strings.Contains(s.kube.patches[0], `"resourceVersion":"5"`) {
		t.Fatalf("renewal after a status write: %d %v", rec.Code, s.kube.patches)
	}
}

// TestRenewOfAnotherVersion: the spec was changed since the page showed
// it, or between the handler's read and its patch; the renewal is refused
// and patches nothing.
func TestRenewOfAnotherVersion(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	seen := idleAssignment(s, "team-b", "long")
	changed := seen.DeepCopy()
	changed.ResourceVersion, changed.Generation = "2", 2
	changed.Spec.Duration = &metav1.Duration{Duration: 30 * time.Hour}
	s.kube.put(changed)
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/renew", "alice", renewForm(seen, "48h"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "changed since you opened the page") {
		t.Fatalf("renewal of the old generation: %d %s", rec.Code, rec.Body.String())
	}
	// Another object under the name.
	other := s.kube.get("team-b", "long")
	other.UID = "00000000-0000-4000-8000-999999999999"
	if rec := s.postForm(t, "/namespaces/team-b/assignments/long/renew", "alice", renewForm(other, "48h"), true); rec.Code != http.StatusConflict {
		t.Fatalf("renewal of another object: %d", rec.Code)
	}
	// Changed between the handler's read and its patch.
	current := s.kube.get("team-b", "long")
	s.kube.mu.Lock()
	s.kube.afterGet = func(stored *v1alpha1.GPUReservation) {
		stored.ResourceVersion, stored.Generation = "9", 3
		stored.Spec.Duration = &metav1.Duration{Duration: 20 * time.Hour}
	}
	s.kube.mu.Unlock()
	rec = s.postForm(t, "/namespaces/team-b/assignments/long/renew", "alice", renewForm(current, "48h"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "changed since you opened the page") {
		t.Fatalf("renewal changed under the handler: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.patches) != 0 || s.kube.get("team-b", "long").Spec.Duration.Duration != 20*time.Hour {
		t.Fatalf("patched: %v", s.kube.patches)
	}
}

// TestNamedRightAndFreshReviews: a delete right on another object name does
// not allow releasing this one, and every write asks again.
func TestNamedRightAndFreshReviews(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	long := idleAssignment(s, "team-b", "long")
	otherOne := idleAssignment(s, "team-b", "other-one")
	s.sar.revoke(rule{"group:team-b-devs", "delete", auth.APIGroup, "gpureservations", "", "team-b"})
	s.sar.grantNamed(rule{"group:team-b-devs", "delete", auth.APIGroup, "gpureservations", "", "team-b"}, "other-one")
	if rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(long), true); rec.Code != http.StatusForbidden {
		t.Fatalf("release with a right on another name: %d", rec.Code)
	}
	if rec := s.postForm(t, "/namespaces/team-b/assignments/other-one/release", "alice", releaseForm(otherOne), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("release with the right on its name: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.deleted) != 1 || s.kube.get("team-b", "long") == nil {
		t.Fatal("the wrong assignment was released")
	}
	// Two identical POSTs: two reviews, none answered from the cache.
	before := s.sar.countReviews("delete", "team-b", "long")
	for range 2 {
		s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(long), true)
	}
	if got := s.sar.countReviews("delete", "team-b", "long") - before; got != 2 {
		t.Fatalf("%d reviews for two writes, want 2", got)
	}
}

// TestWritesNeedTheExactRight: create pods alone, or the GPUReservation
// right alone, is not enough.
func TestWritesNeedTheExactRight(t *testing.T) {
	t.Parallel()
	podsOnly := func(s testServer) {
		for _, verb := range []string{"create", "patch", "delete"} {
			s.sar.revoke(rule{"group:team-b-devs", verb, auth.APIGroup, "gpureservations", "", "team-b"})
		}
	}
	assignmentsOnly := func(s testServer) {
		s.sar.revoke(rule{"group:team-b-devs", "create", "", "pods", "", "team-b"})
	}
	for name, tt := range map[string]struct {
		setup func(testServer)
		post  func(*testing.T, testServer) *httptest.ResponseRecorder
	}{
		"assign with create pods but not create gpureservations": {podsOnly, func(t *testing.T, s testServer) *httptest.ResponseRecorder {
			return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "x"), true)
		}},
		"assign with create gpureservations but not create pods": {assignmentsOnly, func(t *testing.T, s testServer) *httptest.ResponseRecorder {
			return s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "x"), true)
		}},
		"release without delete gpureservations": {podsOnly, func(t *testing.T, s testServer) *httptest.ResponseRecorder {
			return s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(s.kube.get("team-b", "long")), true)
		}},
		"renew without patch gpureservations": {podsOnly, func(t *testing.T, s testServer) *httptest.ResponseRecorder {
			return s.postForm(t, "/namespaces/team-b/assignments/long/renew", "alice", renewForm(s.kube.get("team-b", "long"), "48h"), true)
		}},
		"extend without patch gpureservations": {podsOnly, func(t *testing.T, s testServer) *httptest.ResponseRecorder {
			return s.postForm(t, "/namespaces/team-b/assignments/long/extend", "alice", extendForm(s.kube.get("team-b", "long"), "1"), true)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			idleAssignment(s, "team-b", "long")
			tt.setup(s)
			if rec := tt.post(t, s); rec.Code != http.StatusForbidden {
				t.Fatalf("code %d, want 403: %s", rec.Code, rec.Body.String())
			}
			if len(s.kube.created)+len(s.kube.deleted)+len(s.kube.patches) != 0 {
				t.Fatal("a write was made")
			}
		})
	}
	// Assign asks create gpureservations in the namespace.
	s := newTestServer(t)
	if rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "x"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("assign: %d", rec.Code)
	}
	if !s.sar.asked("create", "team-b", "") {
		t.Error("no access review of create gpureservations")
	}
}

// TestAssignmentListNeedsListRight: where alice may create pods but not
// list GPUReservations, no assignment is shown.
func TestAssignmentListNeedsListRight(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	idleAssignment(s, "team-b", "secret-one")
	s.sar.revoke(rule{"group:team-b-devs", "list", auth.APIGroup, "gpureservations", "", "team-b"})
	body := s.do("GET", "/namespaces", "alice").Body.String()
	if strings.Contains(body, "secret-one") || !strings.Contains(body, "You cannot see the reservations of this namespace") ||
		!strings.Contains(body, `id="quota-team-b"`) {
		t.Fatalf("page:\n%s", body)
	}
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	var got NamespaceView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 200 {
		t.Fatal(rec.Code, err)
	}
	if !got.AssignmentsHidden || len(got.Assignments) != 0 {
		t.Fatalf("API: %+v", got)
	}
}

func TestRateLimiterEvictsOldest(t *testing.T) {
	t.Parallel()
	clk := newFakeClock()
	l := newRateLimiter(1, time.Hour, maxRateBuckets, clk.Now)
	for i := range maxRateBuckets {
		l.allow(fmt.Sprint(i)) // each bucket emptied
		clk.Advance(time.Millisecond)
	}
	if !l.allow("new") || len(l.buckets) != maxRateBuckets {
		t.Fatalf("buckets %d", len(l.buckets))
	}
	if _, ok := l.buckets["0"]; ok {
		t.Error("the oldest bucket was kept")
	}
	if _, ok := l.buckets["1"]; !ok {
		t.Error("a newer bucket was evicted")
	}
}

// The writes that reach the API are what the limit counts (F8,
// ratelimit_test.go: a refused post is not one).
func TestWriteRateLimit(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for i := range WriteRateLimit {
		if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
			t.Fatalf("request %d: %d", i+1, code)
		}
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "80Gi", "1h", ""), true)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("request %d: %d, want 429", WriteRateLimit+1, rec.Code)
	}
	// Another identity has its own bucket.
	if code := validAssign(t, s, "root"); code == http.StatusTooManyRequests {
		t.Fatal("root limited by alice's requests")
	}
	// A token comes back after a sixth of the window.
	s.clk.Advance(WriteRateWindow / WriteRateLimit)
	if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
		t.Fatalf("after the refill: %d", code)
	}
	if code := validAssign(t, s, "alice"); code != http.StatusTooManyRequests {
		t.Fatalf("second after the refill: %d", code)
	}
}

func TestFormRoutes(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	for _, tt := range []struct {
		method, path string
		code         int
		allow        string
	}{
		{"PUT", "/namespaces/team-b/assignments/x/release", 405, "GET, HEAD, POST"},
		{"GET", "/namespaces/team-b/assignments/x/renew", 405, "POST"},
		{"GET", "/namespaces/team-b/assignments/x/extend", 405, "POST"},
		{"GET", "/namespaces/team-b/assignments/x/lifetime", 405, "POST"},
		{"PUT", "/assign", 405, "GET, HEAD, POST"},
		{"POST", "/namespaces", 405, "GET, HEAD"},
		{"GET", "/namespaces/team-b/assignments//release", 404, ""},
		{"GET", "/namespaces/team-b/assignments/x/delete", 404, ""},
	} {
		rec := s.do(tt.method, tt.path, "alice")
		if rec.Code != tt.code || rec.Header().Get("Allow") != tt.allow {
			t.Errorf("%s %s: %d Allow %q, want %d %q", tt.method, tt.path, rec.Code, rec.Header().Get("Allow"), tt.code, tt.allow)
		}
	}
	if got := s.srv.routeName("/namespaces/team-b/assignments/x/release"); got != routeRelease {
		t.Errorf("route label %q, want the pattern", got)
	}
	if got := s.srv.routeName("/api/v1/namespaces/team-b/assignments"); got != routeAPIAssignments {
		t.Errorf("route label %q, want the pattern", got)
	}
}

func TestMatchRoute(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		pattern, path string
		ok            bool
		vals          []string
	}{
		{"/a/{x}/b", "/a/1/b", true, []string{"x", "1"}},
		{"/a/{x}/b", "/a//b", false, nil},
		{"/a/{x}/b", "/a/1/2/b", false, nil},
		{"/a/{x}/b", "/a/1/c", false, nil},
		{"/a", "/a", true, nil},
		{"/a", "/a/", false, nil},
	} {
		vals, ok := matchRoute(tt.pattern, tt.path)
		if ok != tt.ok || strings.Join(vals, ",") != strings.Join(tt.vals, ",") {
			t.Errorf("matchRoute(%q, %q) = %v %v", tt.pattern, tt.path, vals, ok)
		}
	}
}

// patchNamespace records a patch of a namespace, which the portal must never
// make (it holds no right to).
func (k *fakeKube) patchNamespace(n *corev1.Namespace, patch client.Patch, _ []client.PatchOption) error {
	data, err := patch.Data(n)
	if err != nil {
		return err
	}
	k.nsPatches = append(k.nsPatches, string(data))
	return nil
}

func (k *fakeKube) namespacePatches() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.nsPatches
}

// teammateFixture adds to the fake cluster: team-b2 and team-b3 in team
// team-b (alice may not touch them), team-c2 in team-c (alice may only view
// team-c). team-b2 holds two devices, team-c2 one, team-b3 none.
func teammateFixture(t *testing.T) testServer {
	t.Helper()
	s := newTestServer(t)
	reader := s.srv.namespaces.reader.(*fakeReader)
	for ns, team := range map[string]string{"team-b2": "team-b", "team-b3": "team-b", "team-c2": "team-c"} {
		labelNamespace(s, ns, teams.DefaultTeamKey, team)
		reader.namespaces = append(reader.namespaces, namespace(ns, teamed(team)))
	}
	// The teammates' GPU comes from the inventory's cached list, the namespaces'
	// own pages from the portal's client: the fixture feeds both.
	put := func(ga *v1alpha1.GPUReservation) {
		s.kube.put(ga)
		s.invr.mu.Lock()
		s.invr.assignments = append(s.invr.assignments, *ga)
		s.invr.mu.Unlock()
	}
	now := s.clk.Now()
	for name, mem := range map[string]string{"secret-job-1": "20Gi", "secret-job-2": "40Gi"} {
		ga := reservedAssignment("team-b2", name, now.Add(-time.Hour), now.Add(5*time.Hour))
		ga.Spec.Memory, ga.Spec.Requester = sliceOf(mem), "carol"
		put(ga)
	}
	// Not holding a device: a pending reservation counts for nothing.
	pending := reservedAssignment("team-b2", "waiting-job", now, now.Add(time.Hour))
	pending.Status.Phase, pending.Status.Device = v1alpha1.PhasePending, ""
	put(pending)
	put(reservedAssignment("team-c2", "viewer-secret", now.Add(-time.Hour), now.Add(5*time.Hour)))
	return s
}

// TestTeamChipWithoutTeammates (F9 wording, Q5): where alice may deploy
// (team-b) the card names its team in one chip; the team's other namespaces
// and their reservations are not on the page.
func TestTeamChipWithoutTeammates(t *testing.T) {
	t.Parallel()
	s := teammateFixture(t)
	rec := s.do("GET", "/namespaces", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /namespaces: %d", rec.Code)
	}
	body := rec.Body.String()
	if card := cardOf(t, body, "team-b"); !strings.Contains(card, `<span class="label">Team team-b</span>`) || !strings.Contains(card, `<h3 id="team-team-b">Team limit</h3>`) {
		t.Errorf("team-b's card lacks its team chip or its limit:\n%s", textOf(card))
	}
	for _, hidden := range []string{"team-b2", "team-b3", "secret-job-1", "secret-job-2", "waiting-job", "carol", `class="team"`} {
		if strings.Contains(body, hidden) {
			t.Errorf("the page shows %q of the team's other namespaces", hidden)
		}
	}
}

// TestTeamChipOnlyForWritableNamespaces: a namespace the user may only view
// shows its own reservations, and no view of its team.
func TestTeamChipOnlyForWritableNamespaces(t *testing.T) {
	t.Parallel()
	s := teammateFixture(t)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	for _, hidden := range []string{"team-c2", "viewer-secret"} {
		if strings.Contains(body, hidden) {
			t.Errorf("the read-only namespace team-c shows %q", hidden)
		}
	}
	if card := cardOf(t, body, "team-c"); strings.Contains(card, "Team team-c") || strings.Contains(card, "Team limit") {
		t.Errorf("a team view in a read-only namespace: %s", textOf(card))
	}
}

// TestNamespacesNameNoOrganisation (F9 wording M11): the card names the team
// only, never its organisation, with the organisation key on or off.
func TestNamespacesNameNoOrganisation(t *testing.T) {
	t.Parallel()
	s := teammateFixture(t)
	if body := strings.ToLower(s.do("GET", "/namespaces", "alice").Body.String()); strings.Contains(body, "organisation") {
		t.Error("the page mentions organisations while the key is off")
	}
	s.kube.mu.Lock()
	s.kube.params.Data[teams.ParamOrgLabel] = divisionKey
	s.kube.mu.Unlock()
	labelNamespace(s, "team-b", divisionKey, "acme")
	reader := s.srv.namespaces.reader.(*fakeReader)
	reader.mu.Lock()
	for i := range reader.namespaces {
		if reader.namespaces[i].Name == "team-b" {
			reader.namespaces[i].Labels[divisionKey] = "acme"
		}
	}
	reader.mu.Unlock()
	// The keys and labels are read again once the access cache has expired.
	s.clk.Advance(s.srv.cfg.SARCacheTTL)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	if card := cardOf(t, body, "team-b"); strings.Contains(card, "acme") || !strings.Contains(card, "Team team-b") {
		t.Errorf("the card names the organisation, or not the team: %s", textOf(card))
	}
}

// TestTeamViewReadsPerPage: the team view reads nothing the page does not
// already read. The team keys and the labelled namespaces come from the
// listing's caches: no cluster-wide reservation list and no namespace list of
// the portal's own, at most one namespace list, and one parameters read
// beyond the listing's.
func TestTeamViewReadsPerPage(t *testing.T) {
	t.Parallel()
	s := teammateFixture(t)
	reader := s.srv.namespaces.reader.(*fakeReader)
	for _, page := range []string{"first", "second"} {
		lists0, params0 := reader.lists, s.kube.paramGets
		if rec := s.do("GET", "/namespaces", "alice"); rec.Code != http.StatusOK || !strings.Contains(cardOf(t, rec.Body.String(), "team-b"), "Team team-b") {
			t.Fatalf("%s page: %d, no team", page, rec.Code)
		}
		lists, params := reader.lists-lists0, s.kube.paramGets-params0
		wantParams := 2 // the listing's keys, then the page's own read
		if page == "second" {
			wantParams = 1 // the listing and its keys are cached
		}
		if lists > 1 || (page == "second" && lists != 0) {
			t.Errorf("%s page: %d namespace lists, want at most 1 (0 when cached)", page, lists)
		}
		if params != wantParams {
			t.Errorf("%s page: %d policy parameter reads, want %d", page, params, wantParams)
		}
		s.kube.mu.Lock()
		all, nss := s.kube.listKinds["*v1alpha1.GPUReservationList/"], s.kube.listKinds["*v1.NamespaceList/"]
		s.kube.mu.Unlock()
		if all != 0 || nss != 0 {
			t.Errorf("%s page: %d cluster-wide reservation lists and %d namespace lists of the portal's client, want none", page, all, nss)
		}
	}
}

// TestAddTeamsFailures: what addTeams does when a read fails. The
// namespace list unreadable: the views stay as they were. The inventory
// unreadable: the team shows with a fixed sentence in place of its limit,
// and the page still renders.
func TestAddTeamsFailures(t *testing.T) {
	t.Parallel()
	boom := errors.New("the API server is down")
	writable := func() []NamespaceView { return []NamespaceView{{Name: "team-b", Writable: true}} }
	t.Run("namespace list fails", func(t *testing.T) {
		t.Parallel()
		s := teammateFixture(t)
		reader := s.srv.namespaces.reader.(*fakeReader)
		reader.mu.Lock()
		reader.err = boom
		reader.mu.Unlock()
		views := writable()
		s.srv.addTeams(context.Background(), views, teams.Keys{Team: teams.DefaultTeamKey})
		if views[0].Team != "" || views[0].Pools != nil || views[0].PoolsProblem != "" {
			t.Errorf("the view changed with the namespace list failing: %+v", views[0])
		}
		if !strings.Contains(s.logs.String(), "listing the namespaces failed") {
			t.Errorf("no warning logged: %s", s.logs.String())
		}
	})
	t.Run("inventory fails", func(t *testing.T) {
		t.Parallel()
		s := teammateFixture(t)
		s.invr.mu.Lock()
		s.invr.listErr = boom
		s.invr.mu.Unlock()
		views := writable()
		s.srv.addTeams(context.Background(), views, teams.Keys{Team: teams.DefaultTeamKey})
		v := views[0]
		if v.Team != "team-b" || len(v.Pools) != 0 || !strings.Contains(v.PoolsProblem, "cannot be read now") {
			t.Errorf("the team view with the inventory failing: %+v", v)
		}
		body := s.do("GET", "/namespaces", "alice").Body.String()
		if card := textOf(cardOf(t, body, "team-b")); !strings.Contains(card, "The limit of the team cannot be read now.") || strings.Contains(card, "team-b2") {
			t.Errorf("the page with the inventory failing: %s", card)
		}
	})
}

// TestTeamViewUsesTheListingsKey: when the keys the page would read now differ
// from the ones its cached listing was made under (a listing served from the
// keys last read while they cannot be read), the team view is resolved under
// the listing's key and never says that a namespace the listing found has no
// team.
func TestTeamViewUsesTheListingsKey(t *testing.T) {
	t.Parallel()
	s := teammateFixture(t)
	if rec := s.do("GET", "/namespaces", "alice"); rec.Code != http.StatusOK {
		t.Fatalf("first page: %d", rec.Code)
	}
	// The listing can no longer read the keys and serves its cache under the
	// last ones; the server's own reading has meanwhile moved to another key.
	s.srv.namespaces.keys = func(context.Context) (teams.Keys, error) { return teams.Keys{}, errors.New("unreadable") }
	s.srv.listingKeys.mu.Lock()
	s.srv.listingKeys.keys, s.srv.listingKeys.at = teams.Keys{Team: squadKey}, s.clk.Now()
	s.srv.listingKeys.mu.Unlock()
	rec := s.do("GET", "/namespaces", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("second page: %d", rec.Code)
	}
	body := rec.Body.String()
	// "other" has no team in the fixture and says so; the listing's own do not.
	for _, ns := range []string{"team-b"} {
		if card := textOf(cardOf(t, body, ns)); strings.Contains(card, "has no team") || strings.Contains(card, "No team yet") {
			t.Errorf("the page says %s, which the listing found, has no team: %s", ns, card)
		}
	}
	if card := cardOf(t, body, "team-b"); !strings.Contains(card, `<span class="label">Team team-b</span>`) {
		t.Errorf("the team view is not resolved under the listing's key: %s", textOf(card))
	}
}

// TestConfirmPageLook (decision 45): the confirmation names the reservation,
// its namespace, pool and size, warns about the pods it lists in a compact
// list, and ends with the danger button "Release" and "Cancel" drawn as a
// link button back to the row.
func TestConfirmPageLook(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	rec := s.do(http.MethodGet, "/namespaces/team-b/assignments/busy/release?uid="+string(busy.UID), "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET the release confirmation: %d", rec.Code)
	}
	wantInOrder(t, "confirm", mainContent(rec.Body.String()),
		`<h1>Release team-b/busy?</h1>`,
		`<dt>Namespace</dt><dd>team-b</dd>`, `<dt>Pool and slice</dt><dd>`, `GB slice</dd>`,
		`<div class="alert alert-warning" role="alert">Pods use this GPU`,
		"This cannot be undone.",
		`<h2>Pods using it</h2>`,
		`<ul class="pod-list"><li><code>pod-1</code></li>`,
		`<form method="post" action="/namespaces/team-b/assignments/busy/release" class="inline-form confirm-actions">`,
		`<button type="submit" class="btn btn-danger">Release</button>`,
		`<a href="/namespaces#team-b/busy">Cancel</a>`,
	)
}

// Decision 45: every Release goes through the confirmation page, pods or
// not. My reservations offers a link to it and no release form; a POST
// without the confirmation answers with the page, which says what happens,
// and deletes nothing; the confirmed POST releases.
func TestReleaseAlwaysConfirms(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	idle := idleAssignment(s, "team-b", "long")
	idle.Status.Consumers = nil
	s.kube.put(idle)
	card := cardOf(t, namespacesBody(t, s), "team-b")
	if !strings.Contains(card, `href="/namespaces/team-b/assignments/long/release?uid=`+string(idle.UID)+`">Release…</a>`) || strings.Contains(card, `action="/namespaces/team-b/assignments/long/release"`) {
		t.Errorf("the row does not lead to the confirmation:\n%s", card)
	}
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", url.Values{fieldUID: {string(idle.UID)}}, true)
	if rec.Code != 200 || len(s.kube.deleted) != 0 {
		t.Fatalf("unconfirmed release: %d, deleted %d", rec.Code, len(s.kube.deleted))
	}
	wantInOrder(t, "confirm", mainContent(rec.Body.String()),
		`<h1>Release team-b/long?</h1>`,
		"The GPU is freed at once; this cannot be undone.",
		`name="confirm" value="yes"`,
		`<button type="submit" class="btn btn-danger">Release</button>`,
		`<a href="/namespaces#team-b/long">Cancel</a>`,
	)
	if rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", releaseForm(idle), true); rec.Code != http.StatusSeeOther || len(s.kube.deleted) != 1 {
		t.Fatalf("confirmed release: %d, deleted %d", rec.Code, len(s.kube.deleted))
	}
}

// TestAssignWholeCardDevices (decision 42): in a pool whose devices are whole
// cards, the Size select reads "1 card (80 GB)", and the page says a slice
// or a whole card, as the Help does.
func TestAssignWholeCardDevices(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.invr.mu.Lock()
	s.invr.slices = staticSlices(true)
	s.invr.mu.Unlock()
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	if !strings.Contains(body, `<option value="pool-a/80Gi" selected>SIM-A 80`+nb+`GB - 1 whole card - `) {
		t.Errorf("the Size select does not name the whole card:\n%s", textOf(mainContent(body)))
	}
	// F9 wording R1: no subtitle; the rows say a slice or a whole card.
	if strings.Contains(body, "Request a GPU slice, or a whole card, for one of your namespaces.") || !strings.Contains(body, "20"+nb+"GB slice") {
		t.Error("the page keeps its subtitle, or does not say a slice")
	}
}

// Security review of decision 42 (a quota refusal named at most ten
// namespaces), F9 wording R32: the refusal now names none, only what the
// team uses of its limit and what to do.
func TestQuotaRefusalNamesNoNamespace(t *testing.T) {
	t.Parallel()
	d := quota.Decision{Reason: v1alpha1.ReasonOverQuota, Used: resource.MustParse("240Gi"), Limit: resource.MustParse("200Gi")}
	for i := range 12 {
		d.ByNamespace = append(d.ByNamespace, quota.NamespaceUse{Namespace: fmt.Sprintf("ns-%02d", i), Used: resource.MustParse("20Gi")})
	}
	req := quota.Request{Team: "team-a", Pool: "pool-a", Namespace: "ns-00", Memory: resource.MustParse("20Gi")}
	got := quotaRefusal(d, req, "SIM-A", false)
	if want := "Your team: 240Gi of 200Gi used in SIM-A. No size fits in what is left of your team's limit. Release a reservation or ask an administrator for more."; got != want || strings.Contains(got, "ns-") {
		t.Errorf("quotaRefusal = %q, want %q", got, want)
	}
	if got := quotaRefusal(d, req, "SIM-A", true); !strings.Contains(got, "This request (20Gi) would go over your team's limit.") {
		t.Errorf("with a size: %q", got)
	}
}

// Round 5 of decision 42: a lifetime limit that exists but is full says so
// on the Reserve form and on My reservations; neither names the Approvals
// page, which a user never sees.
func TestLifetimeLimitFullIsSaid(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	setLifetimeLimit(s, "20Gi")
	activeLifetime(s, "team-b", "running", "20Gi")
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "timed", now.Add(-time.Hour), now.Add(23*time.Hour)))
	const full = "Your team's Lifetime limit here is full. Once approved, it waits for room."
	form := html.UnescapeString(s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String())
	if !strings.Contains(form, full) || strings.Contains(form, "Approvals page") {
		t.Errorf("the form does not say the limit is full:\n%s", textOf(mainContent(form)))
	}
	if block := html.UnescapeString(assignmentOf(t, namespacesBody(t, s), "team-b", "timed")); !strings.Contains(block, full) || strings.Contains(block, "Approvals page") {
		t.Errorf("My reservations does not say the limit is full:\n%s", block)
	}
}

// Round 5 of decision 42: the name field's pattern compiles under the
// browser's v flag: a hyphen inside a class is escaped.
func TestAssignNamePatternIsValid(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	m := regexp.MustCompile(`name="name"[^>]*pattern="([^"]*)"`).FindStringSubmatch(body)
	if m == nil || m[1] != `[a-z0-9]([a-z0-9\-]*[a-z0-9])?` {
		t.Errorf("pattern %v, want the hyphen escaped", m)
	}
	if _, err := regexp.Compile("^(?:" + m[1] + ")$"); err != nil {
		t.Error(err)
	}
}

// Round 8 of decision 42: a forged size is refused on the form, with the
// namespace and the pool kept and the pool named by its display name.
func TestAssignRefusesAForgedSizeOnTheForm(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "7Gi", "2h", "my-gpu"), true)
	body := rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "Pool SIM-A 80"+nb+"GB offers only: 20"+nb+"GB, 80"+nb+"GB.") || strings.Contains(body, "pool pool-a offers") {
		t.Errorf("a forged size: %d, the refusal does not name the pool by its display name:\n%s", rec.Code, textOf(mainContent(body)))
	}
	// The one list shows again with a row of the pool posted selected (F9 PR 3).
	for _, want := range []string{`<input type="hidden" name="namespace" value="team-b">`, `<option value="pool-a/20Gi" selected>`, `name="csrf_token"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the refused form lost %q", want)
		}
	}
}

// TestAssignPoolWithoutSizes (C3-4, decision 58, F15 d): a pool that
// publishes no size (its card is offline) is one greyed row "offline - no
// card online"; with no other pool there is no form; a post says why, never
// "offers: ." with an empty list.
func TestAssignPoolWithoutSizes(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.invr.mu.Lock()
	s.invr.slices = nil
	s.invr.gpuPools = nil
	s.invr.mu.Unlock()
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	if strings.Count(body, " - offline</li>") != 2 || strings.Contains(body, `id="size"`) || strings.Contains(body, ">Reserve</button>") {
		t.Errorf("want two greyed rows and no form:\n%s", textOf(mainContent(body)))
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", ""), true)
	got := textOf(mainContent(rec.Body.String()))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(got, "has no card online. Choose another pool.") || strings.Contains(got, "offers only: .") {
		t.Errorf("post to a pool without sizes: %d\n%s", rec.Code, got)
	}
	if n := len(s.kube.created); n != 0 {
		t.Errorf("%d assignments created", n)
	}
}

// TestAssignDuplicateNameSaysSo (C3-9, decision 60): a name a reservation of
// the namespace already has is refused in the portal's words, with the Name
// field marked, never with the API's "already exists".
func TestAssignDuplicateNameSaysSo(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	idleAssignment(s, "team-b", "g-one")
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "g-one"), true)
	body := rec.Body.String()
	got := textOf(mainContent(body))
	if rec.Code != http.StatusConflict ||
		!strings.Contains(got, "You already have a reservation named g-one in team-b; choose another name.") ||
		strings.Contains(got, "already exists") || strings.Contains(got, "gpureservations.") ||
		!strings.Contains(body, `id="name" name="name" value="g-one"`) || !strings.Contains(body, `aria-invalid="true"`) {
		t.Errorf("duplicate name: %d\n%s", rec.Code, got)
	}
}

// TestActingOnAReleasedReservationSaysSo (C3-10, decision 60): a Release or
// an Extend of a reservation gone since the page was opened (released in
// another tab) says it was already released and leads to My reservations,
// not "Not found" and the inventory.
func TestActingOnAReleasedReservationSaysSo(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	gone := idleAssignment(s, "team-b", "gone")
	s.kube.mu.Lock()
	delete(s.kube.assignments, "team-b/gone")
	s.kube.mu.Unlock()
	for name, tt := range map[string]struct {
		method, path string
		form         url.Values
	}{
		"release confirmation": {"GET", "/namespaces/team-b/assignments/gone/release?uid=" + string(gone.UID), nil},
		"release":              {"POST", "/namespaces/team-b/assignments/gone/release", releaseForm(gone)},
		"extend":               {"POST", "/namespaces/team-b/assignments/gone/extend", extendForm(gone, "1")},
	} {
		t.Run(name, func(t *testing.T) {
			var rec *httptest.ResponseRecorder
			if tt.method == "GET" {
				rec = s.do("GET", tt.path, "alice")
			} else {
				rec = s.postForm(t, tt.path, "alice", tt.form, true)
			}
			body := rec.Body.String()
			got := textOf(mainContent(body))
			if rec.Code != http.StatusNotFound || !strings.Contains(got, "This reservation was already released") ||
				strings.Contains(got, "Not found") || !strings.Contains(body, `href="/namespaces"`) {
				t.Errorf("%d\n%s", rec.Code, got)
			}
		})
	}
	if len(s.kube.deleted) != 0 {
		t.Error("a second release deleted something")
	}
}

// grantAliceTeamA makes team-a a second namespace alice may deploy to.
func grantAliceTeamA(s testServer) {
	s.sar.mu.Lock()
	defer s.sar.mu.Unlock()
	s.sar.rules = append(s.sar.rules,
		rule{"alice", "create", "", "pods", "", "team-a"},
		rule{"alice", "create", auth.APIGroup, "gpureservations", "", "team-a"},
		rule{"alice", "list", auth.APIGroup, "gpureservations", "", "team-a"},
	)
}

// TestAssignOneNamespaceIsShownAsText: a user who may deploy to exactly one
// namespace sees it as text with a hidden field, not as a list of one;
// with two or more the list is unchanged.
func TestAssignOneNamespaceIsShownAsText(t *testing.T) {
	t.Parallel()
	const (
		list   = `<select id="namespace" name="namespace">`
		hidden = `<input type="hidden" name="namespace" value="team-b">`
	)
	t.Run("one namespace", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		for _, path := range []string{"/assign", "/assign?namespace=team-b&pool=pool-a"} {
			body := mainContent(s.do("GET", path, "alice").Body.String())
			if strings.Contains(body, list) {
				t.Errorf("%s: a list of one namespace is offered", path)
			}
			if !strings.Contains(body, hidden) || !strings.Contains(textOf(body), "Namespace team-b") {
				t.Errorf("%s: the namespace is not shown as text with a hidden field:\n%s", path, body)
			}
		}
	})
	t.Run("two namespaces", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		grantAliceTeamA(s)
		body := mainContent(s.do("GET", "/assign", "alice").Body.String())
		for _, want := range []string{list, `<option value="">Choose a namespace</option>`, `<option value="team-a">team-a</option>`, `<option value="team-b">team-b</option>`} {
			if !strings.Contains(body, want) {
				t.Errorf("two namespaces: the form lacks %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, hidden) {
			t.Error("two namespaces: the namespace is a hidden field")
		}
	})
}

// moreOptions is the native disclosure that holds the Assign form's name and
// Lifetime.
const (
	moreOptions     = `<details class="more-options">`
	moreOptionsOpen = `<details class="more-options" open>`
)

// TestAssignMoreOptionsHoldNameLifetimeAndPool: the one list and the
// duration stay in the open; only the Lifetime box and the name are behind
// one closed <details>, in the form's own order (F9 PR 3: no pool choice is
// left to hide).
func TestAssignMoreOptionsHoldNameLifetimeAndPool(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := mainContent(s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String())
	wantInOrder(t, "the form", body, `id="size"`, `id="days"`, moreOptions, `<summary>More options</summary>`,
		`id="lifetime"`, `id="name"`, `</details>`, `>Reserve</button>`)
	if strings.Contains(body, moreOptionsOpen) || strings.Count(body, "<details") != 1 {
		t.Error("a fresh form has its More options open, or another disclosure")
	}
	// The team's limit left is one chip row in the open, not in the disclosure.
	wantInOrder(t, "the limit left", body, `id="size"`, `<p class="team-chips"><span class="label">Your team in `, moreOptions)
}

// TestAssignMoreOptionsOpenOnAnErrorInAHiddenField: a submitted form that
// holds a name, a Lifetime or an error in a field behind the disclosure shows
// it open, so the error and the value are in view; one that holds none of
// them shows it closed.
func TestAssignMoreOptionsOpenOnAnErrorInAHiddenField(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		form     func() url.Values
		code     int
		wantOpen bool
		wantText string
	}{
		{"invalid name", func() url.Values { return assignForm("team-b", "pool-a", "20Gi", "1h", "x y") }, 422, true, "Use lowercase letters, digits or hyphens. Start and end with a letter or digit. 63 characters maximum."},
		{"name taken", func() url.Values { return assignForm("team-b", "pool-a", "20Gi", "1h", "held") }, 409, true, "You already have a reservation named held in team-b; choose another name."},
		{"lifetime ticked, size refused", func() url.Values {
			f := assignForm("team-b", "pool-a", "99Gi", "1h", "")
			f.Set(fieldLifetime, confirmYes)
			return f
		}, 422, true, ""},
		{"error in a visible field only", func() url.Values { return assignForm("team-b", "pool-a", "99Gi", "1h", "") }, 422, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			now := s.clk.Now()
			s.kube.put(reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(5*time.Hour)))
			rec := s.postForm(t, routeAssign, "alice", tt.form(), true)
			if rec.Code != tt.code {
				t.Fatalf("POST: %d, want %d:\n%s", rec.Code, tt.code, rec.Body.String())
			}
			body := mainContent(rec.Body.String())
			if got := strings.Contains(body, moreOptionsOpen); got != tt.wantOpen || (!tt.wantOpen && !strings.Contains(body, moreOptions)) {
				t.Errorf("More options open = %v, want %v:\n%s", got, tt.wantOpen, body)
			}
			// The error shows once, under its field, not also in an alert.
			if tt.wantText != "" {
				if n := strings.Count(textOf(body), tt.wantText); n != 1 || strings.Contains(body, `class="alert alert-danger"`) {
					t.Errorf("%q shows %d times, or an alert repeats it:\n%s", tt.wantText, n, body)
				}
			}
		})
	}
}

// TestAssignResultInPlace: after a request the user is sent back to the
// request page, which shows the new reservation at the top: its name, size,
// namespace, state and a link to it on My reservations.
func TestAssignResultInPlace(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "my-gpu"), true)
	const to = "/assign?namespace=team-b&reserved=my-gpu"
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != to {
		t.Fatalf("POST /assign: %d Location %q", rec.Code, rec.Header().Get("Location"))
	}
	body := mainContent(s.do("GET", to, "alice").Body.String())
	// F9 wording R3: "Reservation <name> requested." and the link to it.
	wantInOrder(t, "the request page", body, `<div class="alert alert-success" role="status" id="reserved">`, "Reservation <strong>my-gpu</strong> requested.",
		`href="/namespaces#team-b%2fmy-gpu"`, `</div>`, `method="post" action="/assign"`)
}

// TestAssignResultInPlaceShowsOnlyWhatTheUserMayRead: the GET names a
// reservation; the page shows it only for a namespace the user may deploy to
// and a reservation she may get. Nothing of any other is echoed or shown.
func TestAssignResultInPlaceShowsOnlyWhatTheUserMayRead(t *testing.T) {
	t.Parallel()
	now := newFakeClock().Now()
	for _, tt := range []struct {
		name  string
		query string
		setup func(testServer)
	}{
		{"a namespace of another team", "namespace=team-a&reserved=secret-one", nil},
		{"a namespace she may only view", "namespace=team-c&reserved=secret-one", func(s testServer) {
			s.kube.put(reservedAssignment("team-c", "secret-one", now.Add(-time.Hour), now.Add(time.Hour)))
		}},
		{"a reservation she may not get", "namespace=team-b&reserved=secret-one", func(s testServer) {
			s.sar.revoke(rule{"group:team-b-devs", "get", auth.APIGroup, "gpureservations", "", "team-b"})
		}},
		{"a name that is not a name", "namespace=team-b&reserved=Secret_One%2F..", nil},
		{"a reservation that does not exist", "namespace=team-b&reserved=secret-one", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			s.kube.put(reservedAssignment("team-a", "secret-one", now.Add(-time.Hour), now.Add(time.Hour)))
			if tt.name == "a reservation she may not get" {
				s.kube.put(reservedAssignment("team-b", "secret-one", now.Add(-time.Hour), now.Add(time.Hour)))
			}
			if tt.setup != nil {
				tt.setup(s)
			}
			rec := s.do("GET", "/assign?"+tt.query, "alice")
			body := mainContent(rec.Body.String())
			if strings.Contains(body, `id="reserved"`) || strings.Contains(body, "secret-one") || strings.Contains(strings.ToLower(body), "secret_one") {
				t.Errorf("%d: the page shows or echoes the reservation:\n%s", rec.Code, body)
			}
		})
	}
}

// landedOnRequest tells whether rec sends the user back to the request page
// with the reservation named, without a flash (the alert on that page is the
// one announcement), and whether the request joined the waiting list.
func landedOnRequest(rec *httptest.ResponseRecorder) (joined, ok bool) {
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusSeeOther || u.Path != routeAssign || u.Query().Get(fieldReserved) == "" {
		return false, false
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			return false, false
		}
	}
	return u.Query().Get(fieldJoined) == confirmYes, true
}

// TestAssignResultSaysItOnce: the request page announces a new reservation
// in one alert, which starts "Reservation <name> requested."; one that joined the
// waiting list says so there, in words that never promise a position below.
func TestAssignResultSaysItOnce(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	idleAssignment(s, "team-b", "mine")
	for _, tt := range []struct {
		name, query string
		wantWait    bool
	}{
		{"placed", "namespace=team-b&reserved=mine", false},
		{"joined the waiting list", "namespace=team-b&reserved=mine&joined=yes", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := s.do("GET", "/assign?"+tt.query, "alice")
			body := mainContent(rec.Body.String())
			got := textOf(body)
			if n := strings.Count(got, "Reservation mine requested."); n != 1 || !strings.Contains(body, `role="status" id="reserved">`+"\n  <p>Reservation <strong>mine</strong> requested.") {
				t.Errorf("the announcement shows %d times or does not lead the alert:\n%s", n, body)
			}
			if flashAlert.MatchString(body) {
				t.Error("a flash toast repeats the alert")
			}
			wait := "The pool is full, so it waits in line. Waiting counts towards your reserved time."
			if strings.Contains(got, wait) != tt.wantWait {
				t.Errorf("waiting sentence shown = %v, want %v:\n%s", !tt.wantWait, tt.wantWait, got)
			}
			if strings.Contains(got, "position shows below") || strings.Contains(got, "controller") {
				t.Errorf("the alert promises a position below or names the controller:\n%s", got)
			}
		})
	}
}

// TestAssignSizeFirst (proposal PR 4): with no pool chosen and two or more
// pools open, the form lists each pool's sizes as its own option (value
// pool/size, that pool's own free count); a pick is checked exactly as a
// pool-first request for that pool and size.
func TestAssignSizeFirst(t *testing.T) {
	t.Parallel()
	pick := func(pool, size string) url.Values {
		f := assignForm("team-b", "", "", "1h", "")
		f.Set(fieldPick, pool+"/"+size)
		return f
	}
	t.Run("the form lists each pool's sizes with its own free count", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		poolBPublishes20(s)
		body := mainContent(s.do("GET", "/assign?namespace=team-b", "alice").Body.String())
		// Every row names its GPU (F9 PR 3).
		for _, want := range []string{`<select id="size" name="pick">`,
			`<option value="pool-a/20Gi" selected>SIM-A 80` + nb + `GB - 20` + nb + `GB slice - 5 of 8 free</option>`,
			`<option value="pool-b/20Gi">&lt;script&gt;alert(1)&lt;/script&gt; 80` + nb + `GB - 20` + nb + `GB slice - 3 of 4 free</option>`,
			`<option value="pool-a/80Gi">SIM-A 80` + nb + `GB - 1 whole card - full - nobody waiting</option>`} {
			if !strings.Contains(body, want) {
				t.Errorf("the size-first form lacks %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "12 free") || strings.Contains(body, "pools)") {
			t.Error("the form sums the free counts of two pools")
		}
		if post := body[strings.Index(body, `method="post"`):]; strings.Contains(post, `<input type="hidden" name="pool"`) || strings.Contains(post, `type="radio"`) {
			t.Error("the form fixes a pool or asks for one before the size")
		}
	})
	t.Run("a pick creates the request in its pool", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		poolBPublishes20(s)
		for _, tt := range []struct{ pool, size string }{{"pool-a", "80Gi"}, {"pool-b", "20Gi"}} {
			rec := s.postForm(t, routeAssign, "alice", pick(tt.pool, tt.size), true)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("POST %s/%s: %d %s", tt.pool, tt.size, rec.Code, textOf(mainContent(rec.Body.String())))
			}
			ga := s.kube.created[len(s.kube.created)-1]
			if ga.Spec.Pool != tt.pool || ga.Spec.Memory.String() != tt.size {
				t.Errorf("pick %s/%s created pool %s size %s", tt.pool, tt.size, ga.Spec.Pool, ga.Spec.Memory.String())
			}
		}
	})
	t.Run("one pool over quota and the other full", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		poolBPublishes20(s)
		setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { q := qty("10Gi"); sp.TeamQuota = &q })
		s.invr.mu.Lock()
		for i, d := range []string{"card-0-part-0", "card-0-part-1", "card-0-part-3"} {
			s.invr.assignments = append(s.invr.assignments, assignment("fill"+strconv.Itoa(i), "pool-b", "node-b", d, v1alpha1.PhaseReserved))
		}
		s.invr.mu.Unlock()
		body := mainContent(s.do("GET", "/assign?namespace=team-b", "alice").Body.String())
		got := textOf(body)
		for _, want := range []string{`<option value="pool-a/20Gi" disabled>SIM-A 80` + nb + `GB - 20` + nb + `GB slice - over your team&#39;s limit</option>`,
			`GB slice - full - nobody waiting</option>`} {
			if !strings.Contains(body, want) {
				t.Errorf("the form lacks %q:\n%s", want, body)
			}
		}
		// The full pool's row says who waits; the wait is said once under
		// the list (F9 wording R9); the full pool's option is the one
		// selected: pool-a may not be taken.
		if strings.Count(got, "Your reservation will wait for a free slice.") != 1 || strings.Contains(got, "80 GB: 20 GB:") {
			t.Errorf("no waiting sentence, or more than one:\n%s", got)
		}
		if strings.Contains(body, `<option value="pool-a/20Gi" selected`) {
			t.Error("the pool over quota is selected")
		}
		rec := s.postForm(t, routeAssign, "alice", pick("pool-a", "20Gi"), true)
		if b := rec.Body.String(); rec.Code != http.StatusConflict || len(s.kube.created) != 0 || !strings.Contains(b, `name="pick"`) || !strings.Contains(b, `aria-invalid="true"`) {
			t.Errorf("POST of the pool over quota: %d created %d; the size-first form shows again with the size marked invalid: %v", rec.Code, len(s.kube.created), strings.Contains(b, `name="pick"`))
		}
		rec = s.postForm(t, routeAssign, "alice", pick("pool-b", "20Gi"), true)
		if rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 || s.kube.created[0].Spec.Pool != "pool-b" || !strings.Contains(rec.Header().Get("Location"), "joined=yes") {
			t.Errorf("POST of the full pool: %d created %d Location %q", rec.Code, len(s.kube.created), rec.Header().Get("Location"))
		}
	})
	t.Run("a stale or forged pick is refused and nothing is created", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			name, value string
			setup       func(testServer)
		}{
			{"a size the pool does not publish", "pool-b/80Gi", nil},
			{"a pool the team does not have", "pool-z/20Gi", nil},
			{"a pool that exists but is not open to the team", "pool-b/20Gi", func(s testServer) {
				setPoolSpec(s, "pool-b", func(sp *v1alpha1.GPUPoolSpec) { sp.Default, sp.Level = new(false), "gold" })
			}},
			{"a pool switched off since the form was shown", "pool-a/20Gi", func(s testServer) {
				s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", false, "20Gi", "80Gi"), gpuPool("pool-b", true, "20Gi")}
			}},
			{"no slash", "pool-a", nil},
			{"two slashes", "pool-a/20Gi/x", nil},
			{"empty", "", nil},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newTestServer(t)
				poolBPublishes20(s)
				if tt.setup != nil {
					tt.setup(s)
				}
				f := assignForm("team-b", "", "", "1h", "")
				f.Set(fieldPick, tt.value)
				rec := s.postForm(t, routeAssign, "alice", f, true)
				if rec.Code != http.StatusUnprocessableEntity || len(s.kube.created) != 0 {
					t.Errorf("POST pick %q: %d created %d %s", tt.value, rec.Code, len(s.kube.created), textOf(mainContent(rec.Body.String())))
				}
			})
		}
	})
	t.Run("the pool-first POST is unchanged", func(t *testing.T) {
		t.Parallel()
		s := newTestServer(t)
		poolBPublishes20(s)
		rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-b", "20Gi", "1h", ""), true)
		if rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 || s.kube.created[0].Spec.Pool != "pool-b" {
			t.Fatalf("POST: %d created %d", rec.Code, len(s.kube.created))
		}
		rec = s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-b", "80Gi", "1h", ""), true)
		if rec.Code != http.StatusUnprocessableEntity || len(s.kube.created) != 1 {
			t.Errorf("a forged pool and size pair: %d created %d", rec.Code, len(s.kube.created))
		}
	})
}

// poolBPublishes20 makes pool-b publish only the 20 GB size, pool-a 20 and
// 80: the one size both offer is the tie.
func poolBPublishes20(s testServer) {
	s.invr.gpuPools = []v1alpha1.GPUPool{gpuPool("pool-a", true, "20Gi", "80Gi"), gpuPool("pool-b", true, "20Gi")}
}

// TestAssignSizeFirstNotesNameTheirPool: on the size-first form the lifetime
// and maintenance notes are said per pool, each prefixed with the pool's
// title; and a bad or taken name shows the size-first form again, with the
// error under the name field and the size kept.
func TestAssignSizeFirstNotesNameTheirPool(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	poolBPublishes20(s)
	from := s.clk.Now().Add(72 * time.Hour).UTC()
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) {
		sp.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(from)}}
	})
	got := textOf(mainContent(s.do("GET", "/assign?namespace=team-b", "alice").Body.String()))
	for _, want := range []string{
		"SIM-A 80 GB: " + lifetimeZeroText,
		"<script>alert(1)</script> 80 GB: " + lifetimeZeroText,
		"SIM-A 80 GB: 1 card in maintenance from",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the size-first form lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "<script>alert(1)</script> 80 GB: 1 card in maintenance") {
		t.Error("the maintenance of pool-a is said for pool-b")
	}
	idleAssignment(s, "team-b", "held")
	for _, tt := range []struct {
		name, reservation string
		code              int
	}{{"bad name", "x y", http.StatusUnprocessableEntity}, {"taken name", "held", http.StatusConflict}} {
		f := assignForm("team-b", "", "", "1h", tt.reservation)
		f.Set(fieldPick, "pool-a/80Gi")
		rec := s.postForm(t, routeAssign, "alice", f, true)
		body := mainContent(rec.Body.String())
		if rec.Code != tt.code || !strings.Contains(body, `<select id="size" name="pick"`) || !strings.Contains(body, `<option value="pool-a/80Gi" selected>`) ||
			!strings.Contains(body, `aria-invalid="true"`) || strings.Contains(body, `class="alert alert-danger"`) {
			t.Errorf("%s: %d, want the size-first form with 80 GB kept and the error under the name:\n%s", tt.name, rec.Code, body)
		}
	}
}

// Decision 71: a request over quota only because of reservations flagged
// DevicePublished False is still refused by the form, and the refusal names
// that cause and that deleting them frees the quota.
func TestQuotaRefusalNamesFlaggedReservations(t *testing.T) {
	t.Parallel()
	limit := resource.MustParse("80Gi")
	mk := func(held ...quota.Holding) *assignPage {
		return &assignPage{standing: &poolStanding{Access: pools.Access{Limit: &limit}, Held: held}}
	}
	live := quota.Holding{Namespace: "ns-a", Name: "live", Memory: resource.MustParse("40Gi")}
	lost := quota.Holding{Namespace: "ns-a", Name: "lost", Memory: resource.MustParse("40Gi"), Unpublished: true}
	req := quota.Request{Team: "team-a", Pool: "pool-a", Namespace: "ns-a", Memory: resource.MustParse("40Gi")}
	for _, c := range []struct {
		name    string
		p       *assignPage
		flagged bool
	}{
		{"over because of a flagged one", mk(live, lost), true},
		{"over without the flagged ones", mk(
			quota.Holding{Namespace: "ns-a", Name: "big", Memory: resource.MustParse("80Gi")}, lost), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := quota.Check(req, c.p.standing.limits(), c.p.standing.Held)
			if d.Allowed {
				t.Fatal("the case needs a refusal")
			}
			got := c.p.refusal(d, req, false)
			if !strings.Contains(got, "Release a reservation or ask an administrator for more.") {
				t.Errorf("the refusal is no longer a refusal: %s", got)
			}
			if has := strings.Contains(got, "whose slice is offline"); has != c.flagged {
				t.Errorf("flagged sentence present %v, want %v:\n%s", has, c.flagged, got)
			}
		})
	}
}

// Final campaign, R6 L2: a write refused 429 never reached the API, so it
// leaves the inventory cache alone; one that did expires it.
func TestRefusedWriteKeepsTheInventoryCache(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	built := func() bool {
		inv := s.srv.inventory
		inv.mu.Lock()
		defer inv.mu.Unlock()
		return !inv.built.IsZero()
	}
	s.do(http.MethodGet, routeInventory, "root")
	if !built() {
		t.Fatal("the inventory page left no cached view")
	}
	for i := range WriteRateLimit {
		if code := validAssign(t, s, "alice"); code != http.StatusSeeOther {
			t.Fatalf("request %d: %d", i+1, code)
		}
	}
	if built() {
		t.Fatal("a write that went through left the inventory cache in place")
	}
	s.do(http.MethodGet, routeInventory, "root")
	if code := validAssign(t, s, "alice"); code != http.StatusTooManyRequests {
		t.Fatalf("request past the limit: %d, want 429", code)
	}
	if !built() {
		t.Error("a write refused with 429 expired the inventory cache")
	}
}

// TestAssignShowButtonOnlyWhenItChangesSomething: a submit button that would
// reload the same page is never offered (Show sizes is gone, F9 PR 3).
func TestAssignShowButtonOnlyWhenItChangesSomething(t *testing.T) {
	t.Parallel()
	// F9 PR 3: no button reloads the same page. One namespace: no reload
	// button at all. Two or more: one, "Use this namespace", beside the list
	// of namespaces, since the sizes follow the namespace's team and level.
	const use = `<button type="submit" class="btn btn-secondary">Use this namespace</button>`
	buttons := func(s testServer, path string) string {
		body := mainContent(s.do("GET", path, "alice").Body.String())
		return strings.Join(regexp.MustCompile(`<button [^>]*>[^<]*</button>`).FindAllString(body, -1), "\n")
	}
	for _, path := range []string{"/assign?namespace=team-b&pool=pool-a", "/assign?namespace=team-b", "/assign?namespace=team-b&pool=unknown"} {
		if got := buttons(newTestServer(t), path); strings.Contains(got, "Show") || strings.Contains(got, use) || !strings.Contains(got, ">Reserve<") {
			t.Errorf("%s, one namespace: buttons\n%s", path, got)
		}
	}
	s := newTestServer(t)
	grantAliceTeamA(s)
	if got := buttons(s, "/assign?namespace=team-b&pool=pool-a"); strings.Count(got, use) != 1 || strings.Contains(got, "Show") {
		t.Errorf("two namespaces: buttons\n%s", got)
	}
	s = newTestServer(t)
	delete(s.kube.namespaces["team-b"].Labels, teams.DefaultTeamKey) // no team: nothing is offered
	if got := buttons(s, "/assign?namespace=team-b"); strings.Contains(got, "Show") || strings.Contains(got, ">Reserve<") {
		t.Errorf("no GPU type to choose: buttons\n%s", got)
	}
}

// TestReleaseConfirmationWithoutUID (F17): a release link opened without ?uid
// opens the confirmation of the current version, not a 409; a wrong uid still
// answers 409, and the confirmation's POST keeps the uid check.
func TestReleaseConfirmationWithoutUID(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(23*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	rec := s.do("GET", "/namespaces/team-b/assignments/busy/release", "alice")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `name="uid" value="`+string(busy.UID)+`"`) || !strings.Contains(body, `name="confirm" value="yes"`) {
		t.Errorf("release without uid: %d %s", rec.Code, body)
	}
	if rec := s.do("GET", "/namespaces/team-b/assignments/busy/release?uid=00000000-0000-4000-8000-999999999999", "alice"); rec.Code != http.StatusConflict {
		t.Errorf("release of another version: %d", rec.Code)
	}
}

// F1: the controller refuses a request the portal's snapshot let through (a
// reservation made seconds before has no status yet, so the portal cannot
// count it). The page then shows an error, not the green success alert, and
// names the GPU type by its title, never by the pool's object name.
func TestAssignResultFailedIsAnError(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	at := metav1.NewTime(s.clk.Now().Add(time.Hour))
	failed := reservedAssignment("team-b", "refused", s.clk.Now().Add(-time.Minute), s.clk.Now().Add(time.Hour))
	failed.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhaseFailed, DeleteAfter: &at,
		Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonOverQuota,
			Message: "team team-b is over its GPU quota in pool pool-a: it holds 40 GB of 40 GB. No reservation is queued for quota: release one, or ask an administrator to raise the quota, then request again."}}}
	s.kube.put(failed)
	body := reservedAlert(s.do("GET", "/assign?namespace=team-b&reserved=refused", "alice").Body.String())
	got := textOf(body)
	if strings.Contains(body, "alert-success") || !strings.Contains(body, `class="alert alert-danger" role="alert" id="reserved"`) {
		t.Errorf("a Failed reservation is not shown as an error:\n%s", body)
	}
	for _, want := range []string{"refused was refused.", "SIM-A 80 GB", "release one", "See it on My reservations"} {
		if !strings.Contains(strings.ToLower(got), strings.ToLower(want)) {
			t.Errorf("the error lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "pool-a") {
		t.Errorf("the error names the pool object, not the GPU type:\n%s", got)
	}
}

// F2 and F12: right after a request the status is not known, so the alert
// shows no phase chip; a request on a waiting list says so once.
func TestAssignResultShowsNoGuessedPhase(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	idleAssignment(s, "team-b", "mine")
	waiting := idleAssignment(s, "team-b", "queued")
	waiting.Status.Phase = v1alpha1.PhasePending
	waiting.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "False", Reason: v1alpha1.ReasonNoCapacity, Message: "no free device"}}
	s.kube.put(waiting)
	body := reservedAlert(s.do("GET", "/assign?namespace=team-b&reserved=mine", "alice").Body.String())
	if strings.Contains(body, `<span class="label`) || !strings.Contains(textOf(body), "See it on My reservations") {
		t.Errorf("the alert shows a phase, or does not send the user to My reservations for it:\n%s", body)
	}
	got := textOf(reservedAlert(s.do("GET", "/assign?namespace=team-b&reserved=queued&joined=yes", "alice").Body.String()))
	if n := strings.Count(got, "waits in line"); n != 1 {
		t.Errorf("the waiting-list alert says it %d times, want once:\n%s", n, got)
	}
}

// F13: a request for a device that is a whole card is never announced by its
// memory; F9 wording R3: the announcement names the reservation only, its
// size is on My reservations.
func TestAssignResultNamesAWholeCard(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	card := idleAssignment(s, "team-b", "card")
	card.Spec.Memory = sliceOf("80Gi")
	s.kube.put(card)
	got := textOf(reservedAlert(s.do("GET", "/assign?namespace=team-b&reserved=card", "alice").Body.String()))
	if !strings.Contains(got, "Reservation card requested.") || strings.Contains(got, "80 GB") {
		t.Errorf("a whole card is announced by its memory:\n%s", got)
	}
}

// F11: the days field says its real bounds and speaks of days only.
func TestAssignDaysErrorsGiveTheBounds(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.kube.mu.Lock()
	s.kube.params.Data["timedDefault.default"], s.kube.params.Data["timedMaximum.default"] = "72h", "720h"
	s.kube.mu.Unlock()
	for _, days := range []string{"99999", "abc", "", "0", "-2"} {
		rec := s.postForm(t, routeAssign, "alice", daysForm("team-b", "pool-a", "20Gi", days), true)
		got := textOf(mainContent(rec.Body.String()))
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(got, "enter a whole number of days from 1 to 30") || strings.Contains(got, "24h") {
			t.Errorf("days %q: %d %s", days, rec.Code, got)
		}
	}
}

// F14: with several GPU types open the Lifetime hint is one line each.
func TestAssignLifetimeHintIsOneLinePerPool(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	poolBPublishes20(s)
	body := mainContent(s.do("GET", "/assign?namespace=team-b", "alice").Body.String())
	note := body[strings.Index(body, `id="lifetime-note"`):]
	note = note[:strings.Index(note, "</div>")]
	if n := strings.Count(note, "<p>"); n < 2 {
		t.Errorf("the Lifetime hint has %d lines, want one per GPU type:\n%s", n, note)
	}
}

// reservedAlert is the alert of the reservation just requested, without the
// form below it.
func reservedAlert(page string) string {
	i := strings.Index(page, `id="reserved"`)
	if i < 0 {
		return ""
	}
	alert, _, _ := strings.Cut(page[strings.LastIndex(page[:i], "<div"):], "</div>")
	return alert
}

// The controller's words name a pool by its object name; only the whole name
// becomes the title, never a piece of a team, namespace or other pool name.
func TestReplaceNameOnlyWholeNames(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, in, want string }{
		{"in a team name", "team ml-a100-lab is over its quota in pool a100: x.", "team ml-a100-lab is over its quota in pool A100 80 GB: x."},
		{"in another pool name", "pool a100-mig and pool a100.", "pool a100-mig and pool A100 80 GB."},
		{"with dots", "pool a100 and ns a100.lab", "pool A100 80 GB and ns a100.lab"},
		{"at the ends", "a100", "A100 80 GB"},
		{"not there", "nothing", "nothing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := replaceName(tt.in, "a100", "A100 80 GB"); got != tt.want {
				t.Errorf("replaceName(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// A form that may hold one day says so, not "from 1 to 1".
func TestParseDaysOneDayMax(t *testing.T) {
	t.Parallel()
	if _, err := parseDays("x", 1); err == nil || err.Error() != "enter 1 day" {
		t.Errorf("parseDays(x, 1) = %v, want \"enter 1 day\"", err)
	}
}

// assignAlert is the text of the error alert above the Reserve form, "" when
// there is none.
func assignAlert(body string) string {
	return textOf(regexp.MustCompile(`(?s)<div class="alert alert-danger" role="alert">.*?</div>`).FindString(body))
}

// sizeList is the one list of the Reserve form: the options of its select.
func sizeList(t *testing.T, body string) []string {
	t.Helper()
	sel := regexp.MustCompile(`(?s)<select id="size" name="pick"[^>]*>(.*?)</select>`).FindStringSubmatch(body)
	if sel == nil {
		t.Fatalf("no one list of sizes:\n%s", textOf(mainContent(body)))
	}
	return regexp.MustCompile(`<option[^>]*>[^<]*</option>`).FindAllString(sel[1], -1)
}

// TestReserveFormOneList (F9 PR 3, F15 d, Q4 answer A): one form, one list
// of every size of every pool the team may use, each row "<GPU> - 20 GB
// slice - 3 of 7 free" with "Pool: <name>" when the pool has a display name;
// no "Show sizes" or "Change GPU type". A pool that publishes no size is one
// greyed row "offline - no card online", disabled and last, never offered
// then refused. More options holds only Name and Lifetime; the team's limit
// is one chip row. The sizes are only those the driver publishes (Rule 2).
func TestReserveFormOneList(t *testing.T) {
	t.Parallel()
	s := offlinePoolB(t, false)
	body := s.do("GET", "/assign?namespace=team-b", "alice").Body.String()
	for _, gone := range []string{"Show sizes", "Change GPU type", "1. Namespace and GPU type", "2. Request"} {
		if strings.Contains(body, gone) {
			t.Errorf("the form still carries %q", gone)
		}
	}
	checkOneList(t, body)
	more := regexp.MustCompile(`(?s)<details class="more-options"[^>]*>.*?</details>`).FindString(body)
	if strings.Count(more, `<div class="field">`) != 2 || !strings.Contains(more, `id="lifetime"`) || !strings.Contains(more, `id="name"`) {
		t.Errorf("More options holds more than Name and Lifetime:\n%s", more)
	}
	if !strings.Contains(body, `<p class="team-chips"><span class="label">Your team in SIM-A 80`+nb+`GB: `) {
		t.Errorf("no chip row for the team's limit:\n%s", textOf(mainContent(body)))
	}
	// A pick of the offline pool is refused, nothing created.
	rec := s.postForm(t, routeAssign, "alice", url.Values{fieldNamespace: {"team-b"}, fieldPick: {"pool-b/20Gi"}, fieldDays: {"1"}}, true)
	if rec.Code != http.StatusUnprocessableEntity || len(s.kube.created) != 0 {
		t.Errorf("a pick of the offline pool: %d, %d created", rec.Code, len(s.kube.created))
	}
	// A link that names a pool and a size selects that row of the one list.
	body = s.do("GET", "/assign?namespace=team-b&pool=pool-a&size=80Gi", "alice").Body.String()
	if sel := strings.Join(sizeList(t, body), "\n"); !strings.Contains(sel, `<option value="pool-a/80Gi" selected>`) {
		t.Errorf("the named size is not selected:\n%s", sel)
	}
}

// TestReserveFormOfflineWithPublishedSizes (F15 d): a pool whose GPUPool
// still lists the sizes it published, with no card online now (its node
// down), is the greyed offline row all the same: never offered.
func TestReserveFormOfflineWithPublishedSizes(t *testing.T) {
	t.Parallel()
	checkOneList(t, offlinePoolB(t, true).do("GET", "/assign?namespace=team-b", "alice").Body.String())
}

// offlinePoolB is a test server whose pool-b, displayed "Training", has no
// card online; published keeps the 20 GB size in its GPUPool status.
func offlinePoolB(t *testing.T, published bool) testServer {
	t.Helper()
	s := newTestServer(t)
	if published {
		s.invr.gpuPools = append(s.invr.gpuPools, gpuPool("pool-b", true, "20Gi"))
	}
	setPoolSpec(s, "pool-b", func(sp *v1alpha1.GPUPoolSpec) { sp.DisplayName = "Training" })
	s.invr.mu.Lock()
	s.invr.slices = slices.DeleteFunc(s.invr.slices, func(sl resourcev1.ResourceSlice) bool { return sl.Spec.Driver == driverB })
	s.invr.mu.Unlock()
	return s
}

// checkOneList checks the one list of offlinePoolB's form: pool-a's rows,
// smallest first, with their free counts, then pool-b's greyed offline row.
func checkOneList(t *testing.T, body string) {
	t.Helper()
	rows := sizeList(t, body)
	if len(rows) < 2 {
		t.Fatalf("want the sizes of pool-a and the offline row, got %q", rows)
	}
	if !regexp.MustCompile(`^<option value="pool-a/20Gi"[^>]*>SIM-A 80` + nb + `GB - 20` + nb + `GB slice - \d+ of \d+ free</option>$`).MatchString(rows[0]) {
		t.Errorf("first row %q, want the smallest size of pool-a with its free count", rows[0])
	}
	if last := rows[len(rows)-1]; last != `<option value="" disabled>Training - offline</option>` {
		t.Errorf("last row %q, want the greyed offline pool", last)
	}
	for _, r := range rows[:len(rows)-1] {
		if strings.Contains(r, "offline") || strings.Contains(r, "pool-b/") {
			t.Errorf("the offline pool is offered: %q", r)
		}
	}
}

// TestReserveFormWholeCardRows (F9 PR 3): a whole-card pool is rows of the
// one list too, one per card count, and its pick reserves whole cards.
func TestReserveFormWholeCardRows(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	setPoolSpec(s, "pool-a", func(sp *v1alpha1.GPUPoolSpec) { sp.Mode = v1alpha1.PoolModeWholeCard })
	rows := strings.Join(sizeList(t, s.do("GET", "/assign?namespace=team-b", "alice").Body.String()), "\n")
	if !regexp.MustCompile(`<option value="pool-a/cards:1"[^>]*>SIM-A 80` + nb + `GB - 1 whole card - `).MatchString(rows) {
		t.Fatalf("no whole-card row:\n%s", rows)
	}
	rec := s.postForm(t, routeAssign, "alice", url.Values{fieldNamespace: {"team-b"}, fieldPick: {"pool-a/cards:1"}, fieldDays: {"1"}}, true)
	if rec.Code != http.StatusSeeOther || len(s.kube.created) != 1 || s.kube.created[0].Spec.Cards == nil || *s.kube.created[0].Spec.Cards != 1 {
		t.Fatalf("pick of 1 whole card: %d, created %v\n%s", rec.Code, s.kube.created, textOf(mainContent(rec.Body.String())))
	}
}
