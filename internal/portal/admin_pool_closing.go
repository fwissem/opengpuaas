package portal

import (
	"context"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/pools"
	"github.com/fwissem/opengpuaas/internal/teams"
)

// poolAccess is what a save can change about a managed pool being open: its
// settings, and the teams.
type poolAccess struct {
	settings *v1alpha1.GPUPool
	teams    []v1alpha1.GPUTeam
}

// closesBySave is the line of a confirmation when the save closes a managed
// pool, else nothing: one that is open now, or that would open once the operator
// has judged its nodes. class and levels are what it leaves as they are.
func closesBySave(title string, now, next poolAccess, class pools.ClassState, levels teams.Levels, at time.Time) []string {
	verb := " closes: "
	if !class.Ready {
		class.Ready, verb = true, " stays closed: "
	}
	if why, _ := pools.PoolClosed(now.settings, now.teams, class, levels, at); len(why) > 0 {
		return nil
	}
	why, price := pools.PoolClosed(next.settings, next.teams, class, levels, at)
	if len(why) == 0 {
		return nil
	}
	return []string{"Pool " + title + verb + pools.ClosedText(why, price) + " What runs goes on."}
}

// closings are the managed pools that the change of the team's settings
// closes, one line for each. What cannot be read is said, never left out.
func (tw *teamWrite) closings(ctx context.Context) []string {
	s := tw.s
	granted := func(spec *v1alpha1.GPUTeamSpec, pool string) bool {
		return spec.Enabled && slices.ContainsFunc(spec.Pools, func(p v1alpha1.TeamPool) bool { return p.Pool == pool && p.Access == v1alpha1.PoolAccessOn })
	}
	var lost []string
	for _, pool := range s.cfg.ManagedPools {
		if granted(&tw.old, pool) && !granted(&tw.spec, pool) {
			lost = append(lost, pool)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	after := slices.Clone(tw.td.objs)
	for i := range after {
		if after[i].Name == tw.obj.Name {
			after[i].Spec = tw.spec
		}
	}
	cat := s.catalog(ctx)
	var out []string
	for _, pool := range lost {
		title := plainPoolTitle(cat, pool)
		var gp v1alpha1.GPUPool
		var levels teams.Levels
		var class pools.ClassState
		err := s.kube.Get(ctx, client.ObjectKey{Name: pool}, &gp)
		if apierrors.IsNotFound(err) {
			continue // without settings it is closed already
		}
		if err == nil {
			_, class, err = controller.PoolState(ctx, s.kube, pool)
		}
		if err == nil && needsLevels(&gp) {
			var params map[string]string
			if params, err = s.readParams(ctx); err == nil {
				levels, err = teams.ParseLevels(params[teams.ParamLevels])
			}
		}
		if err != nil {
			s.log.Error("reading what opens a pool failed", "pool", pool, "error", err)
			out = append(out, "Pool "+title+" closes if no other team has access: its settings cannot be read now. What runs goes on.")
			continue
		}
		out = append(out, closesBySave(title, poolAccess{&gp, tw.td.objs}, poolAccess{&gp, after}, class, levels, s.now())...)
	}
	return out
}
