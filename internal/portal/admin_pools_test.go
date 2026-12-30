package portal

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// poolSave is the form of the Pools page for pool-a at resourceVersion rv,
// the way a browser sends it: a checkbox that is off is absent. It carries
// the confirmation a reducing change asks for (the rule of 5 Dec 2026), as
// the confirmation page's form does; a test of the unconfirmed step removes
// it (confirm_rule_test.go).
func poolSave(rv string, kv ...string) url.Values {
	v := url.Values{"resourceVersion": {rv}, fieldConfirm: {confirmYes}}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

// unconfirmed is form without the confirmation.
func unconfirmed(form url.Values) url.Values {
	form.Del(fieldConfirm)
	return form
}

func TestAdminPoolsPageShowsTheEditForms(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.DisplayName = "A100 big"
	s.kube.gpuPools[0].Spec.Default = new(false)
	q := resource.MustParse("160Gi")
	s.kube.gpuPools[0].Spec.TeamQuota = &q
	s.kube.gpuPools = s.kube.gpuPools[:1] // pool-b has no GPUPool object yet
	rec := s.do("GET", "/admin/pools", "root")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/pools: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"New pools are default", `href="/admin/settings"`, "160 GB", "Editing becomes available when the controller creates the GPUPool object.",
		"Card models without a pool", "Trail of pool",
		"Team restrictions still apply.", "A grant bypasses the pool’s minimum level.",
		"Switching off refuses new reservations and renewals. Running reservations continue.",
		"Limited only by pool capacity.", "Pool open, nothing fits.", "Maximum 1,048,576",

		"A reservation ending exactly then holds the card through its expiry grace period.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
	f := formTo(t, body, "/admin/pools/pool-a")
	if f.Fields.Get("displayName") != "A100 big" || f.Fields.Get("teamQuota") != "160" || f.Fields.Get("resourceVersion") != "7" ||
		f.Fields.Get("enabled") == "" || f.Fields.Get("default") != "" || f.Fields.Get("csrf_token") == "" {
		t.Errorf("the form of pool-a sends %v", f.Fields)
	}
	// The default switch is the service level select (step 7k6): a pool that
	// is not default and has no level is opened by grants only.
	if !f.Boxes["enabled"] || f.Boxes["default"] || !strings.Contains(f.HTML, `<option value="pool:grant" selected>`) {
		t.Errorf("the form has no switch for enabled and no service level select at grant only: %v\n%s", f.Boxes, f.HTML)
	}
	for _, other := range pageForms(body) {
		if other.Action != "/admin/pools/pool-a" {
			t.Errorf("the page posts to %s: only the pools that have an object can be saved", other.Action)
		}
	}
	// No field for what the portal does not write (the mode it writes since
	// step 7e: TestAdminPoolsMode).
	for _, bad := range []string{"productionQuota", "priceWeight", "fullCardOnly"} {
		if strings.Contains(body, bad) {
			t.Errorf("the pools page offers %q", bad)
		}
	}
}

func TestAdminPoolsPageNamesTheNewPoolsSetting(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	if body := s.do("GET", "/admin/pools", "root").Body.String(); !strings.Contains(body, "New pools are default.") {
		t.Error("without the setting, new pools are default")
	}
	s.kube.params.Data[teams.ParamNewPoolsDefault] = "false"
	if body := s.do("GET", "/admin/pools", "root").Body.String(); !strings.Contains(body, "New pools are not default.") {
		t.Error("the setting false is not shown")
	}
}

func TestAdminPoolsSaveWritesTheSpecAndTheTrail(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "displayName", " Big A100 ", "enabled", "on", "teamQuota", "160",
		"serviceLevel", "pool:grant"), true)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/admin/pools") {
		t.Fatalf("save: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	got := s.kube.pool("pool-a")
	want := resource.MustParse("160Gi")
	if got.Spec.DisplayName != "Big A100" || !got.Spec.SwitchedOn(false) || got.Spec.OpenToEveryTeam(false) || got.Spec.TeamQuota == nil || got.Spec.TeamQuota.Cmp(want) != 0 {
		t.Fatalf("spec after the save: %+v", got.Spec)
	}
	if got.Spec.DeviceClassName != "pool-a" {
		t.Errorf("the save changed the device class: %+v", got.Spec)
	}
	trail := trailOf(got)
	// The entry names the pool as the page does (decision 42).
	if len(trail) != 1 || trail[0].By != "root" || trail[0].Generation != got.Generation || !strings.HasPrefix(trail[0].What, "Pool SIM-A 80 GB: set ") || !strings.Contains(trail[0].What, "team quota") {
		t.Fatalf("trail %+v, generation %d", trail, got.Generation)
	}
	if got.Generation != 2 {
		t.Errorf("generation %d, want 2: the spec changed", got.Generation)
	}
	if len(s.kube.writes) != 1 || s.kube.writes[0] != "update GPUPool/pool-a" {
		t.Errorf("writes %v, want one update of the GPUPool and nothing created or deleted", s.kube.writes)
	}
	// One Event on the cluster-scoped pool, in the application's namespace.
	if len(s.kube.recorded) != 1 {
		t.Fatalf("events %+v", s.kube.recorded)
	}
	e := s.kube.recorded[0]
	if e.Namespace != "default" || e.InvolvedObject.Kind != "GPUPool" || e.InvolvedObject.Name != "pool-a" || e.InvolvedObject.Namespace != "" ||
		e.Reason != reasonAdminPoolSaved || e.Type != corev1.EventTypeNormal || !strings.Contains(e.Message, "root") {
		t.Errorf("event %+v", e)
	}
	if !strings.Contains(s.logs.String(), `"msg":"admin write"`) || !strings.Contains(s.logs.String(), `"resource":"gpupools"`) {
		t.Errorf("no admin write line in the log: %s", s.logs.String())
	}
	// The page shows the trail entry and no warning about the oc.
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, "team quota") || strings.Contains(body, "Settings changed after the last portal edit") {
		t.Errorf("the page after the save: %s", mainContent(body))
	}
}

func TestAdminPoolsSaveRefusesBadValues(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		field string
		value string
	}{
		{"negative quota", "teamQuota", "-1"},
		{"garbage quota", "teamQuota", "lots"},
		{"fractional gigabytes", "teamQuota", "1.5"},
		{"a unit", "teamQuota", "40Gi"},
		{"an exponent", "teamQuota", "1e3"},
		{"above one pebibyte", "teamQuota", "1048577"},
		{"far above it", "teamQuota", "99999999999999999999999"},
		{"a sign", "teamQuota", "+5"},
		{"a display name of 65 characters", "displayName", strings.Repeat("a", 65)},
		{"a control character", "displayName", "a\x00b"},
		{"a new line", "displayName", "a\nb"},
		{"a zero width space", "displayName", "a\u200bb"},
		{"a right to left override", "displayName", "a\u202eb"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", tt.field, tt.value), true)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s=%q: %d, want 422", tt.field, tt.value, rec.Code)
			}
			if len(s.kube.writes) != 0 {
				t.Errorf("a refused value was written: %v", s.kube.writes)
			}
		})
	}
}

// TestAdminPoolsMode: the form offers the mode with the count of the
// reservations that keep their devices; a save writes it and says so in the
// trail; a mode that does not exist is refused; a form without the field
// keeps the mode.
func TestAdminPoolsMode(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := s.clk.Now()
	held := reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(time.Hour))
	s.kube.put(held)
	body := s.do("GET", "/admin/pools", "root").Body.String()
	for _, want := range []string{`<select id="mode-pool-a" name="mode">`, `<option value="Sliced" selected>`, `<option value="WholeCard">`,
		"1 reservation on this pool keeps its devices; new requests follow the new mode."} {
		if !strings.Contains(body, want) {
			t.Errorf("the pools page lacks %q", want)
		}
	}
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on", "mode", "WholeCard"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save of the mode: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	got := s.kube.pool("pool-a")
	if got.Spec.Mode != v1alpha1.PoolModeWholeCard {
		t.Errorf("mode after the save %q, want WholeCard", got.Spec.Mode)
	}
	if trail := trailOf(got); len(trail) != 1 || !strings.Contains(trail[0].What, "mode WholeCard (was Sliced)") {
		t.Errorf("trail %+v", trail)
	}
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(got.ResourceVersion, "enabled", "on", "default", "on"), true)
	if rec.Code != http.StatusSeeOther || s.kube.pool("pool-a").Spec.Mode != v1alpha1.PoolModeWholeCard {
		t.Errorf("a form without the mode: %d, mode %q; want it kept", rec.Code, s.kube.pool("pool-a").Spec.Mode)
	}
	writes := len(s.kube.writes)
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "mode", "Shared"), true)
	if rec.Code != http.StatusUnprocessableEntity || len(s.kube.writes) != writes {
		t.Errorf("mode Shared: %d, writes %v; want 422 and nothing written", rec.Code, s.kube.writes)
	}
}

