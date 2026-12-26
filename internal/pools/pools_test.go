package pools

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// class returns a DeviceClass with one CEL selector per expression.
func class(name string, exprs ...string) resourcev1.DeviceClass {
	dc := resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, e := range exprs {
		dc.Spec.Selectors = append(dc.Spec.Selectors, resourcev1.DeviceSelector{CEL: &resourcev1.CELDeviceSelector{Expression: e}})
	}
	return dc
}

// withNilSelector returns c with a selector without CEL in front.
func withNilSelector(c resourcev1.DeviceClass) resourcev1.DeviceClass {
	c.Spec.Selectors = append([]resourcev1.DeviceSelector{{}}, c.Spec.Selectors...)
	return c
}

// driverNameCases are DeviceClasses and the driver DriverName reads.
func driverNameCases() []struct {
	name  string
	class resourcev1.DeviceClass
	want  string
} {
	return []struct {
		name  string
		class resourcev1.DeviceClass
		want  string
	}{
		{"double quotes", class("gpu.example.com", `device.driver == "gpu.nvidia.com"`), "gpu.nvidia.com"},
		{"single quotes", class("gpu.example.com", `device.driver == 'sim.example.com'`), "sim.example.com"},
		{"no spaces", class("c", `device.driver=="d.example.com"`), "d.example.com"},
		{"inside a conjunction", class("c", `device.attributes["x"].a == 1 && device.driver == "d.example.com"`), "d.example.com"},
		{"second selector", class("c", `device.attributes["x"].a == 1`, `device.driver == "d.example.com"`), "d.example.com"},
		{"the pin before a loose comparison", class("c", `!(device.driver == "x") && device.driver == "y"`), "y"},
		{"loose comparison without a pin", class("c", `(device.driver == "d.example.com")`), "d.example.com"},
		{"no selector", class("gpu.example.com"), "gpu.example.com"},
		{"selector without driver", class("gpu.example.com", `device.attributes["x"].a == 1`), "gpu.example.com"},
		{"not equals is ignored", class("gpu.example.com", `device.driver != "other"`), "gpu.example.com"},
		{"other field ending in driver", class("gpu.example.com", `my.device.driver == "other"`), "gpu.example.com"},
		{"nil cel", withNilSelector(class("n")), "n"},
	}
}

func TestDriverName(t *testing.T) {
	for _, tt := range driverNameCases() {
		t.Run(tt.name, func(t *testing.T) {
			if got := DriverName(&tt.class); got != tt.want {
				t.Errorf("DriverName = %q, want %q", got, tt.want)
			}
		})
	}
}

// pinCases are DeviceClasses and the drivers they are pinned to.
func pinCases() []struct {
	name  string
	class resourcev1.DeviceClass
	want  []string
} {
	return []struct {
		name  string
		class resourcev1.DeviceClass
		want  []string
	}{
		{"double quotes", class("c", `device.driver == "a.example.com"`), []string{"a.example.com"}},
		{"single quotes", class("c", `device.driver == 'a.example.com'`), []string{"a.example.com"}},
		{"reversed operands", class("c", `"a" == device.driver && device.attributes["a"].model == "X"`), []string{"a"}},
		{"every pin of one selector", class("c", `device.driver == "a" && device.driver == "b"`), []string{"a", "b"}},
		{"every selector", class("c", `device.driver == "a"`, `device.attributes["x"].y == 1`, `"b" == device.driver`), []string{"a", "b"}},
		{"each once", class("c", `device.driver == "a"`, `device.driver == 'a'`), []string{"a"}},
		{"nil cel among others", withNilSelector(class("c", `device.driver == "d.example.com"`)), []string{"d.example.com"}},
		{"no selector", class("gpu.example.com"), nil},
		{"attributes only", class("gpu.example.com", `device.attributes["gpu.example.com"].model == "X"`), nil},
		{"not equals", class("c", `device.driver != "a"`), nil},
		{"or", class("c", `device.driver == "a" || device.driver.startsWith("b")`), nil},
		{"in", class("c", `device.driver in ["a", "b"]`), nil},
		{"startsWith", class("c", `device.driver.startsWith("a")`), nil},
		{"parenthesized", class("c", `(device.driver == "a")`), nil},
		{"other field ending in driver", class("c", `my.device.driver == "a"`), nil},
		{"concatenated literal", class("c", `device.driver == "a" + "b"`), nil},
	}
}

