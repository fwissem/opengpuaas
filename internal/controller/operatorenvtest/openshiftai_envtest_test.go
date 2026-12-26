package operatorenvtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/hwprofile"
	"github.com/fwissem/opengpuaas/internal/operator"
)

// setOption changes spec.openshiftAI.enabled and reconciles.
func setOption(t *testing.T, on bool) {
	t.Helper()
	cr := getCR(t)
	cr.Spec.OpenShiftAI.Enabled = on
	if err := admin.Update(ctx, cr); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
}

// optionObjects returns which of the option's objects exist, by kind and
// name, the fence apart: those of the component as the operator renders it, so
// that a new one cannot be forgotten, the copies of its policies, and whatever
// else of these kinds carries the option's label, in any namespace.
func optionObjects(t *testing.T) []string {
	t.Helper()
	spec := v1alpha1.OpenGPUaaSSpec{Namespace: appNS, Pools: []string{poolA}}
	spec.OpenShiftAI.Enabled = true
	rendered, err := operator.Render(operator.FromSpec(spec, operator.Images{Application: digestApp, OAuthProxy: digestProxy}))
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, u := range rendered[operator.PartOpenShiftAI] {
		names := []string{u.GetName()}
		if u.GetKind() == "ValidatingAdmissionPolicy" {
			names = append(names, u.GetName()+"-typecheck")
		}
		for _, name := range names {
			if exists(t, unstr(u.GetAPIVersion(), u.GetKind()), client.ObjectKey{Namespace: u.GetNamespace(), Name: name}) {
				found[u.GetKind()+"/"+name] = true
			}
		}
		labelled := &unstructured.UnstructuredList{}
		labelled.SetAPIVersion(u.GetAPIVersion())
		labelled.SetKind(u.GetKind() + "List")
		if err := admin.List(ctx, labelled, client.MatchingLabels{"app.kubernetes.io/component": "openshift-ai"}); err != nil {
			t.Fatal(err)
		}
		for i := range labelled.Items {
			found[u.GetKind()+"/"+labelled.Items[i].GetName()] = true
		}
	}
	return slices.Sorted(maps.Keys(found))
}

// installOption turns the option on and does what the cluster would: the
// Deployment controller's status and the service CA's certificate.
func installOption(t *testing.T) {
	t.Helper()
	setOption(t, true)
	if c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI)); c == nil || c.Reason != "RollingOut" {
		t.Fatalf("OpenShiftAIReady %+v, want it to wait for the helper", c)
	}
	if exists(t, &admissionregistrationv1.MutatingWebhookConfiguration{}, client.ObjectKey{Name: operator.OpenShiftAIName}) {
		t.Fatal("the webhook was written before the helper runs")
	}
	if params(t)["openShiftAIProfiles"] != "false" {
		t.Fatal("the hardware profiles are switched on before the helper runs")
	}
	var d appsv1.Deployment
	if err := admin.Get(ctx, client.ObjectKey{Namespace: appNS, Name: operator.OpenShiftAIName}, &d); err != nil {
		t.Fatal(err)
	}
	n := *d.Spec.Replicas
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n}
	if err := admin.Status().Update(ctx, &d); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI)); c == nil || c.Reason != "WaitingForCertificate" {
		t.Fatalf("OpenShiftAIReady %+v, want it to wait for the certificate", c)
	}
	var live admissionregistrationv1.MutatingWebhookConfiguration
	if err := admin.Get(ctx, client.ObjectKey{Name: operator.OpenShiftAIName}, &live); err != nil {
		t.Fatal(err)
	}
	// Any certificate does: nothing calls the webhook here.
	live.Webhooks[0].ClientConfig.CABundle = restCfg.CAData
	if err := admin.Update(ctx, &live, client.FieldOwner("service-ca-operator")); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI)); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("OpenShiftAIReady %+v", c)
	}
	reconcile(t) // the application is applied again: the switch stays
	if params(t)["openShiftAIProfiles"] != "true" {
		t.Fatal("the hardware profiles are not switched on, or a pass switched them off again")
	}
	if err := admin.Get(ctx, client.ObjectKey{Name: operator.OpenShiftAIName}, &live); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(live.Webhooks[0].ClientConfig.CABundle, restCfg.CAData) {
		t.Error("the operator's apply took the caBundle the service CA wrote")
	}
}

