package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// fakePoolWrites are the writes of the GPUPoolClasses with an administrator's
// token.
type fakePoolWrites struct {
	kube  *fakeKube
	calls []string
	// patches are the bodies of the patches.
	patches []patchCall
	// before runs before a write is looked at, after when it was made; err is
	// the answer, after the write when lands is set.
	before func()
	after  func(*v1alpha1.GPUPoolClass)
	err    error
	lands  bool
}

func (w *fakePoolWrites) Create(_ context.Context, token string, pc *v1alpha1.GPUPoolClass) error {
	w.calls = append(w.calls, "create "+pc.Name)
	if token != tokenRoot {
		return apierrors.NewUnauthorized("token")
	}
	if w.before != nil {
		w.before()
	}
	if w.err != nil && !w.lands {
		return w.err
	}
	w.kube.mu.Lock()
	defer w.kube.mu.Unlock()
	if w.kube.poolClasses[pc.Name] != nil {
		return apierrors.NewAlreadyExists(classGR, pc.Name)
	}
	made := pc.DeepCopy()
	made.UID, made.Generation, made.ResourceVersion = types.UID("made-"+pc.Name), 1, "1"
	if w.after != nil {
		w.after(made)
	}
	w.kube.poolClasses[pc.Name] = made
	return w.err
}

// change runs do on the pool name with its lock held, when uid and version are
// those of the pool now, as the API server looks at them.
func (w *fakePoolWrites) change(verb, token, name string, uid types.UID, version string, do func(*v1alpha1.GPUPoolClass)) error {
	w.calls = append(w.calls, verb+" "+name)
	if token != tokenRoot {
		return apierrors.NewUnauthorized("token")
	}
	if w.before != nil {
		w.before()
	}
	if w.err != nil && !w.lands {
		return w.err
	}
	w.kube.mu.Lock()
	defer w.kube.mu.Unlock()
	pc := w.kube.poolClasses[name]
	switch {
	case pc == nil:
		return apierrors.NewNotFound(classGR, name)
	case pc.UID != uid || pc.ResourceVersion != version:
		return apierrors.NewConflict(classGR, name, errors.New("precondition"))
	}
	pc = pc.DeepCopy()
	pc.Generation++
	pc.ResourceVersion += "1"
	w.kube.poolClasses[name] = pc
	do(pc)
	if w.after != nil {
		w.after(pc)
	}
	return w.err
}

