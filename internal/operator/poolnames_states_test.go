package operator

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The operator reads the names of the pools in many places, and each can be
// missing, empty, unreadable or behind. These tables join the states: what is
// not known never takes a name out of a list.

// TestSettingsKeepManagedPools: whatever is left of the managed pools, held or
// not, the settings policy, the parameters and the record have the pool a after
// a pass, or nothing was written.
func TestSettingsKeepManagedPools(t *testing.T) {
	t.Parallel()
	garbled := "garbled"
	live := map[string]func(*passRig){
		"list there":   func(*passRig) {},
		"list empty":   func(g *passRig) { g.setVariable(settingsPolicy, "managedPools", "[]") },
		"list garbled": func(g *passRig) { g.setVariable(settingsPolicy, "managedPools", "dyn(1)") },
		"no list":      func(g *passRig) { g.setVariable(settingsPolicy, "managedPools", "") },
		"no policy":    func(g *passRig) { delete(g.objs, vap+"/"+settingsPolicy) },
	}
	record := map[string]func(*v1alpha1.OpenGPUaaS){
		"recorded": func(*v1alpha1.OpenGPUaaS) {},
		"record behind": func(cr *v1alpha1.OpenGPUaaS) {
			cr.Status.PolicySettings.ManagedPools = nil
			cr.Status.PolicySettings.Pools = []string{"mine"}
		},
		"nothing is recorded": func(cr *v1alpha1.OpenGPUaaS) { cr.Status.PolicySettings = nil },
	}
	names := map[string]func(*passRig){
		"names there": func(*passRig) {},
		"names empty": func(g *passRig) {
			for policy, list := range namePolicies {
				if list == managedNamesList {
					g.setVariable(policy, list, "[]")
				}
			}
		},
	}
	const usedNames = "get " + vap + "/" + PoolClassProtectionPolicy
	known := map[string]func(*passRig){
		"all is read":      func(*passRig) {},
		"no classes":       func(g *passRig) { g.failOn("list GPUPoolClass") },
		"no DeviceClasses": func(g *passRig) { g.failOn("list DeviceClass") },
		"no used names":    func(g *passRig) { g.failOn(usedNames) },
		"the used names lost": func(g *passRig) {
			g.annotate(vap, AnnotationUsedPoolNames, &garbled)
			g.annotate(vapBinding, AnnotationUsedPoolNames, &garbled)
		},
		"one copy lost":     func(g *passRig) { g.annotate(vap, AnnotationUsedPoolNames, &garbled) },
		"nothing is read":   func(g *passRig) { g.failOn("list GPUPoolClass", usedNames) },
		"nor DeviceClasses": func(g *passRig) { g.failOn("list DeviceClass", usedNames) },
	}
	for liveIs, setLive := range live {
		for recordIs, setRecord := range record {
			for namesAre, setNames := range names {
				for knownIs, setKnown := range known {
					for _, held := range []bool{false, true} {
						name := strings.Join([]string{liveIs, recordIs, namesAre, knownIs}, ", ")
						if held {
							name += ", held"
						}
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							g := newPassRig(t, "a", "gone")
							g.alive("a", finalized, accepted)
							g.passes("installed")
							setLive(g)
							g.changeCR(setRecord)
							setNames(g)
							if held {
								g.put(labelledClass("bypass", "true", nil))
							}
							setKnown(g)
							settings := func() string {
								if g.objs[vap+"/"+settingsPolicy] == nil {
									return "no policy"
								}
								return g.variable(settingsPolicy, "managedPools")
							}
							before, recorded := settings(), g.cr().Status.PolicySettings
							for range 2 {
								err := g.pass()
								st := g.cr().Status.PolicySettings
								if knownIs == "nothing is read" || knownIs == "nor DeviceClasses" {
									if err == nil {
										t.Error("no error")
									}
									if got := settings(); got != before || (st == nil) != (recorded == nil) || st != nil && !SamePolicySettings(*st, *recorded) {
										t.Errorf("written %s, %+v; before %s, %+v", got, st, before, recorded)
									}
									continue
								}
								managed, _ := celStrings(settings())
								pools, _ := celStrings(g.variable(userPolicy, "pools"))
								if !slices.Contains(managed, "a") || !slices.Contains(pools, "a") || slices.Contains(managed, "mine") {
									t.Errorf("managed %q, pools %q", managed, pools)
								}
								if st == nil || !slices.Equal(st.ManagedPools, managed) || !slices.Contains(st.Pools, "a") {
									t.Errorf("recorded %+v", st)
								}
								data, _, _ := unstructured.NestedStringMap(g.objs["ConfigMap/"+PolicyParamsConfigMap].Object, "data")
								if !slices.Contains(strings.Split(data["pools"], ","), "a") {
									t.Errorf("the parameters have %q", data["pools"])
								}
								if knownIs == "all is read" && slices.Contains(managed, "gone") {
									t.Errorf("a pool that is gone is managed: %q", managed)
								}
								g.wantArgs("the pass", "mine,a", argA)
							}
						})
					}
				}
			}
		}
	}
}

