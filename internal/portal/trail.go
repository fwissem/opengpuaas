package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// The trail of the administrators' writes to a GPUPool or a GPUTeam is one
// annotation of the written object, appended in the same Update as the
// change, so neither exists without the other and it lives and dies with the
// object (docs/architecture.md, decision on the trail). An annotation does not
// move metadata.generation: a spec changed with oc does, and then
// changedOutside tells. The portal's log line and the Event stay the audit
// record; the API server's audit log is the tamper-evident one.
const (
	annotationTrail = "opengpuaas.io/trail"
	// trailKeep is the number of entries kept, trailWhatMax and trailByMax
	// the longest text of an entry in characters, trailMaxBytes the bound
	// of the annotation.
	trailKeep     = 20
	trailWhatMax  = 200
	trailByMax    = 64
	trailMaxBytes = 8 << 10
)

// trailEntry is one write: when (RFC 3339, UTC), by whom, what, and the
// generation the object has after it.
type trailEntry struct {
	At         string `json:"at"`
	By         string `json:"by"`
	What       string `json:"what"`
	Generation int64  `json:"generation"`
}

// trailOf returns the entries, oldest first; none when the annotation is
// absent or not a trail (it is then replaced by the next entry).
func trailOf(obj metav1.Object) []trailEntry {
	var entries []trailEntry
	if err := json.Unmarshal([]byte(obj.GetAnnotations()[annotationTrail]), &entries); err != nil {
		return nil
	}
	return entries
}

// addTrail appends e, keeping the last trailKeep entries and the annotation
// under trailMaxBytes.
func addTrail(obj metav1.Object, e trailEntry) {
	e.What, e.By = shorten(e.What, trailWhatMax), shorten(e.By, trailByMax)
	entries := append(trailOf(obj), e)
	if len(entries) > trailKeep {
		entries = entries[len(entries)-trailKeep:]
	}
	for {
		data, err := json.Marshal(entries)
		// Cannot fail for strings and numbers; a trail that cannot be written is dropped, never the change.
		if err != nil {
			return
		}
		if len(data) < trailMaxBytes || len(entries) == 1 {
			ann := obj.GetAnnotations()
			if ann == nil {
				ann = map[string]string{}
			}
			ann[annotationTrail] = string(data)
			obj.SetAnnotations(ann)
			return
		}
		entries = entries[1:]
	}
}

// shorten cuts s to at most n characters.
func shorten(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// changedOutside tells whether the spec was changed since the portal's last
// entry (the object's generation is past it, as when someone used oc), and
// when that entry was written. An object with no entry says nothing.
func changedOutside(obj metav1.Object) (since string, changed bool) {
	entries := trailOf(obj)
	if len(entries) == 0 {
		return "", false
	}
	last := entries[len(entries)-1]
	return trailTime(last.At), obj.GetGeneration() > last.Generation
}

// trailTime writes the time of an entry in RFC 3339 UTC, to the second,
// which the pages show as a <time> (withLocalTimes), or as stored when it is
// not a time.
func trailTime(at string) string {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return at
	}
	return t.UTC().Format(time.RFC3339)
}

// trailRow is an entry of the page's Trail table.
type trailRow struct{ When, By, What string }

// trailRows are the entries of obj, newest first.
func trailRows(obj metav1.Object) []trailRow {
	entries := trailOf(obj)
	rows := make([]trailRow, 0, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		rows = append(rows, trailRow{When: trailTime(entries[i].At), By: entries[i].By, What: entries[i].What})
	}
	return rows
}

// Names of the writes of the Pools and Teams pages, for the audit line and
// the form fields (one place, so that a page and its handler agree).
const (
	verbUpdate       = "update"
	resourceGPUPools = "gpupools"
	resourceGPUTeams = "gputeams"
	formVersion      = "resourceVersion"
	formEnabled      = "enabled"
	formTeamQuota    = "teamQuota"
	formMode         = "mode"
	formDisplayName  = "displayName"
	formAccess       = "access"
	formPoolDefault  = "poolDefault"
	formQuota        = "quota"
	formCapPrefix    = "cap."
	changedTitle     = "Changed since you looked"
	changedAdminText = "The object was changed since you opened the page (in the portal, or with oc). " +
		"Nothing was done; reload the page, look at the new values and try again."
	invalidTitle = "The values were refused"
	// The end of a write that nobody knows. The page to look at is opened, not
	// reloaded: a reload would send the write again.
	notConfirmedTitle = "Change not confirmed"
	notConfirmedText  = "Change not confirmed. Open the page in a minute before you try again."
	maxInvalidMessage = 300

	// formStrictOrderShown marks a form that shows the strict order box
	// (whole-card pools): only then does formStrictOrder's absence mean off.
	formStrictOrderShown = "strictOrderShown"
	formStrictOrder      = "strictOrder"
)

