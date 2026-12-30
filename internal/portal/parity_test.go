package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// The rule of 22 Dec 2026: what the portal can do, the API and Git can do too,
// because every action is a write of a Kubernetes object. The test below reads
// every POST route from the router and holds each to an entry that names the
// object and the fields; it sends the form and compares what was written with
// the names. A difference that remains is said in the entry, and the reference
// guide shows the entries as a table.

// parityEntry is an action of the portal and what does the same with oc or
// from Git.
type parityEntry struct {
	// Action is what the administrator or the user does, in the portal's words.
	Action string
	// Object is the kind written; "" for an action that writes none, and Gap
	// then says why.
	Object string
	// Create and Delete tell that the object itself comes or goes; Fields are
	// the fields that change, a list's without its index.
	Create, Delete bool
	Fields         []string
	// Gap is what is not the same without the portal; "" when nothing is.
	Gap string
	// posts send the action's forms, confirmed, each to a server of its own;
	// together they change every field of Fields and nothing else.
	posts []parityPost
}

// parityPost sends a form and returns the answer, with the writes made for it.
type parityPost func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite)

// parityWrite is one call that writes, in the order made: its verb, its object
// as "Kind/name" and that object as JSON before and after it (nil: not there).
type parityWrite struct {
	verb, target  string
	before, after any
}

// The differences several entries share: the entry holds the number, and the
// guide the texts (parityNotes) under the table.
const (
	gapClusterAdmin = "(1)"
	gapDecision     = "(2)"
)

var parityNotes = []string{
	"The portal writes it for a portal administrator. With `oc` or from Git it takes the right to write `gpupools` or `gputeams`, which the role `opengpuaas-admin` does not hold. A cluster administrator can give that right, and no more, to the Git tool's account.",
	"With `oc` or from Git it takes a cluster administrator, and `spec.approval.by` must be the name of who writes it: a decision from Git carries the name of the Git tool's account. " +
		"Nobody decides his own request, or one that names no requester: the policy refuses it as the portal does. The portal also refuses one that cannot take effect now (no room in the lifetime limit, a card in maintenance); no policy does.",
}

// portalAdds are what the portal writes beside the fields of an entry, each
// with what is missing without it. The guide names them under the table.
var portalAdds = map[string]string{
	"metadata.annotations[" + annotationTrail + "]":       "the entry of the trail; after a change made otherwise the page says that settings changed since",
	"metadata.labels[" + LabelManagedBy + "]":             "says that the portal made it",
	"metadata.annotations[" + AnnotationRequestedBy + "]": "who asked for it",
	"spec.requester": "who asked for it; without it nobody can decide its Lifetime request",
}