// TestAdminPoolSaveStrictOrder (decision 83): a whole-card pool's form has
// the strict order box, a sliced pool's none; switching it on asks for a
// confirmation that names the idle cards, then writes it with a trail row; a
// form without the marker keeps it; it is refused on a sliced pool.
func TestAdminPoolSaveStrictOrder(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	if body := s.do("GET", "/admin/pools", "root").Body.String(); strings.Contains(body, `name="strictOrder"`) {
		t.Error("a sliced pool's form shows the strict order box")
	}
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on",
		"strictOrderShown", "on", "strictOrder", "on"), true)
	if rec.Code != http.StatusUnprocessableEntity || len(s.kube.writes) != 0 ||
		!strings.Contains(rec.Body.String(), "applies to a whole-card pool only") {
		t.Errorf("strict order on a sliced pool: %d, writes %v; want 422 and nothing written", rec.Code, s.kube.writes)
	}

	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on", "mode", "WholeCard"), true); rec.Code != http.StatusSeeOther {
		t.Fatalf("save of the mode: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	body := s.do("GET", "/admin/pools", "root").Body.String()
	for _, want := range []string{`<input type="hidden" name="strictOrderShown" value="on">`,
		`<input type="checkbox" id="strictOrder-pool-a" name="strictOrder" value="on">`, "Strict first come, first served", "Smaller requests wait even when they fit.", "Repeated small requests can delay larger ones."} {
		if !strings.Contains(body, want) {
			t.Errorf("the whole-card pool's form lacks %q", want)
		}
	}
	on := poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "default", "on", "strictOrderShown", "on", "strictOrder", "on")
	unconfirmed := url.Values{}
	for k, v := range on {
		if k != fieldConfirm {
			unconfirmed[k] = v
		}
	}
	writes := len(s.kube.writes)
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", unconfirmed, true)
	if rec.Code != http.StatusOK || len(s.kube.writes) != writes || !strings.Contains(rec.Body.String(), "free cards stay idle") {
		t.Errorf("switching strict order on without confirming: %d, writes %v; want the confirmation page naming idle cards",
			rec.Code, s.kube.writes)
	}
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", on, true); rec.Code != http.StatusSeeOther {
		t.Fatalf("save of the strict order: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	got := s.kube.pool("pool-a")
	if !got.Spec.StrictOrder {
		t.Fatalf("strict order not written: %+v", got.Spec)
	}
	if trail := trailOf(got); len(trail) == 0 || !strings.Contains(trail[len(trail)-1].What, "strict first come, first served true") {
		t.Errorf("trail %+v", trail)
	}
	if !strings.Contains(s.do("GET", "/admin/pools", "root").Body.String(), `name="strictOrder" value="on" checked>`) {
		t.Error("the box is not ticked after the save")
	}
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(got.ResourceVersion, "enabled", "on", "default", "on"), true)
	if rec.Code != http.StatusSeeOther || !s.kube.pool("pool-a").Spec.StrictOrder {
		t.Errorf("a form without the marker: %d, strict %v; want it kept", rec.Code, s.kube.pool("pool-a").Spec.StrictOrder)
	}
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(got.ResourceVersion, "enabled", "on", "default", "on", "strictOrderShown", "on"), true)
	if rec.Code != http.StatusSeeOther || s.kube.pool("pool-a").Spec.StrictOrder {
		t.Errorf("the box unticked: %d, strict %v; want it off", rec.Code, s.kube.pool("pool-a").Spec.StrictOrder)
	}

	// Switched to Sliced, the pool loses its strict order (review of #234):
	// switching back to whole cards never turns it on without its confirmation.
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "default", "on",
		"strictOrderShown", "on", "strictOrder", "on"), true)
	if rec.Code != http.StatusSeeOther || !s.kube.pool("pool-a").Spec.StrictOrder {
		t.Fatalf("strict order on again: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "default", "on",
		"mode", "Sliced", "strictOrderShown", "on", "strictOrder", "on"), true)
	got = s.kube.pool("pool-a")
	if rec.Code != http.StatusSeeOther || got.Spec.Mode != v1alpha1.PoolModeSliced || got.Spec.StrictOrder {
		t.Fatalf("switched to Sliced: %d, mode %q, strict %v; want Sliced without strict order", rec.Code, got.Spec.Mode, got.Spec.StrictOrder)
	}
	if trail := trailOf(got); !strings.Contains(trail[len(trail)-1].What, "strict first come, first served false") {
		t.Errorf("trail %+v", trail)
	}
}

// reserveSave is the form of pool-a with the cards reserved for whole-card
// use ticked: the marker that says the boxes were on the page, and one
// wholeCardOnly value per ticked box.
func reserveSave(rv string, cards ...string) url.Values {
	v := poolSave(rv, "enabled", "on", "default", "on", "wholeCardOnlyShown", "1")
	v["wholeCardOnly"] = cards
	return v
}

// TestAdminPoolsCardsReservedForWholeCardUse: a Sliced pool's form has one
// checkbox per card of the inventory, ticked for the cards its GPUPool
// reserves, and one for a reserved value that names no card (so that it can
// be unticked); a WholeCard pool's form has none.
func TestAdminPoolsCardsReservedForWholeCardUse(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.WholeCardOnlyCards = []string{"GPU-1", "GPU-9"}
	body := s.do("GET", "/admin/pools", "root").Body.String()
	f := formTo(t, body, "/admin/pools/pool-a")
	for _, want := range []string{
		"Cards reserved for whole-card use", `name="wholeCardOnlyShown" value="1"`,
		`name="wholeCardOnly" value="GPU-0">`, `name="wholeCardOnly" value="GPU-1" checked>`, `name="wholeCardOnly" value="GPU-9" checked>`,
		"not found in the pool",
	} {
		if !strings.Contains(f.HTML, want) {
			t.Errorf("the form of pool-a lacks %q: %s", want, f.HTML)
		}
	}
	if f.Fields.Get("wholeCardOnlyShown") != "1" || !f.Boxes["wholeCardOnly"] {
		t.Errorf("the form sends %v with boxes %v", f.Fields, f.Boxes)
	}
	if b := formTo(t, body, "/admin/pools/pool-b"); !strings.Contains(b.HTML, `name="wholeCardOnly" value="GPU-0">`) {
		t.Errorf("the form of pool-b has no box for its card: %s", b.HTML)
	}
	s.kube.gpuPools[0].Spec.WholeCardOnlyCards = nil
	s.kube.gpuPools[0].Spec.Mode = v1alpha1.PoolModeWholeCard
	f = formTo(t, s.do("GET", "/admin/pools", "root").Body.String(), "/admin/pools/pool-a")
	if strings.Contains(f.HTML, "wholeCardOnly") || !strings.Contains(f.HTML, "A whole-card pool hands out whole cards only") {
		t.Errorf("the form of a whole-card pool: %s", f.HTML)
	}
}

// TestAdminPoolsSaveReservesCards: a save writes the ticked cards, says so in
// the trail and the event, and a form without the marker keeps the list.
func TestAdminPoolsSaveReservesCards(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", reserveSave("7", "GPU-1", "GPU-0", "GPU-1"), true)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	got := s.kube.pool("pool-a")
	if !slices.Equal(got.Spec.WholeCardOnlyCards, []string{"GPU-0", "GPU-1"}) {
		t.Fatalf("cards after the save %q, want GPU-0 and GPU-1, once each", got.Spec.WholeCardOnlyCards)
	}
	if trail := trailOf(got); len(trail) != 1 || trail[0].By != "root" || !strings.Contains(trail[0].What, "cards reserved for whole-card use: +GPU-0 +GPU-1") {
		t.Errorf("trail %+v", trail)
	}
	if len(s.kube.writes) != 1 || len(s.kube.recorded) != 1 || !strings.Contains(s.kube.recorded[0].Message, "cards reserved for whole-card use") {
		t.Errorf("writes %v, events %+v", s.kube.writes, s.kube.recorded)
	}

	// No marker: the form was drawn without the boxes, the list stays.
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(got.ResourceVersion, "enabled", "on", "default", "on", "teamQuota", "5"), true)
	if rec.Code != http.StatusSeeOther || !slices.Equal(s.kube.pool("pool-a").Spec.WholeCardOnlyCards, []string{"GPU-0", "GPU-1"}) {
		t.Errorf("a form without the boxes: %d, cards %q; want the list kept", rec.Code, s.kube.pool("pool-a").Spec.WholeCardOnlyCards)
	}

	// The marker and no box ticked: nothing is reserved any more.
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", reserveSave(s.kube.pool("pool-a").ResourceVersion), true)
	got = s.kube.pool("pool-a")
	if rec.Code != http.StatusSeeOther || len(got.Spec.WholeCardOnlyCards) != 0 {
		t.Errorf("every box unticked: %d, cards %q; want none", rec.Code, got.Spec.WholeCardOnlyCards)
	}
	if trail := trailOf(got); !strings.Contains(trail[len(trail)-1].What, "cards reserved for whole-card use: −GPU-0 −GPU-1") {
		t.Errorf("trail %+v", trail)
	}
}

// TestCardsChange: the trail names the values added and removed, at most 120
// characters of them, cut with an ellipsis.
func TestCardsChange(t *testing.T) {
	t.Parallel()
	long := make([]string, 30)
	for i := range long {
		long[i] = fmt.Sprintf("GPU-%016d", i)
	}
	for _, tt := range []struct {
		name     string
		old, now []string
		want     string
	}{
		{"added", nil, []string{"B", "A"}, "+A +B"},
		{"removed", []string{"B", "A"}, nil, "−A −B"},
		{"both", []string{"A", "B"}, []string{"B", "C"}, "+C −A"},
	} {
		if got := cardsChange(tt.old, tt.now); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
	got := cardsChange(nil, long)
	if r := []rune(got); len(r) != 120 || r[119] != '…' {
		t.Errorf("%d characters %q, want 120 ending with an ellipsis", len(r), got)
	}
}

// TestWholeCardOnlyLimitsPinnedToTheCRD: the page's limits are those of the
// CRD markers of wholeCardOnlyCards.
func TestWholeCardOnlyLimitsPinnedToTheCRD(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_gpupools.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	f, ok := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["wholeCardOnlyCards"]
	if !ok || f.MaxItems == nil || f.Items == nil || f.Items.Schema == nil || f.Items.Schema.MaxLength == nil {
		t.Fatalf("the CRD has no bounded wholeCardOnlyCards: %+v", f)
	}
	if *f.MaxItems != maxReservedCards || *f.Items.Schema.MaxLength != maxCardValueChars || f.Items.Schema.Pattern != cardValuePattern.String() {
		t.Errorf("CRD: maxItems %d, maxLength %d, pattern %q; page: %d, %d, %q",
			*f.MaxItems, *f.Items.Schema.MaxLength, f.Items.Schema.Pattern, maxReservedCards, maxCardValueChars, cardValuePattern.String())
	}
}

// TestReserveBoxesDisableWhatCannotBeSaved: a card whose value the form
// cannot send (a comma, over 64 characters, an invisible formatting
// character) is offered disabled with the reason, never ticked.
func TestReserveBoxesDisableWhatCannotBeSaved(t *testing.T) {
	t.Parallel()
	cards := []CardView{
		{Number: 1, Attribute: "GPU-1"}, {Number: 2, Attribute: "GPU,2"}, {Number: 3, Attribute: strings.Repeat("g", 65)},
		{Number: 4, Attribute: "GPU" + string(rune(0x202e)) + "4"}, {Number: 5},
	}
	boxes := reserveBoxes(cards, nil, false)
	if len(boxes) != 4 {
		t.Fatalf("%d boxes, want 4 (a card with no attribute has none): %+v", len(boxes), boxes)
	}
	if boxes[0].Reason != "" || boxes[0].Checked {
		t.Errorf("a plain card: %+v", boxes[0])
	}
	for _, b := range boxes[1:3] {
		if !strings.Contains(b.Reason, "cannot be reserved from the page (value has a comma or is too long)") {
			t.Errorf("box %+v, want the reason", b)
		}
	}
	if !strings.Contains(boxes[3].Reason, "cannot be reserved from the page (value holds a control or invisible") {
		t.Errorf("box %+v, want the reason", boxes[3])
	}
}

// TestAdminPoolsCardsFieldsetWithAProblem: when the pool's inventory failed
// (no card is known) the fieldset says why, keeps the listed values ticked
// and read-only, sends no marker, and a save keeps the list.
func TestAdminPoolsCardsFieldsetWithAProblem(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.WholeCardOnlyCards = []string{"GPU-1"}
	delete(s.invr.classes, "pool-a")
	f := formTo(t, s.do("GET", "/admin/pools", "root").Body.String(), "/admin/pools/pool-a")
	for _, want := range []string{"The device class does not exist.", `name="wholeCardOnly" value="GPU-1" checked disabled>`, "the list is kept as it is"} {
		if !strings.Contains(f.HTML, want) {
			t.Errorf("the form lacks %q: %s", want, f.HTML)
		}
	}
	if strings.Contains(f.HTML, "wholeCardOnlyShown") || strings.Contains(f.HTML, "carries the card attribute") || strings.Contains(f.HTML, "not found in the pool") {
		t.Errorf("the form of a pool with a problem: %s", f.HTML)
	}
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on", "teamQuota", "5"), true)
	if rec.Code != http.StatusSeeOther || !slices.Equal(s.kube.pool("pool-a").Spec.WholeCardOnlyCards, []string{"GPU-1"}) {
		t.Errorf("a save: %d, cards %q; want the list kept", rec.Code, s.kube.pool("pool-a").Spec.WholeCardOnlyCards)
	}
}

// TestAdminPoolsSaveSameCardsWritesNothing: ticking the cards the list holds,
// in any order, is no change.
func TestAdminPoolsSaveSameCardsWritesNothing(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.WholeCardOnlyCards = []string{"GPU-1", "GPU-0"}
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", reserveSave("7", "GPU-0", "GPU-1"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 0 || len(s.kube.recorded) != 0 {
		t.Errorf("the same cards: %d, writes %v, events %d", rec.Code, s.kube.writes, len(s.kube.recorded))
	}
}

