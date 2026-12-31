package pools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/internal/inventory"
)

// scripts/grant-rights.sh gives the controller get on NVIDIA's one DaemonSet
// (W29-RIGHTS-AT-INSTALLATION-01). Its checks are tested on a fake cluster
// here, its calls on a real API server in internal/controller.

const (
	rightName   = "opengpuaas-plugin-reader"
	rightTarget = "nvidia-dra/dra-gpu"
	removeCmd   = "scripts/grant-rights.sh --remove opengpuaas"
)

func toObj(t *testing.T, kind string, v any) jsonObj {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var o jsonObj
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	o["kind"] = kind
	return o
}

func yamlObj(t *testing.T, text string) jsonObj {
	t.Helper()
	var o jsonObj
	if err := yaml.Unmarshal([]byte(text), &o); err != nil {
		t.Fatal(err)
	}
	return o
}

// nvidiaPlugin is the DaemonSet namespace/name with NVIDIA's program, and a
// running pod of it; keepsOff: with the node rule of the guide.
func nvidiaPlugin(name string, keepsOff bool) (appsv1.DaemonSet, corev1.Pod) {
	ns, name, _ := strings.Cut(name, "/")
	ds := appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(name + "-uid")}}
	ds.Spec.Template.Spec = corev1.PodSpec{ServiceAccountName: "plugin",
		Containers: []corev1.Container{{Name: "gpus", SecurityContext: &corev1.SecurityContext{Privileged: new(true)}, Command: []string{"bash", "-c"}, Args: []string{"# \"a\"\tcomment\nexec gpu-kubelet-plugin -v 4"},
			VolumeMounts: []corev1.VolumeMount{{Name: "plugins", MountPath: "/plugins"}}}},
		Volumes: []corev1.Volume{{Name: "plugins", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/any"}}}}}
	if keepsOff {
		ds.Spec.Template.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "opengpuaas.io/gpu-stack", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"whole"}}}}}}}}
	}
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-abcde", OwnerReferences: []metav1.OwnerReference{
		{APIVersion: "apps/v1", Kind: "DaemonSet", Name: name, UID: ds.UID, Controller: new(true)}}}, Spec: *ds.Spec.Template.Spec.DeepCopy(), Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	return ds, pod
}

// addPlugin puts nvidiaPlugin and its pod into the cluster; proven: with what
// NVIDIA's chart and operator write in the cluster for its account, the
// admission policy on its ResourceSlices and the right to create them.
func (c *fakeCluster) addPlugin(t *testing.T, name string, proven bool) {
	t.Helper()
	d, p := nvidiaPlugin(name, true)
	c.Objects = append(c.Objects, toObj(t, "DaemonSet", d), toObj(t, "Pod", p))
	if !proven {
		return
	}
	ns, _, _ := strings.Cut(name, "/")
	c.Objects = append(c.Objects,
		yamlObj(t, `{kind: ValidatingAdmissionPolicy, metadata: {name: slices-`+ns+`}, spec: {failurePolicy: Fail,
  matchConstraints: {resourceRules: [{apiGroups: [resource.k8s.io], apiVersions: [v1, v1beta1, v1beta2], operations: [CREATE, UPDATE, DELETE], resources: [resourceslices]}]},
  matchConditions: [{name: isRestrictedUser, expression: 'request.userInfo.username == "system:serviceaccount:`+ns+`:plugin"'}]}}`),
		yamlObj(t, `{kind: ValidatingAdmissionPolicyBinding, metadata: {name: slices-`+ns+`}, spec: {policyName: slices-`+ns+`, validationActions: [Deny]}}`))
	c.mayCreate(t, "slices-"+ns, "resourceslices", "", "{kind: ServiceAccount, name: plugin, namespace: "+ns+"}")
}

// mayCreate gives subject create on the resource, in ns or, when it is empty,
// in the cluster.
func (c *fakeCluster) mayCreate(t *testing.T, name, resource, ns, subject string) {
	t.Helper()
	kind := "Role"
	if ns == "" {
		kind = "ClusterRole"
	}
	meta := fmt.Sprintf("metadata: {name: %s, namespace: %q}", name, ns)
	c.Objects = append(c.Objects, yamlObj(t, fmt.Sprintf(`{kind: %s, %s, rules: [{apiGroups: ["*"], resources: [%s], verbs: [create]}]}`, kind, meta, resource)),
		yamlObj(t, fmt.Sprintf(`{kind: %sBinding, %s, roleRef: {apiGroup: rbac.authorization.k8s.io, kind: %s, name: %s}, subjects: [%s]}`,
			kind, meta, kind, name, subject)))
}

// installedCluster is a cluster with the product installed from the
// repository's own manifests and NVIDIA's plugin; operator: through the
// operator.
func installedCluster(t *testing.T, operator bool) *fakeCluster {
	t.Helper()
	c := &fakeCluster{}
	for _, dir := range []string{"base/controller", "base/portal", "base/monitoring", "base/policies", "components/sim-activity"} {
		files, _ := filepath.Glob(filepath.Join("..", "..", "deploy", dir, "*.yaml"))
		for _, f := range files {
			b, err := os.ReadFile(f) //nolint:gosec // the repository's manifests
			if err != nil {
				t.Fatal(err)
			}
			for _, doc := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n---\n") {
				o := yamlObj(t, doc)
				switch kind := str(o, "kind"); kind {
				case "ValidatingAdmissionPolicy":
					o["status"] = jsonObj{"observedGeneration": 1, "typeChecking": jsonObj{}}
				case "Role", "RoleBinding", "ServiceAccount", "Deployment":
					o["metadata"].(jsonObj)["namespace"] = "opengpuaas"
				case "Namespace", "ClusterRoleBinding", "ValidatingAdmissionPolicyBinding":
				default:
					continue
				}
				o["metadata"].(jsonObj)["generation"] = 1
				c.Stamp(o, true)
				c.Objects = append(c.Objects, o)
			}
		}
	}
	for name, subject := range map[string]string{"system:deployers": "{kind: ServiceAccount, name: deployer, namespace: opengpuaas}",
		"system:image-builders": "{kind: ServiceAccount, name: builder, namespace: opengpuaas}",
		"system:image-pullers":  "{kind: Group, apiGroup: rbac.authorization.k8s.io, name: 'system:serviceaccounts:opengpuaas'}"} {
		c.Objects = append(c.Objects, yamlObj(t, fmt.Sprintf(`{kind: RoleBinding, metadata: {name: %q, namespace: opengpuaas},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: %q}, subjects: [%s]}`, name, strings.TrimSuffix(name, "s"), subject)))
	}
	deployment := c.get(t, "Deployment", "opengpuaas", "opengpuaas-controller")
	c.Objects = append(c.Objects,
		yamlObj(t, `{kind: ReplicaSet, metadata: {name: controller-1, namespace: opengpuaas, uid: rs-1,
  ownerReferences: [{apiVersion: apps/v1, kind: Deployment, name: opengpuaas-controller, uid: `+str(deployment, "metadata", "uid")+`, controller: true}]}}`),
		yamlObj(t, `{kind: Pod, metadata: {name: controller-1-a, namespace: opengpuaas, uid: pod-1,
  ownerReferences: [{apiVersion: apps/v1, kind: ReplicaSet, name: controller-1, uid: rs-1, controller: true}]},
  spec: {serviceAccountName: opengpuaas-controller, containers: []}}`),
		yamlObj(t, `{kind: Pod, metadata: {name: by-hand, namespace: opengpuaas, uid: pod-2}, spec: {serviceAccountName: other, containers: []}}`))
	c.addPlugin(t, rightTarget, true)
	if operator {
		ns := c.get(t, "Namespace", "", "opengpuaas")
		ns["metadata"].(jsonObj)["labels"] = jsonObj{"app.kubernetes.io/managed-by": "opengpuaas-operator", "opengpuaas.io/application-namespace": "true"}
		ns["metadata"].(jsonObj)["annotations"] = jsonObj{"opengpuaas.io/installed-by": "cr-uid"}
		conditions := []any{}
		for _, c := range []string{"NamespaceReady", "PoliciesReady", "RBACReady", "WriteProtectionReady", "Ready"} {
			conditions = append(conditions, jsonObj{"type": c, "status": "True", "observedGeneration": 3})
		}
		c.Objects = append(c.Objects, jsonObj{"kind": "OpenGPUaaS", "metadata": jsonObj{"name": "cluster", "uid": "cr-uid", "generation": 3},
			"status": jsonObj{"namespace": "opengpuaas", "conditions": conditions}})
	}
	return c
}

func (c *fakeCluster) get(t *testing.T, kind, ns, name string) jsonObj {
	t.Helper()
	i := c.Index(kind, ns, name)
	if i < 0 {
		t.Fatalf("no %s %s/%s", kind, ns, name)
	}
	return c.Objects[i]
}

