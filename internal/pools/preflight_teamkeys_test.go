package pools

import (
	"strings"
	"testing"

	"github.com/fwissem/opengpuaas/internal/teams"
)

// TestPreflightTeamKeysParity runs the key check of scripts/preflight.sh,
// check 15, on the cases of teams.ParseKeys and requires its verdict.
func TestPreflightTeamKeysParity(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' tk_awk <<'AWK' || true")
	const team, org, level = "opengpuaas.io/team", "opengpuaas.io/organisation", "opengpuaas.io/level"
	for name, c := range map[string]struct{ team, org, level string }{
		"team only":                  {team, "", ""},
		"team and organisation":      {team, org, ""},
		"empty team":                 {"", "", ""},
		"unqualified team":           {"squad", "", ""},
		"kubernetes.io key":          {"kubernetes.io/metadata.name", "", ""},
		"kubernetes subdomain":       {"app.kubernetes.io/name", "", ""},
		"k8s.io key":                 {"k8s.io/x", "", ""},
		"openshift.io key":           {"openshift.io/cluster-monitoring", "", ""},
		"reserved organisation":      {team, "pod-security.kubernetes.io/enforce", ""},
		"similar prefix":             {"notkubernetes.io/team", "", ""},
		"bad key":                    {"bad key!", "", ""},
		"name of 63 characters":      {strings.Repeat("a", 63), "", ""},
		"name of 64 characters":      {strings.Repeat("a", 64), "", ""},
		"unqualified org":            {team, "org", ""},
		"organisation is team":       {team, team, ""},
		"not a label key":            {"example.com/not a key", "", ""},
		"prefix over 253 characters": {strings.Repeat("a", 254) + "/team", "", ""},
		"organisation not a key":     {team, "example.com/", ""},
		"two slashes":                {"example.com/a/b", "", ""},
		"empty prefix":               {"/team", "", ""},
		"upper-case prefix":          {"Example.com/team", "", ""},
		"upper-case name":            {"example.com/Team_1.x", "", ""},
		"name ends with a dash":      {"example.com/team-", "", ""},
		// The level key (decision 25): optional, the same rules, and it
		// differs from the team and organisation keys.
		"three keys":            {team, org, level},
		"team and level":        {team, "", level},
		"unqualified level":     {team, "", "gpu"},
		"reserved level":        {team, "", "openshift.io/level"},
		"level not a key":       {team, "", "bad level!"},
		"level is team":         {team, "", team},
		"level is organisation": {team, org, org},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := teams.ParseKeys(c.team, c.org, c.level)
			got := strings.TrimSpace(runAwk(t, program, c.team+"\n"+c.org+"\n"+c.level+"\n"))
			if (got == "ok") != (err == nil) || (err != nil && !strings.HasPrefix(got, "bad ")) {
				t.Errorf("preflight says %q, ParseKeys(%q, %q, %q) says %v", got, c.team, c.org, c.level, err)
			}
		})
	}
}

// TestPreflightTeamLabelRecords: check 15 reads the team label key of the
// parameter ConfigMap and the teamLabel literals of the rendered overlay.
func TestPreflightTeamLabelRecords(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' ag_awk <<'AWK' || true")
	rendered := `apiVersion: v1
data:
  organisationLabel: ""
  pools: gpu-a
  teamLabel: example.com/squad
kind: ConfigMap
metadata:
  name: opengpuaas-policy-params
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: controller-restrictions-pods
spec:
  variables:
  - expression: '"example.com/squad"'
    name: teamLabel
  - expression: has(namespaceObject.metadata.labels)
    name: teamed
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: gpureservation-team-policy
spec:
  variables:
  - name: teamLabel
    expression: "\"example.com/other\""
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: controller-restrictions-claims
spec:
  variables:
  - expression: variables.x
    name: teamLabel
`
	var got []string
	for _, l := range strings.Split(runAwk(t, program, rendered), "\n") {
		if strings.Contains(l, "label ") {
			got = append(got, l)
		}
	}
	want := []string{
		"configmap opengpuaas-policy-params orglabel ",
		"configmap opengpuaas-policy-params teamlabel example.com/squad",
		"policy controller-restrictions-pods teamlabel example.com/squad",
		"policy gpureservation-team-policy teamlabel example.com/other",
		"policy controller-restrictions-claims teamlabel BAD",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("records\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestPreflightFenceLabelRecords: check 15 reads the level key and the
// levels of the parameter ConfigMap and the three literal keys of
// namespace-label-fence (an empty organisation literal is an empty value),
// and check 16 the first level.
func TestPreflightFenceLabelRecords(t *testing.T) {
	program := awkProgram(t, "IFS= read -r -d '' ag_awk <<'AWK' || true")
	rendered := `apiVersion: v1
data:
  levelLabel: gpu
  levels: standard,plus
  organisationLabel: example.com/division
  teamLabel: example.com/squad
kind: ConfigMap
metadata:
  name: opengpuaas-policy-params
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: namespace-label-fence
spec:
  matchConditions:
  - expression: "true"
    name: labeler-scope
  variables:
  - expression: '"example.com/squad"'
    name: teamLabel
  - expression: '""'
    name: organisationLabel
  - expression: '"tier"'
    name: levelLabel
  - expression: '[variables.teamLabel].filter(k, k != "")'
    name: keys
`
	var got []string
	for _, l := range strings.Split(runAwk(t, program, rendered), "\n") {
		if strings.Contains(l, "label ") || strings.Contains(l, "levels ") {
			got = append(got, l)
		}
	}
	want := []string{
		"configmap opengpuaas-policy-params levellabel gpu",
		"configmap opengpuaas-policy-params levels standard,plus",
		"configmap opengpuaas-policy-params orglabel example.com/division",
		"configmap opengpuaas-policy-params teamlabel example.com/squad",
		"policy namespace-label-fence teamlabel example.com/squad",
		"policy namespace-label-fence orglabel ",
		"policy namespace-label-fence levellabel tier",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("records\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
