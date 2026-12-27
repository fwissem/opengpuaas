package teams

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	teamKey  = "example.com/team"
	orgKey   = "example.com/org"
	levelKey = "example.com/level"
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
			k, err := ParseKeys(c.team, c.org, "")
			if (err == nil) != c.ok {
				t.Fatalf("ParseKeys(%q, %q) = %v, %v; want ok=%v", c.team, c.org, k, err, c.ok)
			}
			if c.ok && (k.Team != c.team || k.Org != c.org) {
				t.Errorf("keys %v", k)
			}
		})
	}
}

// TestParseKeysLevel: the level key is a label key like the team key, refused
// when equal to the team or organisation key; empty is "levels off" until
// the levels are enforced (7k1).
func TestParseKeysLevel(t *testing.T) {
	for name, c := range map[string]struct {
		org, level string
		ok         bool
	}{
		"level key":                  {orgKey, levelKey, true},
		"no level key":               {orgKey, "", true},
		"unqualified level key":      {"", "gpu", true},
		"level key is the team key":  {"", teamKey, false},
		"level key is the org key":   {orgKey, orgKey, false},
		"level key not a label key":  {"", "example.com/not a key", false},
		"reserved prefix":            {"", "node.kubernetes.io/level", false},
		"openshift.io reserved too":  {"", "openshift.io/level", false},
		"level and org both unset":   {"", "", true},
		"level of 64 characters key": {"", strings.Repeat("l", 64), false},
	} {
		t.Run(name, func(t *testing.T) {
			k, err := ParseKeys(teamKey, c.org, c.level)
			if (err == nil) != c.ok {
				t.Fatalf("ParseKeys(%q, %q, %q) = %v, %v; want ok=%v", teamKey, c.org, c.level, k, err, c.ok)
			}
			if c.ok && (k.Team != teamKey || k.Org != c.org || k.Level != c.level) {
				t.Errorf("keys %v", k)
			}
		})
	}
}

func TestLevelOf(t *testing.T) {
	k := Keys{Team: teamKey, Level: levelKey}
	for _, c := range []struct {
		labels map[string]string
		want   string
	}{
		{nil, ""},
		{map[string]string{teamKey: "a"}, ""},
		{map[string]string{levelKey: ""}, ""},
		{map[string]string{levelKey: "gold"}, "gold"},
	} {
		if got := k.LevelOf(c.labels); got != c.want {
			t.Errorf("LevelOf(%v) = %q, want %q", c.labels, got, c.want)
		}
	}
	if got := (Keys{Team: teamKey}).LevelOf(map[string]string{"": "gold"}); got != "" {
		t.Errorf("LevelOf with the level key off = %q", got)
	}
}

func TestParseLevels(t *testing.T) {
	for _, c := range []struct {
		csv  string
		want Levels // nil: an error
	}{
		{"default,gold,premium", Levels{"default", "gold", "premium"}},
		{" default , gold ", Levels{"default", "gold"}},
		{"premium,default", Levels{"premium", "default"}}, // the order is the administrator's
		{"bronze", Levels{"bronze"}},
		{"", nil},
		{" , ", nil},
		{"default,,gold", nil},
		{"default,gold,default", nil},
		{"gold level", nil},
		{strings.Repeat("l", 64), nil},
		{"a,b,c,d,e,f,g,h", Levels{"a", "b", "c", "d", "e", "f", "g", "h"}},
		{"a,b,c,d,e,f,g,h,i", nil},
	} {
		got, err := ParseLevels(c.csv)
		if c.want == nil {
			if err == nil {
				t.Errorf("ParseLevels(%q) = %v, want an error", c.csv, got)
			}
			continue
		}
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("ParseLevels(%q) = %v, %v; want %v", c.csv, got, err, c.want)
		}
	}
	if _, err := ParseLevels(""); err == nil || err.Error() != "the levels parameter is not set" {
		t.Errorf("ParseLevels(\"\") = %v, want the levels parameter is not set", err)
	}
}

func TestRank(t *testing.T) {
	l := Levels{"default", "gold", "premium"}
	for name, want := range map[string]int{"default": 0, "gold": 1, "premium": 2, "": NoRank, "Gold": NoRank, "platinum": NoRank} {
		if got := l.Rank(name); got != want {
			t.Errorf("Rank(%q) = %d, want %d", name, got, want)
		}
	}
	if got := Levels(nil).Rank("default"); got != NoRank || NoRank >= 0 {
		t.Errorf("Rank with no levels = %d (NoRank %d)", got, NoRank)
	}
}

