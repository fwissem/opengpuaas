package portal

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/internal/auth"
)

// The confirmation of a change whose lines are facts: it goes on only with
// what the administrator read.

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([^"]*)" value="([^"]*)">`)

// poolFacts is a confirmation with facts of the pool with this UID and
// generation.
func poolFacts(uid string, generation int64, lines ...string) change {
	return change{
		title: "Change the nodes of pool Training?", verb: "Change the nodes", undo: "It can be undone: set the nodes back.",
		effects: lines, back: "/admin/pools/training", facts: true, seen: ConfirmedPool{UID: types.UID(uid), Generation: generation},
	}
}

// askChange posts form for c and returns the page, and whether the write may
// go on.
func askChange(t *testing.T, s testServer, form url.Values, c change) (string, bool) {
	t.Helper()
	page, ok := askChangePage(t, s, form, c)
	return mainContent(page), ok
}

// askChangePage is askChange with the whole page.
func askChangePage(t *testing.T, s testServer, form url.Values, c change) (string, bool) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/admin/pools/training/nodes", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := r.ParseForm(); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	ok := s.srv.confirmChange(rec, r, auth.Identity{User: "root"}, c)
	if ok == (rec.Body.Len() != 0) {
		t.Fatalf("goes on %v with a page of %d bytes", ok, rec.Body.Len())
	}
	return rec.Body.String(), ok
}

// changedConfirmation is the page that asks again because a line is new.
func changedConfirmation(t *testing.T, s testServer) string {
	t.Helper()
	c := poolFacts("uid-1", 4, "Added: node-c (2 cards).")
	first, _ := askChange(t, s, url.Values{"node": {"node-c"}}, c)
	c.effects = append(c.effects, "Removed: node-a. 3 reservations run there.")
	c.plain, c.yaml = true, "apiVersion: opengpuaas.io/v1alpha1\nkind: GPUPoolClass\n"
	page, _ := askChangePage(t, s, hiddenFields(first), c)
	return page
}

// hiddenFields is the form that a confirmation page posts, without its CSRF
// token.
func hiddenFields(page string) url.Values {
	out := url.Values{}
	for _, m := range hiddenField.FindAllStringSubmatch(page, -1) {
		if m[1] != auth.CSRFFieldName {
			out.Add(m[1], m[2])
		}
	}
	return out
}

const changedSinceMark = "This changed since you looked"

func TestConfirmChangeAsksAgainWhenAFactChanged(t *testing.T) {
	t.Parallel()
	seen := poolFacts("uid-1", 4, "Added: node-c.", "Removed: node-a. 2 reservations run there.")
	for name, tc := range map[string]struct {
		now    change
		goesOn bool
		marked []string
	}{
		"nothing moved":           {now: seen, goesOn: true},
		"only the order":          {now: poolFacts("uid-1", 4, "Removed: node-a. 2 reservations run there.", "Added: node-c."), goesOn: true},
		"a line says other":       {now: poolFacts("uid-1", 4, "Added: node-c.", "Removed: node-a. 3 reservations run there."), marked: []string{"Removed: node-a. 3 reservations run there."}},
		"a line more":             {now: poolFacts("uid-1", 4, "Added: node-c.", "Removed: node-a. 2 reservations run there.", "Warning."), marked: []string{"Warning."}},
		"a line less":             {now: poolFacts("uid-1", 4, "Added: node-c.")},
		"another pool":            {now: poolFacts("uid-2", 4, seen.effects...)},
		"another version of it":   {now: poolFacts("uid-1", 5, seen.effects...)},
		"no line is left but one": {now: poolFacts("uid-1", 4, "Other."), marked: []string{"Other."}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestServer(t)
			first, ok := askChange(t, s, url.Values{"node": {"node-b", "node-c"}}, seen)
			if ok || strings.Contains(first, changedSinceMark) || strings.Contains(first, "Changed:") {
				t.Fatalf("the first look: goes on %v:\n%s", ok, first)
			}
			again, ok := askChange(t, s, hiddenFields(first), tc.now)
			if ok != tc.goesOn {
				t.Fatalf("goes on %v, want %v:\n%s", ok, tc.goesOn, again)
			}
			if ok {
				return
			}
			if !strings.Contains(again, changedSinceMark) || strings.Count(again, "Changed: ") != len(tc.marked) {
				t.Errorf("the page does not say what changed:\n%s", again)
			}
			for _, line := range tc.marked {
				if !strings.Contains(again, "<p>Changed: "+line+"</p>") {
					t.Errorf("not marked: %q", line)
				}
			}
			// The page shown now can be confirmed as it stands, and carries the
			// digests of this look only.
			if _, ok := askChange(t, s, hiddenFields(again), tc.now); !ok {
				t.Error("the second look cannot be confirmed")
			}
			if n := len(hiddenFields(again)[fieldSeen]); n != len(tc.now.effects) {
				t.Errorf("%d digests for %d lines", n, len(tc.now.effects))
			}
			if got := hiddenFields(again)["node"]; !slices.Equal(got, []string{"node-b", "node-c"}) {
				t.Errorf("the form came back with nodes %v", got)
			}
		})
	}
}

