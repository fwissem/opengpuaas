package inventory

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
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
	// " and N more, some not published" stay below it (GPUPool status
	// MaxLength).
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
	if !ok {
		s[notPublished] = true
		return
	}
	v := ""
	switch {
	case a.VersionValue != nil:
		v = *a.VersionValue
	case a.StringValue != nil:
		v = *a.StringValue
	case a.IntValue != nil:
		v = strconv.FormatInt(*a.IntValue, 10)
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
// values when they differ, with "not published" last for devices without the
// attribute (", some not published" once the list is full, so it is never
// folded into the count); empty when no device publishes the attribute.
func (s versionSet) String() string {
	missing := s[notPublished]
	values := slices.Sorted(maps.Keys(s))
	values = slices.DeleteFunc(values, func(v string) bool { return v == notPublished })
	switch {
	case len(values) == 0:
		return ""
	case len(values) == 1 && !missing:
		return values[0]
	}
	text := "mixed: " + strings.Join(values[:min(len(values), maxListedVersions)], " / ")
	if more := len(values) - maxListedVersions; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	if missing && len(values) < maxListedVersions {
		return text + " / " + notPublished
	}
	if missing {
		return text + ", some " + notPublished
	}
	return text
}
