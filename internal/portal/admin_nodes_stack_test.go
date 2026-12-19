package portal

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/rest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The node switch against the GPU stack setting, the node's identity and
// the administrator's rights (W22-F13-INTEGRATION-01 sections 6, 11, 12, 13).

// promisesWholeGPUs: a text that says the node's GPUs are, or become, whole
// GPUs for other applications.
var promisesWholeGPUs = regexp.MustCompile(`(?i)whole (gpu|card)s? (are |is )?for other applications|whole gpus? for other applications|whole gpus stop being offered|switches (its|the node's) gpu setup to whole cards`)

// confirmedOff is the confirmed form taking node-a out, drawn under the
// setting stack for the node of UID uid.
func confirmedOff(uid, stack string) url.Values {
	form := nodeForm("false", "true")
	form.Set(fieldUID, uid)
	form.Set(formStack, stack)
	return form
}

// TestAdminNodeSwitchFollowsTheSetting (section 6): the Nodes section and the
// confirmation of taking a node out say what the controller's one setting
// switchGPUStack (the policy parameters) will cause: on, the switch to whole
// cards and the reboot; off, no change of the node's GPU setup; unreadable
// or invalid, no promise. The form carries the setting it was drawn under.
func TestAdminNodeSwitchFollowsTheSetting(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, value string
		unreadable  bool
		form        string
		says        []string
		promises    bool
	}{
		{name: "on", value: "true", form: "on", promises: true, says: []string{
			"switches the node's GPU setup to whole cards for other applications (MIG off)", "one reboot of the node on some clouds"}},
		{name: "off", value: "false", form: "off", says: []string{
			"OpenGPUaaS does not change the node's GPU setup: switching GPU setups is off in the settings", "Its GPU setup stays as it is"}},
		{name: "absent is off", value: "", form: "off", says: []string{"switching GPU setups is off in the settings"}},
		{name: "unreadable", unreadable: true, form: "unknown", says: []string{
			"Whether OpenGPUaaS then changes the node's GPU setup is not known: the settings cannot be read now"}},
		{name: "invalid", value: "yes", form: "unknown", says: []string{"is not known: the settings cannot be read now"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, f := newNodeServer(t)
			switchStack(s, tt.value, tt.unreadable)
			rec := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "root")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
			}
			body := mainContent(rec.Body.String())
			text := textOf(body)
			for _, want := range tt.says {
				if !strings.Contains(text, want) {
					t.Errorf("the confirmation does not say %q:\n%s", want, text)
				}
			}
			if got := promisesWholeGPUs.MatchString(text); got != tt.promises {
				t.Errorf("promises whole GPUs: %v, want %v:\n%s", got, tt.promises, text)
			}
			if !strings.Contains(body, `name="stack" value="`+tt.form+`"`) {
				t.Errorf("the form does not carry the setting %q", tt.form)
			}
			intro := textOf(nodesSection(t, s))
			if got := promisesWholeGPUs.MatchString(intro); got != tt.promises {
				t.Errorf("the Nodes section promises whole GPUs: %v, want %v: %s", got, tt.promises, intro)
			}
			if len(f.made()) != 0 {
				t.Error("a page patched")
			}
		})
	}
}

// TestAdminNodeSwitchSettingChangedMeanwhile (section 6): a confirmation
// drawn under one setting and sent under another is refused (409), nothing
// is patched, and the administrator is asked to confirm again.
func TestAdminNodeSwitchSettingChangedMeanwhile(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, drawn, now string }{
		{name: "turned on", drawn: "off", now: "true"},
		{name: "turned off", drawn: "on", now: "false"},
		{name: "old form without the setting", drawn: "", now: "false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, f := newNodeServer(t)
			switchStack(s, tt.now, false)
			rec := s.adminPost(t, "/admin/nodes/node-a/managed", "root", confirmedOff("uid-node-a", tt.drawn), true)
			if text := textOf(mainContent(rec.Body.String())); rec.Code != http.StatusConflict ||
				!strings.Contains(text, "switching GPU setups changed since the confirmation") {
				t.Errorf("%d, want 409 saying the setting changed:\n%s", rec.Code, text)
			}
			if p := f.made(); len(p) != 0 {
				t.Errorf("patched: %v", p)
			}
		})
	}
}