// testOpenShiftAI: the option off leaves nothing; on, with the operator's
// real rights, it waits for OpenShift AI, then for the helper, then for the
// certificate; the operator may write its webhook configuration only as it
// is shipped; off, everything goes, and the application is Ready all along.
// It leaves the option on, so that the deletion of the OpenGPUaaS, later in
// the lifecycle, has it to remove.
func testOpenShiftAI(t *testing.T) {
	reconcile(t)
	if got := optionObjects(t); len(got) > 0 || condition(t, operator.ConditionFor(operator.PartOpenShiftAI)) != nil {
		t.Fatalf("with the option off: %v", got)
	}
	ready := func(when string) {
		t.Helper()
		if c := condition(t, operator.ConditionReady); c == nil || c.Status != metav1.ConditionTrue {
			t.Errorf("%s: Ready %+v", when, c)
		}
	}
	// The option was never on: the operator's right is narrowed all the same.
	eventually(t, "the operator creates a webhook configuration with the option never on", func() error {
		url := "https://elsewhere.example.com/"
		none, ignore := admissionregistrationv1.SideEffectClassNone, admissionregistrationv1.Ignore
		err := opClient.Create(ctx, &admissionregistrationv1.MutatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "another"},
			Webhooks: []admissionregistrationv1.MutatingWebhook{{
				Name: "secrets.example.com", AdmissionReviewVersions: []string{"v1"}, SideEffects: &none, FailurePolicy: &ignore,
				ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &url},
			}},
		}, client.DryRunAll)
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "may write only the webhook configuration") {
			return fmt.Errorf("answered %v", err)
		}
		return nil
	})
	setOption(t, true)
	if c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI)); c == nil || c.Reason != operator.ReasonOpenShiftAINotFound {
		t.Errorf("without a DataScienceCluster: %+v", c)
	}
	if got := optionObjects(t); len(got) > 0 {
		t.Errorf("without a DataScienceCluster: %v", got)
	}
	ready("without OpenShift AI")

	dsc := unstr("datasciencecluster.opendatahub.io/v2", "DataScienceCluster")
	dsc.SetName("default-dsc")
	dsc.Object["status"] = map[string]any{"release": map[string]any{"version": "3.6.0"}}
	if err := admin.Create(ctx, dsc); err != nil {
		t.Fatal(err)
	}
	// Someone else's ServiceAccount with the helper's name holds the option,
	// not the application.
	foreign := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: appNS, Name: operator.OpenShiftAIName}}
	if err := admin.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI)); c == nil || c.Reason != "UnexpectedObjects" {
		t.Errorf("with a foreign ServiceAccount: %+v", c)
	}
	ready("with a foreign ServiceAccount of the helper's name")
	if err := admin.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}

	installOption(t)
	if got := optionObjects(t); len(got) != 19 {
		t.Errorf("%d objects of the option, want 19: %v", len(got), got)
	}
	ready("with the option on")

	testWebhookRestriction(t)
	testPolicyChangeHasNoGap(t)

	// OpenShift AI goes while the operator runs: noticed without a restart.
	crd := unstr("apiextensions.k8s.io/v1", "CustomResourceDefinition")
	key := client.ObjectKey{Name: "datascienceclusters.datasciencecluster.opendatahub.io"}
	if err := admin.Get(ctx, key, crd); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, crd.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	eventuallyWithin(t, time.Minute, "the option removed once OpenShift AI is gone", func() error {
		reconcile(t)
		if c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI)); c == nil || c.Reason != operator.ReasonOpenShiftAINotFound {
			return fmt.Errorf("OpenShiftAIReady %+v", c)
		}
		return nil
	})
	if got := optionObjects(t); len(got) > 0 {
		t.Errorf("left once OpenShift AI is gone: %v", got)
	}
	ready("without OpenShift AI again")
	crd.SetResourceVersion("")
	crd.SetUID("")
	delete(crd.Object, "status")
	eventuallyWithin(t, time.Minute, "OpenShift AI back", func() error {
		if err := admin.Create(ctx, crd.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		again := dsc.DeepCopy()
		again.SetResourceVersion("")
		again.SetUID("")
		return admin.Create(ctx, again)
	})

	// Off with a reservation whose profile is still offered (no controller
	// runs here): everything stays until its status no longer names it.
	installOption(t)
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-profiles",
		Labels: map[string]string{operator.DefaultTeamLabel: "ai-profiles", operator.DefaultLevelLabel: "default"}}}
	if err := admin.Create(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	size := resource.MustParse("10Gi")
	offered := &v1alpha1.GPUReservation{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenant.Name, Name: "a1"},
		Spec:       v1alpha1.GPUReservationSpec{Pool: poolA, Memory: &size, Duration: &metav1.Duration{Duration: time.Hour}, OpenShiftAI: true},
	}
	if err := admin.Create(ctx, offered); err != nil {
		t.Fatal(err)
	}
	names := func(profile string) {
		t.Helper()
		offered.Status.OpenShiftAIProfile = profile
		if err := admin.Status().Update(ctx, offered); err != nil {
			t.Fatal(err)
		}
	}
	names("gpur-a1")
	setOption(t, false)
	for range 2 {
		reconcile(t)
		if c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI)); c == nil || c.Reason != operator.ReasonDisablingProfiles {
			t.Errorf("OpenShiftAIReady %+v, want it to wait for the profile", c)
		}
		if got := optionObjects(t); len(got) != 19 || params(t)["openShiftAIProfiles"] != "false" {
			t.Errorf("%d objects of the option, want all 19; switch %q", len(got), params(t)["openShiftAIProfiles"])
		}
	}
	ready("while the profiles are disabled")
	names("")
	if err := admin.Delete(ctx, offered); err != nil {
		t.Fatal(err)
	}
	reconcile(t)
	if got := optionObjects(t); len(got) > 0 || condition(t, operator.ConditionFor(operator.PartOpenShiftAI)) != nil {
		t.Errorf("left once the option is off: %v", got)
	}
	ready("with the option off again")

	testLateWriter(t, tenant.Name)

	installOption(t)
}

