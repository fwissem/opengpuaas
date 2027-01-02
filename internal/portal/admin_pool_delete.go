package portal

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strconv"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// The deletion of a managed pool, with the administrator's own token. While a
// reservation holds the pool there is nothing to confirm: its page lists what
// does. Closing it is a save of its settings (handleAdminPoolSave).

// routeAdminPoolDelete asks for the deletion.
const routeAdminPoolDelete = routeAdminPool + "/delete"

// What stops a deletion before its write, or between two tries of it.
var (
	errPoolHeld           = errors.New("reservations hold the pool")
	errReservationsUnread = errors.New("the reservations cannot be read")
)

// poolCloseForm are the stored settings that a save without them would change:
// posted without the switch, they close the pool and leave the rest.
type poolCloseForm struct{ Version, Generation, DisplayName, Quota string }

// poolFree looks for reservations that hold the pool name; nil: there is none.
func (s *Server) poolFree(ctx context.Context, name string) error {
	var all v1alpha1.GPUReservationList
	if err := s.kube.List(ctx, &all); err != nil {
		s.log.Error("listing the reservations failed", "error", err)
		return errReservationsUnread
	}
	if rows, _ := poolBlockers(all.Items, name); len(rows) > 0 {
		return errPoolHeld
	}
	return nil
}

// poolDeleteLines are what the administrator confirms.
func poolDeleteLines(name string) []string {
	return []string{
		"It cannot be cancelled and cannot be undone.",
		"The removal can wait without end: a GPU claim made outside OpenGPUaaS holds it until an administrator deletes that claim. This page cannot see such claims. " +
			"The operator counts them after the deletion, and the page of the pool shows them.",
		"The technical name " + name + " is lost for ever, unless the pool was never accepted. A new pool can have the same display name.",
		"Prices, bills and history stay. Team grants remain recorded but no longer give access to this pool.",
		"If the pool is in a Git file, take it out of the file first, or a refused pool of the same name comes back.",
	}
}

func (s *Server) handlePoolDelete(w http.ResponseWriter, r *http.Request, id auth.Identity, fresh FreshChecker) {
	name, token, ok := s.poolToWrite(w, r, id, fresh, "delete")
	if !ok {
		return
	}
	ctx := r.Context()
	var uid types.UID
	var about []any // what the log says of the deletion
	// ended answers with err, how the deletion ended when it was not asked.
	ended := func(err error) {
		if errors.Is(err, errPoolHeld) {
			s.renderPool(w, r, id, name, poolAnswer{code: http.StatusConflict, held: true})
			return
		}
		s.poolWritten(w, r, id, name, err, append([]any{"verb", "delete", "uid", uid}, about...)...)
	}
	o := poolObjects{name: name}
	s.readPoolClass(ctx, &o)
	c := o.class
	switch {
	case o.classUnread:
		ended(ErrPoolUnreadable)
		return
	case c == nil && poolStateOf(o, s.now()).Stage == poolIsGone, c != nil && !c.DeletionTimestamp.IsZero():
		ended(ErrPoolBeingDeleted) // the page of the pool says how far it is
		return
	case c == nil:
		ended(ErrPoolGone)
		return
	}
	if err := s.poolFree(ctx, name); err != nil {
		ended(err)
		return
	}
	uid = c.UID
	about = []any{"model", c.Spec.Model, "nodes", nodesForLog(nodesOf(c)), "inForce", nodesForLog(nodesInForce(c))}
	seen := ConfirmedPool{Name: name, UID: uid, Generation: c.Generation}
	if !s.confirmChange(w, r, id, change{
		title: "Delete pool " + s.poolTitles(ctx, []v1alpha1.GPUPoolClass{*c})(name) + "?", verb: "Delete the pool", back: poolAddress(name),
		effects: poolDeleteLines(name), facts: true, seen: seen,
	}) {
		return
	}
	if !s.poolGuarded(w, r, id, name, admissionregistrationv1.Delete) {
		return
	}
	err := s.poolWriter.Delete(ctx, token, seen, func(ctx context.Context, _ *v1alpha1.GPUPoolClass) error {
		if err := s.poolStillMay(ctx, id, fresh, "delete"); err != nil {
			return err
		}
		return s.poolFree(ctx, name)
	})
	if err != nil {
		ended(err)
		return
	}
	s.auditPool(ctx, id, "delete", name, c.UID, reasonAdminPoolDeleted, "Deletion of the pool asked", about...)
	// A pool that the operator never took is gone at once, and leaves no page.
	after := poolObjects{name: name}
	if s.readPoolClass(ctx, &after); poolStateOf(after, s.now()).Stage == poolIsUnknown {
		redirectDone(w, r, routeAdminPools, "pool-deleted")
		return
	}
	redirectDone(w, r, poolAddress(name), "pool-deletion-asked")
}

// fillPoolActions fills what the page offers to do with a pool that does not go.
func (s *Server) fillPoolActions(page *poolPage, r *http.Request, id auth.Identity, o poolObjects, answer poolAnswer) {
	if gp := o.settings; gp != nil && !o.settingsUnread && gp.Spec.SwitchedOn(true) && s.managed(o.name) {
		page.Close = &poolCloseForm{Version: gp.ResourceVersion, Generation: strconv.FormatInt(gp.Generation, 10), DisplayName: gp.Spec.DisplayName, Quota: gbField(gp.Spec.TeamQuota)}
	}
	if page.RightsWhy != "" {
		return
	}
	mayNodes, mayDelete := s.poolRightsWhy(r.Context(), id, "patch"), s.poolRightsWhy(r.Context(), id, "delete")
	if mayNodes == "" {
		page.Nodes = s.poolNodesFold(r, id, o.class, answer.form)
	}
	page.MayDelete = mayDelete == ""
	page.RightsWhy = cmp.Or(mayNodes, mayDelete)
}