// parityEntries are the entries of every POST route.
func parityEntries() map[string][]parityEntry {
	gold := func(t *testing.T) testServer {
		s := newWriteServer(t)
		s.kube.params.Data["timedMaximum.default"] = "168h"
		return s
	}
	onReservation := func(route, user string, form func(*v1alpha1.GPUReservation) url.Values) parityPost {
		return func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
			s := newAdminServer(t)
			now := s.clk.Now()
			s.kube.put(reservedAssignment("team-b", "one", now.Add(-5*time.Hour), now.Add(19*time.Hour)))
			return s.parity(t, parityPath(route), user, form(s.kube.get("team-b", "one")))
		}
	}
	onRequest := func(route string, kv ...string) parityPost {
		return func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
			s := newWriteServer(t)
			setLifetimeLimit(s, "400Gi")
			ga := waitingLifetimeRequest(s, "team-b", "one")
			if route == routeAdminLifetime {
				ga.Spec.Kind = v1alpha1.KindTimed
				s.kube.put(ga)
				ga = s.kube.get("team-b", "one")
			}
			return s.parity(t, parityPath(route), "root", decisionForm(ga, kv...))
		}
	}
	onPool := func(change func(*v1alpha1.GPUPoolSpec), form url.Values) parityPost {
		return func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
			s := gold(t)
			if change != nil {
				change(&s.kube.gpuPools[0].Spec)
			}
			form.Set(formVersion, s.kube.pool("pool-a").ResourceVersion)
			rec, writes := s.parity(t, "/admin/pools/pool-a", "root", form)
			if rec.Code == http.StatusOK && len(writes) == 0 { // a page with facts: its button sends them
				rec, writes = s.parity(t, "/admin/pools/pool-a", "root", hiddenFields(mainContent(rec.Body.String())))
			}
			return rec, writes
		}
	}
	onTeam := func(path string, change func(*v1alpha1.GPUTeamSpec), form url.Values) parityPost {
		return func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
			s := teamAServer(t)
			if change != nil {
				change(&s.kube.gpuTeams[0].Spec)
			}
			return s.parity(t, "/admin/teams/team-a/"+path, "root", form)
		}
	}
	firstSave := func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
		s := newWriteServer(t)
		return s.parity(t, "/admin/teams/team-a/enabled", "root", teamSave(""))
	}
	maintained := func(sp *v1alpha1.GPUPoolSpec) {
		if err := setMaintenance(sp, []string{"GPU-0"}, "2027-01-10T09:00", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
			panic(err)
		}
	}
	overridden := func(sp *v1alpha1.GPUTeamSpec) {
		q := resource.MustParse("200Gi")
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Quota: &q}}
	}

	return map[string][]parityEntry{
		routeAssign: {{Action: "Reserve a GPU", Object: "GPUReservation", Create: true,
			Fields: []string{"spec.pool", "spec.memory", "spec.cards", "spec.duration", "spec.kind"},
			Gap: "While its file is in Git, the tool makes the reservation again, for a new full duration, each time it has ended or was released, deleted or reclaimed: remove the file first. " +
				"`spec.requester` must be the name of who writes it, or be left out: the portal then shows \"(created with oc)\", and nobody can decide its Lifetime request.",
			posts: []parityPost{
				func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
					s := newTestServer(t)
					form := assignForm("team-b", "pool-a", "20Gi", "8h", "new")
					form.Set(fieldLifetime, confirmYes)
					return s.parity(t, routeAssign, "alice", form)
				},
				func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
					return wholeCardServer(t).parity(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "2", "8h"))
				},
			}}},
		routeRelease: {{Action: "Release a reservation", Object: "GPUReservation", Delete: true,
			posts: []parityPost{onReservation(routeRelease, "alice", releaseForm)}}},
		routeAdminDelete: {{Action: "Delete a reservation", Object: "GPUReservation", Delete: true,
			posts: []parityPost{onReservation(routeAdminDelete, "root", releaseForm)}}},
		routeAdminReclaim: {{Action: "Reclaim now", Object: "GPUReservation", Delete: true, Fields: []string{"metadata.annotations[" + v1alpha1.AnnotationReclaim + "]"},
			Gap: "Not possible from Git: the annotation counts for 10 minutes only and the deletion must follow it. With `oc`, a cluster administrator only (see \"Reclaim a reservation now\").",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
				s := newAdminServer(t)
				now := s.clk.Now()
				s.kube.put(reservedAssignment("team-b", "one", now.Add(-time.Hour), now.Add(time.Hour)))
				return s.parity(t, parityPath(routeAdminReclaim), "root",
					url.Values{fieldUID: {string(s.kube.get("team-b", "one").UID)}, formReason: {"needed elsewhere"}, fieldConfirm: {confirmYes}})
			}}}},
		routeRenew: {{Action: "Renew a reservation from an old link", Object: "GPUReservation", Fields: []string{"spec.duration"},
			posts: []parityPost{onReservation(routeRenew, "alice", func(ga *v1alpha1.GPUReservation) url.Values { return renewForm(ga, "48h") })}}},
		routeAdminRenew: {{Action: "Renew or shorten a reservation", Object: "GPUReservation", Fields: []string{"spec.duration"},
			posts: []parityPost{onReservation(routeAdminRenew, "root", func(ga *v1alpha1.GPUReservation) url.Values { return renewForm(ga, "2h") })}}},
		routeExtend: {{Action: "Add days", Object: "GPUReservation", Fields: []string{"spec.duration"},
			Gap: "The field is the whole duration since the start, not the days added.",
			posts: []parityPost{onReservation(routeExtend, "alice", func(ga *v1alpha1.GPUReservation) url.Values {
				return url.Values{fieldUID: {string(ga.UID)}, fieldGeneration: {fmt.Sprint(ga.Generation)}, fieldDays: {"1"}}
			})}}},
		routeLifetime: {{Action: "Request Lifetime", Object: "GPUReservation", Fields: []string{"spec.kind"},
			posts: []parityPost{onReservation(routeLifetime, "alice", lifetimeForm)}}},
		routeAdminApprove: {{Action: "Approve a Lifetime request", Object: "GPUReservation", Fields: []string{"spec.approval"}, Gap: gapDecision,
			posts: []parityPost{onRequest(routeAdminApprove)}}},
		routeAdminRefuse: {{Action: "Refuse a Lifetime request", Object: "GPUReservation", Fields: []string{"spec.approval"}, Gap: gapDecision,
			posts: []parityPost{onRequest(routeAdminRefuse, formReason, "no capacity")}}},
		routeAdminLifetime: {{Action: "Make a reservation Lifetime", Object: "GPUReservation", Fields: []string{"spec.kind", "spec.approval"}, Gap: gapDecision,
			posts: []parityPost{onRequest(routeAdminLifetime)}}},
		routeAdminPool: {
			{Action: "Save a pool's settings", Object: "GPUPool", Gap: gapClusterAdmin,
				Fields: []string{"spec.displayName", "spec.enabled", "spec.default", "spec.level", "spec.teamQuota", "spec.lifetimeLimit", "spec.mode", "spec.strictOrder", "spec.wholeCardOnlyCards"},
				posts: []parityPost{
					onPool(nil, func() url.Values {
						v := poolSave("", formDisplayName, "Big cards", formServiceLevel, levelPrefix+"gold", formTeamQuota, "160", formLifetimeLimit, "80", formWholeCardOnlyShown, "1")
						v[formWholeCardOnly] = []string{"GPU-0"} // the enabled box is not ticked: switched off
						return v
					}()),
					onPool(nil, poolSave("", formEnabled, "on", formMode, string(v1alpha1.PoolModeWholeCard), formStrictOrderShown, "on", formStrictOrder, "on")),
				}},
			{Action: "Put a card in maintenance, or clear it", Object: "GPUPool", Fields: []string{"spec.maintenance"}, Gap: gapClusterAdmin,
				posts: []parityPost{
					onPool(nil, poolSave("", formPriceAction, actionSetMaintenance, formMaintenanceTarget, "card:GPU-0", formMaintenanceFrom, "2027-01-10T09:00")),
					onPool(maintained, poolSave("", formPriceAction, actionClearMaintenance, formMaintenanceCard, "GPU-0")),
				}},
			{Action: "Add or remove a price entry", Object: "GPUPool", Fields: []string{"spec.pricing"}, Gap: gapClusterAdmin,
				posts: []parityPost{
					onPool(nil, poolSave("", formPriceAction, priceAdd, formPriceFrom, "2027-01-20", formCostPerGBHour, "0.5")),
					onPool(func(sp *v1alpha1.GPUPoolSpec) {
						sp.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)), CostPerGBHour: "0.5"}}
					}, poolSave("", formPriceAction, priceRemove, formRemovePriceFrom, "2027-01-20T00:00:00Z")),
				}},
		},
		routeAdminTeamEnabled: {
			{Action: "Switch a team on or off", Object: "GPUTeam", Fields: []string{"spec.enabled"}, Gap: gapClusterAdmin,
				posts: []parityPost{onTeam("enabled", nil, teamSave("3"))}},
			{Action: "The first save of a team", Object: "GPUTeam", Create: true, Fields: []string{"spec.team", "spec.enabled"}, Gap: gapClusterAdmin + " The object has the team's name; when that is no valid object name, a name of your choice with a dot in it.",
				posts: []parityPost{firstSave}},
		},
		routeAdminTeamPool: {{Action: "Set a team's access, quota, lifetime limit and namespace caps in a pool", Object: "GPUTeam", Gap: gapClusterAdmin,
			Fields: []string{"spec.pools[].pool", "spec.pools[].access", "spec.pools[].quota", "spec.pools[].lifetimeLimit", "spec.pools[].namespaceCaps"},
			posts:  []parityPost{onTeam("pools/pool-a", nil, teamSave("3", formQuota, "300", formLifetimeLimit, "100", formCapPrefix+"team-a", "100"))}}},
		routeAdminTeamPoolReset: {{Action: "Use the pool's own settings for a team", Object: "GPUTeam", Fields: []string{"spec.pools"}, Gap: gapClusterAdmin + " The team's entry of the pool is removed.",
			posts: []parityPost{onTeam("pools/pool-a/reset", overridden, teamSave("3"))}}},
		routeAdminTeamPoolsOff: {{Action: "Switch every pool off for a team", Object: "GPUTeam", Fields: []string{"spec.pools[].pool", "spec.pools[].access"},
			Gap:   gapClusterAdmin + " One entry for each pool there is now: a pool added later is not in it.",
			posts: []parityPost{onTeam("pools-off", nil, teamSave("3"))}}},
		routeAdminTeamPoolsOn: {{Action: "Switch the pools back on for a team", Object: "GPUTeam", Fields: []string{"spec.pools[].access"}, Gap: gapClusterAdmin,
			posts: []parityPost{onTeam("pools-on", func(sp *v1alpha1.GPUTeamSpec) {
				overridden(sp)
				sp.Pools[0].Access = v1alpha1.PoolAccessOff
			}, teamSave("3"))}}},
		routeAdminNamespace: {{Action: "Set a namespace's team and level", Object: "Namespace",
			Fields: []string{"metadata.labels[" + teams.DefaultTeamKey + "]", "metadata.labels[" + teams.DefaultLevelKey + "]"},
			Gap:    "The label keys are those of Settings. Without the portal nobody is shown the reservations that a move to another team touches.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
				s, p := newLabelServer(t)
				rec, writes := s.parity(t, "/admin/namespaces/team-b", "root", labelForm("1", formTeam, "team-z", formLevel, "gold"))
				return rec, append(writes, patchesOf(t, "Namespace", p.made())...)
			}}}},
		routeAdminNewPool: {{Action: "Create a pool", Object: "GPUPoolClass", Create: true, Fields: []string{"spec.model", "spec.allNodes", "spec.nodes"},
			Gap:   "It takes a cluster administrator, in the portal too. The portal looks first whether the operator would accept the pool; a file is written all the same, and the condition `Accepted` then says why not. Only where the operator installs the application.",
			posts: []parityPost{newPoolPost(newPoolForm()), newPoolPost(newPoolForm(formPoolNodes, poolNodesChosen, formPoolNode, "node-a"))}}},
		routeAdminPoolNodes: {{Action: "Change the nodes of a pool", Object: "GPUPoolClass", Fields: []string{"spec.allNodes", "spec.nodes"},
			Gap:   "It takes a cluster administrator, in the portal too. The portal says what runs on a node that is taken out; a file does not.",
			posts: []parityPost{poolNodesPost(nil, "node-b"), poolNodesPost([]string{"node-a"}, "node-b"), poolNodesPost([]string{"node-a"})}}},
		routeAdminPoolDelete: {{Action: "Delete a pool", Object: "GPUPoolClass", Delete: true,
			Gap: "It takes a cluster administrator, in the portal too. The portal deletes nothing while a reservation holds the pool; with `oc`, or from Git, the deletion is taken and waits. It cannot be undone.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
				s := poolDeleteSite(t)
				_, confirm, _ := askPool(t, s, deletePath, url.Values{})
				rec, writes := s.parity(t, deletePath, "root", confirm)
				for range poolWrites(s).calls {
					writes = append(writes, parityWrite{verb: "delete", target: "GPUPoolClass/" + nodesPool})
				}
				return rec, writes
			}}}},
		routeAdminNode: {{Action: "Take a node out of OpenGPUaaS, or bring it back", Object: "Node", Fields: []string{"metadata.labels[" + v1alpha1.LabelManaged + "]"},
			Gap: "The portal does not bring a node back while pods use its GPUs, or when it cannot read them. No policy checks that: look for such pods first. A ServiceAccount is refused, so a Git tool that applies with one cannot do it until a cluster administrator lists that account in the policy `managed-label-protection`; the operator has no setting for that.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
				s, f := newNodeServer(t)
				rec, writes := s.parity(t, "/admin/nodes/node-a/managed", "root", nodeForm("false", "true"))
				return rec, append(writes, patchesOf(t, "Node", f.made())...)
			}}}},
		routeAdminSettingsMIG: {{Action: "Switch the MIG mode", Object: "OpenGPUaaS", Fields: []string{"spec.mig.mode", "spec.mig.technologyPreviewAcknowledged"},
			Gap: "The portal refuses Dynamic before Kubernetes 1.36: without it, check the version first. Only where the operator installs the application. An install with Kustomize has no such object: there the mode is a value of the overlay, and the portal cannot switch it.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
				s, f, _ := newMIGServer(t)
				rec, writes := s.parity(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true))
				_, patches := f.calls()
				return rec, append(writes, patchesOf(t, "OpenGPUaaS", patches)...)
			}}}},
		routeNoticePreview: {{Action: "Review the changes of the reservation notices", Gap: "Shows the confirmation page. It changes no object: \"Turn reservation notices on or off\" does.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
				s, f := noticeSettingsServer(t, true)
				rec, writes := s.parity(t, routeNoticePreview, "root", noticeSelection())
				_, patches := f.calls()
				return rec, append(writes, patchesOf(t, "OpenGPUaaS", patches)...)
			}}}},
		routeNoticeApply: {{Action: "Turn reservation notices on or off", Object: "OpenGPUaaS", Fields: []string{"spec.notifications.events"},
			Gap: "The field is the whole list of the events that are on. Only where the operator installs the application. An install with Kustomize has no such object: there the list is the value `notificationEvents` of the overlay, and the portal cannot change it.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
				s, f := noticeSettingsServer(t, true)
				form := noticeSelection()
				form.Set(fieldConfirm, confirmYes)
				rec, writes := s.parity(t, routeNoticeApply, "root", form)
				_, patches := f.calls()
				return rec, append(writes, patchesOf(t, "OpenGPUaaS", patches)...)
			}}}},
		routeSignOut: {{Action: "Sign out", Gap: "Ends the browser's session in the portal. It changes no object, so there is nothing to do in its place.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
				return newTestServer(t).parity(t, routeSignOut, "alice", url.Values{})
			}}}},
	}
}

