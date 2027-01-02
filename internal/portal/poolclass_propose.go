package portal

import (
	"context"
	"errors"
	"fmt"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/inventory"
	"github.com/fwissem/opengpuaas/internal/poolguard"
	"github.com/fwissem/opengpuaas/internal/pools"
)

// errNotComplete: a success that is not the whole answer of the API server. An
// empty value in its place would be taken for the truth.
var errNotComplete = errors.New("the answer is not complete")

// PoolClassLister lists the GPUPoolClasses with token, the administrator's own
// access token: the portal's account may not.
type PoolClassLister interface {
	List(ctx context.Context, token string) ([]v1alpha1.GPUPoolClass, error)
}

// UserPoolClassLister lists as UserPoolClassClient writes.
func UserPoolClassLister(base *rest.Config) PoolClassLister { return userPoolClasses{base: base} }

func (c userPoolClasses) List(ctx context.Context, token string) ([]v1alpha1.GPUPoolClass, error) {
	var classes []v1alpha1.GPUPoolClass
	err := c.do(ctx, token, func(ctx context.Context, res dynamic.ResourceInterface) error {
		got, err := res.List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		if got.GroupVersionKind() != v1alpha1.GroupVersion.WithKind("GPUPoolClassList") {
			return errNotComplete
		}
		if err := wholeList(got); err != nil {
			return err
		}
		for i := range got.Items {
			var pc v1alpha1.GPUPoolClass
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(got.Items[i].Object, &pc); err != nil || pc.Name == "" || pc.UID == "" {
				return errNotComplete
			}
			classes = append(classes, pc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return classes, nil
}

// wholeList: the API server gives every list a resourceVersion, and a list it
// cut a continue token.
func wholeList(list metav1.ListInterface) error {
	if list.GetResourceVersion() == "" || list.GetContinue() != "" {
		return errNotComplete
	}
	return nil
}

// wholeReader gives no list that is not whole, whoever makes it.
type wholeReader struct{ client.Reader }

func (r wholeReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := r.Reader.List(ctx, list, opts...); err != nil {
		return err
	}
	return wholeList(list)
}

// PoolProposer tells an administrator, before a write, what the operator would
// say about a pool (pools.Propose). It reads the cluster for each question.
type PoolProposer struct {
	classes PoolClassLister
	install InstallObjectClient
	own     client.Reader
	opts    inventory.Options
}

// NewPoolProposer returns a proposer. The pools and the OpenGPUaaS are read
// with the administrator's token, the rest through own, as the portal's
// account, which must not be a cache. opts names the attributes of the cards.
func NewPoolProposer(classes PoolClassLister, install InstallObjectClient, own client.Reader, opts inventory.Options) *PoolProposer {
	return &PoolProposer{classes: classes, install: install, own: wholeReader{own}, opts: opts}
}

// Propose judges c. Every error holds a *pools.NoVerdictError, whose Why is for
// the page; the error itself also has the cause, for the log.
func (p *PoolProposer) Propose(ctx context.Context, token string, c pools.PoolCandidate) (pools.PoolProposal, error) {
	ctx, cancel := context.WithTimeout(ctx, poolWriteTimeout)
	defer cancel()
	s, err := p.cluster(ctx, token)
	if err != nil {
		return pools.PoolProposal{}, err
	}
	return pools.Propose(ctx, s, c)
}

// cluster reads everything, or fails. The protection is read after the pools:
// gone or changed meanwhile, it tells that they may have been written without it.
func (p *PoolProposer) cluster(ctx context.Context, token string) (s pools.ClusterState, err error) {
	if s.Classes, err = p.classes.List(ctx, token); err != nil {
		return s, unread("The list of the pools", err)
	}
	if s.Install, err = p.installObject(ctx, token); err != nil {
		return s, unread("The OpenGPUaaS", err)
	}
	var deviceClasses resourcev1.DeviceClassList
	if err := p.own.List(ctx, &deviceClasses); err != nil {
		return s, unread("The DeviceClasses", err)
	}
	var published resourcev1.ResourceSliceList
	if err := p.own.List(ctx, &published); err != nil {
		return s, unread("The cards", err)
	}
	s.DeviceClasses, s.Slices, s.Options = deviceClasses.Items, published.Items, p.opts
	if s.Options.UnmanagedNodes, _, err = inventory.ReadUnmanagedNodes(ctx, p.own); err != nil {
		return s, unread("The nodes outside OpenGPUaaS", err)
	}
	if s.Policy, err = poolGuard(ctx, p.own, "ValidatingAdmissionPolicy", "validatingadmissionpolicies"); err != nil {
		return s, unread("The protection of the pools", err)
	}
	if s.Binding, err = poolGuard(ctx, p.own, "ValidatingAdmissionPolicyBinding", "validatingadmissionpolicybindings"); err != nil {
		return s, unread("The protection of the pools", err)
	}
	return s, nil
}

// installObject is the OpenGPUaaS; nil: there is none.
func (p *PoolProposer) installObject(ctx context.Context, token string) (*v1alpha1.OpenGPUaaS, error) {
	got, err := p.install.Get(ctx, token)
	switch {
	case notThere(err, installObjectResource.GroupResource(), v1alpha1.OpenGPUaaSName):
		return nil, nil
	case err != nil:
		return nil, err
	case got == nil || got.GroupVersionKind() != v1alpha1.GroupVersion.WithKind("OpenGPUaaS") || got.GetName() != v1alpha1.OpenGPUaaSName || got.GetUID() == "":
		return nil, errNotComplete
	}
	var cr v1alpha1.OpenGPUaaS
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(got.Object, &cr); err != nil {
		return nil, fmt.Errorf("%w: %w", errNotComplete, err)
	}
	return &cr, nil
}

// poolGuard is the policy that protects the pools, or its binding; nil: missing.
func poolGuard(ctx context.Context, own client.Reader, kind, resource string) (*unstructured.Unstructured, error) {
	gvk := admissionregistrationv1.SchemeGroupVersion.WithKind(kind)
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	err := own.Get(ctx, client.ObjectKey{Name: poolguard.Policy}, u)
	switch {
	case notThere(err, schema.GroupResource{Group: gvk.Group, Resource: resource}, poolguard.Policy):
		return nil, nil
	case err != nil:
		return nil, err
	case u.GroupVersionKind() != gvk || u.GetName() != poolguard.Policy || u.GetUID() == "":
		return nil, errNotComplete
	}
	return u, nil
}

// unread is the end without a verdict because what could not be read. The page
// gets the API server's reason, never its sentence, which names an account, nor
// an address. The cause is text only (readFailure).
func unread(what string, err error) error {
	why := "no answer"
	if reason := apierrors.ReasonForError(err); reason != metav1.StatusReasonUnknown {
		why = string(reason)
	} else if errors.Is(err, errNotComplete) {
		why = errNotComplete.Error()
	}
	return fmt.Errorf("%w (%s)", &pools.NoVerdictError{Why: what + " cannot be read (" + why + "). Nothing was changed. Try again."}, readFailure(err))
}
