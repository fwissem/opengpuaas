package portal

import (
	"context"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The quota fence check. The portal's ClusterRole lets it write any
// ResourceQuota; the admission policy portal-quota-protection holds it to
// the GPU quotas it manages, but only if the policy names the portal's real
// identity (an overlay that renames the namespace must patch the literal).
// So the portal checks, at start and every QuotaFenceInterval, that the API
// server denies it a quota it must never write: a server dry run create of
// a quota with a CPU limit and no label in its own namespace. Until a check
// sees that denial, the Admin view's quota writes are disabled: the quotas
// page says why and the writes answer 503.
const (
	// QuotaFenceInterval is the time between two checks.
	QuotaFenceInterval = 10 * time.Minute
	// fenceDenial is the message of portal-quota-protection's label rule,
	// which the probe breaks first.
	fenceDenial = "the GPU portal may write only the quotas it manages"
	// fenceProbeName is the name of the probe quota (never stored).
	fenceProbeName = "portal-fence-check"
	// fenceNotChecked is the reason before the first check.
	fenceNotChecked = "The check that the admission policy portal-quota-protection constrains the portal has not run yet."
)

// fenceState is the state of the last check of a fence.
type fenceState struct {
	mu sync.Mutex
	// reason is why the fenced writes are disabled; empty when the last
	// check passed.
	reason string
}

// quotaWritesDisabled returns why the Admin view's quota writes are
// disabled, or "" when they are enabled.
func (s *Server) quotaWritesDisabled() string {
	s.fence.mu.Lock()
	defer s.fence.mu.Unlock()
	return s.fence.reason
}

// CheckQuotaFence runs the check once and records its result. A failed
// check logs a warning.
func (s *Server) CheckQuotaFence(ctx context.Context) {
	reason := s.fenceProbe(ctx)
	s.fence.mu.Lock()
	was := s.fence.reason
	s.fence.reason = reason
	s.fence.mu.Unlock()
	switch {
	case reason != "":
		s.log.Warn("quota writes of the Admin view are disabled", "reason", reason)
	case was != "":
		s.log.Info("the quota fence check passed: quota writes of the Admin view are enabled", "namespace", s.cfg.Namespace)
	}
}

// RunFences checks the quota fence at once, then every QuotaFenceInterval
// until ctx is done.
func (s *Server) RunFences(ctx context.Context) {
	s.CheckQuotaFence(ctx)
	t := time.NewTicker(QuotaFenceInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.CheckQuotaFence(ctx)
		}
	}
}

// fenceProbe makes the dry run and returns "" when the policy denied it,
// else why quota writes must stay disabled.
func (s *Server) fenceProbe(ctx context.Context) string {
	if s.cfg.Namespace == "" {
		return "The portal does not know its own namespace, so it cannot check that the admission policy portal-quota-protection constrains it."
	}
	q := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: fenceProbeName, Namespace: s.cfg.Namespace},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceLimitsCPU: resource.MustParse("1")}},
	}
	cctx, cancel := context.WithTimeout(ctx, cmpOr(s.cfg.RequestTimeout, DefaultRequestTimeout))
	defer cancel()
	err := s.kube.Create(cctx, q, client.DryRunAll)
	switch {
	case err == nil:
		return "The API server admitted a quota the portal must never write (a dry run in namespace " + s.cfg.Namespace +
			"): the admission policy portal-quota-protection is missing or names another identity than the portal's ServiceAccount."
	case apierrors.IsForbidden(err) && strings.Contains(err.Error(), fenceDenial):
		return ""
	default:
		return "The check that the admission policy portal-quota-protection constrains the portal failed: " + truncateMessage(err.Error())
	}
}
