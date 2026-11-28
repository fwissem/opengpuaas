package portal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/dra-gpu-portal/internal/auth"
)

// The namespace writes of the Admin view, on the namespaces and quotas page:
// Enable namespace sets the opt-in label to OptInValue, Disable namespace
// removes it, and the maximum duration sets or removes the annotation
// AnnotationMaxDuration. Nothing else of a namespace is ever written. The
// portal's ClusterRole grants patch on namespaces for this; the admission
// policy portal-namespace-protection (deploy/base/policies) holds the
// portal's ServiceAccount to these two keys and keeps it off the system
// namespaces, and the namespace fence check (admin_fence.go) keeps these
// writes disabled until it has seen the policy do so. The handlers check
// the same rules first, for a clear message.
//
// A portal administrator (gaas-admin) has no right on namespaces of their
// own: these writes are the portal's, made after IsAdminFresh, the CSRF and
// origin checks (mutatingAdmin), each logged and recorded as an event in the
// namespace.
const (
	routeAdminNamespaces           = "/admin/namespaces"
	routeAdminNamespaceEnable      = routeAdminNamespaces + "/{namespace}/enable"
	routeAdminNamespaceDisable     = routeAdminNamespaces + "/{namespace}/disable"
	routeAdminNamespaceMaxDuration = routeAdminNamespaces + "/{namespace}/max-duration"

	reasonAdminNamespaceEnabled  = "AdminNamespaceEnabled"
	reasonAdminNamespaceDisabled = "AdminNamespaceDisabled"
	reasonAdminMaxDurationSet    = "AdminMaxDurationSet"

	// fieldMaxDuration is the new maximum ("" removes the annotation),
	// fieldPrevious the annotation's value the page showed ("" for none).
	fieldMaxDuration = "maxDuration"
	fieldPrevious    = "previous"

	resourceNamespaces = "namespaces"
	// namespaceWriteAttempts bounds the tries of one namespace write: each
	// reads the namespace and patches it with the resourceVersion read, so a
	// concurrent change (the platform adds its own annotations) makes the
	// patch fail with a conflict, and the next try starts from the new
	// version; nothing is ever overwritten.
	namespaceWriteAttempts = 3

	textSystemNamespace = "The portal does not change system namespaces (default, openshift, openshift-* and kube-*). A cluster administrator does that with oc."
)

// isSystemNamespace tells whether the portal must never write namespace
// name: the names portal-namespace-protection refuses.
func isSystemNamespace(name string) bool {
	return name == "default" || name == "openshift" || strings.HasPrefix(name, "openshift-") || strings.HasPrefix(name, "kube-")
}

// namespaceFlow is the flow of the namespace writes of namespace ns.
func namespaceFlow(ns string) assignmentFlow {
	return assignmentFlow{back: routeAdminQuotas + "#" + ns, backText: "Back to namespaces and quotas", active: "admin", admin: true}
}

// namespaceRef is the event reference of namespace n. The event is
// recorded in n itself, where its members see it (a v1 event must be in
// its object's namespace, so the reference names it too).
func namespaceRef(n *corev1.Namespace) *corev1.ObjectReference {
	return &corev1.ObjectReference{Kind: "Namespace", APIVersion: "v1", Name: n.Name, Namespace: n.Name, UID: n.UID}
}

// namespaceChange is one namespace write: it sets the key of field
// (fieldLabels or fieldAnnotations) to value, or removes it when value is
// nil. check, when set, may refuse the write on the namespace as read.
type namespaceChange struct {
	what, reason string
	field, key   string
	value        *string
	check        func(n *corev1.Namespace) (refusal string)
	// message is the event's message.
	message string
}

// The metadata fields a namespace write may touch.
const (
	fieldLabels      = "labels"
	fieldAnnotations = "annotations"
)

// namespaceKeyPatch is the merge patch of a namespace write: the one key of
// field, and the resourceVersion read, which the API server takes as a
// precondition (409 if the namespace changed since). It is written out
// rather than computed from the object, so that it can never hold another
// key, or null out a whole map.
func namespaceKeyPatch(resourceVersion, field, key string, value *string) client.Patch {
	b, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": resourceVersion,
		field:             map[string]*string{key: value},
	}})
	if err != nil {
		panic(err) // a map of strings always marshals
	}
	return client.RawPatch(types.MergePatchType, b)
}

func (s *Server) handleAdminNamespaceEnable(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	value := OptInValue
	s.writeNamespace(w, r, id, namespaceChange{
		what: "enable", reason: reasonAdminNamespaceEnabled, field: fieldLabels, key: s.cfg.OptInLabel, value: &value,
		message: fmt.Sprintf("namespace enabled for GPU assignments (label %s=%s) by administrator %s through the portal",
			s.cfg.OptInLabel, OptInValue, id.User),
	})
}

func (s *Server) handleAdminNamespaceDisable(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	s.writeNamespace(w, r, id, namespaceChange{
		what: "disable", reason: reasonAdminNamespaceDisabled, field: fieldLabels, key: s.cfg.OptInLabel,
		message: fmt.Sprintf("namespace disabled for GPU assignments (label %s removed) by administrator %s through the portal; "+
			"its admitted assignments keep their GPUs and cannot be renewed", s.cfg.OptInLabel, id.User),
	})
}

