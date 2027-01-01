package runtarget

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/protocol"
)

// A detached acquire (POST /v0/run_targets/{target}/acquires) is an acquire
// whose caller is not kept waiting past a tunnel's limit: it is answered
// pending once its row is committed, and how it ended is read with
// GET .../acquires/{request_id}. It is its own route so that a daemon from
// before it answers not found and makes nothing.
//
// Its rules, which the plain acquire does not have:
//   - its driver is asked to acquire once. Not again on a timeout, and not by
//     any repeat of its request_id: a repeat is answered from the row.
//   - its row is never deleted for an empty list, a cancel or the sweep, so
//     its request_id stays known. Only a driver's own refusal settles it as
//     having made nothing, and that is kept (stateRefused) to be read.
//   - each POST is an attempt with a name of its own, stored with the row and
//     answered with it. A refusal is that attempt's alone: the same attempt
//     arriving again is answered it, another asks anew, and a reader that
//     waits for another learns nothing from it.
//   - one given up while queued keeps its place in its target's queue until
//     its turn comes. The same caller asking the same again (offer) is served
//     in that place, as a new attempt; nobody else is, and with no one asking
//     when its turn comes it leaves, its driver unasked.
//   - what is not known (a cut-off, a restart, a box found by list and never
//     checked) is answered unknown, never ready and never refused.
//
// The mark is in the stored request (detachedPrefix), not a column: a daemon
// rolled back to before this file finds the request different from any it
// makes, so it answers conflict to a repeat instead of asking the driver.

const (
	detachedAckAfter  = 10 * time.Second // a quick acquire is answered whole
	detachedStartMost = 60 * time.Second // one still queued is given up, unrecorded
	detachedKept      = time.Hour        // how long an answer's details stay in memory
)

// States of a detached acquire's row that has no handle and is ended.
const (
	stateRefused   = "refused"   // its driver refused it: nothing was made
	stateCancelled = "cancelled" // a cancel of it stood
)

// detachedPrefix starts the stored request (acquire.go reqJSON) of a detached
// acquire. It is matched as a prefix, so no value a caller sent can look like it.
const detachedPrefix = `{"Detached":true,`

func (rw row) detached() bool { return strings.HasPrefix(rw.request, detachedPrefix) }

// attemptPrefix follows detachedPrefix, before the attempt and `",`.
const attemptPrefix = `"Attempt":"`

// marked is request, a detached acquire's, with attempt in it.
func marked(request, attempt string) string {
	return detachedPrefix + attemptPrefix + attempt + `",` + strings.TrimPrefix(request, detachedPrefix)
}

// cutAttempt is a stored request without its attempt, and that.
func cutAttempt(request string) (rest, attempt string) {
	s, ok := strings.CutPrefix(request, detachedPrefix+attemptPrefix)
	if !ok {
		return request, ""
	}
	attempt, s, _ = strings.Cut(s, `",`) // attemptOK: no quote in it
	return detachedPrefix + s, attempt
}

// unmarked is a stored request without its attempt: what a repeat must equal.
func unmarked(request string) string { r, _ := cutAttempt(request); return r }

func (rw row) attempt() string { _, a := cutAttempt(rw.request); return a }

func attemptOK(a string) error {
	for _, c := range a {
		if c != '-' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			a = ""
			break
		}
	}
	if a == "" || len(a) > 64 {
		return api.Errorf(api.CodeBadRequest, "attempt is required (letters, digits and dashes, at most 64), new for each request")
	}
	return nil
}

// detachedAsk is what a detached acquire asks, and for whom. The job's one
// worker runs with the first caller's context and binding for as long as it
// is queued, so a later POST is served by it only when nothing it was judged
// by differs.
type detachedAsk struct {
	content string // the request and its area: a repeat must be the same
	project string
	b       computeapi.RunTarget
	sub     authz.Subject
	owner   bool
	node    string // the calling device
}

func askOf(ctx context.Context, t core.Target, b computeapi.RunTarget, req computeapi.AcquireRunTargetRequest) detachedAsk {
	body, _ := json.Marshal(req)
	a := detachedAsk{content: t.Area + "\x00" + string(body), project: t.Project.ID, b: b, sub: *core.SubjectOf(ctx), owner: owner(ctx)}
	if rm := core.RemoteOf(ctx); rm != nil {
		a.node = rm.Via + "\x00" + rm.NodeID
	}
	return a
}

