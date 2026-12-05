package billing

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The CRStore against a real API server (envtest, with the CRDs of
// deploy/base/crd). Skipped without KUBEBUILDER_ASSETS: make test-envtest
// runs it.

var apiServer struct {
	once   sync.Once
	client client.Client
	err    error
	stop   func() error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if apiServer.stop != nil {
		if err := apiServer.stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest: %v\n", err)
		}
	}
	os.Exit(code)
}

// envClient starts envtest once and returns an admin client, or skips the
// test without KUBEBUILDER_ASSETS.
func envClient(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set: the CRStore needs an API server (make test-envtest)")
	}
	apiServer.once.Do(func() {
		env := &envtest.Environment{
			CRDDirectoryPaths:     []string{filepath.Join("..", "..", "deploy", "base", "crd")},
			ErrorIfCRDPathMissing: true,
		}
		cfg, err := env.Start()
		if err != nil {
			apiServer.err = err
			return
		}
		apiServer.stop = env.Stop
		scheme := runtime.NewScheme()
		for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme} {
			if err := add(scheme); err != nil {
				apiServer.err = err
				return
			}
		}
		apiServer.client, apiServer.err = client.New(cfg, client.Options{Scheme: scheme})
	})
	if apiServer.err != nil {
		t.Fatalf("envtest: %v", apiServer.err)
	}
	return apiServer.client
}

// storeIn is a CRStore over a new namespace, at the clock of t0; the
// namespace is deleted when the test ends.
func storeIn(t *testing.T, c client.Client, page int64) *CRStore {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("billing-%d", time.Now().UnixNano())}}
	if err := c.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), ns) })
	return &CRStore{Reader: c, Writer: c, Namespace: ns.Name, Now: func() time.Time { return t0 }, PageSize: page}
}

// listOnly is a reader whose List returns items, one page.
type listOnly struct {
	client.Reader
	items []v1alpha1.GPUUsageRecord
}

func (l listOnly) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	list.(*v1alpha1.GPUUsageRecordList).Items = slices.Clone(l.items)
	return nil
}

// TestCRStoreListSkipsUnreadable: a record List cannot read (here a weight
// the CRD would refuse) is skipped and logged; the others are returned. No
// API server: the CRD's own pattern keeps such a record out of one.
func TestCRStoreListSkipsUnreadable(t *testing.T) {
	obj := func(uid, weight string) v1alpha1.GPUUsageRecord {
		o := v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Name: uid, ResourceVersion: "1"}}
		o.Spec.Reservation.UID = types.UID(uid)
		o.Spec.Intervals = []v1alpha1.UsageInterval{{Start: metav1.NewTime(t0), Team: "red", Kind: v1alpha1.KindTimed,
			CostPerGBHour: weight}}
		return o
	}
	s := &CRStore{Reader: listOnly{items: []v1alpha1.GPUUsageRecord{obj("a", "0.5"), obj("b", "not-a-weight"), obj("c", "")}},
		Namespace: "opengpuaas", Now: func() time.Time { return t0 }}
	got, err := s.List(context.Background(), Query{})
	if err != nil || !slices.Equal(uids(got), []string{"a", "c"}) {
		t.Errorf("List = %v, %v; want a and c, the unreadable b skipped", uids(got), err)
	}
}

func uids(rs []Record) []string {
	var out []string
	for _, r := range rs {
		out = append(out, string(r.UID))
	}
	return out
}

