package pools

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/poolguard"
)

// MaxUsedPoolNames bounds the list of the used names. When it is full no new
// pool is accepted: its name could not be kept from a later one.
const MaxUsedPoolNames = 256

// UsedPoolNamesConfirmed is the annotation with which a cluster administrator
// lets the operator start a new list of used names after both were lost.
const UsedPoolNamesConfirmed = "opengpuaas.io/used-pool-names-confirmed"

// MaxPools is the most pools there can be, made by hand and managed together.
const MaxPools = 32

// PoolClassFinalizer holds a GPUPoolClass being deleted until the operator
// has removed what it made for the pool. Only the operator may add it or take
// it off.
const PoolClassFinalizer = "opengpuaas.io/pool"

// Reasons of the verdict on a GPUPoolClass.
const (
	ReasonPoolAccepted          = "Accepted"
	ReasonPoolPreparing         = "Preparing"
	ReasonPoolBeingRemoved      = "BeingRemoved"
	ReasonPoolUnprotectedWrite  = poolguard.ReasonWrittenUnprotected
	ReasonPoolModelChanged      = "ModelChanged"
	ReasonPoolNameTaken         = "NameTaken"
	ReasonPoolNameUsedBefore    = "NameUsedBefore"
	ReasonPoolNamesExhausted    = "PoolNamesExhausted"
	ReasonPoolNamesLost         = poolguard.ReasonUsedNamesLost
	ReasonPoolTooMany           = "TooManyPools"
	ReasonPoolNodesNotSaid      = "NodesNotSaid"
	ReasonPoolNodeTaken         = "NodeInAnotherPool"
	ReasonPoolCardsInHandMade   = "CardsInHandMadePool"
	ReasonPoolInstallUntrusted  = "InstallNotReviewed"
	ReasonPoolWaitingForInstall = "WaitingForInstall"
	ReasonPoolModelNotPublished = "ModelNotPublished"

	ReasonPoolModelFromTwoDrivers = "ModelFromTwoDrivers"
	ReasonPoolModelNotSelectable  = "ModelNotSelectable"
	ReasonPoolDriverChanged       = "DriverChanged"
	ReasonPoolCardsBeingPublished = "CardsBeingPublished"
)

// UsedPoolName is a pool name that is never given to another pool.
type UsedPoolName struct {
	Name string
	// UID is the GPUPoolClass that has or had the name; empty for a pool of
	// the hand-made list.
	UID types.UID
	// Model is the card model that GPUPoolClass was accepted with; empty for
	// a pool of the hand-made list.
	Model string
	// Driver is the DRA driver that published the cards then; empty when that
	// was not one driver, and for a hand-made pool.
	Driver string
	// Made: the operator made the DeviceClass of the pool once, and read it
	// back. So one that is missing was deleted, and the claims of the pool's
	// reservations may be there.
	Made bool
}

// PublishedCards says that a node publishes cards of a model.
type PublishedCards struct {
	Model string
	// Node is empty for cards published for several nodes.
	Node string
	// Driver is the DRA driver that publishes them.
	Driver string
	// HandMadePools are the pools of the hand-made list whose DeviceClass
	// selects at least one of these cards.
	HandMadePools []string
	// NoSelector says why no DeviceClass can select the cards of this driver
	// and model safely; empty: one can, or no pool asks for the model.
	NoSelector string
}

// PoolReadiness is what the DeviceClass of a pool adds to the verdict.
type PoolReadiness struct {
	// Ready: it is right, and so is the protection of its name.
	Ready bool
	// Unsure: that cannot be told now. Ready is false.
	Unsure bool
	// Reason and Message are for the administrator: why it is not ready, or a
	// warning about a pool that is.
	Reason, Message string
}

