package operator

import (
	"fmt"
	"strings"
	"testing"

	celconfig "k8s.io/apiserver/pkg/apis/cel"
)

const (
	celController = "system:serviceaccount:opengpuaas:opengpuaas-controller"
	closedPool    = "closed.example.com"
	openPool      = "gpu-a.example.com"
)

// object is an object, or a part of it, as an expression reads it.
type object = map[string]any

func requestBy(who, operation string) object {
	return object{"operation": operation, "userInfo": object{"username": who}, "namespace": "team", "name": "x"}
}

var celTeam = object{"metadata": object{"name": "team", "labels": object{"opengpuaas.io/team": "a"}}}

// controllersClaim is a claim as the controller makes it: exact for one
// class, with alternatives for two or three.
func controllersClaim(classes ...string) object {
	selectors := []any{object{"cel": object{"expression": "true"}}}
	request := object{"name": "gpu"}
	if len(classes) == 1 {
		request["exactly"] = object{"deviceClassName": classes[0], "allocationMode": "ExactCount", "count": int64(1), "selectors": selectors}
	} else {
		var list []any
		for i, class := range classes {
			name := []string{"position", "preferred", "any"}[i+3-len(classes)]
			list = append(list, object{"name": name, "deviceClassName": class, "selectors": selectors})
		}
		request["firstAvailable"] = list
	}
	return object{
		"metadata": object{
			"name":   "x",
			"labels": object{"app.kubernetes.io/part-of": "opengpuaas"},
			"ownerReferences": []any{object{
				"apiVersion": "opengpuaas.io/v1alpha1", "kind": "GPUReservation", "name": "x", "uid": "u", "controller": true,
			}},
		},
		"spec": object{"devices": object{"requests": []any{request}}},
	}
}

// The controller makes no claim for a closed name, whenever it wakes; it
// still deletes one, and nobody else is judged here.
func TestClosedNamesRefuseTheControllersClaims(t *testing.T) {
	t.Parallel()
	const refusal = "the GPU portal controller makes no claim for a pool that is being removed or was removed"
	policy := newPolicyJudge(t, embeddedPolicy(t, "controller-restrictions-claims", map[string][]string{
		"pools": {openPool, closedPool}, "closedNames": {"other.example.com", closedPool},
	}))
	for _, tc := range []struct {
		name    string
		request object
		claim   object
		want    string
	}{
		{"exact", requestBy(celController, "CREATE"), controllersClaim(closedPool), refusal},
		{"two alternatives", requestBy(celController, "CREATE"), controllersClaim(closedPool, closedPool), refusal},
		{"another pool", requestBy(celController, "CREATE"), controllersClaim(openPool), ""},
		{"alternatives of another pool", requestBy(celController, "CREATE"), controllersClaim(openPool, openPool, openPool), ""},
		{"its delete", requestBy(celController, "DELETE"), controllersClaim(closedPool), ""},
		{"another ServiceAccount", requestBy("system:serviceaccount:team:someone", "CREATE"), controllersClaim(closedPool), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := object{"request": tc.request, "namespaceObject": celTeam, "object": tc.claim}
			if tc.request["operation"] == "DELETE" {
				input["object"], input["oldObject"] = nil, tc.claim
			}
			if got := policy.judge(input).refusals; strings.Join(got, "; ") != tc.want {
				t.Errorf("refusals %q, want %q", got, tc.want)
			}
		})
	}
	for i := range 3 {
		classes := []string{openPool, openPool, openPool}
		classes[i] = closedPool
		got := policy.judge(object{"request": requestBy(celController, "CREATE"), "namespaceObject": celTeam, "object": controllersClaim(classes...)}).refusals
		if !strings.Contains(strings.Join(got, "; "), refusal) {
			t.Errorf("a closed name in alternative %d only: refusals %q", i, got)
		}
	}
}

