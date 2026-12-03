package inventory

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
)

// The default names of the version attributes, those of the NVIDIA DRA
// driver, which publishes both as version attributes (semantic versions,
// such as 580.65.6 and 13.0.0).
const (
	DefaultDriverVersionAttribute = "driverVersion"
	DefaultCUDAVersionAttribute   = "cudaDriverVersion"
)

const (
	// maxVersionLength bounds one version value; a longer one is cut.
	maxVersionLength = 32
	// maxListedVersions bounds the values a mixed pool lists.
	maxListedVersions = 4
	// MaxVersionsLength bounds Pool.DriverVersion and Pool.CUDAVersion:
	// "mixed: ", four values of maxVersionLength, three separators and
	// " and N more" stay below it (GPUPool status MaxLength).
	MaxVersionsLength = 200
	// notPublished stands, in a mixed list, for devices without the attribute.
	notPublished = "not published"
)

func (o Options) driverVersionAttribute() string {
	return cmp.Or(o.DriverVersionAttribute, DefaultDriverVersionAttribute)
}

func (o Options) cudaVersionAttribute() string {
	return cmp.Or(o.CUDAVersionAttribute, DefaultCUDAVersionAttribute)
}

// versionSet gathers the values of one version attribute over the pool's
// devices. Informational only (Rule 2): versions never decide fit.
type versionSet map[string]bool

// add records the device's value of the attribute, notPublished when it has
// none. A version, string or integer attribute counts, cut to
// maxVersionLength.
func (s versionSet) add(attrs map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, driver, name string) {
	a, ok := lookup(attrs, driver, name)
	v := ""
	switch {
	case !ok:
	case a.VersionValue != nil:
		v = *a.VersionValue
	default:
		v, _, _ = typedAttribute(attrs, driver, name)
	}
	if v == "" {
		s[notPublished] = true
		return
	}
	if r := []rune(v); len(r) > maxVersionLength {
		v = string(r[:maxVersionLength])
	}
	s[v] = true
}

// String is the one value every device agrees on; "mixed: a / b" listing the
// values, devices without the attribute as "not published", when they
// differ; empty when no device publishes the attribute.
func (s versionSet) String() string {
	if len(s) == 0 || (len(s) == 1 && s[notPublished]) {
		return ""
	}
	values := slices.Sorted(maps.Keys(s))
	if s[notPublished] {
		values = append(slices.DeleteFunc(values, func(v string) bool { return v == notPublished }), notPublished)
	}
	if len(values) == 1 {
		return values[0]
	}
	text := "mixed: " + strings.Join(values[:min(len(values), maxListedVersions)], " / ")
	if more := len(values) - maxListedVersions; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}