// PoolClassInput is all that the verdicts depend on, as the API server has it
// now. A caller that could not read a part of it does not judge: missing
// cards or names would be taken for the truth.
type PoolClassInput struct {
	// Incomplete: a part could not be read, so only RefusePoolClasses may have it.
	Incomplete bool
	// Classes are all GPUPoolClasses, those being deleted included.
	Classes []v1alpha1.GPUPoolClass
	// HandMade are the pools whose DeviceClass is made by hand
	// (OpenGPUaaS spec.pools).
	HandMade []string
	// DeviceClasses are all others, by name, with the UID of the GPUPoolClass
	// that a DeviceClass with the operator's label was made for; empty: none.
	DeviceClasses map[string]types.UID
	// Listed are the DeviceClasses in the lists of protected and acknowledged
	// ones of the OpenGPUaaS. No new pool gets such a name.
	Listed []string
	// Used are the names noted so far.
	Used []UsedPoolName
	// NoUsedList: Used exists nowhere, neither on the protection policy nor on
	// its binding, and no administrator confirmed that a new one is started.
	NoUsedList bool
	// UsedListGarbled: a list was read on the policy or its binding, none
	// could be understood, and no administrator confirmed that a new one is
	// started. It proves that there was a list, also without any class.
	UsedListGarbled bool
	// UsedListFound: Used was read, and is not a new list. A pool in use is on
	// it then, so an untrusted class that has nodes and is not on it got them
	// from a stranger, and its name is not noted: a name is noted for ever.
	UsedListFound bool
	// Published are the cards the GPU driver publishes.
	Published []PublishedCards
	// BeingPublished says which cards are still being published; empty: none.
	// Published is then not complete, and proves nothing.
	BeingPublished string
	// Readiness has an entry for every pool, by the UID of its GPUPoolClass; a
	// pool without one is not ready. nil: the question is what speaks against
	// a pool but for its DeviceClass, which must be known before that one is
	// looked at (keepDeviceClasses). Such a verdict is never written.
	Readiness map[types.UID]PoolReadiness
	// Untrusted gives, for a GPUPoolClass that existed while its write
	// protection was missing, the highest generation that may have been
	// written then.
	Untrusted map[types.UID]int64
	// InstallUntrusted: HandMade is read from an OpenGPUaaS that may have been
	// written while its own protection was missing, so a pool may be missing
	// in it.
	InstallUntrusted bool
	// NoInstall: there is no OpenGPUaaS, or it is being deleted, or none of its
	// specs was ever applied. Its uninstall counts the pools, so none may be
	// added; and a removal waits for policies that only an applied spec brings.
	NoInstall bool
	// Removing says, for a pool being removed, what it still waits for.
	Removing map[string]string
	// Released are the classes being deleted that the operator holds no more:
	// only another tool still does. Their nodes are free.
	Released map[types.UID]bool
}

// drivers are those that publish the model on these nodes, sorted; nil: on any.
func (in PoolClassInput) drivers(model string, nodes *v1alpha1.PoolClassNodes) []string {
	var out []string
	for _, c := range in.Published {
		if c.Model == model && !slices.Contains(out, c.Driver) && (nodes == nil || nodes.AllNodes || hasNode(nodes, c.Node)) {
			out = append(out, c.Driver)
		}
	}
	slices.Sort(out)
	return out
}

// driverOf is the driver of a pool that has none noted: the one on its nodes,
// or, while they have no card, the one there is; empty: that is not one.
func (in PoolClassInput) driverOf(model string, nodes *v1alpha1.PoolClassNodes) string {
	found := in.drivers(model, nodes)
	if len(found) == 0 {
		found = in.drivers(model, nil)
	}
	if len(found) != 1 {
		return ""
	}
	return found[0]
}

// laterDriver is the one driver that publishes the model, on any node, for a
// pool that was noted without one: the nodes it has may be a stranger's. Empty:
// that is not one, or no DeviceClass can select its cards.
func (in PoolClassInput) laterDriver(model string) string {
	found := in.drivers(model, nil)
	if len(found) != 1 || slices.ContainsFunc(in.Published, func(c PublishedCards) bool { return c.Model == model && c.NoSelector != "" }) {
		return ""
	}
	return found[0]
}

// PoolClassVerdict is what the operator writes in the status of one
// GPUPoolClass.
type PoolClassVerdict struct {
	Name string
	// Accepted: the present spec is the one in force, so new requests may get
	// a GPU on Nodes.
	Accepted bool
	// Unknown: a new pool cannot be judged now. Accepted is false.
	Unknown bool
	// Reason and Message are for the administrator. An accepted pool has
	// another reason than ReasonPoolAccepted when no node publishes its model
	// any more.
	Reason, Message string
	// Nodes is the new status.accepted; nil: absent.
	Nodes *v1alpha1.PoolClassNodes
}

