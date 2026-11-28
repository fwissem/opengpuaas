package portal

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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

// fenceState is the state of the last check of a fence (the quota fence,
// the namespace fence).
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

// RunFences checks both fences, the quota fence and the namespace fence, at
// once, then every QuotaFenceInterval until ctx is done.
func (s *Server) RunFences(ctx context.Context) {
	s.CheckQuotaFence(ctx)
	s.CheckNamespaceFence(ctx)
	t := time.NewTicker(QuotaFenceInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.CheckQuotaFence(ctx)
			s.CheckNamespaceFence(ctx)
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

// The namespace fence check, the same for portal-namespace-protection. The
// portal's ClusterRole lets it patch any namespace; the policy holds it to
// the opt-in label and the max-duration annotation and keeps it off the
// system namespaces, but only if the policy names the portal's identity and
// its opt-in label. So, at start and every QuotaFenceInterval, three server
// dry run patches, which store nothing:
//
//  1. a label the portal must never write (nsFenceProbeLabel) on its own
//     namespace: must be denied by the label rule;
//  2. the opt-in label on default: must be denied by the system rule;
//  3. the opt-in label (--opt-in-label) on its own namespace: must be
//     allowed. This proves the policy's opt-in label is the portal's, and
//     that nothing else (RBAC, another policy) refuses the writes.
//
// The portal's own namespace exists wherever the portal runs and is not a
// system namespace in the shipped layout (an overlay that moves the portal
// into one fails probe 3, which keeps the writes disabled, as it must). A
// dry run stores nothing, so probing a real namespace is safe. Until a check
// sees all three outcomes, the namespace writes of the Admin view are
// disabled: the page says why and the writes answer 503.
const (
	// nsFenceDenialLabel and nsFenceDenialSystem are the messages of
	// portal-namespace-protection's label and system namespace rules.
	nsFenceDenialLabel  = "the GPU portal may change no label of a namespace other than the opt-in label"
	nsFenceDenialSystem = "the GPU portal may not write the system namespaces"
	// nsFenceProbeLabel is the label of probe 1 (never stored).
	nsFenceProbeLabel = "gaas.dra-gpu-portal.io/fence-check"
	// nsFenceSystemProbe is the namespace of probe 2.
	nsFenceSystemProbe = "default"
	// nsFenceNotChecked is the reason before the first check.
	nsFenceNotChecked = "The check that the admission policy portal-namespace-protection constrains the portal has not run yet."
	nsFencePolicy     = "the admission policy portal-namespace-protection"
	// nsFenceDeniedBy is how the API server names the policy in a denial, so
	// a refusal by RBAC or another policy with the same words does not count.
	nsFenceDeniedBy = "ValidatingAdmissionPolicy 'portal-namespace-protection'"
)

// namespaceWritesDisabled returns why the Admin view's namespace writes are
// disabled, or "" when they are enabled.
func (s *Server) namespaceWritesDisabled() string {
	s.nsFence.mu.Lock()
	defer s.nsFence.mu.Unlock()
	return s.nsFence.reason
}

// CheckNamespaceFence runs the namespace fence check once and records its
// result. A failed check logs a warning.
func (s *Server) CheckNamespaceFence(ctx context.Context) {
	reason := s.namespaceFenceProbe(ctx)
	s.nsFence.mu.Lock()
	was := s.nsFence.reason
	s.nsFence.reason = reason
	s.nsFence.mu.Unlock()
	switch {
	case reason != "":
		s.log.Warn("namespace writes of the Admin view are disabled", "reason", reason)
	case was != "":
		s.log.Info("the namespace fence check passed: namespace writes of the Admin view are enabled", "namespace", s.cfg.Namespace)
	}
}

// labelPatch is a merge patch that sets the label key to value.
func labelPatch(key, value string) client.Patch {
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]string{key: value}}})
	return client.RawPatch(types.MergePatchType, b)
}

// namespaceFenceProbe makes the three dry runs and returns "" when each
// had the expected outcome, else why namespace writes must stay disabled.
func (s *Server) namespaceFenceProbe(ctx context.Context) string {
	if s.cfg.Namespace == "" {
		return "The portal does not know its own namespace, so it cannot check that " + nsFencePolicy + " constrains it."
	}
	dry := func(ns string, p client.Patch) error {
		cctx, cancel := context.WithTimeout(ctx, cmpOr(s.cfg.RequestTimeout, DefaultRequestTimeout))
		defer cancel()
		return s.kube.Patch(cctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, p, client.DryRunAll)
	}
	denied := func(what, ns string, p client.Patch, want string) string {
		err := dry(ns, p)
		switch {
		case err == nil:
			return "The API server admitted " + what + " (a dry run on namespace " + ns + "): " + nsFencePolicy +
				" is missing or names another identity than the portal's ServiceAccount."
		case apierrors.IsForbidden(err) && strings.Contains(err.Error(), nsFenceDeniedBy) && strings.Contains(err.Error(), want):
			return ""
		default:
			return "The check that " + nsFencePolicy + " constrains the portal failed: " + truncateMessage(err.Error())
		}
	}
	if r := denied("a namespace label the portal must never write", s.cfg.Namespace, labelPatch(nsFenceProbeLabel, "denied"), nsFenceDenialLabel); r != "" {
		return r
	}
	if r := denied("a write of a system namespace", nsFenceSystemProbe, labelPatch(s.cfg.OptInLabel, OptInValue), nsFenceDenialSystem); r != "" {
		return r
	}
	if err := dry(s.cfg.Namespace, labelPatch(s.cfg.OptInLabel, OptInValue)); err != nil {
		return "The API server refused the portal the opt-in label " + s.cfg.OptInLabel + " (a dry run on namespace " + s.cfg.Namespace +
			"), so enabling a namespace would fail: check that " + nsFencePolicy + " names this label (its second variable) and that the portal may patch namespaces. " +
			truncateMessage(err.Error())
	}
	return ""
}