// onlyWithoutThePortal are the fields of the specs that no action of the portal
// writes, each with its reason.
var onlyWithoutThePortal = map[string]string{
	"GPUPool spec.deviceClassName":    "set when the pool is created, by the controller or a cluster administrator, and never changed",
	"GPUTeam spec.discounts":          "a cluster administrator sets the discounts of a team with oc or from Git: the portal has no page for them yet",
	"GPUPool spec.openshiftAI":        "the pools of the OpenShift AI option are chosen with oc or from Git until the portal's pool page has the choice",
	"GPUReservation spec.openshiftAI": "the portal's own mark comes with a later step of the OpenShift AI option: until then its user sets it with oc or from Git",
}

// parityPath is route for the reservation team-b/one.
func parityPath(route string) string {
	return strings.NewReplacer("{namespace}", "team-b", "{name}", "one").Replace(route)
}

// parity posts form to path as user and returns the answer with every write
// the portal made for it with its own client. The writes made with the
// administrator's token go through clients of their own (patchesOf).
func (s testServer) parity(t *testing.T, path, user string, form url.Values) (*httptest.ResponseRecorder, []parityWrite) {
	t.Helper()
	k := &parityKube{Kube: s.srv.kube, t: t, fake: s.kube}
	s.srv.kube = k
	var rec *httptest.ResponseRecorder
	if user == "root" {
		rec = s.adminPost(t, path, user, form, true)
	} else {
		rec = s.postForm(t, path, user, form, true)
	}
	return rec, k.writes
}

