package portal

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

func reclaimForm(a *v1alpha1.GPUReservation, reason string) url.Values {
	return url.Values{fieldUID: {string(a.UID)}, fieldReason: {reason}}
}

// TestAdminReclaimConfirm: the confirmation page of Reclaim now lists the
// pods, says they are stopped now, and asks a required reason; it writes
// nothing, and answers 409 for another version.
func TestAdminReclaimConfirm(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	path := "/admin/assignments/team-b/busy/reclaim"
	rec := s.do("GET", path+"?uid="+string(busy.UID), "root")
	body := rec.Body.String()
	for _, want := range []string{`action="` + path + `"`, `name="uid" value="` + string(busy.UID) + `"`, `name="csrf_token"`,
		`name="reason"`, `maxlength="200"`, "required", "pod-1", "pod-2", "stopped now", `<a href="/admin#team-b/busy">Keep it</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("confirmation page lacks %q: %d %s", want, rec.Code, body)
		}
	}
	if rec.Code != http.StatusOK || len(s.kube.patches) != 0 || len(s.kube.deleted) != 0 {
		t.Fatalf("GET confirmation: %d, patches %v", rec.Code, s.kube.patches)
	}
	if rec := s.do("GET", path+"?uid=00000000-0000-4000-8000-999999999999", "root"); rec.Code != http.StatusConflict {
		t.Errorf("GET confirmation of another version: %d", rec.Code)
	}
}

// TestAdminReclaim: the POST checks the reason, the version and the
// administrator's patch and delete rights, then annotates and deletes, in
// that order, and records AdminReclaimed naming the administrator and the
// reason.
func TestAdminReclaim(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	s.kube.put(reservedAssignment("team-b", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
	busy := s.kube.get("team-b", "busy")
	path := "/admin/assignments/team-b/busy/reclaim"

	for name, reason := range map[string]string{"no reason": "", "blank": "  ", "two lines": "a\nb", "too long": strings.Repeat("x", 201)} {
		if rec := s.adminPost(t, path, "root", reclaimForm(busy, reason), true); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d, want 422", name, rec.Code)
		}
	}
	other := reclaimForm(busy, "urgent job")
	other.Set(fieldUID, "00000000-0000-4000-8000-999999999999")
	if rec := s.adminPost(t, path, "root", other, true); rec.Code != http.StatusConflict {
		t.Errorf("another version: %d, want 409", rec.Code)
	}
	if len(s.kube.patches) != 0 || len(s.kube.deleted) != 0 || len(s.kube.recorded) != 0 {
		t.Fatalf("a refused reclaim wrote: patches %v", s.kube.patches)
	}

	// The patch fails: nothing is deleted.
	s.kube.mu.Lock()
	s.kube.patchErr = errors.New("patch refused")
	s.kube.mu.Unlock()
	if rec := s.adminPost(t, path, "root", reclaimForm(busy, "urgent job"), true); rec.Code < 500 || s.kube.get("team-b", "busy") == nil {
		t.Errorf("failed patch: %d, deleted %v", rec.Code, s.kube.get("team-b", "busy") == nil)
	}
	// The delete fails: the annotation was written first, and the page says so.
	s.kube.mu.Lock()
	s.kube.patchErr, s.kube.deleteErr = nil, errors.New("delete refused")
	s.kube.mu.Unlock()
	rec := s.adminPost(t, path, "root", reclaimForm(s.kube.get("team-b", "busy"), "urgent job"), true)
	stored := s.kube.get("team-b", "busy")
	if rec.Code < 500 || stored == nil || stored.Annotations[v1alpha1.AnnotationReclaim] == "" {
		t.Fatalf("failed delete: %d, stored %+v", rec.Code, stored)
	}
	s.kube.mu.Lock()
	s.kube.deleteErr = nil
	s.kube.mu.Unlock()

	rec = s.adminPost(t, path, "root", reclaimForm(stored, "urgent job"), true)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin#team-b/busy" || s.kube.get("team-b", "busy") != nil {
		t.Fatalf("reclaim: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	last := s.kube.patches[len(s.kube.patches)-1]
	if !strings.Contains(last, `"opengpuaas.io/reclaim"`) || !strings.Contains(last, `urgent job`) || !strings.Contains(last, `"resourceVersion"`) {
		t.Errorf("patch %s", last)
	}
	if !s.sar.asked("patch", "team-b", "busy") || !s.sar.asked("delete", "team-b", "busy") {
		t.Error("the administrator's patch and delete rights were not both checked")
	}
	if n := len(s.kube.recorded); n == 0 {
		t.Fatal("no event")
	}
	ev := s.kube.recorded[len(s.kube.recorded)-1]
	if ev.Reason != reasonAdminReclaimed || ev.InvolvedObject.UID != busy.UID || !strings.Contains(ev.Message, "root") || !strings.Contains(ev.Message, "urgent job") {
		t.Errorf("event %+v", ev)
	}
	lines := auditLines(t, s)
	if l := lines[len(lines)-1]; l["admin"] != "root" || l["verb"] != "delete" || l["object"] != "busy" || l["reason"] != "urgent job" {
		t.Errorf("audit %v", lines)
	}
}

// TestAdminReclaimDeleted: a reservation already deleted and waiting for its
// stop date is annotated, not deleted again.
func TestAdminReclaimDeleted(t *testing.T) {
	t.Parallel()
	s := newAdminServer(t)
	now := s.clk.Now()
	waiting := reservedAssignment("team-b", "waiting", now.Add(-time.Hour), now.Add(5*time.Hour))
	waiting.DeletionTimestamp = &metav1.Time{Time: now}
	waiting.Finalizers = []string{"opengpuaas.io/release"}
	s.kube.put(waiting)
	ga := s.kube.get("team-b", "waiting")
	rec := s.adminPost(t, "/admin/assignments/team-b/waiting/reclaim", "root", reclaimForm(ga, "urgent job"), true)
	stored := s.kube.get("team-b", "waiting")
	if rec.Code != http.StatusSeeOther || stored == nil || len(s.kube.deleted) != 0 {
		t.Fatalf("reclaim of a deleted reservation: %d, stored %v, deletes %d", rec.Code, stored != nil, len(s.kube.deleted))
	}
	if rc, err := controller.ParseReclaim(stored.Annotations[v1alpha1.AnnotationReclaim]); err != nil || rc.Reason != "urgent job" || !rc.At.Equal(s.clk.Now().Truncate(time.Second)) {
		t.Errorf("annotation %q: %+v %v", stored.Annotations[v1alpha1.AnnotationReclaim], rc, err)
	}
}

// TestAdminReclaimNeedsBothRights: without patch, or without delete, on the
// reservation, an administrator is refused (403) and nothing is written.
func TestAdminReclaimNeedsBothRights(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"patch", "delete"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()
			s := newAdminServer(t)
			now := s.clk.Now()
			s.kube.put(reservedAssignment("team-c", "busy", now.Add(-time.Hour), now.Add(5*time.Hour)))
			s.sar.revoke(rule{"group:portal-admins", verb, auth.APIGroup, "gpureservations", "", "team-c"})
			rec := s.adminPost(t, "/admin/assignments/team-c/busy/reclaim", "root", reclaimForm(s.kube.get("team-c", "busy"), "urgent job"), true)
			if rec.Code != http.StatusForbidden || len(s.kube.patches) != 0 || s.kube.get("team-c", "busy") == nil {
				t.Errorf("without %s: %d, patches %v", verb, rec.Code, s.kube.patches)
			}
		})
	}
}

// TestReclaimedNotice: My namespaces says why a reclaimed reservation is
// being released.
func TestReclaimedNotice(t *testing.T) {
	t.Parallel()
	s := newTestServer(t)
	now := s.clk.Now()
	ga := reservedAssignment("team-b", "gone", now.Add(-time.Hour), now.Add(5*time.Hour))
	ga.DeletionTimestamp = &metav1.Time{Time: now}
	value, err := controller.ReclaimValue(now, "urgent job")
	if err != nil {
		t.Fatal(err)
	}
	ga.Annotations = map[string]string{v1alpha1.AnnotationReclaim: value}
	v := s.srv.assignmentView(ga, true, "", reservation.Timed{}, now, nil)
	if v.Status != "Releasing" || v.Notice != "Reclaimed by an administrator: urgent job" {
		t.Errorf("status %q, notice %q", v.Status, v.Notice)
	}
	// Not on a live reservation, nor with a malformed value.
	ga.DeletionTimestamp = nil
	if v := s.srv.assignmentView(ga, true, "", reservation.Timed{}, now, nil); strings.Contains(v.Notice, "Reclaimed") {
		t.Errorf("live reservation: notice %q", v.Notice)
	}
	ga.DeletionTimestamp = &metav1.Time{Time: now}
	ga.Annotations[v1alpha1.AnnotationReclaim] = "x"
	if v := s.srv.assignmentView(ga, true, "", reservation.Timed{}, now, nil); strings.Contains(v.Notice, "Reclaimed") {
		t.Errorf("malformed: notice %q", v.Notice)
	}
}