func TestPins(t *testing.T) {
	for _, tt := range pinCases() {
		t.Run(tt.name, func(t *testing.T) {
			if got := Pins(&tt.class); !slices.Equal(got, tt.want) {
				t.Errorf("Pins = %q, want %q", got, tt.want)
			}
		})
	}
}

// poolDriverClasses and poolDriverPools are the case of TestPoolDrivers.
var poolDriverPools = []string{"p1", "p2", "p3", "p4", "missing"}

func poolDriverClasses() []resourcev1.DeviceClass {
	return []resourcev1.DeviceClass{
		class("p1", `device.driver == "b.example.com" && device.attributes["b.example.com"].model == "X"`),
		class("p2", `device.attributes["x"].y == 1`, `device.driver == 'a.example.com' && device.driver == "c.example.com"`),
		class("p3", `device.attributes["a.example.com"].model == "Y"`),
		class("p4", `device.driver == "d.example.com" || device.driver.startsWith("e")`),
		class("other", `device.driver == "z.example.com"`),
	}
}

func TestPoolDrivers(t *testing.T) {
	drivers, unknown := PoolDrivers(poolDriverClasses(), poolDriverPools)
	if !slices.Equal(drivers, []string{"a.example.com", "b.example.com", "c.example.com"}) {
		t.Errorf("drivers = %q", drivers)
	}
	if !slices.Equal(unknown, []string{"p3", "p4"}) {
		t.Errorf("unknown = %q, want the pool classes without an anchored driver pin", unknown)
	}
	if d, u := PoolDrivers(nil, []string{"p1"}); d != nil || u != nil {
		t.Errorf("no classes: %q %q, want none", d, u)
	}
}

// anchoredCases are CEL expressions and the drivers they are pinned to.
var anchoredCases = []struct {
	expr string
	want []string
}{
	{`device.driver == "a"`, []string{"a"}},
	{`device.driver=='a'`, []string{"a"}},
	{`"a" == device.driver`, []string{"a"}},
	{`'a'==device.driver`, []string{"a"}},
	{`device.driver == "a" && device.attributes["a"].x == 1`, []string{"a"}},
	{`device.attributes["a"].x == 1 && "a" == device.driver`, []string{"a"}},
	{"device.driver == \"a\"\n  && device.attributes[\"a\"].x == 1\n", []string{"a"}},
	{`device.driver == "a" && device.attributes["a"].s == "x||y?"`, []string{"a"}},
	{`device.driver == "a" && device.attributes["a"].s == 'it("s")'`, []string{"a"}},
	{`device.driver == "a" && device.driver == "b"`, []string{"a", "b"}},
	{`device.driver == "a&&b"`, []string{"a&&b"}},
	{`true`, nil},
	{``, nil},
	{`device.driver != "a"`, nil},
	{`device.driver.startsWith("a")`, nil},
	{`device.driver.matches("^a$")`, nil},
	{`device.attributes["a"].model == "X"`, nil},
	{`device.driver == "a" || true`, nil},
	{`device.driver == "a" && (device.attributes["a"].productName == "A100" || device.attributes["a"].productName == "H100")`, []string{"a"}},
	{`device.driver == "a" && (device.attributes["a"].big ? true : false)`, []string{"a"}},
	{`device.driver == "a" && device.attributes[?"a"].x.orValue(1) == 1`, []string{"a"}},
	{`true || device.driver == "a" && device.attributes["a"].x == 1`, nil},
	{`device.driver == "a" && true ? true : false`, nil},
	{`(device.driver == "a" || true) && true`, nil},
	{`device.driver == "a" && (true // x
)`, nil},
	{`true || device.driver == "a"`, nil},
	{`!(device.driver == "a")`, nil},
	{`!(true && device.driver == "a" && true)`, nil},
	{`(device.driver == "a")`, nil},
	{`device.driver == "a" ? true : true`, nil},
	{`device.driver == "a" == false`, nil},
	{`device.driver == "a" + "b"`, nil},
	{`my.device.driver == "a"`, nil},
	{`device.driver != "b" // && device.driver == "a"`, nil},
	{`device.driver == "a\"" && true`, nil},
	{`device.driver == """a"""`, nil},
	{`device.driver == "a" && (true`, nil},
	{`device.driver == "a" && true)`, nil},
	{`device.driver == "a`, nil},
}

