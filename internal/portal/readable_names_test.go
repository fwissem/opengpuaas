package portal

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Readable names: the pages and the inventory API name pools and devices as
// the Catalog does, and keep the raw names reachable (a details element on a
// page; name, and the card attribute, in the API).

func containsAll(t *testing.T, what, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("%s lacks %q", what, want)
		}
	}
}

func TestInventoryViewReadableNames(t *testing.T) {
	t.Parallel()
	r := newInvReader()
	inv, _ := newInventory(t, r)
	v, err := inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	a := poolNamed(t, v, "pool-a")
	if a.ReadableName != "SIM-A-80GB 80 GB" || a.Name != "pool-a" {
		t.Errorf("pool-a: readableName %q, name %q", a.ReadableName, a.Name)
	}
	if b := poolNamed(t, v, "pool-b"); b.ReadableName != modelB+" 80 GB" {
		t.Errorf("pool-b readableName %q", b.ReadableName)
	}
	// Both cards sit on node-a, so the attribute orders them.
	if n0, n1 := cardNamed(t, a, "GPU-0").Number, cardNamed(t, a, "GPU-1").Number; n0 != 1 || n1 != 2 {
		t.Errorf("card numbers %d and %d, want 1 and 2", n0, n1)
	}

	// The display name of the GPUPool replaces the computed name.
	r.gpuPools = append(r.gpuPools[:0], gpuPool("pool-a", true, "20Gi", "80Gi"))
	r.gpuPools[0].Spec.DisplayName = "Sim A"
	inv, _ = newInventory(t, r)
	v, err = inv.View(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := poolNamed(t, v, "pool-a").ReadableName; got != "Sim A" {
		t.Errorf("with a display name: %q", got)
	}
	// A pool whose class is missing is still named: by its display name, or
	// by its place in the list (F15 c: never by its DeviceClass).
	delete(r.classes, "pool-b")
	inv, _ = newInventory(t, r)
	if v, err = inv.View(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if b := poolNamed(t, v, "pool-b"); b.Problem == "" || b.ReadableName != "GPU pool 2" {
		t.Errorf("pool with no class: %+v", b)
	}
}

func TestInventoryAPIReadableNames(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	rec := s.do("GET", "/api/v1/inventory", "alice")
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	var v struct {
		Pools []struct {
			Name, ReadableName string
			Cards              []struct {
				Attribute string
				Number    int
			}
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	p := v.Pools[0]
	if p.Name != "pool-a" || p.ReadableName != "SIM-A-80GB 80 GB" || len(p.Cards) != 2 || p.Cards[0].Number != 1 || p.Cards[1].Number != 2 || p.Cards[0].Attribute != "GPU-0" {
		t.Errorf("pool-a in the API: %+v", p)
	}
	containsAll(t, "the API body", rec.Body.String(), `"name":"pool-a"`, `"readableName":"SIM-A-80GB 80 GB"`, `"number":1`)
}

func TestInventoryPageReadableNames(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/inventory", "alice").Body.String()
	containsAll(t, "the inventory page", body,
		// The size said once (decision 37); the API keeps the computed name.
		"<h2>SIM-A 80"+nb+"GB</h2>",
		"<h2>&lt;script&gt;alert(1)&lt;/script&gt; 80"+nb+"GB</h2>",
		"<strong>Card 1</strong>", "<strong>Card 2</strong>",
		// The versions stay in a details element (F9 wording F19).
		"<summary>Driver and CUDA versions</summary>",
	)
	// The raw names and the MIG mode are an administrator's only (F15 c, Q2).
	for _, raw := range []string{"<code>SIM-A-80GB</code>", "<code>GPU-0</code>", "<code>GPU-1</code>", "MIG"} {
		if strings.Contains(mainContent(body), raw) {
			t.Errorf("a user's inventory page shows %q", raw)
		}
	}
	admin := newAdminServer(t).do("GET", "/inventory", "root").Body.String()
	containsAll(t, "an administrator's inventory page", admin,
		"<summary>Driver and CUDA versions</summary>", "<dt>MIG mode</dt>", "<code>SIM-A-80GB</code>", "<code>GPU-0</code>", "<code>GPU-1</code>")
	// The journeys find a pool's section by its identity, an attribute the
	// page does not show (U-full-pool).
	containsAll(t, "the inventory page", body, `<div class="card-title" id="pool-pool-a">`, `<div class="card-title" id="pool-pool-b">`)
	// F15 c: never the DeviceClass for a user, not even in the fold.
	if strings.Contains(body, "<h2>pool-a</h2>") || strings.Contains(body, "<code>pool-a</code>") || strings.Contains(body, "<code>pool-b</code>") {
		t.Error("the inventory page shows a raw pool name")
	}
	// No node name for an ordinary user.
	if strings.Contains(body, "node-a") {
		t.Error("the inventory page names a node")
	}
}

func TestNamespacesPageReadableNames(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	a := reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Status.ResourcePool = "node-a"
	s.kube.put(a)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	containsAll(t, "My reservations", body,
		"SIM-A-80GB #1, 20 GB slice", "SIM-A 80"+nb+"GB",
		"<details>", "<code>card-0-part-1</code>", "<code>GPU-0</code>",
		"<dt>Model</dt><dd><code>SIM-A-80GB</code></dd>",
	)
	if strings.Contains(body, "node-a") {
		t.Error("My reservations names the node")
	}
	if strings.Contains(body, "<code>pool-a</code>") {
		t.Error("My reservations shows the DeviceClass (F15 c)")
	}
	var v NamespaceView
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || len(v.Assignments) != 1 {
		t.Fatalf("API: %v %s", err, rec.Body.String())
	}
	if got := v.Assignments[0]; got.ReadableDevice != "SIM-A-80GB #1, 20 GB slice" || got.Device != "card-0-part-1" {
		t.Errorf("assignment in the API: readableDevice %q, device %q", got.ReadableDevice, got.Device)
	}
}

// The stored status.readableDevice is shown when the inventory cannot name
// the device (the class is gone), and the raw device when there is neither.
func TestNamespacesPageReadableDeviceFallback(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	a := reservedAssignment("team-b", "long", now.Add(-time.Hour), now.Add(23*time.Hour))
	a.Status.ReadableDevice = "Stored name #7, 20 GB slice"
	a.Status.Device = "gone-device"
	s.kube.put(a)
	body := s.do("GET", "/namespaces", "alice").Body.String()
	containsAll(t, "My reservations", body, "Stored name #7, 20 GB slice", "<code>gone-device</code>")
	b := reservedAssignment("team-b", "bare", now.Add(-time.Hour), now.Add(23*time.Hour))
	b.Status.Device = "other-gone-device"
	s.kube.put(b)
	containsAll(t, "My reservations", s.do("GET", "/namespaces", "alice").Body.String(), "<code>other-gone-device</code>", "other-gone-device <span")
}

func TestAdminPagesReadableNames(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	a := reservedAssignment("team-a", "first", now.Add(-time.Hour), now.Add(5*time.Hour))
	a.Status.ResourcePool = "node-a"
	s.kube.put(a)
	body := s.do("GET", "/admin", "root").Body.String()
	containsAll(t, "the Admin page", body, "SIM-A-80GB #1, 20 GB slice", `<tr class="detail" id="detail-team-a/first">`, "<code>card-0-part-1</code>", "<code>GPU-0</code>", "<code>pool-a</code>", "<code>node-a</code>")

	// Fragmentation: the pool title, the card number, the holder's device.
	for _, g := range s.srv.inventory.reader.(*invReader).assignments {
		g.Name = "frag-" + g.Name
		s.kube.put(&g)
	}
	whole := reservedAssignment("team-a", "whole", now.Add(-time.Hour), now.Add(5*time.Hour))
	whole.Spec.Memory, whole.Status.Device, whole.Status.ResourcePool = sliceOf("80Gi"), "card-1-full", "node-a"
	s.kube.put(whole)
	body = s.do("GET", "/admin/pools", "root").Body.String()
	containsAll(t, "the fragmentation page", body, "SIM-A 80"+nb+"GB", "<strong>Card 1</strong>", "<strong>Card 2</strong>", "SIM-A-80GB #1, 20 GB slice", "SIM-A-80GB #2, whole card", "<code>card-0-part-0</code>", "<code>pool-a</code>", "<code>GPU-0</code>")
}

func TestAssignPageReadableNames(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	body := s.do("GET", "/assign?namespace=team-b&pool=pool-a", "alice").Body.String()
	containsAll(t, "the Assign form", body,
		`<option value="pool-a/20Gi" selected>SIM-A 80`+nb+`GB - 20`+nb+`GB slice - `, "Namespace <strong>team-b</strong>")
	// F15 c: the class name is in the row's value only, never shown.
	if strings.Contains(body, "<code>pool-a</code>") {
		t.Error("the Assign form shows the DeviceClass")
	}
}

// One request builds the catalog once: a failing inventory is warned about
// once, however many namespaces the page shows.
func TestNamespacesPageWarnsOnceWithoutInventory(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	s.srv.inventory.reader.(*invReader).listErr = errTest
	if rec := s.do("GET", "/namespaces", "alice"); rec.Code != 200 {
		t.Fatalf("GET /namespaces: %d", rec.Code)
	}
	if n := strings.Count(s.logs.String(), "inventory unavailable"); n != 1 {
		t.Errorf("%d inventory warnings for one request, want 1\n%s", n, s.logs.String())
	}
}

// Real DeviceClass names (F15 c): the fixture pools renamed as a cluster
// names them, and a third pool whose cards never showed, so that it has no
// model and no display name.
const (
	realPoolA = "a100-80gb.example.com"
	realPoolB = "nvidia-b.gpu.nvidia.com"
	realPoolC = "mig-c.example.com"
)

// realNames are the words no page may show outside the admin technical fold.
var realNames = []string{".example.com", "gpu.nvidia.com"}

// newRealNamesServer is newAdminServer with the pools named as real
// DeviceClasses, a reservation on each pool, one waiting, a Lifetime request
// and a team limit, so that every sentence naming a pool shows.
func newRealNamesServer(t *testing.T) testServer {
	t.Helper()
	s := newAdminServer(t)
	rename := strings.NewReplacer("pool-a", realPoolA, "pool-b", realPoolB)
	r := s.invr
	r.mu.Lock()
	r.classes = map[string]*resourcev1.DeviceClass{
		realPoolA: class(realPoolA, driverA), realPoolB: class(realPoolB, driverB),
		realPoolC: class(realPoolC, "gpu-c.example.com"),
	}
	for i := range r.assignments {
		r.assignments[i].Spec.Pool = rename.Replace(r.assignments[i].Spec.Pool)
	}
	for i := range r.gpuPools {
		r.gpuPools[i].Name = rename.Replace(r.gpuPools[i].Name)
		r.gpuPools[i].Spec.DeviceClassName = r.gpuPools[i].Name
		q := qty("40Gi")
		r.gpuPools[i].Spec.TeamQuota = &q
	}
	r.mu.Unlock()
	s.kube.mu.Lock()
	s.kube.params.Data["pools"] = strings.Join([]string{realPoolA, realPoolB, realPoolC}, ",")
	s.kube.mu.Unlock()

	cfg := s.srv.cfg
	cfg.Pools = []string{realPoolA, realPoolB, realPoolC}
	inv := NewInventory(r, cfg, s.srv.log, s.clk.Now)
	srv, err := NewServer(cfg, s.srv.authn, s.srv.checker, s.srv.namespaces, s.srv.csrf, inv, s.kube, s.srv.log)
	if err != nil {
		t.Fatal(err)
	}
	srv.now = s.clk.Now
	s.srv, s.handler = srv, srv.Handler()

	now := s.clk.Now()
	held := reservedAssignment("team-b", "held", now.Add(-time.Hour), now.Add(23*time.Hour))
	held.Spec.Pool = realPoolA
	s.kube.put(held)
	waiting := waitingAssignment(s, "waits", 2, 3)
	waiting.Spec.Pool = realPoolB
	for i := range waiting.Status.Conditions {
		waiting.Status.Conditions[i].Message = rename.Replace(waiting.Status.Conditions[i].Message)
	}
	s.kube.put(waiting)
	none := reservedAssignment("team-b", "nocard", now.Add(-time.Hour), now.Add(23*time.Hour))
	none.Spec.Pool, none.Status = realPoolC, v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending}
	s.kube.put(none)
	life := waitingLifetimeRequest(s, "team-b", "forever")
	life.Spec.Pool = realPoolA
	s.kube.put(life)
	// An approved Lifetime held by another rule: the controller's words.
	approved := lifetimeRequest(s, "approved", &v1alpha1.Approval{Decision: v1alpha1.DecisionApproved, By: "root"}, v1alpha1.ReasonPoolNotOpen)
	approved.Spec.Pool = realPoolA
	approved.Status.Conditions[len(approved.Status.Conditions)-1].Message = "approved, but pool " + realPoolA +
		" is not open to team team-b (no grant): it runs as Timed until its expiry and becomes Lifetime once the rule allows it"
	s.kube.put(approved)
	// A request the pool's mode refuses: the controller's words in the
	// admin Problem.
	mismatch := reservedAssignment("team-b", "mismatch", now.Add(-time.Hour), now.Add(23*time.Hour))
	mismatch.Spec.Pool = realPoolB
	mismatch.Status = v1alpha1.GPUReservationStatus{Phase: v1alpha1.PhasePending, Conditions: []metav1.Condition{{
		Type: v1alpha1.ConditionReserved, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonMIGModeMismatch,
		Message: "pool " + realPoolB + " publishes whole cards, not MIG slices"}}}
	s.kube.put(mismatch)
	// A reservation whose device the inventory does not know: the stored
	// readable device, a duration hold and a maintenance in the
	// controller's words.
	stale := reservedAssignment("team-b", "stale", now.Add(-time.Hour), now.Add(23*time.Hour))
	stale.Spec.Pool, stale.Status.Device, stale.Status.ReadableDevice = realPoolC, "gone-device", realPoolC+" #1, 20 GB slice"
	stale.Status.Conditions = append(stale.Status.Conditions,
		metav1.Condition{Type: v1alpha1.ConditionDurationAllowed, Status: metav1.ConditionFalse, Reason: "OverMaximum",
			Message: "the maximum of pool " + realPoolC + " is lower"},
		metav1.Condition{Type: v1alpha1.ConditionMaintenance, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonMaintenanceScheduled,
			Message: "the card of pool " + realPoolC + " goes into maintenance"})
	s.kube.put(stale)
	// The history: the controller's words and a pool's event name the class.
	s.kube.mu.Lock()
	s.kube.events = append(s.kube.events,
		assignmentEvent("team-b", "waits", "NoCapacity", "No free 20Gi device in pool "+realPoolB+" (4 of 4 in use)", now),
		poolEvent("default", kindGPUPool, realPoolB, "AdminPoolSaved", eventComponent, now))
	s.kube.mu.Unlock()
	return s
}

// outsideTechFold is body without its admin technical folds, the
// <details class="tech"> elements (nested details included).
func outsideTechFold(body string) string {
	const open = `<details class="tech"`
	var b strings.Builder
	for {
		i := strings.Index(body, open)
		if i < 0 {
			b.WriteString(body)
			return b.String()
		}
		b.WriteString(body[:i])
		rest, depth := body[i+len(open):], 1
		for depth > 0 {
			o, c := strings.Index(rest, "<details"), strings.Index(rest, "</details>")
			switch {
			case c < 0:
				return b.String()
			case o >= 0 && o < c:
				depth++
				rest = rest[o+len("<details"):]
			default:
				depth--
				rest = rest[c+len("</details>"):]
			}
		}
		body = rest
	}
}

// shownAttribute matches the attributes a browser shows or reads aloud.
var shownAttribute = regexp.MustCompile(`\s(?:title|aria-label|alt|placeholder)="([^"]*)"`)

// visibleText is what a page shows: its text and its shown attributes. The
// other attributes (a form value, an id, a link) carry the pool's identity
// and stay.
func visibleText(body string) string {
	var b strings.Builder
	for {
		i := strings.IndexByte(body, '<')
		if i < 0 {
			b.WriteString(body)
			return b.String()
		}
		b.WriteString(body[:i])
		j := strings.IndexByte(body[i:], '>')
		if j < 0 {
			return b.String()
		}
		for _, m := range shownAttribute.FindAllStringSubmatch(body[i:i+j], -1) {
			b.WriteString(" " + m[1] + " ")
		}
		b.WriteString(" ")
		body = body[i+j+1:]
	}
}

// realNamePages are the pages to scan: every page route, its path values
// filled with the fixture's objects, and the pages a pool or a reservation
// opens.
func realNamePages(s testServer) []string {
	fill := strings.NewReplacer("{namespace}", "team-b", "{name}", "held", "{team}", "team-b", "{pool}", realPoolA, "{node}", "node-a", "{card}", firstCardKey(s))
	var paths []string
	for p := range s.srv.api {
		// The guides are the reference for oc and the installation, where a
		// DeviceClass name is what one types; their rewrite is the guide
		// split of F15 g (docs/follow-ups.md).
		if !strings.HasPrefix(p, "/api/") && p != routeHelp && p != routeAdminGuide {
			paths = append(paths, fill.Replace(p))
		}
	}
	for _, p := range []string{realPoolA, realPoolB, realPoolC} {
		paths = append(paths, "/assign?namespace=team-b&pool="+url.QueryEscape(p))
	}
	return append(paths, "/assign?namespace=team-b", "/assign?namespace=team-b&mode=pick",
		"/namespaces/team-b/assignments/waits/release", "/admin/assignments/team-b/forever/lifetime",
		"/admin/assignments/team-b/waits/delete", "/admin/assignments/team-b/held/reclaim")
}

// TestReservationsAPIKeepsTheControllersWords (decision 92): the pages say a
// pool's title, the API's message stays the controller's own text, class
// name included.
func TestReservationsAPIKeepsTheControllersWords(t *testing.T) {
	t.Parallel()
	s := newRealNamesServer(t)
	var v NamespaceView
	rec := s.do("GET", "/api/v1/namespaces/team-b/assignments", "alice")
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("API: %v %s", err, rec.Body.String())
	}
	for _, a := range v.Assignments {
		if a.Name == "waits" {
			if !strings.Contains(a.Message, "in pool "+realPoolB) {
				t.Errorf("message %q, want the controller's words with %s", a.Message, realPoolB)
			}
			return
		}
	}
	t.Fatalf("no reservation waits in %s", rec.Body.String())
}

// TestNoClassNameOnAnyPage (F15 c): no user page shows a DeviceClass or a
// driver name; an admin page shows them only inside its technical fold.
func TestNoClassNameOnAnyPage(t *testing.T) {
	t.Parallel()
	s := newRealNamesServer(t)
	// The pages that do not answer 200, each for a known reason: a page
	// that stops answering leaves the scan only by changing this list.
	notScanned := map[string]int{
		"/ as alice": 303, "/ as root": 303, // to the inventory
		// Aliases of other pages.
		"/admin/billing as root": 303, "/admin/fragmentation as root": 303, "/admin/namespaces as root": 303,
		"/admin/overview as root": 303, "/admin/teams as root": 303,
		// Confirmations that need their form or the node's labels.
		"/admin/nodes/node-a/managed as root": 503, "/admin/settings/mig as root": 400, "/admin/settings/preview as root": 400,
		// root edits no namespace of team-b.
		"/namespaces/team-b/assignments/held/release as root": 404, "/namespaces/team-b/assignments/waits/release as root": 404,
	}
	scanned := map[string]int{}
	for _, user := range []string{"alice", "root"} {
		for _, path := range realNamePages(s) {
			rec := s.do("GET", path, user)
			if rec.Code != 200 {
				// Every Admin route answers 404 to a user.
				userRefused := user == "alice" && isAdminPath(path) && rec.Code == 404
				if want, known := notScanned[path+" as "+user]; !userRefused && (!known || rec.Code != want) {
					t.Errorf("%s as %s: %d, not scanned", path, user, rec.Code)
				}
				continue
			}
			scanned[user]++
			body := rec.Body.String()
			// The same oc examples as in the complete manuals legitimately
			// name DeviceClasses. Keep checking the entire topic shell and
			// navigation, removing only the exact embedded article once.
			topic := userTopics()[path]
			if topic == nil {
				topic = adminTopics()[path]
			}
			if topic != nil {
				article := string(topic.Body)
				if article == "" || strings.Count(body, article) != 1 {
					t.Fatalf("%s as %s: expected exactly one embedded guide article", path, user)
				}
				body = strings.Replace(body, article, "", 1)
			}
			if user == "root" {
				body = outsideTechFold(body)
			}
			body = visibleText(body)
			for _, name := range realNames {
				for i, from := 0, 0; ; from = i + len(name) {
					if i = strings.Index(body[from:], name); i < 0 {
						break
					}
					i += from
					t.Errorf("%s as %s shows %q: ...%s...", path, user, name, strings.Join(strings.Fields(body[max(0, i-150):min(len(body), i+80)]), " "))
				}
			}
		}
	}
	t.Logf("pages scanned: %v", scanned)
	if scanned["alice"] < 12 || scanned["root"] < 25 {
		t.Errorf("pages scanned %v, want at least 12 as alice and 25 as root", scanned)
	}
}
