//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/billing"
)

// reclaimsCounter reads opengpuaas_reclaims_total of a pool from the
// controller's /metrics as a ServiceAccount of ns bound to the reader role.
func reclaimsCounter(t *testing.T, ns string) func(pool string) float64 {
	t.Helper()
	token := serviceAccountToken(t, ns, "reclaim-metrics-reader")
	bindMetricsReader(t, ns, "reclaim-metrics-reader")
	ca := serviceCA(t)
	ep := metricsEndpoints[0]
	addr := portForward(t, ep.service, ep.port)
	return func(pool string) float64 {
		t.Helper()
		var v float64
		poll(t, 2*time.Minute, "the reclaim counter of "+pool, func(context.Context) (bool, string) {
			code, body := metricsGet(t, ca, ep.service, addr, token)
			if code != http.StatusOK {
				return false, fmt.Sprintf("status %d", code)
			}
			parser := expfmt.NewTextParser(model.UTF8Validation)
			families, err := parser.TextToMetricFamilies(strings.NewReader(body))
			if err != nil {
				return false, "parse: " + err.Error()
			}
			m := findSeries(families["opengpuaas_reclaims_total"], map[string]string{"pool": pool})
			if m == nil {
				return false, "no series for pool " + pool
			}
			v = m.GetCounter().GetValue()
			return true, ""
		})
		return v
	}
}