func TestAnchoredPins(t *testing.T) {
	for _, tt := range anchoredCases {
		t.Run(tt.expr, func(t *testing.T) {
			if got := AnchoredPins(tt.expr); !slices.Equal(got, tt.want) {
				t.Errorf("AnchoredPins(%q) = %q, want %q", tt.expr, got, tt.want)
			}
		})
	}
}

// fixture is a cluster's DeviceClasses with the pools and the acknowledged
// classes; TestBypassing and TestPreflightParity both read them.
type fixture struct {
	name                string
	classes             []resourcev1.DeviceClass
	pools, acknowledged []string
	protected           []string
}

func fixtures() []fixture {
	mixed := []resourcev1.DeviceClass{
		class("gpu-a.example.com", `device.driver == "gpu-a.example.com"`),
		class("gpu-b.example.com", `device.attributes["drv-b.example.com"].model == "B"`, `device.driver == "drv-b.example.com"`),
		class("raw-a", `device.driver == 'gpu-a.example.com'`),
		class("reversed-b", `"drv-b.example.com" == device.driver && device.attributes["drv-b.example.com"].model == "B"`),
		class("everything"),
		class("true", `true`),
		class("not-equal", `device.driver != "nic.example.com"`),
		class("starts-with", `device.driver.startsWith("nic")`),
		class("matches", `device.driver.matches("^nic[.]example[.]com$")`),
		class("by-attribute", `device.attributes["drv-b.example.com"].model == "X"`),
		class("by-qualified-name", `device.attributes["drv-b.example.com/model"] == "X"`),
		class("or", `device.driver == "nic.example.com" || device.driver == "gpu-a.example.com"`),
		class("negated", `!(device.driver == "nic.example.com")`),
		class("several-safe", `device.attributes["x"].a == 1`, `device.driver == "nic.example.com"`),
		class("several-bypass", `true`, `device.driver == "gpu-a.example.com"`),
		withNilSelector(class("nil-and-pin", `device.driver == "nic.example.com"`)),
		withNilSelector(class("nil-only")),
		class("other-driver", `device.driver == "nic.example.com"`),
		class("other-reversed", `'nic.example.com' == device.driver && device.attributes["nic.example.com"].x == 1`),
		class("prefix-only", `device.driver == "gpu-a.example.com.evil"`),
		class("multi-line", "device.driver == \"nic.example.com\"\n  && device.attributes[\"nic.example.com\"].x == 1\n"),
	}
	nvidia := []resourcev1.DeviceClass{
		class("a100-80gb", `device.driver == "gpu.nvidia.com" && device.attributes["gpu.nvidia.com"].productName == "A100-80GB"`),
		class("compute-domain.example.com", `device.driver == "compute-domain.example.com"`),
		class("gpu.nvidia.com", `device.driver == 'gpu.nvidia.com' && device.attributes['gpu.nvidia.com'].type == 'gpu'`),
		class("mig.nvidia.com", `device.driver == 'gpu.nvidia.com' && device.attributes['gpu.nvidia.com'].type == 'mig'`),
	}
	unpinnedPool := []resourcev1.DeviceClass{
		class("gpu-a.example.com"),
		class("gpu-b.example.com", `device.driver == "gpu-b.example.com"`),
		class("raw-b", `device.driver == "gpu-b.example.com"`),
	}
	// One class per anchoredCases expression, next to a pool of driver a.
	anchored := []resourcev1.DeviceClass{class("pool", `device.driver == "a"`)}
	for i, c := range anchoredCases {
		anchored = append(anchored, class(fmt.Sprintf("case-%02d", i), c.expr))
	}
	// The same expressions as pool classes, next to classes pinned to a
	// and to b, and the pin cases as pools.
	var anchoredPools, pinPools []resourcev1.DeviceClass
	var anchoredNames, pinNames []string
	for i, c := range anchoredCases {
		n := fmt.Sprintf("pool-%02d", i)
		anchoredPools = append(anchoredPools, class(n, c.expr))
		anchoredNames = append(anchoredNames, n)
	}
	for i, c := range pinCases() {
		c.class.Name = fmt.Sprintf("pin-%02d", i)
		pinPools = append(pinPools, c.class)
		pinNames = append(pinNames, c.class.Name)
	}
	pinnedAB := []resourcev1.DeviceClass{class("to-a", `device.driver == "a"`), class("to-b", `device.driver == "b"`)}
	// Bytewise order differs from most locales' order.
	order := []resourcev1.DeviceClass{
		class("lower", `device.driver == "a.example.com"`),
		class("upper", `device.driver == "B.example.com"`),
		class("under", `device.driver == "_x.example.com"`),
		class("raw", `device.driver == "B.example.com" && true`),
	}
	// Every DriverName case as a pool class.
	var namePools []resourcev1.DeviceClass
	var nameNames []string
	for i, c := range driverNameCases() {
		c.class.Name = fmt.Sprintf("name-%02d", i)
		namePools = append(namePools, c.class)
		nameNames = append(nameNames, c.class.Name)
	}
	return []fixture{
		{name: "driver name cases as pools", classes: append(namePools, pinnedAB...), pools: nameNames},
		{name: "pool drivers case", classes: poolDriverClasses(), pools: poolDriverPools},
		{name: "outside case", classes: outsideClasses(), pools: []string{"p", "missing"}, acknowledged: []string{"x", "y"}},
		{name: "anchored cases", classes: anchored, pools: []string{"pool"}},
		{name: "anchored cases as pools", classes: append(anchoredPools, pinnedAB...), pools: anchoredNames},
		{name: "pin cases as pools", classes: append(pinPools, pinnedAB...), pools: pinNames},
		{name: "bytewise order", classes: order, pools: []string{"lower", "upper", "under"}},
		{name: "mixed", classes: mixed, pools: []string{"gpu-a.example.com", "gpu-b.example.com"}},
		{name: "mixed acknowledged", classes: mixed, pools: []string{"gpu-a.example.com", "gpu-b.example.com"}, acknowledged: []string{"true", "raw-a", "absent"}},
		{name: "mixed without pools", classes: mixed},
		{name: "nvidia defaults", classes: nvidia, pools: []string{"a100-80gb"}},
		{name: "nvidia defaults as pools", classes: nvidia, pools: []string{"a100-80gb", "gpu.nvidia.com", "mig.nvidia.com"}},
		// One pool of two products: the || is inside brackets, the pin holds.
		{name: "nvidia pool of two products", classes: append([]resourcev1.DeviceClass{
			class("a100-or-h100", `device.driver == "gpu.nvidia.com" && (device.attributes["gpu.nvidia.com"].productName == "A100" || device.attributes["gpu.nvidia.com"].productName == "H100")`),
		}, nvidia[1:]...), pools: []string{"a100-or-h100"}},
		{name: "nvidia pool without class", classes: nvidia, pools: []string{"missing.example.com"}},
		{name: "unpinned pool", classes: unpinnedPool, pools: []string{"gpu-a.example.com", "gpu-b.example.com"}},
		{name: "no classes", pools: []string{"gpu-a.example.com"}},
		// Protected classes (decision 48): not pools, covered by the write
		// protection, so they bypass nothing and add no pool driver.
		{name: "nvidia defaults protected", classes: nvidia, pools: []string{"a100-80gb"}, protected: []string{"gpu.nvidia.com", "mig.nvidia.com", "vfio.gpu.nvidia.com"}},
		{name: "nvidia defaults one protected", classes: nvidia, pools: []string{"a100-80gb"}, protected: []string{"gpu.nvidia.com"}},
		{name: "mixed protected", classes: mixed, pools: []string{"gpu-a.example.com", "gpu-b.example.com"}, protected: []string{"raw-a", "everything", "absent"}, acknowledged: []string{"true"}},
		{name: "outside protected case", classes: outsideClasses(), pools: []string{"p", "missing"}, protected: []string{"z"}, acknowledged: []string{"x", "y"}},
		{name: "protected adds no pool driver", classes: []resourcev1.DeviceClass{
			class("pool", `device.driver == "a"`), class("vendor", `device.driver == "b"`), class("raw-b", `device.driver == "b"`),
		}, pools: []string{"pool"}, protected: []string{"vendor"}},
	}
}