// Nobody makes a reservation of a closed pool, nor a longer one, nor a
// Lifetime of one; everything else passes, so nothing hangs on a pool being
// removed.
func TestClosedNamesRefuseReservations(t *testing.T) {
	t.Parallel()
	const (
		noNew      = "the pool is being removed or was removed: choose another pool"
		noLonger   = "the pool is being removed: the reservation runs to its end and cannot be made longer"
		noLifetime = "the pool is being removed: the reservation cannot become a Lifetime"
	)
	policy := newPolicyJudge(t, embeddedPolicy(t, "gpureservation-static-policy", map[string][]string{"closedNames": {closedPool}}))
	reservation := func(changes ...func(spec, meta object)) object {
		spec := object{"pool": closedPool, "kind": "Timed", "duration": "24h"}
		meta := object{"name": "x", "namespace": "team", "finalizers": []any{"opengpuaas.io/release"}}
		for _, change := range changes {
			change(spec, meta)
		}
		return object{"metadata": meta, "spec": spec}
	}
	set := func(field string, value any) func(spec, meta object) {
		return func(spec, _ object) { spec[field] = value }
	}
	without := func(field string) func(spec, meta object) {
		return func(spec, meta object) { delete(spec, field); delete(meta, field) }
	}
	lifetime, other := set("kind", "Lifetime"), set("pool", openPool)
	for _, tc := range []struct {
		name     string
		old, new object
		want     string
	}{
		{"longer", reservation(), reservation(set("duration", "24h0m1s")), noLonger},
		{"longer in another unit", reservation(), reservation(set("duration", "1441m")), noLonger},
		{"a Lifetime request made longer", reservation(lifetime), reservation(lifetime, set("duration", "25h")), noLonger},
		{"a duration where there was none", reservation(without("duration")), reservation(), noLonger},
		{"to Lifetime", reservation(), reservation(lifetime), noLifetime},
		{"to Lifetime from no kind", reservation(without("kind")), reservation(lifetime), noLifetime},
		{"shorter", reservation(), reservation(set("duration", "1h")), ""},
		{"the same time in other words", reservation(), reservation(set("duration", "1440m")), ""},
		{"a Lifetime request withdrawn", reservation(lifetime), reservation(), ""},
		{"a Lifetime left as it is", reservation(lifetime), reservation(lifetime), ""},
		{"without a duration, left as it is", reservation(without("duration")), reservation(without("duration")), ""},
		{"the finalizer taken off", reservation(), reservation(without("finalizers")), ""},
		{"another pool made longer", reservation(other), reservation(other, set("duration", "48h")), ""},
		{"another pool, to Lifetime", reservation(other), reservation(other, lifetime), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := policy.judge(object{"request": requestBy(celController, "UPDATE"), "oldObject": tc.old, "object": tc.new}).refusals
			if strings.Join(got, "; ") != tc.want {
				t.Errorf("refusals %q, want %q", got, tc.want)
			}
		})
	}
	for _, who := range []string{celController, "system:serviceaccount:opengpuaas:opengpuaas-portal", "somebody"} {
		for pool, want := range map[string]string{closedPool: noNew, openPool: ""} {
			got := policy.judge(object{"request": requestBy(who, "CREATE"), "object": reservation(without("finalizers"), set("pool", pool))}).refusals
			if strings.Join(got, "; ") != want {
				t.Errorf("a new one of %s by %s: refusals %q, want %q", pool, who, got, want)
			}
		}
	}
}

// A managed name is refused to users as a pool is: in every place of a claim
// or template, with admin access too, and as an extended resource of a pod.
func TestManagedNamesRefuseUsers(t *testing.T) {
	t.Parallel()
	const managed = "managed.example.com"
	lists := map[string][]string{"pools": {openPool}, "managedNames": {"m.example.com", managed}}
	claims := newPolicyJudge(t, embeddedPolicy(t, "gpu-claim-write-protection", lists))
	templates := newPolicyJudge(t, embeddedPolicy(t, "gpu-claim-template-write-protection", lists))
	pods := newPolicyJudge(t, embeddedPolicy(t, "gpu-extended-resource-protection", lists))
	exact := func(class string, admin bool) object {
		return object{"name": "r", "exactly": object{"deviceClassName": class, "adminAccess": admin}}
	}
	either := func(classes ...string) object {
		var list []any
		for _, class := range classes {
			list = append(list, object{"deviceClassName": class})
		}
		return object{"name": "r", "firstAvailable": list}
	}
	for _, tc := range []struct {
		name     string
		requests []any
		refused  bool
	}{
		{"exact", []any{exact(managed, false)}, true},
		{"with admin access", []any{exact(managed, true)}, true},
		{"the second request", []any{exact("other", false), exact(managed, false)}, true},
		{"the first alternative", []any{either(managed, "other")}, true},
		{"the last alternative", []any{either("other", managed)}, true},
		{"another class", []any{exact("other", false), either("other", "another")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := object{"devices": object{"requests": tc.requests}}
			claim := object{"metadata": object{"name": "x"}, "spec": spec}
			template := object{"metadata": object{"name": "x"}, "spec": object{"spec": spec}}
			for _, operation := range []string{"CREATE", "UPDATE"} {
				for kind, got := range map[string]policyResult{
					"claim":    claims.judge(object{"request": requestBy("somebody", operation), "object": claim, "oldObject": claim}),
					"template": templates.judge(object{"request": requestBy("somebody", operation), "object": template, "oldObject": template}),
				} {
					want := 0
					if tc.refused {
						want = 1
					}
					if len(got.refusals) != want {
						t.Errorf("%s of a %s: refusals %q, want %d", operation, kind, got.refusals, want)
					}
				}
			}
			if got := claims.judge(object{"request": requestBy(celController, "CREATE"), "object": claim}).refusals; len(got) != 0 {
				t.Errorf("the controller's own claim: refusals %q", got)
			}
		})
	}
	for resource, want := range map[string]int{
		"deviceclass.resource.kubernetes.io/" + managed: 1, managed: 0, "deviceclass.resource.kubernetes.io/other": 0,
	} {
		pod := object{"metadata": object{"name": "x"}, "spec": object{"containers": []any{
			object{"name": "c", "resources": object{"limits": object{resource: "1"}}},
		}}}
		got := pods.judge(object{"request": requestBy("somebody", "CREATE"), "object": pod, "namespaceObject": celTeam}).refusals
		if len(got) != want {
			t.Errorf("a pod with %s: refusals %q, want %d", resource, got, want)
		}
	}
}

