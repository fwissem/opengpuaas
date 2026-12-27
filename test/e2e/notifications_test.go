//go:build e2e

// Reservation notices to a real https receiver inside the cluster (F7): the
// signed message arrives, and a receiver that is down ends in the Warning
// event on the GPUPool.
//
// It needs the controller installed with deploy/components/maintenance-webhook
// (or spec.maintenanceWebhook.secret), which the default overlays do not
// include: set E2E_NOTIFICATIONS=1 on such an install. The scenario creates the
// webhook's Secret and removes it; it refuses to touch one it did not make.
// The receiver is a small Python program from a ConfigMap. On a disconnected
// site name an image that has python3 in E2E_RECEIVER_IMAGE.

package e2e

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

const (
	notificationsEnv     = "E2E_NOTIFICATIONS"
	receiverImageEnv     = "E2E_RECEIVER_IMAGE"
	defaultReceiverImage = "registry.access.redhat.com/ubi9/python-312:latest"

	webhookVolume = "maintenance-webhook"
)

// receiverProgram answers 204 to every POST and prints the message as one
// JSON line, which the test reads from the pod's log.
const receiverProgram = `import http.server, json, ssl

class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        print(json.dumps({"signature": self.headers.get("X-OpenGPUaaS-Signature", ""),
                          "delivery": self.headers.get("X-OpenGPUaaS-Delivery", ""),
                          "body": body.decode()}), flush=True)
        self.send_response(204)
        self.end_headers()

    def log_message(self, *args):
        pass

server = http.server.ThreadingHTTPServer(("", 8443), Handler)
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain("/tls/tls.crt", "/tls/tls.key")
server.socket = tls.wrap_socket(server.socket, server_side=True)
server.serve_forever()
`

// receivedNotice is one line of the receiver's log.
type receivedNotice struct {
	Signature string `json:"signature"`
	Delivery  string `json:"delivery"`
	Body      string `json:"body"`

	fields map[string]any
}

// webhookSecretName is the Secret the deployed controller mounts for the
// webhook.
func webhookSecretName(t *testing.T) string {
	t.Helper()
	var d appsv1.Deployment
	if err := k8sClient.Get(opContext(t), client.ObjectKey{Namespace: policyNamespace, Name: controllerDeployment}, &d); err != nil {
		t.Fatalf("read the controller's Deployment: %v", err)
	}
	for _, v := range d.Spec.Template.Spec.Volumes {
		if v.Name == webhookVolume && v.Secret != nil {
			return v.Secret.SecretName
		}
	}
	t.Fatalf("the controller mounts no volume %s: install it with deploy/components/maintenance-webhook", webhookVolume)
	return ""
}

// receiverCertificate is a certificate of its own for host, with its key.
func receiverCertificate(t *testing.T, host string) (cert, key []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "e2e receiver"}, DNSNames: []string{host},
		// Wide, since this machine's clock and the cluster's can differ.
		NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// startReceiver runs the receiver in ns and returns its pod.