// parityKube records every write, of any kind and also a refused one, but the
// event that tells the action.
type parityKube struct {
	Kube
	t      *testing.T
	fake   *fakeKube
	mu     sync.Mutex
	writes []parityWrite
}

func (k *parityKube) record(verb string, obj client.Object, do func() error) error {
	if _, ok := obj.(*corev1.Event); ok {
		return do()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	name := strings.TrimPrefix(obj.GetNamespace()+"/"+obj.GetName(), "/")
	w := parityWrite{verb: verb, target: reflect.TypeOf(obj).Elem().Name() + "/" + name, before: k.stored(obj)}
	err := do()
	w.after = k.stored(obj)
	k.writes = append(k.writes, w)
	return err
}

// stored is the fake's object of obj's kind and name as JSON, nil without one
// or for a kind it does not hold.
func (k *parityKube) stored(obj client.Object) any {
	k.fake.mu.Lock()
	defer k.fake.mu.Unlock()
	var found client.Object
	switch obj.(type) {
	case *v1alpha1.GPUReservation:
		if ga := k.fake.assignments[obj.GetNamespace()+"/"+obj.GetName()]; ga != nil {
			found = ga
		}
	case *v1alpha1.GPUPool:
		for i := range k.fake.gpuPools {
			if k.fake.gpuPools[i].Name == obj.GetName() {
				found = &k.fake.gpuPools[i]
			}
		}
	case *v1alpha1.GPUTeam:
		for i := range k.fake.gpuTeams {
			if k.fake.gpuTeams[i].Name == obj.GetName() {
				found = &k.fake.gpuTeams[i]
			}
		}
	}
	if found == nil {
		return nil
	}
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(found)
	if err != nil {
		k.t.Error(err)
	}
	return u
}

func (k *parityKube) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return k.record("create", obj, func() error { return k.Kube.Create(ctx, obj, opts...) })
}

