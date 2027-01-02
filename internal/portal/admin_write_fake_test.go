package portal

import (
	"context"
	"fmt"
	"strconv"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The cluster-scoped objects of the Admin view's writes in fakeKube: GPUPool
// and GPUTeam, with the resourceVersion and generation rules of the API
// server (a stale resourceVersion conflicts; the generation moves with the
// spec only). The lock is held by the callers.

var (
	gpuPoolResource = schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gpupools"}
	gpuTeamResource = schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "gputeams"}
)

func (k *fakeKube) getCluster(key client.ObjectKey, obj client.Object) error {
	switch o := obj.(type) {
	case *v1alpha1.GPUPool:
		if k.poolGetErr != nil {
			return k.poolGetErr
		}
		for i := range k.gpuPools {
			if k.gpuPools[i].Name == key.Name {
				*o = *k.gpuPools[i].DeepCopy()
				return nil
			}
		}
		return apierrors.NewNotFound(gpuPoolResource, key.Name)
	case *v1alpha1.GPUTeam:
		for i := range k.gpuTeams {
			if k.gpuTeams[i].Name == key.Name {
				*o = *k.gpuTeams[i].DeepCopy()
				return nil
			}
		}
		return apierrors.NewNotFound(gpuTeamResource, key.Name)
	case *v1alpha1.GPUPoolClass:
		c, ok := k.poolClasses[key.Name]
		if k.poolClassErr != nil {
			return k.poolClassErr
		} else if !ok {
			return apierrors.NewNotFound(poolClassResource.GroupResource(), key.Name)
		}
		*o = *c.DeepCopy()
		return nil
	case *unstructured.Unstructured:
		if k.poolGuardErr != nil {
			return k.poolGuardErr
		}
		live, ok := k.poolGuard[o.GetKind()]
		if !ok || key.Name != live.GetName() {
			gr := policyGR
			if o.GetKind() == "ValidatingAdmissionPolicyBinding" {
				gr = bindingGR
			}
			return apierrors.NewNotFound(gr, key.Name)
		}
		o.Object = live.DeepCopy().Object
		return nil
	}
	return fmt.Errorf("unexpected get of %T", obj)
}

// typedPoolGuard reads into obj what poolGuard has of kind.
func (k *fakeKube) typedPoolGuard(key client.ObjectKey, kind string, obj any) error {
	u := &unstructured.Unstructured{}
	u.SetKind(kind)
	if err := k.getCluster(key, u); err != nil {
		return err
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, obj)
}

func (k *fakeKube) createTeam(t *v1alpha1.GPUTeam) error {
	if k.updateErr != nil {
		return k.updateErr
	}
	for i := range k.gpuTeams {
		if k.gpuTeams[i].Name == t.Name {
			return apierrors.NewAlreadyExists(gpuTeamResource, t.Name)
		}
	}
	next := t.DeepCopy()
	next.ResourceVersion, next.Generation, next.UID = "1", 1, k.newUID()
	k.gpuTeams = append(k.gpuTeams, *next)
	k.writes = append(k.writes, "create GPUTeam/"+t.Name)
	t.ResourceVersion, t.Generation = next.ResourceVersion, next.Generation
	return nil
}

// Update stores the GPUPool or GPUTeam obj as the API server does: its
// resourceVersion must be the stored one, it moves, and the generation moves
// when the spec differs. The status is the stored one.
func (k *fakeKube) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.updateErr != nil {
		return k.updateErr
	}
	bump := func(stored, got string, same bool, gen *int64) (string, error) {
		if got != stored {
			return "", apierrors.NewConflict(gpuTeamResource, obj.GetName(), fmt.Errorf("the object has been modified"))
		}
		if !same {
			*gen++
		}
		rv, _ := strconv.Atoi(stored)
		return strconv.Itoa(rv + 1), nil
	}
	switch o := obj.(type) {
	case *v1alpha1.GPUPool:
		for i := range k.gpuPools {
			s := &k.gpuPools[i]
			if s.Name != o.Name {
				continue
			}
			next := o.DeepCopy()
			next.Status, next.Generation = s.Status, s.Generation
			rv, err := bump(s.ResourceVersion, o.ResourceVersion, equality.Semantic.DeepEqual(s.Spec, o.Spec), &next.Generation)
			if err != nil {
				return err
			}
			next.ResourceVersion = rv
			*s = *next
			k.writes = append(k.writes, "update GPUPool/"+o.Name)
			o.ResourceVersion, o.Generation = rv, next.Generation
			return nil
		}
		return apierrors.NewNotFound(gpuPoolResource, o.Name)
	case *v1alpha1.GPUTeam:
		for i := range k.gpuTeams {
			s := &k.gpuTeams[i]
			if s.Name != o.Name {
				continue
			}
			next := o.DeepCopy()
			next.Status, next.Generation = s.Status, s.Generation
			rv, err := bump(s.ResourceVersion, o.ResourceVersion, equality.Semantic.DeepEqual(s.Spec, o.Spec), &next.Generation)
			if err != nil {
				return err
			}
			next.ResourceVersion = rv
			*s = *next
			k.writes = append(k.writes, "update GPUTeam/"+o.Name)
			o.ResourceVersion, o.Generation = rv, next.Generation
			return nil
		}
		return apierrors.NewNotFound(gpuTeamResource, o.Name)
	case *v1alpha1.GPUReservation:
		// As the API server: the resourceVersion must be the stored one.
		key := o.Namespace + "/" + o.Name
		s, ok := k.assignments[key]
		if !ok {
			return apierrors.NewNotFound(gaResource, o.Name)
		}
		next := o.DeepCopy()
		next.Status, next.Generation, next.UID = s.Status, s.Generation, s.UID
		rv, err := bump(s.ResourceVersion, o.ResourceVersion, equality.Semantic.DeepEqual(s.Spec, o.Spec), &next.Generation)
		if err != nil {
			return err
		}
		next.ResourceVersion = rv
		k.assignments[key] = next
		k.writes = append(k.writes, "update GPUReservation/"+key)
		o.ResourceVersion, o.Generation = rv, next.Generation
		return nil
	}
	return fmt.Errorf("unexpected update of %T", obj)
}

// team returns the stored GPUTeam of team (by spec.team), or nil.
func (k *fakeKube) team(team string) *v1alpha1.GPUTeam {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i := range k.gpuTeams {
		if k.gpuTeams[i].Spec.Team == team {
			return k.gpuTeams[i].DeepCopy()
		}
	}
	return nil
}

// pool returns the stored GPUPool of that name, or nil.
func (k *fakeKube) pool(name string) *v1alpha1.GPUPool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i := range k.gpuPools {
		if k.gpuPools[i].Name == name {
			return k.gpuPools[i].DeepCopy()
		}
	}
	return nil
}
