package computeclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/ids"
)

// How AcquireDetached waits (vars for tests).
var (
	detachedPost  = 90 * time.Second // one POST's answer, under which the daemon acknowledges
	detachedMost  = 6 * time.Minute  // the whole wait, its POST included
	detachedEvery = 2 * time.Second  // between two reads
)

// Unresolved is a detached acquire that is not known to have made a box, nor
// to have made none. It is no refusal (MadeNothing is false) and carries no
// *api.Error to take for one: the same work must not be placed again on it.
// Read it with RunTargetAcquireProgress, as the same caller. Handle is set
// when one is known. Attempt is the POST it is about: a refused answer about
// another one does not settle it.
type Unresolved struct {
	Target, RequestID, Attempt, Handle, Outcome string
	Why                                         string
	ctxErr                                      error
}

func (u *Unresolved) Error() string {
	s := fmt.Sprintf("acquire %s on %s (attempt %s) is unresolved", u.RequestID, u.Target, u.Attempt)
	if u.Outcome != "" {
		s += " (" + u.Outcome + ")"
	}
	if u.Handle != "" {
		s += ", handle " + u.Handle
	}
	if u.Why != "" {
		s += ": " + u.Why
	}
	return s + "; a box may exist: do not place it again"
}

func (u *Unresolved) Unwrap() error { return u.ctxErr }

// StartDetachedAcquire is POST /v0/run_targets/{target}/acquires. attempt is
// new for each call (ids.New).
func StartDetachedAcquire(ctx context.Context, c *client.Client, target, attempt string, req computeapi.AcquireRunTargetRequest) (computeapi.RunTargetAcquireProgress, error) {
	var p computeapi.RunTargetAcquireProgress
	return p, c.Do(ctx, http.MethodPost, runTargetPath(target)+"/acquires", computeapi.DetachedAcquireRequest{AcquireRunTargetRequest: req, Attempt: attempt}, &p)
}

// AcquireDetached acquires a box with one POST that the daemon acknowledges
// early, then reads how it ended. It never sends a second POST. A refusal is
// returned as the plain acquire's, when it is this POST's own: one read that
// is an earlier POST's leaves it waiting, then Unresolved. A daemon without the route answers not
// found having made nothing; the plain acquire is not tried in its place.
func AcquireDetached(ctx context.Context, c *client.Client, target string, req computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, error) {
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, detachedMost)
	defer cancel()
	u := &Unresolved{Target: target, RequestID: req.RequestID, Attempt: ids.New()}
	pctx, pcancel := context.WithTimeout(ctx, detachedPost)
	p, err := StartDetachedAcquire(pctx, c, target, u.Attempt, req)
	pcancel()
	if err == nil && p.Attempt != "" {
		u.Attempt = p.Attempt // the daemon joined this POST to that one, which answers for it
	}
	if err != nil && settledError(err) {
		if api.IsNoRoute(err) {
			return computeapi.RunTargetHandle{}, api.Errorf(api.CodeNotImplemented, "the daemon serving %s takes no detached acquire: nothing was made", target)
		}
		return computeapi.RunTargetHandle{}, err
	}
	for {
		if err != nil {
			u.Why = err.Error()
		} else if h, done, err := settle(u, p); done {
			return h, err
		}
		t := time.NewTimer(detachedEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			u.ctxErr = outer.Err()
			return computeapi.RunTargetHandle{}, u
		case <-t.C:
		}
		p, err = RunTargetAcquireProgress(ctx, c, target, req.RequestID, req.Actor)
	}
}

// settle reads one answer: done with a box or an error, or not done yet. An
// answer about another request or target says nothing about this one.
func settle(u *Unresolved, p computeapi.RunTargetAcquireProgress) (h computeapi.RunTargetHandle, done bool, err error) {
	if p.RequestID != u.RequestID || p.Target != u.Target {
		u.Why = "the last answer was not about this request"
		return h, false, nil
	}
	if p.Attempt != u.Attempt && p.Outcome != computeapi.AcquireOutcomePending {
		u.Why = "the last answer (" + p.Outcome + ") was another attempt's, " + p.Attempt
		return h, false, nil
	}
	u.Outcome, u.Why = p.Outcome, ""
	if strings.HasPrefix(p.Handle, "box:"+u.Target+"/") {
		u.Handle = p.Handle
	}
	switch p.Outcome {
	case computeapi.AcquireOutcomeReady:
		if p.Result == nil || u.Handle == "" || p.Result.Handle != u.Handle {
			u.Why = "it says ready without this target's handle"
			return h, true, u
		}
		return *p.Result, true, nil
	case computeapi.AcquireOutcomeRefused:
		if p.Refusal == nil || p.Refusal.Code == "" {
			u.Why = "it says refused without the refusal"
			return h, true, u
		}
		return h, true, p.Refusal
	case computeapi.AcquireOutcomeCancelled, computeapi.AcquireOutcomeEnded, computeapi.AcquireOutcomeUnknown:
		return h, true, u
	}
	return h, false, nil // pending, or a word this build does not know
}

// settledError says whether a failed POST is known to have made nothing and
// to be making nothing: the daemon's own refusal. Anything a proxy, a tunnel
// or a cut connection may have answered is not.
func settledError(err error) bool {
	if client.NotRunning(err) || MadeNothing(err) || computeapi.NotBegun(err) {
		return true
	}
	var e *api.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code {
	case api.CodeUnavailable, api.CodeInternal, api.CodeQueued:
		return false
	}
	return e.HTTPStatus >= 400 && e.HTTPStatus < 500
}
