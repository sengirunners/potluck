package cli

// potluck run (copied from zm's cmd/zm job.go, "zm job run"): run a command
// at this checkout's commit in a fresh sandbox and wait for it. Place and
// start a sandbox (as sandbox create), push the commit (boxpush), start the
// command in the background, follow its output, answer its exit code, end
// the sandbox.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/signal"
	"slices"
	"strings"
	"time"

	"github.com/sengirunners/potluck/agenttasks"
	"github.com/sengirunners/potluck/boxpush"
	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/depscli"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/ids"
	"github.com/sengirunners/potluck/placement"
	"github.com/sengirunners/potluck/pushbase"
)

// Timing: the lease planned covers the push and the command with room to
// spare (run_lease.go asks it short and renews it); a command the driver
// did not end by its timeout is killed jobKillGrace later; output calls
// failing in a row for jobLostAfter mean its status is asked (followOn).
var (
	jobLeaseSlack = 10 * time.Minute
	jobKillGrace  = 90 * time.Second
	jobLostAfter  = 2 * time.Minute
)

// boxJobOptions is what boxJob needs: where the box goes, how long the
// command may run, and where its output goes.
type boxJobOptions struct {
	started  time.Time // command entry, before local prompt/dependency preparation
	timing   *jobTiming
	base     *pushbase.Plan
	want     computeclient.BoxWant
	database string
	image    string
	timeout  time.Duration
	// finishGrace reserves time after the command deadline for in-box cleanup.
	finishGrace time.Duration
	// drain is how long a command sent TERM on Ctrl-C has to end by itself,
	// its output still followed, before KILL (0: stop following at once).
	drain time.Duration
	// budget, when set, bounds the whole job, and runLeast is the least time
	// the command must still have to be started (jobbudget.go).
	budget   *jobBudget
	runLeast time.Duration
	// runAgain is what the budget must have left for the job to be run again
	// should its box turn out lost (0: it will not be): followOn waits to
	// know for that long.
	runAgain time.Duration
	keep     bool
	// deps are the dependency layers the box is acquired with (depscli).
	deps      []computeapi.BoxDeps
	depsWaitS *int
	// placement, when set, is the box's exact placement (agent-task's
	// --image-digest, --vm): asked of the acquire, and its receipt checked
	// before anything starts in the box; a box whose receipt fails is
	// released, --keep or not (agenttasks.VerifyReceipt).
	placement *computeapi.BoxPlacement
	// room is how long the acquire waits while every machine that fits has
	// no room now (--wait; roomwait); 0 fails at once.
	room time.Duration
	// roomNote, when set, is said once before the first line of the wait
	// for room (what the task checks only after the wait).
	roomNote string
	// under is the project's directory in the checkout ("" its top) when a
	// layer is mounted there by default: run's command runs there, beside it.
	under         string
	out           io.Writer   // the command's stdout
	errw          io.Writer   // its stderr and the program's own lines
	stdoutDropped func(int64) // capture consumers need to know when stdout is incomplete
	p             prefix      // how the program names Potluck's commands (Host.Prefix)
	// collect, when set, runs once the command ended with an exit code (any,
	// 124 included; err is what following it answered), or once its exit
	// could not be read (r.unread; r.Exit nil), before the box is
	// released. While the box refuses to say it, followOn tries collect too,
	// until it answers r.collected. The result and error it answers are boxJob's, and keep
	// true keeps the box as --keep does.
	collect func(ctx context.Context, bx acquiredBox, r jobResult, err error) (_ jobResult, keep bool, _ error)
	// again, when set, is how boxJob learns of another Ctrl-C while it ends a
	// sandbox that may have been made: ctx comes back cancelled by it (nil:
	// the process's signals, caughtSignals).
	again func(ctx context.Context) (context.Context, context.CancelFunc)
	// away, when set, waits out a pool that does not answer once the box is
	// held (poolaway.go): the start's calls, the output followed, the work
	// brought back and the end of the box are asked again for up to
	// jobAwayFor; a job that gives up on the pool keeps its box (nil: a call
	// the pool does not answer is final, as for run).
	away *awayWait
	// placeAway, when set (an agent-task rerun), waits out a pool that does
	// not answer an acquire whose answer may have been lost: it is asked
	// again under its request id, which answers the sandbox it made, and
	// that sandbox is ended, so a rerun placed again holds only one.
	placeAway *awayWait
	// leaseFor is the short lease a renewed sandbox is asked for (0: runLeaseTTL).
	leaseFor time.Duration
}

