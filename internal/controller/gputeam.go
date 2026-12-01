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
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// TeamIndexField indexes GPUTeams by spec.team in the manager's cache.
const TeamIndexField = "spec.team"

// maxTeamOrganisations bounds status.organisations (the CRD's MaxItems).
const maxTeamOrganisations = 64

// TeamPublisher writes the status of every existing GPUTeam: the namespaces
// of the team, their true count, the organisations and the conditions. It
// runs on the leader only, with the debounce and the resync of the sizes
// publisher (runDebounced is shared), and is triggered by Namespace, GPUTeam
// and parameter ConfigMap events. It creates no GPUTeam and never writes a
// spec.
//
// It also owns the team and organisation keys, read live from the parameter
// ConfigMap through a cache of its own that holds that one object (the
// controller's Role allows list and watch on that name only). A value that is
// not valid keeps the last valid keys.
type TeamPublisher struct {
	reader client.Reader // the manager's cache: Namespaces and GPUTeams
	writer client.Client
	cache  cache.Cache // the manager's cache, for the event handlers
	// paramsCache holds the parameter ConfigMap and nothing else; nil when
	// there is no ConfigMap (--policy-params empty), when the keys stay at
	// their defaults.
	paramsCache cache.Cache
	params      types.NamespacedName

	keys atomic.Pointer[teams.Keys]
	// limit is how many namespaces status.namespaces lists; a variable so
	// that a test need not create 1024 namespaces.
	limit atomic.Int32
	// badKeys is the last invalid value logged, so it is logged once.
	badKeys string

	debounce, resync, retryMax time.Duration
	trigger                    chan struct{}
}

// NewTeamPublisher builds the publisher. params is the parameter ConfigMap
// (the zero name: no ConfigMap, default keys).
func NewTeamPublisher(cfg *rest.Config, scheme *runtime.Scheme, c cache.Cache, writer client.Client, params types.NamespacedName) (*TeamPublisher, error) {
	p := &TeamPublisher{
		reader:   c,
		cache:    c,
		writer:   writer,
		params:   params,
		debounce: sizesDebounce,
		resync:   sizesResync,
		retryMax: sizesRetryMax,
		trigger:  make(chan struct{}, 1),
	}
	p.limit.Store(v1alpha1.MaxTeamNamespaces)
	p.keys.Store(&teams.Keys{Team: teams.DefaultTeamKey})
	if params.Name != "" {
		pc, err := cache.New(cfg, cache.Options{
			Scheme: scheme,
			ByObject: map[client.Object]cache.ByObject{&corev1.ConfigMap{}: {Namespaces: map[string]cache.Config{
				params.Namespace: {FieldSelector: fields.OneTermEqualSelector("metadata.name", params.Name)},
			}}},
		})
		if err != nil {
			return nil, fmt.Errorf("cache of the policy parameters: %w", err)
		}
		p.paramsCache = pc
	}
	return p, nil
}

// Keys returns the keys in force: the last valid ones read from the
// parameter ConfigMap.
func (p *TeamPublisher) Keys() teams.Keys { return *p.keys.Load() }

