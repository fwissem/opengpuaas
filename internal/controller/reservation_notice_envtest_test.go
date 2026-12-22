package controller

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The API must retain the local markers across reads and bound their size.
func TestReservationNoticeMarkerSchema(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "base", "crd", "opengpuaas.io_gpureservations.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(b, &crd); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		if !v.Storage {
			continue
		}
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			t.Fatal("missing reservation schema")
		}
		m := v.Schema.OpenAPIV3Schema.Properties["status"].Properties["notified"]
		if m.Type != "array" || m.Items == nil || m.Items.Schema == nil || m.Items.Schema.Type != "string" ||
			m.MaxItems == nil || *m.MaxItems != 8 {
			t.Fatal("status.notified must store at most eight marker strings")
		}
		return
	}
	t.Fatal("missing reservation storage version")
}

// Exercise the running controller and persisted API status without a webhook.
// The usual 24-hour stop delay leaves ample time to inspect the marker.
func TestReservationNoticePersistsAcrossReconcile(t *testing.T) {
	setReadSetting(t, "expiryNoticeHours", "48", func(s Settings) bool {
		return s.ExpiryNoticeHours == 48
	}, true, false)
	setReadSetting(t, "notificationEvents", "expiry_soon", func(s Settings) bool {
		return slices.Contains(s.NotificationEvents, "expiry_soon")
	}, true, false)

	ga := createAssignment(t, newNamespace(t, true), "notice-marker", 72*time.Hour)
	reserve(t, ga)
	ctx := testCtx(t)
	if err := updateAssignment(ctx, ga, func(g *v1alpha1.GPUReservation) {
		g.Spec.Duration = &metav1.Duration{Duration: time.Second}
	}); err != nil {
		t.Fatal(err)
	}
	expired := waitForAssignment(t, ga, "published pod stop time and local notice", func(g *v1alpha1.GPUReservation) bool {
		return g.Status.Phase == v1alpha1.PhaseExpired && g.Status.PodsStopAt != nil && len(g.Status.Notified) != 0
	})
	want := "expiry_soon@" + expired.Status.PodsStopAt.UTC().Format(time.RFC3339)
	check := func(g *v1alpha1.GPUReservation) {
		t.Helper()
		if !slices.Equal(g.Status.Notified, []string{want}) {
			t.Fatalf("want exactly one marker for the published stop time, got %d markers", len(g.Status.Notified))
		}
	}
	check(expired)

	// A new reconciler has no per-reservation memory. Only the API record
	// can tell it this stop time has already produced a notice.
	cfg := testReconciler.cfg
	fresh := &GPUReservationReconciler{
		client:        testReconciler.client,
		apiReader:     testReconciler.apiReader,
		recorder:      record.NewFakeRecorder(16),
		cfg:           cfg,
		warned:        &sync.Map{},
		queues:        newPoolQueues(cfg.SerializePerPool, cfg.SerializeTimeout),
		position:      &atomic.Bool{},
		teamPublisher: testReconciler.teamPublisher,
	}
	for range 2 {
		if _, err := fresh.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ga)}); err != nil {
			t.Fatal(err)
		}
		got, err := getAssignment(ctx, ga)
		if err != nil {
			t.Fatal(err)
		}
		check(got)
	}
}
