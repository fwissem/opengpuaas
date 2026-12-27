package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// fakeInstall stands for the API server behind the administrator's own token
// for the install object: it serves obj (or getErr), records each call with
// its token, and answers patchErr to a patch.
type fakeInstall struct {
	mu       sync.Mutex
	obj      *unstructured.Unstructured
	getErr   error
	patchErr error
	gets     []string
	patches  []patchCall
}

func (f *fakeInstall) Get(_ context.Context, token string) (*unstructured.Unstructured, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, token)
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.obj.DeepCopy(), nil
}

func (f *fakeInstall) Patch(_ context.Context, token string, patch []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches = append(f.patches, patchCall{token: token, name: v1alpha1.OpenGPUaaSName, body: string(patch)})
	return f.patchErr
}

func (f *fakeInstall) calls() (gets []string, patches []patchCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.gets), slices.Clone(f.patches)
}

func (f *fakeInstall) set(obj *unstructured.Unstructured, getErr error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.obj, f.getErr = obj, getErr
}

// fakeVersion is the cluster's Kubernetes version as /version tells it.
type fakeVersion struct {
	mu      sync.Mutex
	version string
	err     error
	calls   int
}

func (v *fakeVersion) get(context.Context) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	return v.version, v.err
}

func (v *fakeVersion) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

// installObject is the OpenGPUaaS cluster at resourceVersion 7 and
// generation gen, set to mode; untrusted, when not zero, is the operator's
// status.untrustedGeneration.
func installObject(mode string, gen, untrusted int64) *unstructured.Unstructured {
	mig := map[string]any{"mode": mode}
	if mode == v1alpha1.MIGModeDynamic {
		mig["technologyPreviewAcknowledged"] = true
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "opengpuaas.io/v1alpha1",
		"kind":       "OpenGPUaaS",
		"metadata": map[string]any{"name": v1alpha1.OpenGPUaaSName, "resourceVersion": "7", "generation": gen,
			"uid": "00000000-0000-4000-8000-0000000000aa"},
		"spec": map[string]any{"pools": []any{map[string]any{"name": "pool-a"}}, "teamLabel": "opengpuaas.io/team", "mig": mig},
	}}
	if untrusted > 0 {
		u.Object["status"] = map[string]any{"untrustedGeneration": untrusted}
	}
	return u
}

// newMIGServer is the Settings page of a cluster administrator (root may
// patch the OpenGPUaaS cluster and escalate ClusterRoles) on a cluster set
// to Static whose two pools' drivers publish static MIG, Kubernetes 1.36.
func newMIGServer(t *testing.T) (testServer, *fakeInstall, *fakeVersion) {
	t.Helper()
	s := newWriteServer(t)
	for i := range s.kube.gpuPools {
		s.kube.gpuPools[i].Status.MIGMode = v1alpha1.MIGModeStatic
	}
	s.sar.grantNamed(rule{"group:portal-admins", "patch", "opengpuaas.io", "opengpuaas", "", ""}, v1alpha1.OpenGPUaaSName)
	s.sar.mu.Lock()
	s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", "escalate", "rbac.authorization.k8s.io", "clusterroles", "", ""})
	s.sar.mu.Unlock()
	f := &fakeInstall{obj: installObject(v1alpha1.MIGModeStatic, 3, 0)}
	v := &fakeVersion{version: "v1.36.5"}
	s.srv.SetInstallObjectClient(f)
	s.srv.SetClusterVersion(v.get)
	return s, f, v
}

func migForm(to, from, rv string, acknowledge bool) url.Values {
	v := url.Values{formMode: {to}, formFrom: {from}, formVersion: {rv}}
	if acknowledge {
		v.Set(formAcknowledge, confirmYes)
	}
	return v
}

const (
	textOnlyClusterAdmin = "Only a cluster administrator who may patch the OpenGPUaaS changes the mode here."
	textKustomize        = "This cluster was installed without the operator: change migMode in the overlay (below)."
	textUntrusted        = "The operator reports this spec untrusted: review it with oc first."
)

func TestMIGSwitchNormalUserGets404(t *testing.T) {
	t.Parallel()
	s, f, _ := newMIGServer(t)
	if rec := s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "alice"); rec.Code != http.StatusNotFound {
		t.Errorf("GET as alice: %d, want 404", rec.Code)
	}
	if rec := s.adminPost(t, routeAdminSettingsMIG, "alice", migForm("Dynamic", "Static", "7", true), true); rec.Code != http.StatusNotFound {
		t.Errorf("POST as alice: %d, want 404", rec.Code)
	}
	if gets, patches := f.calls(); len(gets)+len(patches) != 0 {
		t.Errorf("the install object was read %d and patched %d times for alice", len(gets), len(patches))
	}
}

