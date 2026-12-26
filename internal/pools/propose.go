package pools

import (
	"cmp"
	"context"
	"slices"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// proposedUID is the UID of a pool that is not made yet. Not empty: the names
// of the pools made by hand are noted without one, and would pass as its own.
const proposedUID types.UID = "proposed"

// ClusterState is what Propose judges, each part read whole from the API
// server. What could not be read is never left empty here: then nobody asks.
type ClusterState struct {
	// Classes are all GPUPoolClasses, read before Policy and Binding.
	Classes []v1alpha1.GPUPoolClass
	// Install is the OpenGPUaaS; nil: there is none.
	Install *v1alpha1.OpenGPUaaS
	// Policy guards the GPUPoolClasses, with its Binding; nil: missing.
	Policy, Binding *unstructured.Unstructured
	// DeviceClasses and Slices are all there are.
	DeviceClasses []resourcev1.DeviceClass
	Slices        []resourcev1.ResourceSlice
	// Options are for the cards of the answer. Propose sets the product
	// attribute, as the installation has it, and the nodes of the pool.
	Options inventory.Options
}

// PoolCandidate is a pool as an administrator wants it, before it is written.
type PoolCandidate struct {
	// UID is that of the pool to change, whose model stays; empty: a new pool.
	UID         types.UID
	Name, Model string
	Nodes       v1alpha1.PoolClassNodes
}

// PoolProposal is what the operator would say about the candidate.
type PoolProposal struct {
	Verdict PoolClassVerdict
	// Cards are the cards and sizes published on the nodes asked for, without
	// a look at what is in use: Free says nothing. nil: the candidate is not
	// Good, or the driver of its pool is not known.
	Cards *inventory.Pool
}

// Good tells whether nothing speaks against the candidate: the pool stays open,
// perhaps with a warning, or it is to be prepared.
func (p PoolProposal) Good() bool {
	return p.Verdict.Accepted || p.Verdict.Reason == ReasonPoolPreparing
}

// NoVerdictError: it cannot be told what the operator would say. Why is a
// sentence for the administrator.
type NoVerdictError struct{ Why string }

func (e *NoVerdictError) Error() string { return e.Why }

// Propose gives the operator's verdict on a pool that is not written yet: the
// same functions fill the same PoolClassInput, the candidate among the classes,
// for the same judge. Every error is a *NoVerdictError.
//
// Some things only the operator knows, and they may still stop the pool: older
// claims, what the DeviceClass and its protection wait for, and what somebody
// writes in between.
func Propose(ctx context.Context, s ClusterState, c PoolCandidate) (PoolProposal, error) {
	exists := c.UID == "" && slices.ContainsFunc(s.Classes, func(o v1alpha1.GPUPoolClass) bool { return o.Name == c.Name })
	classes, class := s.with(c)
	if class == nil {
		return PoolProposal{}, &NoVerdictError{Why: "The pool is not there any more."}
	}
	in, err := s.input(ctx, classes)
	if err != nil {
		return PoolProposal{}, &NoVerdictError{Why: "The cards of the cluster cannot be judged: " + err.Error()}
	}
	if in.BeingPublished != "" {
		return PoolProposal{}, &NoVerdictError{Why: in.BeingPublished + judgedLater}
	}
	if exists {
		// The API server would refuse it, so the operator has no words for it.
		return PoolProposal{Verdict: PoolClassVerdict{Name: c.Name, Reason: ReasonPoolNameTaken, Message: "A pool with this technical name exists already. " + chooseAnotherName}}, nil
	}

	// Twice, as the operator does: what speaks against the pool but for its
	// DeviceClass, then with that one.
	judgement := JudgePoolClasses(in)
	verdict := verdictOn(judgement, c.Name)
	if !verdict.Accepted {
		return PoolProposal{Verdict: verdict}, nil
	}
	in = in.AddUsed(judgement.Note)
	pool := NotedPool(in.Used, class.Name, class.UID)
	pool.Attribute = ProductAttribute(s.Install)
	in.Readiness = map[types.UID]PoolReadiness{class.UID: s.readiness(in, class, pool)}
	out := PoolProposal{Verdict: verdictOn(JudgePoolClasses(in), c.Name)}
	if !out.Good() {
		return out, nil
	}
	if pool.Driver == "" || pool.Model == "" {
		return out, nil // not noted; the operator says so before it makes the DeviceClass
	}
	want, err := pool.DeviceClass()
	if err != nil {
		return PoolProposal{}, &NoVerdictError{Why: "The cards of the pool cannot be counted: " + err.Error()}
	}
	opts := s.Options
	opts.ProductAttribute, opts.Nodes = pool.Attribute, nil
	if !c.Nodes.AllNodes {
		opts.Nodes = map[string]bool{}
		for _, n := range c.Nodes.Nodes {
			opts.Nodes[n] = true
		}
	}
	if out.Cards, err = inventory.Build(ctx, want, pool.Driver, s.Slices, nil, opts); err != nil {
		return PoolProposal{}, &NoVerdictError{Why: "The cards of the pool cannot be counted: " + err.Error()}
	}
	return out, nil
}

// with is a copy of the classes with the candidate among them, in the order of
// their names, as the API server lists them; nil: the pool to change is gone.
func (s ClusterState) with(c PoolCandidate) ([]v1alpha1.GPUPoolClass, *v1alpha1.GPUPoolClass) {
	classes := slices.Clone(s.Classes)
	i := slices.IndexFunc(classes, func(o v1alpha1.GPUPoolClass) bool { return o.UID == c.UID && o.Name == c.Name })
	if c.UID == "" {
		// The youngest, so that no pool that waits already comes after it.
		created := metav1.Unix(0, 0)
		for _, o := range classes {
			if created.Before(&o.CreationTimestamp) {
				created = o.CreationTimestamp
			}
		}
		n := NewPoolClass(c.Name, c.Model, c.Nodes)
		n.UID, n.Generation, n.CreationTimestamp = proposedUID, 1, metav1.NewTime(created.Add(time.Second))
		classes = append(classes, *n)
		slices.SortFunc(classes, func(a, b v1alpha1.GPUPoolClass) int { return cmp.Compare(a.Name, b.Name) })
		i = slices.IndexFunc(classes, func(o v1alpha1.GPUPoolClass) bool { return o.UID == proposedUID })
	} else if i >= 0 && !SameNodes(v1alpha1.PoolClassNodes{AllNodes: classes[i].Spec.AllNodes, Nodes: classes[i].Spec.Nodes}, c.Nodes) {
		// The write raises the generation: what was untrusted is reviewed by it.
		// The same nodes are no write, and are judged as they stand.
		o := classes[i].DeepCopy()
		o.Spec.AllNodes, o.Spec.Nodes = c.Nodes.AllNodes, c.Nodes.Nodes
		o.Generation++
		classes[i] = *o
	}
	if i < 0 {
		return nil, nil
	}
	return classes, &classes[i]
}

// input fills what the judge gets, by the operator's own functions and in its
// order.
func (s ClusterState) input(ctx context.Context, classes []v1alpha1.GPUPoolClass) (PoolClassInput, error) {
	in := PoolClassInput{Classes: classes, NoInstall: NotInstalled(s.Install), HandMade: HandMadeNames(s.Install), Listed: ListedClasses(s.Install)}
	// The operator reads the record of its own protection of the object, which
	// the portal may not; it reports the outcome in the status.
	in.InstallUntrusted = s.Install != nil && s.Install.Status.UntrustedGeneration >= s.Install.Generation
	byHand := in.SetDeviceClasses(s.DeviceClasses)
	if err := in.SetCards(ctx, byHand, s.Slices, ProductAttribute(s.Install)); err != nil {
		return in, err
	}
	in.SetGuard(s.Policy, s.Binding)
	in.Released = map[types.UID]bool{}
	for i := range classes {
		c := &classes[i]
		if !c.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(c, PoolClassFinalizer) && in.DeviceClasses[c.Name] != c.UID {
			in.Released[c.UID] = true
		}
	}
	return in, nil
}

// readiness is what can be told of the DeviceClass of the pool: a way around it,
// but for older claims, and whether an open pool has the right one.
func (s ClusterState) readiness(in PoolClassInput, class *v1alpha1.GPUPoolClass, pool ManagedPool) PoolReadiness {
	var ready PoolReadiness
	if PoolOpen(class) {
		want, err := pool.DeviceClass()
		i := slices.IndexFunc(s.DeviceClasses, func(dc resourcev1.DeviceClass) bool { return dc.Name == class.Name })
		ready.Ready = err == nil && i >= 0 && DeviceClassDifference(&s.DeviceClasses[i], want) == ""
	}
	around := BypassInput{Driver: pool.Driver, Classes: s.DeviceClasses, Pools: slices.Concat(in.HandMade, ManagedNames(in.Used))}
	around.SetInstall(s.Install)
	if text := PoolBypass(around); text != "" {
		ready.Reason, ready.Message = ReasonUnprotectedDeviceClasses, text
	}
	return ready
}

func verdictOn(j PoolClassJudgement, name string) PoolClassVerdict {
	i := slices.IndexFunc(j.Verdicts, func(v PoolClassVerdict) bool { return v.Name == name })
	if i < 0 {
		return PoolClassVerdict{Name: name, Unknown: true, Message: "The pool cannot be judged now."} // the judge leaves out only pools in doubt
	}
	return j.Verdicts[i]
}