// TestUninstallKeepsManagedPools: the same while pools hold the uninstall.
func TestUninstallKeepsManagedPools(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*v1alpha1.OpenGPUaaS){
		"recorded": func(*v1alpha1.OpenGPUaaS) {},
		"record behind": func(cr *v1alpha1.OpenGPUaaS) {
			cr.Status.PolicySettings.ManagedPools = nil
			cr.Status.PolicySettings.Pools = []string{"mine"}
		},
		"nothing is recorded": func(cr *v1alpha1.OpenGPUaaS) { cr.Status.PolicySettings = nil },
	} {
		for _, lost := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				g := newPassRig(t, "a")
				g.alive("a", finalized, accepted)
				g.passes("installed")
				g.changeCR(change)
				if lost {
					delete(g.objs, vap+"/"+settingsPolicy)
				}
				if err := g.r.repairPolicies(g.ctx, g.cr()); err != nil {
					t.Fatal(err)
				}
				g.wantPolicies("put back", []string{"mine", "a"}, []string{"a"})
			})
		}
	}
	t.Run("only the live list has it", func(t *testing.T) {
		g := newPassRig(t, "a")
		g.passes("installed")
		g.setVariable(settingsPolicy, "managedPools", `["b"]`)
		if err := g.r.repairPolicies(g.ctx, g.cr()); err != nil {
			t.Fatal(err)
		}
		if got := g.variable(settingsPolicy, "managedPools"); got != `["b"]` {
			t.Errorf("the managed pools are %s", got)
		}
	})
	t.Run("nothing is read", func(t *testing.T) {
		g := newPassRig(t, "a")
		g.alive("a", finalized, accepted)
		g.passes("installed")
		g.failOn("list GPUPoolClass", "get "+vap+"/"+PoolClassProtectionPolicy)
		g.writes = nil
		if err := g.r.repairPolicies(g.ctx, g.cr()); err == nil || len(g.writes) > 0 {
			t.Errorf("%v, written %q", err, g.writes)
		}
	})
}

// TestLikelyManaged: with the used names unreadable every trace counts, but for
// a class that never was a pool and a DeviceClass of somebody else.
func TestLikelyManaged(t *testing.T) {
	t.Parallel()
	garbled := "garbled"
	g := newPassRig(t, "a")
	g.annotate(vap, AnnotationUsedPoolNames, &garbled)
	g.annotate(vapBinding, AnnotationUsedPoolNames, &garbled)
	g.alive("removed", finalized)
	g.alive("used", accepted)
	g.alive("refused")
	g.put(ourClass("left"))
	got, err := g.r.likelyManaged(g.ctx)
	if want := []string{"left", "removed", "used"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v, want %q", got, err, want)
	}
}

