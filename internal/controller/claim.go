package controller

import (
	"encoding/json"
	"fmt"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
)

// objectLabels are the labels of the claim and the allocation pod.
func objectLabels(ga *v1alpha1.GPUAssignment) map[string]string {
	return map[string]string{
		LabelPartOf:     PartOfValue,
		LabelAssignment: assignmentLabelValue(ga.Name),
	}
}

// buildClaim returns the ResourceClaim of an assignment, without owner reference.
func buildClaim(ga *v1alpha1.GPUAssignment, deviceClass, driver string) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ClaimName(ga.Name),
			Namespace: ga.Namespace,
			Labels:    objectLabels(ga),
		},
		Spec: resourcev1.ResourceClaimSpec{
			Devices: resourcev1.DeviceClaim{
				Requests: []resourcev1.DeviceRequest{{
					Name: RequestName,
					Exactly: &resourcev1.ExactDeviceRequest{
						DeviceClassName: deviceClass,
						AllocationMode:  resourcev1.DeviceAllocationModeExactCount,
						Count:           1,
						Selectors: []resourcev1.DeviceSelector{{
							CEL: &resourcev1.CELDeviceSelector{Expression: CELSelector(driver, ga.Spec.Memory)},
						}},
					},
				}},
			},
		},
	}
}

// reservationEntry is the reservedFor entry that makes the assignment a
// consumer of its claim.
func reservationEntry(ga *v1alpha1.GPUAssignment) resourcev1.ResourceClaimConsumerReference {
	return resourcev1.ResourceClaimConsumerReference{
		APIGroup: ReservationAPIGroup,
		Resource: ReservationResource,
		Name:     ga.Name,
		UID:      ga.UID,
	}
}

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// testVersion makes a JSON patch fail when the object changed since it was read.
func testVersion(claim *resourcev1.ResourceClaim) jsonPatchOp {
	return jsonPatchOp{Op: "test", Path: "/metadata/resourceVersion", Value: claim.ResourceVersion}
}

// reservePatch returns the JSON patch that appends entry to the claim's
// status.reservedFor. It fails if the claim changed since it was read.
func reservePatch(claim *resourcev1.ResourceClaim, entry resourcev1.ResourceClaimConsumerReference) ([]byte, error) {
	ops := []jsonPatchOp{testVersion(claim)}
	if len(claim.Status.ReservedFor) == 0 {
		ops = append(ops, jsonPatchOp{Op: "add", Path: "/status/reservedFor", Value: []resourcev1.ResourceClaimConsumerReference{entry}})
	} else {
		ops = append(ops, jsonPatchOp{Op: "add", Path: "/status/reservedFor/-", Value: entry})
	}
	data, err := json.Marshal(ops)
	if err != nil {
		return nil, fmt.Errorf("encode reservation patch: %w", err)
	}
	return data, nil
}

// releasePatch returns the JSON patch that removes the entry at index from the
// claim's status.reservedFor and, when no entry remains, also removes
// status.allocation: the resourceclaim controller deallocates only when it
// removes the last pod entry itself, never for a non-pod entry.
func releasePatch(claim *resourcev1.ResourceClaim, index int) ([]byte, error) {
	entry := claim.Status.ReservedFor[index]
	path := fmt.Sprintf("/status/reservedFor/%d", index)
	ops := []jsonPatchOp{
		testVersion(claim),
		{Op: "test", Path: path + "/uid", Value: string(entry.UID)},
		{Op: "remove", Path: path},
	}
	if len(claim.Status.ReservedFor) == 1 && claim.Status.Allocation != nil {
		ops = append(ops, jsonPatchOp{Op: "remove", Path: "/status/allocation"})
	}
	data, err := json.Marshal(ops)
	if err != nil {
		return nil, fmt.Errorf("encode release patch: %w", err)
	}
	return data, nil
}
