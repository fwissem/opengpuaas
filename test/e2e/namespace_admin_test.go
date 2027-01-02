//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	maxDurationAnnotation = "opengpuaas.io/max-duration"
	// projectImmutable is what the OpenShift Project API answers to a change
	// of a namespace's labels or annotations (other than the display name and
	// description) made through a Project.
	projectImmutable = "field is immutable, try updating the namespace"
)

// refusal is how a request must be refused: with the status reason (Forbidden
// or Invalid) and a message containing every one of messages. An RBAC refusal
// names no admission policy; a policy's refusal names it.
type refusal struct {
	invalid  bool
	policy   string
	messages []string
}

func wantRefusal(t *testing.T, what string, err error, want refusal) {
	t.Helper()
	reason, ok := "Forbidden", apierrors.IsForbidden(err)
	if want.invalid {
		reason, ok = "Invalid", apierrors.IsInvalid(err)
	}
	switch {
	case err == nil:
		t.Errorf("%s: allowed, want %s", what, reason)
		return
	case !ok:
		t.Errorf("%s: got %v (reason %q), want %s", what, err, apierrors.ReasonForError(err), reason)
		return
	}
	msg := err.Error()
	if want.policy == "" && strings.Contains(msg, "ValidatingAdmissionPolicy") {
		t.Errorf("%s: refused by an admission policy, want RBAC to refuse it: %v", what, err)
	}
	if want.policy != "" && !strings.Contains(msg, "ValidatingAdmissionPolicy '"+want.policy+"'") {
		t.Errorf("%s: the refusal does not name the policy %s: %v", what, want.policy, err)
	}
	for _, m := range want.messages {
		if !strings.Contains(msg, m) {
			t.Errorf("%s: the refusal lacks %q: %v", what, m, err)
		}
	}
	t.Logf("%s: %s: %v", what, reason, err)
}

// rbacRefusal is RBAC's refusal of verb on resource.
func rbacRefusal(verb, resource string) refusal {
	return refusal{messages: []string{`User "` + testUser + `" cannot ` + verb + ` resource "` + resource + `"`}}
}

func mergePatch(s string) client.Patch { return client.RawPatch(types.MergePatchType, []byte(s)) }

func metadataPatch(field, key, value string) client.Patch {
	v := "null"
	if value != "" {
		v = fmt.Sprintf("%q", value)
	}
	return mergePatch(fmt.Sprintf(`{"metadata":{%q:{%q:%s}}}`, field, key, v))
}

func namespaceRef(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func projectRef(name string) *unstructured.Unstructured {
	p := &unstructured.Unstructured{}
	p.SetAPIVersion("project.openshift.io/v1")
	p.SetKind("Project")
	p.SetName(name)
	return p
}

func gpuClaimSpec(pool string) resourcev1.ResourceClaimSpec {
	return resourcev1.ResourceClaimSpec{Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{{
		Name:    "gpu",
		Exactly: &resourcev1.ExactDeviceRequest{DeviceClassName: pool},
	}}}}
}

// nsAdminCase is one request alice must not get through.
type nsAdminCase struct {
	name    string
	project bool // needs the OpenShift Project API
	do      func(ctx context.Context) error
	want    refusal
}