// shortLease is the lease o's sandbox is asked for and renewed by.
func (o boxJobOptions) shortLease() time.Duration {
	if o.leaseFor > 0 {
		return o.leaseFor
	}
	return runLeaseTTL
}

// unsent marks a start's failure before the job's command was sent to the
// box: nothing of the job runs there, so the box is ended, never kept for it.
type unsent struct{ error }

func (e unsent) Unwrap() error { return e.error }

// untilAgain is ctx, cancelled by another Ctrl-C (o.again).
func (o boxJobOptions) untilAgain(ctx context.Context) (context.Context, context.CancelFunc) {
	if o.again != nil {
		return o.again(ctx)
	}
	return signal.NotifyContext(ctx, caughtSignals()...)
}

// acquiredBox is a box boxJob holds: its binding, id and handle, and the
// acquire's request id (a spawn in it may reuse it as its own).
type acquiredBox struct{ target, id, handle, key string }

// boxStart starts a job's command in a box just acquired and answers its pid.
type boxStart func(ctx context.Context, bx acquiredBox) (pid string, err error)

// boxJob places and acquires a box, starts the command in it, follows its
// output until it ends, and releases the box (unless o.keep), Ctrl-C
// included. r carries what the caller filled; it comes back filled as far
// as it got.
func boxJob(ctx context.Context, c *client.Client, o boxJobOptions, in jobResult, start boxStart) (r jobResult, err error) {
	if o.timing == nil {
		o.timing = newJobTiming(o.started)
	}
	defer func() { o.timing.result(&r, err) }()
	o.timing.deps = len(o.deps) > 0
	o.timing.enter("acquire")
	if o.base != nil {
		plan := *o.base
		observe := plan.ObserveFill
		plan.ObserveFill = func(d time.Duration) {
			o.timing.fill(d)
			if observe != nil {
				observe(d)
			}
		}
		o.base = &plan
	}
	r = in // named: the deferred end of the sandbox below sets Kept and Released on what is returned
	key := "job-" + strings.ToLower(ids.New())
	areq := computeapi.AcquireRunTargetRequest{RequestID: key, Database: o.database, Image: o.image, Template: o.want.Template, Net: o.want.Net,
		Deps: o.deps, DepsWaitS: o.depsWaitS, Placement: o.placement}
	var prepErr error // a refusal before the acquire: nothing was asked of that binding
	// planned is the lease the job is planned for (the end of the sandbox's
	// life); it is asked for a short lease of runLeaseTTL that this client
	// renews up to planned (run_lease.go), when the binding's driver renews
	// and the sandbox is not kept. leased says so; lifeCap is the binding's
	// lifetime cap (0: none known), which counts from the acquire.
	var planned, lifeCap time.Duration
	var leased bool
	short := o.shortLease()
	var offered computeapi.RunTargetView // the binding asked last, as it described itself
	var acquiring time.Time              // when the binding that answered was asked: its lifetime cap counts from there
	prep := func(ctx context.Context, target string, ar *computeapi.AcquireRunTargetRequest) error {
		prepErr, leased, lifeCap, acquiring = nil, false, 0, time.Now()
		offered = computeapi.RunTargetView{}
		ttl := o.timeout + jobLeaseSlack
		v, err := computeclient.DescribeRunTarget(ctx, c, target)
		if ctx.Err() != nil { // Ctrl-C before the acquire: nothing was asked
			prepErr = ctx.Err()
			return prepErr
		}
		if err == nil {
			offered = v
			lim := v.TTLMaxS
			if v.Describe != nil {
				lim = placement.LifeCap(lim, v.Describe.TTLMaxS)
			}
			lifeCap = time.Duration(lim) * time.Second
			if capd := lifeCap; lim > 0 && ttl > capd {
				if o.timeout+o.finishGrace+2*time.Minute > capd {
					// Nothing asked of it: the next binding may fit.
					return &computeclient.Misfit{Err: api.Errorf(api.CodeBadRequest, "--timeout %v does not fit %s's lifetime cap of %v (with two minutes to start it)", o.timeout, target, capd)}
				}
				ttl = capd
			}
			leased = !o.keep && ttl > short && v.Describe != nil && slices.Contains(v.Describe.Verbs, "renew") // the protocol's verb
		}
		if err := depscli.ImageOK(ctx, c, target, ar.Image, ar.Deps); err != nil {
			prepErr = err
			return err
		}
		planned = ttl
		if leased {
			ttl = short
		}
		ar.TTLS = int(ttl / time.Second)
		// This client renews the short lease itself: said so, the daemon's
		// sweep (which renews a handle whose holder session lives) does not
		// keep the sandbox up after this process dies.
		ar.SelfRenew = leased
		return nil
	}
	// areq comes back as the last ask sent it (ttl_s and self_renew as prep
	// set them): the interrupt below asks it again, the same.
	wait := o.roomWait()
	if say := wait.Say; say != nil && o.roomNote != "" {
		noted := false
		wait.Say = func(line string) {
			if !noted {
				noted = true
				say(o.roomNote)
			}
			say(line)
		}
	}
	setup, endSetup := o.setupContext(ctx)
	defer endSetup()
	target, h, err := acquireRoom(setup, wait, c, o.want, &areq, prep, o.base) // room.go
	r.Target = target
	if target != "" { // placement was answered: a lost acquire's answer is waited for from now
		o.placeAway.again(nil, time.Time{})
	}
	unmade := target == "" || err == prepErr || computeclient.MadeNothing(err)
	err = o.late(ctx, setup, err)
	if err != nil && unmade { // nothing was made: nothing to end
		r.unmade = true
		return r.stopped(ctx, err)
	}
	if err != nil && (setup.Err() != nil || mayHaveMade(err)) {
		o.timing.enter("cleanup")
		// Ctrl-C while the sandbox was being made, or a failure after which
		// the daemon kept the request: it may be made all the same. The same
		// key answers that same sandbox: end it (run takes no key to retry with).
		interrupted := ctx.Err() != nil
		if interrupted {
			r.State = "interrupted"
		}
		first, what := err, err.Error()
		if interrupted {
			what = "interrupted while the sandbox was being made"
		}
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.budget.ending(5*time.Minute+depscli.Within(o.deps, o.depsWaitS)))
		defer cancel()
		actx, stopWaiting := o.untilAgain(actx)
		defer stopWaiting()
		stopHint := "Ctrl-C to stop waiting"
		if interrupted {
			stopHint = "Ctrl-C again to stop waiting"
		}
		fmt.Fprintf(o.errw, "%s: ending the sandbox that may have been made (request id %s; %s: it then ends at its lease)\n", o.p.name(), key, stopHint)
		// A rerun waits out a pool that does not answer: the sandbox is found
		// and ended before another is asked for (placeAway; nil asks once).
		if err = o.placeAway.do(actx, func(ctx context.Context) error {
			h, err = computeclient.AcquireRunTarget(ctx, c, target, areq)
			return err
		}); err != nil {
			if computeclient.MadeNothing(err) {
				// The daemon forgot the request: nothing was made, nothing to end.
				r.unmade = true
				return r.stopped(ctx, fmt.Errorf("%s (asked again, it made nothing): %w", what, err))
			}
			return r, fmt.Errorf("%s; the sandbox may still come up (request id %s, it ends at its lease): %w", what, key, err)
		}
		r.Handle = h.Handle
		_, id, _ := computeclient.SplitBoxHandle(h.Handle)
		if err := releaseBox(actx, c, target, id, nil); err != nil {
			return r, fmt.Errorf("%s; could not end %s (it ends at its lease): %w", what, sandboxID(h.Handle), err)
		}
		r.Released, r.unmade = true, true // nothing is held
		if interrupted {
			return r, errInterrupted
		}
		return r, fmt.Errorf("%w (the sandbox it made is ended)", first)
	}
	if err != nil {
		return r, err
	}
	r.Handle, r.Deps = h.Handle, h.Deps
	r.host, r.size = offered.Host, computeapi.RunTargetSize{Name: h.Size}
	if d := offered.Describe; d != nil && d.Size != nil {
		r.size = *d.Size
	}
	if o.placement != nil {
		r.Placement = h.Placement
		if verr := agenttasks.VerifyReceipt(*o.placement, h.Placement); verr != nil {
			return r, endUnplaced(ctx, c, o, target, h.Handle, &r, verr)
		}
	}
	depscli.Print(o.errw, o.p.name(), o.deps, h.Deps)
	sid := sandboxID(h.Handle)
	_, id, _ := computeclient.SplitBoxHandle(h.Handle)
	stopRenew := func() error { return nil }
	if leased {
		end := time.Now().Add(planned) // the sandbox's life counts from when it was made
		if capEnd := acquiring.Add(lifeCap); lifeCap > 0 && capEnd.Before(end) {
			end = capEnd // the cap counts from the acquire, whenever the sandbox came up
		}
		stopRenew = keepLease(ctx, c, target, id, end, short)
	}
	defer func() {
		o.timing.enter("cleanup")
		if rerr := stopRenew(); rerr != nil {
			fmt.Fprintf(o.errw, "%s: the last renewal of %s's lease failed (a lease runs %v from the last that got through): %v\n", o.p.name(), sid, short, rerr)
		}
		if o.keep {
			r.Kept = true
			if r.boxLost {
				fmt.Fprintf(o.errw, "%s: lost sandbox %s left unreleased by --keep (%s ends it)\n", o.p.name(), sid, o.p.cmd("sandbox rm "+sid))
				return
			}
			fmt.Fprintf(o.errw, "%s: kept %s (%s -- ...; %s ends it)\n", o.p.name(), sid, o.p.cmd("sandbox exec "+sid), o.p.cmd("sandbox rm "+sid))
			return
		}
		// Ended whatever happened, Ctrl-C included: on a context of its own;
		// once the pool did not answer, a Ctrl-C stops asking again.
		if rerr := o.releaseJobBox(ctx, c, target, id, sid); rerr != nil {
			fmt.Fprintf(o.errw, "%s: could not end %s (it ends at its lease): %v\n", o.p.name(), sid, rerr)
			return
		}
		r.Released = true
	}()
	o.timing.enter("start")
	bx := acquiredBox{target: target, id: id, handle: h.Handle, key: key}
	pid, err := start(setup, bx)
	if err != nil {
		if o.budget != nil && ctx.Err() == nil { // agent-task may run it again: say whether the box went, and why
			if l := lostBoxOf(ctx, c, bx, lostBoxWait); l != nil {
				r.State, r.boxLost, r.Lost = "lost", true, l
				return r, l.explain(err, sid)
			}
		}
		if o.away != nil && poolAway(err) && ctx.Err() == nil && !errors.As(err, new(unsent)) {
			// The command was sent, and may be at work in the box: it is not
			// ended blind, and ends at its lease. A box in which nothing was
			// sent is ended as usual.
			o.keep = true // read by the deferred end of the sandbox above
			r, err = r.stopped(ctx, o.late(ctx, setup, err))
			return r, fmt.Errorf("%w; the pool did not answer, so sandbox %s is kept until its lease ends (%s ends it)", err, sid, o.p.cmd("sandbox rm "+sid))
		}
		return r.stopped(ctx, o.late(ctx, setup, err))
	}
	r.PID = pid
	o.timing.spawned()
	by := clockNow().Add(o.followFor())
	var page computeapi.OutputRunTargetRequest // how far its output was read
	r, err = follow(ctx, c, bx, o, time.Now().Add(o.followFor()), &page, r)
	if r.State == "lost" || o.collect == nil && r.killed() { // a collect asks for itself, once its copy fails
		var end boxEnd
		if r.State != "lost" {
			end = boxEndOf(ctx, c, bx, lostBoxWait)
		} else {
			away := poolAway(err) // follow's last read: the pool did not answer
			r, end, err = o.followOn(ctx, c, bx, &page, by, r, err)
			// With no budget, a machine that does not answer is not kept waiting
			// for; a pool that did not answer for o.away's wait leaves the
			// work in the box, which collect tries for and keeps.
			unknown := !end.known() && !end.refused
			r.unread = r.unread || r.Exit == nil && r.State != "interrupted" && (end.up || o.budget != nil && unknown || o.away != nil && (away || poolAway(err)) && unknown)
		}
		r.takenAway = end.released
		if l := end.lost; l != nil {
			r, err = r.lostTo(l), l.explain(err, sid)
		}
	}
	if o.collect == nil || r.Exit == nil && (!r.unread || r.collected) {
		return r, err
	}
	var keep bool
	o.timing.enter("collect")
	r, keep, err = o.collect(ctx, bx, r, err)
	o.keep = o.keep || keep // read by the deferred end of the sandbox above
	return r, err
}

