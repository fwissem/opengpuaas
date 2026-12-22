package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
)

// The labels the CR store sets on a record, to select records by month on
// the API server; never security inputs.
const (
	LabelStartMonth = "billing.opengpuaas.io/start-month"
	// LabelEndMonth is EndMonthOpen until the record has its end reason,
	// then the month of its last interval's end, or of the write before when
	// that is later (a clock behind). The start month is at most the month of
	// that write, of the first hold's claim and of the kept findings (a clock
	// ahead).
	LabelEndMonth = "billing.opengpuaas.io/end-month"
	EndMonthOpen  = "open"
)

// listPage is the default page size of a List.
const listPage = 500

// CRStore keeps the records as GPUUsageRecord objects named after the
// reservation's UID, in Namespace only: it never reads or writes a record
// anywhere else. Reader must read from the API server, not a cache (the
// records are not cached); Writer writes.
type CRStore struct {
	Reader    client.Reader
	Writer    client.Writer
	Namespace string
	// Now is the clock of the month selectors; nil: time.Now.
	Now func() time.Time
	// PageSize is the page size of List; 0: 500.
	PageSize int64
}

var _ Store = (*CRStore)(nil)

// Get reads the record of uid.
func (s *CRStore) Get(ctx context.Context, uid types.UID) (Record, bool, error) {
	var obj v1alpha1.GPUUsageRecord
	err := s.Reader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: string(uid)}, &obj)
	if apierrors.IsNotFound(err) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("get billing record %s: %w", uid, err)
	}
	r, err := toRecord(&obj)
	return r, err == nil, err
}

// FieldManager is the name the store writes under. The API server keeps the
// time of its last write in the entry of that name (lastWrite).
const FieldManager = "opengpuaas-billing"

// Put creates the record (Version "") or updates it at its Version. An
// update replaces the whole object: labels or annotations another writer
// added go, the record being the controller's alone.
func (s *CRStore) Put(ctx context.Context, r Record) (Record, error) {
	obj := s.toObject(r)
	var err error
	if r.Version == "" {
		err = s.Writer.Create(ctx, obj, client.FieldOwner(FieldManager))
	} else {
		err = s.Writer.Update(ctx, obj, client.FieldOwner(FieldManager))
	}
	switch {
	case r.Version != "" && apierrors.IsNotFound(err):
		return Record{}, fmt.Errorf("billing record %s: %w, %w", r.UID, ErrConflict, ErrGone)
	case apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err):
		return Record{}, fmt.Errorf("billing record %s: %w", r.UID, ErrConflict)
	}
	if err != nil {
		return Record{}, fmt.Errorf("write billing record %s: %w", r.UID, err)
	}
	r = clone(r)
	r.Version, r.Written = obj.ResourceVersion, lastWrite(obj)
	return r, nil
}

// lastWrite is when the store last wrote obj, by the API server's clock (its
// managedFields). Zero when it does not say: after a restore the intervals
// belong to whoever restored them, and the time of that says nothing. The
// entry of anyone else is never taken.
func lastWrite(obj *v1alpha1.GPUUsageRecord) time.Time {
	for _, f := range obj.ManagedFields {
		if f.Manager == FieldManager && f.Operation == metav1.ManagedFieldsOperationUpdate && f.Time != nil && f.FieldsV1 != nil &&
			strings.Contains(f.FieldsV1.GetRawString(), `"f:intervals"`) {
			return f.Time.UTC()
		}
	}
	return time.Time{}
}

// pastMonths are the months before m, the latest first, as many as the
// longest retention keeps.
func pastMonths(m Month) []string {
	out := make([]string, 0, MaxRetentionMonths)
	for range MaxRetentionMonths {
		m = m.Prev()
		out = append(out, m.String())
	}
	return out
}

// List reads the records q selects, in pages, with label selectors that
// narrow the read on the API server; q itself decides.
func (s *CRStore) List(ctx context.Context, q Query) ([]Record, error) {
	sel := labels.NewSelector()
	switch {
	case q.NotEnded:
		sel = sel.Add(mustRequirement(LabelEndMonth, selection.Equals, EndMonthOpen))
	case q.Month != nil:
		// Not ended before the month, and not started after it, so that an old
		// month does not read every record since. Both as what is left out: a
		// record without a label, or with a month no right clock gives, is
		// read too, or no report would show it.
		var later []string
		now := MonthOf(s.now())
		for m := MonthOf(q.Month.End()); !m.Start().After(now.Start()); m = MonthOf(m.End()) {
			later = append(later, m.String())
		}
		sel = sel.Add(mustRequirement(LabelEndMonth, selection.NotIn, pastMonths(*q.Month)...))
		if len(later) > 0 {
			sel = sel.Add(mustRequirement(LabelStartMonth, selection.NotIn, later...))
		}
	case q.EndedBefore != nil:
		sel = sel.Add(mustRequirement(LabelEndMonth, selection.NotEquals, EndMonthOpen))
	}
	page := int64(listPage)
	if s.PageSize > 0 {
		page = s.PageSize
	}
	var out []Record
	var skipped []string
	next := ""
	for {
		opts := []client.ListOption{
			client.InNamespace(s.Namespace), client.MatchingLabelsSelector{Selector: sel}, client.Limit(page),
		}
		if next != "" {
			opts = append(opts, client.Continue(next))
		}
		var list v1alpha1.GPUUsageRecordList
		if err := s.Reader.List(ctx, &list, opts...); err != nil {
			return nil, fmt.Errorf("list billing records: %w", err)
		}
		for i := range list.Items {
			r, err := toRecord(&list.Items[i])
			if err != nil {
				skipped = append(skipped, list.Items[i].Name) // one bad record must not hide the others
				continue
			}
			if q.matches(r) {
				out = append(out, r)
			}
		}
		if next = list.Continue; next == "" {
			break
		}
	}
	if len(skipped) > 0 {
		logf.FromContext(ctx).Error(errors.New("unreadable billing records"), "skipping billing records that cannot be read",
			"count", len(skipped), "records", skipped)
	}
	slices.SortFunc(out, byUID)
	return out, nil
}

