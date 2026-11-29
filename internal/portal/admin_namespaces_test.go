package portal

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func (k *fakeKube) namespace(name string) *corev1.Namespace {
	k.mu.Lock()
	defer k.mu.Unlock()
	if n, ok := k.namespaces[name]; ok {
		return n.DeepCopy()
	}
	return nil
}

func (k *fakeKube) namespacePatches() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.nsPatches...)
}

// maxForm is the form of the maximum duration of a namespace whose
// annotation the page showed as previous.
func maxForm(value, previous string) url.Values {
	return url.Values{fieldMaxDuration: {value}, fieldPrevious: {previous}}
}

func TestAdminNamespaceWrites(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	// Enable: the patch holds the opt-in label and the resourceVersion read,
	// nothing else.
	rec := s.adminPost(t, "/admin/namespaces/other/enable", "root", nil, true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/quotas#other" {
		t.Fatalf("enable: %d %s", rec.Code, rec.Body.String())
	}
	if got := s.kube.namespace("other").Labels[DefaultOptInLabel]; got != OptInValue {
		t.Fatalf("enabled namespace label %q", got)
	}
	if p := s.kube.namespacePatches(); len(p) != 1 || p[0] != `{"metadata":{"labels":{"gaas/enabled":"true"},"resourceVersion":"1"}}` {
		t.Fatalf("enable patch %v", p)
	}
	if len(s.kube.recorded) != 1 {
		t.Fatalf("events %+v", s.kube.recorded)
	}
	ev := s.kube.recorded[0]
	if ev.Reason != reasonAdminNamespaceEnabled || ev.Type != corev1.EventTypeNormal || ev.Namespace != "other" ||
		ev.InvolvedObject.Kind != "Namespace" || ev.InvolvedObject.Name != "other" || ev.InvolvedObject.UID == "" ||
		!strings.Contains(ev.Message, "by administrator root through the portal") {
		t.Errorf("enable event %+v", ev)
	}
	if l := auditLines(t, s); len(l) != 1 || l[0]["verb"] != "patch" || l[0]["resource"] != "namespaces" || l[0]["object"] != "other" ||
		l[0]["admin"] != "root" || l[0]["change"] != "enable" || l[0]["key"] != DefaultOptInLabel || l[0]["value"] != OptInValue {
		t.Errorf("audit %v", l)
	}
	// Enabled already: nothing is written.
	if rec := s.adminPost(t, "/admin/namespaces/other/enable", "root", nil, true); rec.Code != http.StatusSeeOther || len(s.kube.namespacePatches()) != 1 {
		t.Errorf("enable again: %d, patches %v", rec.Code, s.kube.namespacePatches())
	}

	// The maximum duration: set, then refused when stale, then removed.
	rec = s.adminPost(t, "/admin/namespaces/other/max-duration", "root", maxForm(" 48h ", ""), true)
	if rec.Code != http.StatusSeeOther || s.kube.namespace("other").Annotations[AnnotationMaxDuration] != "48h" {
		t.Fatalf("set the maximum: %d %s", rec.Code, rec.Body.String())
	}
	if p := s.kube.namespacePatches(); p[1] != `{"metadata":{"annotations":{"gaas.dra-gpu-portal.io/max-duration":"48h"},"resourceVersion":"2"}}` {
		t.Errorf("maximum patch %s", p[1])
	}
	// 90m is written as the page shows it.
	if rec := s.adminPost(t, "/admin/namespaces/other/max-duration", "root", maxForm("5400s", "48h"), true); rec.Code != http.StatusSeeOther ||
		s.kube.namespace("other").Annotations[AnnotationMaxDuration] != "1h30m" {
		t.Errorf("set 5400s: %d %v", rec.Code, s.kube.namespace("other").Annotations)
	}
	for name, tt := range map[string]struct {
		path string
		form url.Values
		code int
		text string
	}{
		"stale previous":     {"/admin/namespaces/other/max-duration", maxForm("24h", "48h"), 409, "changed since you looked"},
		"above the cluster":  {"/admin/namespaces/other/max-duration", maxForm("169h", "1h30m"), 422, "at most 168h"},
		"not a duration":     {"/admin/namespaces/other/max-duration", maxForm("<b>x</b>", "1h30m"), 422, "not valid"},
		"negative":           {"/admin/namespaces/other/max-duration", maxForm("-1h", "1h30m"), 422, "positive duration"},
		"zero":               {"/admin/namespaces/other/max-duration", maxForm("0s", "1h30m"), 422, "positive duration"},
		"fraction of second": {"/admin/namespaces/other/max-duration", maxForm("1500ms", "1h30m"), 422, "whole seconds"},
		"too long":           {"/admin/namespaces/other/max-duration", maxForm(strings.Repeat("1", 32)+"s", "1h30m"), 422, "such as 24h"},
		"no namespace":       {"/admin/namespaces/nowhere/enable", nil, 404, textNotFound},
		"bad name":           {"/admin/namespaces/Bad_NS/enable", nil, 404, textNotFound},
		"default":            {"/admin/namespaces/default/enable", nil, 403, textSystemNamespace},
		"openshift":          {"/admin/namespaces/openshift/disable", nil, 403, textSystemNamespace},
		"openshift-":         {"/admin/namespaces/openshift-config/max-duration", maxForm("1h", ""), 403, textSystemNamespace},
		"kube-":              {"/admin/namespaces/kube-system/enable", nil, 403, textSystemNamespace},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server mutated by the rows, checked after them
			rec := s.adminPost(t, tt.path, "root", tt.form, true)
			if rec.Code != tt.code || !strings.Contains(rec.Body.String(), tt.text) || strings.Contains(rec.Body.String(), "<b>x") {
				t.Errorf("code %d, want %d with %q: %s", rec.Code, tt.code, tt.text, rec.Body.String())
			}
		})
	}
	if len(s.kube.namespacePatches()) != 3 || s.kube.namespace("other").Annotations[AnnotationMaxDuration] != "1h30m" {
		t.Fatalf("a refused write changed a namespace: %v", s.kube.namespacePatches())
	}
	// A system namespace is refused before any API call.
	s.kube.namespaces["kube-system"] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", ResourceVersion: "1"}}
	if rec := s.adminPost(t, "/admin/namespaces/kube-system/enable", "root", nil, true); rec.Code != http.StatusForbidden ||
		s.kube.namespace("kube-system").Labels != nil {
		t.Errorf("enable kube-system: %d", rec.Code)
	}
	rec = s.adminPost(t, "/admin/namespaces/other/max-duration", "root", maxForm("", "1h30m"), true)
	if _, has := s.kube.namespace("other").Annotations[AnnotationMaxDuration]; rec.Code != http.StatusSeeOther || has {
		t.Fatalf("remove the maximum: %d %s", rec.Code, rec.Body.String())
	}
	if p := s.kube.namespacePatches(); p[3] != `{"metadata":{"annotations":{"gaas.dra-gpu-portal.io/max-duration":null},"resourceVersion":"4"}}` {
		t.Errorf("removal patch %s", p[3])
	}

	// Disable: the label goes, nothing else.
	rec = s.adminPost(t, "/admin/namespaces/other/disable", "root", nil, true)
	if _, has := s.kube.namespace("other").Labels[DefaultOptInLabel]; rec.Code != http.StatusSeeOther || has {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body.String())
	}
	if p := s.kube.namespacePatches(); p[4] != `{"metadata":{"labels":{"gaas/enabled":null},"resourceVersion":"5"}}` {
		t.Errorf("disable patch %s", p[4])
	}
	reasons := []string{}
	for _, e := range s.kube.recorded {
		reasons = append(reasons, e.Reason)
	}
	if strings.Join(reasons, ",") != "AdminNamespaceEnabled,AdminMaxDurationSet,AdminMaxDurationSet,AdminMaxDurationSet,AdminNamespaceDisabled" {
		t.Errorf("events %v", reasons)
	}
	if n := len(auditLines(t, s)); n != 5 {
		t.Errorf("%d audit lines for 5 writes", n)
	}
}