// TestHighestRank: the team-wide rank is the highest of the namespaces'
// levels, and the first level's when none has a configured level, so that a
// team view never answers NoLevel.
func TestHighestRank(t *testing.T) {
	l := Levels{"default", "gold", "premium"}
	for _, tc := range []struct {
		name   string
		levels []string
		want   int
	}{
		{"no namespace", nil, 0},
		{"no configured level", []string{"", "silver"}, 0},
		{"one gold", []string{"default", "gold", ""}, 1},
		{"premium first", []string{"premium", "default"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := l.HighestRank(tc.levels...); got != tc.want {
				t.Errorf("HighestRank(%q) = %d, want %d", tc.levels, got, tc.want)
			}
		})
	}
	if got := Levels(nil).HighestRank("gold"); got != 0 {
		t.Errorf("HighestRank with no levels = %d, want 0", got)
	}
}

// TestParseKeysClashNamesTheKey: the clash error says which key the level
// key repeats.
func TestParseKeysClashNamesTheKey(t *testing.T) {
	if _, err := ParseKeys(teamKey, "", teamKey); err == nil ||
		err.Error() != `the level label "example.com/team" is also the team label: they must differ` {
		t.Errorf("ParseKeys(team, \"\", team) = %v", err)
	}
	if _, err := ParseKeys(teamKey, orgKey, orgKey); err == nil ||
		err.Error() != `the level label "example.com/org" is also the organisation label: they must differ` {
		t.Errorf("ParseKeys(team, org, org) = %v", err)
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

// TestDiffReportsLevelMoves: a namespace whose level changes moves, in the
// same team (the "moves running reservations" warning of a level edit).
func TestDiffReportsLevelMoves(t *testing.T) {
	k := Keys{Team: teamKey, Level: levelKey}
	from := Resolve(k, []metav1.ObjectMeta{
		ns("raised", teamKey, "a", levelKey, "default"), ns("same", teamKey, "a", levelKey, "gold"), ns("set", teamKey, "a"),
	})
	to := Resolve(k, []metav1.ObjectMeta{
		ns("raised", teamKey, "a", levelKey, "gold"), ns("same", teamKey, "a", levelKey, "gold"), ns("set", teamKey, "a", levelKey, "default"),
	})
	want := []Move{
		{Namespace: "raised", From: Member{Team: "a", Level: "default"}, To: Member{Team: "a", Level: "gold"}},
		{Namespace: "set", From: Member{Team: "a"}, To: Member{Team: "a", Level: "default"}},
	}
	if got := Diff(from, to); !slices.Equal(got, want) {
		t.Errorf("Diff = %v\nwant %v", got, want)
	}
	if m, _ := to.Of("raised"); m.Level != "gold" {
		t.Errorf("member level %q", m.Level)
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

func withPools(o v1alpha1.GPUTeam, pools ...v1alpha1.TeamPool) v1alpha1.GPUTeam {
	o.Spec.Pools = pools
	return o
}

func TestLookupPools(t *testing.T) {
	q := func(s string) *resource.Quantity { r := resource.MustParse(s); return &r }
	capOf := func(ns, mem string) v1alpha1.NamespaceCap {
		return v1alpha1.NamespaceCap{Namespace: ns, Memory: resource.MustParse(mem)}
	}
	for name, c := range map[string]struct {
		objs []v1alpha1.GPUTeam
		want PoolPolicy
	}{
		"one object": {
			[]v1alpha1.GPUTeam{withPools(team("a", "x", true), v1alpha1.TeamPool{Pool: "p", Access: v1alpha1.PoolAccessOn, Quota: q("20Gi"), NamespaceCaps: []v1alpha1.NamespaceCap{capOf("n1", "10Gi")}})},
			PoolPolicy{Access: v1alpha1.PoolAccessOn, Quota: q("20Gi"), Caps: map[string]resource.Quantity{"n1": resource.MustParse("10Gi")}},
		},
		"off beats on": {
			[]v1alpha1.GPUTeam{
				withPools(team("a", "x", true), v1alpha1.TeamPool{Pool: "p", Access: v1alpha1.PoolAccessOn}),
				withPools(team("b.1", "x", true), v1alpha1.TeamPool{Pool: "p", Access: v1alpha1.PoolAccessOff}),
			},
			PoolPolicy{Access: v1alpha1.PoolAccessOff},
		},
		"empty beats on": {
			[]v1alpha1.GPUTeam{
				withPools(team("a", "x", true), v1alpha1.TeamPool{Pool: "p", Access: v1alpha1.PoolAccessOn}),
				withPools(team("b.1", "x", true), v1alpha1.TeamPool{Pool: "p"}),
			},
			PoolPolicy{},
		},
		"an object that does not list the pool counts as empty": {
			[]v1alpha1.GPUTeam{
				withPools(team("a", "x", true), v1alpha1.TeamPool{Pool: "p", Access: v1alpha1.PoolAccessOn}),
				team("b.1", "x", true),
			},
			PoolPolicy{},
		},
		"smallest quota and cap": {
			[]v1alpha1.GPUTeam{
				withPools(team("a", "x", true), v1alpha1.TeamPool{Pool: "p", Quota: q("40Gi"), NamespaceCaps: []v1alpha1.NamespaceCap{capOf("n1", "10Gi"), capOf("n2", "5Gi")}}),
				withPools(team("b.1", "x", true), v1alpha1.TeamPool{Pool: "p", Quota: q("20Gi"), NamespaceCaps: []v1alpha1.NamespaceCap{capOf("n1", "20Gi")}}),
			},
			PoolPolicy{Quota: q("20Gi"), Caps: map[string]resource.Quantity{"n1": resource.MustParse("10Gi"), "n2": resource.MustParse("5Gi")}},
		},
		"a quota on one object only still applies": {
			[]v1alpha1.GPUTeam{
				withPools(team("a", "x", true), v1alpha1.TeamPool{Pool: "p"}),
				withPools(team("b.1", "x", true), v1alpha1.TeamPool{Pool: "p", Quota: q("8Gi")}),
			},
			PoolPolicy{Quota: q("8Gi")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := Lookup(c.objs, "x").Pools["p"]
			if got.Access != c.want.Access {
				t.Errorf("access %q, want %q", got.Access, c.want.Access)
			}
			if (got.Quota == nil) != (c.want.Quota == nil) || (got.Quota != nil && got.Quota.Cmp(*c.want.Quota) != 0) {
				t.Errorf("quota %v, want %v", got.Quota, c.want.Quota)
			}
			if len(got.Caps) != len(c.want.Caps) {
				t.Fatalf("caps %v, want %v", got.Caps, c.want.Caps)
			}
			for ns, w := range c.want.Caps {
				if g := got.Caps[ns]; g.Cmp(w) != 0 {
					t.Errorf("cap %s = %v, want %v", ns, g.String(), w.String())
				}
			}
		})
	}
}

// TestLookupLifetimeLimitMergesToSmallest: duplicate objects merge the
// lifetime limit override to the smallest, as the quota.
func TestLookupLifetimeLimitMergesToSmallest(t *testing.T) {
	q := func(s string) *resource.Quantity { r := resource.MustParse(s); return &r }
	objs := []v1alpha1.GPUTeam{
		withPools(team("a", "x", true), v1alpha1.TeamPool{Pool: "p", LifetimeLimit: q("40Gi")}),
		withPools(team("b.1", "x", true), v1alpha1.TeamPool{Pool: "p", LifetimeLimit: q("20Gi")}, v1alpha1.TeamPool{Pool: "r"}),
	}
	pol := Lookup(objs, "x")
	if got := pol.Pools["p"].LifetimeLimit; got == nil || got.Cmp(resource.MustParse("20Gi")) != 0 {
		t.Errorf("lifetime limit %v, want 20Gi", got)
	}
	if got := pol.Pools["r"].LifetimeLimit; got != nil {
		t.Errorf("lifetime limit of r %v, want none", got)
	}
	objs[1].Spec.Pools[0].LifetimeLimit.Add(resource.MustParse("1Gi"))
	if got := pol.Pools["p"].LifetimeLimit; got.Cmp(resource.MustParse("20Gi")) != 0 {
		t.Errorf("the policy shares the object's quantity: %v", got)
	}
}

func TestLookupPoolsOfOtherTeamsAreIgnored(t *testing.T) {
	o := withPools(team("other", "y", true), v1alpha1.TeamPool{Pool: "p", Access: v1alpha1.PoolAccessOff})
	if got := Lookup([]v1alpha1.GPUTeam{o}, "x").Pools; len(got) != 0 {
		t.Errorf("pools %v", got)
	}
}