// TestMIGSwitchHiddenWithoutTheRight: a portal administrator without either
// right (patch on the OpenGPUaaS, escalate on ClusterRoles) keeps the
// read-only card and is refused on both routes; nothing is read or sent with
// his token. A failed review is 503.
func TestMIGSwitchHiddenWithoutTheRight(t *testing.T) {
	t.Parallel()
	escalate := rule{"group:portal-admins", "escalate", "rbac.authorization.k8s.io", "clusterroles", "", ""}
	for _, tc := range []struct {
		name          string
		noPatch, noS2 bool
	}{
		{name: "no patch on the OpenGPUaaS", noPatch: true},
		{name: "no escalate on ClusterRoles", noS2: true},
		{name: "neither", noPatch: true, noS2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, f, _ := newMIGServer(t)
			if tc.noPatch {
				s.sar.mu.Lock()
				s.sar.named = nil
				s.sar.mu.Unlock()
			}
			if tc.noS2 {
				s.sar.revoke(escalate)
			}
			mig := section(t, s.do("GET", routeAdminSettings, "root").Body.String(), "mig")
			if strings.Contains(mig, routeAdminSettingsMIG) || !strings.Contains(mig, "Read-only") || !strings.Contains(mig, textOnlyClusterAdmin) {
				t.Errorf("the card offers the switch, or does not say why not:\n%s", mig)
			}
			if rec := s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root"); rec.Code != http.StatusForbidden {
				t.Errorf("GET confirmation: %d, want 403", rec.Code)
			}
			rec := s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Nothing was changed") {
				t.Errorf("POST: %d, want 403 saying nothing was changed: %s", rec.Code, rec.Body.String())
			}
			if gets, patches := f.calls(); len(gets)+len(patches) != 0 {
				t.Errorf("the install object was read %d and patched %d times without the right", len(gets), len(patches))
			}
		})
	}
	t.Run("a failed review", func(t *testing.T) {
		t.Parallel()
		s, f, _ := newMIGServer(t)
		s.sar.mu.Lock()
		s.sar.failNamespaces = []string{""}
		s.sar.mu.Unlock()
		if rec := s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root"); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("GET confirmation: %d, want 503", rec.Code)
		}
		if rec := s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("POST: %d, want 503", rec.Code)
		}
		if _, patches := f.calls(); len(patches) != 0 {
			t.Error("patched after a failed review")
		}
	})
}

// TestMIGSwitchShownToClusterAdministrator: with both rights and the object
// readable with his token, the card offers the switch; without an install
// object (a Kustomize install) or with an untrusted spec it stays read-only
// and says why.
func TestMIGSwitchShownToClusterAdministrator(t *testing.T) {
	t.Parallel()
	s, f, _ := newMIGServer(t)
	mig := section(t, s.do("GET", routeAdminSettings, "root").Body.String(), "mig")
	if !strings.Contains(mig, `href="`+routeAdminSettingsMIG+`?mode=Dynamic"`) || !strings.Contains(mig, "Switch to Dynamic") || strings.Contains(mig, "Read-only") {
		t.Errorf("the card does not offer the switch to Dynamic:\n%s", mig)
	}
	if gets, _ := f.calls(); len(gets) != 1 || gets[0] != tokenRoot {
		t.Errorf("reads of the install object %d, want one with the administrator's token", len(gets))
	}
	for _, tc := range []struct {
		name   string
		obj    *unstructured.Unstructured
		getErr error
		want   string
	}{
		{name: "no install object", getErr: apierrors.NewNotFound(schema.GroupResource{Group: "opengpuaas.io", Resource: "opengpuaas"}, "cluster"), want: textKustomize},
		{name: "no CRD", getErr: &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "opengpuaas.io", Kind: "OpenGPUaaS"}}, want: textKustomize},
		{name: "untrusted spec", obj: installObject(v1alpha1.MIGModeStatic, 3, 3), want: textUntrusted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.set(tc.obj, tc.getErr)
			mig := section(t, s.do("GET", routeAdminSettings, "root").Body.String(), "mig")
			if strings.Contains(mig, routeAdminSettingsMIG) || !strings.Contains(mig, "Read-only") || !strings.Contains(mig, tc.want) {
				t.Errorf("want the read-only card saying %q:\n%s", tc.want, mig)
			}
		})
	}
}