// PoolClassJudgement is the result of one look at all GPUPoolClasses.
type PoolClassJudgement struct {
	// Note are the names to add to the used ones, before any verdict is
	// written: a name that was given and not noted could be given again. One
	// that is there already is noted again with the driver that it lacked.
	Note []UsedPoolName
	// NamesLost: there was a list of used names and it is lost, so no pool is
	// accepted. The caller then writes no list, not even an empty one: the
	// next look would not see the loss, though nobody confirmed a new list.
	// Else it writes the list before the first verdict, also when it is empty.
	NamesLost bool
	// Verdicts has one for every GPUPoolClass, but for a pool in use that
	// cannot be judged now (BeingPublished, PoolReadiness.Unsure), in the order in which they are
	// written: a pool that gives up a node comes before the one that gets it.
	// So after any number of writes, no two pools have the same node. When a
	// write fails, those behind it are not made; the classes are read and
	// judged again.
	Verdicts []PoolClassVerdict
}

// JudgePoolClasses tells for every GPUPoolClass whether its present spec is
// accepted, and which nodes it has.
//
// It judges the oldest pool first and starts again from it after each accepted
// spec, until a whole round accepts none: a node that a younger pool gives up
// goes to the oldest one that asks for it. A spec is accepted only if no other
// pool has one of its nodes; what a waiting pool asks for counts for nothing.
// It ends, as a spec is accepted at most once.
func JudgePoolClasses(in PoolClassInput) PoolClassJudgement {
	j := newPoolJudge(in)
	// What gives up its nodes is written before what may get them.
	written := slices.DeleteFunc(slices.Clone(j.pools), func(p *judgedPool) bool { return !in.Released[p.class.UID] })
	for {
		p := j.nextAccepted()
		if p == nil {
			break
		}
		if !p.noted {
			j.note(UsedPoolName{Name: p.class.Name, UID: p.class.UID, Model: p.model, Driver: p.driver})
			p.noted = true
		}
		p.nodes = p.wants
		written = append(written, p)
	}
	for _, p := range j.pools {
		if !slices.Contains(written, p) {
			written = append(written, p)
		}
	}
	out := PoolClassJudgement{Note: j.notes, NamesLost: j.namesLost}
	for _, p := range written {
		v := j.verdict(p)
		if v.Reason == ReasonPoolCardsBeingPublished && p.nodes != nil {
			// A pool in use keeps the verdict it has. But a fault of its
			// DeviceClass or its protection is known without the cards.
			ready, seen := in.Readiness[p.class.UID]
			if !seen || ready.Ready || ready.Unsure {
				continue
			}
			v.Unknown, v.Reason, v.Message = false, ready.Reason, ready.Message
		}
		if v.Reason == poolKeeps {
			continue
		}
		out.Verdicts = append(out.Verdicts, v)
	}
	return out
}

// withNodesNotVouched is the verdict, or, when the pool keeps nodes that may be
// a stranger's, the one that says so.
func (p *judgedPool) withNodesNotVouched(v PoolClassVerdict) PoolClassVerdict {
	if v.Accepted || p.nodes == nil || !NodesNotVouched(p.class) {
		return v
	}
	switch v.Reason {
	case ReasonPoolNamesLost, ReasonPoolBeingRemoved, ReasonPoolUnprotectedWrite:
	default:
		v.Reason, v.Message = ReasonPoolUnprotectedWrite, "The nodes this pool has now may have been written while its write protection was missing, and its spec cannot replace them yet. "+
			v.Message+" Until then no reservation is made longer."
	}
	return v
}

// EverJudged tells whether the class has an answer of the operator, or its
// finalizer, which comes just before the first answer and after the name was
// noted. That one is safe to trust: the policy lets nobody but the operator put
// it on, and it gives no node, so one forged without the policy costs at most a
// confirmation and a name.
func EverJudged(c v1alpha1.GPUPoolClass) bool {
	s := &c.Status
	return s.ObservedGeneration != 0 || len(s.Conditions) > 0 || s.Accepted != nil || controllerutil.ContainsFinalizer(&c, PoolClassFinalizer)
}

// NodesNotVouched tells whether the nodes in the status may be a stranger's.
// The review of a class vouches for its spec only, so this lasts until a spec
// is accepted: the last verdict says so, or somebody took it away, since the
// operator writes the nodes and a verdict together.
func NodesNotVouched(c *v1alpha1.GPUPoolClass) bool {
	last := meta.FindStatusCondition(c.Status.Conditions, poolguard.ConditionAccepted)
	return last == nil || last.Reason == ReasonPoolUnprotectedWrite || last.Reason == ReasonPoolNamesLost
}

