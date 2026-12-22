package controller

import (
	"context"
	"errors"
	"regexp"

	coordinationv1 "k8s.io/api/coordination/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const notificationMarkerKey = "opengpuaas.io/notification-test-marker"

var (
	notificationTag       = regexp.MustCompile("^v1:[0-9a-f]{64}$")
	errNotificationMarker = errors.New("notification test marker unavailable")
)

// claimNotificationMarker runs on the leader worker with an uncached reader.
// An empty tag disarms an existing marker silently. A conflict or uncertain
// write waits for a new configuration snapshot on the next refresh.
func claimNotificationMarker(ctx context.Context, reader client.Reader, writer client.Writer, policy notificationPolicy, tag string) (bool, error) {
	if writer == nil || (tag == "") != (len(policy.events) == 0) || (tag != "" && !notificationTag.MatchString(tag)) {
		return false, errNotificationMarker
	}
	cm, ok := policy.current(ctx, reader)
	if !ok {
		return false, errNotificationMarker
	}
	key := policy.key

	// One Lease per installation, independent of the leader election lock.
	// The owner reference permits garbage collection without delete rights.
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: key.Name, UID: cm.UID}
	name := client.ObjectKey{Namespace: key.Namespace, Name: "opengpuaas-notification-test-" + string(cm.UID)}
	var lease coordinationv1.Lease
	err := reader.Get(ctx, name, &lease)
	switch {
	case apierrors.IsNotFound(err):
		if tag == "" {
			return false, nil
		}
		lease = coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
			Name: name.Name, Namespace: name.Namespace, OwnerReferences: []metav1.OwnerReference{owner},
			Annotations: map[string]string{notificationMarkerKey: tag},
		}}
		if _, ok := policy.current(ctx, reader); !ok {
			return false, errNotificationMarker
		}
		err = writer.Create(ctx, &lease)
	case err != nil:
		return false, errNotificationMarker
	default:
		old, present := lease.Annotations[notificationMarkerKey]
		if client.ObjectKeyFromObject(&lease) != name || lease.ResourceVersion == "" || lease.DeletionTimestamp != nil ||
			len(lease.OwnerReferences) != 1 || lease.OwnerReferences[0] != owner || lease.Spec != (coordinationv1.LeaseSpec{}) ||
			!present || (old != "" && !notificationTag.MatchString(old)) {
			return false, errNotificationMarker
		}
		if old == tag {
			return false, nil
		}
		lease.Annotations[notificationMarkerKey] = tag
		if _, ok := policy.current(ctx, reader); !ok {
			return false, errNotificationMarker
		}
		err = writer.Update(ctx, &lease)
	}
	// Never propagate API errors containing submitted annotation values.
	if err != nil || ctx.Err() != nil || lease.Annotations[notificationMarkerKey] != tag {
		return false, errNotificationMarker
	}
	if tag == "" {
		return false, nil
	}
	if _, ok := policy.current(ctx, reader); !ok {
		return false, errNotificationMarker
	}
	return true, nil
}
