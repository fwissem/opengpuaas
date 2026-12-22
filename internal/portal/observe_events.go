package portal

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// eventPageHeld is how many events one call of the Observe pages reads. An
// event's texts have no bound at the API, and whoever may create events in a
// namespace writes them: a hundred of 1 MiB each would not fit the portal.
const eventPageHeld = 10

// eachEvent calls do for at most limit events of the list opts describe, and
// tells whether the cluster holds more. It is the one way the Observe pages
// list events: a page of them at a time in the whole portal, dropped before the
// next, so do must copy what it keeps.
func (s *Server) eachEvent(ctx context.Context, limit int, do func(*corev1.Event), opts ...client.ListOption) (more bool, err error) {
	next, read := "", 0
	page := func() (int, error) {
		select {
		case s.eventTurn <- struct{}{}:
			defer func() { <-s.eventTurn }()
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		var list corev1.EventList                                   // of its own: a decoder keeps what a page leaves out
		size := client.Limit(int64(min(eventPageHeld, limit-read))) // pages may be shorter than asked
		if err := s.kube.List(ctx, &list, append([]client.ListOption{size, client.Continue(next)}, opts...)...); err != nil {
			return 0, err
		}
		for i := range list.Items {
			do(&list.Items[i])
		}
		next = list.Continue
		return len(list.Items), nil
	}
	for {
		n, err := page()
		if err != nil {
			return false, err
		}
		if read += n; next == "" || read >= limit {
			return next != "", nil
		}
	}
}
