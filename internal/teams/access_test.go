package teams

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// TestAccess: the TeamAccess condition for each reason, from what a caller
// read. The first decision that applies wins.
func TestAccess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		known             bool
		current, recorded string
		enabled           bool
		status            metav1.ConditionStatus
		reason            string
	}{
		{"member", true, "vision", "vision", true, metav1.ConditionTrue, v1alpha1.ReasonTeamMember},
		{"label removed or emptied", true, "", "vision", true, metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel},
		{"moved to another team", true, "speech", "vision", true, metav1.ConditionFalse, v1alpha1.ReasonTeamChanged},
		{"moved, the new team is off", true, "speech", "vision", false, metav1.ConditionFalse, v1alpha1.ReasonTeamChanged},
		{"team switched off", true, "vision", "vision", false, metav1.ConditionFalse, v1alpha1.ReasonTeamDisabled},
		{"keys unreadable", false, "", "vision", true, metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable},
		{"keys unreadable, team off", false, "vision", "vision", false, metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, reason := Access(tc.known, tc.current, tc.recorded, tc.enabled)
			if status != tc.status || reason != tc.reason {
				t.Errorf("Access = %s/%s, want %s/%s", status, reason, tc.status, tc.reason)
			}
		})
	}
}