func TestBypassing(t *testing.T) {
	want := map[string][]Bypass{
		"mixed": {
			{"raw-a", "gpu-a.example.com"},
			{"reversed-b", "drv-b.example.com"},
			{"everything", ""},
			{"true", ""},
			{"not-equal", ""},
			{"starts-with", ""},
			{"matches", ""},
			{"by-attribute", ""},
			{"by-qualified-name", ""},
			{"or", ""},
			{"negated", ""},
			{"several-bypass", "gpu-a.example.com"},
			{"nil-only", ""},
		},
		// raw-a is pinned to a pool driver: its acknowledgement is ignored.
		"mixed acknowledged": {
			{"raw-a", "gpu-a.example.com"},
			{"reversed-b", "drv-b.example.com"},
			{"everything", ""},
			{"not-equal", ""},
			{"starts-with", ""},
			{"matches", ""},
			{"by-attribute", ""},
			{"by-qualified-name", ""},
			{"or", ""},
			{"negated", ""},
			{"several-bypass", "gpu-a.example.com"},
			{"nil-only", ""},
		},
		// No pool driver: every class pinned to a driver is safe.
		"mixed without pools": {
			{"everything", ""},
			{"true", ""},
			{"not-equal", ""},
			{"starts-with", ""},
			{"matches", ""},
			{"by-attribute", ""},
			{"by-qualified-name", ""},
			{"or", ""},
			{"negated", ""},
			{"nil-only", ""},
		},
		"nvidia defaults":             {{"gpu.nvidia.com", "gpu.nvidia.com"}, {"mig.nvidia.com", "gpu.nvidia.com"}},
		"nvidia defaults as pools":    nil,
		"nvidia pool of two products": {{"gpu.nvidia.com", "gpu.nvidia.com"}, {"mig.nvidia.com", "gpu.nvidia.com"}},
		// A pool without a DeviceClass has no driver, so it names none.
		"nvidia pool without class": nil,
		// The unpinned pool adds no driver; the callers refuse it first.
		"unpinned pool":                 {{"raw-b", "gpu-b.example.com"}},
		"no classes":                    nil,
		"nvidia defaults protected":     nil,
		"nvidia defaults one protected": {{"mig.nvidia.com", "gpu.nvidia.com"}},
		"mixed protected": {
			{"reversed-b", "drv-b.example.com"},
			{"not-equal", ""},
			{"starts-with", ""},
			{"matches", ""},
			{"by-attribute", ""},
			{"by-qualified-name", ""},
			{"or", ""},
			{"negated", ""},
			{"several-bypass", "gpu-a.example.com"},
			{"nil-only", ""},
		},
		// vendor pins b, which stays outside the pool drivers: raw-b is safe.
		"protected adds no pool driver": nil,
	}
	// A case pinned to a only, or to no driver, bypasses the pool of a.
	for i, c := range anchoredCases {
		if !slices.ContainsFunc(c.want, func(d string) bool { return d != "a" }) {
			b := Bypass{Class: fmt.Sprintf("case-%02d", i)}
			if len(c.want) > 0 {
				b.Driver = c.want[0]
			}
			want["anchored cases"] = append(want["anchored cases"], b)
		}
	}
	want["bytewise order"] = []Bypass{{"raw", "B.example.com"}}
	for _, f := range fixtures() {
		if strings.HasSuffix(f.name, " as pools") || strings.HasSuffix(f.name, " case") {
			continue // compared with awk only (TestPreflightParity)
		}
		t.Run(f.name, func(t *testing.T) {
			w, ok := want[f.name]
			if !ok {
				t.Fatalf("no expected result for fixture %q", f.name)
			}
			drivers, _ := PoolDrivers(f.classes, f.pools)
			if got, _, _ := Partition(Bypassing(f.classes, f.pools, f.protected, drivers), f.acknowledged); !slices.Equal(got, w) {
				t.Errorf("Bypassing = %v,\nwant %v", got, w)
			}
		})
	}
}