// TestAdminNamespaceWriteConflicts checks that a concurrent change of the
// namespace (the platform adding its annotations) makes the write read the
// namespace again and keep that change, and that a namespace that keeps
// changing is not written.
func TestAdminNamespaceWriteConflicts(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.nsConflicts = 1
	if rec := s.adminPost(t, "/admin/namespaces/other/enable", "root", nil, true); rec.Code != http.StatusSeeOther {
		t.Fatalf("enable after one conflict: %d %s", rec.Code, rec.Body.String())
	}
	n := s.kube.namespace("other")
	if n.Labels[DefaultOptInLabel] != OptInValue || n.Annotations["openshift.io/sa.scc.mcs"] == "" {
		t.Errorf("after the retry: labels %v annotations %v", n.Labels, n.Annotations)
	}
	if p := s.kube.namespacePatches(); len(p) != 1 || !strings.Contains(p[0], `"resourceVersion":"2"`) || strings.Contains(p[0], "openshift.io") {
		t.Errorf("patches %v", p)
	}
	s.kube.nsConflicts = namespaceWriteAttempts
	rec := s.adminPost(t, "/admin/namespaces/other/disable", "root", nil, true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "kept changing") ||
		s.kube.namespace("other").Labels[DefaultOptInLabel] != OptInValue {
		t.Errorf("disable while it keeps changing: %d %s", rec.Code, rec.Body.String())
	}
	// The API's refusal (the admission policy) is shown, without the policy
	// and binding names.
	s.kube.nsConflicts = 0
	s.kube.nsPatchErr = apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "other",
		errors.New("ValidatingAdmissionPolicy 'portal-namespace-protection' with binding 'portal-namespace-protection' denied request: the GPU portal may not change the spec"))
	rec = s.adminPost(t, "/admin/namespaces/other/disable", "root", nil, true)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "the GPU portal may not change the spec") ||
		strings.Contains(rec.Body.String(), "binding") {
		t.Errorf("refused by the API: %d %s", rec.Code, rec.Body.String())
	}
	if len(auditLines(t, s)) != 1 {
		t.Errorf("audit lines %v", auditLines(t, s))
	}
}

