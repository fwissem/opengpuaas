//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/reservation"
)

// The churn limit (decision 32) on a real cluster: the controller refuses a
// namespace's creation past the limit, whatever created it (oc here), and the
// portal shows the controller's message. The limit is set low through the
// policy parameters and restored when each test ends.

// creationLimitSettle is how long the controller takes to read a changed
// parameter (it watches the ConfigMap): a decision made before then uses
// the old limit.
const creationLimitSettle = 10 * time.Second

func setCreationLimit(t *testing.T, n string) {
	t.Helper()
	setParam(t, reservation.ParamCreationsPerHour, n)
	time.Sleep(creationLimitSettle)
}

// ocCreate creates the reservation with "oc create" as the cluster
// administrator of KUBECONFIG and returns it as stored. A denial naming a
// missing label right after labelTeam is the API server's namespace cache
// lagging, retried for a few seconds, as createAssignment does.
func ocCreate(t *testing.T, ga *v1alpha1.GPUReservation) *v1alpha1.GPUReservation {
	t.Helper()
	ga.APIVersion, ga.Kind = v1alpha1.GroupVersion.String(), "GPUReservation"
	manifest, err := json.Marshal(ga)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	var out []byte
	for {
		cmd := exec.Command(ocBinary(t), "create", "-f", "-", "-o", "json")
		cmd.Env = os.Environ()
		cmd.Stdin = bytes.NewReader(manifest)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if out, err = cmd.Output(); err == nil {
			break
		}
		msg := stderr.String()
		lag := strings.Contains(msg, "has no GPU service level") || strings.Contains(msg, "has no team")
		if !lag || time.Now().After(deadline) {
			t.Fatalf("oc create %s/%s: %v: %s", ga.Namespace, ga.Name, err, msg)
		}
		time.Sleep(500 * time.Millisecond)
	}
	got := &v1alpha1.GPUReservation{}
	if err := json.Unmarshal(out, got); err != nil {
		t.Fatalf("oc create output: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, got); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete assignment %s: %v", got.Name, err)
		}
	})
	return got
}

// overCreationLimit waits until the reservation is refused for the churn
// limit and returns the message.
func overCreationLimit(t *testing.T, ga *v1alpha1.GPUReservation, count, limit int) string {
	t.Helper()
	got := waitForAssignment(t, ga, time.Minute, "Failed, OverCreationLimit", func(g *v1alpha1.GPUReservation) bool {
		c := meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved)
		return g.Status.Phase == v1alpha1.PhaseFailed && c != nil && c.Reason == v1alpha1.ReasonOverCreationLimit
	})
	msg := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved).Message
	want := regexp.MustCompile(fmt.Sprintf(`^namespace %s created %d reservations in the last hour; `+
		`the limit set by the administrator is %d per hour; try again after \d{4}-\d\d-\d\d \d\d:\d\d UTC$`, regexp.QuoteMeta(ga.Namespace), count, limit))
	if !want.MatchString(msg) {
		t.Errorf("refusal message %q", msg)
	}
	return msg
}

// decidedWithin waits until the controller has decided the reservation and
// fails when that decision is the churn limit.
func decidedWithin(t *testing.T, ga *v1alpha1.GPUReservation) {
	t.Helper()
	got := waitForAssignment(t, ga, time.Minute, "decided", func(g *v1alpha1.GPUReservation) bool {
		return meta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionReserved) != nil
	})
	if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReserved); c.Reason == v1alpha1.ReasonOverCreationLimit {
		t.Errorf("%s refused for the churn limit: %s", ga.Name, c.Message)
	}
}

// TestChurnLimitOcCreate: with the limit at 2, the third "oc create" in a
// namespace is refused with the message, which alice sees on My reservations
// and in the API JSON; the refused reservation leaves no billing record.
func TestChurnLimitOcCreate(t *testing.T) {
	requireAssignmentAPI(t)
	password := userPassword(t)
	host := portalHost(t)
	oauth := discoverOAuth(t)
	tr := ingressTransport(t, host, oauth)
	setCreationLimit(t, "2")
	ns := newTestNamespace(t, "e2e-churn-oc")
	joinTeam(t, ns)
	grantEdit(t, ns)
	for i := range 2 {
		decidedWithin(t, ocCreate(t, newAssignment(ns, fmt.Sprint("oc-", i))))
	}
	refused := ocCreate(t, newAssignment(ns, "oc-2"))
	msg := overCreationLimit(t, refused, 2, 2)

	// The page writes the retry time as a <time> element (decision 33), so the
	// raw message text ends at "try again after " and the element follows.
	sentence, retry, _ := strings.Cut(msg, "try again after ")
	retryAt, parseErr := time.Parse("2006-01-02 15:04 UTC", retry)
	if parseErr != nil {
		t.Fatalf("the retry time of %q: %v", msg, parseErr)
	}
	wantHTML := sentence + `try again after <time datetime="` + retryAt.UTC().Format(time.RFC3339) + `" title="` + retry + `">`
	session := portalLogin(t, host, tr, oauth, testUser, password)
	poll(t, 3*time.Minute, "My reservations shows the refusal", func(context.Context) (bool, string) {
		code, _, b, err := portalDo(session, http.MethodGet, host, "/namespaces", nil)
		if err != nil {
			return false, err.Error()
		}
		return code == http.StatusOK && strings.Contains(string(b), wantHTML), fmt.Sprintf("status %d", code)
	})
	var view struct {
		Assignments []struct{ Name, Phase, Reason, Message string } `json:"assignments"`
	}
	if err := portalJSON(session, host, "/api/v1/namespaces/"+url.PathEscape(ns)+"/assignments", nil, &view); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range view.Assignments {
		if a.Name == refused.Name {
			found = a.Phase == string(v1alpha1.PhaseFailed) && a.Reason == v1alpha1.ReasonOverCreationLimit && a.Message == msg
		}
	}
	if !found {
		t.Errorf("the API JSON lacks the refusal: %+v", view.Assignments)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := k8sClient.Get(ctx, client.ObjectKey{Namespace: policyNamespace, Name: string(refused.UID)}, &v1alpha1.GPUUsageRecord{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("the refused reservation's billing record: %v, want NotFound", err)
	}
}

// TestChurnLimitCreateDeleteLoop: creating and deleting at once does not
// lower the count; with the limit at 3 the fourth creation is refused.
func TestChurnLimitCreateDeleteLoop(t *testing.T) {
	requireAssignmentAPI(t)
	setCreationLimit(t, "3")
	ns := newTestNamespace(t, "e2e-churn-loop")
	joinTeam(t, ns)
	for i := range 3 {
		ga := newAssignment(ns, fmt.Sprint("loop-", i))
		createAssignment(t, ga)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := k8sClient.Delete(ctx, ga)
		cancel()
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	fourth := newAssignment(ns, "loop-3")
	createAssignment(t, fourth)
	overCreationLimit(t, fourth, 3, 3)
}

// TestChurnLimitZero: the limit 0 refuses nothing and the creations still
// count: set to 2 afterwards, the next creation is refused.
func TestChurnLimitZero(t *testing.T) {
	requireAssignmentAPI(t)
	setCreationLimit(t, "0")
	ns := newTestNamespace(t, "e2e-churn-zero")
	joinTeam(t, ns)
	for i := range 3 {
		ga := newAssignment(ns, fmt.Sprint("zero-", i))
		createAssignment(t, ga)
		decidedWithin(t, ga)
	}
	setCreationLimit(t, "2")
	next := newAssignment(ns, "zero-3")
	createAssignment(t, next)
	overCreationLimit(t, next, 3, 2)
}