func TestBypassMessages(t *testing.T) {
	pinned := Bypass{Class: "raw-a", Driver: "gpu-a.example.com"}
	if got, want := pinned.Message(), "DeviceClass raw-a selects devices of pool driver gpu-a.example.com but is not a pool; claims through it bypass the GPU portal"; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
	unpinned := Bypass{Class: "everything"}
	if got := unpinned.Message(); !strings.Contains(got, "DeviceClass everything is not a pool") || !strings.Contains(got, `device.driver == "<driver>"`) {
		t.Errorf("message = %q", got)
	}
	if names := Classes([]Bypass{{"b", "x"}, {"a", ""}, {"b", "y"}}); !slices.Equal(names, []string{"a", "b"}) {
		t.Errorf("Classes = %v", names)
	}
}

func TestPoolDriversFromTables(t *testing.T) {
	var classes []resourcev1.DeviceClass
	var names, wantUnknown, wantDrivers []string
	for i, c := range pinCases() {
		c.class.Name = fmt.Sprintf("pin-%02d", i)
		classes = append(classes, c.class)
		names = append(names, c.class.Name)
		if len(c.want) == 0 {
			wantUnknown = append(wantUnknown, c.class.Name)
		}
		for _, d := range c.want {
			if !slices.Contains(wantDrivers, d) {
				wantDrivers = append(wantDrivers, d)
			}
		}
	}
	slices.Sort(wantDrivers)
	drivers, unknown := PoolDrivers(classes, names)
	if !slices.Equal(drivers, wantDrivers) || !slices.Equal(unknown, wantUnknown) {
		t.Errorf("PoolDrivers = %q, %q; want %q, %q", drivers, unknown, wantDrivers, wantUnknown)
	}
}