// rights are the namespace/name of the Roles and RoleBindings of our name.
func (c *fakeCluster) rights() (out []string) {
	for _, o := range c.Objects {
		if str(o, "metadata", "name") == rightName {
			out = append(out, str(o, "kind")+" "+str(o, "metadata", "namespace"))
		}
	}
	return out
}

func (c *fakeCluster) drop(t *testing.T, kind, ns, name string) {
	t.Helper()
	c.get(t, kind, ns, name)
	i := c.Index(kind, ns, name)
	c.Objects = slices.Delete(c.Objects, i, i+1)
}

// grant puts the script's Role and RoleBinding for the DaemonSet target.
func (c *fakeCluster) grant(t *testing.T, target string) (role, binding jsonObj) {
	t.Helper()
	ns, name, _ := strings.Cut(target, "/")
	meta := fmt.Sprintf(`metadata: {namespace: %s, name: %s, labels: {app.kubernetes.io/part-of: opengpuaas, opengpuaas.io/plugin-reader: opengpuaas}}`, ns, rightName)
	role = yamlObj(t, `{kind: Role, `+meta+`, rules: [{apiGroups: [apps], resources: [daemonsets], verbs: [get], resourceNames: [`+name+`]}]}`)
	binding = yamlObj(t, `{kind: RoleBinding, `+meta+`, roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: `+rightName+`},
  subjects: [{kind: ServiceAccount, name: opengpuaas-controller, namespace: opengpuaas}]}`)
	c.Stamp(role, true)
	c.Stamp(binding, true)
	c.Objects = append(c.Objects, role, binding)
	return role, binding
}

func wantRun(t *testing.T, out string, code, wantCode int, wants ...string) {
	t.Helper()
	if code != wantCode {
		t.Errorf("exit %d, want %d", code, wantCode)
	}
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("the output lacks %q", w)
		}
	}
	if t.Failed() {
		t.Logf("output:\n%s", out)
	}
}

// TestGrantRights: on both routes, with and without the operator's own
// binding in the application namespace, --print shows the plugin it finds and
// writes nothing; without it, the script creates exactly one Role and one
// RoleBinding; again, it writes nothing; --remove takes both away.
func TestGrantRights(t *testing.T) {
	for _, tc := range []struct {
		name               string
		operator, adoption bool
	}{{"script", false, false}, {"operator", true, false}, {"operator and adoption", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, tc.operator)
			if tc.adoption {
				a := adoption(t)
				slices.Reverse(a[0]["rules"].([]any)) // the order does not matter
				c.Objects = append(c.Objects, a...)
			}
			out, code, writes := c.run(t, "grant-rights.sh", "--print", "opengpuaas")
			wantRun(t, out, code, 0, "Node rule for the GPU stack switch: present", "resourceNames: [\"dra-gpu\"]", "kind: RoleBinding", "Nothing was created")
			if len(writes) != 0 {
				t.Fatalf("written by --print: %q", writes)
			}

			out, code, writes = c.run(t, "grant-rights.sh", "opengpuaas")
			wantRun(t, out, code, 0, "resourceNames: [\"dra-gpu\"]")
			if len(writes) != 2 {
				t.Errorf("writes %q, want two creates", writes)
			}
			want := &fakeCluster{}
			role, binding := want.grant(t, rightTarget)
			for _, w := range []jsonObj{role, binding} {
				got := c.get(t, str(w, "kind"), "nvidia-dra", rightName)
				for _, key := range []string{"rules", "roleRef", "subjects"} {
					g, _ := json.Marshal(got[key])
					if e, _ := json.Marshal(w[key]); string(g) != string(e) {
						t.Errorf("%s %s: %s, want %s", str(w, "kind"), key, g, e)
					}
				}
			}
			for _, args := range [][]string{{"--daemonset", rightTarget, "opengpuaas"}, {"opengpuaas"}} {
				out, code, writes = c.run(t, "grant-rights.sh", args...)
				wantRun(t, out, code, 0, "already")
				if len(writes) != 0 {
					t.Errorf("a second run %q wrote %q", args, writes)
				}
			}
			out, code, writes = c.run(t, "grant-rights.sh", "--remove", "opengpuaas")
			wantRun(t, out, code, 0, "removed")
			if len(writes) != 2 || !strings.Contains(writes[0], "/rolebindings/") || !strings.Contains(writes[1], "/roles/") || len(c.rights()) != 0 {
				t.Errorf("removal: writes %q, left %q", writes, c.rights())
			}
			out, code, writes = c.run(t, "grant-rights.sh", "--remove", "opengpuaas")
			if wantRun(t, out, code, 0, "nothing to remove"); len(writes) != 0 {
				t.Errorf("nothing to remove, written: %q", writes)
			}
		})
	}
}

// adoption is what a cluster administrator gives the operator to look at the
// workloads of the application namespace.
func adoption(t *testing.T) []jsonObj {
	return []jsonObj{yamlObj(t, `{kind: Role, metadata: {name: opengpuaas-operator-adoption, namespace: opengpuaas}, rules: [
  {verbs: [list], apiGroups: [apps], resources: [deployments, replicasets, statefulsets, daemonsets]}, {verbs: [list], apiGroups: [batch], resources: [jobs, cronjobs]}]}`),
		yamlObj(t, `{kind: RoleBinding, metadata: {name: opengpuaas-operator-adoption, namespace: opengpuaas},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-operator-adoption},
  subjects: [{kind: ServiceAccount, name: opengpuaas-operator, namespace: some-operators}]}`)}
}

// TestGrantRightsSearch: without a name, the script gives the right only when
// exactly one DaemonSet is proven to be NVIDIA's (W30-DAEMONSET-FOUND-
// AUTOMATICALLY-01).
func TestGrantRightsSearch(t *testing.T) {
	const ns, pod = "nvidia-dra", "dra-gpu-abcde"
	again, _ := nvidiaPlugin(rightTarget, true)
	again.UID = "again"
	fail := func(on string) func(*testing.T, *fakeCluster) {
		return func(_ *testing.T, c *fakeCluster) { c.Rules = []fakeRule{{On: on, Do: "fail"}} }
	}
	given := "The controller may read the DaemonSet nvidia-dra/dra-gpu"
	for _, tc := range []struct {
		name  string
		spoil func(*testing.T, *fakeCluster)
		code  int
		want  []string
	}{
		{"two real ones", func(t *testing.T, c *fakeCluster) { c.addPlugin(t, "second-dra/dra", true) }, 3,
			[]string{"2 DaemonSets are proven", "--daemonset nvidia-dra/dra-gpu@dra-gpu-uid opengpuaas", "--daemonset second-dra/dra@dra-uid opengpuaas"}},
		{"policies unreadable", fail("get validatingadmissionpolicies"), 1, []string{"admission policies cannot be read"}},
		{"the DaemonSet is unreadable", fail("get daemonsets.apps"), 1, []string{"cannot be read"}},
		{"the review of ResourceSlices is unreadable", fail("can-i create resourceslices"), 1, []string{"does not say whether"}},
		{"a review of the namespace is unreadable", fail("daemonsets.apps -n nvidia-dra --as=system"), 1, []string{"does not say whether"}},
		{"a review of the logins is unreadable", fail("system:authenticated:oauth"), 1, []string{"does not say whether"}},
		{"every login may create pods everywhere", func(t *testing.T, c *fakeCluster) {
			c.mayCreate(t, "wide", "pods", "", "{kind: Group, name: 'system:authenticated'}")
		}, 3, []string{"0 DaemonSets are proven", "may create pods in nvidia-dra"}},
		// What does not stand against the proof.
		{"groups that do not matter", func(t *testing.T, c *fakeCluster) {
			c.get(t, "ClusterRoleBinding", "", "slices-nvidia-dra")["subjects"] = []any{jsonObj{"kind": "Group", "name": "system:serviceaccounts:nvidia-dra"}}
			c.mayCreate(t, "elsewhere", "pods", ns, "{kind: Group, name: 'system:serviceaccounts:team-a'}")
			c.mayCreate(t, "own", "daemonsets", ns, "{kind: ServiceAccount, name: plugin, namespace: nvidia-dra}")
			_, p := nvidiaPlugin(rightTarget, true)
			p.Name, p.Status.Phase = "dra-gpu-0", corev1.PodPending // beside the running one
			c.Objects = append([]jsonObj{toObj(t, "Pod", p)}, c.Objects...)
		}, 0, []string{given}},

		{"made again after it was shown", func(t *testing.T, c *fakeCluster) {
			c.Rules = []fakeRule{{On: "create -f", Do: "swap", Object: toObj(t, "DaemonSet", again)}}
		}, 1, []string{"made again", "taken back"}},
		{"made again before the first write", func(t *testing.T, c *fakeCluster) {
			c.Rules = []fakeRule{{On: "get daemonsets.apps", Do: "swap", Object: toObj(t, "DaemonSet", again)}}
		}, 1, []string{"made again"}},
		{"a broken-off run left the Role", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			c.drop(t, "RoleBinding", ns, rightName)
		}, 1, []string{"without its RoleBinding", removeCmd}},
		{"a stranger's binding waits for our Role", func(t *testing.T, c *fakeCluster) {
			c.Objects = append(c.Objects, yamlObj(t, `{kind: RoleBinding, metadata: {name: early, namespace: nvidia-dra},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: User, name: u}]}`))
		}, 1, []string{"early", "Nothing was changed"}},
		{"a user's binding for our account in his namespace", func(t *testing.T, c *fakeCluster) { c.userBinding(t, "team-a") }, 0,
			[]string{"left alone: RoleBinding \"zz\" in team-a", given}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			tc.spoil(t, c)
			before := c.rights()
			out, code, writes := c.run(t, "grant-rights.sh", "opengpuaas")
			wantRun(t, out, code, tc.code, tc.want...)
			if tc.code != 0 && len(writes) != 0 && !strings.Contains(out, "taken back") {
				t.Errorf("written: %q", writes)
			}
			if tc.code == 0 {
				before = []string{"Role nvidia-dra", "RoleBinding nvidia-dra"}
			}
			if got := c.rights(); strings.Join(got, ",") != strings.Join(before, ",") {
				t.Errorf("rights %q, want %q\n%s", got, before, out)
			}
		})
	}
}