func TestMIGSwitchConfirmationPage(t *testing.T) {
	t.Parallel()
	s, _, _ := newMIGServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-a", "one", now, now.Add(time.Hour)))
	s.kube.put(reservedAssignment("team-b", "two", now, now.Add(time.Hour)))
	pending := reservedAssignment("team-b", "three", now, now.Add(time.Hour))
	pending.Status.Phase = v1alpha1.PhasePending
	s.kube.put(pending)

	rec := s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root")
	body := html.UnescapeString(rec.Body.String())
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, body)
	}
	for _, want := range []string{
		"Switch the MIG mode to Dynamic?",
		"<dt>Set now</dt>", "<dt>Detected</dt>", "<dt>Active reservations</dt>", "<dt>Pools that will take no new reservations</dt>",
		"This setting is half of the switch", `href="/admin/guide#change-the-mig-mode"`,
		v1alpha1.MIGTechnologyPreviewNote,
		`name="` + formMode + `" value="Dynamic"`, `name="` + formFrom + `" value="Static"`, `name="` + formVersion + `" value="7"`,
		`name="` + formAcknowledge + `" value="yes" required`,
		"I understand Dynamic MIG is a Technology Preview, not for production",
		"Keep Static",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the confirmation lacks %q", want)
		}
	}
	forms := pageForms(body)
	if len(forms) != 1 || forms[0].Action != routeAdminSettingsMIG || forms[0].Fields.Get("csrf_token") == "" {
		t.Errorf("forms %+v, want one POST to %s with the CSRF field", forms, routeAdminSettingsMIG)
	}
	row := regexp1(t, body, `(?s)<tr id="mig-pool-pool-a">.*?</tr>`)
	if !strings.Contains(row, `<td class="num">2</td>`) || !strings.Contains(row, `<td class="num">1</td>`) {
		t.Errorf("pool-a's row: want 2 active and 1 waiting: %s", row)
	}

	t.Run("to Static", func(t *testing.T) {
		s, f, v := newMIGServer(t)
		s.kube.params.Data["migMode"], s.kube.params.Data["migTechnologyPreviewAcknowledged"] = "Dynamic", "true"
		f.set(installObject(v1alpha1.MIGModeDynamic, 3, 0), nil)
		body := s.do("GET", routeAdminSettingsMIG+"?mode=Static", "root").Body.String()
		if !strings.Contains(body, "Switching back to Static clears the Technology Preview acknowledgement.") || strings.Contains(body, `name="`+formAcknowledge+`"`) {
			t.Errorf("the Static confirmation:\n%s", body)
		}
		if v.count() != 0 {
			t.Error("Static asked for the cluster's version")
		}
	})
	t.Run("no pool", func(t *testing.T) {
		s, _, _ := newMIGServer(t)
		s.kube.gpuPools = nil
		if body := s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root").Body.String(); !strings.Contains(body, "No pools") {
			t.Errorf("no empty state without pools:\n%s", body)
		}
	})
	t.Run("an unknown mode, or the mode set", func(t *testing.T) {
		s, _, _ := newMIGServer(t)
		if rec := s.do("GET", routeAdminSettingsMIG+"?mode=Mixed", "root"); rec.Code != http.StatusBadRequest {
			t.Errorf("mode Mixed: %d, want 400", rec.Code)
		}
		if rec := s.do("GET", routeAdminSettingsMIG+"?mode=Static", "root"); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != routeAdminSettings+"#mig" {
			t.Errorf("the mode set: %d to %q, want 303 to the card", rec.Code, rec.Header().Get("Location"))
		}
	})
}

func TestMIGSwitchDynamicNeedsTheTick(t *testing.T) {
	t.Parallel()
	s, f, _ := newMIGServer(t)
	rec := s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", false), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Nothing was changed") {
		t.Errorf("POST Dynamic without the tick: %d, want 422: %s", rec.Code, rec.Body.String())
	}
	if _, patches := f.calls(); len(patches) != 0 {
		t.Error("patched without the tick")
	}
}

func TestMIGSwitchVersionRefusal(t *testing.T) {
	t.Parallel()
	const old = "Dynamic MIG needs OpenShift 5.0 or Kubernetes 1.36 or later; this cluster runs Kubernetes v1.35.3"
	const unknown = "cannot be confirmed"
	for _, tc := range []struct {
		version string
		err     error
		want    string
	}{
		{version: "v1.35.3", want: old},
		{version: "v1.36.0"},
		{version: "v1.36.5+0a1b"},
		{version: "v2.0.0"},
		{version: "", want: unknown},
		{version: "garbage", want: unknown},
		{version: "v1.36.5", err: errors.New("unreachable"), want: unknown},
	} {
		got := dynamicVersionProblem(tc.version, tc.err)
		if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) || got != "" && !strings.HasSuffix(got, "Nothing was changed.") {
			t.Errorf("dynamicVersionProblem(%q, %v) = %q, want %q", tc.version, tc.err, got, tc.want)
		}
	}

	s, f, v := newMIGServer(t)
	v.version = "v1.35.3"
	body := s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root").Body.String()
	if !strings.Contains(body, old) || len(pageForms(body)) != 0 {
		t.Errorf("the confirmation on 1.35: want the reason and no form:\n%s", body)
	}
	rec := s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), old) {
		t.Errorf("POST on 1.35: %d, want 422 with the reason", rec.Code)
	}
	if _, patches := f.calls(); len(patches) != 0 {
		t.Error("patched on 1.35")
	}
}