// TestAdminPoolsSaveRefusesBadCards: a value the CRD would refuse is a 422
// of the page, nothing is written, and cards cannot be reserved in a pool
// that is, or becomes, a whole-card pool.
func TestAdminPoolsSaveRefusesBadCards(t *testing.T) {
	t.Parallel()
	many := make([]string, 65)
	for i := range many {
		many[i] = fmt.Sprintf("GPU-%d", i)
	}
	for _, tt := range []struct {
		name  string
		form  url.Values
		cards []string // already in the spec
		want  string
	}{
		{"a comma", reserveSave("7", "GPU-0,GPU-1"), nil, "card"},
		{"an empty value", reserveSave("7", ""), nil, "card"},
		{"65 characters", reserveSave("7", strings.Repeat("g", 65)), nil, "card"},
		{"a control character", reserveSave("7", "GPU\n0"), nil, "card"},
		{"a bad UTF-8 value", reserveSave("7", "GPU-\xff"), nil, "card"},
		{"a right to left override", reserveSave("7", "GPU"+string(rune(0x202e))+"0"), nil, "card"},
		{"a C1 control character", reserveSave("7", "GPU\u008500"), nil, "card"},
		{"a line separator", reserveSave("7", "GPU"+string(rune(0x2028))+"0"), nil, "card"},
		{"65 cards", reserveSave("7", many...), nil, "at most 64"},
		{"a card in a pool made WholeCard", func() url.Values {
			v := reserveSave("7", "GPU-0")
			v.Set("mode", "WholeCard")
			return v
		}(), nil, "Sliced pool only"},
		{"cards kept in a pool made WholeCard", func() url.Values {
			v := poolSave("7", "enabled", "on", "default", "on", "mode", "WholeCard")
			return v
		}(), []string{"GPU-1"}, "Sliced pool only"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			s.kube.gpuPools[0].Spec.WholeCardOnlyCards = tt.cards
			rec := s.adminPost(t, "/admin/pools/pool-a", "root", tt.form, true)
			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), tt.want) {
				t.Errorf("%d %s, want 422 saying %q", rec.Code, mainContent(rec.Body.String()), tt.want)
			}
			if len(s.kube.writes) != 0 {
				t.Errorf("a refused value was written: %v", s.kube.writes)
			}
		})
	}
	// A pool made WholeCard with its boxes cleared in the same save is fine.
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.WholeCardOnlyCards = []string{"GPU-1"}
	v := reserveSave("7")
	v.Set("mode", "WholeCard")
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", v, true); rec.Code != http.StatusSeeOther {
		t.Fatalf("WholeCard with the boxes cleared: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	if got := s.kube.pool("pool-a"); got.Spec.Mode != v1alpha1.PoolModeWholeCard || len(got.Spec.WholeCardOnlyCards) != 0 {
		t.Errorf("after it: %+v", got.Spec)
	}
	// 64 cards of 64 characters are the bound.
	long := make([]string, 64)
	for i := range long {
		long[i] = fmt.Sprintf("%064d", i)
	}
	s = newWriteServer(t)
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", reserveSave("7", long...), true); rec.Code != http.StatusSeeOther {
		t.Errorf("64 values of 64 characters: %d %s", rec.Code, mainContent(rec.Body.String()))
	}
	if got := s.kube.pool("pool-a").Spec.WholeCardOnlyCards; len(got) != 64 {
		t.Errorf("%d cards stored, want 64", len(got))
	}
}

func TestAdminPoolsSaveAcceptsTheEdges(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for _, v := range []string{"1048576", "0", "40"} {
		rv := s.kube.pool("pool-a").ResourceVersion
		if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(rv, "enabled", "on", "teamQuota", v), true); rec.Code != http.StatusSeeOther {
			t.Errorf("teamQuota=%q: %d, want 303", v, rec.Code)
		}
	}
	// Whole gigabytes are written as Gi.
	if q := s.kube.pool("pool-a").Spec.TeamQuota; q == nil || q.String() != "40Gi" {
		t.Errorf("40 stored as %v, want 40Gi", q)
	}
	// Zero is a limit: the pool is open and nothing fits.
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "teamQuota", "0"), true)
	if q := s.kube.pool("pool-a").Spec.TeamQuota; q == nil || !q.IsZero() {
		t.Errorf("teamQuota 0 stored as %v", q)
	}
	// Empty is no limit.
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "teamQuota", ""), true)
	if q := s.kube.pool("pool-a").Spec.TeamQuota; q != nil {
		t.Errorf("an empty quota left %v: empty means no limit", q)
	}
	name := strings.Repeat("é", 64)
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, "enabled", "on", "displayName", name), true); rec.Code != http.StatusSeeOther {
		t.Errorf("a display name of 64 characters: %d", rec.Code)
	}
}

func TestAdminPoolsSaveRefusesAStaleResourceVersion(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("6", "enabled", "on", "teamQuota", "40"), true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Changed since you looked") {
		t.Errorf("a stale resourceVersion: %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("", "enabled", "on", "teamQuota", "40"), true); rec.Code != http.StatusConflict {
		t.Errorf("no resourceVersion: %d, want 409", rec.Code)
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
	// The API's own conflict, between the read and the write, says the same.
	s.kube.updateErr = apierrors.NewConflict(gpuPoolResource, "pool-a", fmt.Errorf("the object has been modified"))
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "40"), true); rec.Code != http.StatusConflict {
		t.Errorf("a conflict of the API: %d, want 409", rec.Code)
	}
}

// TestAdminPoolsSaveAcceptsAStatusOnlyChange: the controller writes a pool's
// status (maintenance, sizes) while the administrator reads the page or its
// confirmation; a form whose generation is the pool's is still current (only
// the status moved), one with an older generation is refused.
func TestAdminPoolsSaveAcceptsAStatusOnlyChange(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	gen := s.kube.pool("pool-a").Generation
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, `name="generation" value="`+strconv.FormatInt(gen, 10)+`"`) {
		t.Error("the pool forms do not carry the generation")
	}
	older := poolSave("6", "enabled", "on", "teamQuota", "60")
	older.Set("generation", strconv.FormatInt(gen-1, 10))
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", older, true); rec.Code != http.StatusConflict {
		t.Errorf("a spec change since the page: %d, want 409", rec.Code)
	}
	current := poolSave("6", "enabled", "on", "teamQuota", "40")
	current.Set("generation", strconv.FormatInt(gen, 10))
	if rec := s.adminPost(t, "/admin/pools/pool-a", "root", current, true); rec.Code != http.StatusSeeOther {
		t.Errorf("a status-only change since the page: %d, want the save", rec.Code)
	}
}

func TestAdminPoolsSaveRefusesAPoolThatIsNotListed(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools = append(s.kube.gpuPools, poolObject("not-listed"))
	for _, name := range []string{"not-listed", "nope", "pool-c"} {
		if rec := s.adminPost(t, "/admin/pools/"+name, "root", poolSave("7", "enabled", "on"), true); rec.Code != http.StatusNotFound {
			t.Errorf("POST /admin/pools/%s: %d, want 404", name, rec.Code)
		}
	}
	// A listed pool without an object is not created by the portal.
	s.kube.gpuPools = s.kube.gpuPools[:1]
	if rec := s.adminPost(t, "/admin/pools/pool-b", "root", poolSave("", "enabled", "on"), true); rec.Code != http.StatusNotFound {
		t.Errorf("a listed pool with no object: %d, want 404", rec.Code)
	}
	if len(s.kube.writes) != 0 {
		t.Errorf("written: %v", s.kube.writes)
	}
}

func TestAdminPoolsSaveWithoutChangeWritesNothing(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on"), true)
	if rec.Code != http.StatusSeeOther || len(s.kube.writes) != 0 || len(s.kube.recorded) != 0 {
		t.Errorf("a save of the values it shows: %d, writes %v, events %d", rec.Code, s.kube.writes, len(s.kube.recorded))
	}
}