// Delete removes an ended record at its version; a record already gone is
// no error. The version precondition also pins the object: a record deleted
// and created again under the name never has the same version.
func (s *CRStore) Delete(ctx context.Context, r Record) error {
	if !r.Ended() || r.Version == "" {
		return fmt.Errorf("billing record %s has not ended or was never stored", r.UID)
	}
	obj := &v1alpha1.GPUUsageRecord{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: string(r.UID)}}
	err := s.Writer.Delete(ctx, obj, client.Preconditions{ResourceVersion: &r.Version})
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case apierrors.IsConflict(err):
		return fmt.Errorf("billing record %s: %w", r.UID, ErrConflict)
	case err != nil:
		return fmt.Errorf("delete billing record %s: %w", r.UID, err)
	}
	return nil
}

// Count counts the records of the namespace not ended and those ended, from
// their metadata only: the records not ended (one per live reservation) are
// paged through; the total is one item and the API server's count of the
// rest. The two reads are not atomic, so ended is never below zero.
func (s *CRStore) Count(ctx context.Context) (open, ended int, err error) {
	gvk := v1alpha1.GroupVersion.WithKind("GPUUsageRecordList")
	sel := labels.NewSelector().Add(mustRequirement(LabelEndMonth, selection.Equals, EndMonthOpen))
	opts := []client.ListOption{client.InNamespace(s.Namespace), client.MatchingLabelsSelector{Selector: sel}, client.Limit(listPage)}
	for {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(gvk)
		if err := s.Reader.List(ctx, list, opts...); err != nil {
			return 0, 0, fmt.Errorf("count the billing records not ended: %w", err)
		}
		open += len(list.Items)
		if list.Continue == "" {
			break
		}
		opts = append(opts[:3], client.Continue(list.Continue))
	}
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(gvk)
	if err := s.Reader.List(ctx, list, client.InNamespace(s.Namespace), client.Limit(1)); err != nil {
		return 0, 0, fmt.Errorf("count the billing records: %w", err)
	}
	total := len(list.Items)
	switch {
	case list.RemainingItemCount != nil:
		total += int(*list.RemainingItemCount)
	case list.Continue != "":
		return 0, 0, errors.New("count the billing records: the API server gave no count")
	}
	return open, max(total-open, 0), nil
}

func (s *CRStore) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func mustRequirement(key string, op selection.Operator, values ...string) labels.Requirement {
	req, err := labels.NewRequirement(key, op, values)
	if err != nil {
		panic(err) // the keys and values are this file's own constants and months
	}
	return *req
}

// toObject is the GPUUsageRecord of r, with its labels. It never carries an
// owner reference or a finalizer.
func (s *CRStore) toObject(r Record) *v1alpha1.GPUUsageRecord {
	obj := &v1alpha1.GPUUsageRecord{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: string(r.UID), ResourceVersion: r.Version},
		Spec: v1alpha1.GPUUsageRecordSpec{
			Reservation: v1alpha1.UsageReservationRef{Namespace: r.Namespace, Name: r.Name, UID: r.UID},
			Pool:        r.Pool, Model: r.Model, Node: r.Node, Cards: r.Cards, QuotaTeam: r.QuotaTeam, EndReason: r.EndReason,
			Memory:    *resource.NewQuantity(r.Memory, resource.BinarySI),
			Intervals: make([]v1alpha1.UsageInterval, 0, len(r.Intervals)),
		},
	}
	for _, iv := range r.Intervals {
		obj.Spec.Intervals = append(obj.Spec.Intervals, toInterval(iv))
	}
	for _, o := range r.Overruns {
		obj.Spec.Overruns = append(obj.Spec.Overruns, v1alpha1.UsageOverrun{Start: metav1.NewTime(o.Start), PossibleEnd: metav1.NewTime(o.PossibleEnd)})
	}
	if !r.Created.IsZero() {
		obj.Spec.Reservation.Created = &metav1.Time{Time: r.Created}
	}
	// The labels cover the times the API server dated too: under the months of
	// a wrong clock alone the reports of the months the record was held in
	// would not read it.
	obj.Labels = map[string]string{LabelEndMonth: EndMonthOpen}
	if len(r.Intervals) > 0 {
		start := r.Intervals[0].Start
		dated := []time.Time{r.Written}
		for _, iv := range r.Intervals {
			dated = append(dated, iv.Start, iv.ClaimCreated)
		}
		for _, o := range r.Overruns {
			dated = append(dated, o.PossibleEnd)
		}
		for _, at := range dated {
			if !at.IsZero() && at.Before(start) {
				start = at
			}
		}
		obj.Labels[LabelStartMonth] = MonthOf(start).String()
		if r.Ended() {
			obj.Labels[LabelEndMonth] = MonthOf(r.lastSeen()).String()
		}
	}
	return obj
}

