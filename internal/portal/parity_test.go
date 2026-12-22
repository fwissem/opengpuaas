package portal

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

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

// parityPost sends a form and returns the answer, with the objects before and
// after it.
type parityPost func(t *testing.T) (rec *httptest.ResponseRecorder, before, after parityObjects)

// parityObjects are the API's objects as JSON, by kind and name.
type parityObjects map[string]any

// The differences several entries share: the entry holds the number, and the
// guide the texts (parityNotes) under the table.
const (
	gapClusterAdmin = "(1)"
	gapDecision     = "(2)"
)

var parityNotes = []string{
	"The portal writes it for a portal administrator. With `oc` or from Git it takes a cluster administrator: the role `opengpuaas-admin` only reads pools and teams.",
	"With `oc` or from Git it takes a cluster administrator, and `spec.approval.by` must be the name of who writes it: a decision from Git carries the name of the Git tool's account. " +
		"The portal lets nobody decide his own request; otherwise nothing stops a cluster administrator from doing so.",
}

// portalAdds are what the portal writes beside the fields of an entry, each
// with what is missing without it. The guide names them under the table.
var portalAdds = map[string]string{
	"metadata.annotations[" + annotationTrail + "]":       "the entry of the trail; after a change made otherwise the page says that settings changed since",
	"metadata.labels[" + LabelManagedBy + "]":             "says that the portal made it",
	"metadata.annotations[" + AnnotationRequestedBy + "]": "who asked for it",
	"spec.requester": "who asked for it; without it the portal cannot decide its Lifetime request",
}

