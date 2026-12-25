package billing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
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
	if os.Getenv("OC_STUB") != "" { // called as oc by a script of the restore page
		if err := ocStub(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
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

// labelled is a reader that holds objects and, as the API server, returns
// those whose labels the selector of the list matches, all in one page. read
// is what the last List returned.
type labelled struct {
	client.Reader
	items []v1alpha1.GPUUsageRecord
	read  []string
}

func (l *labelled) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	var o client.ListOptions
	o.ApplyOptions(opts)
	out := list.(*v1alpha1.GPUUsageRecordList)
	l.read = nil
	for i := range l.items {
		if o.LabelSelector.Matches(labels.Set(l.items[i].Labels)) {
			out.Items = append(out.Items, l.items[i])
			l.read = append(l.read, l.items[i].Name)
		}
	}
	return nil
}

// monthStart is the first instant of a month of 2026.
func monthStart(m time.Month) time.Time { return time.Date(2026, m, 1, 0, 0, 0, 0, time.UTC) }

// labelledStore is a CRStore, at the clock of t0 (December 2026), whose
// reader holds rs as the store writes them.
func labelledStore(rs []Record) (*CRStore, *labelled) {
	reader := &labelled{}
	s := &CRStore{Reader: reader, Namespace: "opengpuaas", Now: func() time.Time { return t0 }}
	for _, r := range rs {
		r.Version = "1"
		reader.items = append(reader.items, *s.toObject(r))
	}
	return s, reader
}

// TestCRStoreListReadsNoLaterRecord: the list of a month asks the API server
// for no record that ended before the month or started after it, and returns
// every record with an interval in the month, the edges included. A record
// without the start label is still read: q decides.
func TestCRStoreListReadsNoLaterRecord(t *testing.T) {
	sep, oct, nov, dec := monthStart(time.September), monthStart(time.October), monthStart(time.November), monthStart(time.December)
	notEnded := func(uid string, start, end time.Time) Record {
		return closedRecord(uid, "ns-a", gi, 0, redAttrs(), start, end)
	}
	ended := func(uid string, start, end time.Time) Record {
		r := notEnded(uid, start, end)
		r.EndReason = v1alpha1.UsageEndDeleted
		return r
	}
	s, reader := labelledStore([]Record{
		ended("a-before", sep, sep.Add(time.Hour)),
		ended("b-ends-at-the-start", sep, oct),
		ended("c-ends-a-second-in", sep, oct.Add(time.Second)),
		ended("d-inside", oct.Add(time.Hour), oct.Add(2*time.Hour)),
		ended("e-whole-month", oct, nov),
		ended("f-starts-in-the-last-second", nov.Add(-time.Second), nov.Add(time.Hour)),
		ended("g-around", sep, dec.Add(time.Hour)),
		notEnded("h-open-since-before", sep, time.Time{}),
		notEnded("i-open-since-the-month", oct.Add(time.Hour), time.Time{}),
		notEnded("j-closed-not-ended", oct, oct.Add(time.Hour)),
		ended("k-starts-at-the-end", nov, nov.Add(time.Hour)),
		notEnded("l-open-since-later", nov.Add(time.Hour), time.Time{}),
		notEnded("m-open-since-this-month", dec.Add(time.Hour), time.Time{}),
		ended("n-this-month", dec, dec.Add(time.Hour)),
		ended("o-no-start-label", oct, oct.Add(time.Hour)),
		ended("p-no-start-label-later", dec, dec.Add(time.Hour)),
	})
	for i := range reader.items {
		if o := &reader.items[i]; o.Name == "o-no-start-label" || o.Name == "p-no-start-label-later" {
			delete(o.Labels, LabelStartMonth)
		}
	}
	for _, tc := range []struct {
		name          string
		month         Month
		want, readToo []string
	}{
		{
			name: "an old month", month: MonthOf(oct),
			want: []string{"c-ends-a-second-in", "d-inside", "e-whole-month", "f-starts-in-the-last-second", "g-around",
				"h-open-since-before", "i-open-since-the-month", "j-closed-not-ended", "o-no-start-label"},
			// Ended at the month's first instant; no start label to tell it is later.
			readToo: []string{"b-ends-at-the-start", "p-no-start-label-later"},
		},
		{
			name: "the current month", month: MonthOf(dec),
			want: []string{"g-around", "h-open-since-before", "i-open-since-the-month", "l-open-since-later",
				"m-open-since-this-month", "n-this-month", "p-no-start-label-later"},
			readToo: []string{"j-closed-not-ended"}, // not ended: open for the store
		},
		{
			// The caller's clock may be ahead of the store's at a month's turn.
			name: "a month to come", month: MonthOf(dec.AddDate(0, 1, 0)),
			want:    []string{"h-open-since-before", "i-open-since-the-month", "l-open-since-later", "m-open-since-this-month"},
			readToo: []string{"j-closed-not-ended"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.List(context.Background(), Query{Month: &tc.month})
			if err != nil || !slices.Equal(uids(got), tc.want) {
				t.Errorf("List = %v, %v; want %v", uids(got), err, tc.want)
			}
			read := slices.Sorted(slices.Values(reader.read))
			if want := slices.Sorted(slices.Values(slices.Concat(tc.want, tc.readToo))); !slices.Equal(read, want) {
				t.Errorf("read from the API server %v, want %v", read, want)
			}
		})
	}
}

// TestCRStoreMonthFilesAreComplete: for random records and every month of a
// year, the CSV, the JSON and the totals of the store's list are those of
// every record: the selectors leave out nothing that is billed.
func TestCRStoreMonthFilesAreComplete(t *testing.T) {
	const seed = 20261222
	rnd := rand.New(rand.NewPCG(seed, seed)) //nolint:gosec // G404: test data, the seed is in the failure
	first := monthStart(time.January)
	span := int64(t0.Sub(first) / time.Second)
	// An instant from January to t0; one in four at the turn of a month.
	instant := func() time.Time {
		at := first.Add(time.Duration(rnd.Int64N(span)) * time.Second)
		if rnd.IntN(4) == 0 {
			at = MonthOf(at).Start().Add(time.Duration(rnd.IntN(3)-1) * time.Second)
		}
		return at
	}
	w := Weight(123_456)
	all := make([]Record, 0, 2000)
	for i := range cap(all) {
		at := instant()
		r := closedRecord(fmt.Sprintf("r-%04d", i), fmt.Sprintf("ns-%d", i%7), int64(1+i%3)*10*gi, int32(i%2), redAttrs(), at, at)
		r.Intervals = nil
		for n := 1 + rnd.IntN(4); n > 0 && !at.After(t0); n-- {
			a := redAttrs()
			a.Team = fmt.Sprintf("team-%d", rnd.IntN(5))
			if rnd.IntN(3) > 0 {
				a.Weights = Weights{PerGBHour: &w, From: at}
			}
			// Held for up to 60 days, then a gap of up to 20.
			end := at.Add(time.Duration(1+rnd.IntN(60*86400)) * time.Second)
			r.Intervals = append(r.Intervals, Interval{Attrs: a, Start: at, End: end, CloseReason: v1alpha1.UsageCloseReleased})
			at = end.Add(time.Duration(rnd.IntN(20*86400)) * time.Second)
		}
		switch last := &r.Intervals[len(r.Intervals)-1]; {
		case last.End.After(t0) || rnd.IntN(10) == 0:
			last.End, last.CloseReason = time.Time{}, "" // open
		case rnd.IntN(10) > 0:
			r.EndReason = v1alpha1.UsageEndDeleted // else closed, not ended
		}
		all = append(all, r)
	}
	s, reader := labelledStore(all)
	files := func(rs []Record, m Month) string {
		var b bytes.Buffer
		e := Export{Month: m, GeneratedAt: t0, WithOrganisation: true}
		rows, lines := Rows(rs, m, t0), Figures(rs, m, t0, nil)
		if err := errors.Join(e.WriteCSV(&b, rows), e.WriteJSON(&b, rows), e.WriteLinesCSV(&b, lines), e.WriteLinesJSON(&b, lines)); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	for m := MonthOf(first); !m.Start().After(t0); m = MonthOf(m.End()) {
		got, err := s.List(context.Background(), Query{Month: &m})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 || files(got, m) != files(all, m) {
			t.Errorf("%s: the files of the %d listed records are not those of all %d (seed %d)", m, len(got), len(all), seed)
		}
		later := 0
		for _, r := range all {
			if !r.Intervals[0].Start.Before(m.End()) {
				later++
			}
		}
		if read := len(reader.read); read > len(all)-later {
			t.Errorf("%s: %d records read, though %d of all %d start later", m, read, later, len(all))
		}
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
	// A record without the start label is still found: NotIn matches an
	// absent label on the API server. The times of these writes, all of
	// today, go: the records are of other months.
	for _, r := range records {
		var obj v1alpha1.GPUUsageRecord
		if err := c.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: string(r.UID)}, &obj); err != nil {
			t.Fatal(err)
		}
		if r.UID == "c-closed" {
			delete(obj.Labels, LabelStartMonth)
		}
		obj.ManagedFields = []metav1.ManagedFieldsEntry{{}}
		if err := c.Update(ctx, &obj); err != nil {
			t.Fatal(err)
		}
	}
	oct2026, nov2026, dec2026 := MonthOf(oct), MonthOf(nov), MonthOf(t0)
	for _, tc := range []struct {
		name string
		q    Query
		want []string
	}{
		{"every record", Query{}, []string{"a-oct", "b-nov", "c-closed", "d-lifetime", "e-dec"}},
		{"october", Query{Month: &oct2026}, []string{"a-oct", "c-closed", "d-lifetime"}},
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

// TestCRStoreTimesOfTheAPIServer: a record carries its reservation's
// creation, and the time the API server took the last write of its
// intervals, from a write, a read and a list alike; a change of the labels
// alone does not move it. Impossible hours are found again after a read, in
// the report of the month of the write although they end in a later month.
func TestCRStoreTimesOfTheAPIServer(t *testing.T) {
	ctx := context.Background()
	c := envClient(t)
	s := storeIn(t, c, 0)
	began := time.Now().UTC().Truncate(time.Second)
	s.Now = func() time.Time { return began }
	r := newRecord()
	r.UID, r.Created = "times", began.Add(-time.Minute)
	r.Intervals = []Interval{{Attrs: redAttrs(), Start: began.Add(-30 * time.Second)}}
	first, err := s.Put(ctx, r)
	if err != nil || first.Written.Before(began) {
		t.Fatalf("created: written %s, want from %s (err %v)", first.Written, began, err)
	}
	time.Sleep(1100 * time.Millisecond) // the API server's times are in seconds
	first.Intervals[0].End, first.Intervals[0].CloseReason = began.AddDate(0, 2, 0), v1alpha1.UsageClosePriceChanged
	first.EndReason = v1alpha1.UsageEndDeleted
	last, err := s.Put(ctx, first)
	if err != nil || !last.Written.After(first.Written) || last.Written.After(time.Now()) {
		t.Fatalf("updated: written %s, before %s (err %v)", last.Written, first.Written, err)
	}
	time.Sleep(1100 * time.Millisecond)
	obj := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: "times"}}
	if err := c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"seen":"true"}}}`)),
		client.FieldOwner("an-administrator")); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.Get(ctx, "times")
	if err != nil || !got.Written.Equal(last.Written) || !got.Created.Equal(r.Created) {
		t.Errorf("read: written %s created %s, want %s and %s (err %v)", got.Written, got.Created, last.Written, r.Created, err)
	}
	month := MonthOf(began)
	listed, err := s.List(ctx, Query{Month: &month})
	if err != nil || len(listed) != 1 {
		t.Fatalf("the report of %s reads %d records, want the one that ends in a later month (err %v)", month, len(listed), err)
	}
	if rows := Rows(listed, month, began.Add(time.Hour)); len(rows) != 1 || !rows[0].Impossible || rows[0].Seconds != 0 {
		t.Errorf("rows %+v, want one, not charged", rows)
	}

	// Restored from a backup, the object as saved, created again: the
	// controller's time is gone and the restore's is not taken for it, so the
	// record says that nothing can check it. Its creation stays.
	restored := restore(t, s, c, "times")
	if !restored.Created.Equal(r.Created) || !restored.Written.IsZero() {
		t.Errorf("restored: created %s, want %s; written %s, want not known", restored.Created, r.Created, restored.Written)
	}
	if rows := Rows([]Record{restored}, month, began.Add(time.Hour)); len(rows) != 1 || !rows[0].NotChecked || rows[0].Seconds == 0 {
		t.Errorf("restored rows %+v, want one, charged and not checked", rows)
	}
}

// restore deletes the record uid and creates it again as it was saved, as a
// backup tool does, and reads it.
func restore(t *testing.T, s *CRStore, c client.Client, uid types.UID) Record {
	t.Helper()
	ctx := context.Background()
	saved := &v1alpha1.GPUUsageRecord{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: string(uid)}, saved); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, saved.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	saved.ResourceVersion, saved.UID = "", ""
	if err := c.Create(ctx, saved, client.FieldOwner("a-backup-tool")); err != nil {
		t.Fatal(err)
	}
	for _, f := range saved.ManagedFields {
		t.Logf("restored: managed by %s, %s, at %v", f.Manager, f.Operation, f.Time)
	}
	r, found, err := s.Get(ctx, uid)
	if err != nil || !found {
		t.Fatalf("restored record: found %v, err %v", found, err)
	}
	return r
}

// TestCRStoreKeepsTheOverrun: an interval that ends after its write is marked
// by the next write, and the mark is still there after a later write, an
// administrator's change, an unchanged apply (an entry without a time) and a
// restore. Nobody can take it away. A record without the creation takes the
// write too, and never gets one.
func TestCRStoreKeepsTheOverrun(t *testing.T) {
	ctx := context.Background()
	c := envClient(t)
	s := storeIn(t, c, 0)
	began := time.Now().UTC().Truncate(time.Second)
	s.Now = func() time.Time { return began }
	put := func(r Record, o Observation) Record {
		t.Helper()
		o.Attrs, o.AttrsKnown, o.Tariff = redAttrs(), true, &Tariff{}
		out, err := Apply(ctx, s, r, o)
		if err != nil || out.Version == r.Version {
			t.Fatalf("no write (err %v)", err)
		}
		return out
	}
	r := newRecord() // no creation: a record of before the field
	r.UID = "overrun"
	claim := began.Add(-time.Minute)
	r = put(r, Observation{Now: began, Holding: true, HeldSince: began, ClaimCreated: claim})
	wrong := began.Add(30 * day)
	r = put(r, Observation{Now: wrong, HeldSince: wrong, Released: true})
	closed := r.Written
	time.Sleep(1100 * time.Millisecond)
	r = put(r, Observation{Now: began, HeldSince: wrong, Released: true, Ending: true, EndReason: v1alpha1.UsageEndDeleted})
	if len(r.Overruns) != 1 || !r.Overruns[0].PossibleEnd.Equal(closed) || !r.Written.After(closed) {
		t.Fatalf("overruns %+v, written %s; want one until %s, then a later write", r.Overruns, r.Written, closed)
	}

	key := client.ObjectKey{Namespace: s.Namespace, Name: "overrun"}
	check := func(what string, r Record) {
		t.Helper()
		month := MonthOf(began)
		rows := Rows([]Record{r}, month, began.Add(90*day))
		if len(rows) != 1 || !rows[0].Impossible || rows[0].Possible > 90 || !r.Created.IsZero() || !r.Intervals[0].ClaimCreated.Equal(claim) {
			t.Errorf("%s: record %+v, rows %+v; want one row, not charged", what, r, rows)
		}
	}
	get := func() Record {
		t.Helper()
		r, _, err := s.Get(ctx, "overrun")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	check("ended", get())
	obj := &v1alpha1.GPUUsageRecord{}
	if err := c.Get(ctx, key, obj); err != nil {
		t.Fatal(err)
	}
	same := obj.DeepCopy()
	same.ManagedFields, same.ResourceVersion, same.UID, same.CreationTimestamp = nil, "", "", metav1.Time{}
	same.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("GPUUsageRecord"))
	if err := c.Patch(ctx, same, client.Apply, client.FieldOwner("an-administrator"), client.ForceOwnership); err != nil { //nolint:staticcheck // the typed object is at hand
		t.Fatal(err)
	}
	for _, f := range same.ManagedFields {
		t.Logf("applied unchanged: managed by %s, %s, at %v", f.Manager, f.Operation, f.Time)
	}
	check("applied unchanged", get())
	check("restored", restore(t, s, c, "overrun"))

	// An end before the start is stored as wrong, and stays so.
	w := newRecord()
	w.UID, w.Created = "wrong-end", claim
	w = put(w, Observation{Now: began, Holding: true, HeldSince: began, ClaimCreated: claim})
	early := began.Add(-day)
	w = put(w, Observation{Now: early, HeldSince: early, Released: true,
		PendingCloses: []Hold{{Start: began, End: early, Reason: v1alpha1.UsageCloseReleased}}})
	put(w, Observation{Now: began, HeldSince: early, Released: true, Ending: true, EndReason: v1alpha1.UsageEndDeleted})
	w, _, err := s.Get(ctx, "wrong-end")
	if err != nil || !w.Intervals[0].WrongEnd || !w.Intervals[0].End.Equal(began) || len(w.Overruns) != 1 {
		t.Errorf("a wrong end: %+v (err %v), want it kept, 0 hours", w, err)
	}

	// The mark is as final as the interval, while the record is open too.
	r = newRecord()
	r.UID = "open"
	r.Intervals = []Interval{{Attrs: redAttrs(), Start: began, End: wrong, CloseReason: v1alpha1.UsageCloseReleased}}
	r.Overruns = []Overrun{{Start: began, PossibleEnd: closed}}
	if r, err = s.Put(ctx, r); err != nil {
		t.Fatal(err)
	}
	for what, overruns := range map[string][]Overrun{"removed": nil, "changed": {{Start: began, PossibleEnd: wrong}}} {
		bad := clone(r)
		bad.Overruns = overruns
		if _, err := s.Put(ctx, bad); err == nil {
			t.Errorf("an overrun is %s", what)
		}
	}
}

// TestLastWrite: only the store's own entry counts, and one without a time
// says nothing.
func TestLastWrite(t *testing.T) {
	at := metav1.NewTime(t0)
	fields := &metav1.FieldsV1{}
	fields.SetRawString(`{"f:spec":{"f:intervals":{}}}`)
	entry := func(manager string, op metav1.ManagedFieldsOperationType, at *metav1.Time, f *metav1.FieldsV1) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, Time: at, FieldsV1: f}
	}
	update := metav1.ManagedFieldsOperationUpdate
	for _, tc := range []struct {
		name    string
		entries []metav1.ManagedFieldsEntry
		want    time.Time
	}{
		{"none", nil, time.Time{}},
		{"the store's", []metav1.ManagedFieldsEntry{entry("kubectl", update, &at, fields), entry("opengpuaas-billing", update, &at, fields)}, t0},
		{"somebody else's", []metav1.ManagedFieldsEntry{entry("kubectl", update, &at, fields)}, time.Time{}},
		{"an apply", []metav1.ManagedFieldsEntry{entry("opengpuaas-billing", metav1.ManagedFieldsOperationApply, &at, fields)}, time.Time{}},
		{"without a time", []metav1.ManagedFieldsEntry{entry("opengpuaas-billing", update, nil, fields)}, time.Time{}},
		{"without fields", []metav1.ManagedFieldsEntry{entry("opengpuaas-billing", update, &at, nil)}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{ManagedFields: tc.entries}}
			if got := lastWrite(obj); !got.Equal(tc.want) {
				t.Errorf("lastWrite = %s, want %s", got, tc.want)
			}
		})
	}
}