// leaves are the paths of every leaf of a decoded JSON object.
func leaves(prefix string, v any, out *[]string) {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		*out = append(*out, prefix)
		return
	}
	for k, x := range m {
		leaves(prefix+"/"+k, x, out)
	}
}

func TestMIGPatchHoldsOnlyTheTwoFields(t *testing.T) {
	t.Parallel()
	obj := installObject(v1alpha1.MIGModeStatic, 3, 0)
	obj.SetAnnotations(map[string]string{annotationTrail: `[{"at":"2026-01-01T00:00:00Z","by":"bob","what":"older","generation":2}]`, "other": "kept"})
	obj.SetLabels(map[string]string{"x": "y"})
	for _, tc := range []struct {
		to  string
		ack any
	}{{to: v1alpha1.MIGModeDynamic, ack: true}, {to: v1alpha1.MIGModeStatic, ack: nil}} {
		body, err := migPatch(obj, tc.to, trailEntry{At: "2026-01-02T00:00:00Z", By: "root", What: "MIG mode", Generation: 4})
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		var paths []string
		leaves("", got, &paths)
		sort.Strings(paths)
		want := []string{"/metadata/annotations/opengpuaas.io/trail", "/metadata/resourceVersion", "/spec/mig/mode", "/spec/mig/technologyPreviewAcknowledged"}
		if !slices.Equal(paths, want) {
			t.Errorf("to %s: the patch writes %v, want exactly %v", tc.to, paths, want)
		}
		mig := got["spec"].(map[string]any)["mig"].(map[string]any)
		if ack, present := mig["technologyPreviewAcknowledged"]; mig["mode"] != tc.to || !present || ack != tc.ack {
			t.Errorf("to %s: spec.mig %v, want the acknowledgment %v (JSON null removes it)", tc.to, mig, tc.ack)
		}
		if rv := got["metadata"].(map[string]any)["resourceVersion"]; rv != "7" {
			t.Errorf("resourceVersion %v, want the one read", rv)
		}
		trail := got["metadata"].(map[string]any)["annotations"].(map[string]any)[annotationTrail].(string)
		if !strings.Contains(trail, `"by":"bob"`) || !strings.Contains(trail, `"by":"root"`) {
			t.Errorf("the trail does not keep the older entry and add the new one: %s", trail)
		}
	}
}

func TestMIGSwitchConflicts(t *testing.T) {
	t.Parallel()
	gr := schema.GroupResource{Group: "opengpuaas.io", Resource: "opengpuaas"}
	for _, tc := range []struct {
		name     string
		form     url.Values
		patchErr error
		code     int
		text     string
		patched  bool
	}{
		{name: "stale resourceVersion", form: migForm("Dynamic", "Static", "6", true), code: http.StatusConflict, text: changedTitle},
		{name: "stale from", form: migForm("Static", "Dynamic", "7", false), code: http.StatusConflict, text: changedTitle},
		{name: "the API's conflict", form: migForm("Dynamic", "Static", "7", true), patchErr: apierrors.NewConflict(gr, "cluster", errors.New("modified")),
			code: http.StatusConflict, text: changedTitle, patched: true},
		{name: "the API's refusal", form: migForm("Dynamic", "Static", "7", true), patchErr: apierrors.NewForbidden(gr, "cluster", errors.New("the write protection")),
			code: http.StatusForbidden, text: "Change refused", patched: true},
		{name: "the token expired", form: migForm("Dynamic", "Static", "7", true), patchErr: apierrors.NewUnauthorized("Unauthorized"),
			code: http.StatusUnauthorized, text: textSignInAgain, patched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, f, _ := newMIGServer(t)
			f.patchErr = tc.patchErr
			rec := s.adminPost(t, routeAdminSettingsMIG, "root", tc.form, true)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.text) {
				t.Errorf("%d, want %d with %q: %s", rec.Code, tc.code, tc.text, rec.Body.String())
			}
			if _, patches := f.calls(); (len(patches) > 0) != tc.patched {
				t.Errorf("patches %d, want patched %v", len(patches), tc.patched)
			}
		})
	}
}

