package controller

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fwissem/opengpuaas/internal/teams"
)

// The reservation quota (decision 70). The stock limit and the churn limit
// judge a reservation after it is stored, so a namespace editor could store
// thousands before the controller refuses them. The team publisher keeps,
// in every namespace with a team, one ResourceQuota that counts
// GPUReservations, so that the API server refuses the create over the bound
// before storage. The bound is the stock limit plus one hour of creations:
// room for the reservations a namespace keeps and for those refused for good
// that wait for their deletion. No stock limit (reservationsPerNamespace 0),
// no quota. A count quota bounds creates only: updates and deletes, an
// administrator's cleanup included, never meet it.
const (
	// ReservationQuotaName is the one ResourceQuota the controller writes
	// (controller-restrictions-quotas admits no other name). An
	// administrator's own quota, under another name, applies as well: the
	// stricter one refuses.
	ReservationQuotaName = "opengpuaas-reservations"
	// reservationQuotaResource is the one resource it counts.
	reservationQuotaResource corev1.ResourceName = "count/gpureservations.opengpuaas.io"
)

// reservationQuotaHard is the bound of the settings: the stock plus one
// hour of creations; 0, no quota.
func reservationQuotaHard(s Settings) int {
	if s.ReservationsPerNamespace == 0 {
		return 0
	}
	return s.ReservationsPerNamespace + s.CreationsPerHour
}

// teamedNamespaces are the namespaces of resolved that are not being
// deleted (a quota cannot be created in one), from nss.
func teamedNamespaces(resolved *teams.Teams, nss []corev1.Namespace) []string {
	var out []string
	for i := range nss {
		if _, ok := resolved.Of(nss[i].Name); ok && nss[i].DeletionTimestamp.IsZero() {
			out = append(out, nss[i].Name)
		}
	}
	return out
}

// syncReservationQuotas makes the quota of every namespace of teamed count
// at most hard GPUReservations, and nothing else, and deletes the quota
// from every other namespace; hard 0 deletes them all. It reads the quotas
// from p.reader (the manager's cache holds only that name) and writes each
// only when it differs, so a resync writes nothing.
func (p *TeamPublisher) syncReservationQuotas(ctx context.Context, hard int, teamed []string) error {
	var list corev1.ResourceQuotaList
	if err := p.reader.List(ctx, &list); err != nil {
		return fmt.Errorf("list the reservation quotas: %w", err)
	}
	have := map[string]*corev1.ResourceQuota{}
	for i := range list.Items {
		if q := &list.Items[i]; q.Name == ReservationQuotaName {
			have[q.Namespace] = q
		}
	}
	want := corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
		reservationQuotaResource: *resource.NewQuantity(int64(hard), resource.DecimalSI),
	}}
	log := logf.FromContext(ctx)
	var errs []error
	keep := map[string]bool{}
	for _, ns := range teamed {
		if hard == 0 {
			break
		}
		keep[ns] = true
		q, ok := have[ns]
		switch {
		case !ok:
			q = &corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: ReservationQuotaName, Namespace: ns, Labels: map[string]string{LabelPartOf: PartOfValue}},
				Spec:       want,
			}
			// AlreadyExists: the cache has not seen it yet; the next pass
			// compares it.
			if err := p.writer.Create(ctx, q); err != nil && !apierrors.IsAlreadyExists(err) {
				errs = append(errs, fmt.Errorf("create the reservation quota of namespace %s: %w", ns, err))
				continue
			}
			log.Info("reservation quota created", "namespace", ns, "reservations", hard)
		case !sameQuotaSpec(q.Spec, want) || q.Labels[LabelPartOf] != PartOfValue:
			q = q.DeepCopy()
			q.Spec = want
			if q.Labels == nil {
				q.Labels = map[string]string{}
			}
			q.Labels[LabelPartOf] = PartOfValue
			if err := p.writer.Update(ctx, q); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("update the reservation quota of namespace %s: %w", ns, err))
				continue
			}
			log.Info("reservation quota updated", "namespace", ns, "reservations", hard)
		}
	}
	for ns, q := range have {
		if keep[ns] {
			continue
		}
		err := p.writer.Delete(ctx, q, client.Preconditions{UID: &q.UID})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete the reservation quota of namespace %s: %w", ns, err))
			continue
		}
		log.Info("reservation quota deleted", "namespace", ns)
	}
	return errors.Join(errs...)
}

// sameQuotaSpec tells whether a quota's spec is want: the same limits, no
// scope.
func sameQuotaSpec(got, want corev1.ResourceQuotaSpec) bool {
	if len(got.Hard) != len(want.Hard) || len(got.Scopes) != 0 || got.ScopeSelector != nil {
		return false
	}
	for k, w := range want.Hard {
		if g, ok := got.Hard[k]; !ok || g.Cmp(w) != 0 {
			return false
		}
	}
	return true
}