func TestAdminNamespaceWritesNeedCSRFAndOrigin(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	for _, p := range []string{"/admin/namespaces/other/enable", "/admin/namespaces/team-a/disable", "/admin/namespaces/team-a/max-duration"} {
		if rec := s.adminPost(t, p, "root", maxForm("1h", ""), false); rec.Code != http.StatusForbidden {
			t.Errorf("%s without a CSRF token: %d", p, rec.Code)
		}
		if rec := s.adminPost(t, p, "root", maxForm("1h", ""), true, "Origin", "https://evil.example.com"); rec.Code != http.StatusForbidden {
			t.Errorf("%s from a foreign origin: %d", p, rec.Code)
		}
		for _, user := range []string{"alice", "mallory"} {
			if rec := s.adminPost(t, p, user, maxForm("1h", ""), true); !isNotFoundPage(rec) {
				t.Errorf("%s as %s: %d, want 404", p, user, rec.Code)
			}
		}
	}
	if p := s.kube.namespacePatches(); len(p) != 0 || len(s.kube.recorded) != 0 {
		t.Fatalf("a refused request wrote: %v", p)
	}
}

func TestAdminNamespacesOnThePage(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	s.kube.namespaces["team-a"].Annotations = map[string]string{AnnotationMaxDuration: `72h"><b>x</b>`}
	s.kube.namespaces["kube-system"] = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
	body := s.do("GET", "/admin/quotas?all=1", "root").Body.String()
	for _, want := range []string{
		`action="/admin/namespaces/team-a/disable"`, `action="/admin/namespaces/other/enable"`,
		`action="/admin/namespaces/team-a/max-duration"`, `name="previous" value="72h&#34;&gt;&lt;b&gt;x&lt;/b&gt;"`,
		`<a href="/admin/quotas"`, "Namespaces and quotas", "System namespace: the portal does not change it.",
		"Disabling stops nothing", "it cannot exceed 168h",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, bad := range []string{`action="/admin/namespaces/team-a/enable"`, `action="/admin/namespaces/other/disable"`,
		`action="/admin/namespaces/kube-system/`, "<b>x", "Namespace writes are disabled"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page holds %q", bad)
		}
	}
}