func TestMIGSwitchUntrustedRefused(t *testing.T) {
	t.Parallel()
	s, f, _ := newMIGServer(t)
	f.set(installObject(v1alpha1.MIGModeStatic, 3, 3), nil)
	if rec := s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root"); rec.Code != http.StatusConflict {
		t.Errorf("GET confirmation of an untrusted spec: %d, want 409", rec.Code)
	}
	rec := s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "untrusted") {
		t.Errorf("POST on an untrusted spec: %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if _, patches := f.calls(); len(patches) != 0 {
		t.Error("patched an untrusted spec")
	}
}

// TestMIGSwitchTrailLine: the write carries one trail entry (who, when, from,
// to) in the same patch, logs one admin write line and records one event on
// the OpenGPUaaS; the card then shows what was set, what remains, and the
// last change.
func TestMIGSwitchTrailLine(t *testing.T) {
	t.Parallel()
	s, f, _ := newMIGServer(t)
	rec := s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != routeAdminSettings+"#mig" {
		t.Fatalf("POST: %d to %q: %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	_, patches := f.calls()
	if len(patches) != 1 || patches[0].token != tokenRoot {
		t.Fatalf("patches %+v, want one with the administrator's token", patches)
	}
	var body struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(patches[0].body), &body); err != nil {
		t.Fatal(err)
	}
	var entries []trailEntry
	if err := json.Unmarshal([]byte(body.Metadata.Annotations[annotationTrail]), &entries); err != nil {
		t.Fatal(err)
	}
	const what = "MIG mode Static → Dynamic (Technology Preview acknowledged)"
	if len(entries) != 1 || entries[0].By != "root" || entries[0].What != what || entries[0].Generation != 4 || entries[0].At == "" {
		t.Errorf("trail %+v, want one entry by root, %q, generation 4", entries, what)
	}
	if n := strings.Count(s.logs.String(), `"msg":"admin write"`); n != 1 || !strings.Contains(s.logs.String(), `"from":"Static","to":"Dynamic"`) {
		t.Errorf("%d admin write lines, want one with from and to:\n%s", n, s.logs.String())
	}
	s.kube.mu.Lock()
	events := slices.Clone(s.kube.recorded)
	s.kube.mu.Unlock()
	if len(events) != 1 || events[0].Reason != "AdminMIGModeChanged" || events[0].InvolvedObject.Kind != "OpenGPUaaS" ||
		events[0].InvolvedObject.Name != "cluster" || events[0].Namespace != "default" || !strings.Contains(events[0].Message, "by root") {
		t.Errorf("events %+v, want one AdminMIGModeChanged on the OpenGPUaaS cluster", events)
	}

	// The operator has not applied it yet: the parameters still say Static.
	done := installObject(v1alpha1.MIGModeDynamic, 4, 0)
	done.SetAnnotations(body.Metadata.Annotations)
	f.set(done, nil)
	mig := section(t, s.do("GET", routeAdminSettings, "root").Body.String(), "mig")
	// Round 7: the headline says both modes while they differ, and the
	// switches are a list, newest first, each with its time.
	for _, want := range []string{"MIG mode: Static in force (detected: Static); set on the install object (what the operator reads): Dynamic, not applied yet",
		"Switches, newest first", `<li>` + what + `, by root, <time datetime="`} {
		if !strings.Contains(mig, want) {
			t.Errorf("the card lacks %q:\n%s", want, mig)
		}
	}
	// Applied: set Dynamic, the drivers still static, so the controller
	// holds both pools.
	s.kube.mu.Lock()
	s.kube.params.Data["migMode"], s.kube.params.Data["migTechnologyPreviewAcknowledged"] = "Dynamic", "true"
	for i := range s.kube.gpuPools {
		s.kube.gpuPools[i].Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionMIGModeMismatch, Status: metav1.ConditionTrue,
			Reason: v1alpha1.MIGReasonSettingDynamic, Message: "held"}}
	}
	s.kube.mu.Unlock()
	mig = section(t, s.do("GET", routeAdminSettings, "root").Body.String(), "mig")
	if !strings.Contains(mig, "Set and detected differ: the pools") || !strings.Contains(mig, "take no new reservation") ||
		!strings.Contains(mig, "change the driver's Dynamic MIG setting (an alpha feature gate) and restart the driver's plugin") ||
		!strings.Contains(mig, "MIG mode: Dynamic (detected: Static)") || !strings.Contains(mig, "Switch to Static") || strings.Contains(mig, "not applied yet") {
		t.Errorf("the card after the operator applied it:\n%s", mig)
	}
}

