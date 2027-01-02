package pools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/poolguard"
)

// AnnotationUsedPoolNames, on the policy that guards the GPUPoolClasses and
// the same on its binding, is the list of the pool names used so far. The two
// are taken together, so that one lost with its object is not a name given
// twice. Only cluster administrators and the operator may write either object.
const AnnotationUsedPoolNames = "opengpuaas.io/used-pool-names"

// DefaultProductAttribute is the device attribute that holds the card model
// where the OpenGPUaaS names none.
const DefaultProductAttribute = "model"

// NotInstalled: there is no OpenGPUaaS (nil), or it is being deleted, or none
// of its specs was ever applied (PoolClassInput.NoInstall).
func NotInstalled(cr *v1alpha1.OpenGPUaaS) bool {
	return cr == nil || !cr.DeletionTimestamp.IsZero() || cr.Status.AppliedSpec == nil
}

// ListedClasses are the DeviceClasses in the two lists of the install object,
// those of the spec and those the application still runs with.
func ListedClasses(cr *v1alpha1.OpenGPUaaS) []string {
	if cr == nil {
		return nil
	}
	names := slices.Concat(cr.Spec.ProtectedDeviceClasses, cr.Spec.AcknowledgedDeviceClasses)
	if last := cr.Status.AppliedSpec; last != nil {
		names = slices.Concat(names, last.ProtectedDeviceClasses, last.AcknowledgedDeviceClasses)
	}
	return names
}

// ProductAttribute is the device attribute that holds the card model, as the
// application runs with it.
func ProductAttribute(cr *v1alpha1.OpenGPUaaS) string {
	if cr == nil {
		return DefaultProductAttribute
	}
	applied := &cr.Spec
	if cr.Status.AppliedSpec != nil {
		applied = cr.Status.AppliedSpec
	}
	return cmp.Or(applied.Attributes.Product, DefaultProductAttribute)
}

// HandMadeNames are the pools of the spec and of the spec last applied.
func HandMadeNames(cr *v1alpha1.OpenGPUaaS) []string {
	if cr == nil {
		return nil
	}
	if cr.Status.AppliedSpec == nil {
		return nodeSet(cr.Spec.Pools)
	}
	return nodeSet(slices.Concat(cr.Spec.Pools, cr.Status.AppliedSpec.Pools))
}

// SetDeviceClasses sorts all DeviceClasses into those of the pools made by hand
// (HandMade), which it returns, and the others.
func (in *PoolClassInput) SetDeviceClasses(all []resourcev1.DeviceClass) (byHand []resourcev1.DeviceClass) {
	in.DeviceClasses = map[string]types.UID{}
	for _, c := range all {
		if slices.Contains(in.HandMade, c.Name) {
			byHand = append(byHand, c)
		} else {
			in.DeviceClasses[c.Name] = MadeFor(&c)
		}
	}
	return byHand
}

// MadeFor is the UID of the GPUPoolClass that a DeviceClass with the operator's
// label says it was made for; empty: none. Anybody could write both.
func MadeFor(dc *resourcev1.DeviceClass) types.UID {
	if dc.Labels[ManagedByLabel] != ManagedByOperator {
		return ""
	}
	return types.UID(dc.Annotations[AnnotationPoolClassUID])
}

// SetCards fills Published and BeingPublished from the ResourceSlices. It tries
// a DeviceClass for each model that one of Classes asks for.
func (in *PoolClassInput) SetCards(ctx context.Context, byHand []resourcev1.DeviceClass, published []resourcev1.ResourceSlice, product string) error {
	models, err := inventory.NodeModels(ctx, byHand, published, product)
	var being *inventory.BeingPublishedError
	if errors.As(err, &being) {
		where := "node " + being.Node
		if being.Node == "" {
			where = "resource pool " + being.Pool
		}
		in.BeingPublished = "Driver " + being.Driver + " is still publishing the cards of " + where + "."
		return nil
	}
	if err != nil {
		return err
	}
	tried := map[[2]string]string{}
	for _, m := range models {
		key := [2]string{m.Driver, m.Model}
		i := slices.IndexFunc(in.Classes, func(c v1alpha1.GPUPoolClass) bool { return c.Spec.Model == m.Model })
		if _, done := tried[key]; !done && i >= 0 {
			class, err := ManagedPool{Name: in.Classes[i].Name, UID: in.Classes[i].UID, Driver: m.Driver, Attribute: product, Model: m.Model}.DeviceClass()
			if err == nil {
				err = inventory.TrySelector(ctx, class, published, m.Driver)
			}
			if ctx.Err() != nil {
				return ctx.Err() // cut short: no answer
			}
			if err != nil {
				tried[key] = err.Error()
			} else {
				tried[key] = ""
			}
		}
		in.Published = append(in.Published, PublishedCards{Model: m.Model, Node: m.Node, Driver: m.Driver, HandMadePools: m.Classes, NoSelector: tried[key]})
	}
	return nil
}

// UsedPoolNames is what the policy and its binding say about the used names.
type UsedPoolNames struct {
	// Used is everything in either list.
	Used []UsedPoolName
	// Found: at least one list was understood; Garbled: one was not.
	Found, Garbled bool
	// Confirmed: a cluster administrator lets the operator start a new list.
	Confirmed bool
}