// Notify asks for a publication; requests made while one is pending merge.
func (p *TeamPublisher) Notify() {
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// indexTeams registers the spec.team index.
func indexTeams(ctx context.Context, idx client.FieldIndexer) error {
	return idx.IndexField(ctx, &v1alpha1.GPUTeam{}, TeamIndexField, func(o client.Object) []string {
		return []string{o.(*v1alpha1.GPUTeam).Spec.Team}
	})
}

// watch makes the changes that can change a status trigger a publication: a
// namespace's labels, a GPUTeam's spec (not its status, which this publisher
// writes) and the parameter ConfigMap.
func (p *TeamPublisher) watch(ctx context.Context) error {
	notify := func(any) { p.Notify() }
	add := func(c cache.Cache, obj client.Object, h toolscache.ResourceEventHandler) error {
		inf, err := c.GetInformer(ctx, obj)
		if err != nil {
			return fmt.Errorf("informer for %T: %w", obj, err)
		}
		if _, err := inf.AddEventHandler(h); err != nil {
			return fmt.Errorf("watch %T: %w", obj, err)
		}
		return nil
	}
	if err := add(p.cache, &corev1.Namespace{}, toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			if !equality.Semantic.DeepEqual(o.(*corev1.Namespace).Labels, n.(*corev1.Namespace).Labels) {
				p.Notify()
			}
		},
	}); err != nil {
		return err
	}
	if err := add(p.cache, &v1alpha1.GPUTeam{}, toolscache.ResourceEventHandlerFuncs{
		AddFunc: notify, DeleteFunc: notify,
		UpdateFunc: func(o, n any) {
			if o.(*v1alpha1.GPUTeam).Generation != n.(*v1alpha1.GPUTeam).Generation {
				p.Notify()
			}
		},
	}); err != nil {
		return err
	}
	if p.paramsCache == nil {
		return nil
	}
	return add(p.paramsCache, &corev1.ConfigMap{}, toolscache.ResourceEventHandlerFuncs{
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
	if p.paramsCache != nil {
		go func() {
			if err := p.paramsCache.Start(ctx); err != nil {
				log.Error(err, "policy parameters cache stopped")
			}
		}()
		if !p.paramsCache.WaitForCacheSync(ctx) {
			return nil
		}
	}
	if err := p.watch(ctx); err != nil {
		log.Error(err, "watch namespaces, teams and parameters; statuses follow the resync only", "resync", p.resync.String())
	}
	log.Info("publishing the status of GPUTeams", "keys", p.Keys())
	p.Notify()
	resync := time.NewTicker(p.resync)
	defer resync.Stop()
	runDebounced(ctx, p.trigger, resync.C, p.debounce, p.retryMax, p.publish)
	return nil
}

// readKeys refreshes the keys from the parameter ConfigMap. Absent or
// invalid, the last valid keys stay and the problem is logged once.
func (p *TeamPublisher) readKeys(ctx context.Context) {
	if p.paramsCache == nil {
		return
	}
	var cm corev1.ConfigMap
	if err := p.paramsCache.Get(ctx, p.params, &cm); err != nil {
		p.logBadKeys(ctx, "policy parameters: "+err.Error(), err)
		return
	}
	k, err := teams.ParseKeys(cm.Data[teams.ParamTeamLabel], cm.Data[teams.ParamOrgLabel])
	if err != nil {
		p.logBadKeys(ctx, cm.Data[teams.ParamTeamLabel]+"|"+cm.Data[teams.ParamOrgLabel], err)
		return
	}
	p.badKeys = ""
	if old := p.Keys(); old != k {
		p.keys.Store(&k)
		// HOOK step 5c: requeue every GPUReservation here.
		logf.FromContext(ctx).Info("team label keys changed", "team", k.Team, "organisation", k.Org, "previousTeam", old.Team, "previousOrganisation", old.Org)
	}
}

func (p *TeamPublisher) logBadKeys(ctx context.Context, what string, err error) {
	if p.badKeys == what {
		return
	}
	p.badKeys = what
	logf.FromContext(ctx).Error(err, "the team label keys cannot be read; keeping the last valid ones", "keys", p.Keys())
}

// publish resolves the teams from the cached namespaces and writes the status
// of every GPUTeam that differs.
func (p *TeamPublisher) publish(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, sizesTimeout)
	defer cancel()
	p.readKeys(ctx)

	var nss corev1.NamespaceList
	if err := p.reader.List(ctx, &nss); err != nil {
		return fmt.Errorf("list namespaces: %w", err)
	}
	metas := make([]metav1.ObjectMeta, len(nss.Items))
	for i := range nss.Items {
		metas[i] = nss.Items[i].ObjectMeta
	}
	resolved := teams.Resolve(p.Keys(), metas)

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
	// shortcut: past 64 organisations the list is cut, not reported, until something shows it.
	if orgs := resolved.Orgs(gt.Spec.Team); len(orgs) > 0 {
		st.Organisations = slices.Clone(orgs[:min(len(orgs), maxTeamOrganisations)])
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
	return st
}