// userBinding is a RoleBinding that a user makes for the controller's account
// in a namespace of his own.
func (c *fakeCluster) userBinding(t *testing.T, ns string) {
	t.Helper()
	c.Objects = append(c.Objects, yamlObj(t, `{kind: RoleBinding, metadata: {name: zz, namespace: `+ns+`},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: ServiceAccount, name: opengpuaas-controller, namespace: opengpuaas}]}`))
}

// TestGrantRightsUnproven: DaemonSets like NVIDIA's, each in its own
// namespace and each without one part of the proof. None is proven, and each
// is named with its reason; beside them the real one alone gets the right.
func TestGrantRightsUnproven(t *testing.T) {
	const (
		vap, vapb = "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"
		noPolicy  = "no admission policy on ResourceSlices"
		noPod     = "no running pod whose plugin container is privileged"
		passed    = "Passed over: "
	)
	type spoiler = func(t *testing.T, c *fakeCluster, ns string)
	spec := func(kind, key string, value any) spoiler {
		return func(t *testing.T, c *fakeCluster, ns string) {
			c.get(t, kind, "", "slices-"+ns)["spec"].(jsonObj)[key] = value
		}
	}
	// conditions replaces the policy's; ITSELF is the one the chart writes,
	// NS the namespace.
	conditions := func(expressions ...string) spoiler {
		return func(t *testing.T, c *fakeCluster, ns string) {
			list := []any{}
			for _, e := range expressions {
				list = append(list, jsonObj{"name": "c", "expression": strings.NewReplacer("ITSELF", `request.userInfo.username == "system:serviceaccount:`+ns+`:plugin"`, "NS", ns).Replace(e)})
			}
			spec(vap, "matchConditions", list)(t, c, ns)
		}
	}
	group := func(name, resource, verb string) spoiler {
		return func(t *testing.T, c *fakeCluster, ns string) {
			c.mayCreate(t, "wide", resource, ns, "{kind: Group, name: '"+strings.ReplaceAll(name, "NS", ns)+"'}")
			c.get(t, "Role", ns, "wide")["rules"].([]any)[0].(jsonObj)["verbs"] = []any{verb}
		}
	}
	meta := func(kind, name, key string, value any) spoiler {
		return func(t *testing.T, c *fakeCluster, ns string) {
			c.get(t, kind, ns, name)["metadata"].(jsonObj)[key] = value
		}
	}
	containers := func(t *testing.T, c *fakeCluster, ns string) (podSpec jsonObj, list []any) {
		podSpec = at(c.get(t, "Pod", ns, "dra-abcde"), "spec").(jsonObj)
		list = podSpec["containers"].([]any)
		delete(list[0].(jsonObj), "securityContext")
		return podSpec, list
	}
	rows := []struct {
		name  string
		spoil spoiler
		want  string
	}{
		{"no policy", func(t *testing.T, c *fakeCluster, ns string) { c.drop(t, vap, "", "slices-"+ns) }, noPolicy},
		{"no policy binding", func(t *testing.T, c *fakeCluster, ns string) { c.drop(t, vapb, "", "slices-"+ns) }, noPolicy},
		{"the policy only audits", spec(vapb, "validationActions", []any{"Audit"}), noPolicy},
		{"the policy binding is narrowed", spec(vapb, "matchResources", jsonObj{"namespaceSelector": jsonObj{"matchLabels": jsonObj{"a": "b"}}}), noPolicy},
		{"a binding of another policy", spec(vapb, "policyName", "other"), noPolicy},
		{"the policy ignores failures", spec(vap, "failurePolicy", "Ignore"), noPolicy},
		{"the policy is for another resource", spec(vap, "matchConstraints", jsonObj{"resourceRules": []any{jsonObj{"resources": []any{"pods"}}}}), noPolicy},
		{"the policy is being deleted", func(t *testing.T, c *fakeCluster, ns string) {
			c.get(t, vap, "", "slices-"+ns)["metadata"].(jsonObj)["deletionTimestamp"] = "2026-01-01T00:00:00Z"
		}, noPolicy},
		{"another account", conditions(`request.userInfo.username == "system:serviceaccount:NS:other"`), noPolicy},
		{"another namespace", conditions(`request.userInfo.username == "system:serviceaccount:team-a:plugin"`), noPolicy},
		{"two accounts", conditions(`ITSELF || request.userInfo.username == "u"`), noPolicy},
		{"two conditions", conditions("ITSELF", "true"), noPolicy},
		{"no condition", conditions(), noPolicy},
		{"negated", conditions("!(ITSELF)"), noPolicy},
		{"a trailing newline", conditions("ITSELF\n"), noPolicy},
		{"a forged line", conditions("x\nP a Fail [\"resourceslices\"] \"ITSELF\"\nB a Deny"), noPolicy},

		// Just before it in the list, a running pod with the same account.
		{"the pod is pending", func(t *testing.T, c *fakeCluster, ns string) {
			c.get(t, "Pod", ns, "dra-abcde")["status"].(jsonObj)["phase"] = "Pending"
			other := yamlObj(t, `{kind: Pod, metadata: {name: other, namespace: `+ns+`}, spec: {serviceAccountName: plugin, containers: []}, status: {phase: Running}}`)
			c.Objects = slices.Insert(c.Objects, c.Index("Pod", ns, "dra-abcde"), other)
		}, noPod},
		{"the pod is being deleted", meta("Pod", "dra-abcde", "deletionTimestamp", "2026-01-01T00:00:00Z"), noPod},
		{"not privileged", func(t *testing.T, c *fakeCluster, ns string) { containers(t, c, ns) }, noPod},
		{"only another container is privileged", func(t *testing.T, c *fakeCluster, ns string) {
			s, list := containers(t, c, ns)
			side := jsonObj{"name": "side", "securityContext": jsonObj{"privileged": true}}
			s["containers"] = append([]any{side}, append(list, side)...)
		}, noPod},
		{"the DaemonSet is being deleted", meta("DaemonSet", "dra", "deletionTimestamp", "2026-01-01T00:00:00Z"), passed},
		{"the pod is of an earlier DaemonSet", meta("DaemonSet", "dra", "uid", "again"), passed},

		{"the account may not create ResourceSlices", func(t *testing.T, c *fakeCluster, ns string) { c.drop(t, "ClusterRoleBinding", "", "slices-"+ns) }, "may not create ResourceSlices"},
		{"every login may create pods", group("system:authenticated", "pods", "create"), "may create pods in"},
		{"every OpenShift login may create DaemonSets", group("system:authenticated:oauth", "daemonsets", "create"), "may create daemonsets.apps in"},
		{"every ServiceAccount may create DaemonSets", group("system:serviceaccounts", "daemonsets", "create"), "may create daemonsets.apps in"},
		{"every account there may patch pods", group("system:serviceaccounts:NS", "pods", "patch"), "may patch pods in"},
		{"every account there may update DaemonSets", group("system:serviceaccounts:NS", "daemonsets", "update"), "may update daemonsets.apps in"},
		// A user's own, without a policy; its account may create ResourceSlices.
		{"a lookalike", func(t *testing.T, c *fakeCluster, ns string) {
			c.drop(t, vap, "", "slices-"+ns)
			c.drop(t, vapb, "", "slices-"+ns)
		}, noPolicy},
	}
	for name, real := range map[string]bool{"alone": false, "beside the real one": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			if !real {
				c.drop(t, "Pod", "nvidia-dra", "dra-gpu-abcde")
			}
			for i, row := range rows {
				ns := fmt.Sprintf("row-%d", i)
				c.addPlugin(t, ns+"/dra", true)
				row.spoil(t, c, ns)
			}
			out, code, writes := c.run(t, "grant-rights.sh", "opengpuaas")
			if real {
				wantRun(t, out, code, 0, "The controller may read the DaemonSet nvidia-dra/dra-gpu")
				if got := c.rights(); !slices.Equal(got, []string{"Role nvidia-dra", "RoleBinding nvidia-dra"}) {
					t.Errorf("rights %q", got)
				}
			} else if wantRun(t, out, code, 3, "Nothing was created: 0 DaemonSets are proven"); len(writes) != 0 {
				t.Errorf("written: %q", writes)
			}
			for i, row := range rows {
				ds := fmt.Sprintf("row-%d/dra", i)
				if row.want == passed {
					if !strings.Contains(out, passed+ds+"\n") {
						t.Errorf("%s: not passed over", row.name)
					}
					continue
				}
				_, reason, _ := strings.Cut(out, "GPU plugin found: "+ds+". ")
				_, reason, _ = strings.Cut(reason, "\n")
				reason, _, _ = strings.Cut(reason, "\n")
				if !strings.HasPrefix(reason, "  Not proven to be NVIDIA's: ") || !strings.Contains(reason, row.want) || !strings.Contains(reason, "--daemonset "+ds+"@dra-uid opengpuaas") {
					t.Errorf("%s: %q, want %q and the command", row.name, reason, row.want)
				}
			}
		})
	}
}