// ReadUsedPoolNames reads both; nil: missing.
func ReadUsedPoolNames(policy, binding *unstructured.Unstructured) UsedPoolNames {
	var n UsedPoolNames
	for _, u := range []*unstructured.Unstructured{policy, binding} {
		if u == nil {
			continue
		}
		if u == policy {
			n.Confirmed = u.GetAnnotations()[UsedPoolNamesConfirmed] != ""
		}
		text, ok := u.GetAnnotations()[AnnotationUsedPoolNames]
		if !ok {
			continue
		}
		list, err := ParseUsedPoolNames(text)
		if err != nil {
			n.Garbled = true
			continue
		}
		n.Found = true
		for _, name := range list {
			n.Used = JoinUsedPoolName(n.Used, name)
		}
	}
	return n
}

// Lost tells whether there was a list of used names that nobody can read now.
// With no list and no class that was ever judged, there was none.
func (n UsedPoolNames) Lost(classes []v1alpha1.GPUPoolClass) bool {
	return !n.Found && (n.Garbled || slices.ContainsFunc(classes, EverJudged))
}

// SetGuard fills what the policy that guards the GPUPoolClasses and its binding
// say (nil: missing): the names used so far, and which of Classes may have been
// written without that protection. Both are read after Classes: gone or changed
// meanwhile, they tell that what was read may have been written without them.
// vouched is false when they are not as the operator left them; every class is
// untrusted then.
func (in *PoolClassInput) SetGuard(policy, binding *unstructured.Unstructured) (vouched bool) {
	var record *poolguard.Record
	if policy != nil && binding != nil {
		record = poolguard.Parse(policy)
	}
	vouched = record != nil && record.Left(policy, binding)
	if vouched {
		// A class made since the record was written is not in it: while it is
		// not settled that class is untrusted all the same, and recorded at the
		// next look, before the record is settled.
		in.Untrusted = record.UntrustedClasses(in.Classes)
	} else {
		in.Untrusted = map[types.UID]int64{}
		for _, c := range in.Classes {
			in.Untrusted[c.UID] = c.Generation
		}
	}
	names := ReadUsedPoolNames(policy, binding)
	in.Used, in.UsedListFound = names.Used, names.Found
	in.NoUsedList = !names.Found && !names.Garbled && !names.Confirmed
	in.UsedListGarbled = !names.Found && names.Garbled && !names.Confirmed
	return vouched
}

// AddUsed is the input once the names of the first judgement (Note) are noted.
// While the install object is not reviewed, those made by hand are left out:
// they refuse a pool as long as they are on its list, but a stranger may have
// put them there, and a name noted is noted for ever.
func (in PoolClassInput) AddUsed(note []UsedPoolName) PoolClassInput {
	if in.InstallUntrusted {
		note = slices.DeleteFunc(slices.Clone(note), func(u UsedPoolName) bool { return u.UID == "" })
	}
	in.Used = slices.Clone(in.Used)
	for _, u := range note {
		in.Used = JoinUsedPoolName(in.Used, u)
	}
	in.UsedListFound, in.NoUsedList, in.UsedListGarbled = true, false, false
	return in
}

// ManagedNames are the names every managed pool has or had, sorted: the used
// names with the UID of a class.
func ManagedNames(used []UsedPoolName) []string {
	var names []string
	for _, u := range used {
		if u.UID != "" {
			names = append(names, u.Name)
		}
	}
	return nodeSet(names)
}

// NotedPool is the pool with the driver and the model noted for it; without
// them when the entries disagree.
func NotedPool(used []UsedPoolName, name string, uid types.UID) ManagedPool {
	p := ManagedPool{Name: name, UID: uid}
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

// JoinUsedPoolName adds an entry to the list. An entry is known by its name
// and UID: a second one only fills in what the first does not say. Where the
// two say different things, both stay, for the reader to see.
func JoinUsedPoolName(list []UsedPoolName, u UsedPoolName) []UsedPoolName {
	agree := func(a, b string) bool { return a == "" || b == "" || a == b }
	i := slices.IndexFunc(list, func(o UsedPoolName) bool {
		return o.Name == u.Name && o.UID == u.UID && agree(o.Model, u.Model) && agree(o.Driver, u.Driver)
	})
	if i < 0 {
		return append(list, u)
	}
	list[i].Model, list[i].Driver, list[i].Made = cmp.Or(list[i].Model, u.Model), cmp.Or(list[i].Driver, u.Driver), list[i].Made || u.Made
	return list
}

// usedPoolName is a UsedPoolName in the annotation.
type usedPoolName struct {
	Name   string    `json:"name"`
	UID    types.UID `json:"uid,omitempty"`
	Model  string    `json:"model,omitempty"`
	Driver string    `json:"driver,omitempty"`
	Made   bool      `json:"made,omitempty"`
}

// ParseUsedPoolNames reads the annotation, all or nothing: an entry left out
// would be a name to give again.
func ParseUsedPoolNames(text string) ([]UsedPoolName, error) {
	var list []usedPoolName
	if err := poolguard.StrictJSON(text, &list); err != nil {
		return nil, err
	}
	if list == nil {
		return nil, errors.New("no list") // null; no names are an empty list
	}
	out := make([]UsedPoolName, 0, len(list))
	for i, u := range list {
		if u.Name == "" || len(u.Name) > 253 {
			return nil, fmt.Errorf("entry %d has no name that a pool can have", i)
		}
		out = append(out, UsedPoolName(u))
	}
	return out, nil
}

// UsedPoolNamesText is the annotation for these names, in one order, so that
// the same names are the same text.
func UsedPoolNamesText(names []UsedPoolName) (string, error) {
	list := make([]usedPoolName, 0, len(names))
	for _, u := range names {
		list = append(list, usedPoolName(u))
	}
	slices.SortFunc(list, func(a, b usedPoolName) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.UID, b.UID), cmp.Compare(a.Model, b.Model), cmp.Compare(a.Driver, b.Driver))
	})
	text, err := json.Marshal(list)
	return string(text), err
}
