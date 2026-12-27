package operator

import (
	"strings"
	"testing"
)

// The Kubernetes controllers that write claims make none for a pool or a
// protected class: a claim made from a template would give a GPU without a
// reservation. They still update and delete those that exist, or a claim, a
// template and its namespace could never go.
func TestKubernetesWritersMakeNoGPUClaims(t *testing.T) {
	t.Parallel()
	const guarded = "guarded.example.com"
	lists := map[string][]string{"pools": {openPool}, "protectedDeviceClasses": {guarded}}
	claims := newPolicyJudge(t, embeddedPolicy(t, "gpu-claim-write-protection", lists))
	templates := newPolicyJudge(t, embeddedPolicy(t, "gpu-claim-template-write-protection", lists))
	exact := func(class string) object { return object{"name": "r", "exactly": object{"deviceClassName": class}} }
	admin := func(class string) object {
		return object{"name": "r", "exactly": object{"deviceClassName": class, "adminAccess": true}}
	}
	either := func(classes ...string) object {
		var list []any
		for _, class := range classes {
			list = append(list, object{"deviceClassName": class})
		}
		return object{"name": "r", "firstAvailable": list}
	}
	devices := func(requests ...any) object { return object{"requests": requests} }
	configured := devices(exact("other"))
	configured["config"] = []any{object{"opaque": object{"driver": "other"}}}
	for name, tc := range map[string]struct {
		devices object
		refused bool
	}{
		"a pool":                           {devices(exact(openPool)), true},
		"a pool with admin access":         {devices(admin(openPool)), true},
		"a protected class":                {devices(exact(guarded)), true},
		"another class, then a pool":       {devices(exact("other"), exact(openPool)), true},
		"monitoring, then a protected":     {devices(admin(guarded), exact(guarded)), true},
		"a pool, first choice":             {devices(either(openPool, "other", "third")), true},
		"a pool, second choice":            {devices(either("other", openPool, "third")), true},
		"a pool, last choice":              {devices(either("other", "third", openPool)), true},
		"a protected class, last choice":   {devices(either("other", guarded)), true},
		"another class":                    {devices(exact("other")), false},
		"other choices":                    {devices(either("other", "third")), false},
		"another class with configuration": {configured, false},
		"monitoring of a protected class":  {devices(admin(guarded)), false},
		"no device: a null list":           {object{"requests": nil}, false},
		"no device: nothing said of any":   {nil, false},
	} {
		spec := object{}
		if tc.devices != nil {
			spec["devices"] = tc.devices
		}
		claim := object{"metadata": object{"name": "x"}, "spec": spec}
		template := object{"metadata": object{"name": "x"}, "spec": object{"spec": spec}}
		for _, who := range []string{"resource-claim-controller", "generic-garbage-collector", "namespace-controller"} {
			for _, operation := range []string{"CREATE", "UPDATE", "DELETE"} {
				input := func(o object) object {
					in := object{"request": requestBy("system:serviceaccount:kube-system:"+who, operation), "object": o, "oldObject": o}
					switch operation {
					case "CREATE":
						in["oldObject"] = nil
					case "DELETE":
						in["object"] = nil
					}
					return in
				}
				want := 0
				if tc.refused && operation == "CREATE" {
					want = 1
				}
				for kind, got := range map[string]policyResult{"claim": claims.judge(input(claim)), "template": templates.judge(input(template))} {
					if len(got.refusals) != want {
						t.Errorf("%s: %s of a %s by %s: refusals %q, want %d", name, operation, kind, who, got.refusals, want)
					}
				}
			}
		}
	}
}

// The tests of internal/controller make GPU claims by hand as an identity that
// only their own copy of the two policies lets through.
func TestSuiteWriterIsNotShipped(t *testing.T) {
	t.Parallel()
	if strings.Contains(string(baseYAML), "test-only") {
		t.Error("the installed manifests name a test-only identity")
	}
}
