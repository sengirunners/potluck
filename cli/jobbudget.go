package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/sengirunners/potluck/roomwait"
)

// jobBudget is a time no part of a job may run past (agent-task --within).
// nil: none, and every bound below is the job's own.
// It is kept on two clocks and ends at the first: the monotonic one stops
// while this machine sleeps, and the wall one can be set back.
type jobBudget struct{ end, wall time.Time }

// newJobBudget is d from start, a clockNow.
func newJobBudget(start time.Time, d time.Duration) *jobBudget {
	return &jobBudget{end: start.Add(d), wall: wallNow().Add(d - clockNow().Sub(start))}
}

// wallNow is the wall clock alone (tests replace it).
var wallNow = func() time.Time { return clockNow().Round(0) }

// What a job in a budget keeps back once its command's time is over, after
// its finishGrace: copying its work back, then ending its sandbox.
const (
	jobCollectFor = 30 * time.Second
	jobEndFor     = 30 * time.Second
)

// jobEndLeast is how long the end of a sandbox is asked for even with the
// budget gone: one unasked would hold its machine until its lease ends.
const jobEndLeast = 5 * time.Second

func (b *jobBudget) left() time.Duration {
	return min(b.end.Sub(clockNow()), b.wall.Sub(wallNow()))
}

// now is the time by the clock left goes by, for a wait within the budget.
func (b *jobBudget) now() time.Time { return b.wall.Add(-b.left()) }

// sleep waits d by that clock: a machine that slept through it does not wait
// the rest of it again.
func (b *jobBudget) sleep(ctx context.Context, d time.Duration) error {
	if b == nil || roomSleep != nil {
		return clockSleep(ctx, d)
	}
	for until := b.left() - d; ; {
		rest := b.left() - until
		if rest <= 0 {
			return ctx.Err()
		}
		if err := roomwait.Sleep(ctx, min(rest, 30*time.Second)); err != nil {
			return err
		}
	}
}

// ending is d, the bound of something that ends a sandbox, within the budget.
func (b *jobBudget) ending(d time.Duration) time.Duration {
	if b == nil {
		return d
	}
	return max(min(d, b.left()), jobEndLeast)
}

// collectFor bounds bringing a job's work back: jobCollectFor, and the wait
// for a pool that does not answer when the job waits for one (o.away) and was
// not cancelled (ctx: a Ctrl-C keeps to jobCollectFor), within what the budget
// leaves before the sandbox's end.
func (o boxJobOptions) collectFor(ctx context.Context) time.Duration {
	d := jobCollectFor
	if ctx.Err() == nil {
		d += o.away.limit()
	}
	if o.budget != nil {
		d = min(d, max(o.budget.left()-jobEndFor, jobCollectFor))
	}
	return d
}

// afterCommand is what o keeps back of its budget after its command.
func (o boxJobOptions) afterCommand() time.Duration {
	return o.finishGrace + jobCollectFor + jobEndFor
}

// commandTime is how long o's command may run if it starts now: its timeout,
// or what the budget leaves it, which must be at least runLeast.
func (o boxJobOptions) commandTime() (time.Duration, error) {
	if o.budget == nil {
		return o.timeout, nil
	}
	run := min(o.timeout, o.budget.left()-o.afterCommand())
	if run < o.runLeast {
		return 0, fmt.Errorf("--within leaves the command %v, too little to start it (at least %v)", max(run, 0).Round(time.Second), o.runLeast)
	}
	return run, nil
}

// setupContext bounds getting a sandbox and starting the command in it, so
// that a machine that hangs cannot take the command's time or the budget.
func (o boxJobOptions) setupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if o.budget == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, o.budget.left()-o.afterCommand()-o.runLeast)
}

// late is err, saying so when it came of setup's bound and not of ctx's end.
func (o boxJobOptions) late(ctx, setup context.Context, err error) error {
	if err == nil || ctx.Err() != nil || setup.Err() == nil {
		return err
	}
	return fmt.Errorf("--within ran out before the command started: %w", err)
}

// followFor is how long the command's output is followed before it is killed
// from here.
func (o boxJobOptions) followFor() time.Duration {
	d := o.timeout + o.finishGrace + jobKillGrace
	if o.budget != nil {
		d = min(d, o.budget.left()-jobCollectFor-jobEndFor)
	}
	return d
}

// followLeft is what is left until deadline, or until the budget must turn to
// what follows the command.
func (o boxJobOptions) followLeft(deadline time.Time) time.Duration {
	d := time.Until(deadline)
	if o.budget != nil {
		d = min(d, o.budget.left()-jobCollectFor-jobEndFor)
	}
	return d
}

// timeLimit names what ended a command that ran too long.
func (o boxJobOptions) timeLimit() string {
	if o.budget != nil {
		return fmt.Sprintf("the time --timeout and --within gave it (at most %v)", o.timeout.Round(time.Second))
	}
	return fmt.Sprintf("--timeout %v", o.timeout)
}
