package teams

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	teamKey = "example.com/team"
	orgKey  = "example.com/org"
)

func ns(name string, kv ...string) metav1.ObjectMeta {
	l := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		l[kv[i]] = kv[i+1]
	}
	return metav1.ObjectMeta{Name: name, Labels: l}
}

func TestParseKeys(t *testing.T) {
	for name, c := range map[string]struct {
		team, org string
		ok        bool
	}{
		"team only":              {teamKey, "", true},
		"team and organisation":  {teamKey, orgKey, true},
		"empty team":             {"", "", false},
		"unqualified team":       {"squad", "", true},
		"kubernetes.io key":      {"kubernetes.io/metadata.name", "", false},
		"kubernetes subdomain":   {"app.kubernetes.io/name", "", false},
		"k8s.io key":             {"k8s.io/x", "", false},
		"openshift.io key":       {"openshift.io/cluster-monitoring", "", false},
		"reserved organisation":  {teamKey, "pod-security.kubernetes.io/enforce", false},
		"similar prefix":         {"notkubernetes.io/team", "", true},
		"qualified team":         {"opengpuaas.io/team", "", true},
		"bad key":                {"bad key!", "", false},
		"name of 64 characters":  {strings.Repeat("a", 64), "", false},
		"unqualified org":        {teamKey, "org", true},
		"organisation is team":   {teamKey, teamKey, false},
		"not a label key":        {"example.com/not a key", "", false},
		"team over 317 chars":    {"example.com/" + string(make([]byte, 400)), "", false},
		"organisation not a key": {teamKey, "example.com/", false},
	} {
		t.Run(name, func(t *testing.T) {
			k, err := ParseKeys(c.team, c.org)
			if (err == nil) != c.ok {
				t.Fatalf("ParseKeys(%q, %q) = %v, %v; want ok=%v", c.team, c.org, k, err, c.ok)
			}
			if c.ok && (k.Team != c.team || k.Org != c.org) {
				t.Errorf("keys %v", k)
			}
		})
	}
}

func TestTeamOfEmptyValueIsNoTeam(t *testing.T) {
	k := Keys{Team: teamKey}
	if got := k.TeamOf(map[string]string{teamKey: ""}); got != "" {
		t.Errorf("empty value gave team %q", got)
	}
	if got := k.TeamOf(nil); got != "" {
		t.Errorf("no labels gave team %q", got)
	}
	if got := k.TeamOf(map[string]string{teamKey: "Vision"}); got != "Vision" {
		t.Errorf("team %q", got)
	}
}

func TestOrgOfIsEmptyWhenKeyOff(t *testing.T) {
	labels := map[string]string{teamKey: "a", orgKey: "o"}
	if got := (Keys{Team: teamKey}).OrgOf(labels); got != "" {
		t.Errorf("organisation %q with the key off", got)
	}
	if got := (Keys{Team: teamKey, Org: orgKey}).OrgOf(labels); got != "o" {
		t.Errorf("organisation %q", got)
	}
}

func TestResolve(t *testing.T) {
	k := Keys{Team: teamKey, Org: orgKey}
	r := Resolve(k, []metav1.ObjectMeta{
		ns("b", teamKey, "alpha", orgKey, "north"),
		ns("a", teamKey, "alpha", orgKey, "south"),
		ns("c", teamKey, "Alpha"), // case-sensitive: another team
		ns("d", teamKey, ""),      // empty value: no team
		ns("e", orgKey, "north"),  // no team label
		ns("f", teamKey, "beta"),
	})
	if got := r.Namespaces("alpha"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("namespaces of alpha %v", got)
	}
	if got := r.Namespaces("Alpha"); !slices.Equal(got, []string{"c"}) {
		t.Errorf("namespaces of Alpha %v", got)
	}
	if got := r.Orgs("alpha"); !slices.Equal(got, []string{"north", "south"}) {
		t.Errorf("a team under two organisations belongs to each: %v", got)
	}
	if got := r.Orgs("beta"); len(got) != 0 {
		t.Errorf("beta has no organisation, got %v", got)
	}
	if got := r.Names(); !slices.Equal(got, []string{"Alpha", "alpha", "beta"}) {
		t.Errorf("names %v", got)
	}
	if m, ok := r.Of("a"); !ok || m != (Member{Team: "alpha", Org: "south"}) {
		t.Errorf("Of(a) = %v, %v", m, ok)
	}
	for _, n := range []string{"d", "e", "missing"} {
		if m, ok := r.Of(n); ok {
			t.Errorf("Of(%s) = %v, want no team", n, m)
		}
	}
}