func (k *parityKube) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return k.record("delete", obj, func() error { return k.Kube.Delete(ctx, obj, opts...) })
}

func (k *parityKube) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	return k.record("patch", obj, func() error { return k.Kube.Patch(ctx, obj, patch, opts...) })
}

func (k *parityKube) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return k.record("update", obj, func() error { return k.Kube.Update(ctx, obj, opts...) })
}

// patchesOf are the patches made of a kind the fake API does not hold, one
// write each: what a patch sets is what it changes.
func patchesOf(t *testing.T, kind string, calls []patchCall) []parityWrite {
	t.Helper()
	var out []parityWrite
	for _, c := range calls {
		w := parityWrite{verb: "patch", target: kind + "/" + c.name}
		if err := json.Unmarshal([]byte(c.body), &w.after); err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	return out
}

// parityIgnored are what every write of an object moves, and the status, which
// is the controller's.
var parityIgnored = regexp.MustCompile(`^(status|kind$|apiVersion$|metadata\.(name|namespace|uid|resourceVersion|generation|creationTimestamp)$)`)

// parityLeaves are the values of v by their path: a list's without its index,
// a label's or an annotation's with its key in brackets.
func parityLeaves(path string, v any, out map[string][]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			next := strings.TrimPrefix(path+"."+k, ".")
			if path == "metadata.labels" || path == "metadata.annotations" {
				next = path + "[" + k + "]"
			}
			parityLeaves(next, e, out)
		}
	case []any:
		for _, e := range x {
			parityLeaves(path+"[]", e, out)
		}
	default:
		if path != "" && !parityIgnored.MatchString(path) { // "": no object
			out[path] = append(out[path], fmt.Sprint(x))
		}
	}
}