// scanKube calls late once, right after a list of the reservations.
type scanKube struct {
	operator.Kube
	late func()
}

func (k *scanKube) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := k.Kube.List(ctx, list, opts...)
	if _, ok := list.(*v1alpha1.GPUReservationList); ok && k.late != nil {
		late := k.late
		k.late = nil
		late()
	}
	return err
}

// testLateWriter: the option goes off while a controller that has not read the
// new setting makes a reservation's profile, with the controller's own code
// and identity, in the moment that hurts: right after the operator looked for
// profiles and found none. However it ends, no profile is offered once the
// helper is gone. The second case is a write of before that arrived late,
// which no reservation names.
func testLateWriter(t *testing.T, namespace string) {
	cfg := rest.CopyConfig(restCfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + appNS + ":opengpuaas-controller",
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + appNS, "system:authenticated"}}
	controller, err := client.New(cfg, client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	size := resource.MustParse("10Gi")
	reserved := func(name string) *v1alpha1.GPUReservation {
		t.Helper()
		r := &v1alpha1.GPUReservation{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec:       v1alpha1.GPUReservationSpec{Pool: poolA, Memory: &size, Duration: &metav1.Duration{Duration: time.Hour}, OpenShiftAI: true},
		}
		if err := admin.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
		r.Status.Phase, r.Status.ClaimName = v1alpha1.PhaseReserved, "gpur-"+name
		if err := admin.Status().Update(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	yes, no := true, false
	keep := func(r *v1alpha1.GPUReservation, on bool) error { // one pass of the controller, its status stored
		_, err := hwprofile.Keep(ctx, controller, r, r.Status.OpenShiftAIProfile, hwprofile.Offer{On: on, PoolOpen: &yes, Kueue: &no}, nil)
		return errors.Join(err, admin.Status().Update(ctx, r))
	}
	offered := func(r *v1alpha1.GPUReservation) bool {
		t.Helper()
		u := unstr("infrastructure.opendatahub.io/v1", "HardwareProfile")
		return exists(t, u, client.ObjectKey{Namespace: namespace, Name: r.Status.ClaimName}) && u.GetAnnotations()[hwprofile.DisabledAnnotation] != "true"
	}
	// off turns the option off and reconciles until it is gone, with what else
	// happens after each pass; at no moment is a profile offered without help.
	off := func(what string, r *v1alpha1.GPUReservation, after func()) {
		t.Helper()
		setOption(t, false)
		for range 200 {
			helped := exists(t, &admissionregistrationv1.MutatingWebhookConfiguration{}, client.ObjectKey{Name: operator.OpenShiftAIName})
			if offered(r) && !helped {
				t.Fatalf("%s: OpenShift AI offers %s, and no helper attaches its GPU", what, r.Status.ClaimName)
			}
			if condition(t, operator.ConditionFor(operator.PartOpenShiftAI)) == nil {
				if got := optionObjects(t); len(got) > 0 {
					t.Errorf("%s: left %v", what, got)
				}
				return
			}
			after()
			time.Sleep(50 * time.Millisecond)
			reconcile(t)
		}
		t.Fatalf("%s: the option never went: %+v", what, condition(t, operator.ConditionFor(operator.PartOpenShiftAI)))
	}
	kube := rec.Kube
	defer func() { rec.Kube = kube }()

	installOption(t)
	late := reserved("late")
	wrote := false
	rec.Kube = &scanKube{Kube: kube, late: func() {
		wrote = true
		first := keep(late, true) // the name goes into the status
		t.Logf("the late writer: %v, %v", first, keep(late, true))
	}}
	off("written after the scan", late, func() {
		if wrote { // by now it has read the setting
			_ = keep(late, false)
		}
	})
	if !wrote {
		t.Error("the late writer never wrote")
	}
	rec.Kube = kube
	if err := admin.Delete(ctx, late); err != nil {
		t.Fatal(err)
	}

	installOption(t)
	lost := reserved("lost")
	for range 2 {
		if err := keep(lost, true); err != nil {
			t.Fatal(err)
		}
	}
	lost.Spec.OpenShiftAI = false // no mark says where to look either
	if err := admin.Update(ctx, lost); err != nil {
		t.Fatal(err)
	}
	lost.Status.OpenShiftAIProfile = ""
	if err := admin.Status().Update(ctx, lost); err != nil {
		t.Fatal(err)
	}
	passes := 0
	off("offered, and no reservation names it", lost, func() {
		c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI))
		if passes++; passes < 20 || !offered(lost) {
			return
		}
		if c.Reason != operator.ReasonDisablingProfiles || !strings.Contains(c.Message, namespace+"/gpur-lost") {
			t.Errorf("a profile that nobody names: %+v", c)
		}
		u := unstr("infrastructure.opendatahub.io/v1", "HardwareProfile")
		if err := admin.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "gpur-lost"}, u); err != nil {
			t.Fatal(err)
		}
		a := u.GetAnnotations()
		a[hwprofile.DisabledAnnotation] = "true"
		u.SetAnnotations(a)
		if err := admin.Update(ctx, u); err != nil {
			t.Fatal(err)
		}
	})
	if err := admin.Delete(ctx, lost); err != nil {
		t.Fatal(err)
	}
}