func toInterval(iv Interval) v1alpha1.UsageInterval {
	out := v1alpha1.UsageInterval{
		Start: metav1.NewTime(iv.Start), Team: iv.Team, Organisation: iv.Organisation, Level: iv.Level, Kind: iv.Kind,
		GPUSecondsAtStart: iv.GPUSecondsAtStart, GPUSecondsAtEnd: iv.GPUSecondsAtEnd, CloseReason: iv.CloseReason,
	}
	if !iv.End.IsZero() {
		out.End = &metav1.Time{Time: iv.End}
	}
	if !iv.ClaimCreated.IsZero() {
		out.ClaimCreated = &metav1.Time{Time: iv.ClaimCreated}
	}
	if !iv.HeldFrom.IsZero() {
		out.HeldFrom = &metav1.Time{Time: iv.HeldFrom}
	}
	out.WrongEnd = iv.WrongEnd
	if w := iv.Weights; w.PerGBHour != nil || w.PerCardHour != nil {
		out.CostPerGBHour, out.CostPerCardHour = weightString(w.PerGBHour), weightString(w.PerCardHour)
		out.PriceFrom, out.Currency, out.LevelFactor = &metav1.Time{Time: w.From}, w.Currency, weightString(w.Factor)
	}
	if d := iv.Weights.Discount; d != nil {
		out.DiscountPercent = d.String()
	}
	if at := iv.Weights.DiscountFrom; !at.IsZero() {
		out.DiscountFrom = &metav1.Time{Time: at}
	}
	return out
}

func weightString(w *Weight) string {
	if w == nil {
		return ""
	}
	return w.String()
}

// toRecord reads a GPUUsageRecord back.
func toRecord(obj *v1alpha1.GPUUsageRecord) (Record, error) {
	sp := obj.Spec
	r := Record{
		UID: sp.Reservation.UID, Namespace: sp.Reservation.Namespace, Name: sp.Reservation.Name,
		Pool: sp.Pool, Model: sp.Model, Node: sp.Node, Memory: sp.Memory.Value(), Cards: sp.Cards, QuotaTeam: sp.QuotaTeam,
		EndReason: sp.EndReason, Version: obj.ResourceVersion, Written: lastWrite(obj),
	}
	if c := sp.Reservation.Created; c != nil {
		r.Created = c.UTC()
	}
	for _, o := range sp.Overruns {
		r.Overruns = append(r.Overruns, Overrun{Start: o.Start.UTC(), PossibleEnd: o.PossibleEnd.UTC()})
	}
	for _, in := range sp.Intervals {
		iv := Interval{
			Attrs:             Attrs{Team: in.Team, Organisation: in.Organisation, Level: in.Level, Kind: in.Kind},
			Start:             in.Start.UTC(),
			GPUSecondsAtStart: in.GPUSecondsAtStart, GPUSecondsAtEnd: in.GPUSecondsAtEnd, CloseReason: in.CloseReason,
		}
		if in.End != nil {
			iv.End = in.End.UTC()
		}
		if in.ClaimCreated != nil {
			iv.ClaimCreated = in.ClaimCreated.UTC()
		}
		if in.HeldFrom != nil {
			iv.HeldFrom = in.HeldFrom.UTC()
		}
		iv.WrongEnd = in.WrongEnd
		var errs []error
		iv.Weights.Currency = in.Currency
		iv.Weights.PerGBHour, errs = parseOptional(in.CostPerGBHour, errs)
		iv.Weights.PerCardHour, errs = parseOptional(in.CostPerCardHour, errs)
		iv.Weights.Factor, errs = parseOptional(in.LevelFactor, errs)
		if in.DiscountPercent != "" {
			p, err := ParsePercent(in.DiscountPercent)
			iv.Weights.Discount, errs = &p, append(errs, err)
		}
		if err := errors.Join(errs...); err != nil {
			return Record{}, fmt.Errorf("billing record %s: %w", obj.Name, err)
		}
		if in.PriceFrom != nil {
			iv.Weights.From = in.PriceFrom.UTC()
		}
		if in.DiscountFrom != nil {
			iv.Weights.DiscountFrom = in.DiscountFrom.UTC()
		}
		r.Intervals = append(r.Intervals, iv)
	}
	return r, nil
}

func parseOptional(s string, errs []error) (*Weight, []error) {
	if s == "" {
		return nil, errs
	}
	w, err := ParseWeight(s)
	if err != nil {
		return nil, append(errs, err)
	}
	return &w, errs
}