// same says whether o asks the same as a, of the same binding, by the same
// caller with the same rights in the project.
func (a detachedAsk) same(o detachedAsk) bool {
	if a.content != o.content || a.project != o.project || a.owner != o.owner || a.node != o.node || !a.sub.Scope.SameFor(o.sub.Scope, a.project) {
		return false
	}
	a.sub.Scope, o.sub.Scope = authz.Scope{}, authz.Scope{}
	a.sub.ScopeVersion, o.sub.ScopeVersion = 0, 0 // the scope itself was compared
	return reflect.DeepEqual(a.sub, o.sub) && reflect.DeepEqual(a.b, o.b)
}

// detachedJob is one detached acquire this daemon is serving, or served: one
// worker (acquireBox), with one place in its target's queue, for one turn at
// a time.
type detachedJob struct {
	ask      detachedAsk
	prev     *detachedJob  // the finished job of the same key before it
	recorded chan struct{} // closed once the row is committed and the driver is about to be asked
	done     chan struct{} // closed when the acquire returned (res, err, at are set)

	mu   sync.Mutex
	turn *detachedTurn // whom it serves; the last one's stays when given up
	// begun: the row is being written, or is, for turn. leaving: it ends
	// without one. Once either is set turn is final, so no POST is taken on
	// by a worker that will not serve it.
	begun, leaving bool
	past           map[string]bool // attempts given up, or to be with turn

	res any
	err error
	at  time.Time
}

// detachedTurn is one attempt a job serves. A POST that joined it is answered
// it. Its fields but attempt and givenUp are under the job's mu.
type detachedTurn struct {
	attempt string
	givenUp chan struct{} // closed with gone
	gone    bool          // given up before the row was written
	waiters int
}

func newTurn(attempt string) *detachedTurn {
	return &detachedTurn{attempt: attempt, givenUp: make(chan struct{}), waiters: 1}
}

type detachedJobs struct {
	mu sync.Mutex
	m  map[string]*detachedJob // flightKey
}

type detachedCtx struct{}

func detachedJobOf(ctx context.Context) *detachedJob {
	j, _ := ctx.Value(detachedCtx{}).(*detachedJob)
	return j
}

// errHeld ends a repeat of a detached acquire: its row answers, not a driver.
var errHeld = errors.New("held by an earlier detached acquire")

// refusal says whether the refusal on record, of attempt refused, answers the
// job's turn: the same attempt, arrived again. It then leaves with that.
func (j *detachedJob) refusal(refused string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.turn.attempt == refused {
		j.leaving = true
	}
	return j.leaving
}

// begin is the attempt whose row may be written now, and no later POST's.
// The job leaves instead when its turn was given up (errNotStarted), or is
// the attempt already refused (errHeld; "" when none was): it may have been
// taken on since refusal was asked.
func (j *detachedJob) begin(refused string) (attempt string, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch {
	case j.turn.gone, j.turn.waiters == 0: // given up, or its last callers left together
		j.leaving = true
		return "", errNotStarted(j.ask.b.Name)
	case j.turn.attempt == refused:
		j.leaving = true
		return "", errHeld
	}
	j.begun = true
	return j.turn.attempt, nil
}

// giveUp ends t, a turn of j's, unless its row is being written; false then.
// With last, only when no other caller waits for it. The worker stays queued.
func (j *detachedJob) giveUp(t *detachedTurn, last bool) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if t.gone {
		return true // j may serve another by now
	}
	if j.begun || last && t.waiters > 1 {
		return false
	}
	t.gone = true
	close(t.givenUp)
	return true
}

func (j *detachedJob) gaveUp(attempt string) {
	if j.past == nil {
		j.past = map[string]bool{}
	}
	j.past[attempt] = true
}

func (j *detachedJob) left(t *detachedTurn) { j.mu.Lock(); t.waiters--; j.mu.Unlock() }