// judgedPool is one GPUPoolClass during the judgement.
type judgedPool struct {
	class *v1alpha1.GPUPoolClass
	// wants is the node choice of the spec, nodes the one in force; nil: none.
	// Both are sorted copies.
	wants, nodes *v1alpha1.PoolClassNodes
	// model is the one the nodes in force are of.
	model string
	// noted: the name is among the used ones as this pool's.
	noted bool
	// models are the ones noted with it. More than one: the list contradicts
	// itself, and model is then only a guess.
	models []string
	// driver is the one noted with it, or else the one that is to be; empty:
	// not known, and then the cards of every driver count.
	driver string
	// driverLater: it was noted without a driver and never had a DeviceClass, so
	// it may still get one (laterDriver).
	driverLater bool
	// unsure: nobody can tell now whether it is ready (PoolReadiness.Unsure),
	// so it keeps the nodes it has, and no other pool gets them.
	unsure bool
}

// poolKeeps is no reason that is ever written: the verdict stays as it is.
const poolKeeps = "Keep"

// inForce: the spec asks for nothing that the pool does not have already.
func (p *judgedPool) inForce() bool {
	return p.nodes != nil && p.nodes.AllNodes == p.wants.AllNodes && slices.Equal(p.nodes.Nodes, p.wants.Nodes)
}

// RefusePoolClasses are the refusals that hold for the pools as they stand,
// for a caller that cannot write its whole judgement: none depends on a spec
// that is still to be accepted. It accepts nothing, gives no pool a node, and
// leaves out every pool that nothing proven speaks against. Of an Incomplete
// input it takes what needs only the classes, the names and Untrusted. A fault
// in Readiness closes an open pool in every case.
func RefusePoolClasses(in PoolClassInput) []PoolClassVerdict {
	j := newPoolJudge(in)
	j.in.Readiness = nil // what speaks against the pool but for its DeviceClass
	var out []PoolClassVerdict
	for _, p := range j.pools {
		v := j.verdict(p)
		var proven bool
		switch v.Reason {
		case ReasonPoolNamesLost, ReasonPoolBeingRemoved, ReasonPoolUnprotectedWrite:
			proven = true
		case ReasonPoolNameUsedBefore:
			proven = !in.Incomplete || j.namesContradict(p) != ""
		default:
			proven = !in.Incomplete && !v.Accepted && !v.Unknown && v.Reason != poolKeeps
		}
		if !proven {
			ready, seen := in.Readiness[p.class.UID]
			if !seen || ready.Ready || ready.Unsure || !PoolOpen(p.class) {
				continue
			}
			v = PoolClassVerdict{Name: p.class.Name, Reason: ready.Reason, Message: ready.Message, Nodes: p.nodes}
		}
		out = append(out, v)
	}
	return out
}

// PoolOpen: the last verdict is Accepted, whatever spec it was about.
func PoolOpen(c *v1alpha1.GPUPoolClass) bool {
	return meta.IsStatusConditionTrue(c.Status.Conditions, poolguard.ConditionAccepted)
}

type poolJudge struct {
	in PoolClassInput
	// namesLost: there was a list of used names, and there is none now.
	namesLost bool
	// pools are all of them, the oldest first.
	pools []*judgedPool
	notes []UsedPoolName
}