// TestAdminNodeStackStates (sections 6 and 13): a node's card says where its
// GPU setup stands, from the controller's published step and message and the
// setting: waiting, in progress, paused because the setting is off (also a
// half-switched node), stopped with the reason, going back, done. Whole GPUs
// are promised only once the controller publishes WholeCards.
func TestAdminNodeStackStates(t *testing.T) {
	t.Parallel()
	unmanaged := v1alpha1.NodePhaseUnmanaged
	for _, tt := range []struct {
		name, setting string
		unreadable    bool
		managed       bool
		st            v1alpha1.UnmanagedNodeStatus
		gpus          int64
		says          string
		promises      bool
	}{
		{name: "draining, switching on", setting: "true", st: v1alpha1.UnmanagedNodeStatus{Phase: v1alpha1.NodePhaseDraining, Reservations: 1},
			says: "Its GPU setup changes to whole cards once the last reservation ends."},
		{name: "unmanaged, switching on, no step yet", setting: "true", st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged},
			says: "Waiting for OpenGPUaaS to change its GPU setup to whole cards."},
		{name: "unmanaged, switching off", setting: "false", st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged},
			says: "OpenGPUaaS does not change its GPU setup: switching GPU setups is off in the settings."},
		{name: "unmanaged, setting unreadable", unreadable: true, st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged},
			says: "Whether OpenGPUaaS changes its GPU setup is not known: the settings cannot be read now."},
		{name: "in progress", setting: "true", st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged, GPUStack: v1alpha1.GPUStackMIGOff},
			says: "GPU setup: switching to whole cards, MIG being turned off."},
		{name: "blocked", setting: "true", st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged, GPUStack: v1alpha1.GPUStackDRAPluginOff,
			GPUStackMessage: "a claim is still allocated on the node"},
			says: "GPU setup switch stopped while switching to whole cards, the DRA driver leaving the node: a claim is still allocated on the node"},
		{name: "failed", setting: "true", st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged, GPUStack: v1alpha1.GPUStackMIGOff,
			GPUStackMessage: "nvidia.com/mig.config.state is failed: check MIG Manager on the node"},
			says: "GPU setup switch stopped while switching to whole cards, MIG being turned off: nvidia.com/mig.config.state is failed: check MIG Manager on the node"},
		{name: "paused by the setting", setting: "false", st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged, GPUStack: v1alpha1.GPUStackMIGOff},
			says: "GPU setup switch paused while switching to whole cards, MIG being turned off: switching GPU setups is off in the settings, so nothing changes on the node until it is on again."},
		{name: "paused with a problem", setting: "false", st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged, GPUStack: v1alpha1.GPUStackMIGOff,
			GPUStackMessage: "MIG Manager failed"},
			says: "until it is on again. Last problem: MIG Manager failed"},
		{name: "step, setting unreadable", unreadable: true, st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged, GPUStack: v1alpha1.GPUStackDevicePluginOn},
			says: "GPU setup: switching to whole cards, the device plugin starting. Whether it goes on is not known: the settings cannot be read now."},
		{name: "whole cards", setting: "true", gpus: 4, st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged, GPUStack: v1alpha1.GPUStackWholeCards},
			says: "Not managed - 4 whole GPUs for other applications", promises: true},
		{name: "whole cards, switching off since", setting: "false", gpus: 2, st: v1alpha1.UnmanagedNodeStatus{Phase: unmanaged, GPUStack: v1alpha1.GPUStackWholeCards},
			says: "Not managed - 2 whole GPUs for other applications", promises: true},
		{name: "restoration incomplete", setting: "true", managed: true, st: v1alpha1.UnmanagedNodeStatus{Phase: v1alpha1.NodePhaseReturning, GPUStack: v1alpha1.GPUStackMIGRestore},
			says: "GPU setup: going back to the pools, the MIG layout being restored."},
		{name: "restoration paused", setting: "false", managed: true, st: v1alpha1.UnmanagedNodeStatus{Phase: v1alpha1.NodePhaseReturning, GPUStack: v1alpha1.GPUStackDRAPluginOn},
			says: "GPU setup switch paused while going back to the pools, the DRA driver returning to the node"},
		{name: "back, blocked by pods", setting: "true", managed: true, st: v1alpha1.UnmanagedNodeStatus{Phase: v1alpha1.NodePhaseReturning, GPUPods: 2},
			says: "Coming back - waiting for 2 pods to stop"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, f := newNodeServer(t)
			switchStack(s, tt.setting, tt.unreadable)
			f.gpus["node-b"] = tt.gpus
			st := tt.st
			st.Node = "node-b"
			if tt.managed {
				published(s, "pool-b", &st)
			} else {
				outside(s, "node-b", "pool-b", &st)
			}
			card := textOf(regexpFind(t, nodesSection(t, s), `(?s)<li[^>]* id="node-node-b".*?</li>`))
			if !strings.Contains(card, tt.says) {
				t.Errorf("the card does not say %q: %s", tt.says, card)
			}
			if got := promisesWholeGPUs.MatchString(card); got != tt.promises {
				t.Errorf("promises whole GPUs: %v, want %v: %s", got, tt.promises, card)
			}
		})
	}
}