// parityEntries are the entries of every POST route.
func parityEntries() map[string][]parityEntry {
	gold := func(t *testing.T) testServer {
		s := newWriteServer(t)
		s.kube.params.Data["timedMaximum.default"] = "168h"
		return s
	}
	onReservation := func(route, user string, form func(*v1alpha1.GPUReservation) url.Values) parityPost {
		return func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
			s := newAdminServer(t)
			now := s.clk.Now()
			s.kube.put(reservedAssignment("team-b", "one", now.Add(-5*time.Hour), now.Add(19*time.Hour)))
			return s.parity(t, parityPath(route), user, form(s.kube.get("team-b", "one")))
		}
	}
	onRequest := func(route string, kv ...string) parityPost {
		return func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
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
		return func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
			s := gold(t)
			if change != nil {
				change(&s.kube.gpuPools[0].Spec)
			}
			form.Set(formVersion, s.kube.pool("pool-a").ResourceVersion)
			return s.parity(t, "/admin/pools/pool-a", "root", form)
		}
	}
	onTeam := func(path string, change func(*v1alpha1.GPUTeamSpec), form url.Values) parityPost {
		return func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
			s := teamAServer(t)
			if change != nil {
				change(&s.kube.gpuTeams[0].Spec)
			}
			return s.parity(t, "/admin/teams/team-a/"+path, "root", form)
		}
	}
	firstSave := func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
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
			Gap:    "Without `spec.requester`, which must be the name of who writes it, the portal shows \"(created with oc)\" and offers no decision on its Lifetime request.",
			posts: []parityPost{
				func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
					s := newTestServer(t)
					form := assignForm("team-b", "pool-a", "20Gi", "8h", "new")
					form.Set(fieldLifetime, confirmYes)
					return s.parity(t, routeAssign, "alice", form)
				},
				func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
					return wholeCardServer(t).parity(t, routeAssign, "alice", cardsForm("team-b", "pool-a", "2", "8h"))
				},
			}}},
		routeRelease: {{Action: "Release a reservation", Object: "GPUReservation", Delete: true,
			posts: []parityPost{onReservation(routeRelease, "alice", releaseForm)}}},
		routeAdminDelete: {{Action: "Delete a reservation", Object: "GPUReservation", Delete: true,
			posts: []parityPost{onReservation(routeAdminDelete, "root", releaseForm)}}},
		routeAdminReclaim: {{Action: "Reclaim now", Object: "GPUReservation", Delete: true, Fields: []string{"metadata.annotations[" + v1alpha1.AnnotationReclaim + "]"},
			Gap: "Not possible from Git: the annotation counts for 10 minutes only and the deletion must follow it. With `oc`, a cluster administrator only (see \"Reclaim a reservation now\").",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
				s := newAdminServer(t)
				now := s.clk.Now()
				s.kube.put(reservedAssignment("team-b", "one", now.Add(-time.Hour), now.Add(time.Hour)))
				rec, before, after := s.parity(t, parityPath(routeAdminReclaim), "root",
					url.Values{fieldUID: {string(s.kube.get("team-b", "one").UID)}, formReason: {"needed elsewhere"}, fieldConfirm: {confirmYes}})
				var made []patchCall // the reservation is gone: its patch tells the annotation
				for _, body := range s.kube.patches {
					made = append(made, patchCall{name: "one", body: body})
				}
				return rec, before, after.patched(t, "GPUReservation", made)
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
			{Action: "The first save of a team", Object: "GPUTeam", Create: true, Fields: []string{"spec.team", "spec.enabled"}, Gap: gapClusterAdmin + " The object has the team's name.",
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
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
				s, p := newLabelServer(t)
				rec, before, after := s.parity(t, "/admin/namespaces/team-b", "root", labelForm("1", formTeam, "team-z", formLevel, "gold"))
				return rec, before, after.patched(t, "Namespace", p.made())
			}}}},
		routeAdminNode: {{Action: "Take a node out of OpenGPUaaS, or bring it back", Object: "Node", Fields: []string{"metadata.labels[" + v1alpha1.LabelManaged + "]"},
			Gap: "A ServiceAccount is refused, so a Git tool that applies with one cannot do it until a cluster administrator lists that account in the policy `managed-label-protection`; the operator has no setting for that.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
				s, f := newNodeServer(t)
				rec, before, after := s.parity(t, "/admin/nodes/node-a/managed", "root", nodeForm("false", "true"))
				return rec, before, after.patched(t, "Node", f.made())
			}}}},
		routeAdminSettingsMIG: {{Action: "Switch the MIG mode", Object: "OpenGPUaaS", Fields: []string{"spec.mig.mode", "spec.mig.technologyPreviewAcknowledged"},
			Gap: "Only where the operator installs the application. An install with Kustomize has no such object: there the mode is a value of the overlay, and the portal cannot switch it.",
			posts: []parityPost{func(t *testing.T) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
				s, f, _ := newMIGServer(t)
				rec, before, after := s.parity(t, routeAdminSettingsMIG, "root", migForm("Dynamic", "Static", "7", true))
				f.mu.Lock()
				defer f.mu.Unlock()
				return rec, before, after.patched(t, "OpenGPUaaS", f.patches)
			}}}},
		routeSignOut: {{Action: "Sign out", Gap: "Ends the browser's session in the portal. It changes no object, so there is nothing to do in its place."}},
	}
}

// onlyWithoutThePortal are the fields of the specs that no action of the portal
// writes, each with its reason.
var onlyWithoutThePortal = map[string]string{
	"GPUPool spec.deviceClassName": "set when the pool is created, by the controller or a cluster administrator, and never changed",
}

// parityPath is route for the reservation team-b/one.
func parityPath(route string) string {
	return strings.NewReplacer("{namespace}", "team-b", "{name}", "one").Replace(route)
}

// parity posts form to path as user and returns the answer with the objects of
// the fake API before and after it.
func (s testServer) parity(t *testing.T, path, user string, form url.Values) (*httptest.ResponseRecorder, parityObjects, parityObjects) {
	t.Helper()
	before := s.parityObjects(t)
	var rec *httptest.ResponseRecorder
	if user == "root" {
		rec = s.adminPost(t, path, user, form, true)
	} else {
		rec = s.postForm(t, path, user, form, true)
	}
	return rec, before, s.parityObjects(t)
}

