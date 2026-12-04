package portal

import (
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
)

// "Reclaim now" in the Admin view (docs/architecture.md, section 5,
// "Withdrawn access", point 5): the administrator's explicit, confirmed
// action that stops the pods using a reservation at once. The portal writes
// the annotation the controller honours (v1alpha1.AnnotationReclaim), then
// deletes the reservation; the controller stops the pods that use its claim
// and releases it. Who reclaimed is recorded here (AdminReclaimed), never
// read from the annotation.
const (
	routeAdminReclaim = "/admin/assignments/{namespace}/{name}/reclaim"
	// fieldReason is the confirmation form's reason, required.
	fieldReason = "reason"
	// reasonAdminReclaimed records the administrator's reclaim on the
	// reservation.
	reasonAdminReclaimed = "AdminReclaimed"
	// verbReclaim is the verb of the confirmation page and its refusals.
	verbReclaim = "Reclaim now"
)

// reclaimFlow is the flow of Reclaim now for ga: the Admin view's, posting to
// the reclaim route.
func reclaimFlow(ga *v1alpha1.GPUReservation) assignmentFlow {
	f := adminFlow(ga)
	f.action, f.verb = "/admin/assignments/"+ga.Namespace+"/"+ga.Name+"/reclaim", verbReclaim
	return f
}

// handleAdminReclaimConfirm is GET on the reclaim route: the confirmation,
// with its required reason, for the version (uid) the table showed. It
// writes nothing.
func (s *Server) handleAdminReclaimConfirm(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	ga := s.confirmTarget(w, r, id)
	if ga == nil {
		return
	}
	s.renderConfirmIn(w, r, id, reclaimFlow(ga), ga)
}

// handleAdminReclaim reclaims the reservation the form names: after the
// fresh checks of the administrator's patch and delete rights on it (the
// portal makes no write the administrator could not make with oc), it
// annotates it (with the optimistic lock on the version read), then deletes
// it unless it is already being deleted, and records AdminReclaimed.
func (s *Server) handleAdminReclaim(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ga := s.adminAssignmentTarget(w, r, id, fresh, verbPatch)
	if ga == nil {
		return
	}
	ctx := r.Context()
	ok, err := fresh.CanFresh(ctx, id, verbDelete, auth.APIGroup, resourceAssignments, ga.Namespace, ga.Name)
	if err != nil {
		s.log.Error("access review failed", "user", id.User, "namespace", ga.Namespace, "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	if !ok {
		s.log.Info("admin write refused: the administrator lacks delete on the gpureservation", "path", r.URL.Path, "user", id.User, "namespace", ga.Namespace)
		s.refuseNotAllowed(w, r, ga.Namespace)
		return
	}
	f := reclaimFlow(ga)
	uid := r.PostFormValue(fieldUID)
	if !uidPattern.MatchString(uid) {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, verbReclaim+" refused", "The form does not say which reservation to reclaim; open the page again.")
		return
	}
	if types.UID(uid) != ga.UID {
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, changedTitle, changedMessage)
		return
	}
	reason := strings.TrimSpace(r.PostFormValue(fieldReason))
	value, err := controller.ReclaimValue(s.now(), reason)
	if err != nil {
		s.writeRefusedIn(w, r, id, f, http.StatusUnprocessableEntity, verbReclaim+" refused",
			"Give the reason in one line of at most 200 characters ("+err.Error()+"). Nothing was done.")
		return
	}
	before := ga.DeepCopy()
	metav1.SetMetaDataAnnotation(&ga.ObjectMeta, v1alpha1.AnnotationReclaim, value)
	if err := s.kube.Patch(ctx, ga, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		s.reclaimRefused(w, r, id, f, ga, "", err)
		return
	}
	if ga.DeletionTimestamp.IsZero() {
		uid := ga.UID
		if err := s.kube.Delete(ctx, ga, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
			// The annotation alone does nothing: a retry finishes the reclaim.
			s.adminAudit(ctx, id, verbPatch, resourceAssignments, ga.Namespace, ga.Name, nil, "", "", "reason", reason)
			s.reclaimRefused(w, r, id, f, ga, "The reservation is marked for reclaim but was not deleted, so nothing is stopped yet; try again. ", err)
			return
		}
	}
	s.adminAudit(ctx, id, verbDelete, resourceAssignments, ga.Namespace, ga.Name, assignmentRef(ga),
		reasonAdminReclaimed, "Reclaimed by administrator "+id.User+" through the portal: "+reason, "reason", reason)
	redirectDone(w, r, f.back, "reclaimed")
}

// reclaimedNotice says, while a reclaimed reservation is being released, why
// its pods are stopped; "" otherwise.
func reclaimedNotice(ga *v1alpha1.GPUReservation) string {
	if ga.DeletionTimestamp.IsZero() {
		return ""
	}
	rc, err := controller.ParseReclaim(ga.Annotations[v1alpha1.AnnotationReclaim])
	if err != nil {
		return ""
	}
	return "Reclaimed by an administrator: " + rc.Reason
}

// reclaimRefused answers a failed write of Reclaim now; done says what was
// already written.
func (s *Server) reclaimRefused(w http.ResponseWriter, r *http.Request, id auth.Identity, f assignmentFlow, ga *v1alpha1.GPUReservation, done string, err error) {
	switch {
	case apierrors.IsConflict(err):
		s.writeRefusedIn(w, r, id, f, http.StatusConflict, changedTitle, done+changedMessage)
	case apierrors.IsNotFound(err):
		s.refuseNotFound(w, r)
	default:
		code, msg, ok := apiRefusal(err)
		if !ok {
			code, msg = http.StatusBadGateway, "The change could not be made: "+writeFailReason(err)+"."
		}
		s.log.Error("reclaiming a reservation failed", "user", id.User, "namespace", ga.Namespace, "name", ga.Name, "error", err)
		s.writeRefusedIn(w, r, id, f, code, verbReclaim+" refused", done+msg)
	}
}
