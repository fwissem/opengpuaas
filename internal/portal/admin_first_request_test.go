package portal

import (
	"cmp"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// adminFormPage is a page of an administrator, on a site where it shows its forms;
// written counts what the site was made to write.
type adminFormPage struct {
	name, path string
	site       func(t *testing.T) (s testServer, written func() int)
}

// kubeWrites counts the writes through the client of the portal, and those of a
// managed pool with the administrator's token.
func kubeWrites(s testServer) func() int {
	return func() int {
		n := len(s.kube.writes) + len(s.kube.deleted) + len(s.kube.patches)
		if s.srv.poolWriter != nil {
			n += len(poolWrites(s).calls)
		}
		return n
	}
}

// poolFormSite is pool-a, managed and open, with a limit, a planned price and a
// card in maintenance: every form of a pool is on its pages.
func poolFormSite(mode v1alpha1.PoolMode) func(*testing.T) (testServer, func() int) {
	return func(t *testing.T) (testServer, func() int) {
		t.Helper()
		s := scheduleSite(t, mode)
		gp := &s.kube.gpuPools[0]
		gp.Spec.TeamQuota, gp.Spec.LifetimeLimit = quantity("80Gi"), quantity("80Gi")
		plan(s, midnight(s, 2), "2", "", true)
		gp.Spec.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-1", From: metav1.NewTime(midnight(s, 3))}}
		return s, kubeWrites(s)
	}
}

// adminFormPages are the pages of an administrator with a form.
func adminFormPages() []adminFormPage {
	held := func(change func(testServer)) func(*testing.T) (testServer, func() int) {
		return func(t *testing.T) (testServer, func() int) {
			t.Helper()
			s := newWriteServer(t)
			now := s.clk.Now()
			s.kube.put(reservedAssignment("team-b", "timed", now.Add(-time.Hour), now.Add(5*time.Hour)))
			if change != nil {
				change(s)
			}
			return s, kubeWrites(s)
		}
	}
	team := func(own ...v1alpha1.TeamPool) func(*testing.T) (testServer, func() int) {
		return func(t *testing.T) (testServer, func() int) {
			t.Helper()
			s := teamAServer(t, func(sp *v1alpha1.GPUTeamSpec) { sp.Pools = own })
			return s, kubeWrites(s)
		}
	}
	room := func(s testServer) { setLifetimeLimit(s, "400Gi") }
	return []adminFormPage{
		{"slices", routeAdminPools, poolFormSite(v1alpha1.PoolModeSliced)},
		{"whole cards", routeAdminPools, poolFormSite(v1alpha1.PoolModeWholeCard)},
		{"no price yet", routeAdminPools, func(t *testing.T) (testServer, func() int) { s := newPriceServer(t); return s, kubeWrites(s) }},
		{"a managed pool", openedPool, poolFormSite(v1alpha1.PoolModeSliced)},
		{"the nodes of a pool", "/admin/pools/" + nodesPool, func(t *testing.T) (testServer, func() int) {
			s := poolDeleteSite(t)
			return s, kubeWrites(s)
		}},
		{"a new pool", routeAdminNewPool, func(t *testing.T) (testServer, func() int) { s := newPoolSite(t); return s, kubeWrites(s) }},
		{"a team", "/admin/teams/team-a", team()},
		{"a team with its own limits", "/admin/teams/team-a", team(v1alpha1.TeamPool{Pool: "pool-a", Access: v1alpha1.PoolAccessOn,
			Quota: quantity("200Gi"), LifetimeLimit: quantity("200Gi"), NamespaceCaps: []v1alpha1.NamespaceCap{{Namespace: "team-a", Memory: resource.MustParse("200Gi")}}})},
		{"teams and namespaces", routeAdminTeamsNamespaces, func(t *testing.T) (testServer, func() int) {
			s, p := newLabelServer(t)
			return s, func() int { return len(p.made()) }
		}},
		{"settings", routeAdminSettings, func(t *testing.T) (testServer, func() int) {
			s, f := noticeSettingsServer(t, true)
			return s, func() int { _, patches := f.calls(); return len(patches) }
		}},
		{"the MIG switch", routeAdminSettingsMIG + "?mode=Dynamic", func(t *testing.T) (testServer, func() int) {
			s, f, _ := newMIGServer(t)
			return s, func() int { _, patches := f.calls(); return len(patches) }
		}},
		{"a node", "/admin/nodes/node-a/managed?managed=false", func(t *testing.T) (testServer, func() int) {
			s, f := newNodeServer(t)
			return s, func() int { return len(f.made()) }
		}},
		{"reservations", routeAdmin, held(nil)},
		{"approvals", routeAdminApprovals, held(func(s testServer) { room(s); waitingLifetimeRequest(s, "team-b", "wanted") })},
		{"make Lifetime", "/admin/assignments/team-b/timed/lifetime", held(room)},
		{"delete a reservation", "/admin/assignments/team-b/timed/delete", held(nil)},
		{"reclaim a reservation", "/admin/assignments/team-b/timed/reclaim", held(nil)},
	}
}

var (
	selectTag   = regexp.MustCompile(`(?s)<select\b([^>]*)>(.*?)</select>`)
	optionTag   = regexp.MustCompile(`<option\b([^>]*)>`)
	textareaTag = regexp.MustCompile(`<textarea\b([^>]*)>`)
	buttonTag   = regexp.MustCompile(`<button\b([^>]*)>`)
)

// sentForm is a POST form of a page, by one of its buttons: what a browser sends
// when nobody touched it, and the names of all its fields.
type sentForm struct {
	action string
	sends  url.Values
	fields []string
}

func sentForms(body string) []sentForm {
	var out []sentForm
	for _, m := range formTag.FindAllStringSubmatch(mainContent(body), -1) {
		attrs, _ := tagAttrs(m[1])
		if !strings.EqualFold(attrs["method"], "post") {
			continue
		}
		f := sentForm{action: attrs["action"], sends: url.Values{}}
		add := func(tag string, sent func(a map[string]string, flags map[string]bool) (string, bool)) {
			a, flags := tagAttrs(tag)
			if name := a["name"]; name != "" && name != auth.CSRFFieldName {
				f.fields = append(f.fields, name)
				if v, ok := sent(a, flags); ok && !flags["disabled"] {
					f.sends.Add(name, v)
				}
			}
		}
		for _, in := range inputTag.FindAllStringSubmatch(m[2], -1) {
			add(in[1], func(a map[string]string, flags map[string]bool) (string, bool) {
				box := a["type"] == "checkbox" || a["type"] == "radio"
				return a["value"], !box || flags["checked"]
			})
		}
		for _, sel := range selectTag.FindAllStringSubmatch(m[2], -1) {
			add(sel[1], func(map[string]string, map[string]bool) (string, bool) {
				chosen := ""
				for i, o := range optionTag.FindAllStringSubmatch(sel[2], -1) {
					if a, flags := tagAttrs(o[1]); i == 0 || flags["selected"] {
						chosen = a["value"]
					}
				}
				return chosen, true
			})
		}
		for _, area := range textareaTag.FindAllStringSubmatch(m[2], -1) {
			add(area[1], func(map[string]string, map[string]bool) (string, bool) { return "", true })
		}
		slices.Sort(f.fields)
		f.fields = slices.Compact(f.fields)
		buttons := buttonTag.FindAllStringSubmatch(m[2], -1)
		if len(buttons) == 0 {
			buttons = [][]string{{"", ""}}
		}
		for _, b := range buttons {
			a, flags := tagAttrs(b[1])
			if a["type"] == "button" || flags["disabled"] {
				continue
			}
			by := sentForm{action: cmp.Or(a["formaction"], f.action), sends: maps.Clone(f.sends), fields: f.fields}
			if name := a["name"]; name != "" {
				by.fields = append(slices.Clone(f.fields), name)
				by.sends.Set(name, a["value"])
			}
			out = append(out, by)
		}
	}
	return out
}

// What the first request of a form does.
const (
	asks    = "asks"            // a confirmation, nothing written
	writes  = "writes at once"  // because it takes nothing away, or its page is the question
	nothing = "changes nothing" // sent as the page shows it

	unticked = "(not sent)" // of a box
)

// firstSend is a form as the page renders it, with some fields filled in, and
// what its first request does. Every one says why.
type firstSend struct {
	name, on string // on: the page; "": the first with the form
	site     func(s testServer)
	set      map[string]string
	does     string
	because  string
}

// adminForm is a form of the administrator's pages. carries are its fields that
// say which thing is changed, or what the page showed: no change by themselves.
type adminForm struct {
	carries []string
	sends   []firstSend
}

// adminForms is the written list: for each form (its route, and its action when
// one route has several) what the first request does. A form, or a field, that is
// not in it fails the test: say what it takes away before it is added.
func adminForms() map[string]adminForm {
	version := []string{formVersion, "generation"}
	ticked := func(v string) map[string]string { return map[string]string{formWholeCardOnly: v} }
	set := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	const asShown, itself = "the form as the page shows it", "the page of this form is the question itself"
	return map[string]adminForm{
		routeAdminPool: {carries: append([]string{formWholeCardOnlyShown, formStrictOrderShown}, version...), sends: []firstSend{
			{name: "untouched", does: nothing, because: asShown},
			{name: "name", set: set(formDisplayName, "Research"), does: writes, because: "a name takes nothing away"},
			{name: "switched off", set: set(formEnabled, unticked), does: asks, because: "it refuses every new reservation"},
			{name: "lower quota", set: set(formTeamQuota, "10"), does: asks, because: "it refuses what is over it"},
			{name: "higher quota", set: set(formTeamQuota, "200"), does: writes, because: "teams get more"},
			{name: "lower lifetime limit", set: set(formLifetimeLimit, "10"), does: asks, because: "it refuses what is over it"},
			{name: "higher lifetime limit", set: set(formLifetimeLimit, "200"), does: writes, because: "teams get more"},
			{name: "every team", set: set(formServiceLevel, serviceDefault), does: writes, because: "the pool is open, and more teams can use it"},
			{name: "every team, by hand to grant only", site: func(s testServer) { s.kube.gpuPools[0].Spec.Default = new(true) }, set: set(formServiceLevel, serviceGrant), does: asks, because: "teams lose access"},
			{name: "whole cards", set: set(formMode, "WholeCard"), does: asks, because: "requests that wait for a slice fail"},
			{name: "slices", on: "whole cards", set: set(formMode, "Sliced"), does: asks, because: "requests that wait for whole cards fail"},
			{name: "a card for whole-card use", set: ticked("GPU-0"), does: asks, because: "smaller requests have one card less"},
			{name: "strict order", on: "whole cards", set: set(formStrictOrder, "on"), does: asks, because: "requests that fit wait"},
			{name: "opened", on: "no price yet", site: func(s testServer) { s.kube.gpuPools[0].Spec.Enabled = new(false) }, set: set(formEnabled, "on"), does: asks, because: "it opens a managed pool"},
			{name: "the button Close", on: "a managed pool", does: asks, because: "it refuses every new reservation"},
		}},
		routeAdminPool + " " + priceAdd: {carries: append([]string{formPriceAction, formPriceProposed}, version...), sends: []firstSend{
			{name: "a later price", set: set(formCostPerGBHour, "2"), does: writes, because: "a price takes no GPU away, and the form says what it is and when it starts"},
			{name: "another day", set: set(formCostPerGBHour, "2", formPriceFrom, "2026-01-20"), does: writes, because: "the same"},
			{name: "a price where levels pay their own", site: func(s testServer) {
				s.kube.gpuPools[0].Status.AppliedPricing[0].LevelFactors = []v1alpha1.LevelFactor{{Level: "gold", Factor: "0.5"}}
			}, set: set(formCostPerGBHour, "2"), does: asks, because: "it ends the price of a service level, and that level can pay more"},
			{name: "by the card", on: "whole cards", set: set(formCostPerCardHour, "5"), does: writes, because: "no slice runs; with one it is refused (TestNoWayToUnbilledSlices)"},
			{name: "the first price, from now", on: "no price yet", set: set(formCostPerGBHour, "2", formPriceStart, priceStartNow), does: writes, because: "decision 125: the form says beside it that the pool can open"},
		}},
		routeAdminPool + " " + priceRemove: {carries: append([]string{formPriceAction, formRemovePriceFrom}, version...), sends: []firstSend{
			{name: "Remove", does: asks, because: "it can close the pool, and changes what an hour costs"},
		}},
		routeAdminPool + " " + actionSetMaintenance: {carries: append([]string{formPriceAction}, version...), sends: []firstSend{
			{name: "Put in maintenance", does: asks, because: "the card refuses what runs past the date"},
			{name: "a card that has a date", set: set(formMaintenanceTarget, "card:GPU-1", formMaintenanceFrom, "2026-01-21T10:00"), does: asks, because: "it can take reservations again until the new date"},
			{name: "another card and day", set: set(formMaintenanceTarget, "card:GPU-1", formMaintenanceFrom, "2026-01-20T10:00"), does: asks, because: "the same"},
		}},
		routeAdminPool + " " + actionClearMaintenance: {carries: append([]string{formPriceAction, formMaintenanceCard}, version...), sends: []firstSend{
			{name: "Clear", does: asks, because: "the card takes reservations again"},
		}},
		routeAdminPoolNodes: {sends: []firstSend{
			{name: "untouched", on: "a managed pool", does: nothing, because: asShown},
			{name: "another node", on: "the nodes of a pool", set: set("node", "node-b"), does: asks, because: "what is on the node before leaves the pool"},
			{name: "every node", on: "the nodes of a pool", set: set("nodes", "all"), does: asks, because: "nodes join the pool"},
		}},
		routeAdminPoolDelete: {sends: []firstSend{{name: "Delete", does: asks, because: "it deletes the pool"}}},
		routeAdminNewPool: {sends: []firstSend{
			{name: "Create", set: set("name", newPoolNamed, "model", newPoolCard, "nodes", "chosen", "node", "node-a"), does: asks, because: "it takes cards into a pool"},
		}},
		routeAdminTeamEnabled: {carries: version, sends: []firstSend{
			{name: "untouched", does: nothing, because: asShown},
			{name: "switched off", set: set(formEnabled, unticked), does: asks, because: "the team takes no new reservation"},
		}},
		routeAdminTeamPoolsOff: {carries: version, sends: []firstSend{{name: "every pool off", does: asks, because: "the team takes no new reservation"}}},
		routeAdminTeamPoolsOn: {carries: version, sends: []firstSend{
			{name: "untouched", does: nothing, because: "no pool is off"},
			{name: "back on", site: func(s testServer) {
				s.kube.gpuTeams[0].Spec.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", Access: v1alpha1.PoolAccessOff}}
			}, does: writes, because: "it gives access; decision 125 says why an opening by a team page is not asked"},
		}},
		routeAdminTeamPool: {carries: append([]string{formPoolDefault}, version...), sends: []firstSend{
			{name: "untouched", does: nothing, because: asShown},
			{name: "access off", set: set(formAccess, unticked), does: asks, because: "the team takes no new reservation in the pool"},
			{name: "a lower quota", on: "a team with its own limits", set: set(formQuota, "10"), does: asks, because: "it refuses what is over it"},
			{name: "a lower lifetime limit", on: "a team with its own limits", set: set(formLifetimeLimit, "10"), does: asks, because: "it refuses what is over it"},
			{name: "a lower cap of a namespace", on: "a team with its own limits", set: set(formCapPrefix+"team-a", "10"), does: asks, because: "it refuses what is over it"},
			{name: "a higher quota", on: "a team with its own limits", set: set(formQuota, "300"), does: writes, because: "the team gets more"},
		}},
		routeAdminTeamPoolReset: {carries: append([]string{formPoolDefault, formAccess, formQuota, formLifetimeLimit, formCapPrefix + "team-a"}, version...), sends: []firstSend{
			{name: "use the pool defaults", on: "a team with its own limits", does: asks, because: "the pool gives less than the team has"},
		}},
		routeAdminNamespace: {carries: version, sends: []firstSend{
			{name: "untouched", does: nothing, because: asShown},
			{name: "another team", set: set(formTeam, "team-b"), does: writes, because: "nothing runs in it, and the page names both teams"},
			{name: "another team, a reservation runs", site: func(s testServer) {
				s.kube.put(reservedAssignment("team-a", "held", s.clk.Now().Add(-time.Hour), s.clk.Now().Add(time.Hour)))
			}, set: set(formTeam, "team-b"), does: asks, because: "the reservation can lose the access of its team"},
			{name: "a higher level", set: set(formLevel, "gold"), does: writes, because: "it can use more"},
		}},
		routeNoticePreview: {carries: version, sends: []firstSend{
			{name: "untouched", does: nothing, because: asShown},
			{name: "one event only", set: set("events", "expiry_soon"), does: asks, because: "users lose a notice"},
		}},
		routeAdminSettingsMIG: {carries: append([]string{"from", "mode"}, version...), sends: []firstSend{
			{name: "the switch", set: set("acknowledge", "yes"), does: writes, because: itself + ", with a box to tick"},
		}},
		routeAdminNode: {carries: []string{fieldConfirm, "from", "stack", fieldUID, "managed"}, sends: []firstSend{
			{name: "out of OpenGPUaaS", does: writes, because: itself},
		}},
		routeAdminRenew: {carries: []string{fieldUID, fieldGeneration}, sends: []firstSend{
			{name: "longer", set: set(fieldDuration, "2 days"), does: writes, because: "the reservation gets more time"},
			{name: "shorter", set: set(fieldDuration, "2h"), does: asks, because: "the reservation ends earlier"},
		}},
		routeAdminApprove:  {carries: append([]string{fieldUID}, version...), sends: []firstSend{{name: "Approve", does: writes, because: "it gives what was asked for"}}},
		routeAdminRefuse:   {carries: append([]string{fieldUID}, version...), sends: []firstSend{{name: "Refuse", set: set(formReason, "no capacity"), does: writes, because: "the form holds the reason beside its button"}}},
		routeAdminLifetime: {carries: append([]string{fieldUID}, version...), sends: []firstSend{{name: "Make Lifetime", does: writes, because: itself}}},
		routeAdminDelete:   {carries: append([]string{fieldUID, fieldConfirm, "pods"}, version...), sends: []firstSend{{name: "Delete", does: writes, because: itself}}},
		routeAdminReclaim:  {carries: append([]string{fieldUID, fieldConfirm, "pods"}, version...), sends: []firstSend{{name: "Reclaim", set: set(formReason, "needed elsewhere"), does: writes, because: itself}}},
	}
}

// adminRoutesElsewhere are the POST routes of an administrator whose form is on
// no page of adminFormPages.
var adminRoutesElsewhere = map[string]string{
	routeNoticeApply: "its form is the confirmation that the form of the notifications leads to",
}

// TestFirstRequestOfEveryAdminForm sends every form of the administrator's pages
// as a browser does, without a confirmation that nobody saw, and holds the answer
// to the written list: what takes something away asks first, and what writes at
// once says why it may. A new form or field without a line there fails.
func TestFirstRequestOfEveryAdminForm(t *testing.T) {
	t.Parallel()
	list, routes := adminForms(), newPoolSite(t).srv.writes
	keyOf := func(f sentForm) string {
		_, route, _, ok := lookupRoute(routes, http.MethodPost+" ", f.action)
		if !ok {
			t.Fatalf("a form posts to %s, which is no route", f.action)
		}
		return strings.TrimSpace(strings.TrimPrefix(route, http.MethodPost+" ") + " " + f.sends.Get(formPriceAction))
	}
	formsOf := func(t *testing.T, s testServer, p adminFormPage) []sentForm {
		t.Helper()
		rec := s.do(http.MethodGet, p.path, "root")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", p.name, rec.Code)
		}
		return sentForms(rec.Body.String())
	}
	first := map[string]adminFormPage{} // by key, and by page and key
	for _, p := range adminFormPages() {
		s, _ := p.site(t)
		for _, f := range formsOf(t, s, p) {
			key := keyOf(f)
			form, listed := list[key]
			if !listed {
				t.Errorf("%s: the form %q (%s) is not in the list: say what its first request does", p.name, key, f.action)
				continue
			}
			known := slices.Clone(form.carries)
			for _, send := range form.sends {
				known = slices.AppendSeq(known, maps.Keys(send.set))
			}
			for _, field := range f.fields {
				if !slices.Contains(known, field) {
					t.Errorf("%s: the field %q of the form %q is not in the list: say what its first request does", p.name, field, key)
				}
			}
			for _, k := range []string{key, p.name + "/" + key} {
				if _, ok := first[k]; !ok {
					first[k] = p
				}
			}
		}
	}
	for key := range routes {
		_, route, _ := strings.Cut(key, " ")
		_, listed := list[route]
		if because := adminRoutesElsewhere[route]; isAdminPath(route) && !listed == (because == "") {
			t.Errorf("%s: on a page %v, and elsewhere because %q", route, listed, because)
		}
	}
	for key, form := range list {
		if len(form.sends) == 0 {
			t.Errorf("the form %q says nothing of its first request", key)
		}
		for _, send := range form.sends {
			t.Run(key+", "+send.name, func(t *testing.T) {
				t.Parallel()
				k := key
				if send.on != "" {
					k = send.on + "/" + key
				}
				p, ok := first[k]
				if !ok || send.because == "" {
					t.Fatalf("no page %q has the form, or no reason is given (%q)", send.on, send.because)
				}
				s, written := p.site(t)
				if send.site != nil {
					send.site(s)
				}
				forms := formsOf(t, s, p)
				i := slices.IndexFunc(forms, func(f sentForm) bool { return keyOf(f) == key })
				if i < 0 {
					t.Fatalf("%s lost the form", p.name)
				}
				f := forms[i]
				for field, v := range send.set {
					if !slices.Contains(f.fields, field) {
						t.Fatalf("the form has no field %q", field)
					}
					f.sends.Del(field)
					if v != unticked {
						f.sends.Set(field, v)
					}
				}
				rec := s.adminPost(t, f.action, "root", f.sends, true)
				body := mainContent(rec.Body.String())
				got := strconv.Itoa(rec.Code)
				switch asked := hiddenFields(body).Get(fieldConfirm) == confirmYes || strings.Contains(body, `name="`+formConfirmMove+`"`); {
				case rec.Code == http.StatusOK && asked && written() == 0:
					got = asks
				case rec.Code == http.StatusSeeOther && written() == 0:
					got = nothing
				case rec.Code == http.StatusSeeOther:
					got = writes
				}
				if got != send.does {
					t.Errorf("%s, want %s, because %s\nsent %v\n%.900s", got, send.does, send.because, f.sends, textOf(body))
				}
			})
		}
	}
}