// TestGrantRightsTarget: what is no NVIDIA plugin, or not the one named, gets
// no right.
func TestGrantRightsTarget(t *testing.T) {
	named := []string{"--daemonset", rightTarget, "opengpuaas"}
	ds := func(t *testing.T, c *fakeCluster) jsonObj { return c.get(t, "DaemonSet", "nvidia-dra", "dra-gpu") }
	for _, tc := range []struct {
		name  string
		args  []string
		spoil func(*testing.T, *fakeCluster)
		code  int
		want  []string
	}{
		{"none found", []string{"opengpuaas"}, func(t *testing.T, c *fakeCluster) { c.drop(t, "Pod", "nvidia-dra", "dra-gpu-abcde") }, 3,
			[]string{"No pod of NVIDIA's GPU plugin", "Nothing was created"}},
		{"pods unreadable", []string{"opengpuaas"}, func(_ *testing.T, c *fakeCluster) { c.Rules = []fakeRule{{On: "get pods -A", Do: "fail"}} }, 1, nil},
		{"no such DaemonSet", []string{"--daemonset", "nvidia-dra/other", "opengpuaas"}, nil, 1, []string{"nvidia-dra/other does not exist"}},
		{"another driver", named, func(t *testing.T, c *fakeCluster) {
			at(ds(t, c), "spec", "template", "spec").(jsonObj)["containers"].([]any)[0].(jsonObj)["args"] = []any{"exec compute-domain-kubelet-plugin"}
		}, 1, []string{"does not run NVIDIA's GPU plugin"}},
		{"being deleted", named, func(t *testing.T, c *fakeCluster) {
			ds(t, c)["metadata"].(jsonObj)["deletionTimestamp"] = "2026-01-01T00:00:00Z"
		}, 1, []string{"being deleted"}},
		{"installed again since it was shown", []string{"--daemonset", rightTarget + "@old-uid", "opengpuaas"}, nil, 1, []string{"not the one"}},
		{"in the application namespace", []string{"--daemonset", "opengpuaas/dra-gpu", "opengpuaas"}, nil, 1, []string{"application namespace"}},
		{"unreadable", named, func(_ *testing.T, c *fakeCluster) { c.Rules = []fakeRule{{On: "get daemonset", Do: "fail"}} }, 1, []string{"cannot be read"}},
		{"replaced between the checks and the grant", named, func(t *testing.T, c *fakeCluster) {
			d, _ := nvidiaPlugin(rightTarget, true)
			d.UID = "again"
			c.Rules = []fakeRule{{On: "create -f", Do: "swap", Object: toObj(t, "DaemonSet", d)}}
		}, 1, []string{"not the one", "taken back"}},
		{"no name", []string{"--daemonset", "nvidia-dra", "opengpuaas"}, nil, 2, nil},
		{"a name that is none", []string{"--daemonset", "nvidia-dra/a\"b", "opengpuaas"}, nil, 2, nil},
		{"no namespace", nil, nil, 2, nil},
		{"remove takes no plugin", []string{"--remove", "--daemonset", rightTarget, "opengpuaas"}, nil, 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			if tc.spoil != nil {
				tc.spoil(t, c)
			}
			out, code, _ := c.run(t, "grant-rights.sh", tc.args...)
			if wantRun(t, out, code, tc.code, tc.want...); len(c.rights()) != 0 {
				t.Errorf("left: %q", c.rights())
			}
		})
	}
	t.Run("print before the installation", func(t *testing.T) {
		t.Parallel()
		c := &fakeCluster{}
		d, _ := nvidiaPlugin(rightTarget, false)
		c.Objects = append(c.Objects, toObj(t, "DaemonSet", d))
		out, code, writes := c.run(t, "grant-rights.sh", append([]string{"--print"}, named...)...)
		wantRun(t, out, code, 0, "Node rule for the GPU stack switch: MISSING", "is not installed yet")
		out, code, more := c.run(t, "grant-rights.sh", named...)
		if wantRun(t, out, code, 1, "is not installed yet"); len(writes)+len(more) != 0 {
			t.Errorf("written: %q %q", writes, more)
		}
	})
}

