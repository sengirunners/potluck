package runtarget

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
)

func (s *Service) release(r *http.Request) (any, error) {
	pid, b, db, rw, err := s.loadHandle(r, authz.Operate)
	if err != nil {
		return nil, err
	}
	// A caller that hangs up has still asked for the end: the driver's own
	// time limits bound the rest.
	ctx := context.WithoutCancel(r.Context())
	if err := holder(ctx, rw, true); err != nil {
		return nil, err
	}
	var req computeapi.ReleaseRunTargetRequest
	if err := api.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	args, err := baseRelease(ctx, rw, req)
	if err != nil {
		return nil, err
	}
	var ans struct {
		Released bool                       `json:"released"`
		Exit     *int                       `json:"exit"`
		Spend    *computeapi.RunTargetSpend `json:"spend"`
	}
	if err := s.call(ctx, b, verbRelease, rw.Handle, args, &ans); err != nil {
		return nil, s.notGone(ctx, pid, b, db, rw.Handle, err)
	}
	d, _ := s.describeOf(ctx, b)
	// One status after the end for the final spend figure (SPEC 20), then one
	// write that ends the row, so the end hook sees the final figure once.
	u := upd{spend: s.unitSpend(d, ans.Spend), exit: ans.Exit}
	var st statusAnswer
	if err := s.call(ctx, b, verbStatus, rw.Handle, nil, &st); err == nil && driverStates[st.State] {
		if sp := s.unitSpend(d, st.Spend); sp != nil && (u.spend == nil || sp.Amount > u.spend.Amount) {
			u.spend = sp
		}
		// A failed release cannot verify an unchecked or rejected box.
		if !ans.Released && (rw.State != stateAcquiring || terminal(st.State)) {
			u.state, u.publish, u.end = st.State, st.publishOf(), st.endOf()
		}
	}
	if ans.Released {
		u.state, u.exit = stateReleased, nil
	}
	if err := s.record(ctx, pid, db, b.Name, rw.RequestID, u); err != nil {
		return nil, err
	}
	final, _, _ := byHandle(ctx, db, rw.Handle)
	out := computeapi.RunTargetRelease{Handle: rw.Handle, Released: ans.Released, Spend: final.Spend}
	if !ans.Released {
		out.Exit = ans.Exit
	}
	return out, nil
}

// notGoneAsk bounds notGone's status: a host that does not answer has taken
// the caller's time already.
const notGoneAsk = 10 * time.Second

// notGone is err, a release's or stop's of handle. One that is unavailable may
// be of a box that has ended and is not gone yet (docs/protocol.md): status
// then gives the time it ended as its deadline, so with that in the row every
// sweep asks after the box until its end is final, whether or not the caller
// asks again.
func (s *Service) notGone(ctx context.Context, project string, b computeapi.RunTarget, db *sql.DB, handle string, err error) error {
	if api.IsCode(err, api.CodeUnavailable) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notGoneAsk)
		defer cancel()
		if rw, ok, rerr := byHandle(ctx, db, handle); rerr == nil && ok {
			_, _ = s.refresh(ctx, project, b, db, rw)
		}
	}
	return err
}

// later says whether a is a time after b.
func later(a, b string) bool {
	ta, aerr := time.Parse(time.RFC3339Nano, a)
	tb, berr := time.Parse(time.RFC3339Nano, b)
	return aerr == nil && berr == nil && ta.After(tb)
}
