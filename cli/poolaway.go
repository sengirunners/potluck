package cli

// A job that holds a sandbox and finds its pool not answering: a call answered
// with the code unavailable (the pool's home restarting, the tunnel in front of
// it down, this machine's daemon restarting) is asked again, with backoff,
// until it gets an answer or the pool has not answered for jobAwayFor. Only
// agent-task waits so (boxJobOptions.away). Every call it waits with is the
// same call when sent again: an exec writes the same bytes or only reads (as
// boxpush.Retry already sends one again), a spawn carries the acquire's
// request id (the same pid, nothing started twice), a credential goes to the
// same box under the same name.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sengirunners/potluck/boxpush"
	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
)

// jobAwayFor is how long a job that holds a sandbox waits for a pool that does
// not answer, from its first unanswered call: well past a planned restart of a
// pool's home (about 90 s). The sandbox's lease (agentTaskLease) outlasts it.
var jobAwayFor = 5 * time.Minute

// agentTaskKeptFor is about how long a sandbox that agent-task kept, having
// given up on its pool, has left of its lease: time to copy the work out of it
// by hand, or to extend it.
const agentTaskKeptFor = 10 * time.Minute

// agentTaskLease is the lease agent-task asks for its sandbox and renews
// every runRenewEvery: the last renewal may have got through a minute before
// the pool stopped answering, and jobAwayFor later the task gives up, with
// agentTaskKeptFor left. A client that dies holds its sandbox that long.
func agentTaskLease() time.Duration { return jobAwayFor + runRenewEvery + agentTaskKeptFor }

// awayPauseMost is the longest pause between two asks of a pool that does not
// answer; the first is a second, and each one after doubles.
const awayPauseMost = 15 * time.Second

// poolAway says err is the pool not answering: the code unavailable, by the
// code alone (the words are whichever transport's), and not an acquire's
// refusal marked as having made nothing (computeapi.RefusedBeforeRecord: its
// driver refused, it is not available, no room), which is an answer.
func poolAway(err error) bool {
	_, answered := computeapi.RefusedBeforeRecord(err)
	return api.IsCode(err, api.CodeUnavailable) && !answered
}

// awayWait is one job's wait for its pool, shared by the calls it makes, so
// that calls one after another wait out one outage once, not each all of it.
// A nil *awayWait waits for nothing: every call is sent once, as before.
type awayWait struct {
	say   func(string) // a line when the pool stops answering, and one when it answers again
	mu    sync.Mutex
	since time.Time // when the pool stopped answering (clockNow); zero while it answers
}

// limit is how long w waits: jobAwayFor, 0 for nil.
func (w *awayWait) limit() time.Duration {
	if w == nil {
		return 0
	}
	return jobAwayFor
}

// again records how a call to the pool ended, and says whether to send it
// again: it was answered unavailable, and the pool has not answered for less
// than jobAwayFor, counted from when it stopped answering or, if that is
// earlier, from first, this caller's first failure (an answer to another call
// in between does not make one caller wait longer). Any other answer, a
// refusal included, ends the outage and is final. A context's end is no answer.
func (w *awayWait) again(err error, first time.Time) bool {
	if w == nil || jobAwayFor <= 0 || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := clockNow()
	var ae *api.Error
	if err == nil || errors.As(err, &ae) && !poolAway(err) {
		if !w.since.IsZero() {
			w.tell(fmt.Sprintf("the pool answers again, after %v", now.Sub(w.since).Round(time.Second)))
		}
		w.since = time.Time{}
		return false
	}
	if !poolAway(err) {
		return false
	}
	if w.since.IsZero() {
		w.since = now
		w.tell(fmt.Sprintf("the pool does not answer (%v); asking again for up to %v", err, jobAwayFor))
	}
	from := w.since
	if !first.IsZero() && first.Before(from) {
		from = first
	}
	return now.Sub(from) < jobAwayFor
}

func (w *awayWait) tell(line string) {
	if w.say != nil {
		w.say(line)
	}
}

// do calls f until again says not to, pausing between calls (a second, then
// twice as long each time, up to awayPauseMost); ctx's end, a Ctrl-C's
// included, stops it at once. It answers f's last error.
func (w *awayWait) do(ctx context.Context, f func(context.Context) error) error {
	var first time.Time
	for pause := time.Second; ; pause = min(2*pause, awayPauseMost) {
		err := f(ctx)
		if first.IsZero() {
			first = clockNow()
		}
		if ctx.Err() != nil || !w.again(err, first) {
			return err
		}
		if clockSleep(ctx, pause) != nil {
			return err
		}
	}
}

// exec is e with each call through do.
func (w *awayWait) exec(e boxpush.ExecFunc) boxpush.ExecFunc {
	if w == nil {
		return e
	}
	return func(ctx context.Context, req computeapi.ExecRunTargetRequest) (x computeapi.RunTargetExec, err error) {
		err = w.do(ctx, func(ctx context.Context) error {
			x, err = e(ctx, req)
			return err
		})
		return x, err
	}
}