func TestAdminPoolsCRDRefusalIs422(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.updateErr = apierrors.NewInvalid(v1alpha1.GroupVersion.WithKind("GPUPool").GroupKind(), "pool-a",
		field.ErrorList{field.Invalid(field.NewPath("spec", "teamQuota"), "x", "teamQuota must be a non-negative quantity")})
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "40"), true)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "non-negative") {
		t.Errorf("a refusal of the CRD: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminPoolsEachWriteAppendsOneTrailEntryAndKeepsTwenty(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for i := range 25 {
		rv := s.kube.pool("pool-a").ResourceVersion
		rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(rv, "enabled", "on", "teamQuota", fmt.Sprint(10+i)), true)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("save %d: %d %s", i, rec.Code, rec.Body.String())
		}
		if want := min(i+1, trailKeep); len(trailOf(s.kube.pool("pool-a"))) != want {
			t.Fatalf("after save %d: %d entries, want %d", i, len(trailOf(s.kube.pool("pool-a"))), want)
		}
	}
	got := s.kube.pool("pool-a")
	entries := trailOf(got)
	if entries[len(entries)-1].Generation != got.Generation || entries[0].Generation != got.Generation-trailKeep+1 {
		t.Errorf("generations %d..%d of an object at %d", entries[0].Generation, entries[len(entries)-1].Generation, got.Generation)
	}
}

func TestAdminPoolsShowAnEditMadeWithOc(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "40"), true)
	if strings.Contains(s.do("GET", "/admin/pools", "root").Body.String(), "Settings changed after the last portal edit") {
		t.Fatal("a pool the portal wrote last is shown as changed outside it")
	}
	// An oc edit moves the generation and leaves the trail where it was.
	s.kube.mu.Lock()
	s.kube.gpuPools[0].Generation++
	s.kube.mu.Unlock()
	body := s.do("GET", "/admin/pools", "root").Body.String()
	want := timesMarked("Settings changed after the last portal edit (" + s.clk.Now().UTC().Format(timeFormat) + "). Current settings are shown.")
	if !strings.Contains(body, want) {
		t.Errorf("the page lacks %q: %s", want, mainContent(body))
	}
}

// poolEvent is an event of the Pools or Teams page about a cluster-scoped
// object, in namespace ns.
func poolEvent(ns, kind, name, reason string, source string, at time.Time) corev1.Event {
	return corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: ns, Name: name + "." + reason},
		InvolvedObject: corev1.ObjectReference{Kind: kind, APIVersion: v1alpha1.GroupVersion.String(), Name: name},
		Reason:         reason, Message: "by root", Type: corev1.EventTypeNormal, LastTimestamp: metav1.NewTime(at), Count: 1,
		Source: corev1.EventSource{Component: source},
	}
}

// TestAdminHistoryReadsPoolAndTeamEvents: the events of a GPUPool and a
// GPUTeam live in the default namespace (the API server refuses one of a
// cluster-scoped object elsewhere), and the history lists them with the
// assignments' events, a pool by its title (F15 c); a forged one from another
// source is marked, one in another namespace is not read.
func TestAdminHistoryReadsPoolAndTeamEvents(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	now := s.clk.Now()
	s.kube.events = []corev1.Event{
		poolEvent("default", "GPUPool", "pool-a", "AdminPoolSaved", eventComponent, now),
		poolEvent("default", "GPUTeam", "team-a", "AdminTeamSaved", "someone", now.Add(time.Second)),
		poolEvent("opengpuaas", "GPUPool", "pool-b", "ElsewhereReason", eventComponent, now.Add(2*time.Second)),
		// A team named as a pool keeps its own name.
		poolEvent("default", "GPUTeam", "pool-a", "AdminTeamSaved", eventComponent, now.Add(3*time.Second)),
	}
	body := s.do("GET", "/admin", "root").Body.String()
	for _, want := range []string{"GPUPool SIM-A 80" + nb + "GB", "AdminPoolSaved", "GPUTeam team-a", "AdminTeamSaved", "other source", "GPUTeam pool-a"} {
		if !strings.Contains(body, want) {
			t.Errorf("the history lacks %q", want)
		}
	}
	if strings.Contains(body, "ElsewhereReason") {
		t.Error("the history reads events of a cluster-scoped object outside the default namespace")
	}
}

// TestAdminEventOfAClusterScopedObjectIsValid: the fake refuses what the API
// server refuses, so the event of a pool save is in default, naming no namespace.
func TestAdminEventOfAClusterScopedObjectIsValid(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "5"), true)
	if len(s.kube.recorded) != 1 || s.kube.recorded[0].Namespace != "default" || s.kube.recorded[0].InvolvedObject.Namespace != "" {
		t.Fatalf("events %+v", s.kube.recorded)
	}
	ev := s.kube.recorded[0].DeepCopy()
	ev.Namespace = "opengpuaas"
	if err := s.kube.Create(t.Context(), ev); err == nil {
		t.Error("the fake accepts an event of a cluster-scoped object in another namespace")
	}
}

func TestAdminPoolsPageSaysWhenTheNewPoolsSettingIsUnknown(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.paramsFailFrom = 1
	rec := s.do("GET", "/admin/pools", "root")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "New pools are default") || strings.Contains(body, "New pools are not default") ||
		!strings.Contains(body, "cannot be read now") {
		t.Errorf("with the policy parameters unreadable: %d, the page must not state the setting", rec.Code)
	}
}

// TestAdminPoolSaveWithoutChangeKeepsTheAnchor: both outcomes of a save lead
// back to the card of the pool.
func TestAdminPoolSaveWithoutChangeKeepsTheAnchor(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "default", "on"), true)
	if loc := rec.Header().Get("Location"); loc != "/admin/pools#pool-pool-a" {
		t.Errorf("no change leads to %q, want /admin/pools#pool-pool-a", loc)
	}
	rec = s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "teamQuota", "5"), true)
	if loc := rec.Header().Get("Location"); loc != "/admin/pools#pool-pool-a" {
		t.Errorf("a save leads to %q, want /admin/pools#pool-pool-a", loc)
	}
}

// A pool whose SharingSafe condition is False gets an alert with the
// condition's message; a pool that is safe, or has no judgement yet, gets none.
func TestAdminPoolsPageAlertsOnUnsafeSharing(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	const msg = "the DeviceClass pool-a carries a device configuration (time-slicing or MPS, for instance)"
	s.kube.gpuPools[0].Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.PoolConditionSharingSafe, Status: metav1.ConditionFalse, Reason: v1alpha1.PoolReasonDriverConfig, Message: msg,
	}}
	s.kube.gpuPools[1].Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.PoolConditionSharingSafe, Status: metav1.ConditionTrue, Reason: v1alpha1.PoolReasonSharingSafe,
	}}
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, msg) || !strings.Contains(body, "Sharing is not safe") {
		t.Errorf("no alert for the unsafe pool-a:\n%s", body)
	}
	if n := strings.Count(body, "Sharing is not safe"); n != 1 {
		t.Errorf("%d sharing alerts, want one (pool-b is safe)", n)
	}

	s.kube.gpuPools[0].Status.Conditions = nil
	if body := s.do("GET", "/admin/pools", "root").Body.String(); strings.Contains(body, "Sharing is not safe") {
		t.Error("an alert without a condition")
	}
}

// TestAdminPoolsServiceLevelMapsToDefaultAndLevel: the select writes default
// and level together, in one Update with its trail entry.
func TestAdminPoolsServiceLevelMapsToDefaultAndLevel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		value, level string
		isDefault    bool
	}{
		{"pool:default", "", true},
		{"level:gold", "gold", false},
		{"level:premium", "premium", false},
		{"pool:grant", "", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			// From another state than the one asked for.
			s.kube.gpuPools[0].Spec.Default, s.kube.gpuPools[0].Spec.Level = new(false), "default"
			rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "serviceLevel", tc.value), true)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
			}
			got := s.kube.pool("pool-a")
			if got.Spec.OpenToEveryTeam(false) != tc.isDefault || got.Spec.Level != tc.level {
				t.Errorf("default %v level %q, want %v %q", got.Spec.Default, got.Spec.Level, tc.isDefault, tc.level)
			}
			if len(s.kube.writes) != 1 || !strings.Contains(trailOf(got)[0].What, "service level") {
				t.Errorf("writes %v trail %+v", s.kube.writes, trailOf(got))
			}
		})
	}
}

func TestAdminPoolsServiceLevelRefusesALevelNotConfigured(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	for _, v := range []string{"level:platinum", "level:", "gold", "pool:other"} {
		if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "serviceLevel", v), true); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("serviceLevel=%q: %d, want 422", v, rec.Code)
		}
	}
	// A level set with oc that is not configured stays selected: saving
	// something else keeps it.
	s.kube.gpuPools[0].Spec.Default, s.kube.gpuPools[0].Spec.Level = new(false), "platinum"
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(formTo(t, body, "/admin/pools/pool-a").HTML, `<option value="level:platinum" selected>`) {
		t.Error("the level platinum, not configured, is not selected")
	}
	rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "serviceLevel", "level:platinum", "teamQuota", "5"), true)
	if rec.Code != http.StatusSeeOther || s.kube.pool("pool-a").Spec.Level != "platinum" {
		t.Errorf("saving with the level shown: %d, level %q", rec.Code, s.kube.pool("pool-a").Spec.Level)
	}
	if len(s.kube.writes) != 1 {
		t.Errorf("writes %v", s.kube.writes)
	}
}

func TestAdminPoolsPageShowsTheServiceLevelAndTheLifetimeLimit(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do("GET", "/admin/pools", "root").Body.String()
	f := formTo(t, body, "/admin/pools/pool-a")
	for _, want := range []string{`<option value="pool:default" selected>`, `<option value="level:default">`, `<option value="level:gold">`,
		`<option value="level:premium">`, `<option value="pool:grant">`, `name="lifetimeLimit"`} {
		if !strings.Contains(f.HTML, want) {
			t.Errorf("the form lacks %s", want)
		}
	}
	// One sentence per case (round 5), never the same thing twice.
	if !strings.Contains(body, "No Lifetime can become active on this pool until you choose a lifetime limit per team") || strings.Contains(body, "No Lifetime is activated") {
		t.Error("a pool without a lifetime limit does not say so, once")
	}
	q := resource.MustParse("40Gi")
	s.kube.gpuPools[0].Spec.LifetimeLimit = &q
	body = s.do("GET", "/admin/pools", "root").Body.String()
	if f := formTo(t, body, "/admin/pools/pool-a"); f.Fields.Get("lifetimeLimit") != "40" {
		t.Errorf("lifetimeLimit field %q, want 40", f.Fields.Get("lifetimeLimit"))
	}
	if strings.Count(body, "No Lifetime can become active on this pool until you choose a lifetime limit per team") != 1 {
		t.Error("the warning must show for pool-b only")
	}
}