func TestNamespaceFence(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	if got := s.srv.namespaceWritesDisabled(); got != "" || s.kube.nsFenceProbes != 3 {
		t.Fatalf("the expected probe outcomes leave writes disabled (%q) or were not all made (%d)", got, s.kube.nsFenceProbes)
	}
	for name, tt := range map[string]struct {
		setup func()
		want  string
	}{
		"the policy admits every probe": {func() { s.kube.nsFenceAdmits = true }, "is missing or names another identity"},
		"the probes fail":               {func() { s.kube.nsFenceErr = errors.New("connection refused") }, "connection refused"},
		"RBAC refuses the probes": {func() {
			s.kube.nsFenceErr = apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "x", errors.New("cannot patch resource"))
		}, "cannot patch resource"},
		"the opt-in label is refused": {func() { s.kube.nsFenceRefusesOptIn = true }, "refused the portal the opt-in label gaas/enabled"},
	} {
		t.Run(name, func(t *testing.T) {
			// serial: one server whose fence fakes the rows set
			s.kube.nsFenceAdmits, s.kube.nsFenceErr, s.kube.nsFenceRefusesOptIn = false, nil, false
			tt.setup()
			s.srv.CheckNamespaceFence(t.Context())
			reason := s.srv.namespaceWritesDisabled()
			if !strings.Contains(reason, tt.want) || !strings.Contains(reason, "portal-namespace-protection") {
				t.Fatalf("reason %q, want %q", reason, tt.want)
			}
			if !strings.Contains(s.logs.String(), `"level":"WARN","msg":"namespace writes of the Admin view are disabled"`) {
				t.Error("no warning logged")
			}
			body := s.do("GET", "/admin/quotas?all=1", "root").Body.String()
			if !strings.Contains(body, "Namespace writes are disabled:") || strings.Contains(body, `action="/admin/namespaces/`) {
				t.Errorf("the page offers namespace writes:\n%s", body)
			}
			// The quota writes are fenced separately and stay enabled.
			if strings.Contains(body, "Quota writes are disabled") {
				t.Error("the namespace fence disabled the quota writes")
			}
			for _, p := range []string{"/admin/namespaces/other/enable", "/admin/namespaces/team-a/disable", "/admin/namespaces/team-a/max-duration"} {
				if rec := s.adminPost(t, p, "root", maxForm("1h", ""), true); rec.Code != http.StatusServiceUnavailable ||
					!strings.Contains(rec.Body.String(), "portal-namespace-protection") {
					t.Errorf("%s while disabled: %d %s", p, rec.Code, rec.Body.String())
				}
			}
			if len(s.kube.namespacePatches()) != 0 {
				t.Error("a namespace was written while disabled")
			}
		})
	}
	s.kube.nsFenceAdmits, s.kube.nsFenceErr, s.kube.nsFenceRefusesOptIn = false, nil, false
	s.srv.CheckNamespaceFence(t.Context())
	if rec := s.adminPost(t, "/admin/namespaces/other/enable", "root", nil, true); rec.Code != http.StatusSeeOther {
		t.Errorf("enable after a passing check: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(s.logs.String(), "the namespace fence check passed") {
		t.Error("the change back is not logged")
	}
	s.srv.cfg.Namespace = ""
	s.srv.CheckNamespaceFence(t.Context())
	if !strings.Contains(s.srv.namespaceWritesDisabled(), "does not know its own namespace") {
		t.Errorf("reason %q", s.srv.namespaceWritesDisabled())
	}
}

func TestNamespaceFenceBeforeTheFirstCheck(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	srv, err := NewServer(s.srv.cfg, s.srv.authn, s.srv.checker, s.srv.namespaces, s.srv.csrf, s.srv.inventory, s.kube, s.srv.log)
	if err != nil {
		t.Fatal(err)
	}
	if srv.namespaceWritesDisabled() != nsFenceNotChecked {
		t.Errorf("before the first check: %q", srv.namespaceWritesDisabled())
	}
}

func TestIsSystemNamespace(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"default": true, "openshift": true, "openshift-config": true, "kube-system": true, "kube-public": true, "kube-node-lease": true,
		"team-a": false, "dra-gpu-portal": false, "defaults": false, "openshiftx": false, "kubernetes": false, "my-kube-system": false,
	} {
		if got := isSystemNamespace(name); got != want {
			t.Errorf("isSystemNamespace(%q) = %v, want %v", name, got, want)
		}
	}
}
