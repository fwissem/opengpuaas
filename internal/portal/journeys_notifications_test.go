//go:build journeys

package portal

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Each pair runs through the same local portal and fake install. Check the
// team view before changing any selection. No webhook client is constructed.
func TestCIJourneyNotifications(t *testing.T) {
	for _, state := range []string{"unset", "delivered", "failed"} {
		t.Run(state, func(t *testing.T) {
			var install *fakeInstall
			var teamViews, previews, applies atomic.Int32
			base, login := newJourneyFront(t, func(public string) http.Handler {
				s := journeyServer(t, public)
				s.sar.grantNamed(rule{"group:portal-admins", "patch", "opengpuaas.io", "opengpuaas", "", ""}, v1alpha1.OpenGPUaaSName)
				s.sar.rules = append(s.sar.rules, rule{"group:portal-admins", "escalate", "rbac.authorization.k8s.io", "clusterroles", "", ""})
				s.kube.params.UID = "local-policy-fixture"
				obj := installObject(v1alpha1.MIGModeStatic, 3, 0)
				spec := obj.Object["spec"].(map[string]any)
				if state != "unset" {
					spec["maintenanceWebhook"] = map[string]any{"secret": "private-notice-ref"}
					spec["notifications"] = map[string]any{"events": []any{"expiry_soon", "stop_time"}, "expiryNoticeHours": int64(36)}
					latest, prior := "NotificationTestSucceeded", "NotificationTestFailed"
					if state == "failed" {
						latest, prior = prior, latest
					}
					s.kube.events = append(s.kube.events, noticeEvent(s, latest, time.Minute), noticeEvent(s, prior, time.Hour))
				}
				install = &fakeInstall{obj: obj}
				s.srv.SetInstallObjectClient(install)
				s.srv.SetClusterVersion((&fakeVersion{version: "v1.36.5"}).get)
				now := time.Now().UTC().Truncate(time.Second)
				stop := now.Add(time.Hour)
				for _, key := range [][2]string{{"team-b", "visible-notice"}, {"team-b", "unmarked-request"}, {"team-a", "foreign-notice"}} {
					a := reservedAssignment(key[0], key[1], now.Add(-time.Hour), stop)
					a.Status.Team = key[0]
					if key[1] != "unmarked-request" {
						a.Status.Notified = []string{"expiry_soon@" + stop.Format(time.RFC3339)}
					}
					s.kube.put(a)
				}
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet && r.URL.Path == "/namespaces" {
						teamViews.Add(1)
					}
					if r.Method == http.MethodPost {
						switch r.URL.Path {
						case routeNoticePreview:
							previews.Add(1)
						case routeNoticeApply:
							applies.Add(1)
						}
					}
					s.handler.ServeHTTP(w, r)
				})
			})
			for _, id := range []string{"U-help", "A-home"} {
				if err := runCIJourney(t, id, base, login, map[string]string{"localNoticeCase": state}); err != nil {
					t.Fatalf("%s: %v", id, err)
				}
				if id == "U-help" {
					gets, patches := install.calls()
					if teamViews.Load() == 0 || len(gets) != 0 || len(patches) != 0 {
						t.Fatal("missing local notice visit or unexpected install access")
					}
				}
			}
			if previews.Load() != 2 || applies.Load() != 1 {
				t.Fatal("expected cancel and review again, with only one confirmation")
			}
			_, patches := install.calls()
			if len(patches) != 1 || patches[0].token != tokenRoot {
				t.Fatal("expected one administrator patch")
			}
			var got struct {
				Spec struct{ Notifications struct{ Events []string } }
			}
			want := []string{"stop_time"}
			if state == "unset" {
				want = []string{"expiry_soon"}
			}
			if json.Unmarshal([]byte(patches[0].body), &got) != nil || !slices.Equal(got.Spec.Notifications.Events, want) {
				t.Fatal("wrong selection after confirmation")
			}
		})
	}
}