func TestConfirmChangeNeedsTheDigestsNotOnlyYes(t *testing.T) {
	t.Parallel()
	c := poolFacts("uid-1", 4, "Added: node-c.", "Removed: node-a.")
	s := newTestServer(t)
	first, _ := askChange(t, s, url.Values{}, c)
	good := hiddenFields(first)
	if len(good[fieldSeen]) != len(c.effects) {
		t.Fatalf("the page carries the digests %v", good[fieldSeen])
	}
	for name, mutate := range map[string]func(url.Values){
		"yes alone":             func(f url.Values) { f.Del(fieldSeen); f.Del(fieldSeenUID); f.Del(fieldSeenGeneration) },
		"no digest":             func(f url.Values) { f.Del(fieldSeen) },
		"one digest":            func(f url.Values) { f[fieldSeen] = f[fieldSeen][:1] },
		"one digest twice":      func(f url.Values) { f[fieldSeen] = []string{f[fieldSeen][0], f[fieldSeen][0]} },
		"one digest too many":   func(f url.Values) { f[fieldSeen] = append(f[fieldSeen], f[fieldSeen][0]) },
		"a made-up digest":      func(f url.Values) { f[fieldSeen][0] = "0123456789abcdef" },
		"the line for a digest": func(f url.Values) { f[fieldSeen][0] = c.effects[0] },
		"no UID":                func(f url.Values) { f.Del(fieldSeenUID) },
		"no generation":         func(f url.Values) { f.Del(fieldSeenGeneration) },
		"digests without yes":   func(f url.Values) { f.Del(fieldConfirm) },
	} {
		f := url.Values{}
		for k, v := range good {
			f[k] = slices.Clone(v)
		}
		mutate(f)
		if _, ok := askChange(t, s, f, c); ok {
			t.Errorf("%s: goes on", name)
		}
	}
	if _, ok := askChange(t, s, good, c); !ok {
		t.Error("the page as it was shown does not go on")
	}
}

// A builder that gives no line has not told what will happen: the page asks all
// the same, and again once there is a line.
func TestConfirmChangeFactsWithoutALine(t *testing.T) {
	t.Parallel()
	s, c := newTestServer(t), poolFacts("uid-1", 4)
	first, ok := askChange(t, s, url.Values{}, c)
	if ok {
		t.Fatal("the first click goes on")
	}
	if _, ok := askChange(t, s, hiddenFields(first), c); !ok {
		t.Error("it cannot be confirmed")
	}
	if again, ok := askChange(t, s, hiddenFields(first), poolFacts("uid-1", 4, "Removed: node-a.")); ok || !strings.Contains(again, changedSinceMark) {
		t.Errorf("a line came: goes on %v\n%s", ok, again)
	}
}

