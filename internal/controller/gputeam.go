package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// informerTimeout bounds the wait for one informer to sync; a Role or
// ClusterRole that is missing then shows in the log instead of hanging Start.
const informerTimeout = 2 * time.Minute

// TeamPublisher writes the status of every existing GPUTeam: the namespaces
// of the team, their true count, the organisations and the conditions. It
// runs on the leader only, with the debounce and the resync of the sizes
// publisher (runDebounced is shared), and is triggered by Namespace, GPUTeam
// and parameter ConfigMap events. It creates no GPUTeam and never writes a
// spec.
//
// It also owns the team and organisation keys, read live from the parameter
// ConfigMap through the manager's cache (CacheOptions holds that one object;
// the controller's Role allows list and watch on that name only). A value
// that is not valid keeps the last valid keys. With --policy-params set there
// is no default: until a valid value has been read, Keys reports false and
// nothing is published.
type TeamPublisher struct {
	reader client.Reader // the manager's cache: Namespaces, GPUTeams and the parameter ConfigMap
	writer client.Client
	cache  cache.Cache // the manager's cache, for the event handlers
	// params is the parameter ConfigMap; the zero name (no --policy-params)
	// keeps the default keys.
	params types.NamespacedName

	// keys is nil until valid keys have been read (never with no ConfigMap).
	keys atomic.Pointer[teams.Keys]
	// limit and orgLimit are how many namespaces and organisations the status
	// lists; variables so that a test need not create 1024 namespaces.
	limit, orgLimit atomic.Int32
	// badKeys is the last invalid value logged, so it is logged once.
	badKeys string

	debounce, resync, retryMax time.Duration
	trigger                    chan struct{}
	// keysChanged receives an event when the keys change (the first valid
	// read included); the reconciler maps it to every GPUReservation. One
	// pending event stands for any number of changes.
	keysChanged chan event.GenericEvent
	// ready is closed once the first read of the keys has been attempted;
	// until then the reconciler leaves every GPUReservation as it is.
	ready chan struct{}
}

// NewTeamPublisher builds the publisher. c must cache the parameter ConfigMap
// (CacheOptions with the same params).
func NewTeamPublisher(c cache.Cache, writer client.Client, params types.NamespacedName) *TeamPublisher {
	p := &TeamPublisher{
		reader:   c,
		cache:    c,
		writer:   writer,
		params:   params,
		debounce: sizesDebounce,
		resync:   sizesResync,
		retryMax: sizesRetryMax,
		trigger:  make(chan struct{}, 1),

		keysChanged: make(chan event.GenericEvent, 1),
		ready:       make(chan struct{}),
	}
	p.limit.Store(v1alpha1.MaxTeamNamespaces)
	p.orgLimit.Store(v1alpha1.MaxTeamOrganisations)
	if params.Name == "" {
		p.keys.Store(&teams.Keys{Team: teams.DefaultTeamKey})
	}
	return p
}

// Keys returns the keys in force: the last valid ones read from the
// parameter ConfigMap. False: none has been read yet, or none was ever valid.
func (p *TeamPublisher) Keys() (teams.Keys, bool) {
	if p == nil {
		return teams.Keys{}, false // no publisher: no keys, so nothing is admitted or renewed
	}
	if k := p.keys.Load(); k != nil {
		return *k, true
	}
	return teams.Keys{}, false
}

// Ready reports whether the first read of the keys has been attempted (Start).
// No publisher has nothing to wait for.
func (p *TeamPublisher) Ready() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.ready:
		return true
	default:
		return false
	}
}