func (s testServer) parityObjects(t *testing.T) parityObjects {
	t.Helper()
	out := parityObjects{}
	add := func(key string, obj any) {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			t.Fatal(err)
		}
		out[key] = u
	}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	for key, ga := range s.kube.assignments {
		add("GPUReservation/"+key, ga)
	}
	for i := range s.kube.gpuPools {
		add("GPUPool/"+s.kube.gpuPools[i].Name, &s.kube.gpuPools[i])
	}
	for i := range s.kube.gpuTeams {
		add("GPUTeam/"+s.kube.gpuTeams[i].Name, &s.kube.gpuTeams[i])
	}
	return out
}

// patched is o with the patches made of a kind the fake API does not hold:
// what a patch sets is what it changes.
func (o parityObjects) patched(t *testing.T, kind string, calls []patchCall) parityObjects {
	t.Helper()
	for _, c := range calls {
		var body any
		if err := json.Unmarshal([]byte(c.body), &body); err != nil {
			t.Fatal(err)
		}
		o["patch "+kind+"/"+c.name] = body
	}
	return o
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

// parityWrites are what changed from before to after, each as "Kind field",
// "Kind created" or "Kind deleted".
func parityWrites(before, after parityObjects) []string {
	seen := map[string]bool{}
	for key := range maps.Keys(mergeKeys(before, after)) {
		was, had := before[key]
		is, has := after[key]
		kind, _, _ := strings.Cut(strings.TrimPrefix(key, "patch "), "/")
		switch {
		case !has:
			seen[kind+" deleted"] = true
			continue
		case !had && !strings.HasPrefix(key, "patch "):
			seen[kind+" created"] = true
		}
		old, now := map[string][]string{}, map[string][]string{}
		parityLeaves("", was, old)
		parityLeaves("", is, now)
		for path := range mergeKeys(old, now) {
			if !slices.Equal(old[path], now[path]) {
				seen[kind+" "+path] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func mergeKeys[V any](a, b map[string]V) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// within tells that path is field or lies in it.
func within(path, field string) bool {
	rest, ok := strings.CutPrefix(path, field)
	return ok && (rest == "" || rest[0] == '.' || rest[0] == '[')
}

// check compares what the entry's posts wrote with what it names.
func (e parityEntry) check(t *testing.T) {
	t.Helper()
	if e.Object == "" {
		if e.Gap == "" || len(e.posts) > 0 {
			t.Errorf("%q names no object: it needs the reason, and no form", e.Action)
		}
		return
	}
	wrote := map[string]bool{}
	for i, post := range e.posts {
		rec, before, after := post(t)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%q, form %d: %d, want 303:\n%s", e.Action, i, rec.Code, textOf(mainContent(rec.Body.String())))
		}
		for _, w := range parityWrites(before, after) {
			wrote[w] = true
		}
	}
	named := map[string]bool{}
	for _, f := range e.Fields {
		named[f] = false
	}
	for w := range wrote {
		kind, what, _ := strings.Cut(w, " ")
		if kind != e.Object {
			t.Errorf("%q wrote a %s (%s) and names %s", e.Action, kind, what, e.Object)
			continue
		}
		switch {
		case what == "created" || what == "deleted":
			continue
		case portalAdds[what] != "":
			continue
		}
		i := slices.IndexFunc(e.Fields, func(f string) bool { return within(what, f) })
		if i < 0 {
			t.Errorf("%q wrote %s of the %s, which the entry does not name", e.Action, what, kind)
			continue
		}
		named[e.Fields[i]] = true
	}
	for f, seen := range named {
		if !seen {
			t.Errorf("%q names %s, and its forms do not change it", e.Action, f)
		}
	}
	if wrote[e.Object+" created"] != e.Create || wrote[e.Object+" deleted"] != e.Delete {
		t.Errorf("%q: created %v and deleted %v, the entry says %v and %v", e.Action, wrote[e.Object+" created"], wrote[e.Object+" deleted"], e.Create, e.Delete)
	}
}

// TestEveryWriteHasTheSameInTheAPI holds every POST route of the router to the
// rule: its entries name the object and the fields that its forms write.
func TestEveryWriteHasTheSameInTheAPI(t *testing.T) {
	t.Parallel()
	entries, writes := parityEntries(), newTestServer(t).srv.writes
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