// A settings change shows no pool class: its digests stand alone.
func TestConfirmChangeFactsWithoutAPoolClass(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	c := poolFacts("", 0, "Users will see: Training.")
	first, _ := askChange(t, s, url.Values{}, c)
	if _, ok := askChange(t, s, hiddenFields(first), c); !ok {
		t.Error("it cannot be confirmed")
	}
}

// plainConfirmation is the confirmation of a change without facts as it was
// before a change could have them.
const plainConfirmation = `

<div class="narrow">
<div class="page-header">
  <h1>Change pool Training?</h1>
</div>

<div class="alert alert-warning" role="alert">
  <p>It is disabled &lt;now&gt;.</p><p>Second.</p>
  <p>It can be undone.</p>
</div>
<section class="card">
  <form method="post" action="/admin/pools/training" class="inline-form confirm-actions">
    <input type="hidden" name="csrf_token" value="t">
    <input type="hidden" name="a" value="1"><input type="hidden" name="a" value="2"><input type="hidden" name="b" value="&#34;">
    <input type="hidden" name="confirm" value="yes">
    <button type="submit" class="btn btn-danger">Save</button>
    <a href="/admin/pools">Cancel</a>
  </form>
</section>
</div>

`

func TestConfirmChangeWithoutFactsIsAsBefore(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	var buf bytes.Buffer
	if err := s.srv.pages["confirm_change"].ExecuteTemplate(&buf, "content", pageData{CSRFField: auth.CSRFFieldName, CSRF: "t", Change: &changePage{
		Title: "Change pool Training?", Effects: []string{"It is disabled <now>.", "Second."}, Undo: "It can be undone.",
		Action: "/admin/pools/training", Fields: url.Values{"a": {"1", "2"}, "b": {`"`}}, Verb: "Save", Back: "/admin/pools",
	}}); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != plainConfirmation {
		t.Errorf("the page changed:\n%q\nwant\n%q", got, plainConfirmation)
	}
	// And yes is enough for it, as before.
	if _, ok := askChange(t, s, url.Values{fieldConfirm: {confirmYes}}, change{effects: []string{"x"}}); !ok {
		t.Error("yes does not confirm a change without facts")
	}
}

func TestConfirmChangeEscapesLinesAndYAML(t *testing.T) {
	t.Parallel()
	c := poolFacts("uid-1", 1, `Model <script>alert(1)</script>`)
	c.yaml, c.plain = "spec:\n  model: \"<b>x</b>\"\n", true
	page, _ := askChange(t, newTestServer(t), url.Values{}, c)
	if strings.Contains(page, "<script>") || strings.Contains(page, "<b>x") {
		t.Errorf("markup came through:\n%s", page)
	}
	for _, want := range []string{
		"&lt;script&gt;", "Or put this file in Git instead, not both:", `<pre class="snippet" id="yaml" tabindex="0">spec:`,
		`data-copy="yaml"`, `class="btn btn-primary">Change the nodes<`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in\n%s", want, page)
		}
	}
}

// The nodes travel one to a field: the longest list the kind takes comes back
// whole, under the limits of a write.
func TestConfirmChangeCarries256Nodes(t *testing.T) {
	t.Parallel()
	nodes := make([]string, 256)
	for i := range nodes {
		nodes[i] = fmt.Sprintf("%0253d", i)
	}
	page, _ := askChange(t, newTestServer(t), url.Values{"node": nodes}, poolFacts("uid-1", 1, "Many."))
	back := hiddenFields(page)
	if !slices.Equal(back["node"], nodes) {
		t.Errorf("%d nodes came back", len(back["node"]))
	}
	if n := len(back.Encode()); fieldTooLong(back) || n > MaxWriteBodyBytes/2 {
		t.Errorf("the form has %d bytes, a field too long: %v", n, fieldTooLong(back))
	}
}