// offer has j, not finished, serve attempt: by the turn it serves now, or, if
// that was given up and j is still queued, by a new one in its place. nil: j
// cannot, and a new job must. An attempt already given up is not taken on
// again when it arrives a second time.
func (j *detachedJob) offer(ask detachedAsk, attempt string) (*detachedTurn, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	t := j.turn
	switch {
	case t.gone && (t.attempt == attempt || j.past[attempt]):
		return nil, errNotStarted(j.ask.b.Name)
	case j.leaving: // its answer is its last turn's alone
		return nil, nil
	case !t.gone && j.ask.content != ask.content:
		return nil, api.Errorf(api.CodeConflict, "this request_id was used for a different acquire")
	case !t.gone:
		if attempt != t.attempt {
			j.gaveUp(attempt) // with t, should t be
		}
		t.waiters++
		return t, nil
	case !j.ask.same(ask):
		return nil, nil
	}
	j.gaveUp(t.attempt)
	j.turn = newTurn(attempt)
	return j.turn, nil
}

func (j *detachedJob) finished() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// live is the attempt the job is queued or running for, and whether it is:
// it may still make a box.
func (j *detachedJob) live() (attempt string, ok bool) {
	if j == nil {
		return "", false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.turn.attempt, !j.turn.gone && !j.finished()
}

func (s *Service) detachedJob(fk string) *detachedJob {
	s.detached.mu.Lock()
	defer s.detached.mu.Unlock()
	return s.detached.m[fk]
}

// joinDetached is the job serving fk now and its turn for attempt, or a new
// job (fresh). A job with another ask is a conflict.
func (s *Service) joinDetached(fk string, ask detachedAsk, attempt string) (j *detachedJob, t *detachedTurn, fresh bool, err error) {
	s.detached.mu.Lock()
	defer s.detached.mu.Unlock()
	if s.detached.m == nil {
		s.detached.m = map[string]*detachedJob{}
	}
	for k, o := range s.detached.m {
		if o.finished() && time.Since(o.at) > detachedKept {
			delete(s.detached.m, k)
		}
	}
	// A job leaves the map (leaveDetached, under the same lock) before it is
	// done, so one found here answers the turn it is given.
	prev := s.detached.m[fk]
	if prev != nil && !prev.finished() {
		if t, err := prev.offer(ask, attempt); t != nil || err != nil {
			return prev, t, false, err
		}
		prev = prev.prev // given up, or leaving: it will write no row
	}
	j = &detachedJob{ask: ask, prev: prev, turn: newTurn(attempt), recorded: make(chan struct{}), done: make(chan struct{})}
	s.detached.m[fk] = j
	return j, j.turn, true, nil
}

// leaveDetached ends j's turn. One that wrote no row leaves the job before it,
// whose answer stands.
func (s *Service) leaveDetached(fk string, j *detachedJob) {
	s.detached.mu.Lock()
	if s.detached.m[fk] == j {
		switch {
		case j.begun:
			j.prev = nil
		case j.prev != nil:
			s.detached.m[fk] = j.prev
		default:
			delete(s.detached.m, fk)
		}
	}
	s.detached.mu.Unlock()
	close(j.done)
}

func (s *Service) acquireDetached(r *http.Request) (any, error) {
	t, b, db, leave, err := s.targetStarting(r, authz.Operate)
	if err != nil {
		return nil, computeapi.NotListedRefusal(err)
	}
	started := false
	defer func() {
		if !started {
			leave()
		}
	}()
	var in computeapi.DetachedAcquireRequest
	if err := api.DecodeJSON(r, &in); err != nil {
		return nil, err
	}
	req := in.AcquireRunTargetRequest
	if err := attemptOK(in.Attempt); err != nil {
		return nil, err
	}
	if b.Kind != computeapi.RunTargetKindBox {
		return nil, api.Errorf(api.CodeBadRequest, "a detached acquire is for a box target")
	}
	// Each of these runs more than one acquire, or answers something only its
	// own answer carries and no row may hold.
	if len(req.Deps) > 0 || req.DepsWaitS != nil || req.Base != nil || req.Database != "" || req.JITConfig != "" || req.JITGuard != nil {
		return nil, api.Errorf(api.CodeBadRequest, "a detached acquire takes no deps, base, database or jit_config")
	}
	if err := requestIDOK(req.RequestID); err != nil {
		return nil, err
	}
	if builderRequest(req.RequestID) {
		return nil, api.Errorf(api.CodeBadRequest, "request_id %s...: that prefix is the daemon's, for dependency layer builders", depsBuildPrefix)
	}
	if err := checkPlacementRequest(b, req); err != nil {
		return nil, err
	}
	actor, err := actingFor(r.Context(), req.Actor)
	if err != nil {
		return nil, err
	}
	ref := acquireRef{project: t.Project.ID, b: b, actor: actor, rid: req.RequestID, key: actorKey(actor, req.RequestID), db: db}
	fk := flightKey(ref.project, b.Name, ref.key)
	j, turn, fresh, err := s.joinDetached(fk, askOf(r.Context(), t, b, req), in.Attempt)
	if err != nil {
		return nil, err
	}
	defer j.left(turn)
	if fresh {
		started = true
		ctx := context.WithValue(context.WithoutCancel(r.Context()), detachedCtx{}, j)
		go func() {
			defer leave()
			defer s.leaveDetached(fk, j)
			defer func() {
				if p := recover(); p != nil { // as net/http does for a handler
					j.err = api.Errorf(api.CodeInternal, "the acquire failed")
				}
				j.at = time.Now()
			}()
			j.res, j.err = s.acquireBox(ctx, t, b, db, req, daemonVols{})
		}()
	}
	return s.awaitDetached(r.Context(), ref, j, turn)
}

// awaitDetached answers a detached acquire: whole when it is quick, pending
// once its row is committed, or not recorded when it is still queued at
// detachedStartMost (or its caller left): nothing was sent a driver then.
func (s *Service) awaitDetached(ctx context.Context, ref acquireRef, j *detachedJob, t *detachedTurn) (any, error) {
	ackAfter, startMost := detachedAckAfter, detachedStartMost
	if s.detachedWaits[1] > 0 {
		ackAfter, startMost = s.detachedWaits[0], s.detachedWaits[1]
	}
	ack, most := time.NewTimer(ackAfter), time.NewTimer(startMost)
	defer ack.Stop()
	defer most.Stop()
	select {
	case <-j.done:
		return s.endedDetached(ctx, ref, j)
	case <-t.givenUp:
		return nil, errNotStarted(ref.b.Name)
	case <-ctx.Done():
		j.giveUp(t, true)
		return nil, ctx.Err()
	case <-ack.C:
	}
	select {
	case <-j.done:
		return s.endedDetached(ctx, ref, j)
	case <-j.recorded:
		return s.detachedState(ctx, ref)
	case <-t.givenUp:
		return nil, errNotStarted(ref.b.Name)
	case <-ctx.Done():
		j.giveUp(t, true)
		return nil, ctx.Err()
	case <-most.C:
	}
	if j.giveUp(t, false) {
		return nil, errNotStarted(ref.b.Name)
	}
	select { // its row is being written
	case <-j.done:
		return s.endedDetached(ctx, ref, j)
	case <-j.recorded:
		return s.detachedState(ctx, ref)
	}
}

func errNotStarted(target string) error {
	return api.Errorf(api.CodeUnavailable, "the acquire was still queued on %s and was given up: this call recorded nothing and asked no driver", target).
		WithData(computeapi.AcquireRefused{Reason: computeapi.AcquireNotRecorded, On: target})
}

// notBegun marks a failure of a detached acquire from before its row was
// written. It is not computeapi.RefusedBeforeRecord, so no caller walks on to
// another binding for it, as none does for the plain acquire's.
func notBegun(err error) error {
	var e *api.Error
	if !errors.As(err, &e) || len(e.Data) > 0 || e.Code != api.CodeUnavailable && e.Code != api.CodeInternal {
		return err
	}
	c := *e
	return c.WithData(computeapi.AcquireRefused{Reason: computeapi.AcquireNotBegun})
}

// endedDetached answers a job that returned: a refusal as the plain acquire
// answers it, anything else as the row has it.
func (s *Service) endedDetached(ctx context.Context, ref acquireRef, j *detachedJob) (any, error) {
	if j.err != nil && !errors.Is(j.err, errHeld) && !j.begun {
		return nil, notBegun(j.err)
	}
	p, err := s.detachedState(ctx, ref)
	if err == nil && p.Outcome == computeapi.AcquireOutcomeRefused && !errors.Is(j.err, errHeld) {
		return nil, j.err
	}
	return p, err
}

// detachedState is how ref's detached acquire stands. It asks no driver and
// changes nothing. The caller was checked for the row before: acquireOf for a
// read, acquireBoxWithVolumes for a repeat.
func (s *Service) detachedState(ctx context.Context, ref acquireRef) (computeapi.RunTargetAcquireProgress, error) {
	out := computeapi.RunTargetAcquireProgress{RequestID: ref.rid, Target: ref.b.Name, State: protocol.AcquireStarting}
	j := s.detachedJob(flightKey(ref.project, ref.b.Name, ref.key)) // before the row: a job that ended since has written it
	if attempt, ok := j.live(); ok {                                // queued ones too: the row, if any, is an earlier attempt's
		out.Outcome, out.Attempt = computeapi.AcquireOutcomePending, attempt
		return out, nil
	}
	rw, seen, err := byRequest(ctx, ref.db, ref.b.Name, ref.key)
	if err != nil {
		return out, err
	}
	if !seen {
		return out, api.NotFound("acquire", ref.rid)
	}
	out.Attempt = rw.attempt()
	if rw.Handle != "" && !rw.pendingRelease() {
		out.Handle = rw.Handle
	}
	switch {
	case !rw.detached(): // the plain acquire's: it is asked again with its own route
		return out, api.Errorf(api.CodeConflict, "request_id %s was used for a different acquire", ref.rid)
	case rw.State == stateRefused:
		out.State, out.Outcome = protocol.AcquireFailed, computeapi.AcquireOutcomeRefused
		out.Refusal = &api.Error{Code: rw.WhyCode, Message: rw.Why, Data: rw.Publish}
	case rw.State == stateCancelled, rw.cancelled && rw.Handle == "", endedByCancel(rw):
		out.State, out.Outcome, out.Handle = protocol.AcquireCancelled, computeapi.AcquireOutcomeCancelled, ""
	case rw.Handle != "" && rw.Ended != "":
		out.State, out.Outcome = protocol.AcquireReady, computeapi.AcquireOutcomeEnded
	case rw.Handle != "" && rw.State == stateReady && !rw.recovered:
		out.State, out.Outcome = protocol.AcquireReady, computeapi.AcquireOutcomeReady
		h := detachedResult(ref.b, rw)
		if j != nil && j.finished() && j.err == nil {
			if got, ok := j.res.(computeapi.RunTargetHandle); ok && got.Handle == rw.Handle {
				h = got
			}
		}
		out.Result = &h
	default:
		out.Outcome = computeapi.AcquireOutcomeUnknown
	}
	return out, nil
}

// detachedResult is a checked box's answer from its row, for a daemon that
// restarted since: net and placement as the acquire checked them before the
// row said ready, and no word of which volumes were new.
func detachedResult(b computeapi.RunTarget, rw row) computeapi.RunTargetHandle {
	h := rw.RunTargetHandle
	var asked struct {
		Net       string
		Placement *computeapi.BoxPlacement
	}
	if json.Unmarshal([]byte(rw.request), &asked) == nil {
		if asked.Net == computeapi.NetOff {
			h.Net = asked.Net
		}
		h.Placement = placementReceipt(b, rw, computeapi.AcquireRunTargetRequest{Placement: asked.Placement}, false)
	}
	return h
}

// closeDetached ends a detached acquire's row that has no handle: refused
// with err, or cancelled (nil). The row stays.
func closeDetached(ctx context.Context, db *sql.DB, target, requestID string, err error, now string) error {
	state, why, code, data := stateCancelled, "", "", ""
	var e *api.Error
	if errors.As(err, &e) {
		state, why, code, data = stateRefused, e.Message, e.Code, string(e.Data)
	}
	_, xerr := db.ExecContext(ctx, `UPDATE run_handles SET state=?, cancelled=CASE WHEN ? THEN 1 ELSE cancelled END, why=?, why_code=?, publish=?, ended=?
WHERE target=? AND request_id=? AND state=? AND COALESCE(handle,'')=''`, state, state == stateCancelled, why, code, data, now, target, requestID, stateAcquiring)
	return xerr
}

// dropRefused forgets a detached acquire's recorded refusal, as the same
// request_id is acquired anew: it made nothing.
func dropRefused(ctx context.Context, db *sql.DB, target, requestID string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM run_handles WHERE target=? AND request_id=? AND state=?`, target, requestID, stateRefused)
	return err
}