// Decision 41: a pool whose lifetime limit is 0 says that Lifetime requests
// can be made but none can become active; when a team overrides the limit
// for itself, the line names the teams that can instead; a pool with a limit
// says neither.
func TestAdminPoolsSayNoLifetimeCanBecomeActive(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	const line = "No Lifetime can become active on this pool until you choose a lifetime limit per team (it is 0): requests keep running as Timed meanwhile."
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if n := strings.Count(body, line); n != 2 {
		t.Errorf("%d pools say %q, want pool-a and pool-b:\n%s", n, line, mainContent(body))
	}
	s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-a", "team-a", func(sp *v1alpha1.GPUTeamSpec) {
		q := resource.MustParse("20Gi")
		sp.Pools = []v1alpha1.TeamPool{{Pool: "pool-a", LifetimeLimit: &q}}
	})}
	body = s.do("GET", "/admin/pools", "root").Body.String()
	if strings.Count(body, line) != 1 || !strings.Contains(body, "only the teams with an override of their own (team-a) can activate a Lifetime here; choose a limit for the other teams.") ||
		strings.Contains(body, "the lifetime limit per team is 0.") {
		t.Errorf("with team-a's override on pool-a, the lines are:\n%s", mainContent(body))
	}
	q := resource.MustParse("40Gi")
	s.kube.gpuPools[0].Spec.LifetimeLimit = &q
	body = s.do("GET", "/admin/pools", "root").Body.String()
	if strings.Count(body, line) != 1 || strings.Contains(body, `id="nolifetime-pool-a"`) {
		t.Errorf("with a limit on pool-a, the lines are:\n%s", mainContent(body))
	}
}

func TestAdminPoolsLifetimeLimitField(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"-1", "lots", "1.5", "40Gi", "1e3", "+5"} {
		t.Run(v, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			if rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "lifetimeLimit", v), true); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("lifetimeLimit=%q: %d, want 422", v, rec.Code)
			}
			if len(s.kube.writes) != 0 {
				t.Errorf("written: %v", s.kube.writes)
			}
		})
	}
	s := newWriteServer(t)
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "lifetimeLimit", "40"), true)
	got := s.kube.pool("pool-a")
	if q := got.Spec.LifetimeLimit; q == nil || q.String() != "40Gi" || !strings.Contains(trailOf(got)[0].What, "lifetime limit 40 GB") {
		t.Fatalf("40 stored as %v, trail %+v", q, trailOf(got))
	}
	// Empty is absent, which means 0.
	s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(got.ResourceVersion, "enabled", "on", "lifetimeLimit", ""), true)
	if q := s.kube.pool("pool-a").Spec.LifetimeLimit; q != nil {
		t.Errorf("an empty lifetime limit left %v", q)
	}
}

// TestAdminPoolsWarnsOfReservationsBelowTheLevel: the reservations held on a
// pool by namespaces below its level are counted; they keep running.
func TestAdminPoolsWarnsOfReservationsBelowTheLevel(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.Default, s.kube.gpuPools[0].Spec.Level = new(false), "gold"
	// team-a holds the fixture's reservations: no level, so not counted.
	delete(s.kube.namespaces["team-a"].Labels, teams.DefaultLevelKey)
	s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "default"
	s.kube.namespaces["team-c"].Labels[teams.DefaultLevelKey] = "premium"
	s.teamHolds("team-b", "low", "pool-a", "20Gi")
	s.teamHolds("team-c", "high", "pool-a", "20Gi")
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, "1 reservation on this pool is below the level gold: it keeps running and cannot be extended.") {
		t.Errorf("no warning of the reservation below the level:\n%s", mainContent(body))
	}
}

// TestAdminPoolsBelowLevelEdges (Go L7): a namespace with no level, with a
// level that is not configured or at the pool's level is not below it, and a
// pool whose level is not configured counts nothing.
func TestAdminPoolsBelowLevelEdges(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.Default, s.kube.gpuPools[0].Spec.Level = new(false), "gold"
	delete(s.kube.namespaces["team-a"].Labels, teams.DefaultLevelKey)
	s.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "bronze"
	s.kube.namespaces["team-c"].Labels[teams.DefaultLevelKey] = "gold"
	s.teamHolds("team-a", "none", "pool-a", "20Gi") // team-a has no level
	s.teamHolds("team-b", "unknown", "pool-a", "20Gi")
	s.teamHolds("team-c", "equal", "pool-a", "20Gi")
	if body := s.do("GET", "/admin/pools", "root").Body.String(); strings.Contains(body, "below the level") {
		t.Errorf("a reservation counted below the level:\n%s", mainContent(body))
	}
	s2 := newWriteServer(t)
	s2.kube.gpuPools[0].Spec.Default, s2.kube.gpuPools[0].Spec.Level = new(false), "platinum"
	s2.kube.namespaces["team-b"].Labels[teams.DefaultLevelKey] = "default"
	s2.teamHolds("team-b", "low", "pool-a", "20Gi")
	if body := s2.do("GET", "/admin/pools", "root").Body.String(); strings.Contains(body, "below the level") {
		t.Error("a pool whose level is not configured counts reservations below it")
	}
}

// TestAdminPoolsLevelsUnreadable (Go L6): the levels cannot be read, so the
// page says so and a save of a level answers 503, never a 422 about the value.
func TestAdminPoolsLevelsUnreadable(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]func(s testServer){
		"parameters unreadable": func(s testServer) { s.kube.paramsFailFrom = 1 },
		"levels invalid":        func(s testServer) { s.kube.params.Data[teams.ParamLevels] = "gold,,gold" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			broken(s)
			if body := s.do("GET", "/admin/pools", "root").Body.String(); !strings.Contains(body, "The service levels cannot be read now") {
				t.Errorf("the page does not say the levels cannot be read:\n%s", mainContent(body))
			}
			rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave("7", "enabled", "on", "serviceLevel", "level:gold"), true)
			if rec.Code != http.StatusServiceUnavailable || len(s.kube.writes) != 0 {
				t.Errorf("a level saved with the levels unreadable: %d, writes %v", rec.Code, s.kube.writes)
			}
		})
	}
}

// TestAdminPoolsPageLoadBounded: the Pools page's API calls do not grow with
// the namespaces: the parameters, the GPUPools, the reservations (the mode's
// holding count, step 7e), one list of namespaces and the GPUTeams (the
// teams that override a lifetime limit of 0, decision 41); and the usage
// history of each card (decision 38), at most cardHistoryGetMax.
func TestAdminPoolsPageLoadBounded(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.kube.gpuPools[0].Spec.Default, s.kube.gpuPools[0].Spec.Level = new(false), "gold"
	delete(s.kube.namespaces["team-a"].Labels, teams.DefaultLevelKey) // the fixture's own holdings
	for i := range 200 {
		ns := fmt.Sprintf("load-%03d", i)
		labelNamespace(s, ns, teams.DefaultTeamKey, ns, teams.DefaultLevelKey, "default")
		s.teamHolds(ns, "r", "pool-a", "20Gi")
	}
	lists0, gets0 := s.kube.apiCalls()
	cards0 := len(s.kube.historyGets)
	body := s.do("GET", "/admin/pools", "root").Body.String()
	if !strings.Contains(body, "200 reservations on this pool are below the level gold") {
		t.Errorf("the count of 200 is missing:\n%s", mainContent(body))
	}
	cards := len(s.kube.historyGets) - cards0
	if lists, gets := s.kube.apiCalls(); lists-lists0 > 4 || gets-gets0-cards > 1 || cards > cardHistoryGetMax {
		t.Errorf("the Pools page made %d lists and %d gets, %d of them card histories", lists-lists0, gets-gets0, cards)
	}
}

// staticSlices is pool-a's driver on static MIG (decision 26): card GPU-0
// cut 20Gi, 20Gi and 40Gi, card GPU-1 cut as one 80Gi slice. With whole, the
// two cards are not in MIG mode: one device of type gpu each.
func staticSlices(whole bool) []resourcev1.ResourceSlice {
	typed := func(kind, name, memory, card string) resourcev1.Device {
		d := dev("SIM-A-80GB", name, memory, card)
		d.Attributes["type"] = resourcev1.DeviceAttribute{StringValue: ptr.To(kind)}
		return d
	}
	devs := []resourcev1.Device{
		typed("mig", "s-0-0", "20Gi", "GPU-0"), typed("mig", "s-0-1", "20Gi", "GPU-0"), typed("mig", "s-0-2", "40Gi", "GPU-0"),
		typed("mig", "s-1-0", "80Gi", "GPU-1"),
	}
	if whole {
		devs = []resourcev1.Device{typed("gpu", "gpu-0", "80Gi", "GPU-0"), typed("gpu", "gpu-1", "80Gi", "GPU-1")}
	}
	return []resourcev1.ResourceSlice{{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a-devices"},
		Spec: resourcev1.ResourceSliceSpec{
			Driver: driverA, NodeName: ptr.To("node-a"),
			Pool:    resourcev1.ResourcePool{Name: "node-a", Generation: 1, ResourceSliceCount: 1},
			Devices: devs,
		},
	}}
}

// poolSection is the section of pool on the Pools page, "" when none.
func poolSection(body, pool string) string {
	_, after, ok := strings.Cut(body, `<section class="card" id="pool-`+pool+`">`)
	if !ok {
		return ""
	}
	section, _, _ := strings.Cut(after, "</section>")
	return section
}