func newPoolJudge(in PoolClassInput) *poolJudge {
	j := &poolJudge{in: in}
	for i := range in.Classes {
		c := &in.Classes[i]
		p := &judgedPool{class: c, model: c.Spec.Model, wants: nodeChoice(c.Spec.AllNodes, c.Spec.Nodes)}
		if a := c.Status.Accepted; a != nil && (a.AllNodes || len(a.Nodes) > 0) {
			p.nodes = nodeChoice(a.AllNodes, a.Nodes)
			p.unsure = in.Readiness[c.UID].Unsure
		}
		var drivers []string
		entries, made := 0, in.DeviceClasses[c.Name] == c.UID
		for _, u := range in.Used {
			if u.Name == c.Name && u.UID == c.UID {
				p.noted = true
				entries, made = entries+1, made || u.Made
				if u.Driver != "" && !slices.Contains(drivers, u.Driver) {
					drivers = append(drivers, u.Driver)
				}
				if u.Model != "" && !slices.Contains(p.models, u.Model) {
					p.models = append(p.models, u.Model)
				}
			}
		}
		if len(p.models) > 0 && !slices.Contains(p.models, p.model) {
			p.model = p.models[0]
		}
		switch {
		case !p.noted:
			p.driver = in.driverOf(p.model, cmp.Or(p.nodes, p.wants))
		case len(drivers) == 1:
			p.driver = drivers[0]
		}
		p.driverLater = entries == 1 && len(drivers) == 0 && len(p.models) == 1 && !made && c.DeletionTimestamp.IsZero() && !j.untrusted(c)
		j.pools = append(j.pools, p)
	}
	slices.SortFunc(j.pools, func(a, b *judgedPool) int {
		return cmp.Or(a.class.CreationTimestamp.Compare(b.class.CreationTimestamp.Time), cmp.Compare(a.class.Name, b.class.Name))
	})
	// A first install has no list at all and no verdict yet. Else the write protection
	// that held the list was gone, and a status may be forged: it must not
	// start the new list.
	// A DeviceClass made for a pool class that is gone proves a list too.
	orphans := j.orphans()
	j.namesLost = in.UsedListGarbled || in.NoUsedList && (len(orphans) > 0 || slices.ContainsFunc(in.Classes, EverJudged))
	if j.namesLost {
		return j
	}
	// The pools in use come first: with the names lost, one whose name is on
	// the hand-made list by mistake must not lose it for good. Nodes in the
	// status do not give a pool a name that was used before. A class with the
	// operator's finalizer had its name noted too, also before it had nodes.
	for _, p := range j.pools {
		if in.BeingPublished != "" {
			return j // the driver of a pool cannot be told, so nothing is noted
		}
		managed := p.nodes != nil || controllerutil.ContainsFinalizer(p.class, PoolClassFinalizer)
		if managed && !p.noted && !j.usedBefore(p) && !(in.UsedListFound && j.untrusted(p.class)) {
			j.note(UsedPoolName{Name: p.class.Name, UID: p.class.UID, Model: p.model, Driver: p.driver})
			p.noted = true
		}
		if p.driver == "" && p.driverLater {
			if p.driver = in.laterDriver(p.model); p.driver != "" {
				// No new name, so it needs no room on the list.
				j.notes = append(j.notes, UsedPoolName{Name: p.class.Name, UID: p.class.UID, Model: p.model, Driver: p.driver})
			}
		}
	}
	// A new list has the DeviceClasses that are left of pools whose class is
	// gone: else nobody knows them, and an uninstall leaves them behind.
	for _, u := range orphans {
		if !in.UsedListFound && !slices.ContainsFunc(j.notes, func(n UsedPoolName) bool { return n.Name == u.Name }) {
			j.note(u)
		}
	}
	for _, p := range j.pools {
		if in.Released[p.class.UID] {
			p.nodes = nil // its name stays used
		}
	}
	// A name taken off the hand-made list later must not be given to a
	// managed pool.
	for _, name := range slices.Sorted(slices.Values(in.HandMade)) {
		if !slices.ContainsFunc(slices.Concat(in.Used, j.notes), func(u UsedPoolName) bool { return u.Name == name }) {
			j.note(UsedPoolName{Name: name})
		}
	}
	return j
}

// orphans are the DeviceClasses with the operator's label and the UID of a
// GPUPoolClass that is gone, as used names.
func (j *poolJudge) orphans() []UsedPoolName {
	var out []UsedPoolName
	for _, name := range slices.Sorted(maps.Keys(j.in.DeviceClasses)) {
		uid := j.in.DeviceClasses[name]
		if uid != "" && !slices.ContainsFunc(j.pools, func(p *judgedPool) bool { return p.class.UID == uid }) {
			out = append(out, UsedPoolName{Name: name, UID: uid})
		}
	}
	return out
}

// untrusted: the present spec may have been written without the protection.
func (j *poolJudge) untrusted(c *v1alpha1.GPUPoolClass) bool {
	generation, was := j.in.Untrusted[c.UID]
	return was && c.Generation <= generation
}

// usedBefore: the name was given, and not to this pool.
func (j *poolJudge) usedBefore(p *judgedPool) bool {
	return !p.noted && slices.ContainsFunc(slices.Concat(j.in.Used, j.notes), func(u UsedPoolName) bool { return u.Name == p.class.Name })
}

// namesContradict says how the list contradicts itself on the pool: its name is
// there for two different classes, or for this one with two card models; empty:
// it does not. Nobody can tell which entry is right, so the pool gets nothing
// until the list is corrected.
func (j *poolJudge) namesContradict(p *judgedPool) string {
	var first types.UID
	for _, u := range j.in.Used {
		if u.Name != p.class.Name || u.UID == "" {
			continue
		}
		if first != "" && u.UID != first {
			return "for two different pools"
		}
		first = u.UID
	}
	if len(p.models) > 1 {
		return "with two different card models"
	}
	return ""
}

