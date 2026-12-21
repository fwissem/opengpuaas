package portal

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// teamWorkflowCases pairs each browser fixture with its post-browser check.
// The quota, switch and namespace cases start with one held reservation.
func teamWorkflowCases() map[string][2]func(*testing.T, testServer, map[string]string) {
	limited := workflowPendingLifetime("40Gi", false)
	undecided := workflowDecision("")
	return map[string][2]func(*testing.T, testServer, map[string]string){
		"T-approve-lifetime":    {limited, workflowDecision(v1alpha1.DecisionApproved)},
		"T-approve-needs-limit": {workflowPendingLifetime("", false), undecided},
		"T-refuse-lifetime":     {limited, workflowDecision(v1alpha1.DecisionRefused)},
		"T-team-quota":          {workflowTeamQuota, nil},
		"T-team-switches":       {workflowTeamQuota, nil},
		"T-namespace-labels":    {workflowNamespaceLabels, verifyWorkflowMove},
		"B-own-request":         {workflowPendingLifetime("", true), undecided},
		"B-approve-stale":       {limited, undecided},
		"B-team-quota-invalid":  {workflowTeamQuota, verifyWorkflowQuota},
	}
}

func workflowPendingLifetime(limit string, own bool) func(*testing.T, testServer, map[string]string) {
	return func(_ *testing.T, s testServer, fx map[string]string) {
		setLifetimeLimit(s, limit)
		a := waitingLifetimeRequest(s, fx["namespace"], fx["reservation"])
		switch {
		case own:
			a.Spec.Requester = "root"
			s.kube.put(a)
		case limit == "":
			// Without a team object the limit link leads to pool settings.
			s.kube.mu.Lock()
			s.kube.gpuTeams = append(s.kube.gpuTeams, teamObject(fx["team"], fx["team"]))
			s.kube.mu.Unlock()
		default:
			// The decision handler checks update rights before comparing the UID.
			s.sar.grantNamed(rule{"group:portal-admins", verbUpdate, auth.APIGroup, resourceAssignments, "", a.Namespace}, a.Name)
		}
	}
}

func workflowDecision(want v1alpha1.ApprovalDecision) func(*testing.T, testServer, map[string]string) {
	return func(t *testing.T, s testServer, fx map[string]string) {
		t.Helper()
		a := s.kube.get(fx["namespace"], fx["reservation"])
		if a == nil {
			t.Fatal("the Lifetime request disappeared")
		}
		if want == "" {
			if a.Spec.Approval != nil {
				t.Error("an invalid action decided the Lifetime request")
			}
			return
		}
		if a.Spec.Approval == nil || a.Spec.Approval.Decision != want {
			t.Errorf("expected a %s decision on the Lifetime request", want)
		}
	}
}

func workflowTeamQuota(_ *testing.T, s testServer, fx map[string]string) {
	team := teamObject(fx["team"], fx["team"])
	quota := qty("100Gi")
	team.Spec.Pools = []v1alpha1.TeamPool{{Pool: fx["poolSlice"], Quota: &quota}}
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	s.kube.gpuTeams = append(s.kube.gpuTeams, team)
}

func verifyWorkflowQuota(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	for _, team := range s.kube.gpuTeams {
		if team.Spec.Team != fx["team"] {
			continue
		}
		for _, p := range team.Spec.Pools {
			if p.Pool == fx["poolSlice"] {
				if p.Quota == nil || p.Quota.Cmp(qty("100Gi")) != 0 {
					t.Error("invalid input changed the team quota")
				}
				return
			}
		}
	}
	t.Error("the team quota override disappeared")
}

func workflowNamespaceLabels(_ *testing.T, s testServer, fx map[string]string) {
	fx["otherTeam"] = fx["otherNamespace"]
	s.sar.mu.Lock()
	for _, ns := range []string{"", fx["namespace"]} {
		s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", "patch", "", "namespaces", "", ns})
	}
	s.sar.mu.Unlock()
	// fakePatcher only records requests. The browser reloads the namespace
	// after each change, so apply the label and trail fields of labelPatch.
	s.srv.SetNamespacePatcher(func(_ context.Context, _ string, name string, body []byte) error {
		s.kube.mu.Lock()
		defer s.kube.mu.Unlock()
		ns := s.kube.namespaces[name]
		if ns == nil || name != fx["namespace"] {
			return errors.New("unexpected namespace patch")
		}
		next := ns.DeepCopy()
		next.ResourceVersion = ""
		if err := json.Unmarshal(body, next); err != nil {
			return err
		}
		if next.ResourceVersion != ns.ResourceVersion {
			return errors.New("stale namespace patch")
		}
		version, err := strconv.Atoi(ns.ResourceVersion)
		if err != nil {
			return err
		}
		next.ResourceVersion = strconv.Itoa(version + 1)
		s.kube.namespaces[name] = next
		return nil
	})
}

func verifyWorkflowMove(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	s.kube.mu.Lock()
	defer s.kube.mu.Unlock()
	ns := s.kube.namespaces[fx["namespace"]]
	if ns == nil || ns.Labels[teams.DefaultTeamKey] != fx["otherTeam"] {
		t.Error("the namespace did not move to the requested team")
	}
}