// TestMIGSwitchNeedsCSRFAndOrigin: the write guard of every POST holds on the
// switch: without the CSRF token, or from another origin, 403, and the
// install object is neither read nor patched.
func TestMIGSwitchNeedsCSRFAndOrigin(t *testing.T) {
	t.Parallel()
	s, f, _ := newMIGServer(t)
	form := migForm("Dynamic", "Static", "7", true)
	if rec := s.adminPost(t, routeAdminSettingsMIG, "root", form, false); rec.Code != http.StatusForbidden {
		t.Errorf("POST without the CSRF token: %d, want 403", rec.Code)
	}
	if rec := s.adminPost(t, routeAdminSettingsMIG, "root", form, true, "Origin", "https://evil.example.com"); rec.Code != http.StatusForbidden {
		t.Errorf("POST from a foreign origin: %d, want 403", rec.Code)
	}
	if gets, patches := f.calls(); len(gets)+len(patches) != 0 {
		t.Errorf("the install object was read %d and patched %d times", len(gets), len(patches))
	}
}

// TestMIGSwitchNeedsTheWriteProtection: without the operator's write
// protection, or with one that does not guard, the portal sends nothing
// (503): the operator would mark a spec written on RBAC alone untrusted.
func TestMIGSwitchNeedsTheWriteProtection(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(k *fakeKube){
		"missing": func(k *fakeKube) { k.writeProtectionMissing = true },
		"binding warns only": func(k *fakeKube) {
			k.writeProtectionBinding.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn}
		},
		"matches no update": func(k *fakeKube) {
			k.writeProtection.Spec.MatchConstraints.ResourceRules[0].Resources = []string{"gpupools"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, f, _ := newMIGServer(t)
			s.kube.mu.Lock()
			change(s.kube)
			s.kube.mu.Unlock()
			if rec := s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true); rec.Code != http.StatusServiceUnavailable {
				t.Errorf("POST: %d, want 503", rec.Code)
			}
			if _, patches := f.calls(); len(patches) != 0 {
				t.Error("patched without the write protection")
			}
		})
	}
}

// TestMIGSwitchReadRefusals: a failed read of the install object is answered
// as a read, never as a refused change.
func TestMIGSwitchReadRefusals(t *testing.T) {
	t.Parallel()
	gr := schema.GroupResource{Group: "opengpuaas.io", Resource: "opengpuaas"}
	for _, tc := range []struct {
		name string
		err  error
		code int
		text string
	}{
		{name: "forbidden", err: apierrors.NewForbidden(gr, "cluster", errors.New("no")), code: http.StatusForbidden, text: "refused to show you the OpenGPUaaS"},
		{name: "unreachable", err: errors.New("connection refused"), code: http.StatusServiceUnavailable},
		{name: "token expired", err: apierrors.NewUnauthorized("Unauthorized"), code: http.StatusUnauthorized, text: textSignInAgain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, f, _ := newMIGServer(t)
			f.set(nil, tc.err)
			for _, rec := range []*httptest.ResponseRecorder{
				s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root"),
				s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true),
			} {
				body := html.UnescapeString(rec.Body.String())
				if rec.Code != tc.code || !strings.Contains(body, tc.text) || strings.Contains(body, "refused the change") {
					t.Errorf("%d, want %d with %q and not a refused change: %.400s", rec.Code, tc.code, tc.text, body)
				}
			}
			if _, patches := f.calls(); len(patches) != 0 {
				t.Error("patched after a failed read")
			}
		})
	}
}

// TestMIGSwitchCardBoundsTheTrail: the trail is an annotation that whoever
// passes the write protection may write; the card shows a bounded line.
func TestMIGSwitchCardBoundsTheTrail(t *testing.T) {
	t.Parallel()
	s, f, _ := newMIGServer(t)
	obj := installObject(v1alpha1.MIGModeStatic, 3, 0)
	long := strings.Repeat("w", 5000)
	obj.SetAnnotations(map[string]string{annotationTrail: `[{"at":"2026-01-01T00:00:00Z","by":"` + long + `","what":"` + long + `","generation":3}]`})
	f.set(obj, nil)
	mig := section(t, s.do("GET", routeAdminSettings, "root").Body.String(), "mig")
	if !strings.Contains(mig, "Switches, newest first") || strings.Contains(mig, strings.Repeat("w", trailWhatMax+1)) {
		t.Errorf("the last change is not bounded: %d bytes of card", len(mig))
	}
}