func nodeChoice(all bool, nodes []string) *v1alpha1.PoolClassNodes {
	if all {
		return &v1alpha1.PoolClassNodes{AllNodes: true}
	}
	return &v1alpha1.PoolClassNodes{Nodes: slices.Compact(slices.Sorted(slices.Values(nodes)))}
}

// namesFull: no name can be noted any more.
func (j *poolJudge) namesFull() bool { return len(j.in.Used)+len(j.notes) >= MaxUsedPoolNames }

// note adds a used name while there is room. Without room nothing is lost: no
// pool is accepted any more, so no name is given again.
func (j *poolJudge) note(u UsedPoolName) {
	if !j.namesFull() {
		j.notes = append(j.notes, u)
	}
}

// nextAccepted is the oldest pool whose spec is not in force and may be; nil:
// none.
func (j *poolJudge) nextAccepted() *judgedPool {
	for _, p := range j.pools {
		if !p.inForce() {
			if reason, _ := j.objection(p); reason == "" {
				return p
			}
		}
	}
	return nil
}

func (j *poolJudge) verdict(p *judgedPool) PoolClassVerdict {
	v := PoolClassVerdict{Name: p.class.Name, Nodes: p.nodes}
	v.Reason, v.Message = j.objection(p)
	// The cards of a pool in use may go for a while, as when the driver
	// restarts. That takes nothing from the pool, and gives it nothing.
	away := v.Reason == ReasonPoolModelNotPublished && p.inForce()
	if v.Reason != "" && !away {
		v.Unknown = v.Reason == ReasonPoolCardsBeingPublished
		return p.withNodesNotVouched(v)
	}
	ready := PoolReadiness{Ready: true}
	if j.in.Readiness != nil {
		ready = j.in.Readiness[p.class.UID]
	}
	v.Accepted = ready.Ready
	switch {
	case !ready.Ready:
		v.Reason, v.Message = cmp.Or(ready.Reason, ReasonPoolPreparing), cmp.Or(ready.Message, "This pool is being prepared.")
	case !away:
		v.Reason, v.Message = cmp.Or(ready.Reason, ReasonPoolAccepted), cmp.Or(ready.Message, "The pool is accepted.")
	}
	return v
}

// foreignClass: the DeviceClass with the name of the pool was not made for a
// managed pool: that takes the operator's label, and the UID that is noted
// with the name.
func (j *poolJudge) foreignClass(name string) bool {
	uid, exists := j.in.DeviceClasses[name]
	return exists && (uid == "" || !Noted(slices.Concat(j.in.Used, j.notes), name, uid))
}

// Noted: the name was given to the GPUPoolClass with this UID.
func Noted(used []UsedPoolName, name string, uid types.UID) bool {
	return slices.ContainsFunc(used, func(u UsedPoolName) bool { return u.Name == name && u.UID == uid })
}

