package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

var gaResource = schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gpuassignments"}

// fakeKube is the API behind the pages: namespaces, quotas, assignments and
// the policy parameters, with the writes recorded and errors injectable.
type fakeKube struct {
	mu          sync.Mutex
	namespaces  map[string]*corev1.Namespace
	quotas      []corev1.ResourceQuota
	assignments map[string]*v1alpha1.GPUAssignment
	params      *corev1.ConfigMap
	createErr   error
	deleteErr   error
	patchErr    error
	created     []*v1alpha1.GPUAssignment
	deleted     []client.DeleteOptions
	patches     []string
}

func quota(ns, name string, hard map[string]int64, used map[string]int64) corev1.ResourceQuota {
	q := corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:   corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{}},
		Status: corev1.ResourceQuotaStatus{Hard: corev1.ResourceList{}, Used: corev1.ResourceList{}}}
	for pool, n := range hard {
		q.Spec.Hard[quotaResourceName(pool)] = *resourceQty(n)
		q.Status.Hard[quotaResourceName(pool)] = *resourceQty(n)
	}
	for pool, n := range used {
		q.Status.Used[quotaResourceName(pool)] = *resourceQty(n)
	}
	return q
}

// newFakeKube: team-a, team-b and team-c opted in, other not; team-b has a
// quota of 2 devices of pool-a (one used), none of pool-b; team-c a quota
// of pool-b; the controller published 20Gi and 80Gi for pool-a.
func newFakeKube() *fakeKube {
	k := &fakeKube{namespaces: map[string]*corev1.Namespace{}, assignments: map[string]*v1alpha1.GPUAssignment{}}
	for _, n := range []string{"team-a", "team-b", "team-c"} {
		k.namespaces[n] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n, Labels: map[string]string{DefaultOptInLabel: "true"}}}
	}
	k.namespaces["other"] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}}
	k.quotas = []corev1.ResourceQuota{
		quota("team-b", "gpus", map[string]int64{"pool-a": 2}, map[string]int64{"pool-a": 1}),
		quota("team-c", "gpus", map[string]int64{"pool-b": 1}, nil),
	}
	k.params = &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "dra-gpu-portal", Name: "dra-gpu-portal-policy-params"},
		Data:       map[string]string{"sizes.pool-a": "20Gi,80Gi", "maxDuration": "168h"},
	}
	return k
}

func (k *fakeKube) put(a *v1alpha1.GPUAssignment) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if a.UID == "" {
		a.UID = types.UID("uid-" + a.Name)
	}
	if a.ResourceVersion == "" {
		a.ResourceVersion = "1"
	}
	k.assignments[a.Namespace+"/"+a.Name] = a.DeepCopy()
}

func (k *fakeKube) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch o := obj.(type) {
	case *corev1.Namespace:
		n, ok := k.namespaces[key.Name]
		if !ok {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, key.Name)
		}
		*o = *n.DeepCopy()
	case *corev1.ConfigMap:
		if k.params == nil || key.Name != k.params.Name || key.Namespace != k.params.Namespace {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, key.Name)
		}
		*o = *k.params.DeepCopy()
	case *v1alpha1.GPUAssignment:
		a, ok := k.assignments[key.Namespace+"/"+key.Name]
		if !ok {
			return apierrors.NewNotFound(gaResource, key.Name)
		}
		*o = *a.DeepCopy()
	default:
		return fmt.Errorf("unexpected get of %T", obj)
	}
	return nil
}

func (k *fakeKube) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	o := (&client.ListOptions{}).ApplyOptions(opts)
	switch l := list.(type) {
	case *corev1.ResourceQuotaList:
		l.Items = nil
		for _, q := range k.quotas {
			if q.Namespace == o.Namespace {
				l.Items = append(l.Items, *q.DeepCopy())
			}
		}
	case *v1alpha1.GPUAssignmentList:
		if o.Namespace == "" {
			return errors.New("the portal lists assignments per namespace only")
		}
		l.Items = nil
		for _, a := range k.assignments {
			if a.Namespace == o.Namespace {
				l.Items = append(l.Items, *a.DeepCopy())
			}
		}
	default:
		return fmt.Errorf("unexpected list of %T", list)
	}
	return nil
}