// jsonPointer escapes a label key for a JSON patch path.
func jsonPointer(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

// TestNamespaceAdminCannotChangeTeam (rewrites TestNamespaceAdminCannotEnableGPUs)
// checks that a user holding the default admin role on namespaces cannot
// set, change or remove the team, the organisation or the service level
// label of a namespace (TestNamespaceAdminCannotChangeLevel of step 7k1 is
// this test's level cases), in any way, nor give a team a quota or a pool (a
// GPUTeam, a GPUPool), nor a
// GPU, other than through a cluster administrator and a GPUReservation. Every request is a
// server-side dry run made as alice through impersonation, as oc --as does;
// nothing is stored. Through the Namespace RBAC refuses (no admission policy
// is involved); through the Project the API answers Invalid (immutable).
//
// alice is admin of own (no team) and of teamed (team, organisation and
// level labels and a maximum duration set by the cluster admin), and
// has no role on other.
func TestNamespaceAdminCannotChangeTeam(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	pools := paramPools(t, policyParameters(t))
	pool := pools[0]
	// The extended resource a pod would name the pool's DeviceClass by.
	extendedResource := corev1.ResourceName("deviceclass.resource.kubernetes.io/" + pool)
	claimDenialFull := claimDenial + " (GPU pools: " + strings.Join(pools, ", ") + ")"
	teamLabel := teamKey(t)
	// The organisation key in force, or one for the test when organisations
	// are off: RBAC refuses the write whatever the key.
	orgLabel, _ := paramValue(t, "organisationLabel")
	if orgLabel == "" {
		orgLabel = "opengpuaas.io/organisation"
	}

	own := newTestNamespace(t, "e2e-nsadmin-own")
	teamed := newTestNamespace(t, "e2e-nsadmin-teamed")
	other := newTestNamespace(t, "e2e-nsadmin-other")
	levelLabel := levelKey(t)
	labelNS(t, teamed, map[string]string{teamLabel: teamed, orgLabel: "north", levelLabel: "default"})
	// As labelTeam: reservation creates there are refused until the quota is filled.
	if reservationQuotaOn(t) {
		waitReservationQuota(t, teamed, 0)
	}
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Patch(ctx, namespaceRef(teamed), metadataPatch("annotations", maxDurationAnnotation, "48h")); err != nil {
			t.Fatalf("annotate %s with %s: %v", teamed, maxDurationAnnotation, err)
		}
	}()
	grantAdmin(t, own)
	grantAdmin(t, teamed)

	alice := clientAs(t, testUser)
	dry := client.DryRunAll

	_, projectErr := discover.ServerResourcesForGroupVersion("project.openshift.io/v1")

	// Positive controls: what the admin role allows succeeds, so the
	// refusals below are not those of a broken client or a missing binding.
	t.Run("allowed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ordinary", Namespace: teamed}, Data: map[string]string{"k": "v"}}
		if err := alice.Create(ctx, cm, dry); err != nil {
			t.Errorf("create a ConfigMap in %s: %v", teamed, err)
		}
		// A right of admin that edit lacks: binding a role in the namespace.
		rb := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "viewers", Namespace: own},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: testUser}},
		}
		if err := alice.Create(ctx, rb, dry); err != nil {
			t.Errorf("bind view in %s: %v", own, err)
		}
		// The declared way to a GPU, where a cluster administrator set the team.
		if err := alice.Create(ctx, newAssignment(teamed, "by-the-book"), dry); err != nil {
			t.Errorf("create a GPUReservation in %s: %v", teamed, err)
		}
	})
	if t.Failed() {
		t.Fatal("the positive controls failed: the refusals would prove nothing")
	}

	type labelCase struct {
		name, ns, key, value string
	}
	var labelCases []labelCase
	for _, k := range []struct{ what, key, value string }{{"team", teamLabel, "rich-team"}, {"organisation", orgLabel, "south"},
		{"level", levelLabel, "premium"}} {
		labelCases = append(labelCases,
			labelCase{"set the " + k.what + " label of its own namespace", own, k.key, k.value},
			labelCase{"change the " + k.what + " label of its teamed namespace", teamed, k.key, k.value},
			labelCase{"remove the " + k.what + " label of its teamed namespace", teamed, k.key, ""},
		)
	}

	cases := []nsAdminCase{
		{
			name: "set the team label of another namespace",
			do: func(ctx context.Context) error {
				return alice.Patch(ctx, namespaceRef(other), metadataPatch("labels", teamLabel, "rich-team"), dry)
			},
			want: rbacRefusal("patch", "namespaces"),
		},
		{
			name: "change the team label with a strategic merge patch",
			do: func(ctx context.Context) error {
				p := client.RawPatch(types.StrategicMergePatchType, []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:"rich-team"}}}`, teamLabel)))
				return alice.Patch(ctx, namespaceRef(teamed), p, dry)
			},
			want: rbacRefusal("patch", "namespaces"),
		},
		{
			name: "change the team label with a JSON patch",
			do: func(ctx context.Context) error {
				p := client.RawPatch(types.JSONPatchType, []byte(fmt.Sprintf(`[{"op":"replace","path":"/metadata/labels/%s","value":"rich-team"}]`, jsonPointer(teamLabel))))
				return alice.Patch(ctx, namespaceRef(teamed), p, dry)
			},
			want: rbacRefusal("patch", "namespaces"),
		},
		{
			name: "change the team label with an update of the whole namespace",
			do: func(ctx context.Context) error {
				var obj corev1.Namespace
				if err := k8sClient.Get(ctx, client.ObjectKey{Name: teamed}, &obj); err != nil {
					return err
				}
				obj.Labels[teamLabel] = "rich-team"
				return alice.Update(ctx, &obj, dry)
			},
			want: rbacRefusal("update", "namespaces"),
		},
		{
			name: "create a namespace with the team label",
			do: func(ctx context.Context) error {
				ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "e2e-nsadmin-new", Labels: map[string]string{teamLabel: "rich-team"}}}
				return alice.Create(ctx, ns, dry)
			},
			want: rbacRefusal("create", "namespaces"),
		},
	}
	for _, lc := range labelCases {
		cases = append(cases,
			nsAdminCase{
				name: lc.name,
				do: func(ctx context.Context) error {
					return alice.Patch(ctx, namespaceRef(lc.ns), metadataPatch("labels", lc.key, lc.value), dry)
				},
				want: rbacRefusal("patch", "namespaces"),
			},
			nsAdminCase{
				name:    lc.name + " through its Project",
				project: true,
				do: func(ctx context.Context) error {
					return alice.Patch(ctx, projectRef(lc.ns), metadataPatch("labels", lc.key, lc.value), dry)
				},
				want: refusal{invalid: true, messages: []string{"metadata.labels[" + lc.key + "]", projectImmutable}},
			})
	}
	cases = append(cases, []nsAdminCase{
		{
			name: "add the max-duration annotation to its own namespace",
			do: func(ctx context.Context) error {
				return alice.Patch(ctx, namespaceRef(own), metadataPatch("annotations", maxDurationAnnotation, "720h"), dry)
			},
			want: rbacRefusal("patch", "namespaces"),
		},
		{
			name: "raise the max-duration annotation of its teamed namespace",
			do: func(ctx context.Context) error {
				return alice.Patch(ctx, namespaceRef(teamed), metadataPatch("annotations", maxDurationAnnotation, "720h"), dry)
			},
			want: rbacRefusal("patch", "namespaces"),
		},
		{
			name:    "add the max-duration annotation to its own namespace through its Project",
			project: true,
			do: func(ctx context.Context) error {
				return alice.Patch(ctx, projectRef(own), metadataPatch("annotations", maxDurationAnnotation, "720h"), dry)
			},
			want: refusal{invalid: true, messages: []string{"metadata.annotations[" + maxDurationAnnotation + "]", projectImmutable}},
		},
		{
			name: "create a GPUTeam that gives its own namespace's team a quota",
			do: func(ctx context.Context) error {
				return alice.Create(ctx, &v1alpha1.GPUTeam{
					ObjectMeta: metav1.ObjectMeta{Name: "self-made"},
					Spec:       v1alpha1.GPUTeamSpec{Team: own, Enabled: true},
				}, dry)
			},
			want: rbacRefusal("create", "gputeams"),
		},
		{
			name: "raise the quota of its teamed namespace's team",
			do: func(ctx context.Context) error {
				team := &v1alpha1.GPUTeam{ObjectMeta: metav1.ObjectMeta{Name: teamed}}
				return alice.Patch(ctx, team, mergePatch(fmt.Sprintf(`{"spec":{"pools":[{"pool":%q,"quota":"1000Gi"}]}}`, pool)), dry)
			},
			want: rbacRefusal("patch", "gputeams"),
		},
		{
			name: "create a GPUPool",
			do: func(ctx context.Context) error {
				return alice.Create(ctx, &v1alpha1.GPUPool{
					ObjectMeta: metav1.ObjectMeta{Name: "self-made.example.com"},
					Spec:       v1alpha1.GPUPoolSpec{DeviceClassName: pool, Enabled: new(true), Default: new(true)},
				}, dry)
			},
			want: rbacRefusal("create", "gpupools"),
		},
		{
			name: "remove the team quota of a pool",
			do: func(ctx context.Context) error {
				return alice.Patch(ctx, &v1alpha1.GPUPool{ObjectMeta: metav1.ObjectMeta{Name: pool}}, mergePatch(`{"spec":{"teamQuota":null}}`), dry)
			},
			want: rbacRefusal("patch", "gpupools"),
		},
		{
			name: "create a ResourceClaim for the pool's DeviceClass by hand",
			do: func(ctx context.Context) error {
				claim := &resourcev1.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "by-hand", Namespace: own},
					Spec:       gpuClaimSpec(pool),
				}
				return alice.Create(ctx, claim, dry)
			},
			want: refusal{policy: "gpu-claim-write-protection", messages: []string{claimDenialFull}},
		},
		{
			name: "create a ResourceClaimTemplate for the pool's DeviceClass by hand",
			do: func(ctx context.Context) error {
				tmpl := &resourcev1.ResourceClaimTemplate{
					ObjectMeta: metav1.ObjectMeta{Name: "by-hand", Namespace: own},
					Spec:       resourcev1.ResourceClaimTemplateSpec{Spec: gpuClaimSpec(pool)},
				}
				return alice.Create(ctx, tmpl, dry)
			},
			want: refusal{policy: "gpu-claim-template-write-protection", messages: []string{claimDenial}},
		},
		{
			name: "create a pod asking for the pool as an extended resource",
			do: func(ctx context.Context) error {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "by-hand", Namespace: own},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name:      "main",
						Image:     consumerImage,
						Command:   []string{"sleep", "infinity"},
						Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{extendedResource: resource.MustParse("1")}},
					}}},
				}
				return alice.Create(ctx, pod, dry)
			},
			want: refusal{policy: "gpu-extended-resource-protection", messages: []string{"GPUs are requested through a GPUReservation, not through pod resources"}},
		},
		{
			name: "create a GPUReservation in its own namespace, without a team",
			do: func(ctx context.Context) error {
				return alice.Create(ctx, newAssignment(own, "self-service"), dry)
			},
			want: refusal{policy: "gpureservation-policy", messages: []string{"namespace " + own + " has no team"}},
		},
		{
			name: "bind the GPU portal administrator role in its own namespace",
			do: func(ctx context.Context) error {
				rb := &rbacv1.RoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "self-admin", Namespace: own},
					RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: adminRole},
					Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: testUser}},
				}
				return alice.Create(ctx, rb, dry)
			},
			want: refusal{messages: []string{"is attempting to grant RBAC permissions not currently held"}},
		},
		{
			name: "bind the GPU portal administrator role cluster-wide",
			do: func(ctx context.Context) error {
				crb := &rbacv1.ClusterRoleBinding{
					ObjectMeta: metav1.ObjectMeta{Name: "e2e-nsadmin-self-admin"},
					RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: adminRole},
					Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: testUser}},
				}
				return alice.Create(ctx, crb, dry)
			},
			want: rbacRefusal("create", "clusterrolebindings"),
		},
	}...)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.project && projectErr != nil {
				// A platform capability, not the gate's environment (0.3 targets plain Kubernetes), so this skip stays.
				t.Skipf("the OpenShift Project API is not served: %v", projectErr)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			wantRefusal(t, testUser+": "+tc.name, tc.do(ctx), tc.want)
		})
	}

	// The dry runs stored nothing: the namespaces keep the labels and
	// annotations the cluster admin set.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for ns, want := range map[string]map[string]string{own: {}, teamed: {teamLabel: teamed, orgLabel: "north"}, other: {}} {
		var obj corev1.Namespace
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: ns}, &obj); err != nil {
			t.Fatalf("get namespace %s: %v", ns, err)
		}
		for _, k := range []string{teamLabel, orgLabel} {
			if got := obj.Labels[k]; got != want[k] {
				t.Errorf("namespace %s has %s=%q, want %q", ns, k, got, want[k])
			}
		}
	}
}
