// Package teams resolves the team and the organisation of namespaces from
// their labels. A team is every namespace that carries the team label key
// with the same value; an organisation is the value of an optional second key.
//
// The package is pure: it reads the labels it is given and calls no API. The
// controller and the portal feed it from their caches.
//
// Rules, kept here so that no caller repeats them:
//   - the match on a label value is exact and case-sensitive;
//   - an empty value is the same as no label: the namespace has no team;
//   - organisations never appear when the organisation key is off (empty);
//   - a team whose namespaces carry several organisation values belongs to
//     each of them.
package teams

import (
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// DefaultTeamKey is the team label key when a site sets none.
	DefaultTeamKey = "opengpuaas.io/team"
	// ParamTeamLabel and ParamOrgLabel are the keys of the policy parameter
	// ConfigMap that hold the two label keys.
	ParamTeamLabel = "teamLabel"
	ParamOrgLabel  = "organisationLabel"
	// ParamNewPoolsDefault is the key of the setting "new pools default": the
	// default of a GPUPool the controller creates. "true" or "false"; absent
	// means true.
	ParamNewPoolsDefault = "newPoolsDefault"
	// DefaultLevelKey is the level label key when a site sets none.
	DefaultLevelKey = "opengpuaas.io/level"
	// ParamLevelLabel holds the level label key, and ParamLevels the service
	// levels, lowest first, comma-separated.
	ParamLevelLabel = "levelLabel"
	ParamLevels     = "levels"
)

// Keys are the label keys of the team, the organisation and the service level.
type Keys struct {
	// Team is the team label key.
	Team string
	// Org is the organisation label key; empty means organisations are off.
	Org string
	// Level is the service level label key; empty means no namespace has a
	// level.
	Level string
}

// ParseKeys validates the three settings: each is a Kubernetes label key, with or without a prefix
// (squad or opengpuaas.io/team), the team key is required, the organisation and level keys are
// optional, and the three differ. A key with a prefix of kubernetes.io, k8s.io or openshift.io
// (or a subdomain of them) is refused: those are set by the platform on every
// namespace, and such a key would make every namespace its own team.
func ParseKeys(team, org, level string) (Keys, error) {
	if err := checkKey("team label", team); err != nil {
		return Keys{}, err
	}
	if org != "" {
		if err := checkKey("organisation label", org); err != nil {
			return Keys{}, err
		}
		if org == team {
			return Keys{}, fmt.Errorf("the organisation label and the team label are both %q: they must differ", team)
		}
	}
	if level != "" {
		if err := checkKey("level label", level); err != nil {
			return Keys{}, err
		}
		switch level {
		case team:
			return Keys{}, fmt.Errorf("the level label %q is also the team label: they must differ", level)
		case org:
			return Keys{}, fmt.Errorf("the level label %q is also the organisation label: they must differ", level)
		}
	}
	return Keys{Team: team, Org: org, Level: level}, nil
}

var reservedPrefixes = []string{"kubernetes.io", "k8s.io", "openshift.io"}

func checkKey(what, key string) error {
	if key == "" {
		return fmt.Errorf("%s is required", what)
	}
	if msgs := validation.IsQualifiedName(key); len(msgs) > 0 {
		return fmt.Errorf("%s %q is not a label key: %s", what, key, strings.Join(msgs, "; "))
	}
	if prefix, _, ok := strings.Cut(key, "/"); ok {
		for _, r := range reservedPrefixes {
			if prefix == r || strings.HasSuffix(prefix, "."+r) {
				return fmt.Errorf("%s %q uses the prefix %s, which the platform reserves", what, key, r)
			}
		}
	}
	return nil
}

// TeamOf returns the team of a namespace with these labels: "" when the label
// is absent or its value is empty.
func (k Keys) TeamOf(labels map[string]string) string { return labels[k.Team] }

// OrgOf returns the organisation of a namespace with these labels: always ""
// when the organisation key is off.
func (k Keys) OrgOf(labels map[string]string) string {
	if k.Org == "" {
		return ""
	}
	return labels[k.Org]
}

// LevelOf returns the service level of a namespace with these labels: "" when
// the level key is off, or the label is absent or empty.
func (k Keys) LevelOf(labels map[string]string) string {
	if k.Level == "" {
		return ""
	}
	return labels[k.Level]
}

// Member is the team, organisation and service level of one namespace. The
// zero Member is "no team".
type Member struct{ Team, Org, Level string }

// Teams is an immutable snapshot of the teams of a set of namespaces. The
// zero value and a nil pointer are empty.
type Teams struct {
	members map[string]Member
	byTeam  map[string][]string // sorted namespaces
	orgs    map[string][]string // sorted distinct organisations
	names   []string            // sorted team values
	orgsOn  bool
}

// Resolve builds the snapshot. Namespaces without a team are not in it.
func Resolve(k Keys, nss []metav1.ObjectMeta) *Teams {
	t := &Teams{
		members: make(map[string]Member, len(nss)),
		byTeam:  map[string][]string{},
		orgs:    map[string][]string{},
		orgsOn:  k.Org != "",
	}
	for _, n := range nss {
		team := k.TeamOf(n.Labels)
		if team == "" {
			continue
		}
		org := k.OrgOf(n.Labels)
		t.members[n.Name] = Member{Team: team, Org: org, Level: k.LevelOf(n.Labels)}
		t.byTeam[team] = append(t.byTeam[team], n.Name)
		if org != "" {
			t.orgs[team] = append(t.orgs[team], org)
		}
	}
	for team, list := range t.byTeam {
		slices.Sort(list)
		t.names = append(t.names, team)
		o := t.orgs[team]
		slices.Sort(o)
		t.orgs[team] = slices.Compact(o)
	}
	slices.Sort(t.names)
	return t
}

// Of returns the team and organisation of a namespace; false when it has no
// team label or is unknown.
func (t *Teams) Of(ns string) (Member, bool) {
	if t == nil {
		return Member{}, false
	}
	m, ok := t.members[ns]
	return m, ok
}

// Namespaces returns the namespaces of a team, sorted. The slice is shared:
// callers must not change it.
func (t *Teams) Namespaces(team string) []string {
	if t == nil {
		return nil
	}
	return t.byTeam[team]
}

// Orgs returns the distinct organisations of a team's namespaces, sorted; nil
// when the organisation key is off or the team has none.
func (t *Teams) Orgs(team string) []string {
	if t == nil || !t.orgsOn || len(t.orgs[team]) == 0 {
		return nil
	}
	return t.orgs[team]
}

// Names returns the team values, sorted.
func (t *Teams) Names() []string {
	if t == nil {
		return nil
	}
	return t.names
}
