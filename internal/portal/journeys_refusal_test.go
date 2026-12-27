package portal

import (
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// refusalWorkflowCases pairs each browser setup with its postcondition.
// The harness supplies a one-hour reservation for the five workflowReserved
// cases. Every case gets a fresh fake, so even a write in another namespace
// is visible in the counts.
func refusalWorkflowCases() map[string][2]func(*testing.T, testServer, map[string]string) {
	return map[string][2]func(*testing.T, testServer, map[string]string){
		"B-other-team-namespace": {nil, refusalNoWrites},
		"B-invalid-values":       {nil, refusalNoWrites},
		"B-back-reload":          {nil, refusalExpiry(25*time.Hour, 1)},
		"B-no-access":            {refusalDisablePool, refusalNoWrites},
		"B-no-team-no-level":     {refusalMissingLevel, refusalNoWrites},
		"B-stale-forms":          {nil, refusalExpiry(time.Hour, 0)},
		"B-release-twice":        {nil, refusalReleased(0)},
		"B-two-tabs":             {nil, refusalReleased(1)},
		"B-csrf":                 {nil, refusalNoWrites},
		"B-not-found":            {nil, refusalNoWrites},
		"B-rate-limit":           {nil, refusalExpiry(time.Hour, 0)},
		"B-admin-routes":         {refusalPendingApproval, refusalUndecided},
	}
}

func refusalDisablePool(_ *testing.T, s testServer, fx map[string]string) {
	setTeamPool(s, func(_ *v1alpha1.GPUTeamSpec, p *v1alpha1.TeamPool) {
		p.Pool = fx["poolSecond"]
		p.Access = v1alpha1.PoolAccessOff
	})
}

func refusalMissingLevel(_ *testing.T, s testServer, fx map[string]string) {
	// Grant both checks preceding the level check. Otherwise a generic
	// permission denial would mask the missing level.
	const ns = "team-c"
	fx["noLevelNamespace"] = ns
	setLevel(s, ns, "")
	s.sar.mu.Lock()
	defer s.sar.mu.Unlock()
	s.sar.rules = append(s.sar.rules,
		rule{"group:team-b-devs", verbCreate, "", "pods", "", ns},
		rule{"group:team-b-devs", verbCreate, auth.APIGroup, resourceAssignments, "", ns},
	)
}

func refusalPendingApproval(_ *testing.T, s testServer, fx map[string]string) {
	setLifetimeLimit(s, "40Gi")
	waitingLifetimeRequest(s, fx["namespace"], fx["reservation"])
}

func refusalWrites(t *testing.T, s testServer, patches, deletes int) {
	t.Helper()
	k := s.kube
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.writes) != 0 {
		t.Errorf("unexpected API updates: got %d, want zero", len(k.writes))
	}
	if len(k.created) != 0 || len(k.patches) != patches || len(k.deleted) != deletes {
		t.Errorf("reservation writes: got %d creates, %d patches, %d deletes; want 0, %d, %d",
			len(k.created), len(k.patches), len(k.deleted), patches, deletes)
	}
}

func refusalNoWrites(t *testing.T, s testServer, _ map[string]string) {
	t.Helper()
	refusalWrites(t, s, 0, 0)
}

func refusalExpiry(duration time.Duration, patches int) func(*testing.T, testServer, map[string]string) {
	return func(t *testing.T, s testServer, fx map[string]string) {
		t.Helper()
		refusalWrites(t, s, patches, 0)
		a := s.kube.get(fx["namespace"], fx["reservation"])
		if a == nil || a.Status.ExpiresAt == nil || !a.Status.ExpiresAt.Time.Equal(a.CreationTimestamp.Add(duration)) {
			t.Errorf("expected reservation expiry %s after creation", duration)
		}
	}
}

func refusalReleased(patches int) func(*testing.T, testServer, map[string]string) {
	return func(t *testing.T, s testServer, fx map[string]string) {
		t.Helper()
		refusalWrites(t, s, patches, 1)
		if s.kube.get(fx["namespace"], fx["reservation"]) != nil {
			t.Error("reservation still present after release")
		}
	}
}

func refusalUndecided(t *testing.T, s testServer, fx map[string]string) {
	t.Helper()
	refusalNoWrites(t, s, fx)
	a := s.kube.get(fx["namespace"], fx["reservation"])
	if a == nil || a.Spec.Kind != v1alpha1.KindLifetime || a.Spec.Approval != nil {
		t.Error("expected an undecided Lifetime request after refusal")
	}
}