// TestAdminNodeBackFollowsTheSetting (sections 6 and 13): bringing back a node
// OpenGPUaaS switched says whether its MIG layout is put back: on, yes, with
// the reboot; off, no, and its cards return only once the setting is on;
// with no published change, that nothing is undone.
func TestAdminNodeBackFollowsTheSetting(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, setting string
		step          v1alpha1.GPUStackStep
		says          string
		promises      bool
	}{
		{name: "switched, on", setting: "true", step: v1alpha1.GPUStackWholeCards, promises: true,
			says: "First OpenGPUaaS puts its GPU setup back to its MIG layout, which needs one reboot of the node on some clouds. Its whole GPUs stop being offered to other applications."},
		{name: "half switched, on", setting: "true", step: v1alpha1.GPUStackMIGOff,
			says: "First OpenGPUaaS puts its GPU setup back to its MIG layout, which needs one reboot of the node on some clouds."},
		{name: "half switched, off", setting: "false", step: v1alpha1.GPUStackMIGOff,
			says: "it does not put the MIG layout back, so the node's cards return to the pools only once the setting is on again"},
		{name: "not switched", setting: "true",
			says: "OpenGPUaaS has published no change of the node's GPU setup, so none is undone."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newNodeServer(t)
			switchStack(s, tt.setting, false)
			outside(s, "node-b", "pool-b", &v1alpha1.UnmanagedNodeStatus{Node: "node-b", Phase: v1alpha1.NodePhaseUnmanaged, GPUStack: tt.step})
			rec := s.do("GET", "/admin/nodes/node-b/managed?managed=true", "root")
			text := textOf(mainContent(rec.Body.String()))
			if rec.Code != http.StatusOK || !strings.Contains(text, tt.says) {
				t.Errorf("%d, the confirmation does not say %q:\n%s", rec.Code, tt.says, text)
			}
			if got := promisesWholeGPUs.MatchString(text); got != tt.promises {
				t.Errorf("speaks of whole GPUs: %v, want %v:\n%s", got, tt.promises, text)
			}
		})
	}
}