// newTrailEntry is the entry of a write by id that leaves the object at
// generation. Its time is exact: commitAdmin knows its own write by it.
func (s *Server) newTrailEntry(id auth.Identity, what string, generation int64) trailEntry {
	return trailEntry{At: s.now().UTC().Format(time.RFC3339Nano), By: id.User, What: what, Generation: generation}
}

// adminRefuse shows the message page of a refused write of the Admin view,
// leading back to back.
func (s *Server) adminRefuse(
	w http.ResponseWriter, r *http.Request, id auth.Identity, back, backText string, code int, title, msg string,
) {
	flow := assignmentFlow{back: back, backText: backText, active: "admin", section: adminSection(back), admin: true}
	s.writeRefusedIn(w, r, id, flow, code, title, msg)
}

// adminSection is the menu entry of the Admin page a refusal leads back to
// (round 6: the refused page keeps its section current).
func adminSection(back string) string {
	for route, section := range map[string]string{
		routeAdminNamespaces: "teams", routeAdminPools: "pools", routeAdminNewPool: "pools", routeAdminTeams: "teams",
		routeAdminApprovals: "home", routeAdminSettings: "settings",
	} {
		if strings.HasPrefix(back, route) {
			return section
		}
	}
	return "assignments"
}

// commitAdmin writes obj, a Create when create is set, else an Update, and
// answers as adminWritten does. obj carries the trail entry of this write: after
// an answer that leaves open whether it was made, commitAdmin looks for it, and
// without that proof says that the change is not confirmed.
func (s *Server) commitAdmin(
	w http.ResponseWriter, r *http.Request, id auth.Identity, obj client.Object, create bool, back, backText string,
) bool {
	sent := obj.DeepCopyObject().(client.Object)
	var err error
	if create {
		err = s.kube.Create(r.Context(), obj)
	} else {
		err = s.kube.Update(r.Context(), obj)
	}
	if !answerLost(err) {
		return s.adminWritten(w, r, id, err, obj, false, back, backText)
	}
	uid, readErr := s.readBackAdmin(r.Context(), sent)
	if readErr != nil {
		s.logUnknownEnd(r, id, sent, create, err, readErr)
		s.adminRefuse(w, r, id, back, backText, http.StatusBadGateway, notConfirmedTitle, notConfirmedText)
		return false
	}
	obj.SetUID(uid)
	return true
}

// logUnknownEnd logs a write of sent that may have been made, in the words of
// the line of one that was (auditWithin).
func (s *Server) logUnknownEnd(r *http.Request, id auth.Identity, sent client.Object, create bool, err, readErr error) {
	verb, resource, what := verbUpdate, resourceGPUPools, ""
	if create {
		verb = verbCreate
	}
	switch sent.(type) {
	case *v1alpha1.GPUTeam:
		resource = resourceGPUTeams
	case *v1alpha1.GPUReservation:
		resource = resourceAssignments
	}
	if entries := trailOf(sent); len(entries) > 0 {
		what = entries[len(entries)-1].What
	}
	s.log.Warn("admin write not confirmed: it may have been made", "admin", id.User, "verb", verb, "resource", resource,
		"object", sent.GetName(), "namespace", sent.GetNamespace(), "what", what, "path", r.URL.Path, "error", err, "readBack", readFailure(readErr))
}

// readBackAdmin returns the UID of the stored object when it holds the write of
// sent: the same object, not being deleted, with the same spec and the trail
// entry of this write. It reads in its own time: the request's may be what ran
// out.
func (s *Server) readBackAdmin(ctx context.Context, sent client.Object) (types.UID, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolReadBackTimeout)
	defer cancel()
	var got client.Object
	var same func() bool
	switch o := sent.(type) {
	case *v1alpha1.GPUPool:
		have := &v1alpha1.GPUPool{}
		got, same = have, func() bool { return equality.Semantic.DeepEqual(have.Spec, o.Spec) }
	case *v1alpha1.GPUTeam:
		have := &v1alpha1.GPUTeam{}
		got, same = have, func() bool { return equality.Semantic.DeepEqual(have.Spec, o.Spec) }
	case *v1alpha1.GPUReservation:
		have := &v1alpha1.GPUReservation{}
		got, same = have, func() bool { return equality.Semantic.DeepEqual(have.Spec, o.Spec) }
	default:
		return "", errNotProven
	}
	if err := s.kube.Get(ctx, client.ObjectKeyFromObject(sent), got); err != nil {
		return "", err
	}
	entries := trailOf(sent)
	sameObject := got.GetUID() != "" && (sent.GetUID() == "" || got.GetUID() == sent.GetUID()) && got.GetDeletionTimestamp() == nil
	if !sameObject || len(entries) == 0 || !slices.Contains(trailOf(got), entries[len(entries)-1]) || !same() {
		return "", errNotProven
	}
	return got.GetUID(), nil
}

