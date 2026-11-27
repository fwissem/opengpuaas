package controller

import (
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Finalizer holds a deleted assignment until its claim is released.
	Finalizer = "gaas.dra-gpu-portal.io/release"

	// LabelPartOf marks every object the controller creates.
	LabelPartOf = "app.kubernetes.io/part-of"
	// PartOfValue is the value of LabelPartOf.
	PartOfValue = "dra-gpu-portal"
	// LabelAssignment names the assignment an object belongs to.
	LabelAssignment = "gaas.dra-gpu-portal.io/assignment"
	// LabelRole tells what an object is for.
	LabelRole = "gaas.dra-gpu-portal.io/role"
	// RoleAllocation is the LabelRole value of allocation pods.
	RoleAllocation = "allocation"

	// RequestName is the name of the single device request of a claim.
	RequestName = "gpu"

	// ReservationAPIGroup and ReservationResource identify a GPUAssignment in
	// a claim's status.reservedFor.
	ReservationAPIGroup = "gaas.dra-gpu-portal.io"
	ReservationResource = "gpuassignments"

	// ControllerName names the controller, its logger and its event source.
	ControllerName = "gpuassignment-controller"

	defaultUnschedulableAfter = 2 * time.Minute
)

// Config is the controller's configuration, set from the command line.
type Config struct {
	// DeviceClass is used when an assignment names none.
	DeviceClass string
	// AllocationPodImage is the image of the allocation pod.
	AllocationPodImage string
	// OptInLabel is the namespace label that must be "true".
	OptInLabel string
	// MaxDuration is the longest duration an assignment may request.
	MaxDuration time.Duration
	// UnschedulableAfter is how long an allocation pod may stay unschedulable
	// before the assignment reports it. Zero means two minutes.
	UnschedulableAfter time.Duration
}

// Validate checks the configuration and fills in defaults.
func (c *Config) Validate() error {
	var errs []error
	if c.DeviceClass == "" {
		errs = append(errs, errors.New("device class must be set"))
	}
	if c.AllocationPodImage == "" {
		errs = append(errs, errors.New("allocation pod image must be set"))
	}
	if c.OptInLabel == "" {
		errs = append(errs, errors.New("opt-in label must be set"))
	}
	if c.MaxDuration <= 0 {
		errs = append(errs, fmt.Errorf("max duration must be positive, got %s", c.MaxDuration))
	}
	if c.UnschedulableAfter < 0 {
		errs = append(errs, fmt.Errorf("unschedulable delay must not be negative, got %s", c.UnschedulableAfter))
	}
	if c.UnschedulableAfter == 0 {
		c.UnschedulableAfter = defaultUnschedulableAfter
	}
	return errors.Join(errs...)
}

// CacheOptions limits the manager's caches to the objects the controller
// creates: allocation pods and claims labelled as part of the portal. The
// controller falls back to an uncached read where an object it owns may have
// lost its label.
func CacheOptions() cache.Options {
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}:               {Label: labels.SelectorFromSet(labels.Set{LabelRole: RoleAllocation})},
			&resourcev1.ResourceClaim{}: {Label: labels.SelectorFromSet(labels.Set{LabelPartOf: PartOfValue})},
			&corev1.ResourceQuota{}:     {Transform: stripQuota()},
		},
	}
}

// stripQuota drops what the controller never reads from the cached quotas.
func stripQuota() toolscache.TransformFunc {
	strip := cache.TransformStripManagedFields()
	return func(obj any) (any, error) {
		if o, ok := obj.(metav1.Object); ok {
			o.SetAnnotations(nil)
		}
		return strip(obj)
	}
}