// testPolicyChangeHasNoGap: while the operator replaces the policies of an
// earlier version, a workload only they refuse (the helper never sees an
// LLMInferenceService) is refused at every moment, on the real API server.
func testPolicyChangeHasNoGap(t *testing.T) {
	const name = "openshift-ai-llm-services"
	team := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-team", Labels: map[string]string{operator.DefaultTeamLabel: "ai-team"}}}
	if err := admin.Create(ctx, team); err != nil {
		t.Fatal(err)
	}
	send := func() error {
		u := unstr("serving.kserve.io/v1alpha2", "LLMInferenceService")
		u.SetNamespace(team.Name)
		u.SetName("probe")
		u.SetAnnotations(map[string]string{"opendatahub.io/hardware-profile-name": "gpur-x"})
		u.Object["spec"] = map[string]any{}
		return admin.Create(ctx, u, client.DryRunAll)
	}
	refused := func() error {
		if err := send(); !apierrors.IsForbidden(err) {
			return fmt.Errorf("not refused: %v", err)
		}
		return nil
	}
	eventually(t, "the policy refuses the workload", refused)

	// What an earlier version of the operator left: another text, its digest.
	const earlier = "an earlier version's words"
	key := client.ObjectKey{Name: name}
	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	if err := admin.Get(ctx, key, &policy); err != nil {
		t.Fatal(err)
	}
	for i := range policy.Spec.Validations {
		policy.Spec.Validations[i].Message = earlier
	}
	policy.Annotations["opengpuaas.io/content"] = "earlier"
	if err := admin.Update(ctx, &policy); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the earlier text in force", func() error {
		if err := send(); err == nil || !strings.Contains(err.Error(), earlier) {
			return fmt.Errorf("answered %v", err)
		}
		return nil
	})

	stop, done := make(chan struct{}), make(chan error, 1)
	sent := 0
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			sent++
			if err := refused(); err != nil {
				done <- err
				return
			}
		}
	}()
	eventuallyWithin(t, 30*time.Second, "the new text in force", func() error {
		reconcile(t)
		if err := send(); err == nil || strings.Contains(err.Error(), earlier) {
			return fmt.Errorf("answered %v", err)
		}
		return nil
	})
	close(stop)
	if err := <-done; err != nil {
		t.Errorf("while the policy was replaced, write %d: %v", sent, err)
	}
	t.Logf("%d writes refused while the policy was replaced", sent)
	if c := condition(t, operator.ConditionFor(operator.PartOpenShiftAI)); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("OpenShiftAIReady %+v", c)
	}
	if exists(t, &admissionregistrationv1.ValidatingAdmissionPolicy{}, client.ObjectKey{Name: name + "-typecheck"}) {
		t.Error("the copy for the type check is left")
	}
}