// TestAdminNodeIdentity (section 11): the confirmation carries the node's UID
// and the write sends it as a precondition, so a node deleted and created
// again under the same name is never switched on an old confirmation; a node
// gone before the confirmation is not found; an API refusal of the identity
// asks to confirm again; nothing is audited as done then.
func TestAdminNodeIdentity(t *testing.T) {
	t.Parallel()
	t.Run("confirmation and write carry the uid", func(t *testing.T) {
		t.Parallel()
		s, f := newNodeServer(t)
		f.uids["node-a"] = "8f2c"
		body := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "root").Body.String()
		if !strings.Contains(body, `name="uid" value="8f2c"`) {
			t.Fatalf("the confirmation does not carry the node's uid:\n%s", mainContent(body))
		}
		if rec := s.adminPost(t, "/admin/nodes/node-a/managed", "root", confirmedOff("8f2c", "off"), true); rec.Code != http.StatusSeeOther {
			t.Fatalf("POST: %d %s", rec.Code, textOf(mainContent(rec.Body.String())))
		}
		if p := f.made(); len(p) != 1 || p[0].body != `{"metadata":{"uid":"8f2c","labels":{"opengpuaas.io/managed":"false"}}}` {
			t.Errorf("patches %+v, want the label with the uid precondition", p)
		}
	})
	t.Run("gone before the confirmation page", func(t *testing.T) {
		t.Parallel()
		s, f := newNodeServer(t)
		f.gone["node-a"] = true
		rec := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "root")
		if text := textOf(mainContent(rec.Body.String())); rec.Code != http.StatusNotFound || !strings.Contains(text, "Node node-a no longer exists. Nothing was changed.") {
			t.Errorf("GET: %d %s", rec.Code, text)
		}
	})
	for _, tt := range []struct {
		name string
		prep func(f *fakeNodes)
		uid  string
		code int
		says string
	}{
		{name: "gone before the write", prep: func(f *fakeNodes) { f.gone["node-a"] = true }, uid: "uid-node-a",
			code: http.StatusNotFound, says: "Node node-a no longer exists. Nothing was changed."},
		{name: "recreated with the same name", prep: func(f *fakeNodes) { f.uids["node-a"] = "new-uid" }, uid: "uid-node-a",
			code: http.StatusConflict, says: "Node node-a was deleted and created again since the confirmation"},
		{name: "old form without the uid", uid: "", code: http.StatusConflict, says: "was deleted and created again since the confirmation"},
		{name: "API refuses the uid", uid: "uid-node-a", code: http.StatusConflict, says: "was deleted and created again since the confirmation",
			prep: func(f *fakeNodes) {
				f.patchErr = apierrors.NewInvalid(schema.GroupKind{Kind: "Node"}, "node-a",
					field.ErrorList{field.Invalid(field.NewPath("metadata", "uid"), "uid-node-a", "field is immutable")})
			}},
		{name: "API answers conflict", uid: "uid-node-a", code: http.StatusConflict, says: "was deleted and created again since the confirmation",
			prep: func(f *fakeNodes) {
				f.patchErr = apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, "node-a", errors.New("Precondition failed: UID in precondition"))
			}},
		{name: "API answers not found", uid: "uid-node-a", code: http.StatusNotFound, says: "Node node-a no longer exists. Nothing was changed.",
			prep: func(f *fakeNodes) {
				f.patchErr = apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "node-a")
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, f := newNodeServer(t)
			if tt.prep != nil {
				tt.prep(f)
			}
			rec := s.adminPost(t, "/admin/nodes/node-a/managed", "root", confirmedOff(tt.uid, "off"), true)
			if text := textOf(mainContent(rec.Body.String())); rec.Code != tt.code || !strings.Contains(text, tt.says) {
				t.Errorf("%d, want %d saying %q:\n%s", rec.Code, tt.code, tt.says, text)
			}
			s.kube.mu.Lock()
			events := len(s.kube.recorded)
			s.kube.mu.Unlock()
			if events != 0 || strings.Contains(s.logs.String(), `"msg":"admin write"`) {
				t.Errorf("an audit of a write that did not happen: %d events\n%s", events, s.logs.String())
			}
		})
	}
}