func (k *fakeKube) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.createErr != nil {
		return k.createErr
	}
	a, ok := obj.(*v1alpha1.GPUAssignment)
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
	if _, ok := k.assignments[key]; !ok {
		return apierrors.NewNotFound(gaResource, obj.GetName())
	}
	o := client.DeleteOptions{}
	o.ApplyOptions(opts)
	k.deleted = append(k.deleted, o)
	delete(k.assignments, key)
	return nil
}

func (k *fakeKube) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.patchErr != nil {
		return k.patchErr
	}
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	k.patches = append(k.patches, string(data))
	if a, ok := obj.(*v1alpha1.GPUAssignment); ok {
		k.assignments[a.Namespace+"/"+a.Name] = a.DeepCopy()
	}
	return nil
}

func resourceQty(n int64) *resource.Quantity { return resource.NewQuantity(n, resource.DecimalSI) }

// postForm sends a form to path as user, with the CSRF cookie and token of
// that user (tok "" sends none).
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
	if cookie != nil {
		r.AddCookie(cookie)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		r.Header.Set(extra[i], extra[i+1])
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

func assignForm(ns, pool, size, duration, name string) url.Values {
	return url.Values{fieldNamespace: {ns}, fieldPool: {pool}, fieldSize: {size}, fieldDuration: {duration}, fieldName: {name}}
}

func TestAssignFormQuotaGating(t *testing.T) {
	s := newTestServer(t)
	rec := s.do("GET", "/assign", "alice")
	if rec.Code != 200 {
		t.Fatalf("GET /assign: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// Only the writable namespace, chosen since it is the only one; the
	// read-only and the invisible ones are not offered.
	if !strings.Contains(body, `<option value="team-b" selected>team-b</option>`) {
		t.Errorf("team-b not offered and chosen:\n%s", body)
	}
	for _, bad := range []string{`value="team-c"`, `value="team-a"`, `value="other"`} {
		if strings.Contains(body, bad) {
			t.Errorf("the form offers %s", bad)
		}
	}
	// pool-a has quota, pool-b not: disabled with the reason; with a single
	// pool to choose, it is chosen and the sizes shown.
	if !strings.Contains(body, `id="pool-pool-a" name="pool" value="pool-a" checked>`) {
		t.Errorf("pool-a not chosen:\n%s", body)
	}
	if !strings.Contains(body, `id="pool-pool-b" name="pool" value="pool-b" disabled>`) || !strings.Contains(body, "NoPoolAccess") ||
		!strings.Contains(body, "pool-b.deviceclass.resource.k8s.io/devices") {
		t.Errorf("pool-b not disabled with NoPoolAccess:\n%s", body)
	}
	if !strings.Contains(body, "quota 1 of 2 devices used") {
		t.Error("the quota usage of pool-a is not shown")
	}
	// The published sizes, with the inventory's free counts.
	for _, want := range []string{`<option value="20Gi" selected>20Gi (`, `<option value="80Gi">80Gi (`, `name="csrf_token" value="`, `action="/assign"`, `value="24h"`, "at most 168h"} {
		if !strings.Contains(body, want) {
			t.Errorf("form lacks %q", want)
		}
	}
	if strings.Contains(body, "<script") {
		t.Error("the form has a script")
	}
	if len(rec.Result().Cookies()) == 0 {
		t.Error("no CSRF cookie set with the form")
	}

	// A pool without quota chosen by a GET re-submission: an error, no
	// request form.
	body = s.do("GET", "/assign?namespace=team-b&pool=pool-b", "alice").Body.String()
	if !strings.Contains(body, "has no GPU quota for pool pool-b") || strings.Contains(body, `method="post"`) {
		t.Errorf("pool-b chosen:\n%s", body)
	}
	// A namespace that is not one of hers.
	body = s.do("GET", "/assign?namespace=team-a", "alice").Body.String()
	if !strings.Contains(body, "Choose one of your namespaces.") || strings.Contains(body, `method="post"`) {
		t.Errorf("team-a chosen:\n%s", body)
	}
}

func TestAssignCreates(t *testing.T) {
	s := newTestServer(t)
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20480Mi", "2h", "my-gpu"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/namespaces#team-b/my-gpu" {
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
	if ga.Labels[LabelManagedBy] != "dra-gpu-portal" || ga.Annotations[AnnotationRequestedBy] != "alice" || len(ga.Labels) != 1 || len(ga.Annotations) != 1 {
		t.Errorf("labels %v annotations %v", ga.Labels, ga.Annotations)
	}

	// An empty name is generated.
	rec = s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "80Gi", "24h", ""), true)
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

func TestAssignRefusals(t *testing.T) {
	for name, tt := range map[string]struct {
		form   url.Values
		csrf   bool
		extra  []string
		code   int
		inBody string
	}{
		"read-only namespace (SAR denies create pods)": {assignForm("team-c", "pool-b", "20Gi", "1h", ""), true, nil, 403, "forbidden"},
		"namespace without access":                     {assignForm("team-a", "pool-a", "20Gi", "1h", ""), true, nil, 403, "forbidden"},
		"namespace not opted in":                       {assignForm("other", "pool-a", "20Gi", "1h", ""), true, nil, 403, "forbidden"},
		"bad namespace":                                {assignForm("Team_B", "pool-a", "20Gi", "1h", ""), true, nil, 403, "forbidden"},
		"no CSRF token":                                {assignForm("team-b", "pool-a", "20Gi", "1h", ""), false, nil, 403, "forbidden"},
		"foreign Origin":                               {assignForm("team-b", "pool-a", "20Gi", "1h", ""), true, []string{"Origin", "https://evil.example.com"}, 403, "forbidden"},
		"cross-site fetch":                             {assignForm("team-b", "pool-a", "20Gi", "1h", ""), true, []string{"Sec-Fetch-Site", "cross-site"}, 403, "forbidden"},
		"pool without quota":                           {assignForm("team-b", "pool-b", "20Gi", "1h", ""), true, nil, 422, "has no GPU quota for pool pool-b"},
		"pool not offered":                             {assignForm("team-b", "pool-z", "20Gi", "1h", ""), true, nil, 422, "Choose one of the pools listed."},
		"size not published":                           {assignForm("team-b", "pool-a", "40Gi", "1h", ""), true, nil, 422, "Choose a size pool pool-a offers: 20Gi, 80Gi."},
		"duration above the maximum":                   {assignForm("team-b", "pool-a", "20Gi", "200h", ""), true, nil, 422, "exceeds the maximum of 168h"},
		"bad duration":                                 {assignForm("team-b", "pool-a", "20Gi", "soon", ""), true, nil, 422, "enter a positive duration"},
		"bad name":                                     {assignForm("team-b", "pool-a", "20Gi", "1h", "My_GPU"), true, nil, 422, "must be a DNS label"},
		"hostile name":                                 {assignForm("team-b", "pool-a", "20Gi", "1h", "<script>x</script>"), true, nil, 422, `value="&lt;script&gt;x&lt;/script&gt;"`},
	} {
		t.Run(name, func(t *testing.T) {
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

func TestAssignNamespaceMaximum(t *testing.T) {
	s := newTestServer(t)
	s.kube.namespaces["team-b"].Annotations = map[string]string{AnnotationMaxDuration: "12h"}
	body := s.do("GET", "/assign", "alice").Body.String()
	if !strings.Contains(body, "at most 12h") || !strings.Contains(body, `value="12h"`) {
		t.Errorf("the namespace maximum is not applied:\n%s", body)
	}
	rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "13h", ""), true)
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "exceeds the maximum of 12h allowed in namespace team-b") {
		t.Fatalf("13h in a 12h namespace: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAssignAPIRefusalShown(t *testing.T) {
	hostile := `pool pool-a does not offer 20Gi <script>alert(1)</script>`
	for name, tt := range map[string]struct {
		err  error
		code int
	}{
		"admission 403": {apierrors.NewForbidden(gaResource, "x", errors.New("ValidatingAdmissionPolicy 'gpuassignment-policy' with binding 'b' denied request: "+hostile)), 403},
		"invalid 422":   {apierrors.NewInvalid(schema.GroupKind{Group: gaResource.Group, Kind: "GPUAssignment"}, "x", field.ErrorList{field.Invalid(field.NewPath("spec", "memory"), "20Gi", hostile)}), 422},
		"name taken":    {apierrors.NewAlreadyExists(gaResource, "x"), 409},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			s.kube.createErr = tt.err
			rec := s.postForm(t, routeAssign, "alice", assignForm("team-b", "pool-a", "20Gi", "1h", "x"), true)
			body := rec.Body.String()
			if rec.Code != tt.code || !strings.Contains(body, `class="alert alert-danger"`) {
				t.Fatalf("code %d, want %d; body %s", rec.Code, tt.code, body)
			}
			if strings.Contains(body, "<script>alert") {
				t.Error("the API message is not escaped")
			}
			if tt.code != 409 && !strings.Contains(body, "does not offer 20Gi &lt;script&gt;") {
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

func reservedAssignment(ns, name string, created, expires time.Time) *v1alpha1.GPUAssignment {
	at := metav1.NewTime(expires)
	return &v1alpha1.GPUAssignment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.NewTime(created)},
		Spec:       v1alpha1.GPUAssignmentSpec{Pool: "pool-a", Memory: qty("20Gi"), Duration: metav1.Duration{Duration: expires.Sub(created)}, Requester: "alice"},
		Status: v1alpha1.GPUAssignmentStatus{
			Phase: v1alpha1.PhaseReserved, ClaimName: name + "-gpu", Device: "card-0-part-1", Card: "GPU-0", Model: "SIM-A-80GB",
			ExpiresAt: &at, Consumers: []string{"pod-1", "pod-2"},
			Conditions: []metav1.Condition{{Type: v1alpha1.ConditionReserved, Status: "True", Reason: v1alpha1.ReasonReserved, Message: "claim is reserved <b>x</b>"}},
		},
	}
}

func TestNamespacesPage(t *testing.T) {
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour)))
	s.kube.put(reservedAssignment("team-b", "soon", now.Add(-time.Hour), now.Add(30*time.Minute)))
	old := reservedAssignment("team-b", "old", now.Add(-48*time.Hour), now.Add(-time.Hour))
	old.Status.Phase = v1alpha1.PhaseExpired
	s.kube.put(old)
	s.kube.put(reservedAssignment("team-c", "theirs", now.Add(-time.Hour), now.Add(5*time.Hour)))
	s.kube.put(reservedAssignment("team-a", "hidden-one", now.Add(-time.Hour), now.Add(5*time.Hour)))

	rec := s.do("GET", "/namespaces", "alice")
	if rec.Code != 200 {
		t.Fatalf("GET /namespaces: %d %s", rec.Code, rec.Body.String())
	}
	checkSecurityHeaders(t, rec.Header())
	body := rec.Body.String()
	for _, want := range []string{
		"<title>My namespaces - GPU portal</title>",
		`<section class="card" id="team-b">`, `<section class="card" id="team-c">`,
		`id="team-b/long"`, "card-0-part-1", "GPU-0", "Reserved", "<dt>Pods using it</dt><dd>2</dd>",
		"long-gpu", "resourceClaimName: long-gpu", "<pre class=\"snippet\">",
		`<span class="label label-orange">expiring</span>`, `<span class="label label-red">expired</span>`,
		"keeps running for now",
		`action="/namespaces/team-b/assignments/long/release"`, `action="/namespaces/team-b/assignments/long/renew"`,
		`action="/namespaces/team-b/assignments/old/renew"`,
		"claim is reserved &lt;b&gt;x&lt;/b&gt;",
		"pool-a", "Granted", "No quota (NoPoolAccess)",
		`name="csrf_token" value="`,
		`aria-current="page">My namespaces</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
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
		if strings.Contains(body, bad) {
			t.Errorf("page contains %q", bad)
		}
	}
}

func TestAssignmentsAPI(t *testing.T) {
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
	if got.Name != "team-b" || !got.Writable || len(got.Assignments) != 1 || len(got.Quotas) != 2 {
		t.Fatalf("got %+v", got)
	}
	a := got.Assignments[0]
	if a.Name != "long" || a.Device != "card-0-part-1" || a.ClaimName != "long-gpu" || a.Consumers != 2 || a.ExpiresAt == nil || a.Expired || a.Expiring || a.Phase != "Reserved" {
		t.Errorf("assignment %+v", a)
	}
	if strings.Contains(rec.Body.String(), "resourceClaims") {
		t.Error("the API carries the page's snippet")
	}
	for _, ns := range []string{"team-a", "other", "nope", "Bad_Name"} {
		if rec := s.do("GET", "/api/v1/namespaces/"+ns+"/assignments", "alice"); rec.Code != 404 {
			t.Errorf("GET %s: %d, want 404", ns, rec.Code)
		}
	}
	if rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", ""); rec.Code != 401 {
		t.Errorf("without identity: %d", rec.Code)
	}
	if rec := s.do("POST", "/api/v1/namespaces/team-b/assignments", "alice"); rec.Code != 405 {
		t.Errorf("POST: %d", rec.Code)
	}
}

func TestRelease(t *testing.T) {
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour)))
	s.kube.put(reservedAssignment("team-c", "theirs", now.Add(-time.Hour), now.Add(5*time.Hour)))

	if rec := s.postForm(t, "/namespaces/team-c/assignments/theirs/release", "alice", nil, true); rec.Code != 403 {
		t.Errorf("release in a read-only namespace: %d", rec.Code)
	}
	if rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", nil, false); rec.Code != 403 {
		t.Errorf("release without CSRF: %d", rec.Code)
	}
	if rec := s.postForm(t, "/namespaces/team-b/assignments/nope/release", "alice", nil, true); rec.Code != 404 {
		t.Errorf("release of a missing assignment: %d", rec.Code)
	}
	if len(s.kube.deleted) != 0 {
		t.Fatal("a refused release deleted")
	}
	rec := s.postForm(t, "/namespaces/team-b/assignments/long/release", "alice", nil, true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/namespaces#team-b/long" {
		t.Fatalf("release: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if len(s.kube.deleted) != 1 || s.kube.deleted[0].Preconditions == nil || *s.kube.deleted[0].Preconditions.UID != "uid-long" {
		t.Fatalf("deleted %+v", s.kube.deleted)
	}

	// An API refusal is shown, escaped.
	s.kube.put(reservedAssignment("team-b", "again", now.Add(-time.Hour), now.Add(23*time.Hour)))
	s.kube.deleteErr = apierrors.NewForbidden(gaResource, "again", errors.New("denied request: no <i>way</i>"))
	rec = s.postForm(t, "/namespaces/team-b/assignments/again/release", "alice", nil, true)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "no &lt;i&gt;way&lt;/i&gt;") {
		t.Fatalf("refused release: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRenew(t *testing.T) {
	s := newTestServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour)))
	failed := reservedAssignment("team-b", "failed", now.Add(-time.Hour), now.Add(23*time.Hour))
	failed.Status.Phase = v1alpha1.PhaseFailed
	s.kube.put(failed)
	s.kube.put(reservedAssignment("team-c", "theirs", now.Add(-time.Hour), now.Add(5*time.Hour)))

	path := "/namespaces/team-b/assignments/long/renew"
	for name, tt := range map[string]struct {
		path     string
		duration string
		code     int
	}{
		"read-only namespace": {"/namespaces/team-c/assignments/theirs/renew", "48h", 403},
		"above the maximum":   {path, "169h", 422},
		"not a duration":      {path, "forever", 422},
		"refused assignment":  {"/namespaces/team-b/assignments/failed/renew", "48h", 409},
		"missing":             {"/namespaces/team-b/assignments/nope/renew", "48h", 404},
	} {
		t.Run(name, func(t *testing.T) {
			if rec := s.postForm(t, tt.path, "alice", url.Values{fieldDuration: {tt.duration}}, true); rec.Code != tt.code {
				t.Errorf("code %d, want %d: %s", rec.Code, tt.code, rec.Body.String())
			}
		})
	}
	if len(s.kube.patches) != 0 {
		t.Fatalf("a refused renewal patched: %v", s.kube.patches)
	}
	rec := s.postForm(t, path, "alice", url.Values{fieldDuration: {"48h"}}, true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/namespaces#team-b/long" {
		t.Fatalf("renew: %d %s", rec.Code, rec.Body.String())
	}
	if len(s.kube.patches) != 1 || !strings.Contains(s.kube.patches[0], `"duration":"48h0m0s"`) || !strings.Contains(s.kube.patches[0], `"resourceVersion"`) {
		t.Fatalf("patches %v", s.kube.patches)
	}
	if strings.Contains(s.kube.patches[0], "requester") || strings.Contains(s.kube.patches[0], "memory") {
		t.Errorf("the patch changes more than the duration: %s", s.kube.patches[0])
	}
	// An admission refusal is shown.
	s.kube.patchErr = apierrors.NewForbidden(gaResource, "long", errors.New("denied request: spec.duration 72h exceeds the maximum of 48h"))
	rec = s.postForm(t, path, "alice", url.Values{fieldDuration: {"72h"}}, true)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "exceeds the maximum of 48h") {
		t.Fatalf("refused renewal: %d %s", rec.Code, rec.Body.String())
	}
}

func TestWriteRateLimit(t *testing.T) {
	s := newTestServer(t)
	path := "/namespaces/team-b/assignments/nope/release"
	for i := range WriteRateLimit {
		if rec := s.postForm(t, path, "alice", nil, true); rec.Code != 404 {
			t.Fatalf("request %d: %d", i+1, rec.Code)
		}
	}
	rec := s.postForm(t, path, "alice", nil, true)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("request %d: %d, want 429", WriteRateLimit+1, rec.Code)
	}
	// Another identity has its own bucket.
	if rec := s.postForm(t, path, "root", nil, true); rec.Code == http.StatusTooManyRequests {
		t.Fatal("root limited by alice's requests")
	}
	// A token comes back after a sixth of the window.
	s.clk.Advance(WriteRateWindow / WriteRateLimit)
	if rec := s.postForm(t, path, "alice", nil, true); rec.Code != 404 {
		t.Fatalf("after the refill: %d", rec.Code)
	}
	if rec := s.postForm(t, path, "alice", nil, true); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second after the refill: %d", rec.Code)
	}
}

func TestFormRoutes(t *testing.T) {
	s := newTestServer(t)
	for _, tt := range []struct {
		method, path string
		code         int
		allow        string
	}{
		{"GET", "/namespaces/team-b/assignments/x/release", 405, "POST"},
		{"GET", "/namespaces/team-b/assignments/x/renew", 405, "POST"},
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