func TestPartition(t *testing.T) {
	bs := []Bypass{{"c", ""}, {"a", "d"}, {"b", ""}, {"e", ""}}
	// a is pinned to a pool driver: its acknowledgement is ignored.
	kept, acked, ignored := Partition(bs, []string{"b", "a", "e", "absent"})
	if !slices.Equal(kept, []Bypass{{"c", ""}, {"a", "d"}}) || !slices.Equal(acked, []string{"b", "e"}) || !slices.Equal(ignored, []string{"a"}) {
		t.Errorf("Partition = %v, %q, %q", kept, acked, ignored)
	}
	if !slices.Equal(bs, []Bypass{{"c", ""}, {"a", "d"}, {"b", ""}, {"e", ""}}) {
		t.Errorf("Partition changed its argument: %v", bs)
	}
	if kept, acked, ignored := Partition(bs, nil); !slices.Equal(kept, bs) || acked != nil || ignored != nil {
		t.Errorf("nothing acknowledged: %v, %q, %q", kept, acked, ignored)
	}
}

// outsideClasses is the case of TestOutside: pools p, acknowledged x and y.
func outsideClasses() []resourcev1.DeviceClass {
	return []resourcev1.DeviceClass{class("p", `device.driver == "p"`), class("x", `device.driver == "x"`), class("y"), class("z")}
}

func TestOutside(t *testing.T) {
	// x is pinned, perhaps to the driver of a pool without a class: its
	// acknowledgement does not count.
	if got := Outside(outsideClasses(), []string{"p"}, nil, []string{"x", "y"}); !slices.Equal(got, []string{"x", "z"}) {
		t.Errorf("Outside = %q", got)
	}
	if got := Outside(outsideClasses(), []string{"p", "x", "y", "z"}, nil, nil); got != nil {
		t.Errorf("all pools: %q", got)
	}
	// A protected class is covered by the write protection: safe whatever
	// driver it pins, a pool driver unknown or not.
	if got := Outside(outsideClasses(), []string{"p"}, []string{"x", "z"}, []string{"y"}); got != nil {
		t.Errorf("protected: %q", got)
	}
}