// Notify asks for a publication; requests made while one is pending merge.
func (p *TeamPublisher) Notify() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// watch makes the changes that can change a status trigger a publication: a
// namespace's labels, a GPUTeam's spec (not its status, which this publisher
// writes) and the parameter ConfigMap.
func (p *TeamPublisher) watch(ctx context.Context) {
	log := logf.FromContext(ctx)
	notify := func(any) { p.Notify() }
	add := func(obj client.Object, role string, h toolscache.ResourceEventHandler) {
		kind := fmt.Sprintf("%T", obj)
		warn := time.AfterFunc(time.Minute, func() {
			log.Info("still waiting for an informer to sync; check the rights of the controller", "kind", kind, "role", role)
		})
		defer warn.Stop()
		ictx, cancel := context.WithTimeout(ctx, informerTimeout)
		defer cancel()
		inf, err := p.cache.GetInformer(ictx, obj)
		if err == nil {
			_, err = inf.AddEventHandler(h)
		}
		if err != nil {
			log.Error(err, "cannot watch; statuses follow the resync only; check the rights of the controller", "kind", kind, "role", role, "resync", p.resync.String())
		}
	}
	add(&corev1.Namespace{}, "ClusterRole opengpuaas-controller", toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			if !equality.Semantic.DeepEqual(o.(*corev1.Namespace).Labels, n.(*corev1.Namespace).Labels) {
				p.Notify()
			}
		},
	})
	add(&v1alpha1.GPUTeam{}, "ClusterRole opengpuaas-controller", toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			if o.(*v1alpha1.GPUTeam).Generation != n.(*v1alpha1.GPUTeam).Generation {
				p.Notify()
			}
		},
	})
	if p.params.Name == "" {
		return
	}
	add(&corev1.ConfigMap{}, "Role opengpuaas-controller-policy-params", toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			if !equality.Semantic.DeepEqual(o.(*corev1.ConfigMap).Data, n.(*corev1.ConfigMap).Data) {
				p.Notify()
			}
		},
	})
}

// Start runs until ctx ends. It is a manager Runnable with leader election
// (the default), so only the active replica writes.
func (p *TeamPublisher) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("team-publisher")
	ctx = logf.IntoContext(ctx, log)
	// The keys are read before the watches start and before the first
	// publication: no default stands in, and the reconciler waits for this
	// read (Ready) instead of judging assignments without keys.
	rctx, cancel := context.WithTimeout(ctx, sizesTimeout)
	if p.readKeys(rctx) {
		k, _ := p.Keys()
		log.Info("publishing the status of GPUTeams", "keys", k)
	}
	cancel()
	close(p.ready)
	p.watch(ctx)
	p.Notify()
	resync := time.NewTicker(p.resync)
	defer resync.Stop()
	runDebounced(ctx, "GPUTeam statuses", p.trigger, resync.C, p.debounce, p.retryMax, p.publish)
	return nil
}

// readKeys refreshes the keys from the parameter ConfigMap and reports
// whether valid keys are in force. Absent or invalid, the last valid keys
// stay (none at first) and the problem is logged once.
func (p *TeamPublisher) readKeys(ctx context.Context) bool {
	if p.params.Name == "" {
		return true
	}
	var cm corev1.ConfigMap
	if err := p.reader.Get(ctx, p.params, &cm); err != nil {
		p.logBadKeys(ctx, "policy parameters: "+err.Error(), err)
		return p.keys.Load() != nil
	}
	k, err := teams.ParseKeys(cm.Data[teams.ParamTeamLabel], cm.Data[teams.ParamOrgLabel])
	if err != nil {
		p.logBadKeys(ctx, cm.Data[teams.ParamTeamLabel]+"|"+cm.Data[teams.ParamOrgLabel], err)
		return p.keys.Load() != nil
	}
	p.badKeys = ""
	if old, had := p.Keys(); !had || old != k {
		p.keys.Store(&k)
		// Every GPUReservation is judged again under the new keys.
		select {
		case p.keysChanged <- event.GenericEvent{Object: &v1alpha1.GPUReservation{}}:
		default:
		}
		logf.FromContext(ctx).Info("team label keys changed", "team", k.Team, "organisation", k.Org, "previousTeam", old.Team, "previousOrganisation", old.Org)
	}
	return true
}

func (p *TeamPublisher) logBadKeys(ctx context.Context, what string, err error) {
	if p.badKeys == what {
		return
	}
	p.badKeys = what
	k, had := p.Keys()
	if !had {
		logf.FromContext(ctx).Error(err, "the team label keys cannot be read and none was ever valid; no GPUTeam status is written until they are")
		return
	}
	logf.FromContext(ctx).Error(err, "the team label keys cannot be read; keeping the last valid ones", "keys", k)
}