func (s *Server) handleAdminNamespaceMaxDuration(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	// The value is read before anything is written: a bad one is refused
	// without an API call.
	raw := strings.TrimSpace(r.PostFormValue(fieldMaxDuration))
	previous := r.PostFormValue(fieldPrevious)
	c := namespaceChange{what: "maximum duration", reason: reasonAdminMaxDurationSet, field: fieldAnnotations, key: AnnotationMaxDuration,
		message: fmt.Sprintf("maximum duration of GPU assignments reset to the default (annotation %s removed) by administrator %s through the portal",
			AnnotationMaxDuration, id.User),
		check: func(n *corev1.Namespace) string {
			if n.Annotations[AnnotationMaxDuration] != previous {
				return "The maximum duration of the namespace changed since you looked at it. Nothing was done; look at it again."
			}
			return ""
		},
	}
	if raw != "" {
		d, err := parseDuration(raw)
		if err == nil && d > s.cfg.MaxDuration {
			err = fmt.Errorf("enter at most %s, the cluster's maximum (--max-duration)", formatDuration(s.cfg.MaxDuration))
		}
		if err != nil {
			if s.allowWrite(w, r, id) {
				s.writeRefusedIn(w, r, id, namespaceFlow(r.PathValue("namespace")), http.StatusUnprocessableEntity, "Maximum duration refused",
					"The maximum duration is not valid: "+err.Error()+"; leave it empty to use the default.")
			}
			return
		}
		// A form gpuassignment-policy reads (its maxDurationValid) and
		// portal-namespace-protection admits: digits and units, whole
		// seconds, positive, at most --max-duration.
		value := formatDuration(d)
		c.value = &value
		c.message = fmt.Sprintf("maximum duration of GPU assignments set to %s (annotation %s) by administrator %s through the portal",
			value, AnnotationMaxDuration, id.User)
	}
	s.writeNamespace(w, r, id, c)
}

// writeNamespace makes the namespace write c on the namespace of the path:
// the rate limit, the name (404 when it is not one), the system namespaces
// (403), the namespace fence (503), then up to namespaceWriteAttempts
// tries of read, check and merge patch of the one key with the
// resourceVersion read (namespaceKeyPatch). A namespace that already holds
// the value is not written. It ends with the audit line and the event, and
// a redirect to the page.
func (s *Server) writeNamespace(w http.ResponseWriter, r *http.Request, id auth.Identity, c namespaceChange) {
	if !s.allowWrite(w, r, id) {
		return
	}
	ctx := r.Context()
	ns := r.PathValue("namespace")
	if len(validation.IsDNS1123Label(ns)) > 0 {
		s.refuseNotFound(w, r)
		return
	}
	f := namespaceFlow(ns)
	if isSystemNamespace(ns) {
		s.log.Info("admin namespace write refused: a system namespace", "user", id.User, "namespace", ns, "write", c.what)
		s.writeRefusedIn(w, r, id, f, http.StatusForbidden, "Namespace refused", textSystemNamespace)
		return
	}
	if !s.namespaceWritesEnabled(w, r, id, f) {
		return
	}
	for attempt := 1; ; attempt++ {
		var obj corev1.Namespace
		if err := s.kube.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
			if apierrors.IsNotFound(err) {
				s.refuseNotFound(w, r)
				return
			}
			s.log.Error("reading a namespace failed", "namespace", ns, "error", err)
			s.refuseUnavailable(w, r)
			return
		}
		if c.check != nil {
			if refusal := c.check(&obj); refusal != "" {
				s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked", refusal)
				return
			}
		}
		m := obj.Labels
		if c.field == fieldAnnotations {
			m = obj.Annotations
		}
		cur, has := m[c.key]
		if (c.value == nil && !has) || (c.value != nil && has && cur == *c.value) {
			s.log.Info("admin namespace write: nothing to change", "user", id.User, "namespace", ns, "write", c.what)
			http.Redirect(w, r, f.back, http.StatusSeeOther)
			return
		}
		err := s.kube.Patch(ctx, &obj, namespaceKeyPatch(obj.ResourceVersion, c.field, c.key, c.value))
		if apierrors.IsConflict(err) && attempt < namespaceWriteAttempts {
			s.log.Info("admin namespace write: the namespace changed meanwhile, trying again", "user", id.User, "namespace", ns, "write", c.what, "attempt", attempt)
			continue
		}
		if err != nil {
			s.namespaceWriteRefused(w, r, id, f, c.what, err)
			return
		}
		value := ""
		if c.value != nil {
			value = *c.value
		}
		s.adminAudit(ctx, id, verbPatch, resourceNamespaces, ns, ns, namespaceRef(&obj), c.reason, c.message,
			"change", c.what, "field", c.field, "key", c.key, "value", value, "removed", c.value == nil)
		http.Redirect(w, r, f.back, http.StatusSeeOther)
		return
	}
}

// namespaceWriteRefused answers an API refusal of a namespace write, or a
// failure.
func (s *Server) namespaceWriteRefused(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, what string, err error) {
	if apierrors.IsConflict(err) {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, "Changed since you looked",
			"The namespace kept changing while the portal wrote it. Nothing was done; try again.")
		return
	}
	if code, msg, ok := apiRefusal(err); ok {
		s.log.Warn("an admin namespace write was refused by the API", "user", id.User, "write", what, "error", err)
		s.writeRefusedIn(w, r, id, f, code, "Namespace change refused", msg)
		return
	}
	if apierrors.IsNotFound(err) {
		s.refuseNotFound(w, r)
		return
	}
	s.log.Error("a namespace write failed", "user", id.User, "write", what, "error", err)
	s.refuseWriteFailed(w, r, "the namespace could not be written", err)
}

// namespaceWritesEnabled answers 503 with the reason when the namespace
// fence check has disabled the namespace writes.
func (s *Server) namespaceWritesEnabled(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow) bool {
	reason := s.namespaceWritesDisabled()
	if reason == "" {
		return true
	}
	s.log.Info("admin namespace write refused: namespace writes are disabled", "user", id.User, "reason", reason)
	s.writeRefusedIn(w, r, id, f, http.StatusServiceUnavailable, "Namespace writes disabled", reason)
	return false
}