func startReceiver(t *testing.T, ns string, cert, key []byte) *corev1.Pod {
	t.Helper()
	labels := map[string]string{"opengpuaas/test": "true", "app": "receiver"}
	meta := metav1.ObjectMeta{Namespace: ns, Name: "receiver", Labels: labels}
	pod := &corev1.Pod{ObjectMeta: meta, Spec: corev1.PodSpec{
		TerminationGracePeriodSeconds: ptr.To[int64](1),
		AutomountServiceAccountToken:  ptr.To(false),
		Containers: []corev1.Container{{
			Name: "receiver", Image: cmp.Or(os.Getenv(receiverImageEnv), defaultReceiverImage), ImagePullPolicy: corev1.PullIfNotPresent,
			Command: []string{"python3", "/app/receiver.py"},
			Ports:   []corev1.ContainerPort{{ContainerPort: 8443}},
			ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
				TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8443)}}},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: ptr.To(false),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				RunAsNonRoot:             ptr.To(true),
				SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
			},
			VolumeMounts: []corev1.VolumeMount{{Name: "app", MountPath: "/app"}, {Name: "tls", MountPath: "/tls"}},
		}},
		Volumes: []corev1.Volume{
			{Name: "app", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: meta.Name}}}},
			{Name: "tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: meta.Name}}},
		},
	}}
	for _, obj := range []client.Object{
		&corev1.ConfigMap{ObjectMeta: meta, Data: map[string]string{"receiver.py": receiverProgram}},
		&corev1.Secret{ObjectMeta: meta, Type: corev1.SecretTypeTLS, Data: map[string][]byte{"tls.crt": cert, "tls.key": key}},
		&corev1.Service{ObjectMeta: meta, Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "receiver"}, Ports: []corev1.ServicePort{{Port: 443, TargetPort: intstr.FromInt32(8443)}}}},
		pod,
	} {
		if err := k8sClient.Create(opContext(t), obj); err != nil {
			t.Fatalf("create the receiver's %T: %v", obj, err)
		}
	}
	poll(t, 5*time.Minute, "the receiver ready", func(ctx context.Context) (bool, string) {
		var p corev1.Pod
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &p); err != nil {
			return false, err.Error()
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				return true, ""
			}
		}
		return false, podSeen(&p)
	})
	return pod
}

// setWebhookSecret creates the webhook's Secret for the test. One left by a
// broken run of this scenario is replaced; an administrator's is not.
func setWebhookSecret(t *testing.T, name string, data map[string][]byte) {
	t.Helper()
	key := client.ObjectKey{Namespace: policyNamespace, Name: name}
	var old corev1.Secret
	switch err := k8sClient.Get(opContext(t), key, &old); {
	case apierrors.IsNotFound(err):
	case err != nil:
		t.Fatalf("read Secret %s: %v", name, err)
	case old.Labels["opengpuaas/test"] != "true":
		t.Fatalf("Secret %s exists and is not this test's: the webhook is in use here", name)
	default:
		if err := k8sClient.Delete(opContext(t), &old); err != nil {
			t.Fatalf("delete the Secret of an earlier run: %v", err)
		}
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Labels: map[string]string{"opengpuaas/test": "true"}},
		Data:       data,
	}
	if err := k8sClient.Create(opContext(t), secret); err != nil {
		t.Fatalf("create Secret %s: %v", name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k8sClient.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete Secret %s: %v", name, err)
		}
	})
}

// waitNotice waits for a message with the event about team ("" for the test
// message) and checks its signature against key.
func waitNotice(t *testing.T, pod *corev1.Pod, key []byte, event, team string) receivedNotice {
	t.Helper()
	cs := clientset(t)
	var found receivedNotice
	// The kubelet brings a Secret into a running pod within about a minute and
	// a half; the controller then sees it at its next look.
	poll(t, 6*time.Minute, "the receiver got "+event, func(ctx context.Context) (bool, string) {
		raw, err := cs.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
		if err != nil {
			return false, err.Error()
		}
		var seen []string
		lines := bufio.NewScanner(bytes.NewReader(raw))
		for lines.Scan() {
			var n receivedNotice
			if json.Unmarshal(lines.Bytes(), &n) != nil || json.Unmarshal([]byte(n.Body), &n.fields) != nil {
				continue // the interpreter's own output
			}
			got, _ := n.fields["team"].(string)
			seen = append(seen, fmt.Sprintf("%v/%s", n.fields["event"], got))
			if n.fields["event"] == event && got == team {
				found = n
				return true, ""
			}
		}
		return false, fmt.Sprintf("messages %v (%v)", seen, lines.Err())
	})
	stamp, sum, ok := strings.Cut(found.Signature, ",v1=")
	stamp, isTime := strings.CutPrefix(stamp, "t=")
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(stamp + "." + found.Body))
	if want := hex.EncodeToString(mac.Sum(nil)); !ok || !isTime || !hmac.Equal([]byte(sum), []byte(want)) {
		t.Errorf("%s: the signature does not match the body", event)
	}
	if found.fields["id"] != found.Delivery || found.Delivery == "" {
		t.Errorf("%s: id %v, delivery header %q", event, found.fields["id"], found.Delivery)
	}
	return found
}