// objection is the first thing that speaks against the spec of the pool, as
// the pools stand now; empty: nothing. What cannot be trusted, or never be
// corrected, comes first, and a wait that needs nobody comes last.
func (j *poolJudge) objection(p *judgedPool) (reason, message string) {
	c := p.class
	switch {
	case j.namesLost:
		return ReasonPoolNamesLost, "The list of the pool names used before is lost. Check the pools, then add the annotation " + UsedPoolNamesConfirmed + " (a date or a name) " +
			"to the ValidatingAdmissionPolicy " + poolguard.Policy + ". Names of pools already removed will not be on the new list: do not use them again. " +
			"Until then new requests wait in every pool, and no reservation is made longer. What runs goes on."
	case !c.DeletionTimestamp.IsZero():
		return ReasonPoolBeingRemoved, cmp.Or(j.in.Removing[c.Name], "This pool is being removed. It takes no new requests.")
	case j.untrusted(c):
		// Never advise to delete the pool or to change its nodes: its name
		// could not be used again, and another pool could get the nodes.
		return ReasonPoolUnprotectedWrite, "This pool may have been written while its write protection was missing. Check it, then change spec.reviewed (a date or a name). " +
			"Until then new requests in this pool wait, and no reservation is made longer. What runs goes on."
	case j.namesContradict(p) != "":
		return ReasonPoolNameUsedBefore, "The list of used pool names has this name " + j.namesContradict(p) + ". Take the wrong entry out of the annotation " + AnnotationUsedPoolNames +
			" of the ValidatingAdmissionPolicy " + poolguard.Policy + " and of its binding, both in one command, then look at both again: " +
			"the operator writes the entry back when only one is corrected. Change nothing else in this pool until then." + p.consequence()
	case c.Spec.Model != p.model:
		return ReasonPoolModelChanged, fmt.Sprintf("The card model of a pool cannot be changed. Set it back to %q, or make a new pool for the other model.", p.model) + p.consequence()
	case slices.Contains(j.in.HandMade, c.Name) && p.nodes != nil:
		return ReasonPoolNameTaken, "The name " + c.Name + " is also on the list of the pools made by hand. Take it off that list." + p.consequence()
	case slices.Contains(j.in.HandMade, c.Name):
		return ReasonPoolNameTaken, "The name " + c.Name + " belongs to a pool that was made by hand. " + chooseAnotherName
	case j.foreignClass(c.Name):
		return ReasonPoolNameTaken, ForeignDeviceClass + p.consequence()
	case p.nodes == nil && slices.Contains(j.in.Listed, c.Name):
		// A pool in use keeps its name: the spec that lists it is refused.
		return ReasonPoolNameTaken, "The name " + c.Name + " is on the list of the protected or the acknowledged DeviceClasses of the OpenGPUaaS. " +
			"Take it off that list, or choose another name."
	case j.usedBefore(p) && p.nodes != nil:
		return ReasonPoolNameUsedBefore, "This name was used before. " + chooseAnotherName + p.consequence()
	case j.usedBefore(p):
		return ReasonPoolNameUsedBefore, "This name was used before. " + chooseAnotherName
	case c.Spec.AllNodes == (len(c.Spec.Nodes) > 0):
		// The kind refuses it already.
		return ReasonPoolNodesNotSaid, "Say which nodes: either allNodes: true, or nodes with at least one name." + p.consequence()
	case p.nodes == nil && !p.noted && j.namesFull():
		return ReasonPoolNamesExhausted, fmt.Sprintf("%d pool names were used on this cluster, and no more can be kept. No new pool can be made.", MaxUsedPoolNames)
	case p.nodes == nil && j.places(p) >= MaxPools:
		return ReasonPoolTooMany, fmt.Sprintf("There are already %d pools, the most there can be. Remove one first.", MaxPools)
	}
	if what, taken := j.takenByPool(p); taken {
		return ReasonPoolNodeTaken, what + p.consequence()
	}
	if j.in.BeingPublished != "" {
		return ReasonPoolCardsBeingPublished, j.in.BeingPublished + judgedLater
	}
	if what, taken := j.takenByHand(p); taken {
		return ReasonPoolCardsInHandMade, what + p.consequence()
	}
	publishers := j.in.drivers(p.model, nil)
	published := p.driver == "" && len(publishers) > 0 || slices.Contains(publishers, p.driver)
	switch {
	case !p.noted && len(publishers) > 1:
		return ReasonPoolModelFromTwoDrivers, "Two GPU drivers publish this card model. Remove one of them first."
	case !published && len(publishers) > 0:
		return ReasonPoolDriverChanged, fmt.Sprintf("The cards of this pool are now published by driver %s, not %s. The pool gives nothing new. "+
			"Bring %s back, or remove the pool and make a new one.", publishers[0], p.driver, p.driver)
	}
	if !p.noted {
		for _, c := range j.in.Published {
			if c.Model == p.model && c.NoSelector != "" {
				return ReasonPoolModelNotSelectable, "No DeviceClass can select these cards of driver " + c.Driver + " safely: " + c.NoSelector + "." + p.consequence()
			}
		}
	}
	if j.in.InstallUntrusted && !p.inForce() {
		return ReasonPoolInstallUntrusted, "The OpenGPUaaS may have been written while its write protection was missing, so a pool made by hand may be missing in it. " +
			"Check it, then change its spec.reviewed. Until then no pool gets a node."
	}
	if j.in.NoInstall && !p.inForce() {
		if p.nodes != nil {
			return ReasonPoolWaitingForInstall, "OpenGPUaaS is not installed, or is being removed. This change is applied when it is installed. What runs goes on."
		}
		return ReasonPoolWaitingForInstall, "OpenGPUaaS is not installed, or is being removed. The pool starts by itself when it is installed."
	}
	if p.unsure {
		return poolKeeps, ""
	}
	if published {
		return "", ""
	}
	message = fmt.Sprintf("No node publishes cards of the model %q", p.model)
	switch {
	case p.inForce():
		message += " now."
	case p.nodes != nil:
		message += " now. This change is applied when one does."
	default:
		message += ". The pool starts by itself when one does. If the model is misspelt, delete the pool and create it again."
	}
	return ReasonPoolModelNotPublished, message
}