// allLists is a rig with the pool a in use, its fence, and the name old of a
// pool from before a confirmed loss of the used names, in every list but not
// among the used names.
func allLists(t *testing.T) *poolRig {
	t.Helper()
	g := newPoolRig(t)
	for policy, list := range namePolicies {
		if list == managedNamesList {
			g.with(policy, "a", "old")
		} else {
			g.with(policy, "old")
		}
	}
	g.add("a", cardA)
	g.look()
	g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["a", "old"]`)
	g.writes = nil
	return g
}

// TestFenceStates: a name goes out of the fence only when every other list was
// read and none has it.
func TestFenceStates(t *testing.T) {
	t.Parallel()
	const other = "gpu-extended-resource-protection"
	own := map[string]func(*poolRig){
		"there":     func(*poolRig) {},
		"empty":     func(g *poolRig) { g.setVariable(DeviceClassProtectionPolicy, managedNamesList, "[]") },
		"no list":   func(g *poolRig) { g.setVariable(DeviceClassProtectionPolicy, managedNamesList, "") },
		"no policy": func(g *poolRig) { delete(g.objs, fenceKey) },
		"garbled":   func(g *poolRig) { g.setVariable(DeviceClassProtectionPolicy, managedNamesList, "dyn(1)") },
		"a vendor's too": func(g *poolRig) {
			g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["a", "old", "vendor"]`)
		},
	}
	others := map[string]func(*poolRig){
		"there":     func(*poolRig) {},
		"empty":     func(g *poolRig) { g.setVariable(other, managedNamesList, "[]") },
		"no list":   func(g *poolRig) { g.setVariable(other, managedNamesList, "") },
		"no policy": func(g *poolRig) { delete(g.objs, vap+"/"+other) },
		"garbled":   func(g *poolRig) { g.setVariable(other, managedNamesList, "dyn(1)") },
		"unread":    func(g *poolRig) { g.failOn("get " + vap + "/" + other) },
	}
	for ownIs, setOwn := range own {
		for otherIs, setOther := range others {
			t.Run(ownIs+", another "+otherIs, func(t *testing.T) {
				t.Parallel()
				g := allLists(t)
				setOwn(g)
				setOther(g)
				before := g.objs[fenceKey]
				g.writes = nil
				err := g.r.keepDeviceClassFence(t.Context())
				had := ownIs == "there" || ownIs == "a vendor's too"
				unsure := otherIs == "garbled" || otherIs == "unread"
				if ownIs == "garbled" || had && unsure {
					if err == nil {
						t.Error("no error")
					}
					g.wantFenceWrites("not understood")
					if g.objs[fenceKey] != before {
						t.Error("changed")
					}
					return
				}
				if (err != nil) != (otherIs == "unread") {
					t.Errorf("error %v", err)
				}
				want := []string{"a"}
				if had || otherIs == "there" {
					want = append(want, "old")
				}
				if ownIs == "a vendor's too" && (otherIs == "no policy" || otherIs == "no list") {
					want = append(want, "vendor")
				}
				if got := g.variable(DeviceClassProtectionPolicy, managedNamesList); got != celList(want) {
					t.Errorf("the fence has %s, want %q", got, want)
				}
			})
		}
	}
}