func (w *fakePoolWrites) Patch(_ context.Context, token, name string, patch []byte) error {
	w.patches = append(w.patches, patchCall{token: token, name: name, body: string(patch)})
	var p struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
		Spec     struct {
			AllNodes *bool    `json:"allNodes"`
			Nodes    []string `json:"nodes"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(patch, &p); err != nil {
		return err
	}
	return w.change("patch", token, name, p.Metadata.UID, p.Metadata.ResourceVersion, func(pc *v1alpha1.GPUPoolClass) {
		pc.Annotations = p.Metadata.Annotations
		pc.Spec.AllNodes, pc.Spec.Nodes = p.Spec.AllNodes != nil && *p.Spec.AllNodes, p.Spec.Nodes
	})
}

// Delete keeps the pool, being deleted, as long as it has a finalizer.
func (w *fakePoolWrites) Delete(_ context.Context, token, name string, pre metav1.Preconditions) error {
	return w.change("delete", token, name, *pre.UID, *pre.ResourceVersion, func(pc *v1alpha1.GPUPoolClass) {
		pc.DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)}
		if len(pc.Finalizers) == 0 {
			delete(w.kube.poolClasses, name)
		}
	})
}

// fakePoolInstall is the OpenGPUaaS with an administrator's token.
type fakePoolInstall struct {
	obj *unstructured.Unstructured
	err error
}

func (f *fakePoolInstall) Get(_ context.Context, token string) (*unstructured.Unstructured, error) {
	if token != tokenRoot {
		return nil, apierrors.NewUnauthorized("token")
	}
	return f.obj, f.err
}

func (*fakePoolInstall) Patch(context.Context, string, []byte) error {
	return errors.New("no write here")
}

// judgeReader is what the portal's account reads for the check before a write:
// the lists behind the inventory, the rest from the fake.
type judgeReader struct {
	*fakeKube
	invr *invReader
}

func (r judgeReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := r.invr.List(ctx, list, opts...); err != nil {
		return err
	}
	list.SetResourceVersion("1")
	return nil
}

func poolWrites(s testServer) *fakePoolWrites { return s.srv.poolWriter.user.(*fakePoolWrites) }

const newPoolCard = "SIM-A-80GB"

// newPoolSite is a server without a pool: two cards of newPoolCard on node-a
// and one on node-b, an NVIDIA L4 on node-c, and on node-d a card whose name no
// pool can have. a.example.com was used before.
func newPoolSite(t *testing.T) testServer {
	t.Helper()
	s := newPoolServerWith(t, nil)
	s.invr.classes = map[string]*resourcev1.DeviceClass{}
	s.invr.slices = slices.Concat(partitionedCards(driverA, "node-a", newPoolCard, 2), partitionedCards(driverA, "node-b", newPoolCard, 1),
		partitionedCards(driverA, "node-c", "NVIDIA L4", 1), partitionedCards(driverA, "node-d", modelB, 1))
	return s
}

const newPoolNamed = "sim-a.example.com"

// newPoolForm is the form for every node with newPoolCard, changed by kv; more
// nodes are added, any other field is set.
func newPoolForm(kv ...string) url.Values {
	f := url.Values{formPoolModel: {newPoolCard}, formPoolNodes: {poolNodesAll}, formPoolName: {newPoolNamed}}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i] == formPoolNode {
			f.Add(kv[i], kv[i+1])
		} else {
			f.Set(kv[i], kv[i+1])
		}
	}
	return f
}

// askNewPool posts form, and returns the text of the page, the form that its
// button posts when it is a confirmation, and the status.
func askNewPool(t *testing.T, s testServer, form url.Values) (text string, confirm url.Values, code int) {
	t.Helper()
	return askPool(t, s, routeAdminNewPool, form)
}

func askPool(t *testing.T, s testServer, path string, form url.Values) (text string, confirm url.Values, code int) {
	t.Helper()
	rec := s.adminPost(t, path, "root", form, true)
	body := mainContent(rec.Body.String())
	return textOf(body), hiddenFields(body), rec.Code
}

// adminTwice sends form, and when a confirmation answers, what its button sends.
func (s testServer) adminTwice(t *testing.T, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	rec := s.adminPost(t, path, "root", form, true)
	if body := mainContent(rec.Body.String()); rec.Code == http.StatusOK && hiddenFields(body).Get(fieldConfirm) == confirmYes {
		rec = s.adminPost(t, path, "root", hiddenFields(body), true)
	}
	return rec
}

func TestNewPoolForm(t *testing.T) {
	t.Parallel()
	s := newPoolSite(t)
	page := func(query string) (body, text string) {
		t.Helper()
		rec := s.do("GET", routeAdminNewPool+query, "root")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d\n%s", query, rec.Code, textOf(mainContent(rec.Body.String())))
		}
		body = mainContent(rec.Body.String())
		return body, textOf(body)
	}
	const checked = `name="model" value="` + newPoolCard + `" checked required>`
	body, text := page("?model=" + newPoolCard)
	for _, want := range []string{
		newPoolCard + ", 3 cards on 2 nodes", "NVIDIA L4, 1 card on 1 node", "node-a, 2 cards", "node-b, 1 card", "Every node with this card, also nodes added later",
		"sim-a-80gb." + driverA + " for " + newPoolCard, "A pool cannot have a card with this name.", "Fixed. Once the pool is accepted, no other pool can ever have this name.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if strings.Contains(body, "<script>") {
		t.Error("markup came through")
	}
	if !strings.Contains(body, checked) {
		t.Errorf("the model of the address is not chosen:\n%s", body)
	}
	for _, query := range []string{"", "?model=other", "?model=%3Cscript%3Ealert(1)%3C/script%3E"} {
		if body, _ = page(query); strings.Contains(body, " checked required>") {
			t.Errorf("%q: one of two models is chosen for the administrator", query)
		}
	}
	// The only one there is to choose. A node outside OpenGPUaaS is not there.
	s.invr.unmanaged = []string{"node-c"}
	if body, text = page(""); !strings.Contains(body, checked) || strings.Contains(text, "node-c") || strings.Contains(text, "NVIDIA L4") {
		t.Errorf("a node outside OpenGPUaaS:\n%s", body)
	}
	// A node in a pool says in which, and cannot be ticked.
	c := acceptedPool("other.example.com")
	c.Spec.Model, c.Spec.Nodes, c.Status.Accepted.Nodes = newPoolCard, []string{"node-b"}, []string{"node-b"}
	s.kube.poolClasses[c.Name] = c
	gp := poolObject(c.Name)
	gp.Spec.DisplayName = "Training"
	s.kube.gpuPools = []v1alpha1.GPUPool{gp}
	if body, text = page(""); !strings.Contains(text, "node-b, already in pool Training") || !strings.Contains(body, `name="node" value="node-b" disabled>`) || !strings.Contains(body, `name="node" value="node-a">`) {
		t.Errorf("node-b is in a pool:\n%s", body)
	}
	c.Spec.Nodes, c.Spec.AllNodes, c.Status.Accepted = nil, true, &v1alpha1.PoolClassNodes{AllNodes: true}
	if body, text = page(""); !strings.Contains(text, "Every node with this card is in a pool already.") || !strings.Contains(text, "No card model is left for a new pool.") || strings.Contains(body, " checked required>") {
		t.Errorf("every node is in a pool:\n%s", text)
	}
	delete(s.kube.poolClasses, c.Name)
	// So is one with cards of a pool made by hand.
	s.invr.classes["hand"] = class("hand", driverA)
	setNested(poolInstall(s).obj, []any{"hand"}, "spec", "pools")
	setNested(poolInstall(s).obj, []any{"hand"}, "status", "appliedSpec", "pools")
	if _, text = page(""); !strings.Contains(text, "Every node with this card is in a pool already.") {
		t.Errorf("the cards of a pool made by hand:\n%s", text)
	}
	// All outside, half published, nothing published, and unread.
	s.invr.unmanaged = []string{"node-a", "node-b", "node-c", "node-d"}
	if _, text = page(""); !strings.Contains(text, "Every card that names its model is on a node outside OpenGPUaaS.") {
		t.Errorf("all outside:\n%s", text)
	}
	s.invr.unmanaged, s.invr.slices = nil, s.invr.slices[1:]
	if body, text = page(""); !strings.Contains(text, "The driver is still publishing the cards of node node-a. Try again in a moment.") || strings.Contains(body, "<form method=\"post\" action=\"/admin/new-pool\"") {
		t.Errorf("half published:\n%s", text)
	}
	s.invr.slices = nil
	if _, text = page(""); !strings.Contains(text, "No node publishes GPU cards now. Check the GPU driver, then load this page again.") {
		t.Errorf("nothing published:\n%s", text)
	}
	s.invr.listErr = errors.New("dial secret-host")
	if _, text = page(""); !strings.Contains(text, "cannot be read (no answer). Nothing was changed. Try again.") || strings.Contains(text, "secret-host") {
		t.Errorf("unread:\n%s", text)
	}
}

func poolInstall(s testServer) *fakePoolInstall { return s.srv.poolJudge.install.(*fakePoolInstall) }

// TestNewPoolConfirmation: every line that the administrator decides on, with
// the cards and sizes that the operator's own function counts, and the file.
func TestNewPoolConfirmation(t *testing.T) {
	t.Parallel()
	s := newPoolSite(t)
	rec := s.adminPost(t, routeAdminNewPool, "root", newPoolForm(), true)
	body := mainContent(rec.Body.String())
	text := textOf(body)
	for _, want := range []string{
		"Create pool SIM-A-80GB?",
		"It gives the cards of the model SIM-A-80GB on every node, also nodes added later.",
		"Cards now: 3 on 2 nodes. Sizes now: 12 x 20 GB, 3 x 80 GB. They come from the driver.",
		"The pool starts closed. Nobody can reserve until you open it.",
		"Preparation takes about five minutes (an estimate). New requests and changes in every pool wait a moment meanwhile. What runs is not touched. This page must be loaded again after it.",
		"The operator decides after the write: it also looks for older GPU claims on these cards.",
		"Fixed: the card model, and the technical name sim-a.example.com.",
		"Undo: delete the pool. Its technical name is then lost for ever, unless the pool was never accepted.",
		"Or put this file in Git instead, not both:",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	file, err := pools.PoolClassYAML(pools.NewPoolClass(newPoolNamed, newPoolCard, onAll))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `id="yaml" tabindex="0">`+file) || !strings.Contains(body, `class="btn btn-primary">Create pool<`) || !strings.Contains(body, `<a href="/admin/pools">Cancel</a>`) {
		t.Errorf("no file, a red button, or no way back:\n%s", body)
	}
	if calls := poolWrites(s).calls; len(calls) != 0 {
		t.Errorf("written before the confirmation: %v", calls)
	}
	text, _, _ = askNewPool(t, s, newPoolForm(formPoolNodes, poolNodesChosen, formPoolNode, "node-b", formPoolName, ""))
	for _, want := range []string{"on these nodes only: node-b.", "Cards now: 1 on 1 node. Sizes now: 4 x 20 GB, 1 x 80 GB.", "the technical name sim-a-80gb." + driverA + "."} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	// Every node by its name, however many: "and 3 more" would hide a change.
	s.invr.slices = nil
	form, last := newPoolForm(formPoolNodes, poolNodesChosen), ""
	for i := range 40 {
		last = fmt.Sprintf("node-%02d", i)
		s.invr.slices = append(s.invr.slices, partitionedCards(driverA, last, newPoolCard, 1)...)
		form.Add(formPoolNode, last)
	}
	if text, _, _ = askNewPool(t, s, form); !strings.Contains(text, "node-10, node-11") || !strings.Contains(text, last+".") {
		t.Errorf("not every node is named:\n%s", text)
	}
}

// TestNewPoolWithSettingsThere: settings from Git, or of an earlier try, can
// open the pool by themselves. The confirmation says so.
func TestNewPoolWithSettingsThere(t *testing.T) {
	t.Parallel()
	s := newPoolSite(t)
	gp := openSettings(newPoolNamed, s.clk.Now())
	gp.Spec.DisplayName = "Training"
	s.kube.gpuPools = []v1alpha1.GPUPool{*gp}
	text, confirm, _ := askNewPool(t, s, newPoolForm())
	if !strings.Contains(text, "This pool has settings already, with the name Training. It opens by itself when it is ready.") || strings.Contains(text, "The pool starts closed") {
		t.Errorf("settings that open it:\n%s", text)
	}
	// At what price and for whom it opens: this click is what starts the use.
	for _, want := range []string{"Price now: 1 cost units per GB-hour.", "Access: every team."} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	for what, tc := range map[string]struct {
		change func(testServer)
		want   string
	}{
		"another price":      {func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing[0].CostPerGBHour = "500" }, "Price now: 500 cost units per GB-hour."},
		"the currency alone": {func(s testServer) { s.kube.gpuPools[0].Status.AppliedPricing[0].Currency = "EUR" }, "Changed: Price now: 1 EUR per GB-hour."},
		"a lower price by the API server's clock": {func(s testServer) {
			gp := &s.kube.gpuPools[0]
			lower := gp.Status.AppliedPricing[0]
			lower.CostPerGBHour = "0.5"
			gp.Status.PricingByServerClock = &v1alpha1.PricingByClock{Applied: []v1alpha1.AppliedPriceWeight{lower}}
		}, "Changed: Price now: 0.5 cost units per GB-hour."},
		"a price announced that no slice has": {func(s testServer) {
			gp := &s.kube.gpuPools[0]
			gp.Spec.Pricing = []v1alpha1.PriceWeight{gp.Status.AppliedPricing[0].PriceWeight, {CostPerCardHour: "7", From: metav1.NewTime(time.Date(2099, 1, 2, 0, 0, 0, 0, time.UTC))}}
		}, "It closes on 2 Jan 2099, 00:00 UTC: No price is in force"},
		"a price announced": {func(s testServer) {
			s.kube.gpuPools[0].Spec.Pricing = []v1alpha1.PriceWeight{{CostPerGBHour: "7", From: metav1.NewTime(time.Date(2099, 1, 2, 0, 0, 0, 0, time.UTC))}}
		}, "From 2 Jan 00:00 UTC : 7 cost units per GB-hour."},
		"another factor of a level": {func(s testServer) {
			s.kube.gpuPools[0].Status.AppliedPricing[0].LevelFactors = []v1alpha1.LevelFactor{{Level: "premium", Factor: "0.5"}, {Level: "gold", Factor: "3"}}
		}, "Price now: 1 cost units per GB-hour. Some service levels pay another price: gold x 3, premium x 0.5."},
		"a factor announced": {func(s testServer) {
			s.kube.gpuPools[0].Spec.Pricing = []v1alpha1.PriceWeight{{CostPerGBHour: "7", From: metav1.NewTime(time.Date(2099, 1, 2, 0, 0, 0, 0, time.UTC)), LevelFactors: []v1alpha1.LevelFactor{{Level: "gold", Factor: "3"}}}}
		}, "7 cost units per GB-hour. Some service levels pay another price: gold x 3."},
		"for some teams": {func(s testServer) {
			s.kube.gpuPools[0].Spec.Default = new(false)
			for i := range 12 {
				team := fmt.Sprintf("team-%02d", i)
				s.kube.gpuTeams = append(s.kube.gpuTeams, teamObject(team, team, func(sp *v1alpha1.GPUTeamSpec) {
					sp.Pools = []v1alpha1.TeamPool{{Pool: newPoolNamed, Access: v1alpha1.PoolAccessOn}}
				}))
			}
		}, "Access: these teams: team-00, team-01, team-02, team-03, team-04, team-05, team-06, team-07, team-08, team-09, team-10, team-11."},
		"for a level": {func(s testServer) {
			s.kube.gpuPools[0].Spec.Default, s.kube.gpuPools[0].Spec.Level = new(false), "gold"
		}, "Access: the access level gold and above."},
		"for nobody": {func(s testServer) { s.kube.gpuPools[0].Spec.Default = new(false) }, "Access: no team."},
		"not for one": {func(s testServer) {
			s.kube.gpuTeams = []v1alpha1.GPUTeam{teamObject("team-x", "team-x", func(sp *v1alpha1.GPUTeamSpec) {
				sp.Pools = []v1alpha1.TeamPool{{Pool: newPoolNamed, Access: v1alpha1.PoolAccessOff}}
			})}
		}, "Access: every team except team-x."},
	} {
		s := newPoolSite(t)
		s.kube.gpuPools = []v1alpha1.GPUPool{*gp.DeepCopy()}
		_, confirm, _ := askNewPool(t, s, newPoolForm())
		tc.change(s)
		if text, _, _ := askNewPool(t, s, confirm); !strings.Contains(text, changedSinceMark) || !strings.Contains(text, tc.want) || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s after the look: %v, want %q\n%s", what, poolWrites(s).calls, tc.want, text)
		}
	}
	s.kube.gpuPools[0].Spec.Enabled = nil
	if text, _, _ = askNewPool(t, s, confirm); !strings.Contains(text, changedSinceMark) || !strings.Contains(text, "It stays closed for now: The pool is not switched on.") || len(poolWrites(s).calls) != 0 {
		t.Errorf("the settings changed after the look: %v\n%s", poolWrites(s).calls, text)
	}
	s.kube.listErrs = map[string]error{"*v1alpha1.GPUTeamList": errors.New("no")}
	if text, _, code := askNewPool(t, s, newPoolForm()); code != http.StatusServiceUnavailable || !strings.Contains(text, "Whether this pool has settings already cannot be read now. Nothing was written.") {
		t.Errorf("settings unread: %d\n%s", code, text)
	}
}

// TestNewPoolBadInput: nothing is asked, nothing is written, and the form comes
// back as it was typed.
func TestNewPoolBadInput(t *testing.T) {
	t.Parallel()
	many := newPoolForm(formPoolNodes, poolNodesChosen)
	for i := range maxPoolNodes + 1 {
		many.Add(formPoolNode, fmt.Sprintf("n-%d", i))
	}
	for what, tc := range map[string]struct {
		form url.Values
		want string
	}{
		"no model":              {newPoolForm(formPoolModel, ""), "Choose the card model."},
		"a model nobody has":    {newPoolForm(formPoolModel, "NVIDIA H100"), "No node publishes a card of this model now."},
		"markup":                {newPoolForm(formPoolModel, modelB), "A pool cannot have a card with this name."},
		"no choice of nodes":    {newPoolForm(formPoolNodes, ""), "Choose every node, or only some."},
		"no node":               {newPoolForm(formPoolNodes, poolNodesChosen), "Tick at least one node."},
		"257 nodes":             {many, "A pool names 256 nodes at most."},
		"another model's node":  {newPoolForm(formPoolNodes, poolNodesChosen, formPoolNode, "node-c"), "Node node-c has no card of this model now"},
		"a node nobody has":     {newPoolForm(formPoolNodes, poolNodesChosen, formPoolNode, "<b>x"), "has no card of this model now"},
		"every node, and some":  {newPoolForm(formPoolNode, "node-a"), "You ticked nodes and chose every node. Choose one of the two."},
		"a name with a capital": {newPoolForm(formPoolName, "Sim"), "The technical name holds lower case letters, digits, hyphens and dots only"},
		"a name with a slash":   {newPoolForm(formPoolName, "a/../b"), "The technical name holds lower case letters"},
		"a name too long":       {newPoolForm(formPoolName, strings.Repeat("a", 254)), "The technical name holds lower case letters"},
	} {
		s := newPoolSite(t)
		tc.form.Set(fieldConfirm, confirmYes) // also said at once
		text, _, code := askNewPool(t, s, tc.form)
		if code != http.StatusUnprocessableEntity || !strings.Contains(text, tc.want) || !strings.Contains(text, "Nothing was written.") || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s: %d, writes %v, want %q\n%s", what, code, poolWrites(s).calls, tc.want, text)
		}
	}
	s := newPoolSite(t)
	rec := s.adminPost(t, routeAdminNewPool, "root", newPoolForm(formPoolNodes, poolNodesChosen, formPoolNode, "node-b", formPoolName, "Sim"), true)
	for _, want := range []string{`name="name" value="Sim"`, `value="node-b" checked>`, `value="chosen" checked>`, `value="` + newPoolCard + `" checked required>`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("the form lost %s", want)
		}
	}
}

// TestNewPoolRefusedBeforeTheWrite: what the operator would refuse, and what
// cannot be read, sends nothing, although it was confirmed a moment ago.
func TestNewPoolRefusedBeforeTheWrite(t *testing.T) {
	t.Parallel()
	usedNames := func(n int) string {
		var names []string
		for i := range n {
			names = append(names, fmt.Sprintf(`{"name":"old-%d","uid":"u-%d"}`, i, i))
		}
		return "[" + strings.Join(names, ",") + "]"
	}
	noteUsed := func(names string) func(testServer) {
		return func(s testServer) {
			for _, u := range s.kube.poolGuard {
				a := maps.Clone(u.GetAnnotations())
				a[pools.AnnotationUsedPoolNames] = names
				u.SetAnnotations(a)
			}
		}
	}
	other := func(name, model, node string) *v1alpha1.GPUPoolClass {
		c := acceptedPool(name)
		c.Spec.Model, c.Spec.Nodes, c.Status.Accepted.Nodes = model, []string{node}, []string{node}
		return c
	}
	for what, tc := range map[string]struct {
		change func(testServer)
		code   int
		want   string
	}{
		"a used name":        {noteUsed(`[{"name":"` + newPoolNamed + `","uid":"u"}]`), 422, "was used before"},
		"a pool of the name": {func(s testServer) { s.kube.poolClasses[newPoolNamed] = other(newPoolNamed, "NVIDIA L4", "node-c") }, 422, "A pool with this technical name exists already."},
		"a node in another pool": {func(s testServer) {
			s.kube.poolClasses["o.example.com"] = other("o.example.com", newPoolCard, "node-a")
		}, 422, "node-a"},
		"a DeviceClass of the name": {func(s testServer) { s.invr.classes[newPoolNamed] = class(newPoolNamed, driverB) }, 422, "DeviceClass"},
		"too many names used":       {noteUsed(usedNames(256)), 422, "256"},
		"too many pools": {func(s testServer) {
			for i := range pools.MaxPools {
				name := fmt.Sprintf("p-%d.example.com", i)
				s.kube.poolClasses[name] = other(name, "NVIDIA T4", fmt.Sprintf("x-%d", i))
			}
		}, 422, "pools"},
		"the pools unread": {func(s testServer) {
			s.srv.poolClasses.(*fakePoolList).err = apierrors.NewServiceUnavailable("secret-host")
		}, 503, "The list of the pools cannot be read (ServiceUnavailable)."},
		"the lists unread":                                {func(s testServer) { s.invr.listErr = errors.New("dial secret-host") }, 503, "cannot be read (no answer)."},
		"the time ran out":                                {func(s testServer) { s.invr.listErr = context.DeadlineExceeded }, 503, "Try again."},
		"the nodes outside unread":                        {func(s testServer) { s.invr.nodesErr = errors.New("no") }, 503, "The nodes outside OpenGPUaaS cannot be read"},
		"the used names unread":                           {func(s testServer) { s.kube.poolGuardErr = errors.New("no") }, 503, "The protection of the pools cannot be read"},
		"the protection missing":                          {func(s testServer) { delete(s.kube.poolGuard, "ValidatingAdmissionPolicy") }, 422, "protect"},
		"cards still published":                           {func(s testServer) { s.invr.slices = s.invr.slices[1:] }, 503, "still publishing the cards of node node-a"},
		"the OpenGPUaaS unread":                           {func(s testServer) { poolInstall(s).err = errors.New("no") }, 503, "The OpenGPUaaS cannot be read"},
		"the installation written without its protection": {func(s testServer) { setNested(poolInstall(s).obj, int64(2), "status", "untrustedGeneration") }, 422, "OpenGPUaaS"},
	} {
		s := newPoolSite(t)
		_, form, code := askNewPool(t, s, newPoolForm())
		if code != http.StatusOK || form.Get(fieldConfirm) != confirmYes {
			t.Fatalf("no confirmation: %d", code)
		}
		tc.change(s)
		text, _, code := askNewPool(t, s, form)
		if code != tc.code || !strings.Contains(text, tc.want) || !strings.Contains(text, "Nothing was ") || strings.Contains(text, "secret-host") || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s: %d, writes %v, want %d %q\n%s", what, code, poolWrites(s).calls, tc.code, tc.want, text)
		}
	}
}

// TestNewPoolWrite: one write, and what the page says of every end of it.
func TestNewPoolWrite(t *testing.T) {
	t.Parallel()
	same := func(s testServer) *v1alpha1.GPUPoolClass {
		c := pools.NewPoolClass(newPoolNamed, newPoolCard, onAll)
		c.UID = "uid-other"
		s.kube.poolClasses[newPoolNamed] = c
		return c
	}
	for what, tc := range map[string]struct {
		change      func(testServer, *fakePoolWrites)
		code        int
		flash, page string
	}{
		"done":       {code: 303, flash: "pool-created"},
		"event lost": {change: func(s testServer, _ *fakePoolWrites) { s.srv.kube = noEvents{s.srv.kube} }, code: 303, flash: "pool-created"},
		"the answer lost, and it is there": {change: func(_ testServer, w *fakePoolWrites) { w.err, w.lands = context.DeadlineExceeded, true },
			code: 303, flash: "pool-created"},
		"the answer lost, and it is not there": {change: func(_ testServer, w *fakePoolWrites) { w.err = errors.New("dial secret-host") },
			code: 502, page: "Change not confirmed. Open the page of the pool in a minute before you try again."},
		"another one is quicker with the same": {change: func(s testServer, w *fakePoolWrites) { w.before = func() { same(s) } },
			code: 303, flash: "pool-as-wanted"},
		"another one is quicker with other nodes": {change: func(s testServer, w *fakePoolWrites) {
			w.before = func() { c := same(s); c.Spec.AllNodes, c.Spec.Nodes = false, []string{"node-a"} }
		}, code: 409, page: "A pool with this technical name exists already. Nothing was changed."},
		"made, and deleted at once": {change: func(s testServer, w *fakePoolWrites) {
			w.err, w.lands = context.DeadlineExceeded, true
			w.after = func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = &metav1.Time{Time: s.clk.Now()} }
		}, code: 303},
		"refused by the cluster": {change: func(_ testServer, w *fakePoolWrites) {
			w.err = apierrors.NewForbidden(classGR, newPoolNamed, errors.New("secret-host"))
		}, code: 403, page: "The cluster refused this change with your rights. Nothing was changed."},
		"not valid": {change: func(_ testServer, w *fakePoolWrites) {
			w.err = apierrors.NewInvalid(v1alpha1.GroupVersion.WithKind("GPUPoolClass").GroupKind(), newPoolNamed, nil)
		}, code: 422, page: "The cluster refused these values. Nothing was changed."},
		"too many requests": {change: func(_ testServer, w *fakePoolWrites) { w.err = apierrors.NewTooManyRequests("secret-host", 1) },
			code: 502, page: "The cluster refused this change now. Nothing was changed. Try again."},
		"the session ended": {change: func(_ testServer, w *fakePoolWrites) { w.err = apierrors.NewUnauthorized("x") }, code: 401},
	} {
		s := newPoolSite(t)
		_, form, _ := askNewPool(t, s, newPoolForm())
		w := poolWrites(s)
		if tc.change != nil {
			tc.change(s, w)
		}
		rec := s.adminPost(t, routeAdminNewPool, "root", form, true)
		text, flash := textOf(mainContent(rec.Body.String())), ""
		for _, c := range rec.Result().Cookies() {
			if c.Name == flashCookie {
				flash = c.Value
			}
		}
		if rec.Code != tc.code || flash != tc.flash || !strings.Contains(text, tc.page) || strings.Contains(text, "secret-host") || !slices.Equal(w.calls, []string{"create " + newPoolNamed}) {
			t.Errorf("%s: %d %q, writes %v, want %d %q %q\n%s", what, rec.Code, flash, w.calls, tc.code, tc.flash, tc.page, text)
		}
		if to := rec.Header().Get("Location"); rec.Code == http.StatusSeeOther && to != "/admin/pools/"+newPoolNamed {
			t.Errorf("%s: goes to %s", what, to)
		}
		if events := len(s.kube.recorded); what != "event lost" && (events == 1) != (tc.flash == "pool-created") {
			t.Errorf("%s: %d events", what, events)
		}
	}

	// What is written, and what the trail and the audit say.
	s := newPoolSite(t)
	_, form, _ := askNewPool(t, s, newPoolForm(formPoolNodes, poolNodesChosen, formPoolNode, "node-b", formPoolNode, "node-a", formPoolNode, "node-b", formPoolName, ""))
	name := "sim-a-80gb." + driverA
	if _, _, code := askNewPool(t, s, form); code != http.StatusSeeOther {
		t.Fatalf("not made: %d", code)
	}
	made := s.kube.poolClasses[name]
	if made == nil || made.Spec.Model != newPoolCard || made.Spec.AllNodes || !slices.Equal(made.Spec.Nodes, []string{"node-a", "node-b"}) {
		t.Fatalf("made %+v", made)
	}
	if trail := trailOf(made); len(trail) != 1 || trail[0].By != "root" || trail[0].What != "Pool created" {
		t.Errorf("the trail %+v", trail)
	}
	if ev := s.kube.recorded; len(ev) != 1 || ev[0].Reason != reasonAdminPoolCreated || ev[0].InvolvedObject.Kind != "GPUPoolClass" || ev[0].InvolvedObject.UID != made.UID || !strings.Contains(ev[0].Message, "root") {
		t.Errorf("events %+v", ev)
	}
	// The button pressed twice: the pool of the first press answers.
	if text, _, code := askNewPool(t, s, form); code != http.StatusSeeOther || len(poolWrites(s).calls) != 1 {
		t.Errorf("the second press: %d, writes %v\n%s", code, poolWrites(s).calls, text)
	}
}

// TestNewPoolPressedTwiceAtOnce: of two presses in the same second one creates
// the pool and is recorded, the other finds it.
func TestNewPoolPressedTwiceAtOnce(t *testing.T) {
	t.Parallel()
	s := newPoolSite(t)
	_, form, _ := askNewPool(t, s, newPoolForm())
	at := s.clk.Now()
	s.srv.poolWriter.now = func() time.Time { at = at.Add(time.Millisecond); return at }
	w := poolWrites(s)
	w.before = func() {
		w.before = nil
		if _, _, code := askNewPool(t, s, form); code != http.StatusSeeOther {
			t.Errorf("the quicker press: %d", code)
		}
	}
	rec := s.adminPost(t, routeAdminNewPool, "root", form, true)
	if n := strings.Count(s.logs.String(), `"admin write"`); rec.Code != http.StatusSeeOther || len(s.kube.recorded) != 1 || n != 1 {
		t.Errorf("%d, %d events, %d audit lines", rec.Code, len(s.kube.recorded), n)
	}
}

// slowAudit notes until when the event of a write may take; its reads are slow.
type slowAudit struct {
	Kube
	event time.Time
}

func (k *slowAudit) Get(ctx context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
	return errors.New("slow")
}

func (k *slowAudit) Create(ctx context.Context, _ client.Object, _ ...client.CreateOption) error {
	k.event, _ = ctx.Deadline()
	return errors.New("no")
}

// TestPoolAuditEndsBeforeTheAnswerIsCutOff: what follows a write shares one
// time, and that ends before the listener stops writing.
func TestPoolAuditEndsBeforeTheAnswerIsCutOff(t *testing.T) {
	t.Parallel()
	s := newPoolSite(t)
	for what, tc := range map[string]struct{ used, most time.Duration }{
		"early": {0, poolAuditTimeout},
		"late":  {s.srv.cfg.RequestTimeout + 12*time.Second, WriteTimeout - s.srv.cfg.RequestTimeout - 12*time.Second},
	} {
		k := &slowAudit{Kube: s.kube}
		s.srv.kube = k
		start := time.Now()
		ctx, cancel := context.WithDeadline(t.Context(), start.Add(s.srv.cfg.RequestTimeout-tc.used))
		s.srv.auditPool(ctx, auth.Identity{User: "root"}, "create", newPoolNamed, "", reasonAdminPoolCreated, "Pool created")
		cancel()
		// The half second is for a busy machine: a time that is not shared is longer by the slow look.
		if left := k.event.Sub(start); left <= 0 || left > tc.most+500*time.Millisecond {
			t.Errorf("%s: the event may take until %s after the write, want at most %s", what, left, tc.most)
		}
	}
}

// noEvents is a cluster that takes no event.
type noEvents struct{ Kube }

func (noEvents) Create(context.Context, client.Object, ...client.CreateOption) error {
	return errors.New("no")
}

// TestNewPoolAsksAgain: a fact that changed after the look, a form that was
// changed on the way, and a yes without the look are asked again.
func TestNewPoolAsksAgain(t *testing.T) {
	t.Parallel()
	for what, change := range map[string]func(testServer, url.Values){
		"another card": func(s testServer, _ url.Values) {
			s.invr.slices = append(s.invr.slices, partitionedCards(driverA, "node-e", newPoolCard, 1)...)
		},
		"other nodes":           func(_ testServer, f url.Values) { f.Set(formPoolNodes, poolNodesChosen); f.Add(formPoolNode, "node-a") },
		"another name":          func(_ testServer, f url.Values) { f.Set(formPoolName, "x.example.com") },
		"another model":         func(_ testServer, f url.Values) { f.Set(formPoolModel, "NVIDIA L4") },
		"yes without the lines": func(_ testServer, f url.Values) { f.Del(fieldSeen) },
	} {
		s := newPoolSite(t)
		_, form, _ := askNewPool(t, s, newPoolForm())
		change(s, form)
		text, again, code := askNewPool(t, s, form)
		if code != http.StatusOK || !strings.Contains(text, changedSinceMark) || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s: %d, writes %v\n%s", what, code, poolWrites(s).calls, text)
		}
		if _, _, code := askNewPool(t, s, again); code != http.StatusSeeOther {
			t.Errorf("%s: the second look cannot be confirmed: %d", what, code)
		}
	}
	s := newPoolSite(t)
	if text, _, code := askNewPool(t, s, newPoolForm(fieldConfirm, confirmYes)); code != http.StatusOK || !strings.Contains(text, "Create pool SIM-A-80GB?") || len(poolWrites(s).calls) != 0 {
		t.Errorf("a yes that nothing was shown for: %d, writes %v", code, poolWrites(s).calls)
	}
}

// TestNewPoolGuards: the rights are asked again at the button, the protection
// of the pools must see a creation, and nothing is sent otherwise.
func TestNewPoolGuards(t *testing.T) {
	t.Parallel()
	guard := func(kind string, value any, path ...string) func(testServer) {
		return func(s testServer) { setNested(s.kube.poolGuard[kind], value, path...) }
	}
	rule := func(resource string, ops ...any) any {
		return []any{map[string]any{"apiGroups": []any{"opengpuaas.io"}, "apiVersions": []any{"*"}, "operations": ops, "resources": []any{resource}}}
	}
	const policy, binding = "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"
	for what, tc := range map[string]struct {
		change func(testServer)
		code   int
	}{
		"no cluster administrator any more":      {func(s testServer) { revokeAll(s, poolManagerRules[0]) }, 403},
		"the right to create is gone":            {func(s testServer) { revokeAll(s, poolManagerRules[2]) }, 403},
		"the marker is gone":                     {func(s testServer) { revokeAll(s, poolManagerRules[3]) }, 403},
		"the reviews fail":                       {func(s testServer) { s.sar.mu.Lock(); s.sar.failNamespaces = []string{""}; s.sar.mu.Unlock() }, 503},
		"the protection does not see a creation": {guard(policy, rule("gpupoolclasses", "UPDATE", "DELETE"), "spec", "matchConstraints", "resourceRules"), 503},
		"the protection is of another kind":      {guard(policy, rule("gpupools", "*"), "spec", "matchConstraints", "resourceRules"), 503},
		"the protection only warns":              {guard(binding, []any{"Warn"}, "spec", "validationActions"), 503},
		"the binding is of another policy":       {guard(binding, "other", "spec", "policyName"), 503},
	} {
		s := newPoolSite(t)
		_, form, _ := askNewPool(t, s, newPoolForm())
		tc.change(s)
		if text, _, code := askNewPool(t, s, form); code != tc.code || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s: %d, want %d, writes %v\n%s", what, code, tc.code, poolWrites(s).calls, text)
		}
	}
	// A session from before the pools, and one without a token.
	for what, tc := range map[string]struct {
		scopes, token, want string
	}{
		"an old session": {auth.DefaultRequiredScopes, tokenRoot, "Sign out and sign in again to create a pool, change its nodes or delete it."},
		"no token":       {auth.PoolScopes, "", ""},
	} {
		s := newPoolSite(t)
		_, form, _ := askNewPool(t, s, newPoolForm())
		id := auth.Identity{User: "root", Groups: []string{"portal-admins"}, Extra: map[string][]string{"scopes.authorization.openshift.io": auth.ParseScopes(tc.scopes)}}
		r := httptest.NewRequest(http.MethodPost, routeAdminNewPool, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if tc.token != "" {
			r.Header.Set(auth.DefaultTokenHeader, tc.token)
		}
		rec := httptest.NewRecorder()
		s.srv.handleNewPool(rec, r.WithContext(auth.WithIdentity(r.Context(), id)), id, freshView{checker: s.srv.checker, namespaces: s.srv.namespaces})
		if rec.Code < 400 || !strings.Contains(textOf(rec.Body.String()), tc.want) || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s: %d, writes %v\n%s", what, rec.Code, poolWrites(s).calls, textOf(rec.Body.String()))
		}
	}
	// The form itself: for who may create, and nobody else learns of it.
	s := newPoolSite(t)
	for _, user := range []string{"alice", "mallory"} {
		if rec := s.do("GET", routeAdminNewPool, user); !isNotFoundPage(rec) {
			t.Errorf("%s: %d", user, rec.Code)
		}
		if rec := s.adminPost(t, routeAdminNewPool, user, newPoolForm(fieldConfirm, confirmYes), true); !isNotFoundPage(rec) || len(poolWrites(s).calls) != 0 {
			t.Errorf("%s creates: %d", user, rec.Code)
		}
	}
	revokeAll(s, poolManagerRules[2])
	if rec := s.do("GET", routeAdminNewPool, "root"); rec.Code != http.StatusForbidden || !strings.Contains(textOf(rec.Body.String()), "Only a cluster administrator creates a pool, changes its nodes or deletes it.") {
		t.Errorf("without the right to create: %d", rec.Code)
	}
	// Without managed pools there is no such address.
	if rec := newAdminServer(t).do("GET", routeAdminNewPool, "root"); rec.Code != http.StatusNotFound {
		t.Errorf("an installation with Kustomize: %d", rec.Code)
	}
}

// TestPoolProtectionIsTheOperatorsPolicy: the policy that the operator writes
// passes the check before each of the three writes, and nothing less.
func TestPoolProtectionIsTheOperatorsPolicy(t *testing.T) {
	t.Parallel()
	s := newPoolSite(t)
	for _, op := range []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete} {
		if err := s.srv.poolProtection(t.Context(), op); err != nil {
			t.Errorf("%s: %v", op, err)
		}
	}
	delete(s.kube.poolGuard, "ValidatingAdmissionPolicyBinding")
	if err := s.srv.poolProtection(t.Context(), admissionregistrationv1.Create); err == nil {
		t.Error("it passes without its binding")
	}
}

// TestPoolErrorsHaveTheirOwnSentence: every end of a write that the writer
// knows has a sentence of the page, or leads to the page of the pool. The error
// itself is only logged.
func TestPoolErrorsHaveTheirOwnSentence(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "poolclass_client.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	ast.Inspect(f, func(n ast.Node) bool {
		if v, ok := n.(*ast.ValueSpec); ok {
			for _, id := range v.Names {
				if strings.HasPrefix(id.Name, "ErrPool") {
					names = append(names, id.Name)
				}
			}
		}
		return true
	})
	all := map[string]error{"ErrPoolNotConfirmed": ErrPoolNotConfirmed, "ErrPoolMoving": ErrPoolMoving, "ErrPoolChanged": ErrPoolChanged, "ErrPoolBeingDeleted": ErrPoolBeingDeleted,
		"ErrPoolUnreadable": ErrPoolUnreadable, "ErrPoolGone": ErrPoolGone, "ErrPoolExists": ErrPoolExists, "ErrPoolAsWanted": ErrPoolAsWanted}
	if !slices.Equal(slices.Sorted(slices.Values(names)), slices.Sorted(maps.Keys(all))) {
		t.Fatalf("the errors are %v", names)
	}
	seen := map[string]string{}
	for _, name := range names {
		s := newPoolSite(t)
		rec := httptest.NewRecorder()
		if s.srv.poolWritten(rec, httptest.NewRequest(http.MethodPost, routeAdminNewPool, nil), auth.Identity{User: "root"}, "x.example.com", fmt.Errorf("%w: dial secret-host", all[name])) {
			t.Errorf("%s passes for done", name)
		}
		if !strings.Contains(s.logs.String(), "secret-host") || strings.Contains(rec.Body.String(), "secret-host") {
			t.Errorf("%s: the cause is on the page, or not in the log", name)
		}
		if rec.Code == http.StatusSeeOther {
			if name != "ErrPoolAsWanted" && name != "ErrPoolBeingDeleted" {
				t.Errorf("%s says nothing", name)
			}
			continue
		}
		text := textOf(mainContent(rec.Body.String()))
		if other := seen[text]; other != "" || rec.Code < 400 || !strings.Contains(rec.Body.String(), `href="/admin/pools/x.example.com"`) {
			t.Errorf("%s: %d, the same as %q, or no way to the pool: %s", name, rec.Code, other, text)
		}
		seen[text] = name
	}
}

// TestPoolsPageOffersACreation: the button and the link of each model, for who
// may.
func TestPoolsPageOffersACreation(t *testing.T) {
	t.Parallel()
	s := newPoolSite(t)
	_, _, body := poolLines(t, s)
	if !strings.Contains(body, `<a class="btn btn-primary" href="/admin/new-pool">Create a pool</a>`) || !strings.Contains(body, `<a href="/admin/new-pool?model=NVIDIA%20L4">Create a pool for NVIDIA L4</a>`) {
		t.Errorf("no way to create one:\n%s", body)
	}
	revokeAll(s, poolManagerRules[0])
	if _, _, body = poolLines(t, s); strings.Contains(body, routeAdminNewPool) {
		t.Error("offered to who may not")
	}
}

// TestNewPoolLimitsAreTheKinds: what the form refuses is what the kind does.
func TestNewPoolLimitsAreTheKinds(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../api/v1alpha1/gpupoolclass_types.go")
	if err != nil {
		t.Fatal(err)
	}
	_, spec, _ := strings.Cut(string(b), "type GPUPoolClassSpec struct {")
	spec, _, _ = strings.Cut(spec, "\n}")
	for _, want := range []string{fmt.Sprintf("MaxLength=%d\n", maxPoolModel), "Pattern=`" + poolModelPattern.String() + "`\n", fmt.Sprintf("MaxItems=%d\n", maxPoolNodes)} {
		if !strings.Contains(spec, "validation:"+want) {
			t.Errorf("the kind has no %q", want)
		}
	}
}