// TestGrantRightsProtected: each field the script requires of the installed
// product, broken before the first write or between the Role and the
// RoleBinding: named, and no right stays. The script names every fault, so
// one run holds a fault of each column; the number of lines it prints shows
// that each was seen, and nothing else.
func TestGrantRightsProtected(t *testing.T) {
	const ns, controller = "opengpuaas", "opengpuaas-controller"
	set := func(kind, in, name string, value any, keys ...string) func(*testing.T, *fakeCluster) {
		return func(t *testing.T, c *fakeCluster) {
			o := any(c.get(t, kind, in, name))
			for _, k := range keys[:len(keys)-1] {
				o = o.(jsonObj)[k]
			}
			if value == nil {
				delete(o.(jsonObj), keys[len(keys)-1])
				return
			}
			o.(jsonObj)[keys[len(keys)-1]] = value
		}
	}
	gone := func(kind, in, name string) func(*testing.T, *fakeCluster) {
		return func(t *testing.T, c *fakeCluster) { c.drop(t, kind, in, name) }
	}
	add := func(text string) func(*testing.T, *fakeCluster) {
		return func(t *testing.T, c *fakeCluster) { c.Objects = append(c.Objects, yamlObj(t, text)) }
	}
	conditions := func(key string, value any) func(*testing.T, *fakeCluster) {
		return func(t *testing.T, c *fakeCluster) {
			for _, o := range at(c.get(t, "OpenGPUaaS", "", "cluster"), "status", "conditions").([]any) {
				o.(jsonObj)[key] = value
			}
		}
	}
	fail := func(on string) func(*testing.T, *fakeCluster) {
		return func(_ *testing.T, c *fakeCluster) { c.Rules = append(c.Rules, fakeRule{On: on, Do: "fail"}) }
	}
	adoptionBut := func(change func(role, binding jsonObj)) func(*testing.T, *fakeCluster) {
		return func(t *testing.T, c *fakeCluster) {
			a := adoption(t)
			change(a[0], a[1])
			c.Objects = append(c.Objects, a...)
		}
	}
	const vap, vapb = "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"
	const pods, claims, assignments, quotas = "controller-restrictions-pods", "controller-restrictions-claims", "controller-restrictions-assignments", "controller-restrictions-quotas"
	type fault struct {
		name  string
		spoil func(*testing.T, *fakeCluster)
		want  []string // one per line the script prints
	}
	policy := func(name string) []string {
		return []string{"the ValidatingAdmissionPolicy " + name + " is not in force"}
	}
	binding := func(name string) []string {
		return []string{"the ValidatingAdmissionPolicyBinding " + name + " does not bind"}
	}
	foreign := func(name string) []string {
		return []string{"a RoleBinding of opengpuaas that is not the product's: \"" + name + "\""}
	}
	intruder := []string{"is not of the Deployment opengpuaas-controller: intruder"}
	account, theRole := []string{"the ServiceAccount opengpuaas-controller of opengpuaas does not exist, or is being deleted"}, []string{"the ClusterRoleBinding opengpuaas-controller does not bind"}
	another := []string{"the OpenGPUaaS cluster is being deleted, or is not the one"}
	none := []string{"the OpenGPUaaS cluster does not exist or cannot be read"}
	allConditions := []string{"is not NamespaceReady for", "is not PoliciesReady for", "is not RBACReady for", "is not WriteProtectionReady for", "is not Ready for"}
	columns := [][]fault{
		{{"P1 namespace being deleted", set("Namespace", "", ns, "now", "metadata", "deletionTimestamp"), []string{"the namespace opengpuaas is being deleted"}}},
		{{"P1 account gone", gone("ServiceAccount", ns, controller), account},
			{"P1 account being deleted", set("ServiceAccount", ns, controller, "now", "metadata", "deletionTimestamp"), account}},
		{{"P2 policy gone", gone(vap, "", pods), policy(pods)},
			{"P2 policy for another account", set(vap, "", pods, []any{jsonObj{"name": "controllerServiceAccount",
				"expression": `"system:serviceaccount:other:opengpuaas-controller"`}}, "spec", "variables"), policy(pods)}},
		{{"P2 policy ignores failures", set(vap, "", claims, "Ignore", "spec", "failurePolicy"), policy(claims)},
			{"P2 type check warns", set(vap, "", claims, jsonObj{"expressionWarnings": []any{jsonObj{"warning": "x"}}}, "status", "typeChecking"), policy(claims)}},
		{{"P2 policy not type-checked", set(vap, "", assignments, nil, "status", "typeChecking"), policy(assignments)}},
		{{"P2 type check of an older version", set(vap, "", quotas, 2, "metadata", "generation"), policy(quotas)}},
		{{"P2 binding gone", gone(vapb, "", pods), binding(pods)}},
		{{"P2 binding only audits", set(vapb, "", claims, []any{"Audit"}, "spec", "validationActions"), binding(claims)}},
		{{"P2 binding of another policy", set(vapb, "", assignments, "other", "spec", "policyName"), binding(assignments)}},
		{{"P2 binding narrowed", set(vapb, "", quotas, jsonObj{"namespaceSelector": jsonObj{"matchLabels": jsonObj{"a": "b"}}}, "spec", "matchResources"), binding(quotas)}},
		{{"P3 another subject", func(t *testing.T, c *fakeCluster) {
			b := c.get(t, "ClusterRoleBinding", "", controller)
			b["subjects"] = append(b["subjects"].([]any), jsonObj{"kind": "Group", "name": "x"})
		}, theRole},
			{"P3 another role", set("ClusterRoleBinding", "", controller, "view", "roleRef", "name"), theRole},
			{"P3 gone", gone("ClusterRoleBinding", "", controller), theRole}},
		{{"P4 foreign RoleBinding", add(`{kind: RoleBinding, metadata: {name: team-edit, namespace: opengpuaas},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: edit}, subjects: [{kind: User, name: u}]}`), foreign("team-edit")}},
		{{"P4 product binding with another subject", set("RoleBinding", ns, "opengpuaas-controller-billing",
			[]any{jsonObj{"kind": "User", "name": "u"}}, "subjects"), foreign("opengpuaas-controller-billing")}},
		{{"P4 adoption binding that does more", adoptionBut(func(role, _ jsonObj) {
			role["rules"].([]any)[0].(jsonObj)["verbs"] = []any{"list", "delete"}
		}), foreign("opengpuaas-operator-adoption")},
			{"P4 adoption binding for another account", adoptionBut(func(_, binding jsonObj) {
				binding["subjects"].([]any)[0].(jsonObj)["name"] = "somebody"
			}), foreign("opengpuaas-operator-adoption")},
			{"P4 adoption Role that lists Secrets", adoptionBut(func(role, _ jsonObj) {
				role["rules"].([]any)[0] = jsonObj{"apiGroups": []any{""}, "resources": []any{"secrets"}, "verbs": []any{"list"}}
			}), foreign("opengpuaas-operator-adoption")},
			{"P4 adoption Role with one more kind", adoptionBut(func(role, _ jsonObj) {
				o := role["rules"].([]any)[0].(jsonObj)
				o["resources"] = append(o["resources"].([]any), "controllerrevisions")
			}), foreign("opengpuaas-operator-adoption")},
			{"P4 adoption Role with one kind twice", adoptionBut(func(role, _ jsonObj) {
				role["rules"].([]any)[1].(jsonObj)["resources"] = []any{"jobs", "jobs"}
			}), foreign("opengpuaas-operator-adoption")},
			{"P4 adoption Role with a third rule", adoptionBut(func(role, _ jsonObj) {
				role["rules"] = append(role["rules"].([]any), jsonObj{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"list"}})
			}), foreign("opengpuaas-operator-adoption")},
			{"P4 adoption Role for one name", adoptionBut(func(role, _ jsonObj) {
				role["rules"].([]any)[1].(jsonObj)["resourceNames"] = []any{"x"}
			}), foreign("opengpuaas-operator-adoption")}},
		{{"P4 pod by hand", add(`{kind: Pod, metadata: {name: intruder, namespace: opengpuaas, uid: pod-3}, spec: {serviceAccountName: opengpuaas-controller, containers: []}}`), intruder},
			{"P4 pod of another ReplicaSet", add(`{kind: Pod, metadata: {name: intruder, namespace: opengpuaas, uid: pod-3,
  ownerReferences: [{apiVersion: apps/v1, kind: ReplicaSet, name: controller-1, uid: rs-2, controller: true}]}, spec: {serviceAccountName: opengpuaas-controller, containers: []}}`), intruder},
			{"P4 workloads unreadable", fail("get deployments"), []string{"the pods and Deployments of opengpuaas cannot be read"}}},
		{{"P5 no OpenGPUaaS", gone("OpenGPUaaS", "", "cluster"), none},
			{"P5 unreadable", fail("get opengpuaas"), none},
			{"P5 being deleted", set("OpenGPUaaS", "", "cluster", "now", "metadata", "deletionTimestamp"), another},
			{"P5 another namespace", set("OpenGPUaaS", "", "cluster", "other", "status", "namespace"), another},
			{"P5 not its marker", set("OpenGPUaaS", "", "cluster", "again", "metadata", "uid"), another},
			{"P5 no marker", set("Namespace", "", ns, nil, "metadata", "annotations"), another},
			{"P5 the marker alone means the operator", func(t *testing.T, c *fakeCluster) {
				set("Namespace", "", ns, nil, "metadata", "labels")(t, c)
				c.drop(t, "OpenGPUaaS", "", "cluster")
			}, none},
			{"P5 no condition", conditions("status", "False"), allConditions},
			{"P5 old conditions", conditions("observedGeneration", 2), allConditions}},
	}
	// What ends the check early, or hides others, runs alone.
	runs := [][]fault{
		{{"P1 namespace gone", gone("Namespace", "", ns), []string{"OpenGPUaaS is not installed yet"}}},
		{{"P1 namespace unreadable", fail("get namespace"), []string{"the namespace opengpuaas cannot be read"}}},
		{{"P2 unreadable", fail("get validatingadmissionpolicies"), slices.Concat([]string{"the admission policies cannot be read"}, policy(pods), policy(claims), policy(assignments), policy(quotas),
			binding(pods), binding(claims), binding(assignments), binding(quotas))}},
	}
	for row, more := 0, true; more; row++ {
		var run []fault
		for _, column := range columns {
			if row < len(column) {
				run = append(run, column[row])
			}
		}
		if more = len(run) > 0; more {
			runs = append(runs, run)
		}
	}
	for _, run := range runs {
		t.Run(run[len(run)-1].name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, true)
			var want []string
			for _, f := range run {
				t.Log(f.name)
				f.spoil(t, c)
				want = append(want, f.want...)
			}
			out, code, writes := c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
			if wantRun(t, out, code, 1, want...); len(writes) != 0 {
				t.Errorf("written: %q", writes)
			}
			_, bad, _ := strings.Cut(out, "Not to be given yet:\n")
			if n := strings.Count("\n"+bad, "\n  "); n != len(want) {
				t.Errorf("%d faults named, want %d:\n%s", n, len(want), bad)
			}
		})
	}
	// Between the Role and the RoleBinding.
	for _, tc := range []struct {
		name string
		rule fakeRule
	}{
		{"a foreign RoleBinding appears", fakeRule{Do: "add", Object: yamlObj(t, `{kind: RoleBinding, metadata: {name: late, namespace: opengpuaas},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: edit}, subjects: [{kind: User, name: u}]}`)}},
		{"the account is made again", fakeRule{Do: "swap", Object: yamlObj(t, `{kind: ServiceAccount, metadata: {name: opengpuaas-controller, namespace: opengpuaas, uid: again}}`)}},
		{"a binding of our Role for somebody else", fakeRule{Do: "add", Object: yamlObj(t, `{kind: RoleBinding, metadata: {name: decoy, namespace: nvidia-dra},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: User, name: u}]}`)}},
	} {
		t.Run("late: "+tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			tc.rule.On = "create -f"
			c.Rules = []fakeRule{tc.rule}
			out, code, writes := c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
			if wantRun(t, out, code, 1, "taken back"); len(c.rights()) != 0 || len(writes) != 2 {
				t.Errorf("left %q, writes %q, want the Role made and deleted", c.rights(), writes)
			}
		})
	}
	t.Run("late: a stranger's binding of our Role comes with our own", func(t *testing.T) {
		t.Parallel()
		c := installedCluster(t, false)
		c.Rules = []fakeRule{{On: "create -f", Do: "add", Skip: 1, Object: yamlObj(t, `{kind: RoleBinding, metadata: {name: decoy, namespace: nvidia-dra},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: User, name: u}]}`)}}
		out, code, _ := c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
		if wantRun(t, out, code, 1, "decoy", "taken back"); len(c.rights()) != 0 || strings.Contains(out, "Nothing was changed") {
			t.Errorf("left %q, or says that nothing was changed:\n%s", c.rights(), out)
		}
	})
}

