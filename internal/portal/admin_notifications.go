package portal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

const (
	routeNoticePreview       = "/admin/settings/notifications/confirm"
	routeNoticeApply         = "/admin/settings/notifications"
	notificationBack         = "/admin/settings#notifications"
	reasonAdminNoticeChanged = "AdminNotificationEventsChanged"
)

type noticeChoice struct {
	Name, Label string
	On          bool
}
type noticeCard struct {
	Version, Result string
	Set             bool
	Hours           int64
	Choices         []noticeChoice
}

var noticeOptions = []noticeChoice{
	{Name: "expiry_soon", Label: "A reservation will expire soon"},
	{Name: "stop_time", Label: "A reservation reaches its stop time"},
	{Name: "request_served", Label: "A request is served"},
	{Name: "idle_warning", Label: "A reservation is idle"},
}

// Reject unfamiliar selections instead of silently clearing newer event types.
func validNoticeEvents(events []string) bool {
	if len(events) > len(noticeOptions) {
		return false
	}
	for i, name := range events {
		if slices.Contains(events[:i], name) || !slices.ContainsFunc(noticeOptions, func(c noticeChoice) bool { return c.Name == name }) {
			return false
		}
	}
	return true
}

func (s *Server) notificationSettings(ctx context.Context, obj *unstructured.Unstructured, uid types.UID) *noticeCard {
	if obj == nil || obj.GetResourceVersion() == "" {
		return nil
	}
	events, _, err := unstructured.NestedStringSlice(obj.Object, "spec", "notifications", "events")
	if err != nil || !validNoticeEvents(events) {
		return nil
	}
	hours, found, err := unstructured.NestedInt64(obj.Object, "spec", "notifications", "expiryNoticeHours")
	if err != nil {
		return nil
	}
	if !found {
		hours = 24
	}
	if hours < 1 || hours > 168 {
		return nil
	}
	ref, _, err := unstructured.NestedString(obj.Object, "spec", "maintenanceWebhook", "secret")
	if err != nil {
		return nil
	}
	card := &noticeCard{Version: obj.GetResourceVersion(), Set: ref != "", Hours: hours, Result: s.lastNoticeTest(ctx, uid)}
	for _, choice := range noticeOptions {
		choice.On = slices.Contains(events, choice.Name)
		card.Choices = append(card.Choices, choice)
	}
	return card
}

// Events are advisory. Only a fixed result is displayed, never a message.
func (s *Server) lastNoticeTest(ctx context.Context, uid types.UID) string {
	const unavailable = "Result unavailable"
	key := s.cfg.PolicyParams
	if key.Namespace == "" || key.Name == "" || uid == "" {
		return unavailable
	}
	var list corev1.EventList
	err := s.kube.List(ctx, &list, client.InNamespace(key.Namespace), client.MatchingFields{
		"involvedObject.kind": "ConfigMap", "involvedObject.name": key.Name, "involvedObject.uid": string(uid),
	}, client.Limit(100))
	if err != nil || list.Continue != "" || len(list.Items) > 100 {
		return unavailable
	}
	var latest time.Time
	result := "No test result"
	for i := range list.Items {
		e := &list.Items[i]
		ref := e.InvolvedObject
		if e.Namespace != key.Namespace || ref.Namespace != key.Namespace || ref.Kind != "ConfigMap" || ref.APIVersion != "v1" || ref.Name != key.Name || ref.UID != uid || e.Source.Component != "gpureservation-controller" {
			continue
		}
		var status string
		switch {
		case e.Type == corev1.EventTypeNormal && e.Reason == "NotificationTestSucceeded":
			status = "Test delivered"
		case e.Type == corev1.EventTypeWarning && e.Reason == "NotificationTestFailed":
			status = "Test failed"
		default:
			continue
		}
		at := e.CreationTimestamp.Time
		if e.EventTime.Time.After(at) {
			at = e.EventTime.Time
		}
		if e.LastTimestamp.Time.After(at) {
			at = e.LastTimestamp.Time
		}
		if e.Series != nil && e.Series.LastObservedTime.Time.After(at) {
			at = e.Series.LastObservedTime.Time
		}
		if at.IsZero() {
			return unavailable
		}
		if at.After(latest) {
			latest, result = at, status
		} else if at.Equal(latest) && result != status {
			result = unavailable
		}
	}
	return result
}

func validNoticeForm(form url.Values, apply bool) bool {
	for name, values := range form {
		switch name {
		case "events":
		case auth.CSRFFieldName, formVersion:
			if len(values) != 1 {
				return false
			}
		case fieldConfirm:
			if !apply || len(values) != 1 {
				return false
			}
		default:
			return false
		}
	}
	return form.Get(formVersion) != "" && validNoticeEvents(form["events"]) && (!apply || form.Get(fieldConfirm) == confirmYes)
}