// longestNames gives n names of the greatest length, alike to the last
// characters: the most expensive to compare.
func longestNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = strings.Repeat(strings.Repeat("a", 62)+".", 3) + strings.Repeat("a", 60) + fmt.Sprintf("%04d", i)
	}
	return names
}

// With the list of used names full of the longest names, the largest objects
// are judged at no more than half of what the API server allows. Above the
// limit it would refuse every write of the kind, for everybody.
func TestFullNameListsCost(t *testing.T) {
	t.Parallel()
	names := longestNames(maxUsedPoolNames)
	if len(names[0]) != 253 {
		t.Fatalf("the names have %d characters", len(names[0]))
	}
	unlisted := longestNames(maxUsedPoolNames + 1)[maxUsedPoolNames]
	var requests []any // the most Kubernetes takes: 32 requests with 8 alternatives
	for range 32 {
		var alternatives []any
		for range 8 {
			alternatives = append(alternatives, object{"name": "a", "deviceClassName": unlisted})
		}
		requests = append(requests, object{"name": "r", "firstAvailable": alternatives})
	}
	spec := object{"devices": object{"requests": requests}}
	claim := object{"metadata": object{"name": "x"}, "spec": spec}
	template := object{"metadata": object{"name": "x"}, "spec": object{"spec": spec}}
	var containers []any
	for range 100 {
		resources := object{"cpu": "1", "memory": "1Gi", "ephemeral-storage": "1Gi", "hugepages-2Mi": "2Mi", "example.com/device": "1"}
		containers = append(containers, object{"name": "c", "resources": object{"requests": resources, "limits": resources}})
	}
	pod := object{"metadata": object{"name": "x"}, "spec": object{"containers": containers}}
	reservation := object{"metadata": object{"name": "x"}, "spec": object{"pool": unlisted, "kind": "Timed", "duration": "24h"}}
	for _, tc := range []struct {
		policy, list, who, operation string
		judged                       object
	}{
		{"gpu-claim-write-protection", "managedNames", "somebody", "UPDATE", claim},
		{"gpu-claim-template-write-protection", "managedNames", "somebody", "UPDATE", template},
		{"gpu-extended-resource-protection", "managedNames", "somebody", "CREATE", pod},
		{"controller-restrictions-claims", "closedNames", celController, "CREATE", claim},
		{"gpureservation-static-policy", "closedNames", "somebody", "CREATE", reservation},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			t.Parallel()
			policy := newPolicyJudge(t, embeddedPolicy(t, tc.policy, map[string][]string{tc.list: names}))
			got := policy.judge(object{"request": requestBy(tc.who, tc.operation), "object": tc.judged, "oldObject": tc.judged, "namespaceObject": celTeam})
			t.Logf("%d names: the most expensive expression %d of %d, all together %d of %d",
				len(names), got.highest, celconfig.PerCallLimit, got.total, celconfig.RuntimeCELCostBudget)
			if got.highest > celconfig.PerCallLimit/2 || got.total > celconfig.RuntimeCELCostBudget/2 {
				t.Error("more than half of what the API server allows")
			}
		})
	}
}
