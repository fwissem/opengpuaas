package controller

import (
	"context"
	"fmt"
	"time"

	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// informerTimeout bounds the wait for one informer to sync; a Role or
// ClusterRole that is missing then shows in the log instead of hanging Start.
const informerTimeout = 2 * time.Minute

// informerWarnAfter is when a wait that has not ended is logged.
const informerWarnAfter = time.Minute

// informerWatch adds event handlers to the informers of a cache for a
// publisher that also has a resync to fall back on.
type informerWatch struct {
	cache   cache.Cache
	timeout time.Duration
	resync  time.Duration
}

// add adds h to the informer of obj, waiting at most the timeout for it to
// sync, and logs a wait of a minute. An informer whose list or watch is
// refused never syncs and would hold Start, and with it the first
// publication, back for ever. A failure is logged and returned: the caller
// goes on with the other informers, and the resync covers this one. role
// names the rights the informer needs, when known.
func (w informerWatch) add(ctx context.Context, obj client.Object, role string, h toolscache.ResourceEventHandler, opts ...cache.InformerGetOption) error {
	log := logf.FromContext(ctx)
	kind := fmt.Sprintf("%T", obj)
	warn := time.AfterFunc(informerWarnAfter, func() {
		log.Info("still waiting for an informer to sync; check the rights of the controller", "kind", kind, "role", role)
	})
	defer warn.Stop()
	ictx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	inf, err := w.cache.GetInformer(ictx, obj, opts...)
	if err == nil {
		_, err = inf.AddEventHandler(h)
	}
	if err != nil {
		log.Error(err, "cannot watch; its changes are seen at the resync only; check the rights of the controller", "kind", kind, "role", role, "resync", w.resync.String())
	}
	return err
}