func TestValidateTolerationKeys(t *testing.T) {
	tooMany := make([]string, MaxTolerationKeys+1)
	for i := range tooMany {
		tooMany[i] = "example.com/k" + strings.Repeat("x", i)
	}
	tests := []struct {
		name string
		keys []string
		want string
	}{
		{"none", nil, ""},
		{"valid", []string{"nvidia.com/gpu", "dedicated"}, ""},
		{"at the limit", tooMany[:MaxTolerationKeys], ""},
		{"too many", tooMany, "at most 16"},
		{"not a key", []string{"nvidia.com/gpu=present"}, "is not a taint key"},
		{"empty key", []string{""}, "is not a taint key"},
		{"twice", []string{"nvidia.com/gpu", "nvidia.com/gpu"}, "listed twice"},
		{"node prefix", []string{"node.kubernetes.io/unschedulable"}, "platform's prefix node.kubernetes.io/"},
		{"node-role prefix", []string{"node-role.kubernetes.io/master"}, "platform's prefix node-role.kubernetes.io/"},
		{"similar but allowed", []string{"example.node.kubernetes.io/x", "node.kubernetes.io.example.com/x"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTolerationKeys(tt.keys)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("error = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

// TestSimDriverClasses reads the DeviceClasses the simulated driver ships
// (hack/sim-driver/deploy/base) and checks them as the portal's rule sees them:
// each class is pinned to its own driver and only to it, together they leave
// no class bypassing a pool, and pool C selects whole GPUs only (the full
// devices only on the dynamic overlay).
func TestSimDriverClasses(t *testing.T) {
	f, err := os.Open(filepath.Join("..", "..", "hack", "sim-driver", "deploy", "base", "deviceclass.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var classes []resourcev1.DeviceClass
	reader := utilyaml.NewYAMLReader(bufio.NewReader(f))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var c resourcev1.DeviceClass
		if err := yaml.Unmarshal(doc, &c); err != nil {
			t.Fatal(err)
		}
		classes = append(classes, c)
	}
	wantPools := []string{"gpu-a.example.com", "gpu-b.example.com", "gpu-c.example.com"}
	var names []string
	for i := range classes {
		names = append(names, classes[i].Name)
		if got := Pins(&classes[i]); !slices.Equal(got, []string{classes[i].Name}) {
			t.Errorf("class %s is pinned to %q, want its own driver only", classes[i].Name, got)
		}
	}
	if !slices.Equal(names, wantPools) {
		t.Fatalf("the simulated driver ships the classes %q, want %q", names, wantPools)
	}
	drivers, unknown := PoolDrivers(classes, wantPools)
	if !slices.Equal(drivers, wantPools) || len(unknown) != 0 {
		t.Errorf("PoolDrivers = %q, unknown %q; want %q and none", drivers, unknown, wantPools)
	}
	if got := Bypassing(classes, wantPools, nil, drivers); len(got) != 0 {
		t.Errorf("the simulated driver's classes bypass each other: %v", got)
	}

	// Static MIG is the base (decision 26): pool C's class selects the whole
	// GPUs; the dynamic overlay selects the full 80Gi devices instead.
	const wantC = `device.driver == "gpu-c.example.com" && device.attributes["gpu-c.example.com"].model == "SIM-C-80GB" && ` +
		`device.attributes["gpu-c.example.com"].type == "gpu"`
	c := classes[2]
	if len(c.Spec.Selectors) != 1 || c.Spec.Selectors[0].CEL == nil || c.Spec.Selectors[0].CEL.Expression != wantC {
		t.Errorf("class gpu-c selectors = %+v, want the one selector %q (whole GPUs only)", c.Spec.Selectors, wantC)
	}
	const wantDynamicC = `device.driver == "gpu-c.example.com" && device.attributes["gpu-c.example.com"].model == "SIM-C-80GB" && ` +
		`device.capacity["gpu-c.example.com"].memory == quantity("80Gi")`
	overlay, err := os.ReadFile(filepath.Join("..", "..", "hack", "sim-driver", "deploy", "overlays", "dynamic", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(overlay), "value: '"+wantDynamicC+"'") {
		t.Errorf("the dynamic overlay does not set pool C's class to %q (full devices only)", wantDynamicC)
	}
}

func TestWarnWithoutPools(t *testing.T) {
	for _, names := range [][]string{nil, {"a"}} {
		var out strings.Builder
		WarnWithoutPools(slog.New(slog.NewTextHandler(&out, nil)), names)
		if warned := strings.Contains(out.String(), "level=WARN"); warned != (len(names) == 0) {
			t.Errorf("pools %v: log %q", names, out.String())
		}
	}
}