// TestGrantRightsCopy: an exact copy in a user's namespace. Made beforehand it
// does not count as the right on NVIDIA's DaemonSet; made between our Role
// and our RoleBinding, the run takes back its own pair, not the copy. --remove
// takes both away.
func TestGrantRightsCopy(t *testing.T) {
	copied := &fakeCluster{}
	role, binding := copied.grant(t, "aaa/decoy")
	for name, late := range map[string]bool{"before": false, "late": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			want := []string{"team-a/decoy", removeCmd}
			if late { // the cluster lists the copy first
				empty := func(kind string) jsonObj {
					return yamlObj(t, `{kind: `+kind+`, metadata: {name: opengpuaas-plugin-reader, namespace: aaa}, rules: [], roleRef: {}, subjects: []}`)
				}
				c.Objects = append([]jsonObj{empty("Role"), empty("RoleBinding")}, c.Objects...)
				c.Rules = []fakeRule{{On: "create -f", Do: "swap", Object: role, Skip: 1}, {On: "create -f", Do: "swap", Object: binding, Skip: 1}}
				want = []string{"aaa/decoy", "taken back"}
			} else {
				c.grant(t, "team-a/decoy")
			}
			out, code, _ := c.run(t, "grant-rights.sh", "opengpuaas")
			wantRun(t, out, code, 1, want...)
			if c.Index("RoleBinding", "nvidia-dra", rightName) >= 0 || c.Index("Role", "nvidia-dra", rightName) >= 0 {
				t.Errorf("exit 1 and %q", c.rights())
			}
			c.Rules = nil
			c.grant(t, rightTarget)
			out, code, _ = c.run(t, "grant-rights.sh", "--remove", "opengpuaas")
			if wantRun(t, out, code, 0); len(c.rights()) != 0 {
				t.Errorf("--remove left %q", c.rights())
			}
		})
	}
}

// TestGrantRightsLeaveOthers: --remove --leave-others passes over what a user
// made for the controller's account, names it and keeps it, but only once our
// own right is proven gone, and only outside the namespaces that matter.
// Without the option it always refuses.
func TestGrantRightsLeaveOthers(t *testing.T) {
	wide := func(t *testing.T, c *fakeCluster) { // the controller keeps the right on our DaemonSet
		c.Objects = append(c.Objects, yamlObj(t, `{kind: Role, metadata: {name: wide, namespace: nvidia-dra}, rules: [{apiGroups: [apps], resources: [daemonsets], verbs: [get]}]}`),
			yamlObj(t, `{kind: RoleBinding, metadata: {name: wide, namespace: nvidia-dra},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: wide}, subjects: [{kind: Group, name: 'system:serviceaccounts'}]}`))
	}
	for _, tc := range []struct {
		name  string
		where string // the namespace of the user's binding
		spoil func(*testing.T, *fakeCluster)
		code  int
	}{
		{"a user's own namespace", "team-a", nil, 0},
		{"no right of ours was there", "team-a", func(t *testing.T, c *fakeCluster) {
			c.drop(t, "Role", "nvidia-dra", rightName)
			c.drop(t, "RoleBinding", "nvidia-dra", rightName)
		}, 0},
		{"the driver's namespace", "nvidia-dra", nil, 1},
		{"the driver's namespace, the right gone before", "nvidia-dra", func(t *testing.T, c *fakeCluster) {
			c.drop(t, "Role", "nvidia-dra", rightName)
			c.drop(t, "RoleBinding", "nvidia-dra", rightName)
		}, 1},
		{"a former driver namespace, no plugin there now", "old-dra", func(t *testing.T, c *fakeCluster) {
			c.grant(t, "old-dra/dra-gpu")
			c.drop(t, "Role", "old-dra", rightName) // with it, his binding gives the right and the proof fails first
		}, 1},
		{"the application namespace", "opengpuaas", nil, 1},
		{"ours is not proven gone", "team-a", wide, 1},
		{"no answer about ours", "team-a", func(_ *testing.T, c *fakeCluster) { c.Rules = []fakeRule{{On: "auth can-i", Do: "fail"}} }, 1},
		{"the pods are unreadable", "team-a", func(_ *testing.T, c *fakeCluster) { c.Rules = []fakeRule{{On: "get pods -A", Do: "fail"}} }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			c.grant(t, rightTarget)
			c.userBinding(t, tc.where)
			if tc.spoil != nil {
				tc.spoil(t, c)
			}
			out, code, _ := c.run(t, "grant-rights.sh", "--remove", "--leave-others", "opengpuaas")
			wantRun(t, out, code, tc.code, "RoleBinding \"zz\" in "+tc.where)
			c.get(t, "RoleBinding", tc.where, "zz")
			if tc.code == 0 {
				wantRun(t, out, code, 0, "WARNING: left as it is", "whoever makes the account again")
				if len(c.rights()) != 0 {
					t.Errorf("ours is left: %q", c.rights())
				}
				out, code, _ = c.run(t, "grant-rights.sh", "--remove", "opengpuaas")
				wantRun(t, out, code, 1, "RoleBinding \"zz\" in "+tc.where)
			} else if strings.Contains(out, "WARNING: left as it is") {
				t.Errorf("passed over:\n%s", out)
			}
		})
	}
	out, code, _ := (&fakeCluster{}).run(t, "grant-rights.sh", "--leave-others", "opengpuaas")
	wantRun(t, out, code, 2)
}

// TestGrantRightsQuotes: free text of the cluster, an owner's kind, makes no
// line of its own and reaches no terminal raw.
func TestGrantRightsQuotes(t *testing.T) {
	c := installedCluster(t, false)
	c.Objects = append(c.Objects, yamlObj(t, `{kind: Pod, metadata: {name: p, namespace: opengpuaas, uid: u,
  ownerReferences: [{apiVersion: v1, kind: "K\nPod \u001b[2Jforged x opengpuaas-controller y", name: n, uid: z, controller: true}]}, spec: {serviceAccountName: other, containers: []}}`))
	out, code, _ := c.run(t, "grant-rights.sh", "--print", "opengpuaas")
	if wantRun(t, out, code, 0); strings.Contains(out, "\x1b") || strings.Contains(out, "Not to be given yet") {
		t.Errorf("a pod's owner forged a line:\n%q", out)
	}
}