// fields are the paths w changed, none for a deletion.
func (w parityWrite) fields() []string {
	if w.verb == "delete" {
		return nil
	}
	old, now := map[string][]string{}, map[string][]string{}
	parityLeaves("", w.before, old)
	parityLeaves("", w.after, now)
	var out []string
	for path := range now {
		if !slices.Equal(old[path], now[path]) {
			out = append(out, path)
		}
	}
	for path := range old {
		if _, kept := now[path]; !kept {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// within tells that path is field or lies in it.
func within(path, field string) bool {
	rest, ok := strings.CutPrefix(path, field)
	return ok && (rest == "" || rest[0] == '.' || rest[0] == '[')
}

// check sends the entry's forms and holds what they wrote to what it names.
func (e parityEntry) check(t *testing.T) {
	t.Helper()
	want := http.StatusSeeOther
	if e.Object == "" {
		want = http.StatusOK // a page, for there is nothing to go back to
	}
	var forms [][]parityWrite
	for i, post := range e.posts {
		rec, writes := post(t)
		if rec.Code != want {
			t.Fatalf("%q, form %d: %d, want %d:\n%s", e.Action, i, rec.Code, want, textOf(mainContent(rec.Body.String())))
		}
		forms = append(forms, writes)
	}
	for _, p := range e.problems(forms) {
		t.Errorf("%q %s", e.Action, p)
	}
}

// problems are where the writes of the entry's forms are not what it names:
// each form writes one object, once, or marks it and then deletes it.
func (e parityEntry) problems(forms [][]parityWrite) []string {
	var out []string
	say := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	var verbs []string // "": a change, by an update or a patch
	switch {
	case len(forms) == 0:
		say("has no form")
	case e.Object == "" && e.Gap == "":
		say("names no object and gives no reason")
	case e.Object == "":
	case e.Create:
		verbs = []string{"create"}
	case e.Delete && len(e.Fields) > 0:
		verbs = []string{"", "delete"}
	case e.Delete:
		verbs = []string{"delete"}
	default:
		verbs = []string{""}
	}
	named := map[string]bool{}
	for i, writes := range forms {
		if len(writes) != len(verbs) {
			say("form %d makes %d writes, want %d", i, len(writes), len(verbs))
		}
		for j, w := range writes {
			kind, _, _ := strings.Cut(w.target, "/")
			if kind != e.Object || w.target != writes[0].target {
				say("form %d writes %s, want one %s", i, w.target, e.Object)
				continue
			}
			if j < len(verbs) && w.verb != verbs[j] && (verbs[j] != "" || w.verb == "create" || w.verb == "delete") {
				say("form %d: write %d is a %s, which the entry does not say", i, j, w.verb)
			}
			for _, path := range w.fields() {
				if portalAdds[path] != "" {
					continue
				}
				f := slices.IndexFunc(e.Fields, func(f string) bool { return within(path, f) })
				if f < 0 {
					say("form %d writes %s of the %s, which the entry does not name", i, path, kind)
					continue
				}
				named[e.Fields[f]] = true
			}
		}
	}
	for _, f := range e.Fields {
		if !named[f] {
			say("names %s, and its forms do not change it", f)
		}
	}
	return out
}

// TestParitySeesEveryWrite: a write the entry does not name is seen, also when
// it touches the same fields of another object, or is undone by the next one.
func TestParitySeesEveryWrite(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	k := &parityKube{Kube: s.srv.kube, t: t, fake: s.kube}
	save := func(pool string, change func(*v1alpha1.GPUPoolSpec)) {
		p := s.kube.pool(pool).DeepCopy()
		change(&p.Spec)
		if err := k.Update(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	rename := func(to string) func(*v1alpha1.GPUPoolSpec) {
		return func(sp *v1alpha1.GPUPoolSpec) { sp.DisplayName = to }
	}
	strict := func(sp *v1alpha1.GPUPoolSpec) { sp.StrictOrder = !sp.StrictOrder }
	entry := parityEntry{Action: "Rename a pool", Object: "GPUPool", Fields: []string{"spec.displayName"}}
	for name, tt := range map[string]struct {
		do   func()
		want string // "": no problem
	}{
		"the named write":             {func() { save("pool-a", rename("one")) }, ""},
		"a second object, same field": {func() { save("pool-a", rename("two")); save("pool-b", rename("two")) }, "writes GPUPool/pool-b"},
		"an earlier write, undone":    {func() { save("pool-a", strict); save("pool-a", strict); save("pool-a", rename("three")) }, "writes spec.strictOrder"},
		"the same write twice":        {func() { save("pool-a", rename("four")); save("pool-a", rename("five")) }, "makes 2 writes"},
		"another kind": {func() {
			save("pool-a", rename("six"))
			_ = k.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "more"}}) // the fake refuses it
		}, "writes ConfigMap/team-a/more"},
	} {
		k.writes = nil
		tt.do()
		got := strings.Join(entry.problems([][]parityWrite{k.writes}), "\n")
		if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}

	// Two patches of one node are two writes: the later one hides nothing.
	node := parityEntry{Action: "Take a node out", Object: "Node", Fields: []string{"metadata.labels[a]"}}
	two := patchesOf(t, "Node", []patchCall{{name: "n", body: `{"spec":{"unschedulable":true}}`}, {name: "n", body: `{"metadata":{"labels":{"a":"b"}}}`}})
	if got := strings.Join(node.problems([][]parityWrite{two}), "\n"); !strings.Contains(got, "writes spec.unschedulable") {
		t.Errorf("an earlier patch: %q", got)
	}
}

// TestParityGapsAreTheRules: what the guide says of rights and policies is what
// deploy/base ships. A change there changes the notes too.
func TestParityGapsAreTheRules(t *testing.T) {
	t.Parallel()
	var role rbacv1.ClusterRole
	decodeOne(t, "rbac/opengpuaas-admin.yaml", &role)
	for _, resource := range []string{"gpupools", "gputeams"} {
		for _, r := range role.Rules {
			if slices.Contains(r.Resources, resource) || slices.Contains(r.Resources, "*") {
				if !slices.Equal(r.Verbs, []string{"get", "list", "watch"}) {
					t.Errorf("opengpuaas-admin may %v %s: note (1) says that it only reads them", r.Verbs, resource)
				}
			}
		}
	}
	for file, want := range map[string][]string{
		// (1) The right to write is enough: these bind the controller, the
		// portal and the status alone.
		"gpupool-write-protection": {
			`!variables.isStatus || variables.isController || authorizer.group("rbac.authorization.k8s.io").resource("clusterroles").check("escalate").allowed()`,
			"!variables.isController || ",
			// Only for a pool with a GPUPoolClass, whoever writes.
			"!variables.isController || ", `request.operation != "DELETE" || !(oldObject.metadata.name in variables.managedPools)`,
			"!variables.isPortal || "},
		"gputeam-write-protection": {
			`!variables.isStatus || request.userInfo.username == variables.controllerServiceAccount || authorizer.group("rbac.authorization.k8s.io").resource("clusterroles").check("escalate").allowed()`,
			"!variables.isPortal || "},
		// A ServiceAccount may not set the node's label.
		"managed-label-protection": {"!variables.isNode", "!variables.isServiceAccount || request.userInfo.username in variables.allowedServiceAccounts"},
	} {
		got := policyRules(t, file)
		if len(got) != len(want) {
			t.Errorf("%s has %d rules, want %d: do the guide's notes still hold?", file, len(got), len(want))
			continue
		}
		for i := range want {
			if !strings.HasPrefix(got[i], want[i]) {
				t.Errorf("%s: rule %d is %q, want %q first", file, i, got[i], want[i])
			}
		}
	}
	// (2), the requester and the reclaim mark.
	static := policyRules(t, "gpureservation-static-policy")
	for _, want := range []string{
		"!variables.approvalChanged || variables.isClusterAdmin || (!variables.isCreate && variables.isPortal)",
		"!variables.approvalChanged || variables.isPortal || !has(object.spec.approval) || object.spec.approval.by == request.userInfo.username",
		`!variables.isCreate || variables.requester == "" || variables.isPortal || variables.requester == request.userInfo.username`,
		`!variables.approvalChanged || !has(object.spec.approval) || (!variables.isCreate && variables.requester != "" && variables.requester != object.spec.approval.by)`,
		"!variables.reclaimSet || (!variables.isCreate && variables.isPortal) || variables.isClusterAdmin",
	} {
		if !slices.Contains(static, want) {
			t.Errorf("gpureservation-static-policy no longer has the rule %q, which the guide tells", want)
		}
	}
}

// policyRules are the expressions of a policy of deploy/base, each on one line.
func policyRules(t *testing.T, name string) []string {
	t.Helper()
	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	if err := yaml.UnmarshalStrict(manifestDocs(t, "policies/"+name+".yaml")[0], &policy); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, v := range policy.Spec.Validations {
		out = append(out, strings.Join(strings.Fields(v.Expression), " "))
	}
	return out
}

// TestEveryWriteHasTheSameInTheAPI holds every POST route of the router to the
// rule: its entries name the object and the fields that its forms write.
func TestEveryWriteHasTheSameInTheAPI(t *testing.T) {
	t.Parallel()
	entries, writes := parityEntries(), newPoolSite(t).srv.writes // with those of the managed pools
	for key := range writes {
		_, route, _ := strings.Cut(key, " ")
		if len(entries[route]) == 0 {
			t.Errorf("%s has no entry: name the object and the fields that do the same with oc or from Git, or say why there is none", key)
			continue
		}
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			for _, e := range entries[route] {
				e.check(t)
			}
		})
	}
	for route := range entries {
		if writes[http.MethodPost+" "+route] == nil {
			t.Errorf("%s has an entry but is no POST route", route)
		}
	}
}