// publish resolves the teams from the cached namespaces and writes the status
// of every GPUTeam that differs.
func (p *TeamPublisher) publish(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, sizesTimeout)
	defer cancel()
	if !p.readKeys(ctx) {
		return nil // no valid keys yet: a status computed without them would be wrong; the next event or resync retries
	}
	keys, _ := p.Keys()

	var nss corev1.NamespaceList
	if err := p.reader.List(ctx, &nss); err != nil {
		return fmt.Errorf("list namespaces: %w", err)
	}
	metas := make([]metav1.ObjectMeta, len(nss.Items))
	for i := range nss.Items {
		metas[i] = nss.Items[i].ObjectMeta
	}
	resolved := teams.Resolve(keys, metas)

	var objs v1alpha1.GPUTeamList
	if err := p.reader.List(ctx, &objs); err != nil {
		return fmt.Errorf("list GPUTeams: %w", err)
	}
	var errs []error
	for i := range objs.Items {
		gt := &objs.Items[i]
		want := p.status(gt, resolved, objs.Items)
		if equality.Semantic.DeepEqual(gt.Status, want) {
			continue
		}
		before := gt.DeepCopy()
		gt.Status = want
		if err := p.writer.Status().Patch(ctx, gt, client.MergeFrom(before)); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("write the status of GPUTeam %s: %w", gt.Name, err))
		}
	}
	return errors.Join(errs...)
}

// status is the status a GPUTeam must have. Conditions keep their transition
// time while their status does not change.
func (p *TeamPublisher) status(gt *v1alpha1.GPUTeam, resolved *teams.Teams, all []v1alpha1.GPUTeam) v1alpha1.GPUTeamStatus {
	members := resolved.Namespaces(gt.Spec.Team)
	listed := members[:min(len(members), int(p.limit.Load()))]
	st := v1alpha1.GPUTeamStatus{
		NamespaceCount:     int32(len(members)), //nolint:gosec // bounded by the namespaces of one cluster
		ObservedGeneration: gt.Generation,
		Conditions:         slices.Clone(gt.Status.Conditions),
	}
	if len(listed) > 0 {
		st.Namespaces = slices.Clone(listed)
	}
	orgs := resolved.Orgs(gt.Spec.Team)
	listedOrgs := orgs[:min(len(orgs), int(p.orgLimit.Load()))]
	if len(orgs) > 0 {
		st.Organisations = slices.Clone(listedOrgs)
		st.OrganisationCount = int32(len(orgs)) //nolint:gosec // bounded by the namespaces of one cluster
	}

	set := func(typ string, ok bool, reason, msg string) {
		status := metav1.ConditionFalse
		if ok {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: typ, Status: status, Reason: reason, Message: msg, ObservedGeneration: gt.Generation,
		})
	}
	if len(members) > 0 {
		set(v1alpha1.GPUTeamNamespacesFound, true, "Found", "")
	} else {
		set(v1alpha1.GPUTeamNamespacesFound, false, v1alpha1.ReasonNoNamespaces,
			fmt.Sprintf("no namespace carries the team label with the value %q", gt.Spec.Team))
	}
	var others []string
	for _, name := range teams.Lookup(all, gt.Spec.Team).Objects {
		if name != gt.Name {
			others = append(others, name)
		}
	}
	if len(others) == 0 {
		set(v1alpha1.GPUTeamUnique, true, "Unique", "")
	} else {
		set(v1alpha1.GPUTeamUnique, false, v1alpha1.ReasonDuplicateTeam,
			fmt.Sprintf("GPUTeam %s also holds the team %q; the most restrictive reading applies", strings.Join(others, ", "), gt.Spec.Team))
	}
	if len(members) > len(listed) {
		set(v1alpha1.GPUTeamNamespacesTruncated, true, v1alpha1.ReasonTooManyNamespaces,
			fmt.Sprintf("%d namespaces; status.namespaces lists the first %d", len(members), len(listed)))
	} else {
		set(v1alpha1.GPUTeamNamespacesTruncated, false, "Complete", "")
	}
	if len(orgs) > len(listedOrgs) {
		set(v1alpha1.GPUTeamOrganisationsTruncated, true, v1alpha1.ReasonTooManyOrganisations,
			fmt.Sprintf("%d organisations; status.organisations lists the first %d", len(orgs), len(listedOrgs)))
	} else {
		set(v1alpha1.GPUTeamOrganisationsTruncated, false, "Complete", "")
	}
	return st
}