// noticeFailures counts the Warning events of failed notices on the pool.
func noticeFailures(ctx context.Context, pool string) (int, error) {
	var events corev1.EventList
	// The events of a cluster-scoped object are in the default namespace.
	if err := k8sClient.List(ctx, &events, client.InNamespace(metav1.NamespaceDefault)); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range events.Items {
		if e.InvolvedObject.Kind == "GPUPool" && e.InvolvedObject.Name == pool && e.Reason == "ReservationWebhookFailed" && e.Type == corev1.EventTypeWarning {
			n += max(int(e.Count), 1)
		}
	}
	return n, nil
}

// TestReservationNoticesReachTheReceiver: with the webhook set, the
// controller's test message and an expiry warning arrive signed at an https
// receiver in the cluster, without the namespace or the reservation's name. With the receiver
// gone, a notice ends in the Warning event on the GPUPool and the reservation
// is not touched.
func TestReservationNoticesReachTheReceiver(t *testing.T) {
	if os.Getenv(notificationsEnv) != "1" {
		t.Skipf("set %s=1 on an install with deploy/components/maintenance-webhook (see notifications_test.go)", notificationsEnv)
	}
	requireAssignmentAPI(t)
	secret := webhookSecretName(t)
	receiverNS := newTestNamespace(t, "e2e-receiver")
	host := "receiver." + receiverNS + ".svc"
	cert, tlsKey := receiverCertificate(t, host)
	pod := startReceiver(t, receiverNS, cert, tlsKey)

	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	key := []byte(hex.EncodeToString(random))
	setParam(t, "expiryNoticeHours", "24")
	setParam(t, "notificationEvents", "expiry_soon")
	setWebhookSecret(t, secret, map[string][]byte{"url": []byte("https://" + host + "/notices"), "hmac_key": key, "ca.crt": cert})
	// The controller sends a signed test message by itself when it first sees
	// these settings: from here on the webhook is in use.
	waitNotice(t, pod, key, "test", "")

	team := "notices-" + receiverNS[len(receiverNS)-8:]
	ns := newTestNamespace(t, "e2e-notices")
	joinTeam(t, ns, team)
	first := newAssignment(ns, "told")
	createAssignment(t, first)
	held := waitReserved(t, first)
	got := waitNotice(t, pod, key, "expiry_soon", team)
	if held.Status.ExpiresAt == nil || got.fields["when"] != held.Status.ExpiresAt.UTC().Format(time.RFC3339) {
		t.Errorf("the warning says %v, the reservation ends at %v", got.fields["when"], held.Status.ExpiresAt)
	}
	for _, private := range []string{ns, first.Name, string(held.UID), firstPool()} {
		if strings.Contains(got.Body, private) {
			t.Errorf("the message holds %q, which must stay in the cluster", private)
		}
	}

	// The receiver goes down: after the last try the pool gets the Warning.
	before, err := noticeFailures(opContext(t), firstPool())
	if err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(opContext(t), pod); err != nil {
		t.Fatal(err)
	}
	poll(t, 2*time.Minute, "the receiver gone", func(ctx context.Context) (bool, string) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	second := newAssignment(ns, "untold")
	createAssignment(t, second)
	waitReserved(t, second)
	poll(t, 6*time.Minute, "the Warning on the GPUPool", func(ctx context.Context) (bool, string) {
		n, err := noticeFailures(ctx, firstPool())
		return err == nil && n > before, fmt.Sprintf("%d before, %d now (%v)", before, n, err)
	})
	var after v1alpha1.GPUReservation
	if err := k8sClient.Get(opContext(t), client.ObjectKeyFromObject(second), &after); err != nil || after.Status.Phase != v1alpha1.PhaseReserved {
		t.Errorf("the reservation after the failed notice: phase %q (%v), want Reserved", after.Status.Phase, err)
	}
}