// TestFenceWithoutNames: a fence that no name is left for refuses nobody any
// more; where there is none, none is made.
func TestFenceWithoutNames(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*poolRig){
		"another product's name": func(g *poolRig) {
			g.note()
			delete(g.objs, "GPUPoolClass/a")
			g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["vendor"]`)
		},
		"a pool made by hand": func(g *poolRig) {
			u := g.objs["OpenGPUaaS/"+v1alpha1.OpenGPUaaSName].DeepCopy()
			if err := unstructured.SetNestedStringSlice(u.Object, []string{"a"}, "status", "appliedSpec", "pools"); err != nil {
				g.t.Fatal(err)
			}
			g.store("OpenGPUaaS/"+v1alpha1.OpenGPUaaSName, u)
		},
	} {
		for _, there := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				g := fenceRig(t)
				for policy, list := range namePolicies {
					g.with(policy)
					if list == managedNamesList {
						g.with(policy, "a")
					}
				}
				change(g)
				if name == "another product's name" {
					for policy := range namePolicies {
						g.with(policy)
					}
				}
				if !there {
					delete(g.objs, fenceKey)
					delete(g.objs, fenceBindingKey)
				}
				g.writes = nil
				if err := g.r.keepDeviceClassFence(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !there {
					g.wantFenceWrites("no fence")
					return
				}
				g.wantFence("no name", DeviceClassFence{})
			})
		}
	}
	t.Run("the look comes to it without a used name", func(t *testing.T) {
		g := fenceRig(t)
		g.note()
		delete(g.objs, "GPUPoolClass/a")
		g.setVariable(DeviceClassProtectionPolicy, managedNamesList, `["a", "vendor"]`)
		for policy := range namePolicies {
			g.with(policy)
		}
		g.with(userPolicy, "a")
		g.look()
		g.wantFence("the look", DeviceClassFence{Names: []string{"a"}})
	})
}

// TestNameListStates: a list that is missing or unreadable is made with what
// every other list of its kind has, not with the used names alone; a name that
// one other list only has goes nowhere.
func TestNameListStates(t *testing.T) {
	t.Parallel()
	for policy, list := range namePolicies {
		for state, change := range map[string]func(*poolRig){
			"garbled":   func(g *poolRig) { g.setVariable(policy, list, "dyn(1)") },
			"empty":     func(g *poolRig) { g.setVariable(policy, list, "[]") },
			"no policy": func(g *poolRig) { delete(g.objs, vap+"/"+policy) },
		} {
			t.Run(policy+", "+state, func(t *testing.T) {
				t.Parallel()
				want := []string{"a", "old"}
				if list == closedNamesList {
					want = []string{"old"}
				}
				rig := func() *poolRig {
					g := allLists(t)
					change(g)
					for other, l := range namePolicies {
						if other != policy && l == list {
							g.setVariable(other, l, celList(append(slices.Clone(want), "vendor")))
							break
						}
					}
					return g
				}
				if state != "empty" { // applied as it is; the look adds the rest
					g := rig()
					if err := g.r.applyNamed(t.Context(), embeddedPolicy(t, policy, nil)); err != nil {
						t.Fatal(err)
					}
					g.wantIn("applied", policy, want...)
				}
				if state != "no policy" { // the look makes none
					g := rig()
					g.look()
					g.wantIn("the look", policy, want...)
				}
				if state == "garbled" {
					for _, request := range []string{"list GPUPoolClass", "get " + vap + "/" + otherList(policy)} {
						g := rig()
						g.failOn(request)
						if err := g.r.applyNamed(t.Context(), embeddedPolicy(t, policy, nil)); err == nil {
							t.Errorf("%s fails: no error", request)
						}
						if err := g.r.writePoolNames(t.Context()); err == nil {
							t.Errorf("%s fails: the look has no error", request)
						}
						if got := g.variable(policy, list); got != "dyn(1)" {
							t.Errorf("%s fails: written %s", request, got)
						}
					}
				}
			})
		}
	}
}

// TestClosureNotInferred: a name that one policy closes is closed in the other
// too only when no pool of that name can be alive. The operator never opens one
// again: where it stands, it stays.
func TestClosureNotInferred(t *testing.T) {
	t.Parallel()
	pools := map[string]struct {
		change func(*poolRig)
		closed bool // the name may be closed in the other list too
	}{
		"alive": {func(*poolRig) {}, false},
		"alive, but not as recorded": {func(g *poolRig) {
			g.note("other")
		}, false},
		"made by hand": {func(g *poolRig) {
			delete(g.objs, "GPUPoolClass/a")
			g.note("other")
			g.install("a")
		}, false},
		"not known": {func(g *poolRig) { g.failOn("list GPUPoolClass") }, false},
		"being removed": {func(g *poolRig) {
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
		}, true},
		"being removed, and no used name": {func(g *poolRig) {
			g.change("a", func(c *v1alpha1.GPUPoolClass) { c.DeletionTimestamp = ptr(metav1.NewTime(g.now)) })
			g.note("other")
		}, true},
		"gone, and no used name": {func(g *poolRig) {
			delete(g.objs, "GPUPoolClass/a")
			g.note("other")
		}, true},
	}
	for policy, list := range namePolicies {
		if list != closedNamesList {
			continue
		}
		for state, change := range map[string]func(*poolRig){
			"garbled":   func(g *poolRig) { g.setVariable(policy, list, "dyn(1)") },
			"empty":     func(g *poolRig) { g.setVariable(policy, list, "[]") },
			"no policy": func(g *poolRig) { delete(g.objs, vap+"/"+policy) },
			"closed":    func(g *poolRig) { g.setVariable(policy, list, `["a"]`) },
		} {
			for pool, tc := range pools {
				t.Run(policy+", "+state+", "+pool, func(t *testing.T) {
					t.Parallel()
					rig := func() *poolRig {
						g := allLists(t)
						g.setVariable(otherList(policy), list, `["a"]`)
						change(g)
						tc.change(g)
						return g
					}
					check := func(when string, g *poolRig) {
						g.t.Helper()
						if g.objs[vap+"/"+policy] == nil || g.variable(policy, list) == "dyn(1)" {
							if when == "applied" && state == "no policy" || state == "garbled" && pool != "not known" {
								t.Errorf("%s: not repaired", when)
							}
							return
						}
						if got := slices.Contains(g.names(policy), "a"); got != (tc.closed && (state != "empty" || when != "applied" || pool == "being removed") || state == "closed") {
							t.Errorf("%s: closed is %v", when, got)
						}
						if !slices.Contains(g.names(otherList(policy)), "a") {
							t.Errorf("%s: the other policy opened it", when)
						}
					}
					g := rig()
					_ = g.r.applyNamed(t.Context(), embeddedPolicy(t, policy, nil))
					check("applied", g)
					g = rig()
					_ = g.r.writePoolNames(t.Context())
					check("the look", g)
				})
			}
		}
	}
}

// otherList is another policy with the same list.
func otherList(policy string) string {
	for other, list := range namePolicies {
		if other != policy && list == namePolicies[policy] {
			return other
		}
	}
	return ""
}