// TestEveryFieldIsAnActionOrListed is the other way round: a field an
// administrator or a user may set is written by an action of the portal, or
// listed with the reason it is not.
func TestEveryFieldIsAnActionOrListed(t *testing.T) {
	t.Parallel()
	named := map[string]bool{"GPUReservation spec.requester": true} // portalAdds
	for _, list := range parityEntries() {
		for _, e := range list {
			for _, f := range e.Fields {
				named[e.Object+" "+f] = true
			}
		}
	}
	for prefix, spec := range map[string]reflect.Type{
		"GPUReservation spec.":  reflect.TypeFor[v1alpha1.GPUReservationSpec](),
		"GPUPool spec.":         reflect.TypeFor[v1alpha1.GPUPoolSpec](),
		"GPUTeam spec.":         reflect.TypeFor[v1alpha1.GPUTeamSpec](),
		"GPUTeam spec.pools[].": reflect.TypeFor[v1alpha1.TeamPool](),
	} {
		for i := range spec.NumField() {
			name, _, _ := strings.Cut(spec.Field(i).Tag.Get("json"), ",")
			if field := prefix + name; !named[field] && onlyWithoutThePortal[field] == "" {
				t.Errorf("no action of the portal writes %s, and it is not listed with a reason", field)
			}
		}
	}
	for field, reason := range onlyWithoutThePortal {
		if named[field] || reason == "" {
			t.Errorf("%s is listed as out of the portal's reach, but an action writes it, or no reason is given", field)
		}
	}
}