// TestPortalAdminReclaimNow: gpu-admin reclaims, through the portal and with
// a reason, a Reserved reservation whose claim a pod uses. The pod is stopped
// at once (its stop date would otherwise be the end date plus the grace);
// while it shuts down, alice's My namespaces says that an administrator
// reclaimed it and why; then the claim and the reservation go, the billing
// record ends Reclaimed, the events AdminReclaimed, Reclaimed and PodStopped
// are recorded, opengpuaas_reclaims_total counts it, and a pod of the
// namespace that does not use the claim is left alone. alice gets 404 on the
// route, read and write.
func TestPortalAdminReclaimNow(t *testing.T) {
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)

	ns, ga, _ := reservedFor(t, "e2e-reclaim")
	grantEdit(t, ns)
	claimName := ga.Status.ClaimName
	consumer := consumerPod(ns, "consumer", claimName)
	// sh as PID 1 ignores SIGTERM: the pod takes its whole grace period to
	// stop, the time to see the page while it is released.
	consumer.Spec.TerminationGracePeriodSeconds = ptr.To[int64](30)
	bystander := consumerPod(ns, "bystander", claimName)
	bystander.Spec.ResourceClaims, bystander.Spec.Containers[0].Resources.Claims = nil, nil
	for _, p := range []*corev1.Pod{consumer, bystander} {
		if err := k8sClient.Create(opContext(t), p); err != nil {
			t.Fatalf("create pod %s: %v", p.Name, err)
		}
	}
	t.Cleanup(func() { deletePodAndWait(t, bystander) })
	// Whatever happens below, the reservation and the consumer go at the end
	// (registered after reservedFor's cleanup, so it runs before it).
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, ga); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete reservation %s: %v", ga.Name, err)
		}
		deletePodAndWait(t, consumer)
	})
	poll(t, 3*time.Minute, "the consumer Running", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(consumer), &cur); err != nil {
			return false, err.Error()
		}
		return cur.Status.Phase == corev1.PodRunning, string(cur.Status.Phase)
	})
	waitForAssignment(t, ga, 3*time.Minute, "the consumer listed", func(g *v1alpha1.GPUReservation) bool {
		return len(g.Status.Consumers) == 1
	})
	counter := reclaimsCounter(t, ns)
	before := counter(ga.Spec.Pool)

	bindPortalAdmin(t)
	admin := portalLogin(t, host, tr, oauth, adminTestUser, password)
	// Logged in before the reclaim: the window to read the page is the pod's
	// shutdown.
	alice := portalLogin(t, host, tr, oauth, testUser, password)
	anchor := ns + "/" + ga.Name
	confirmPath := "/admin/assignments/" + anchor + "/reclaim"
	poll(t, 2*time.Minute, "/admin offers Reclaim now on "+anchor, func(context.Context) (bool, string) {
		code, _, b, err := portalDo(admin, http.MethodGet, host, "/admin?namespace="+url.QueryEscape(ns), nil)
		if err != nil {
			return false, err.Error()
		}
		return code == http.StatusOK && strings.Contains(string(b), `href="`+confirmPath+`?uid=`+string(ga.UID)+`"`), fmt.Sprintf("status %d", code)
	})
	code, _, page, err := portalDo(admin, http.MethodGet, host, confirmPath+"?uid="+string(ga.UID), nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET %s: %d (%v)", confirmPath, code, err)
	}
	form := adminForm(t, string(page), confirmPath, "", "")
	form.fields.Set("reason", "e2e: the card is needed now")
	reclaimed := time.Now()
	if code, loc, resp, err := portalPost(admin, host, confirmPath, form.fields); err != nil || code != http.StatusSeeOther || loc != "/admin#"+anchor {
		t.Fatalf("POST %s: %d Location %q (%v); body %.500s", confirmPath, code, loc, err, resp)
	}

	// The pod is stopped at once, not at the end date plus the grace.
	poll(t, time.Minute, "the consumer stopping", func(ctx context.Context) (bool, string) {
		var cur corev1.Pod
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(consumer), &cur)
		return apierrors.IsNotFound(err) || (err == nil && !cur.DeletionTimestamp.IsZero()), fmt.Sprint(err)
	})
	t.Logf("the consumer was stopped %s after the reclaim", time.Since(reclaimed).Round(time.Second))

	// While it shuts down, alice reads why.
	poll(t, 30*time.Second, "My namespaces says the reservation was reclaimed", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(alice, http.MethodGet, host, "/namespaces", nil)
		if err != nil {
			return false, err.Error()
		}
		return code == http.StatusOK && strings.Contains(string(b), "Reclaimed now: e2e: the card is needed now"), fmt.Sprintf("status %d", code)
	})

	poll(t, 2*time.Minute, "claim and reservation gone", func(ctx context.Context) (bool, string) {
		cerr := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: claimName}, &resourcev1.ResourceClaim{})
		gerr := k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), &v1alpha1.GPUReservation{})
		return apierrors.IsNotFound(cerr) && apierrors.IsNotFound(gerr), fmt.Sprintf("claim: %v, reservation: %v", cerr, gerr)
	})
	rec := waitForRecord(t, ga, "the record ended", func(r billing.Record) bool { return r.Ended() })
	if rec.EndReason != v1alpha1.UsageEndReclaimed {
		t.Errorf("end reason %q, want Reclaimed", rec.EndReason)
	}
	var events corev1.EventList
	if err := k8sClient.List(opContext(t), &events, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, e := range events.Items {
		if e.InvolvedObject.UID == ga.UID {
			reasons = append(reasons, e.Reason)
		}
	}
	for _, want := range []string{"AdminReclaimed", "Reclaimed", "PodStopped"} {
		if !slices.Contains(reasons, want) {
			t.Errorf("no %s event in %v", want, reasons)
		}
	}
	poll(t, 2*time.Minute, "the reclaim counted", func(context.Context) (bool, string) {
		got := counter(ga.Spec.Pool)
		return got >= before+1, fmt.Sprintf("%v, before %v", got, before)
	})
	var cur corev1.Pod
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(bystander), &cur); err != nil || !cur.DeletionTimestamp.IsZero() {
		t.Errorf("the pod that does not use the claim: %v, deletion %v", err, cur.DeletionTimestamp)
	}

	// alice: 404 on the route, read and write.
	if code, _, _, err := portalDo(alice, http.MethodGet, host, confirmPath+"?uid=x", nil); err != nil || code != http.StatusNotFound {
		t.Errorf("GET %s as %s: %d (%v), want 404", confirmPath, testUser, code, err)
	}
	if code, _, _, err := portalPost(alice, host, confirmPath, url.Values{csrfField: {"forged"}, "uid": {"x"}, "reason": {"x"}}); err != nil || code != http.StatusNotFound {
		t.Errorf("POST %s as %s: %d (%v), want 404", confirmPath, testUser, code, err)
	}
}