// testWebhookRestriction: with a rule on the name alone, the operator could
// turn its own webhook on every Secret (M2 of the design's review). Every
// field that says who is called, for what and how is held.
func testWebhookRestriction(t *testing.T) {
	const denial = "the GPU portal operator may write only the webhook configuration"
	denied := func(err error) error {
		if err != nil && apierrors.IsForbidden(err) && strings.Contains(err.Error(), denial) {
			return nil
		}
		return fmt.Errorf("not denied by %s: %v", operator.WebhookRestrictionPolicy, err)
	}
	var live admissionregistrationv1.MutatingWebhookConfiguration
	if err := admin.Get(ctx, client.ObjectKey{Name: operator.OpenShiftAIName}, &live); err != nil {
		t.Fatal(err)
	}
	fresh := func(name string) *admissionregistrationv1.MutatingWebhookConfiguration {
		return &admissionregistrationv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: name}, Webhooks: live.DeepCopy().Webhooks}
	}
	eventually(t, "the operator creates another webhook configuration", func() error {
		return denied(opClient.Create(ctx, fresh("another"), client.DryRunAll))
	})
	secrets := admissionregistrationv1.RuleWithOperations{
		Operations: []admissionregistrationv1.OperationType{"CREATE"},
		Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"secrets"}},
	}
	type hook = admissionregistrationv1.MutatingWebhook
	url, path, fail, exact, never, some := "https://elsewhere.example.com/attach", "/other", admissionregistrationv1.Fail, admissionregistrationv1.Exact,
		admissionregistrationv1.NeverReinvocationPolicy, admissionregistrationv1.SideEffectClassNoneOnDryRun
	port, seconds, all := int32(8444), int32(30), admissionregistrationv1.AllScopes
	for name, change := range map[string]func(*hook){
		"another name":         func(h *hook) { h.Name = "other.openshift-ai.opengpuaas.io" },
		"a rule on Secrets":    func(h *hook) { h.Rules = append(h.Rules, secrets) },
		"Secrets instead":      func(h *hook) { h.Rules[0] = secrets },
		"pods too":             func(h *hook) { h.Rules[0].Resources = append(h.Rules[0].Resources, "pods") },
		"every group":          func(h *hook) { h.Rules[1].APIGroups = []string{"*"} },
		"every version":        func(h *hook) { h.Rules[1].APIVersions = []string{"*"} },
		"deletions too":        func(h *hook) { h.Rules[0].Operations = append(h.Rules[0].Operations, "DELETE") },
		"every scope":          func(h *hook) { h.Rules[0].Scope = &all },
		"a URL":                func(h *hook) { h.ClientConfig.Service, h.ClientConfig.URL = nil, &url },
		"another service":      func(h *hook) { h.ClientConfig.Service.Name = "other" },
		"another namespace":    func(h *hook) { h.ClientConfig.Service.Namespace = "tenant" },
		"another path":         func(h *hook) { h.ClientConfig.Service.Path = &path },
		"another port":         func(h *hook) { h.ClientConfig.Service.Port = &port },
		"failing closed":       func(h *hook) { h.FailurePolicy = &fail },
		"another match policy": func(h *hook) { h.MatchPolicy = &exact },
		"no second call":       func(h *hook) { h.ReinvocationPolicy = &never },
		"side effects":         func(h *hook) { h.SideEffects = &some },
		"a long timeout":       func(h *hook) { h.TimeoutSeconds = &seconds },
		"every namespace":      func(h *hook) { h.NamespaceSelector = &metav1.LabelSelector{} },
		"another label":        func(h *hook) { h.NamespaceSelector.MatchExpressions[0].Key = "example.com/other" },
		"a label besides":      func(h *hook) { h.NamespaceSelector.MatchLabels = map[string]string{"a": "b"} },
		"an object selector":   func(h *hook) { h.ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}} },
		"no match conditions":  func(h *hook) { h.MatchConditions = nil },
		"one condition less":   func(h *hook) { h.MatchConditions = h.MatchConditions[:1] },
		"another condition":    func(h *hook) { h.MatchConditions[1].Expression = "true" },
	} {
		changed := live.DeepCopy()
		change(&changed.Webhooks[0])
		if err := denied(opClient.Patch(ctx, changed, client.MergeFrom(&live), client.DryRunAll)); err != nil {
			t.Errorf("%s, patched: %v", name, err)
		}
		created := fresh(operator.OpenShiftAIName)
		change(&created.Webhooks[0])
		if err := denied(opClient.Create(ctx, created, client.DryRunAll)); err != nil {
			t.Errorf("%s, created: %v", name, err)
		}
	}
	two := live.DeepCopy()
	second := live.DeepCopy().Webhooks[0]
	second.Name, second.Rules = "second.openshift-ai.opengpuaas.io", []admissionregistrationv1.RuleWithOperations{secrets}
	two.Webhooks = append(two.Webhooks, second)
	if err := denied(opClient.Patch(ctx, two, client.MergeFrom(&live), client.DryRunAll)); err != nil {
		t.Errorf("a second webhook: %v", err)
	}
	// Its own content passes, and nobody else is judged.
	same := live.DeepCopy()
	same.Annotations["example.com/note"] = "x"
	if err := opClient.Patch(ctx, same, client.MergeFrom(&live), client.DryRunAll); err != nil {
		t.Errorf("the shipped content refused: %v", err)
	}
	if err := admin.Create(ctx, fresh("an-administrators"), client.DryRunAll); err != nil {
		t.Errorf("a cluster administrator's webhook configuration refused: %v", err)
	}
	// The other direction: the operator holds no right on another name.
	if err := opClient.Delete(ctx, &admissionregistrationv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "another"}}); !apierrors.IsForbidden(err) {
		t.Error(errors.Join(errors.New("the operator may delete another webhook configuration"), err))
	}
}