// TestMIGSwitchNeverLogsTheToken: on every path, the administrator's token
// reaches the install object client and nothing else: no log line, page or
// event carries it.
func TestMIGSwitchNeverLogsTheToken(t *testing.T) {
	t.Parallel()
	gr := schema.GroupResource{Group: "opengpuaas.io", Resource: "opengpuaas"}
	s, f, v := newMIGServer(t)
	var bodies []string
	keep := func(rec *httptest.ResponseRecorder) { bodies = append(bodies, rec.Body.String()) }
	keep(s.do("GET", routeAdminSettings, "root"))
	keep(s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root"))
	keep(s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", false), true))
	keep(s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "6", true), true))
	for _, err := range []error{apierrors.NewForbidden(gr, "cluster", errors.New("denied")), apierrors.NewConflict(gr, "cluster", errors.New("moved")),
		errors.New("connection reset"), nil} {
		f.patchErr = err
		keep(s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true))
	}
	f.set(nil, errors.New("connection refused"))
	keep(s.do("GET", routeAdminSettings, "root"))
	keep(s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true))
	v.version = "v1.30.0"
	f.set(installObject(v1alpha1.MIGModeStatic, 3, 0), nil)
	keep(s.adminPost(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true), true))

	if _, patches := f.calls(); len(patches) == 0 || patches[0].token != tokenRoot {
		t.Fatalf("the token did not reach the client: %+v", patches)
	}
	secret := strings.TrimPrefix(tokenRoot, "sha256~")
	if strings.Contains(s.logs.String(), secret) {
		t.Errorf("a log line carries the token:\n%s", s.logs.String())
	}
	for i, b := range bodies {
		if strings.Contains(b, secret) {
			t.Errorf("response %d carries the token", i)
		}
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	for _, e := range s.kube.recorded {
		if strings.Contains(e.Message, secret) {
			t.Errorf("event %s carries the token", e.Reason)
		}
	}
}