// adminWritten tells whether an administrator's write, which returned err,
// was made, and otherwise writes the refusal: a conflict (the object moved
// since the page was read, or exists already: obj names it) is 409, a
// refusal of the CRD or of a policy 422 with its words, a missing object
// 404, any other failure the 502 page, whose detail is logged, not shown.
// asUser says who wrote. The administrator's own token (asUser): a
// Forbidden is 403 with the API's words (the portal's fresh review allowed
// the write, so a token scope or a policy refused it: logged), and an
// Unauthorized (the session's token no longer valid) asks to sign in again.
// The portal's ServiceAccount: a Forbidden is the portal's own failure, a
// 502 like any other, so the page never shows its name or rights.
func (s *Server) adminWritten(
	w http.ResponseWriter, r *http.Request, id auth.Identity, err error, obj client.Object, asUser bool, back, backText string,
) bool {
	switch {
	case asUser && apierrors.IsForbidden(err):
		s.log.Warn("an admin write was refused by the cluster", "path", r.URL.Path, "user", id.User,
			"reason", apierrors.ReasonForError(err), "message", apiMessage(err))
		s.adminRefuse(w, r, id, back, backText, http.StatusForbidden, "Change refused",
			"The cluster refused the change: "+apiMessage(err)+". Nothing was changed.")
		return false
	case asUser && apierrors.IsUnauthorized(err):
		s.log.Info("an admin write was refused: the session's token is not valid", "path", r.URL.Path, "user", id.User)
		s.refuseAuth(w, r, fmt.Errorf("%w: the cluster refused the token", auth.ErrUnauthenticated))
		return false
	}
	switch {
	case err == nil:
		return true
	case apierrors.IsAlreadyExists(err):
		s.adminRefuse(w, r, id, back, backText, http.StatusConflict, "Created meanwhile", s.existsText(r.Context(), obj))
	case apierrors.IsConflict(err):
		s.adminRefuse(w, r, id, back, backText, http.StatusConflict, changedTitle, changedAdminText)
	case apierrors.IsInvalid(err):
		s.adminRefuse(w, r, id, back, backText, http.StatusUnprocessableEntity, invalidTitle,
			"The cluster did not accept the values: "+apiMessage(err))
	case apierrors.IsNotFound(err):
		s.refuseNotFound(w, r)
	default:
		s.log.Error("an admin write failed", "path", r.URL.Path, "user", id.User, "error", err)
		s.refuseWriteFailed(w, r, "bad gateway", err)
	}
	return false
}

// apiMessage is the message of an API refusal, cut to maxInvalidMessage.
func apiMessage(err error) string {
	msg := err.Error()
	var st apierrors.APIStatus
	if errors.As(err, &st) {
		msg = st.Status().Message
	}
	return shorten(msg, maxInvalidMessage)
}

// refuseBadForm answers 400 for a form that cannot be read.
func (s *Server) refuseBadForm(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, refusal{code: http.StatusBadRequest, plain: "bad request", title: "The form could not be read",
		text: "The form could not be read. Reload the page and try again."})
}

// asOf is the time of the inventory's figures, as the pages say it.
func asOf(inv *InventoryView) string {
	return inv.GeneratedAt.UTC().Format("2006-01-02 15:04:05") + " UTC"
}

// existsText says why a create met an object of its name: the team's own
// object appeared meanwhile (a reload shows it), or the name belongs to the
// object of another team, which no reload changes.
func (s *Server) existsText(ctx context.Context, obj client.Object) string {
	if want, ok := obj.(*v1alpha1.GPUTeam); ok {
		var have v1alpha1.GPUTeam
		if err := s.kube.Get(ctx, client.ObjectKey{Name: want.Name}, &have); err == nil && have.Spec.Team != want.Spec.Team {
			return "The name " + want.Name + " is taken by the GPUTeam of another team. Nothing was done: " +
				"a cluster administrator must rename or remove that object before this team can be saved."
		}
	}
	return "An object of this name appeared since you opened the page. " +
		"Nothing was done; reload the page: it shows the object."
}
