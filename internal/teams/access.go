package teams

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// Access decides the TeamAccess condition of a reservation admitted in team
// recorded, whose namespace has team current now ("" for none). known is
// false while the team label key cannot be read; enabled is the switch of the
// recorded team, which matters only while current is still that team. The
// controller and the Settings preview both judge with it.
func Access(known bool, current, recorded string, enabled bool) (metav1.ConditionStatus, string) {
	switch {
	case !known:
		return metav1.ConditionUnknown, v1alpha1.ReasonSettingsUnreadable
	case current == "":
		return metav1.ConditionFalse, v1alpha1.ReasonNoTeamLabel
	case current != recorded:
		return metav1.ConditionFalse, v1alpha1.ReasonTeamChanged
	case !enabled:
		return metav1.ConditionFalse, v1alpha1.ReasonTeamDisabled
	}
	return metav1.ConditionTrue, v1alpha1.ReasonTeamMember
}