func TestUserInstallObjectClient(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var got []*http.Request
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got, bodies = append(got, r.Clone(r.Context())), append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"opengpuaas.io/v1alpha1","kind":"OpenGPUaaS","metadata":{"name":"cluster","resourceVersion":"7"}}`))
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("sa-file-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := &rest.Config{Host: srv.URL, BearerToken: "sa-token", BearerTokenFile: file,
		Impersonate: rest.ImpersonationConfig{UserName: "someone"}}
	c := UserInstallObjectClient(base)
	if _, err := c.Get(t.Context(), ""); err == nil {
		t.Error("Get with an empty token: no error")
	}
	if err := c.Patch(t.Context(), "", []byte(`{}`)); err == nil {
		t.Error("Patch with an empty token: no error")
	}
	if len(got) != 0 {
		t.Fatalf("%d requests sent without a token", len(got))
	}
	obj, err := c.Get(t.Context(), "user-token")
	if err != nil || obj.GetResourceVersion() != "7" {
		t.Fatalf("Get: %v, %v", obj, err)
	}
	if err := c.Patch(t.Context(), "user-token", []byte(`{"spec":{}}`)); err != nil {
		t.Fatal(err)
	}
	const path = "/apis/opengpuaas.io/v1alpha1/opengpuaas/cluster"
	for i, r := range got {
		if a := r.Header.Get("Authorization"); a != "Bearer user-token" || r.Header.Get("Impersonate-User") != "" || r.URL.Path != path {
			t.Errorf("request %d: %s %s, Authorization %q, Impersonate-User %q", i, r.Method, r.URL.Path, a, r.Header.Get("Impersonate-User"))
		}
	}
	if len(got) != 2 || got[0].Method != http.MethodGet || got[1].Method != http.MethodPatch ||
		got[1].Header.Get("Content-Type") != "application/merge-patch+json" || got[1].URL.Query().Get("fieldManager") != eventComponent || bodies[1] != `{"spec":{}}` {
		t.Errorf("requests %d; the patch: %s %q %q %q", len(got), got[len(got)-1].Method, got[len(got)-1].Header.Get("Content-Type"),
			got[len(got)-1].URL.Query().Get("fieldManager"), bodies[len(bodies)-1])
	}
}

// Round 5 of decision 42: the read-only MIG card says who sees the switch
// and why this administrator does not; the intro and the Guide promise it
// "when your rights allow it".
func TestMIGReadOnlyCardSaysWhoSeesTheSwitch(t *testing.T) {
	t.Parallel()
	const who = "The switch is shown to a portal administrator who may also patch the OpenGPUaaS object (checked with your own identity); you may not, so the command below is for a cluster administrator."
	s := newAdminServer(t)
	body := s.do("GET", routeAdminSettings, "root").Body.String()
	if mig := section(t, body, "mig"); !strings.Contains(mig, who) {
		t.Errorf("the read-only card does not say who sees the switch:\n%s", mig)
	}
	// Round 6: the intro says when the switch exists; the card says what
	// Dynamic means in words and in plain language.
	if !strings.Contains(body, "the MIG mode can be switched here on an operator install, by an administrator who may patch the install object; on a Kustomize install the mode is set in the overlay.") ||
		!strings.Contains(body, `<dt>New pools</dt>`) {
		t.Errorf("the intro promises the switch to everyone, or New pools is said twice:\n%s", textOf(mainContent(body)))
	}
	mig := section(t, body, "mig")
	for _, want := range []string{"Dynamic MIG: Technology Preview, not for production; needs OpenShift 5.0 or Kubernetes 1.36 or later and the driver's alpha DynamicMIG gate",
		"what the driver publishes", "the mode mismatch condition", "the administrator's MIG tooling", "the driver's plugin"} {
		if !strings.Contains(html.UnescapeString(mig), want) {
			t.Errorf("the card lacks %q:\n%s", want, mig)
		}
	}
	for _, jargon := range []string{"ResourceSlices", "(MIGModeMismatch)", "MIG Manager or nvidia-smi", "GPU plugin"} {
		if strings.Contains(mig, jargon) {
			t.Errorf("the card says %q", jargon)
		}
	}
	shown, _, _ := newMIGServer(t)
	if mig := section(t, shown.do("GET", routeAdminSettings, "root").Body.String(), "mig"); strings.Contains(mig, who) {
		t.Errorf("the card with the switch says it is not shown:\n%s", mig)
	}
}

// Round 7 of decision 42: the card lists the last ten switches, newest
// first, from the install object's trail.
func TestMIGCardListsTheLastTenSwitches(t *testing.T) {
	t.Parallel()
	s, f, _ := newMIGServer(t)
	obj := installObject(v1alpha1.MIGModeStatic, 13, 0)
	var entries []string
	for i := range 12 {
		entries = append(entries, fmt.Sprintf(`{"at":"2026-01-%02dT00:00:00Z","by":"carol","what":"switch %d","generation":%d}`, i+1, i, i+1))
	}
	obj.SetAnnotations(map[string]string{annotationTrail: "[" + strings.Join(entries, ",") + "]"})
	f.set(obj, nil)
	mig := section(t, s.do("GET", routeAdminSettings, "root").Body.String(), "mig")
	items := regexp.MustCompile(`<li>switch (\d+), by carol, <time datetime="2026-01-\d\dT00:00:00Z"`).FindAllStringSubmatch(mig, -1)
	if len(items) != 10 || items[0][1] != "11" || items[9][1] != "2" {
		t.Errorf("the card lists %d switches, newest first %v:\n%s", len(items), items, mig)
	}
}

// Round 7 of decision 42: the confirmation page speaks plain language, and
// the toast of a switch leads to the Guide's steps.
func TestMIGConfirmationAndToastWords(t *testing.T) {
	t.Parallel()
	s, _, _ := newMIGServer(t)
	body := s.do("GET", routeAdminSettingsMIG+"?mode=Dynamic", "root").Body.String()
	for _, want := range []string{
		"The driver's Dynamic MIG setting (an alpha feature gate) is changed by a cluster administrator outside OpenGPUaaS, and the driver's plugin restarted.",
		"Pools with a different driver mode refuse new reservations until the modes match.", "All keep their slices.",
	} {
		if !strings.Contains(html.UnescapeString(body), want) {
			t.Errorf("the confirmation lacks %q:\n%s", want, textOf(mainContent(body)))
		}
	}
	// The Technology Preview sentence (the API's words) keeps "DynamicMIG gate"; the page's own words name the setting.
	for _, jargon := range []string{"own DynamicMIG gate", "GPU plugin", "condition MIGModeMismatch", ">MIGModeMismatch</span>"} {
		if strings.Contains(body, jargon) {
			t.Errorf("the confirmation says %q", jargon)
		}
	}
	toast := s.do("GET", routeAdminSettings, "root", "Cookie", flashCookie+"=mig-dynamic").Body.String()
	if !strings.Contains(html.UnescapeString(toast), `the driver's Dynamic MIG setting (an alpha feature gate) is still yours to change. <a href="/admin/guide#change-the-mig-mode">How to change it</a></p>`) {
		t.Errorf("the toast does not lead to the guide:\n%s", mainContent(toast))
	}
}