// TestCRStoreRoundTrip: a record reads back as it was written, labels and
// versions included; a stale write is ErrConflict, a deleted one ErrGone.
func TestCRStoreRoundTrip(t *testing.T) {
	c := envClient(t)
	s := storeIn(t, c, 0)
	ctx := context.Background()
	r := opened(t)
	w := Weight(500_000)
	r.Intervals[0].Weights = Weights{PerGBHour: &w, From: t0.Add(-time.Hour)}
	r.Node = "worker-gpu-1"
	stored, err := s.Put(ctx, r)
	if err != nil || stored.Version == "" {
		t.Fatalf("create: %v, version %q", err, stored.Version)
	}
	got, found, err := s.Get(ctx, r.UID)
	if err != nil || !found || got.Version != stored.Version || !got.Intervals[0].Start.Equal(t0) ||
		got.Intervals[0].Weights.PerGBHour == nil || *got.Intervals[0].Weights.PerGBHour != w || got.Memory != r.Memory ||
		got.Node != r.Node {
		t.Fatalf("read back %+v, found %v, err %v", got, found, err)
	}
	var obj v1alpha1.GPUUsageRecord
	if err := c.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: string(r.UID)}, &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Labels[LabelStartMonth] != "2026-12" || obj.Labels[LabelEndMonth] != EndMonthOpen || len(obj.OwnerReferences) > 0 {
		t.Errorf("labels %v, owners %v", obj.Labels, obj.OwnerReferences)
	}
	if _, err := s.Put(ctx, r); !errors.Is(err, ErrConflict) {
		t.Errorf("a second create: %v, want ErrConflict", err)
	}
	if err := c.Delete(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, stored); !errors.Is(err, ErrGone) {
		t.Errorf("an update of a deleted record: %v, want ErrGone", err)
	}
}

// TestCRStoreListSelectsAndPages: List reads every page, selects by month
// (open records included), by NotEnded and by EndedBefore, and Delete
// removes an ended record only.
func TestCRStoreListSelectsAndPages(t *testing.T) {
	c := envClient(t)
	s := storeIn(t, c, 2) // 2 per page: every list takes several pages
	ctx := context.Background()
	oct := time.Date(2026, time.October, 5, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2026, time.November, 5, 0, 0, 0, 0, time.UTC)
	ended := func(r Record) Record { r.EndReason = v1alpha1.UsageEndDeleted; return r }
	records := []Record{
		ended(closedRecord("a-oct", "ns-a", gi, 0, redAttrs(), oct, oct.Add(time.Hour))),
		ended(closedRecord("b-nov", "ns-a", gi, 0, redAttrs(), nov, nov.Add(time.Hour))),
		closedRecord("c-closed", "ns-a", gi, 0, redAttrs(), oct, oct.Add(time.Hour)), // not ended: still "open" for the store
		closedRecord("d-lifetime", "ns-a", gi, 0, redAttrs(), oct, time.Time{}),
		ended(closedRecord("e-dec", "ns-a", gi, 0, redAttrs(), t0, t0.Add(time.Hour))),
	}
	records[3].Intervals[0].CloseReason = ""
	for _, r := range records {
		if _, err := s.Put(ctx, r); err != nil {
			t.Fatalf("put %s: %v", r.UID, err)
		}
	}
	nov2026, dec2026 := MonthOf(nov), MonthOf(t0)
	for _, tc := range []struct {
		name string
		q    Query
		want []string
	}{
		{"every record", Query{}, []string{"a-oct", "b-nov", "c-closed", "d-lifetime", "e-dec"}},
		{"november", Query{Month: &nov2026}, []string{"b-nov", "d-lifetime"}},
		{"december", Query{Month: &dec2026}, []string{"d-lifetime", "e-dec"}},
		{"not ended", Query{NotEnded: true}, []string{"c-closed", "d-lifetime"}},
		{"ended before november", Query{EndedBefore: &nov2026}, []string{"a-oct"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.List(ctx, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(uids(got), tc.want) {
				t.Errorf("List = %v, want %v", uids(got), tc.want)
			}
		})
	}

	old, err := s.List(ctx, Query{EndedBefore: &nov2026})
	if err != nil || len(old) != 1 {
		t.Fatalf("list: %v %v", old, err)
	}
	if err := s.Delete(ctx, old[0]); err != nil {
		t.Fatalf("delete an ended record: %v", err)
	}
	notEnded, _, _ := s.Get(ctx, types.UID("c-closed"))
	if err := s.Delete(ctx, notEnded); err == nil {
		t.Error("deleted a record that has not ended")
	}
	if _, found, _ := s.Get(ctx, "a-oct"); found {
		t.Error("the deleted record is still there")
	}
}
