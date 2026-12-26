package operator

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// managedPools are the managed pools that the application works with: those
// whose class has the operator's finalizer, so also one being removed, and
// those of which only the operator's DeviceClass is left. Both must be on the
// list of the used names. The name of a pool made by hand is never among them:
// its settings could not be deleted any more, and its claims would wait for a
// class that is not its own.
//
// They are read from the API server, but not where there never was one
// (neverManaged). With an error they are not known, and no list may be written
// without them.
func (r *Reconciler) managedPools(ctx context.Context, cr *v1alpha1.OpenGPUaaS, handMade []string, live []*unstructured.Unstructured) ([]pools.ManagedPool, error) {
	if neverManaged(cr, live) {
		return nil, nil
	}
	used, classes, err := r.readUsedPoolNames(ctx)
	if err != nil {
		return nil, err
	}
	return r.managedNow(ctx, used, classes, handMade)
}

// managedNow are the managed pools of managedPools, by the used names and the
// classes read just before.
func (r *Reconciler) managedNow(ctx context.Context, used []UsedPoolName, classes []v1alpha1.GPUPoolClass, handMade []string) ([]pools.ManagedPool, error) {
	if len(managedNames(used)) == 0 {
		return nil, nil
	}
	var deviceClasses resourcev1.DeviceClassList
	if err := r.Kube.List(ctx, &deviceClasses); err != nil {
		return nil, fmt.Errorf("list the DeviceClasses: %w", err)
	}
	var out []pools.ManagedPool
	add := func(name string, uid types.UID) {
		if uid == "" || !noted(used, name, uid) || slices.Contains(handMade, name) ||
			slices.ContainsFunc(out, func(p pools.ManagedPool) bool { return p.Name == name }) {
			return
		}
		out = append(out, usedPool(used, name, uid))
	}
	for i := range classes {
		if controllerutil.ContainsFinalizer(&classes[i], PoolClassFinalizer) {
			add(classes[i].Name, classes[i].UID)
		}
	}
	for i := range deviceClasses.Items {
		add(deviceClasses.Items[i].Name, madeFor(&deviceClasses.Items[i]))
	}
	slices.SortFunc(out, func(a, b pools.ManagedPool) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// neverManaged tells whether the application never had a managed pool: every
// policy that protects their names is there with none, and the settings written
// last have none. The look at the classes writes the names before the pool may
// be offered, and never takes one out. A policy that is missing, a list that
// nobody understands, or a new installation that has written none, beside what
// may be left of one before, tells nothing.
func neverManaged(cr *v1alpha1.OpenGPUaaS, live []*unstructured.Unstructured) bool {
	if cr.Status.PolicySettings == nil || len(cr.Status.PolicySettings.ManagedPools) > 0 {
		return false
	}
	for name, list := range namePolicies {
		if list != managedNamesList {
			continue
		}
		i := slices.IndexFunc(live, func(u *unstructured.Unstructured) bool { return u.GetName() == name })
		if i < 0 {
			return false
		}
		if names, understood := policyNames(live[i], list); !understood || len(names) > 0 {
			return false
		}
	}
	return true
}

// usedPool is the pool with the driver and the model noted for it; without
// them when the entries disagree.
func usedPool(used []UsedPoolName, name string, uid types.UID) pools.ManagedPool {
	p := pools.ManagedPool{Name: name, UID: uid}
	entries := 0
	for _, u := range used {
		if u.Name == name && u.UID == uid {
			entries++
			p.Driver, p.Model = u.Driver, u.Model
		}
	}
	if entries != 1 {
		p.Driver, p.Model = "", ""
	}
	return p
}

// managedModel is what a GPUPoolClass takes for a model. The regexp is never
// modified after compilation.
var managedModel = regexp.MustCompile(`^[A-Za-z0-9._-]+( [A-Za-z0-9._-]+)*$`)

// managedPoolsArg is the --managed-pools of the controller and the portal. Both
// stop at the start, with every pool, at a text they cannot read: a pool whose
// driver or model is not as they expect is there with its name alone, and then
// no claim is made in it.
func managedPoolsArg(list []pools.ManagedPool) string {
	entries := make([]string, 0, len(list))
	for _, p := range list {
		entry := p.Name
		if len(p.Driver) <= 63 && len(validation.IsDNS1123Subdomain(p.Driver)) == 0 && len(p.Model) <= 64 && managedModel.MatchString(p.Model) {
			entry += "=" + p.Driver + "/" + p.Model
		}
		entries = append(entries, entry)
	}
	return strings.Join(entries, ",")
}

// managedPoolNames are the names of the managed pools; nil: there is none.
func (s Settings) managedPoolNames() []string {
	var names []string
	for _, p := range s.ManagedPools {
		names = append(names, p.Name)
	}
	return names
}

// allPools are the pools the application offers: those made by hand, then the
// managed ones.
func (s Settings) allPools() []string { return withMore(s.Pools, s.managedPoolNames()) }

// withMore is list with those of more that it does not have, behind it.
func withMore(list, more []string) []string {
	out := slices.Clone(list)
	for _, v := range more {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// poolComesOrGoes lets through the events after which the lists of the
// application have another pool: the operator's finalizer comes on a
// GPUPoolClass or goes, or the class itself goes. The install pass asked for
// then waits for its turn behind a look at the classes that is going on.
var poolComesOrGoes = predicate.Funcs{
	CreateFunc: func(event.CreateEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		return controllerutil.ContainsFinalizer(e.ObjectOld, PoolClassFinalizer) != controllerutil.ContainsFinalizer(e.ObjectNew, PoolClassFinalizer)
	},
	GenericFunc: func(event.GenericEvent) bool { return false },
}