// TestPoolsPageShowsFixedLayout (decision 26, design section 5): each pool
// carries the MIG mode its driver publishes; on static MIG each card shows
// its fixed layout, slice by slice, free or held by a named reservation, the
// page says the layout changes only outside the portal, and the whole-card
// marking is disabled on a MIG card; a pool whose driver disagrees with the
// setting carries the condition's alert; a reservation whose slice is no
// longer published is shown on its card with the condition's message.
func TestPoolsPageShowsFixedLayout(t *testing.T) {
	t.Parallel()
	const fixedLine = "In Static MIG the slice layout is fixed. An administrator changes it outside the portal " +
		"(the administrator's MIG tooling, then a restart of the driver's plugin)."
	const mismatch = "pool pool-a: the cluster is set to Static MIG but the driver publishes dynamic MIG devices; " +
		"no new reservation on this pool until an administrator aligns the setting or the driver. Reservations already running are not affected."
	const gone = "the slice SIM-A-80GB #1, 40 GB slice is no longer published by the driver (a re-cut or a card fault); " +
		"the reservation is kept and counted until you delete it; reserve again for a new slice"
	holder := assignment("one", "pool-a", "node-a", "s-0-0", v1alpha1.PhaseReserved)
	for _, tc := range []struct {
		name   string
		slices []resourcev1.ResourceSlice // pool-a's driver; nil keeps the dynamic fixture
		setup  func(s testServer)
		want   []string
		absent []string
		// strips are, by card number, what that card's strip of slices holds.
		strips map[string][]string
	}{
		{
			name:   "static layout, free and held; a card cut as one slice",
			slices: staticSlices(false),
			want: []string{
				"Static MIG", fixedLine,
				`name="wholeCardOnly" value="GPU-0" disabled>`, `name="wholeCardOnly" value="GPU-1" disabled>`, "a MIG card is never taken whole",
			},
			absent: []string{"Dynamic MIG", "Whole cards (no MIG)", "MIGModeMismatch", "no longer published"},
			strips: map[string][]string{
				"1": {"<strong>20" + nb + "GB</strong>, team-a</li>", "<strong>20" + nb + "GB</strong> free", "<strong>40" + nb + "GB</strong> free",
					`<li class="seg seg-used seg-2" title="20` + nb + `GB, team-a">`, `<li class="seg seg-free seg-4" title="40` + nb + `GB free">`},
				"2": {"<strong>80" + nb + "GB</strong> free", `<li class="seg seg-free seg-8" title="80` + nb + `GB free"><strong>80` + nb + `GB</strong> free</li>`},
			},
		},
		{
			name:   "a ticked MIG card stays open, to be unticked",
			slices: staticSlices(false),
			setup: func(s testServer) {
				s.kube.gpuPools[0].Spec.WholeCardOnlyCards = []string{"GPU-0"}
			},
			want:   []string{`name="wholeCardOnly" value="GPU-0" checked>`, `name="wholeCardOnly" value="GPU-1" disabled>`},
			absent: []string{`value="GPU-0" checked disabled`},
		},
		{
			// Every card has its slice bar, as on Inventory (decision 37);
			// the layout is not fixed.
			name: "dynamic: the badge and the bars, no fixed layout",
			want: []string{"Dynamic MIG: Technology Preview", `name="wholeCardOnly" value="GPU-0">`, `class="slicebar"`,
				"In Dynamic MIG the driver cuts slices on demand: a card shows the sizes it can still cut and a whole card appears as a slice of its full size; the figures return to the fixed layout in Static."},
			absent: []string{"Static MIG", fixedLine, "held by", "a MIG card is never taken whole", `class="strip"`},
		},
		{
			name:   "mixed: the badge, no fixed layout",
			slices: append(staticSlices(false), partitionedCards(driverA, "node-x", "SIM-A-80GB", 1)...),
			want:   []string{"Static and dynamic MIG at once"},
			absent: []string{"Static MIG", "Dynamic MIG: Technology Preview", fixedLine, `class="strip"`, `class="slicebar"`},
		},
		{
			name:   "whole cards: one whole device per card, the marking open",
			slices: staticSlices(true),
			want:   []string{"Whole cards (no MIG)", `name="wholeCardOnly" value="GPU-0">`},
			absent: []string{"Static MIG", "Dynamic MIG", fixedLine, "a MIG card is never taken whole"},
			strips: map[string][]string{"1": {"<strong>80" + nb + "GB</strong> free"}, "2": {"<strong>80" + nb + "GB</strong> free"}},
		},
		{
			name:   "mismatch: the condition's alert",
			slices: staticSlices(false),
			setup: func(s testServer) {
				s.kube.gpuPools[0].Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionMIGModeMismatch,
					Status: metav1.ConditionTrue, Reason: v1alpha1.MIGReasonSettingStatic, Message: mismatch}}
				s.kube.gpuPools[1].Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionMIGModeMismatch,
					Status: metav1.ConditionFalse, Reason: v1alpha1.MIGReasonAligned, Message: "aligned"}}
			},
			want:   []string{"Closed to new reservations", mismatch},
			absent: []string{"aligned"},
		},
		{
			name:   "a slice no longer published: on its card, with the message",
			slices: staticSlices(false),
			setup: func(s testServer) {
				ga := assignment("gone", "pool-a", "node-a", "s-0-9", v1alpha1.PhaseReserved)
				ga.Spec.Memory, ga.Status.Card = sliceOf("40Gi"), "GPU-0"
				ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionDevicePublished,
					Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonDeviceNotPublished, Message: gone}}
				s.kube.put(&ga)
			},
			want: []string{gone},
			strips: map[string][]string{
				"1": {"<strong>40" + nb + "GB</strong>, no longer published, team-a</li>",
					`<li class="seg seg-gone seg-4" title="40` + nb + `GB, no longer published, team-a">`},
			},
		},
		{
			// A reservation of whole cards has no spec.memory: the card's
			// memory, never "0 GB".
			name:   "a whole card no longer published: the card's memory",
			slices: staticSlices(false),
			setup: func(s testServer) {
				ga := assignment("gone", "pool-a", "node-a", "s-0-9", v1alpha1.PhaseReserved)
				ga.Spec.Memory, ga.Spec.Cards, ga.Status.Card = nil, ptr.To(int32(1)), "GPU-0"
				ga.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionDevicePublished,
					Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonDeviceNotPublished, Message: gone}}
				s.kube.put(&ga)
			},
			strips: map[string][]string{
				"1": {`<li class="seg seg-gone seg-8" title="80` + nb + `GB, no longer published, team-a">`},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			if tc.slices != nil {
				s.invr.slices = append(tc.slices, partitionedCards(driverB, "node-b", modelB, 1)...)
				s.invr.assignments = []v1alpha1.GPUReservation{holder}
				s.kube.put(holder.DeepCopy())
			}
			if tc.setup != nil {
				tc.setup(s)
			}
			rec := s.do("GET", "/admin/pools", "root")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /admin/pools: %d %s", rec.Code, rec.Body.String())
			}
			body := html.UnescapeString(rec.Body.String())
			section := poolSection(body, "pool-a")
			if section == "" {
				t.Fatalf("no section of pool-a:\n%s", mainContent(body))
			}
			for _, want := range tc.want {
				if !strings.Contains(section, want) && !strings.Contains(mainContent(body), want) {
					t.Errorf("the Pools page lacks %q:\n%s", want, section)
				}
			}
			for _, bad := range tc.absent {
				if strings.Contains(section, bad) {
					t.Errorf("the section of pool-a shows %q:\n%s", bad, section)
				}
			}
			for card, wants := range tc.strips {
				strip := stripOf(section, card)
				for _, want := range wants {
					if !strings.Contains(strip, want) {
						t.Errorf("the strip of card #%s lacks %q:\n%s", card, want, strip)
					}
				}
			}
		})
	}
}

// stripOf is the slice bar of card number card in a pool's section, "" when
// none.
func stripOf(section, card string) string {
	_, after, ok := strings.Cut(section, `<ul class="slicebar" aria-label="Card `+card+`,`)
	if !ok {
		_, after, ok = strings.Cut(section, `<ul class="slicebar" aria-label="Card `+card+`:`)
	}
	if !ok {
		return ""
	}
	strip, _, _ := strings.Cut(after, "</ul>")
	return strip
}

// TestStaticMIGOnTheUserPages: a static layout flags no card as split (its
// slices are fixed, not carved), and the inventory API never names the mode.
func TestStaticMIGOnTheUserPages(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	s.invr.slices = append(staticSlices(false), partitionedCards(driverB, "node-b", modelB, 1)...)
	s.invr.assignments = []v1alpha1.GPUReservation{assignment("one", "pool-a", "node-a", "s-0-0", v1alpha1.PhaseReserved)}
	body := s.do("GET", "/inventory", "alice").Body.String()
	if strings.Contains(body, "with split free memory") {
		t.Error("a static layout is flagged as split")
	}
	// The static layout's slice bar: each slice, its state in words, and
	// never who holds it when it is not one of the reader's teams.
	if want := `<ul class="slicebar" aria-label="Card 1, 80` + nb + `GB: 20` + nb + `GB, in use; 20` + nb + `GB free; 40` + nb + `GB free">` +
		`<li class="seg seg-used seg-2 seg-other" title="20` + nb + `GB, in use"><strong>20` + nb + `GB</strong>, in use</li>` +
		`<li class="seg seg-free seg-2" title="20` + nb + `GB free"><strong>20` + nb + `GB</strong> free</li>` +
		`<li class="seg seg-free seg-4" title="40` + nb + `GB free"><strong>40` + nb + `GB</strong> free</li></ul>`; !strings.Contains(body, want) {
		t.Errorf("the Inventory lacks the slice bar %q:\n%s", want, mainContent(body))
	}
	if strings.Contains(body, "team-a/one") {
		t.Error("the Inventory names the holder of a slice")
	}
	rec := s.do("GET", "/api/v1/inventory", "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/inventory: %d", rec.Code)
	}
	// Neither the mode nor the slice bar is part of the API (json:"-").
	for _, bad := range []string{"Static", "migMode", "MIGMode", "mismatch", "in use", "Segments", "seg-"} {
		if strings.Contains(rec.Body.String(), bad) {
			t.Errorf("the inventory JSON names %q:\n%s", bad, rec.Body.String())
		}
	}
}