func (s *Server) handleNotificationSettings(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	ctx := r.Context()
	apply := r.URL.Path == routeNoticeApply
	if apply && !s.allowWrite(w, r, id) {
		return
	}
	allowed, err := mayPatchInstallObject(ctx, fresh.CanFresh, id)
	if err != nil || s.installObject == nil {
		s.refuseUnavailable(w, r)
		return
	}
	if !allowed {
		s.adminRefuse(w, r, id, notificationBack, backSettingsText, http.StatusForbidden, "Not allowed", "Only a cluster administrator who may patch the install can change notifications. Nothing was changed.")
		return
	}
	if !validNoticeForm(r.PostForm, apply) {
		s.adminRefuse(w, r, id, notificationBack, backSettingsText, http.StatusUnprocessableEntity, invalidTitle, "Confirm the notification changes from Settings using only the listed events. Nothing was changed.")
		return
	}
	token, err := s.authn.Token(r)
	if err != nil {
		s.refuseAuth(w, r, err)
		return
	}
	obj, err := s.installObject.Get(ctx, token)
	if err != nil {
		s.noticeFailure(w, r, id, err)
		return
	}
	if untrustedSpec(obj) || obj.GetResourceVersion() != r.PostForm.Get(formVersion) {
		s.adminRefuse(w, r, id, notificationBack, backSettingsText, http.StatusConflict, changedTitle, changedAdminText)
		return
	}
	current, _, err := unstructured.NestedStringSlice(obj.Object, "spec", "notifications", "events")
	if err != nil || !validNoticeEvents(current) {
		s.refuseUnavailable(w, r)
		return
	}
	if err := s.policyGuards(ctx, writeProtectionPolicy, v1alpha1.GroupVersion.Group, v1alpha1.GroupVersion.Version, resourceOpenGPUaaS, admissionregistrationv1.Update); err != nil {
		s.refuseUnavailable(w, r)
		return
	}
	selected := r.PostForm["events"]
	var effects []string
	for _, option := range noticeOptions {
		was, on := slices.Contains(current, option.Name), slices.Contains(selected, option.Name)
		if was == on {
			continue
		}
		verb := "Turn off"
		if on {
			verb = "Turn on"
		}
		effects = append(effects, verb+" "+option.Label+" ("+option.Name+").")
	}
	if len(effects) == 0 {
		redirectDone(w, r, notificationBack, "no-change")
		return
	}
	if !apply {
		data, ok := s.adminPage(w, r, id, "settings")
		if !ok {
			return
		}
		data.Change = &changePage{Title: "Change reservation notifications?", Effects: effects, Undo: "You can change these settings back. Missed notifications will not be sent again. This change may send a test notification.", Verb: "Confirm changes", Back: notificationBack, Action: routeNoticeApply, Fields: url.Values{formVersion: {obj.GetResourceVersion()}, "events": selected}}
		s.render(w, r, "confirm_change", data)
		return
	}
	what := "Reservation notifications: " + strings.Join(effects, " ")
	addTrail(obj, s.newTrailEntry(id, what, obj.GetGeneration()+1))
	// Explicit [] clears the last selection without replacing the lead time.
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": obj.GetResourceVersion(), "annotations": map[string]string{annotationTrail: obj.GetAnnotations()[annotationTrail]}},
		"spec":     map[string]any{"notifications": map[string]any{"events": append([]string{}, selected...)}},
	})
	if err != nil {
		s.refuseInternal(w, r)
		return
	}
	if err := s.installObject.Patch(ctx, token, body); err != nil {
		s.noticeFailure(w, r, id, err)
		return
	}
	ref := &corev1.ObjectReference{Kind: "OpenGPUaaS", APIVersion: v1alpha1.GroupVersion.String(), Name: obj.GetName(), UID: obj.GetUID()}
	s.adminAudit(ctx, id, verbPatch, resourceOpenGPUaaS, "", obj.GetName(), ref, reasonAdminNoticeChanged, what+" (by "+id.User+")")
	redirectDone(w, r, notificationBack, "notifications-changed")
}

// Admission errors can include the rejected object. Keep them out of the page and logs.
func (s *Server) noticeFailure(w http.ResponseWriter, r *http.Request, id auth.Identity, err error) {
	switch {
	case apierrors.IsConflict(err):
		s.adminRefuse(w, r, id, notificationBack, backSettingsText, http.StatusConflict, changedTitle, changedAdminText)
	case apierrors.IsForbidden(err):
		s.adminRefuse(w, r, id, notificationBack, backSettingsText, http.StatusForbidden, "Not allowed", "The cluster refused access to notification settings.")
	case apierrors.IsUnauthorized(err):
		s.refuseAuth(w, r, auth.ErrUnauthenticated)
	default:
		s.refuseUnavailable(w, r)
	}
}