// TestGrantRightsFound: what is there already. Anything in the target's
// namespace, or that serves our account, and is not exactly the right asked
// for stops the script, which names it and changes nothing; nothing moves by
// itself. --remove takes away what the script creates, wherever it is, and
// then names the rest. What serves somebody else, or nobody, stops nothing.
func TestGrantRightsFound(t *testing.T) {
	change := func(t *testing.T, c *fakeCluster, kind string, f func(jsonObj)) {
		f(c.get(t, kind, "nvidia-dra", rightName))
	}
	for _, tc := range []struct {
		name  string
		spoil func(*testing.T, *fakeCluster)
		want  string
		// left are our Roles and RoleBindings after --remove, and whether it
		// names something that stays: then it exits 1.
		left  int
		names bool
		// elsewhere: a stranger's, in a namespace where it does not stop the grant.
		elsewhere bool
	}{
		{"for another DaemonSet", func(t *testing.T, c *fakeCluster) { c.grant(t, "nvidia-dra/old") }, "nvidia-dra/old", 0, false, false},
		{"in another namespace", func(t *testing.T, c *fakeCluster) { c.grant(t, "old-dra/dra-gpu") }, "old-dra/dra-gpu", 0, false, false},
		{"a Role without its RoleBinding", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			c.drop(t, "RoleBinding", "nvidia-dra", rightName)
		}, "without", 0, false, false},
		{"a RoleBinding without its Role", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			c.drop(t, "Role", "nvidia-dra", rightName)
		}, "RoleBinding", 0, false, false},
		{"two", func(t *testing.T, c *fakeCluster) { c.grant(t, rightTarget); c.grant(t, "old-dra/dra-gpu") }, "old-dra", 0, false, false},
		{"another verb", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			change(t, c, "Role", func(o jsonObj) { o["rules"].([]any)[0].(jsonObj)["verbs"] = []any{"get", "patch"} })
		}, "nvidia-dra", 1, true, false},
		{"every DaemonSet", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			change(t, c, "Role", func(o jsonObj) { delete(o["rules"].([]any)[0].(jsonObj), "resourceNames") })
		}, "nvidia-dra", 1, true, false},
		{"another subject too", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			change(t, c, "RoleBinding", func(o jsonObj) { o["subjects"] = append(o["subjects"].([]any), jsonObj{"kind": "User", "name": "u"}) })
		}, "nvidia-dra", 2, true, false},
		{"another role", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			change(t, c, "RoleBinding", func(o jsonObj) { o["roleRef"].(jsonObj)["name"] = "admin" })
		}, "nvidia-dra", 1, true, false},
		{"a lost label", func(t *testing.T, c *fakeCluster) {
			c.grant(t, rightTarget)
			change(t, c, "Role", func(o jsonObj) { delete(at(o, "metadata", "labels").(jsonObj), "opengpuaas.io/plugin-reader") })
		}, "nvidia-dra", 1, true, false},
		{"a second binding of another name to our Role", func(t *testing.T, c *fakeCluster) {
			_, b := c.grant(t, rightTarget)
			c.Objects = append(c.Objects, jsonObj{"kind": "RoleBinding", "metadata": jsonObj{"namespace": "nvidia-dra", "name": "second"}, "roleRef": b["roleRef"],
				"subjects": []any{jsonObj{"kind": "User", "name": "u"}}})
		}, "second", 0, false, false},
		{"waiting for our Role, for our account by its group", func(t *testing.T, c *fakeCluster) {
			c.Objects = append(c.Objects, yamlObj(t, `{kind: RoleBinding, metadata: {name: early, namespace: other},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: Group, name: 'system:serviceaccounts:opengpuaas'}]}`))
		}, "early", 0, true, true},
		{"for our account by its user name", func(t *testing.T, c *fakeCluster) {
			c.Objects = append(c.Objects, yamlObj(t, `{kind: RoleBinding, metadata: {name: early, namespace: other},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: User, name: 'system:serviceaccount:opengpuaas:opengpuaas-controller'}]}`))
		}, "early", 0, true, true},
		{"for every signed-in account", func(t *testing.T, c *fakeCluster) {
			c.Objects = append(c.Objects, yamlObj(t, `{kind: RoleBinding, metadata: {name: early, namespace: other},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: Group, name: 'system:authenticated'}]}`))
		}, "early", 0, true, true},
		{"for every ServiceAccount", func(t *testing.T, c *fakeCluster) {
			c.Objects = append(c.Objects, yamlObj(t, `{kind: RoleBinding, metadata: {name: early, namespace: other},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: Group, name: 'system:serviceaccounts'}]}`))
		}, "early", 0, true, true},
		{"unreadable", func(_ *testing.T, c *fakeCluster) { c.Rules = []fakeRule{{On: "rolebindings.rbac", Do: "fail"}} }, "", 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			tc.spoil(t, c)
			if !tc.elsewhere {
				out, code, writes := c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
				if wantRun(t, out, code, 1, tc.want, removeCmd); len(writes) != 0 {
					t.Errorf("written: %q", writes)
				}
			}
			out, code, _ := c.run(t, "grant-rights.sh", "--remove", "opengpuaas")
			if len(c.rights()) != tc.left {
				t.Errorf("--remove left %q, want %d", c.rights(), tc.left)
			}
			if tc.names {
				wantRun(t, out, code, 1, tc.want)
				return
			}
			wantRun(t, out, code, 0)
		})
	}
	t.Run("somebody else's", func(t *testing.T) {
		t.Parallel()
		c := installedCluster(t, false)
		c.Objects = append(c.Objects, yamlObj(t, `{kind: Role, metadata: {name: opengpuaas-plugin-reader, namespace: team-a}, rules: []}`),
			yamlObj(t, `{kind: Role, metadata: {name: x, namespace: team-b, labels: {opengpuaas.io/plugin-reader: opengpuaas}}, rules: []}`),
			yamlObj(t, `{kind: RoleBinding, metadata: {name: "odd\nname", namespace: team-a},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: opengpuaas-plugin-reader}, subjects: [{kind: ServiceAccount, name: opengpuaas-controller, namespace: team-a}]}`))
		out, code, _ := c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
		wantRun(t, out, code, 0, "team-a", "team-b", "left alone")
		out, code, _ = c.run(t, "grant-rights.sh", "--remove", "opengpuaas")
		if wantRun(t, out, code, 0, "team-a"); len(c.rights()) != 1 {
			t.Errorf("left: %q, want the Role of team-a only", c.rights())
		}
	})
}

// TestGrantRightsBrokenOff: the API goes away after each write of a creation
// and of a removal. The Role stays until the right is proven gone, so
// --remove finishes, and the creation then works.
func TestGrantRightsBrokenOff(t *testing.T) {
	for _, tc := range []struct {
		name, after string
		granted     bool // the right exists before the run
		skip, left  int  // calls let through before; objects of ours after the run
	}{
		{"after the Role", "create -f", false, 0, 1},
		{"after the RoleBinding", "create -f", false, 1, 2},
		{"after the RoleBinding's deletion", "/rolebindings/", true, 0, 1},
		{"after the Role's deletion", "/roles/", true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			args := []string{"--daemonset", rightTarget, "opengpuaas"}
			if tc.granted {
				c.grant(t, rightTarget)
				args = []string{"--remove", "opengpuaas"}
			}
			c.Rules = []fakeRule{{On: tc.after, Do: "dead", Skip: tc.skip}}
			out, code, _ := c.run(t, "grant-rights.sh", args...)
			if wantRun(t, out, code, 1, removeCmd); len(c.rights()) != tc.left {
				t.Fatalf("left %q, want %d", c.rights(), tc.left)
			}
			c.Dead, c.Rules = false, nil
			if tc.left == 1 { // never taken over
				out, code, writes := c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
				if wantRun(t, out, code, 1, removeCmd); len(writes) != 0 {
					t.Errorf("written: %q", writes)
				}
			}
			out, code, _ = c.run(t, "grant-rights.sh", "--remove", "opengpuaas")
			if wantRun(t, out, code, 0); len(c.rights()) != 0 {
				t.Errorf("--remove left %q", c.rights())
			}
			out, code, _ = c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
			if wantRun(t, out, code, 0); len(c.rights()) != 2 {
				t.Errorf("created %q", c.rights())
			}
		})
	}
}

// TestGrantRightsProof: the Role is deleted only after the API said three
// times that the controller may no longer read the DaemonSet, and only as it
// was read. A creation that must be undone goes the same way.
func TestGrantRightsProof(t *testing.T) {
	other := yamlObj(t, `{kind: RoleBinding, metadata: {name: wide, namespace: nvidia-dra},
  roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: wide}, subjects: [{kind: Group, name: 'system:serviceaccounts'}]}`)
	wide := yamlObj(t, `{kind: Role, metadata: {name: wide, namespace: nvidia-dra}, rules: [{apiGroups: [apps], resources: [daemonsets], verbs: [get]}]}`)
	for _, tc := range []struct {
		name  string
		rules []fakeRule
		also  []jsonObj
		left  int
	}{
		{"another grant, by a group", nil, []jsonObj{other, wide}, 1},
		{"an error", []fakeRule{{On: "auth can-i", Do: "fail"}}, nil, 1},
		{"no answer", []fakeRule{{On: "auth can-i", Do: "answer"}}, nil, 1},
		{"an odd answer", []fakeRule{{On: "auth can-i", Do: "answer", Text: "nope\n"}}, nil, 1},
		{"an error after two denials", []fakeRule{{On: "auth can-i", Do: "fail", Skip: 2}}, nil, 1},
		{"the RoleBinding changed since it was read", []fakeRule{{On: "/rolebindings/", Do: "touch"}}, nil, 2},
		{"the Role changed since it was read", []fakeRule{{On: "/roles/", Do: "touch"}}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := installedCluster(t, false)
			c.grant(t, rightTarget)
			c.Objects = append(c.Objects, tc.also...)
			c.Rules = tc.rules
			out, code, _ := c.run(t, "grant-rights.sh", "--remove", "opengpuaas")
			if wantRun(t, out, code, 1, removeCmd); len(c.rights()) != tc.left || !slices.Contains(c.rights(), "Role nvidia-dra") {
				t.Errorf("left %q, want %d with the Role", c.rights(), tc.left)
			}
		})
	}
	t.Run("undone creation", func(t *testing.T) {
		t.Parallel()
		c := installedCluster(t, false)
		c.Objects = append(c.Objects, other, wide)
		// The account is made again after the Role, so the creation is undone;
		// the other grant still gives the right, so the Role stays.
		c.Rules = []fakeRule{{On: "create -f", Do: "swap", Object: yamlObj(t, `{kind: ServiceAccount, metadata: {name: opengpuaas-controller, namespace: opengpuaas, uid: again}}`)}}
		out, code, _ := c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
		if wantRun(t, out, code, 1, removeCmd); !slices.Equal(c.rights(), []string{"Role nvidia-dra"}) {
			t.Errorf("left %q, want the Role", c.rights())
		}
	})
	t.Run("undone after the RoleBinding", func(t *testing.T) {
		t.Parallel()
		c := installedCluster(t, false)
		c.Rules = []fakeRule{{On: "auth can-i", Do: "answer", Text: "no\n"}} // the new right never comes into force
		out, code, writes := c.run(t, "grant-rights.sh", "--daemonset", rightTarget, "opengpuaas")
		if wantRun(t, out, code, 1, "taken back"); len(c.rights()) != 0 || len(writes) != 4 || !strings.Contains(writes[2], "/rolebindings/") {
			t.Errorf("left %q, writes %q", c.rights(), writes)
		}
	})
}