// parityTable is the entries as the guide shows them.
func parityTable() string {
	var rows []string
	for _, list := range parityEntries() {
		for _, e := range list {
			what := "none"
			if e.Object != "" {
				fields := ""
				for i, f := range e.Fields {
					fields += map[bool]string{true: "`", false: ", `"}[i == 0] + f + "`"
				}
				fields = strings.Replace(fields, "`spec.memory`, `spec.cards`", "`spec.memory` or `spec.cards`", 1)     // the API refuses both
				fields = strings.Replace(fields, "`spec.allNodes`, `spec.nodes`", "`spec.allNodes` or `spec.nodes`", 1) // and here
				switch what = "`" + e.Object + "`: "; {
				case e.Create:
					what += "create it with " + fields
				case e.Delete && fields != "":
					what += fields + ", then delete it"
				case e.Delete:
					what += "delete it"
				default:
					what += fields
				}
			}
			gap := e.Gap
			if gap == "" {
				gap = "-"
			}
			rows = append(rows, "| "+e.Action+" | "+what+" | "+gap+" |")
		}
	}
	slices.Sort(rows)
	return "| In the portal | With `oc` or from Git | What is not the same |\n|---|---|---|\n" + strings.Join(rows, "\n") + "\n"
}

// TestGuideShowsTheEntries: the table of the reference guide is the entries,
// and the text under it names what the portal adds.
func TestGuideShowsTheEntries(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../docs/admin/reference.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(b), "\n### The same from the portal, the API and Git\n")
	section, _, _ = strings.Cut(section, "\n## ")
	if table := parityTable(); !ok || !strings.Contains(section, table) {
		t.Errorf("docs/admin/reference.md does not hold this table; put it there and run hack/guides.sh:\n%s", table)
	}
	for i, note := range parityNotes {
		if line := fmt.Sprintf("\n%d. %s\n", i+1, note); !strings.Contains(section, line) {
			t.Errorf("the guide does not hold the note:%s", line)
		}
	}
	for add := range portalAdds {
		name := strings.TrimSuffix(regexp.MustCompile(`^metadata\.(labels|annotations)\[`).ReplaceAllString(add, ""), "]")
		if !strings.Contains(section, "`"+name+"`") {
			t.Errorf("the guide does not say that the portal adds %s", name)
		}
	}
}

// poolNodesPost changes the nodes of a pool from from to to; every node: none
// given.
func poolNodesPost(from []string, to ...string) parityPost {
	return func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
		s := poolNodesSite(t, from...)
		_, confirm, _ := askPool(t, s, nodesPath, nodesForm(to...))
		rec, writes := s.parity(t, nodesPath, "root", confirm)
		return rec, append(writes, patchesOf(t, "GPUPoolClass", poolWrites(s).patches)...)
	}
}

// newPoolPost looks at the confirmation of a new pool and confirms it. The pool
// is written with the administrator's token, through a client of its own.
func newPoolPost(form url.Values) parityPost {
	return func(t *testing.T) (*httptest.ResponseRecorder, []parityWrite) {
		s := newPoolSite(t)
		_, confirm, _ := askNewPool(t, s, form)
		rec, writes := s.parity(t, routeAdminNewPool, "root", confirm)
		for _, call := range poolWrites(s).calls {
			w := parityWrite{verb: strings.Fields(call)[0], target: "GPUPoolClass/" + newPoolNamed}
			made, err := json.Marshal(s.kube.poolClasses[newPoolNamed])
			if err != nil || json.Unmarshal(made, &w.after) != nil {
				t.Fatal(err)
			}
			writes = append(writes, w)
		}
		return rec, writes
	}
}