// errUnreadAtEnd is output that could not be read when the command's time was
// over: it may have ended in time, unseen.
var errUnreadAtEnd = errors.New("the command's time was over")

// errNoExit is a command that is over, with nobody to say how it ended.
var errNoExit = errors.New("the command ended with no exit code (lost: its sandbox went); not a pass")

// followPause is between two asks for a box that does not answer, and the
// least time one that answers again has to give its command's exit.
const followPause = 15 * time.Second

// followOn goes on with a command whose output was lost (r, err, as follow
// answered): that alone does not end its box, and a machine out of touch for
// a while comes back with the command at work, or done. It asks the box's
// status, and reads on from req while the box is up, until the command's end
// is seen, the box is known to have ended or its status is refused, or by has
// passed: a command still unread then is killed, a timeout. A box that does
// not answer either is given up on: without a budget, once it was silent for
// jobLostAfter; in one, at by, or later while it has more than o.runAgain
// left. The box is left as it is.
func (o boxJobOptions) followOn(ctx context.Context, c *client.Client, bx acquiredBox, req *computeapi.OutputRunTargetRequest, by time.Time, r jobResult, err error) (jobResult, boxEnd, error) {
	silentBy := func() time.Time {
		if boxpush.Transient(err) { // follow waited that long already
			return clockNow()
		}
		return clockNow().Add(jobLostAfter) // refused at once, as by a host that restarts
	}
	silent := silentBy()
	overtime := func() (jobResult, error) {
		signalJob(context.WithoutCancel(ctx), c, bx, r.PID, "KILL")
		r.State = "timeout"
		return r, fmt.Errorf("the command's time (%s) is over and it was killed; its exit was not read: %v", o.timeLimit(), err)
	}
	// The first ask waits for a host that records an end late.
	end := boxEndOf(ctx, c, bx, lostJobWait)
	for said := false; ; said = true {
		if ctx.Err() != nil && !end.known() {
			end = o.endAfterInterrupt(ctx, c, bx)
		}
		left := by.Sub(clockNow())
		switch {
		case end.known(), end.up && ctx.Err() == nil && errors.Is(err, errNoExit):
			return r, end, err
		case end.up:
			r, err = follow(ctx, c, bx, o, time.Now().Add(max(left, followPause)), req, r)
			if r.State != "lost" {
				return r, end, err
			}
			// Its box just said it is up, so a refusal now is about the
			// command: only its work, not its exit, is worth waiting for.
			refused := !boxpush.Transient(err)
			if refused && o.collect == nil {
				return r, end, err
			}
			if refused {
				if got, _, gerr := o.collect(ctx, bx, r, err); got.collected {
					return got, end, gerr
				}
			}
			if left = by.Sub(clockNow()); left <= 0 {
				if !refused && !errors.Is(err, errNoExit) {
					r, err = overtime()
				}
				return r, end, err
			}
			silent = silentBy()
		case ctx.Err() != nil:
			r.State = "interrupted"
			return r, end, errors.New("interrupted while the sandbox did not answer")
		case end.refused:
			return r, end, err
		case o.budget == nil && !clockNow().Before(silent),
			left <= 0 && (o.runAgain == 0 || o.budget.left()-followPause < o.runAgain):
			if errors.Is(err, errUnreadAtEnd) {
				r, err = overtime()
			}
			return r, end, err
		}
		if !said {
			fmt.Fprintf(o.errw, "%s: the output of %s stopped: asking until it goes on, or the sandbox is known to have ended\n", o.p.name(), sandboxID(bx.handle))
		}
		pause := followPause
		if left > 0 {
			pause = min(pause, left)
		}
		if o.budget.sleep(ctx, pause) == nil {
			actx, cancel := context.WithTimeout(ctx, 10*time.Second)
			end, _ = boxEndNow(actx, c, bx)
			cancel()
		}
	}
}