// TestSliceHolder (L6): device names repeat from node to node; a holder is
// named only on its own resource pool, and one that records none only on
// its own card.
func TestSliceHolder(t *testing.T) {
	t.Parallel()
	onA := assignment("on-a", "pool-a", "node-a", "s-0-0", v1alpha1.PhaseReserved)
	onB := assignment("on-b", "pool-a", "node-b", "s-0-0", v1alpha1.PhaseReserved)
	legacy := assignment("legacy", "pool-a", "", "s-0-0", v1alpha1.PhaseReserved)
	legacy.Status.Card = "GPU-B"
	for _, tc := range []struct {
		name               string
		card, resourcePool string
		reservations       []v1alpha1.GPUReservation
		want               string
	}{
		{"own resource pool, first match", "GPU-A", "node-a", []v1alpha1.GPUReservation{onB, onA, legacy}, "team-a/on-a"},
		{"another node's device of the same name", "GPU-C", "node-c", []v1alpha1.GPUReservation{onA, onB, legacy}, ""},
		{"legacy on its own card", "GPU-B", "node-b2", []v1alpha1.GPUReservation{legacy}, "team-a/legacy"},
		{"legacy never on another card", "GPU-A", "node-a2", []v1alpha1.GPUReservation{legacy}, ""},
		{"a resource-pool match beats a legacy one", "GPU-B", "node-b", []v1alpha1.GPUReservation{legacy, onB}, "team-a/on-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ""
			if a := sliceHolder("pool-a", tc.card, "s-0-0", tc.resourcePool, tc.reservations); a != nil {
				got = a.Namespace + "/" + a.Name
			}
			if got != tc.want {
				t.Errorf("holder %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAdminPagesShowUnhealthyCards: the Pools and Fragmentation pages name
// the reason of a card the driver reports unhealthy, on the card's row.
func TestAdminPagesShowUnhealthyCards(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	taintDevices(s.srv.inventory.reader.(*invReader), driverA, "offBus", "card-1-part-3")
	const chip = `<span class="label label-red">Unhealthy: off the bus</span>`
	for _, page := range []string{"/admin/pools"} {
		body := s.do("GET", page, "root").Body.String()
		if n := strings.Count(body, chip); n != 1 {
			t.Errorf("%s shows the unhealthy chip %d times, want once: %s", page, n, body)
		}
	}
}

// advancedBlocks returns the <details class="advanced"> blocks of html, each
// from its opening tag to its closing tag (they do not nest).
func advancedBlocks(html string) []string {
	var out []string
	for rest := html; ; {
		i := strings.Index(rest, `<details class="advanced"`)
		if i < 0 {
			return out
		}
		j := strings.Index(rest[i:], "</details>")
		if j < 0 {
			return out
		}
		end := i + j + len("</details>")
		out = append(out, rest[i:end])
		rest = rest[end:]
	}
}

// advancedOpen tells whether the block starts with its open attribute.
func advancedOpen(block string) bool {
	return strings.Contains(block[:strings.Index(block, ">")], " open")
}

// blockWith returns the advanced block that holds want.
func blockWith(t *testing.T, body, want string) string {
	t.Helper()
	for _, b := range advancedBlocks(body) {
		if strings.Contains(b, want) {
			return b
		}
	}
	t.Fatalf("no advanced block holds %q", want)
	return ""
}

// TestAdminPoolFormKeepsTheAdvancedFieldsBehindOneSwitch: the service level,
// the lifetime limit, the mode and the reserved cards sit in one native
// details of the pool's form; the display name, the switch and the quota stay
// in sight. The details is closed while all of them hold their default and
// open as soon as one is set, so that nothing set is hidden.
func TestAdminPoolFormKeepsTheAdvancedFieldsBehindOneSwitch(t *testing.T) {
	t.Parallel()
	limit := resource.MustParse("40Gi")
	for _, tc := range []struct {
		name   string
		mutate func(*v1alpha1.GPUPoolSpec)
		setup  func(s testServer)
		query  string
		open   bool
	}{
		{name: "defaults", mutate: func(*v1alpha1.GPUPoolSpec) {}},
		{name: "grant only", mutate: func(sp *v1alpha1.GPUPoolSpec) { sp.Default = new(false) }, open: true},
		{name: "a level", mutate: func(sp *v1alpha1.GPUPoolSpec) { sp.Default, sp.Level = new(false), "2" }, open: true},
		{name: "a lifetime limit", mutate: func(sp *v1alpha1.GPUPoolSpec) { sp.LifetimeLimit = &limit }, open: true},
		{name: "whole cards", mutate: func(sp *v1alpha1.GPUPoolSpec) { sp.Mode = v1alpha1.PoolModeWholeCard }, open: true},
		{name: "opened from approvals", mutate: func(*v1alpha1.GPUPoolSpec) {}, query: "?pool=pool-a&lifetime=40&back=approvals", open: true},
		{name: "a reserved card in sliced mode", mutate: func(sp *v1alpha1.GPUPoolSpec) { sp.WholeCardOnlyCards = []string{"GPU-1"} }, open: true},
		{name: "unreadable cards", mutate: func(*v1alpha1.GPUPoolSpec) {}, setup: func(s testServer) { delete(s.invr.classes, "pool-a") }, open: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			sp := &s.kube.gpuPools[0].Spec
			sp.Default, sp.Level, sp.LifetimeLimit, sp.Mode, sp.WholeCardOnlyCards = new(true), "", nil, "", nil
			tc.mutate(sp)
			if tc.setup != nil {
				tc.setup(s)
			}
			body := s.do("GET", "/admin/pools"+tc.query, "root").Body.String()
			f := formTo(t, body, "/admin/pools/pool-a")
			blocks := advancedBlocks(f.HTML)
			if len(blocks) != 1 {
				t.Fatalf("the pool form holds %d advanced blocks, want 1:\n%s", len(blocks), f.HTML)
			}
			adv := blocks[0]
			if !strings.Contains(adv, "<summary>Advanced settings</summary>") {
				t.Errorf("the block has no Advanced settings summary: %.200s", adv)
			}
			reserved := "Cards reserved for whole-card use"
			if tc.name == "whole cards" {
				reserved = "A whole-card pool hands out whole cards only"
			}
			for _, in := range []string{`name="serviceLevel"`, `name="lifetimeLimit"`, `name="mode"`, reserved} {
				if !strings.Contains(adv, in) {
					t.Errorf("the advanced block lacks %s", in)
				}
			}
			outside := strings.Replace(f.HTML, adv, "", 1)
			for _, in := range []string{`name="displayName"`, `name="enabled"`, `name="teamQuota"`, `name="csrf_token"`, `type="submit"`} {
				if !strings.Contains(outside, in) {
					t.Errorf("%s is hidden in the advanced block", in)
				}
			}
			if got := advancedOpen(adv); got != tc.open {
				t.Errorf("open = %v, want %v", got, tc.open)
			}
		})
	}
}

// TestAdminPoolPriceWeightsAndMaintenanceAreBehindTheirOwnSwitch: each of the
// two blocks is one details, closed while the pool has no entry and open when
// it has one.
func TestAdminPoolPriceWeightsAndMaintenanceAreBehindTheirOwnSwitch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, anchor string
		set          func(*v1alpha1.GPUPoolSpec)
	}{
		{"price entries", `name="costPerGBHour"`, func(sp *v1alpha1.GPUPoolSpec) {
			sp.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC)), CostPerGBHour: "0.4"}}
		}},
		{"maintenance", `id="maintenance-pool-a"`, func(sp *v1alpha1.GPUPoolSpec) {
			sp.Maintenance = []v1alpha1.CardMaintenance{{Card: "GPU-0", From: metav1.NewTime(time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC))}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			closed := blockWith(t, s.do("GET", "/admin/pools", "root").Body.String(), tc.anchor)
			if advancedOpen(closed) || !strings.Contains(closed, "<summary>Advanced settings: ") {
				t.Errorf("a pool without an entry: block opens or lacks its summary: %.200s", closed)
			}
			s.kube.mu.Lock()
			tc.set(&s.kube.gpuPools[0].Spec)
			s.kube.mu.Unlock()
			if open := blockWith(t, s.do("GET", "/admin/pools", "root").Body.String(), tc.anchor); !advancedOpen(open) {
				t.Errorf("a pool with an entry hides it: %.200s", open)
			}
		})
	}
}

// TestAdminPoolPriceWarningAndAppliedPricingStayInSight: the warning that a
// pool has no price entry and the read-only applied pricing are outside the
// disclosure, which holds only the entries and the form that adds one: the
// disclosure is closed exactly when that warning applies.
func TestAdminPoolPriceWarningAndAppliedPricingStayInSight(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do("GET", "/admin/pools", "root").Body.String()
	price := blockWith(t, body, `name="costPerGBHour"`)
	outside := strings.Replace(body, price, "", 1)
	for _, want := range []string{"No price set.", "Applied pricing", `id="pricing-pool-a"`} {
		if !strings.Contains(outside, want) {
			t.Errorf("%q is hidden in the price disclosure", want)
		}
	}
	if advancedOpen(price) {
		t.Error("the price disclosure is open for a pool with no entry")
	}
}

// TestPricingOfWithoutAKnownCurrency: a price whose currency was not known is not the one in force on the page: it
// counts only where it is less than the one before.
func TestPricingOfWithoutAKnownCurrency(t *testing.T) {
	now := time.Date(2026, time.December, 3, 10, 0, 0, 0, time.UTC)
	entry := func(h int, gb string) v1alpha1.AppliedPriceWeight {
		at := metav1.NewTime(now.Add(time.Duration(h) * time.Hour))
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: at, CostPerGBHour: gb}, EffectiveFrom: at}
	}
	old, edited := entry(-9, "1"), entry(-1, "3")
	edited.CurrencyUnread = true
	pool := &v1alpha1.GPUPool{Spec: v1alpha1.GPUPoolSpec{Pricing: []v1alpha1.PriceWeight{old.PriceWeight, edited.PriceWeight}},
		Status: v1alpha1.GPUPoolStatus{AppliedPricing: []v1alpha1.AppliedPriceWeight{old, edited}}}
	p := pricingOf(pool, now)
	if p.InForcePerGB != "1" || p.Rows[0].State != "Applied, in force" || p.Rows[1].State != "Applied" || p.Rows[1].Removable {
		t.Errorf("%+v, want the price before in force and the edited one frozen", p)
	}
}

