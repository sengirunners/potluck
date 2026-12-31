package runtarget

// What a pool view (poolview) reads of run targets beside List: the live
// boxes its caller may see, and the machines that joined to lend boxes.
// The view joins them; the rules of who sees what are these, the handle
// list's own.

import (
	"context"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// PoolTargets is rt.Service.PoolTargets.
func (s *Service) PoolTargets(ctx context.Context, sub *authz.Subject, project string, within time.Duration) (computeapi.RunTargetList, error) {
	return s.List(withDescribeWithin(ctx, within), sub, project, true)
}

// LiveBoxes is rt.Service.LiveBoxes. Every live box row is read and those
// sub may not see are left out before the list is cut, so a member is
// listed their own however many others hold, and told nothing of those.
func (s *Service) LiveBoxes(ctx context.Context, sub *authz.Subject, project string) ([]rt.LiveBox, bool, error) {
	ctx = core.WithSubject(ctx, sub)
	db, err := s.d.Store.Project(s.d.System().Scope, authz.Read, project)
	if err != nil {
		return nil, false, err
	}
	all, err := s.seesAll(ctx, project)
	if err != nil {
		return nil, false, err
	}
	areaSQL, areaArgs := sub.Scope.AreaSQL(project, "area", authz.Read)
	rows, err := db.QueryContext(ctx, `SELECT `+handleCols+` FROM run_handles WHERE ended='' AND kind=? AND (`+areaSQL+`)
		ORDER BY created DESC`, append([]any{computeapi.RunTargetKindBox}, areaArgs...)...)
	if err != nil {
		return nil, false, err
	}
	rs, err := scanRows(rows)
	if err != nil {
		return nil, false, err
	}
	now := s.now()
	out := []rt.LiveBox{}
	for _, rw := range rs {
		if !all && !s.d.OwnAddress(sub, rw.Actor) {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, rw.ExpiresAt); err == nil && !now.Before(t) {
			continue // past its end: the sweep ends it
		}
		lb := rt.LiveBox{Handle: rw.RunTargetHandle, Stopped: rw.State == computeapi.StateStopped}
		if rw.State == stateAcquiring {
			// An acquire no call holds any more made nothing that anyone
			// waits for (the handle list's acquire_unconfirmed).
			if held, _, _, _ := s.inflight.peek(flightKey(project, rw.Target, rw.RequestID)); !held && rw.Handle == "" {
				continue
			}
			lb.Starting = true
		} else if terminal(rw.State) {
			continue
		}
		out = append(out, lb)
	}
	if len(out) > listMax {
		return out[:listMax], true, nil
	}
	return out, false, nil
}

// PoolHosts is rt.Service.PoolHosts.
func (s *Service) PoolHosts(ctx context.Context, sub *authz.Subject, project string) (map[string]bool, error) {
	if s.link == nil || !sub.Scope.WholeProject(project) {
		return nil, nil
	}
	ms, err := s.link.ClassedMachines(ctx, project)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, m := range append(ms, s.adverts.lenders(project)...) {
		if m != s.d.Config.Machine && s.enrolledHost(ctx, project, m) {
			out[m] = s.adverts.beating(project, m)
		}
	}
	return out, nil
}