// endAfterInterrupt asks a box's status once though ctx was cancelled by a
// Ctrl-C: one that is up still has a command to stop. Another Ctrl-C cuts it.
func (o boxJobOptions) endAfterInterrupt(ctx context.Context, c *client.Client, bx acquiredBox) boxEnd {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lostJobWait)
	defer cancel()
	actx, stop := o.untilAgain(actx)
	defer stop()
	end, _ := boxEndNow(actx, c, bx)
	return end
}

// follow pages the command's output, from req's offsets, until it ends,
// Ctrl-C, or deadline. A pool that does not answer is waited for as o.away
// says, the command at work meanwhile; then the reads go on from where they
// stopped, so nothing is written twice.
func follow(ctx context.Context, c *client.Client, bx acquiredBox, o boxJobOptions, deadline time.Time, req *computeapi.OutputRunTargetRequest, r jobResult) (jobResult, error) {
	req.PID, req.MaxBytes = r.PID, 256<<10
	var failing, away time.Time // when the reads began to fail, the second by the clock of waits
	var failed error            // the last read's, nil once one got through
	pause := time.Second        // the next pause for a pool that does not answer
	lost := func() (jobResult, error) {
		r.State = "lost"
		return r, fmt.Errorf("the command's output is gone (lost, never a pass): %w", failed)
	}
	for {
		if ctx.Err() != nil {
			return o.interrupt(c, bx, *req, deadline, r), errors.New("interrupted: the command was stopped")
		}
		left := o.followLeft(deadline)
		if left < 0 {
			if failed != nil {
				failed = fmt.Errorf("%w: %w", errUnreadAtEnd, failed)
				return lost()
			}
			signalJob(context.WithoutCancel(ctx), c, bx, r.PID, "KILL")
			r.State = "timeout"
			return r, fmt.Errorf("the command outlived %s and was killed", o.timeLimit())
		}
		req.WaitS = max(min(20, int(left/time.Second)), 0)
		p, err := computeclient.RunTargetOutput(ctx, c, bx.target, bx.id, *req)
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			if failed == nil {
				failing, away = time.Now(), clockNow()
			}
			failed = err
			if o.away.again(err, away) {
				_ = clockSleep(ctx, min(pause, max(left, 0)))
				pause = min(2*pause, awayPauseMost)
				continue
			}
			if !boxpush.Transient(err) || time.Since(failing) > jobLostAfter {
				return lost()
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		failed, pause = nil, time.Second
		o.away.again(nil, time.Time{})
		for _, d := range []struct {
			n    int64
			what string
		}{{p.DroppedStdout, "stdout"}, {p.DroppedStderr, "stderr"}} {
			if d.n > 0 {
				fmt.Fprintf(o.errw, "%s: %d bytes of %s are no longer kept\n", o.p.name(), d.n, d.what)
			}
		}
		if p.DroppedStdout > 0 && o.stdoutDropped != nil {
			o.stdoutDropped(p.DroppedStdout)
		}
		_, _ = io.WriteString(o.out, p.Stdout)
		_, _ = io.WriteString(o.errw, p.Stderr)
		req.StdoutFrom, req.StderrFrom = p.StdoutNext, p.StderrNext
		switch {
		case p.Running || p.Stdout != "" || p.Stderr != "":
			// A terminal status describes the process, not whether its output
			// fits this page. Drain through an empty terminal page.
		case p.Exit == nil:
			r.State = "lost"
			return r, errNoExit
		case *p.Exit == 124:
			r.State, r.Exit = "timeout", p.Exit
			return r, fmt.Errorf("the command ran past %s (exit 124)", o.timeLimit())
		default:
			r.State, r.Exit = "exited", p.Exit
			return r, nil
		}
	}
}

// signalJob sends a job's command sig, best effort: it answers how that went.
func signalJob(ctx context.Context, c *client.Client, bx acquiredBox, pid, sig string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := computeclient.SignalRunTarget(ctx, c, bx.target, bx.id, computeapi.SignalRunTargetRequest{PID: pid, Signal: sig})
	return err
}

// interrupt stops a command after a Ctrl-C: TERM, then up to o.drain, and in
// a budget no later than deadline, for it to end by itself, then KILL.
// Another Ctrl-C cuts the wait. r.unread comes back set when its output could
// not be read to its end though its box is up.
func (o boxJobOptions) interrupt(c *client.Client, bx acquiredBox, req computeapi.OutputRunTargetRequest, deadline time.Time, r jobResult) jobResult {
	again, stop := o.untilAgain(context.Background())
	defer stop()
	// A TERM the pool did not answer is sent again while the drain lasts.
	termed := !poolAway(signalJob(again, c, bx, r.PID, "TERM"))
	term := func(ctx context.Context) {
		if !termed {
			termed = !poolAway(signalJob(ctx, c, bx, r.PID, "TERM"))
		}
	}
	r.State = "interrupted"
	if o.drain == 0 {
		return r
	}
	by := time.Now().Add(o.drain)
	if o.budget != nil && deadline.Before(by) {
		by = deadline
	}
	var ended, unread bool
	if r.Exit, ended, unread = drained(again, c, bx, o, req, by, term); ended {
		return r
	}
	signalJob(context.Background(), c, bx, r.PID, "KILL")
	if unread {
		ctx, cancel := context.WithTimeout(again, lostJobWait)
		defer cancel()
		end, _ := boxEndNow(ctx, c, bx)
		r.unread = end.up && again.Err() == nil
	}
	return r
}

// drained follows a command sent TERM until it ends (its exit, true), deadline
// passes, or again, a context of its own that another Ctrl-C cancels, ends. A
// failure to read its output is tried again, unless it is a refusal and the
// box is not up; unread says the last read failed. term runs before each
// read, within deadline: it sends TERM again if the pool did not answer the
// last one.
func drained(again context.Context, c *client.Client, bx acquiredBox, o boxJobOptions, req computeapi.OutputRunTargetRequest, deadline time.Time, term func(context.Context)) (_ *int, ended, unread bool) {
	fmt.Fprintf(o.errw, "%s: sent TERM; waiting up to %s for it to end (Ctrl-C again to stop it now)\n", o.p.name(), max(time.Until(deadline), 0).Round(time.Second))
	unread = true // until a read gets through
	for time.Now().Before(deadline) && again.Err() == nil {
		req.WaitS = max(min(20, int(time.Until(deadline)/time.Second)), 0)
		ctx, cancel := context.WithDeadline(again, deadline)
		term(ctx)
		p, err := computeclient.RunTargetOutput(ctx, c, bx.target, bx.id, req)
		up := err == nil || boxpush.Transient(err)
		if !up && ctx.Err() == nil {
			end, _ := boxEndNow(ctx, c, bx)
			up = end.up
		}
		cut := ctx.Err() != nil
		cancel()
		if err != nil {
			if !up || cut {
				return nil, false, unread || !cut
			}
			unread = true
			select {
			case <-again.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		unread = false
		if p.DroppedStdout > 0 && o.stdoutDropped != nil {
			o.stdoutDropped(p.DroppedStdout)
		}
		_, _ = io.WriteString(o.out, p.Stdout)
		_, _ = io.WriteString(o.errw, p.Stderr)
		req.StdoutFrom, req.StderrFrom = p.StdoutNext, p.StderrNext
		if !p.Running && p.Stdout == "" && p.Stderr == "" {
			return p.Exit, true, false
		}
	}
	return nil, false, unread
}

// releaseFor is how long the end of the job's box is asked again for:
// runReleaseFor, or as long as o waits for a pool that does not answer; after
// a Ctrl-C (ctx ended), runReleaseFor alone, as a cancel promises.
func (o boxJobOptions) releaseFor(ctx context.Context) time.Duration {
	if ctx.Err() != nil {
		return runReleaseFor
	}
	return max(runReleaseFor, o.away.limit())
}

func (o boxJobOptions) releaseJobBox(ctx context.Context, c *client.Client, target, id, sid string) error {
	d := o.releaseFor(ctx)
	ctx = context.WithoutCancel(ctx)
	if o.budget != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.budget.ending(d))
		defer cancel()
	}
	return releaseBoxFor(ctx, c, target, id, d, func(ctx context.Context) (context.Context, context.CancelFunc) {
		fmt.Fprintf(o.errw, "%s: the pool did not answer the end of %s; asking again for up to %v (Ctrl-C to stop: it then ends at its lease)\n", o.p.name(), sid, d)
		return o.untilAgain(ctx)
	})
}

// endUnplaced ends a box whose placement receipt failed, before anything
// started in it and whatever --keep says: it is never handed out.
func endUnplaced(ctx context.Context, c *client.Client, o boxJobOptions, target, handle string, r *jobResult, verr error) error {
	o.timing.enter("cleanup")
	_, id, _ := computeclient.SplitBoxHandle(handle)
	if err := o.releaseJobBox(ctx, c, target, id, sandboxID(handle)); err != nil {
		return fmt.Errorf("%w; could not end %s (it ends at its lease): %v", verr, sandboxID(handle), err)
	}
	r.Released = true
	return verr
}