func TestResolveWithOrganisationKeyOffHasNoOrganisations(t *testing.T) {
	r := Resolve(Keys{Team: teamKey}, []metav1.ObjectMeta{ns("a", teamKey, "alpha", orgKey, "north")})
	if got := r.Orgs("alpha"); got != nil {
		t.Errorf("organisations %v with the key off", got)
	}
	if m, _ := r.Of("a"); m.Org != "" {
		t.Errorf("member organisation %q with the key off", m.Org)
	}
}

func TestResolveNilAndEmpty(t *testing.T) {
	var r *Teams
	if r.Names() != nil || r.Namespaces("x") != nil || r.Orgs("x") != nil {
		t.Error("a nil snapshot is empty")
	}
	if _, ok := r.Of("x"); ok {
		t.Error("a nil snapshot knows no namespace")
	}
}

func TestDiff(t *testing.T) {
	from := Resolve(Keys{Team: teamKey}, []metav1.ObjectMeta{
		ns("stay", teamKey, "a"), ns("moves", teamKey, "a"), ns("loses", teamKey, "b"), ns("gone", teamKey, "b"),
	})
	to := Resolve(Keys{Team: teamKey, Org: orgKey}, []metav1.ObjectMeta{
		ns("stay", teamKey, "a"), ns("moves", teamKey, "c"), ns("gains", teamKey, "d"), ns("loses"),
		ns("org", teamKey, "a", orgKey, "o"),
	})
	got := Diff(from, to)
	want := []Move{
		{Namespace: "gains", To: Member{Team: "d"}},
		{Namespace: "gone", From: Member{Team: "b"}},
		{Namespace: "loses", From: Member{Team: "b"}},
		{Namespace: "moves", From: Member{Team: "a"}, To: Member{Team: "c"}},
		{Namespace: "org", To: Member{Team: "a", Org: "o"}},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Diff = %v\nwant %v", got, want)
	}
	if d := Diff(from, from); len(d) != 0 {
		t.Errorf("Diff of equal snapshots %v", d)
	}
	if d := Diff(nil, nil); len(d) != 0 {
		t.Errorf("Diff of nil %v", d)
	}
}

func team(name, value string, enabled bool) v1alpha1.GPUTeam {
	return v1alpha1.GPUTeam{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.GPUTeamSpec{Team: value, Enabled: enabled},
	}
}

func TestLookup(t *testing.T) {
	objs := []v1alpha1.GPUTeam{team("off", "off", false), team("on", "on", true), team("x1", "X", true), team("x2", "X", false)}
	if p := Lookup(objs, "unknown"); !p.Enabled || p.Conflict || len(p.Objects) != 0 {
		t.Errorf("no object: %+v, want enabled", p)
	}
	if p := Lookup(nil, "on"); !p.Enabled {
		t.Errorf("no objects at all: %+v", p)
	}
	if p := Lookup(objs, "off"); p.Enabled || p.Conflict || !slices.Equal(p.Objects, []string{"off"}) {
		t.Errorf("off: %+v", p)
	}
	if p := Lookup(objs, "on"); !p.Enabled || p.Conflict {
		t.Errorf("on: %+v", p)
	}
	if p := Lookup(objs, "x"); len(p.Objects) != 0 {
		t.Errorf("match is case-sensitive: %+v", p)
	}
	if p := Lookup(objs, "X"); p.Enabled || !p.Conflict || !slices.Equal(p.Objects, []string{"x1", "x2"}) {
		t.Errorf("duplicates resolve to the most restrictive: %+v", p)
	}
}