// TestAdminPoolPricesNameTheirCurrency: an administrator who types a price sees
// whether it is money, and each applied price has the currency it is billed in,
// whatever the installation has now.
func TestAdminPoolPricesNameTheirCurrency(t *testing.T) {
	t.Parallel()
	applied := func(day int, gb, currency string, unread bool) v1alpha1.AppliedPriceWeight {
		at := metav1.NewTime(time.Date(2020, time.January, day, 0, 0, 0, 0, time.UTC))
		return v1alpha1.AppliedPriceWeight{PriceWeight: v1alpha1.PriceWeight{From: at, CostPerGBHour: gb}, EffectiveFrom: at, Currency: currency, CurrencyUnread: unread}
	}
	const never, unread = "never money", "currency not known yet: costs an hour only where it is lower than the price before"
	const second = "A second list of prices counts too"
	for _, tt := range []struct {
		name, setting string // "-": the parameters cannot be read
		prices        []v1alpha1.AppliedPriceWeight
		want, not     []string
	}{
		{"a site in euros", "EUR", []v1alpha1.AppliedPriceWeight{applied(1, "0.12", "EUR", false)},
			[]string{"0.12 EUR per GB-hour", `<td class="num">0.12 EUR`, "Cost per GB-hour (EUR)", "New entries are in EUR"}, []string{never, "cost units", second}},
		{"two clocks", "EUR", []v1alpha1.AppliedPriceWeight{applied(1, "0.12", "EUR", false)}, []string{second}, nil},
		{"the first price waits for its currency", "EUR", []v1alpha1.AppliedPriceWeight{applied(1, "3", "", true)},
			[]string{"currency not known yet: hours have no price until it is known"}, []string{unread, never}},
		{"cost units", "", []v1alpha1.AppliedPriceWeight{applied(1, "0.12", "", false)},
			[]string{"0.12 cost units per GB-hour", "Cost per GB-hour (cost units)", "New entries are in cost units, which are not money"}, []string{never, "EUR"}},
		{"the currency changed since", "USD", []v1alpha1.AppliedPriceWeight{applied(1, "7", "", false), applied(2, "0.12", "EUR", false)},
			[]string{"0.12 EUR per GB-hour", `<td class="num">7 cost units`, `<td class="num">0.12 EUR`, "Cost per GB-hour (USD)"}, []string{never}},
		{"a price that waits for its currency", "EUR", []v1alpha1.AppliedPriceWeight{applied(1, "1", "EUR", false), applied(2, "3", "", true)},
			[]string{"1 EUR per GB-hour", `<td class="num">3<`, unread}, []string{"3 EUR", "3 cost units", never}},
		{"it was read later", "EUR", []v1alpha1.AppliedPriceWeight{applied(1, "3", "", true), applied(1, "3", "EUR", false)},
			[]string{`<td class="num">3 EUR`}, []string{unread, never}},
		{"a setting that is no currency", "euro", []v1alpha1.AppliedPriceWeight{applied(1, "0.12", "EUR", false)},
			[]string{"0.12 EUR per GB-hour", "Cost per GB-hour (currency not known)", "The currency of this installation cannot be read now"}, []string{never, "cost units"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newWriteServer(t)
			s.kube.params.Data[billing.ParamCurrency] = tt.setting
			pool := &s.kube.gpuPools[0]
			pool.Spec.Pricing, pool.Status.AppliedPricing, pool.Status.PricingByServerClock = nil, tt.prices, nil
			if tt.name == "two clocks" {
				pool.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: tt.prices}
			}
			for _, a := range tt.prices {
				if !slices.ContainsFunc(pool.Spec.Pricing, func(p v1alpha1.PriceWeight) bool { return p.From.Equal(&a.From) }) {
					pool.Spec.Pricing = append(pool.Spec.Pricing, a.PriceWeight)
				}
			}
			_, body, found := strings.Cut(s.do("GET", "/admin/pools", "root").Body.String(), `id="pricing-`+pool.Name+`"`)
			body, _, end := strings.Cut(body, "Add price entry")
			if !found || !end {
				t.Fatal("the page has no price block")
			}
			for _, want := range tt.want {
				if !strings.Contains(body, want) {
					t.Errorf("the prices do not say %q:\n%s", want, body)
				}
			}
			for _, not := range tt.not {
				if strings.Contains(body, not) {
					t.Errorf("the prices say %q:\n%s", not, body)
				}
			}
		})
	}
}

// TestPricingOfComparesToTheSecond: the status stores an entry's date in
// whole seconds, the spec as it was written; it is the same entry.
func TestPricingOfComparesToTheSecond(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	pool := &v1alpha1.GPUPool{}
	pool.Spec.Pricing = []v1alpha1.PriceWeight{{From: metav1.NewTime(from.Add(500 * time.Millisecond)), CostPerGBHour: "0.4"}}
	pool.Status.AppliedPricing = []v1alpha1.AppliedPriceWeight{{PriceWeight: v1alpha1.PriceWeight{From: metav1.NewTime(from), CostPerGBHour: "0.4"},
		EffectiveFrom: metav1.NewTime(from)}}
	p := pricingOf(pool, from.Add(time.Hour))
	if len(p.Rows) != 1 || !p.Rows[0].Applied || p.Rows[0].State != "Applied, in force" {
		t.Errorf("rows %+v, want the entry applied and in force", p.Rows)
	}
}

// TestAdminPoolNoLifetimeAlertNamesTheHiddenField: the lifetime limit field
// is in Advanced settings, which stay closed at the default; the alert that
// asks for a limit says where the field is.
func TestAdminPoolNoLifetimeAlertNamesTheHiddenField(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do("GET", "/admin/pools", "root").Body.String()
	i := strings.Index(body, `id="nolifetime-pool-a"`)
	if i < 0 {
		t.Fatal("no lifetime alert for pool-a")
	}
	alert := body[i : i+strings.Index(body[i:], "</div>")]
	if !strings.Contains(alert, `The field is under "Advanced settings" in the form below.`) {
		t.Errorf("the alert does not say where the field is: %s", alert)
	}
}

// TestAdminPoolsShowsEachCardOnce: a card has one entry on its pool's
// section, with its slice bar and its holders; no second table lists the
// same cards again.
func TestAdminPoolsShowsEachCardOnce(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	r := s.srv.inventory.reader.(*invReader)
	for _, a := range r.assignments {
		a.Name = "frag-" + a.Name
		s.kube.put(&a)
	}
	body := s.do("GET", "/admin/pools", "root").Body.String()
	cards, bars := strings.Count(body, `<li class="pool-card`), strings.Count(body, `<ul class="slicebar"`)
	if cards == 0 || bars != cards {
		t.Errorf("%d cards but %d slice bars", cards, bars)
	}
	// The card's line keeps the device count the second table had.
	if !regexp.MustCompile(`: [^<]*; \d+ of \d+ devices? in use`).MatchString(body) {
		t.Error("the card line lacks the count of devices in use")
	}
	for _, bad := range []string{"Free slices and holders", `<tbody class="card-row">`, "Devices in use"} {
		if strings.Contains(body, bad) {
			t.Errorf("the cards are listed a second time: %q", bad)
		}
	}
	for _, name := range []string{"frag-one", "frag-two"} {
		if n := strings.Count(body, `<code class="nowrap">team-a/`+name+`</code>`); n != 1 {
			t.Errorf("holder %s is named %d times, want once", name, n)
		}
	}
}

// TestAdminPoolWithoutPriceSaysItOnce: the missing price entry is one
// warning per pool; the applied pricing line does not say it again.
func TestAdminPoolWithoutPriceSaysItOnce(t *testing.T) {
	t.Parallel()
	s := newWriteServer(t)
	body := s.do("GET", "/admin/pools", "root").Body.String()
	pools, said := strings.Count(body, "No price set."), strings.Count(body, "Unpriced hours are never reported as zero.")
	if pools == 0 || said != pools {
		t.Errorf("%d pools without a price entry, the page says unpriced %d times", pools, said)
	}
}

// TestPoolSwitchesLeftOut: settings from Git that leave out enabled and
// default. The form of a managed pool shows it as closed, that of a pool made
// by hand as open, and an edit of anything else keeps both left out: it
// neither opens nor closes a pool. Only the switch itself writes a value.
func TestPoolSwitchesLeftOut(t *testing.T) {
	t.Parallel()
	for _, managed := range []bool{true, false} {
		setup := func(t *testing.T) testServer {
			s := newWriteServer(t)
			if managed {
				s.srv.cfg.ManagedPools = []string{"pool-a"}
				s.srv.inventory.managed = s.srv.cfg.ManagedPools
			}
			leaveOut := func(sp *v1alpha1.GPUPoolSpec) { sp.Enabled, sp.Default, sp.Level = nil, nil, "" }
			setPoolSpec(s, "pool-a", leaveOut)
			leaveOut(&s.kube.gpuPools[0].Spec)
			return s
		}
		// same is what the untouched form sends.
		same := []string{"serviceLevel", serviceDefault, "enabled", "on"}
		if managed {
			same = []string{"serviceLevel", serviceGrant}
		}
		for _, tc := range []struct {
			name             string
			form             []string
			enabled, everyTm *bool
		}{
			{name: "the name", form: append([]string{"displayName", "New"}, same...)},
			{name: "the quota", form: append([]string{"teamQuota", "160"}, same...)},
			{name: "the lifetime limit", form: append([]string{"lifetimeLimit", "20"}, same...)},
			{name: "the mode", form: append([]string{"mode", string(v1alpha1.PoolModeWholeCard)}, same...)},
			{name: "switched on", form: []string{"enabled", "on", "displayName", "New"}, enabled: map[bool]*bool{true: new(true)}[managed]},
			{name: "switched off", form: []string{"displayName", "New"}, enabled: map[bool]*bool{false: new(false)}[managed]},
			{name: "every team", form: append([]string{"serviceLevel", serviceDefault, "displayName", "New"}, same[2:]...), everyTm: map[bool]*bool{true: new(true)}[managed]},
			{name: "by grant only", form: append([]string{"serviceLevel", serviceGrant, "displayName", "New"}, same[2:]...), everyTm: map[bool]*bool{false: new(false)}[managed]},
			{name: "a level", form: append([]string{"serviceLevel", levelPrefix + "gold"}, same[2:]...), everyTm: new(false)},
		} {
			t.Run(fmt.Sprintf("managed %v, %s", managed, tc.name), func(t *testing.T) {
				t.Parallel()
				s := setup(t)
				rec := s.adminPost(t, "/admin/pools/pool-a", "root", poolSave(s.kube.pool("pool-a").ResourceVersion, tc.form...), true)
				if managed && tc.enabled != nil { // opening one is asked with its facts, whatever the form says
					if rec.Code != http.StatusOK || len(s.kube.writes) != 0 {
						t.Fatalf("opened without a question: %d, %d writes", rec.Code, len(s.kube.writes))
					}
					rec = s.adminPost(t, "/admin/pools/pool-a", "root", hiddenFields(mainContent(rec.Body.String())), true)
				}
				if rec.Code != http.StatusSeeOther {
					t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
				}
				got := s.kube.pool("pool-a")
				if !reflect.DeepEqual(got.Spec.Enabled, tc.enabled) || !reflect.DeepEqual(got.Spec.Default, tc.everyTm) {
					t.Errorf("after the save: %+v", got.Spec)
				}
				what := trailOf(got)[0].What
				if told := strings.Contains(what, "enabled "); told != (tc.enabled != nil) {
					t.Errorf("the trail says %q", what)
				}
			})
		}
		t.Run(fmt.Sprintf("managed %v, the form", managed), func(t *testing.T) {
			t.Parallel()
			f := formTo(t, setup(t).do("GET", "/admin/pools", "root").Body.String(), "/admin/pools/pool-a").HTML
			i := strings.Index(f, `name="enabled"`)
			if i < 0 {
				t.Fatal("no switch in the form")
			}
			tag := f[strings.LastIndex(f[:i], "<"):][:strings.Index(f[strings.LastIndex(f[:i], "<"):], ">")]
			if on := strings.Contains(tag, "checked"); on == managed {
				t.Errorf("the switch: %s", tag)
			}
		})
	}
}