// TestGrantRightsParity holds the script's rules, one run over many pods, to
// the Go rules inventory.DRAPlugins and inventory.StaysOff.
func TestGrantRightsParity(t *testing.T) {
	type change func(*appsv1.DaemonSet, *corev1.Pod)
	spec := func(f func(*corev1.PodSpec)) change {
		return func(d *appsv1.DaemonSet, p *corev1.Pod) { f(&d.Spec.Template.Spec); f(&p.Spec) }
	}
	args := func(command, args []string) change {
		return spec(func(s *corev1.PodSpec) { s.Containers[0].Command, s.Containers[0].Args = command, args })
	}
	term := func(exprs ...corev1.NodeSelectorRequirement) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: exprs}
	}
	terms := func(terms ...corev1.NodeSelectorTerm) change {
		return spec(func(s *corev1.PodSpec) {
			s.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms}}}
		})
	}
	req := func(key string, op corev1.NodeSelectorOperator, values ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: key, Operator: op, Values: values}
	}
	const stack = "opengpuaas.io/gpu-stack"
	off := term(req(stack, corev1.NodeSelectorOpNotIn, "x", "whole"), req("zone", corev1.NodeSelectorOpIn, "a"))
	changes := map[string]change{
		"as-is":           func(*appsv1.DaemonSet, *corev1.Pod) {},
		"by-path":         args([]string{"/usr/bin/gpu-kubelet-plugin"}, nil),
		"by-path-slashes": args([]string{"/usr/bin/gpu-kubelet-plugin//"}, nil),
		"in-lines":        args([]string{"bash", "-c"}, []string{"if [ \"$A\" = \"b\" ]; then\n\tx '\\1'\nfi\ngpu-kubelet-plugin -v $(V)"}),
		"wide-space":      args(nil, []string{"exec\u00a0gpu-kubelet-plugin\u2003-v"}),
		"backslash-n":     args(nil, []string{`x\ngpu-kubelet-plugin`}),
		"backslashes":     args(nil, []string{"x\\\ngpu-kubelet-plugin"}),
		"quoted":          args(nil, []string{`"gpu-kubelet-plugin"`}),
		"longer":          args([]string{"/bin/gpu-kubelet-plugin.sh"}, nil),
		"prefix":          args([]string{"my-gpu-kubelet-plugin"}, nil),
		"directory":       args([]string{"/gpu-kubelet-plugin/run"}, nil),
		"other-program":   args([]string{"compute-domain-kubelet-plugin"}, nil),
		"by-env": spec(func(s *corev1.PodSpec) {
			s.Containers[0].Args, s.Containers[0].Env = nil, []corev1.EnvVar{{Name: "DRIVER_NAME", Value: inventory.NVIDIADriver}}
		}),
		"by-env-from": spec(func(s *corev1.PodSpec) {
			s.Containers[0].Args, s.Containers[0].Env = nil, []corev1.EnvVar{{Name: "DRIVER_NAME", ValueFrom: &corev1.EnvVarSource{}}}
		}),
		"other-env": spec(func(s *corev1.PodSpec) {
			s.Containers[0].Args, s.Containers[0].Env = nil, []corev1.EnvVar{{Name: "DRIVER_NAME", Value: "gpu-a.example.com"}, {Name: "X", Value: inventory.NVIDIADriver}}
		}),
		"no-hostpath": spec(func(s *corev1.PodSpec) {
			s.Volumes[0].VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
		}),
		"not-mounted": spec(func(s *corev1.PodSpec) { s.Containers[0].VolumeMounts = nil }),
		"mounted-in-another": spec(func(s *corev1.PodSpec) {
			s.Containers = append(s.Containers, corev1.Container{Name: "side", VolumeMounts: s.Containers[0].VolumeMounts})
			s.Containers[0].VolumeMounts = nil
		}),
		"second-container": spec(func(s *corev1.PodSpec) { s.Containers = append([]corev1.Container{{Name: "side"}}, s.Containers...) }),
		"init-container": spec(func(s *corev1.PodSpec) {
			s.InitContainers, s.Containers = s.Containers, []corev1.Container{{Name: "c"}}
		}),
		"replicaset":     func(_ *appsv1.DaemonSet, p *corev1.Pod) { p.OwnerReferences[0].Kind = "ReplicaSet" },
		"other-api":      func(_ *appsv1.DaemonSet, p *corev1.Pod) { p.OwnerReferences[0].APIVersion = "example.com/v1" },
		"not-controlled": func(_ *appsv1.DaemonSet, p *corev1.Pod) { p.OwnerReferences[0].Controller = nil },
		"no-owner":       func(_ *appsv1.DaemonSet, p *corev1.Pod) { p.OwnerReferences = nil },

		"rule-none":        spec(func(s *corev1.PodSpec) { s.Affinity = nil }),
		"rule-other":       spec(func(s *corev1.PodSpec) { s.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}} }),
		"rule-preferred":   spec(func(s *corev1.PodSpec) { s.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = nil }),
		"rule-no-term":     terms(),
		"rule-empty-term":  terms(term()),
		"rule-every-term":  terms(off, term(req(stack, corev1.NodeSelectorOpDoesNotExist))),
		"rule-first-only":  terms(off, term(req("zone", corev1.NodeSelectorOpIn, "a"))),
		"rule-last-only":   terms(term(req("zone", corev1.NodeSelectorOpIn, "a")), off),
		"rule-other-value": terms(term(req(stack, corev1.NodeSelectorOpNotIn, "mig"))),
		"rule-in":          terms(term(req(stack, corev1.NodeSelectorOpIn, "whole"))),
		"rule-exists":      terms(term(req(stack, corev1.NodeSelectorOpExists))),
		"rule-other-key":   terms(term(req("a", corev1.NodeSelectorOpNotIn, "whole"))),
		"rule-field":       terms(corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{req(stack, corev1.NodeSelectorOpNotIn, "whole")}}),
	}
	c := &fakeCluster{}
	var pods []corev1.Pod
	rule := map[string]bool{}
	for name, f := range changes {
		d, p := nvidiaPlugin("dra/"+name, true)
		f(&d, &p)
		c.Objects = append(c.Objects, toObj(t, "DaemonSet", d), toObj(t, "Pod", p), toObj(t, "Pod", p))
		pods, rule[name] = append(pods, p), inventory.StaysOff(&d)
	}
	const found = "GPU plugin found: "
	out, code, _ := c.run(t, "grant-rights.sh", "opengpuaas")
	wantRun(t, out, code, 3)
	var got, want []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, found) {
			l, _, _ = strings.Cut(l, " (docs/")
			got = append(got, l)
		}
	}
	for _, o := range inventory.DRAPlugins(pods, []string{inventory.NVIDIADriver})[inventory.NVIDIADriver] {
		want = append(want, found+"dra/"+o.Name+". Node rule for the GPU stack switch: "+map[bool]string{true: "present", false: "MISSING"}[rule[o.Name]])
		if cmd := "--daemonset dra/" + o.Name + "@" + string(o.UID) + " opengpuaas"; !strings.Contains(out, cmd) {
			t.Errorf("no command with %q", cmd)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if len(want) < 15 || !slices.Equal(got, want) {
		t.Errorf("the script found\n%s\nthe Go rule\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