// ForeignDeviceClass is the text for a name that a DeviceClass of somebody else
// has (ReasonPoolNameTaken).
const ForeignDeviceClass = "A DeviceClass with this name exists and was not made by OpenGPUaaS; a GPU driver or another product may own it. For a new pool choose another name; the name shown to users can stay the same. " +
	"Delete the DeviceClass only when you know that nothing uses it."

const judgedLater = " The pool is judged when that is done."

const chooseAnotherName = "Choose another name; the name shown to users can stay the same."

// consequence says what an objection means for the requests of the pool.
func (p *judgedPool) consequence() string {
	switch {
	case p.nodes == nil:
		return " This pool gives no GPU until this is solved."
	case p.inForce():
		return " New requests in this pool wait until this is corrected. What runs goes on."
	}
	return " This change is not applied, and new requests in this pool wait until the list is corrected. " +
		"What runs goes on, and a request already being placed can still get its GPU on the pool's present nodes."
}

// places counts the pools of both kinds but this one; one that is refused takes
// no place, one that has the operator's finalizer has its place before its first
// verdict, one being deleted keeps its own until it is released, and one whose
// class is gone keeps it as long as its DeviceClass is there.
func (j *poolJudge) places(but *judgedPool) int {
	n := len(j.in.HandMade)
	for _, p := range j.pools {
		if p != but && (p.nodes != nil || p.noted && controllerutil.ContainsFinalizer(p.class, PoolClassFinalizer)) {
			n++
		}
	}
	for name, uid := range j.in.DeviceClasses {
		if uid != "" && Noted(j.in.Used, name, uid) && !slices.ContainsFunc(j.pools, func(p *judgedPool) bool { return p.class.UID == uid }) {
			n++
		}
	}
	return n
}

// takenByPool tells whether another managed pool of the model has a node that
// the pool wants, and names the first one.
func (j *poolJudge) takenByPool(p *judgedPool) (what string, taken bool) {
	node, holder := "", ""
	for _, o := range j.pools {
		if o == p || o.nodes == nil {
			continue
		}
		// With two models noted, the nodes may be of either: nobody new gets
		// them, and a pool that has its nodes already keeps them.
		if o.model != p.class.Spec.Model && (p.inForce() || !slices.Contains(o.models, p.class.Spec.Model)) {
			continue
		}
		if n, ok := commonNode(p.wants, o.nodes); ok && (!taken || n < node) {
			node, holder, taken = n, o.class.Name, true
		}
	}
	if node == "" {
		return "Every node with this card model already belongs to pool " + holder + ".", taken
	}
	return "Node " + node + " already belongs to pool " + holder + ".", taken
}

// commonNode is the first node that two choices have in common; empty when
// both are every node. Every node is also one that does not exist yet.
func commonNode(a, b *v1alpha1.PoolClassNodes) (string, bool) {
	switch {
	case a.AllNodes && b.AllNodes:
		return "", true
	case a.AllNodes:
		return b.Nodes[0], true
	case b.AllNodes:
		return a.Nodes[0], true
	}
	i := slices.IndexFunc(a.Nodes, func(n string) bool { return hasNode(b, n) })
	if i < 0 {
		return "", false
	}
	return a.Nodes[i], true
}

// hasNode: the choice names the node. Its list is sorted.
func hasNode(c *v1alpha1.PoolClassNodes, node string) bool {
	_, found := slices.BinarySearch(c.Nodes, node)
	return found
}

// takenByHand tells whether a pool made by hand has a card that the pool
// wants, and names the first one. Its DeviceClass can select cards by
// anything, so only the published cards can tell, and again when one arrives.
func (j *poolJudge) takenByHand(p *judgedPool) (what string, taken bool) {
	node, pool := "", ""
	for _, c := range j.in.Published {
		if c.Model != p.model || (p.driver != "" && c.Driver != p.driver) || len(c.HandMadePools) == 0 || (!p.wants.AllNodes && !hasNode(p.wants, c.Node)) {
			continue
		}
		if by := slices.Min(c.HandMadePools); !taken || cmp.Or(cmp.Compare(c.Node, node), cmp.Compare(by, pool)) < 0 {
			node, pool, taken = c.Node, by, true
		}
	}
	where := "on node " + node
	if node == "" {
		where = "published for several nodes"
	}
	return "Cards of this model " + where + " already belong to pool " + pool + ", which was made by hand.", taken
}