// TestAdminNodeSwitchAuthorization (section 12): only a portal administrator
// switches nodes, with a fresh review of their own right; a user who may
// patch nodes but is no portal administrator is not found and reaches no
// node; a right revoked after the confirmation refuses the write, logged
// with the user and the node; a refusal by the cluster of the
// administrator's own token is shown as such.
func TestAdminNodeSwitchAuthorization(t *testing.T) {
	t.Parallel()
	t.Run("non-admin with the node right", func(t *testing.T) {
		t.Parallel()
		s, f := newNodeServer(t)
		s.sar.mu.Lock()
		s.sar.rules = append(s.sar.rules, rule{"alice", verbPatch, "", resourceNodes, "", ""})
		s.sar.mu.Unlock()
		if rec := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "alice"); rec.Code != http.StatusNotFound {
			t.Errorf("GET by alice: %d, want 404", rec.Code)
		}
		if rec := s.adminPost(t, "/admin/nodes/node-a/managed", "alice", confirmedOff("uid-node-a", "off"), true); rec.Code != http.StatusNotFound {
			t.Errorf("POST by alice: %d, want 404", rec.Code)
		}
		if len(f.made()) != 0 || len(f.tokens()) != 0 {
			t.Errorf("a tenant's request reached the cluster: patches %v, reads %v", f.made(), f.tokens())
		}
	})
	t.Run("right revoked after the confirmation", func(t *testing.T) {
		t.Parallel()
		s, f := newNodeServer(t)
		if rec := s.do("GET", "/admin/nodes/node-a/managed?managed=false", "root"); rec.Code != http.StatusOK {
			t.Fatalf("GET: %d", rec.Code)
		}
		s.sar.revoke(rule{"group:portal-admins", verbPatch, "", resourceNodes, "", ""})
		rec := s.adminPost(t, "/admin/nodes/node-a/managed", "root", confirmedOff("uid-node-a", "off"), true)
		if rec.Code != http.StatusForbidden || len(f.made()) != 0 {
			t.Errorf("POST: %d, patches %v; want 403 and none", rec.Code, f.made())
		}
		logs := s.logs.String()
		if !strings.Contains(logs, `"msg":"node switch refused: the administrator may not patch the node"`) ||
			!strings.Contains(logs, `"user":"root"`) || !strings.Contains(logs, `"node":"node-a"`) || strings.Contains(logs, `"msg":"admin write"`) {
			t.Errorf("the refusal is not logged with the user and the node, or a write is:\n%s", logs)
		}
	})
	t.Run("the cluster refuses the administrator's token", func(t *testing.T) {
		t.Parallel()
		s, f := newNodeServer(t)
		f.patchErr = apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "node-a", errors.New("denied by namespace-label-fence"))
		rec := s.adminPost(t, "/admin/nodes/node-a/managed", "root", confirmedOff("uid-node-a", "off"), true)
		if rec.Code != http.StatusForbidden || !strings.Contains(textOf(mainContent(rec.Body.String())), "The cluster refused the change") {
			t.Errorf("POST: %d, want 403 from the cluster", rec.Code)
		}
		if p := f.made(); len(p) != 1 || p[0].token != tokenRoot {
			t.Errorf("patches %+v, want one with the administrator's own token", p)
		}
	})
}

// TestUserNodeClientSendsOnlyTheUsersToken (section 12): the node read and
// the label patch carry the administrator's token, never the portal's
// ServiceAccount token, without impersonation, and no request goes out
// without a token.
func TestUserNodeClientSendsOnlyTheUsersToken(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var got []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Clone(r.Context()))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Node","metadata":{"name":"node-a","uid":"8f2c"},"status":{"allocatable":{"nvidia.com/gpu":"4"}}}`))
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("sa-file-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := UserNodeClient(&rest.Config{Host: srv.URL, BearerToken: "sa-token", BearerTokenFile: file,
		Impersonate: rest.ImpersonationConfig{UserName: "someone"}})
	facts, err := c.Node(t.Context(), "admin-token", "node-a")
	if err != nil || facts.UID != "8f2c" || facts.GPUs != 4 {
		t.Fatalf("Node: %+v %v", facts, err)
	}
	if err := c.Patch(t.Context(), "admin-token", "node-a", nodeLabelPatch("8f2c", "false")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Node(t.Context(), "", "node-a"); err == nil {
		t.Error("a read without a token went out")
	}
	if err := c.Patch(t.Context(), "", "node-a", nodeLabelPatch("8f2c", "false")); err == nil {
		t.Error("a patch without a token went out")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("%d requests, want 2", len(got))
	}
	for _, r := range got {
		if a := r.Header.Get("Authorization"); a != "Bearer admin-token" || r.Header.Get("Impersonate-User") != "" {
			t.Errorf("%s %s: Authorization %q, impersonating %q; want the administrator's token only",
				r.Method, r.URL.Path, a, r.Header.Get("Impersonate-User"))
		}
	}
	if got[1].Method != http.MethodPatch || got[1].Header.Get("Content-Type") != "application/merge-patch+json" {
		t.Errorf("%s %s, want a merge patch", got[1].Method, got[1].Header.Get("Content-Type"))
	}
}
