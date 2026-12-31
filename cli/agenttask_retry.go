package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/protocol"
)

// retryPolicy is what a task asked for: how many reruns after a lost box, and
// whether one more may go to a larger size after a kill for memory. Both need
// within, the bound of everything.
type retryPolicy struct {
	lost   int
	grow   bool
	within time.Duration
}

func (p retryPolicy) on() bool { return p.lost > 0 || p.grow }

// retryUsed is what of a policy is spent.
type retryUsed struct {
	lost int
	grew bool
}

// attemptEnd is how an attempt ended, as far as a rerun depends on it.
type attemptEnd struct {
	state  string   // the job's
	exit   *int     // its command's, when one was seen
	lost   *lostBox // how the box ended, when its status said: nothing else shows that it did
	result bool     // the agent's own result was read from the box
	away   bool     // a rerun got no box, and none was made: its machine is not in the pool now
}

// retryDecision is whether the task runs again: on a larger size (grow), else
// on the same one after hold. why is the reason either way, "" for an attempt
// no retry flag is about.
type retryDecision struct {
	again, grow bool
	hold        time.Duration
	why         string
}

// lostHolds are the waits before each rerun after a lost box; the last one
// repeats. A machine that lost one box often loses the next.
var lostHolds = []time.Duration{0, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute}

// decideRetry is the one rule for running a task again. It reruns only a task
// whose box is gone and whose command was not seen to finish: an agent may
// have acted outside its box, and two must never run at once.
func decideRetry(p retryPolicy, used retryUsed, e attemptEnd) retryDecision {
	no := func(why string) retryDecision { return retryDecision{why: why} }
	code := ""
	if e.lost != nil {
		code = e.lost.Code
	}
	noneLeft := fmt.Sprintf("no rerun is left (--retry-lost %d)", p.lost)
	hold := lostHolds[min(used.lost, len(lostHolds)-1)]
	switch {
	case e.away && p.on() && used.lost >= p.lost:
		return no(noneLeft)
	case e.away && p.on():
		return retryDecision{again: true, hold: hold, why: "its machine is not in the pool now"}
	case e.state != "lost" || !p.on():
		return no("")
	case e.exit != nil && *e.exit < 128:
		return no(fmt.Sprintf("its command had finished (exit %d) before the sandbox was lost", *e.exit))
	case e.result:
		return no("the agent's own result came back")
	case e.lost == nil:
		return no("nothing confirmed that its sandbox was lost, and two agents must not run at once")
	case e.lost.State != "lost" && e.lost.State != "reclaimed":
		return no("its sandbox is " + e.lost.State + ", which is not run again")
	case code == protocol.EndVolumeQuota:
		return no("the sandbox was ended for its volumes, and another would end the same way")
	case code == protocol.EndOutOfMemory && !p.grow:
		return no("it ran out of memory, and --grow-on-oom is not set")
	case code == protocol.EndOutOfMemory && used.grew:
		return no("it ran out of memory again on the larger size")
	case code != protocol.EndOutOfMemory && used.lost >= p.lost:
		return no(noneLeft)
	case code == protocol.EndOutOfMemory:
		return retryDecision{again: true, grow: true, why: "it ran out of memory"}
	}
	return retryDecision{again: true, hold: hold, why: "its sandbox was lost"}
}

// taskAttempt is one run of a task, in --json's attempts.
type taskAttempt struct {
	N       int      `json:"n"`
	Box     string   `json:"box,omitempty"`  // its handle
	Size    string   `json:"size,omitempty"` // the size's name
	State   string   `json:"state"`
	Exit    *int     `json:"exit,omitempty"`
	Lost    *lostBox `json:"lost,omitempty"`
	Seconds float64  `json:"seconds"`
	Stdout  string   `json:"stdout_file,omitempty"`
	Ref     string   `json:"ref,omitempty"` // commits of it that came back
}

// String is an attempt in one line's words: "attempt 1 on c2m4: lost (why)".
func (t taskAttempt) String() string {
	if t.Box == "" {
		return fmt.Sprintf("attempt %d got no sandbox", t.N)
	}
	how := t.State
	if t.Lost != nil {
		how = t.Lost.String()
	}
	s := fmt.Sprintf("attempt %d on %s: %s", t.N, cmp.Or(t.Size, "a size not stated"), how)
	if t.Ref != "" {
		s += ", its commits are at " + t.Ref
	}
	return s
}

// taskAttemptLeast is the least time, for the sandbox and the agent
// together, an attempt is started with (less when --timeout is less).
var taskAttemptLeast = 5 * time.Minute

const (
	// taskAgentShare is the part of it the agent itself must still have once
	// its sandbox is ready.
	taskAgentShare = 5
	// taskRetryMost bounds --retry-lost; the holds make --within the real one.
	taskRetryMost = 100
)

// attemptLeast is taskAttemptLeast for o.
func (o agentTaskOptions) attemptLeast() time.Duration { return min(taskAttemptLeast, o.timeout) }

func (p *retryPolicy) addFlags(f *pflag.FlagSet) {
	f.IntVar(&p.lost, "retry-lost", 0, "run the task again in a fresh sandbox, up to this many times, when its sandbox was lost or taken back before the agent finished (needs --within; the reruns hold 0, 10, 20, then 40 minutes first)")
	f.BoolVar(&p.grow, "grow-on-oom", false, "run the task once more, on the next larger size offered, when its sandbox was recorded as killed for memory (needs --within)")
	f.DurationVar(&p.within, "within", 0, "the most time for everything together: waits for room, holds and every attempt (0: no limit)")
}

// checkRetry takes the retry flags before a prompt or a credential is read;
// the budget counts from entered.
func (o *agentTaskOptions) checkRetry(cmd *cobra.Command, entered time.Time) error {
	p := o.retry
	switch {
	case p.lost < 0 || p.lost > taskRetryMost:
		return fmt.Errorf("--retry-lost must be 0 to %d; nothing was placed", taskRetryMost)
	case p.within < 0 || p.within == 0 && cmd.Flags().Changed("within"):
		return errors.New("--within must be more than 0; nothing was placed")
	case p.on() && p.within == 0:
		return errors.New("--retry-lost and --grow-on-oom need --within, the most time for every attempt together; nothing was placed")
	case p.on() && o.keep:
		return errors.New("--keep is not taken with --retry-lost or --grow-on-oom: a rerun starts only once the last sandbox is gone; nothing was placed")
	case p.within == 0:
		return nil
	}
	o.finishGrace = agentTaskGrace // as agentTask sets it: what an attempt keeps back counts it
	if least := o.attemptLeast() + o.afterCommand(); p.within < least {
		return fmt.Errorf("--within %v is too short for one attempt: give at least %v; nothing was placed", p.within, least)
	}
	if o.stdoutFile != "" {
		for n := 2; n <= p.most(); n++ { // found now, not after an attempt was paid for
			if _, err := os.Lstat(attemptPath(o.stdoutFile, n)); err == nil {
				return fmt.Errorf("--stdout-file: attempt %d would write %s, which exists; nothing was placed", n, attemptPath(o.stdoutFile, n))
			}
		}
	}
	o.budget = newJobBudget(entered, p.within)
	return nil
}

// left says whether p allows another attempt after used.
func (p retryPolicy) left(used retryUsed) bool { return used.lost < p.lost || p.grow && !used.grew }

// most is how many attempts p allows.
func (p retryPolicy) most() int {
	if p.grow {
		return p.lost + 2
	}
	return p.lost + 1
}

// attemptPath is where attempt n writes the stdout --stdout-file path asks for.
func attemptPath(path string, n int) string {
	if n == 1 || path == "" {
		return path
	}
	return fmt.Sprintf("%s.%d", path, n)
}

// agentTaskWithin is agentTask in o's budget, run again as decideRetry says.
// Every attempt starts from the same commit, with a sandbox, a request id and
// a credential of its own; the answer is the last one's.
func agentTaskWithin(ctx context.Context, c *client.Client, o agentTaskOptions) (res agentTaskResult, err error) {
	if o.src, err = o.source(ctx); err != nil {
		res.Agent = o.adapter.Name
		res.jobResult, err = jobResult{State: "failed"}.stopped(ctx, err)
		newJobTiming(o.started).result(&res.jobResult, err)
		return res, err
	}
	o.finishGrace = agentTaskGrace
	least, reserve := o.attemptLeast(), o.afterCommand()
	o.runLeast = least / taskAgentShare
	o.want.Database, o.want.Deps = o.database != "", len(o.deps) > 0 // what the acquire asks: LargerBox needs it too
	var used retryUsed
	var attempts []taskAttempt
	path, timeout, room := o.stdoutFile, o.timeout, o.room
	// end is the task's end: err, with why it does not run again and how the
	// attempts before went.
	end := func(why string) (agentTaskResult, error) {
		if o.retry.on() {
			res.Attempts = attempts
		}
		if err == nil {
			return res, nil
		}
		if why != "" {
			err = fmt.Errorf("%w; not run again: %s", err, why)
		}
		if n := len(attempts); why != "" || n > 1 {
			said := make([]string, n)
			for i, a := range attempts {
				said[i] = a.String()
			}
			err = fmt.Errorf("%w (%s)", err, strings.Join(said, "; "))
		}
		res.Error = err.Error()
		return res, err
	}
	interrupted := func() (agentTaskResult, error) { // by Ctrl-C, between two attempts
		res.State, res.Lost, res.ErrorCode = "interrupted", nil, ""
		err = errors.New("interrupted before the task ran again")
		return end("")
	}
	// hold waits before the next attempt, as d says, or answers why the budget
	// has no time for it ("" too when ctx ended). line says what is waited for.
	hold := func(d retryDecision, line string) string {
		short := func(more string) string {
			return fmt.Sprintf("%s, but %v of --within is left%s: too little for one that needs at least %v", d.why, max(o.budget.left(), 0).Round(time.Second), more, least+reserve)
		}
		if left := o.budget.left(); left-d.hold < least+reserve {
			if d.hold > 0 {
				return short(fmt.Sprintf(" and the next attempt would wait %v first", d.hold))
			}
			return short("")
		}
		fmt.Fprintf(o.errw, "%s: %s %s\n", o.p.name(), line, afterHold(d.hold))
		if d.hold > 0 && o.budget.sleep(ctx, d.hold) == nil && o.budget.left() < least+reserve { // this machine slept
			return short("")
		}
		return ""
	}
	for n := 1; ; n++ {
		o.runAgain = 0
		if o.retry.left(used) {
			o.runAgain = least + reserve
		}
		spare := o.budget.left() - reserve
		o.stdoutFile, o.timeout, o.room = attemptPath(path, n), min(timeout, spare), min(room, spare-least)
		if n > 1 {
			o.started = time.Now()
			o.placeAway = &awayWait{say: func(line string) { fmt.Fprintf(o.errw, "%s: %s\n", o.p.name(), line) }}
		}
		res, err = agentTask(ctx, c, o)
		// A rerun whose placement the pool did not answer, and that holds no
		// sandbox, is placed again while the pool does not answer, for up to
		// jobAwayFor and within the budget; the first run fails at once, for its
		// caller to place again.
		for pause := time.Second; o.placeAway != nil && res.unmade && placingAway(err) && ctx.Err() == nil; pause = min(2*pause, awayPauseMost) {
			if !o.placeAway.again(err, time.Time{}) || o.budget.left()-pause < least+reserve || o.budget.sleep(ctx, pause) != nil {
				break
			}
			spare = o.budget.left() - reserve
			o.started, o.timeout, o.room = time.Now(), min(timeout, spare), min(room, spare-least)
			res, err = agentTask(ctx, c, o)
		}
		if !placingAway(err) {
			o.placeAway.again(nil, time.Time{}) // says that the pool answers again
		}
		if o.placeAway != nil && res.unmade && ctx.Err() != nil { // Ctrl-C while it waited
			res.jobResult, err = res.stopped(ctx, err)
			res.ErrorCode = ""
		}
		e := attemptEnd{state: res.State, exit: res.Exit, lost: res.Lost, result: res.gotResult, away: n > 1 && res.unmade && awayNow(err)}
		if res.takenAway { // whoever ended it did not want it to go on
			e.lost = &lostBox{State: "released"}
		}
		d := decideRetry(o.retry, used, e)
		at := taskAttempt{N: n, Box: res.Handle, Size: res.size.Name, State: res.State, Exit: res.Exit, Lost: res.Lost,
			Seconds: res.Seconds, Stdout: res.stdoutPath, Ref: cmp.Or(res.Ref, res.savedRef)}
		attempts = append(attempts, at)
		if ctx.Err() != nil && d.again {
			return interrupted()
		}
		if !d.again {
			return end(d.why)
		}
		// The next one is asked for the size this one had, whatever placement
		// would pick now; a named target stays as named.
		want, size := o.want, res.size
		if want.On == "" && size.Name != "" {
			want.Size = size.Name
		}
		for d.grow {
			var why string
			var away bool
			if want, size, why, away = o.larger(ctx, c, res.jobResult); why == "" {
				break
			}
			if ctx.Err() != nil {
				return interrupted()
			}
			if !away {
				return end(why)
			}
			// The machine that would say is out of touch: that is a rerun spent.
			wait := decideRetry(o.retry, used, attemptEnd{away: true})
			if !wait.again {
				return end(why + "; " + wait.why)
			}
			wait.why = why
			if short := hold(wait, fmt.Sprintf("%s: %s; asking again", at, why)); short != "" {
				return end(short)
			}
			if ctx.Err() != nil {
				return interrupted()
			}
			used.lost++
		}
		if short := hold(d, fmt.Sprintf("%s; running it again on %s", at, cmp.Or(size.Name, want.Size, "the same machine"))); short != "" {
			return end(short)
		}
		if ctx.Err() != nil {
			return interrupted()
		}
		if d.grow {
			used.grew = true
		} else {
			used.lost++
		}
		o.want = want
		// A rerun always waits for room, as long as the budget allows: what
		// took the last sandbox is often still in its place.
		room = o.retry.within
	}
}

// placingAway says err is a placement or acquire the pool did not answer (the
// code unavailable), or a list of its machines still filling after its
// authority started; neither a wait for room that ended nor a machine not in
// the pool (awayNow).
func placingAway(err error) bool {
	if _, full := computeapi.NoRoom(err); full {
		return false
	}
	var none *computeclient.NoTarget
	if errors.As(err, &none) {
		return none.Filling
	}
	return poolAway(err) && !awayNow(err)
}

// awayNow says whether err is that no machine that fits is in the pool now,
// rather than full: the wait for room had all the budget allowed.
func awayNow(err error) bool {
	if _, full := computeapi.NoRoom(err); full {
		return false
	}
	var none *computeclient.NoTarget
	_, unlisted := computeapi.NotListed(err)
	return unlisted || errors.As(err, &none)
}

func afterHold(d time.Duration) string {
	if d == 0 {
		return "now"
	}
	return fmt.Sprintf("in %d minutes", int(d/time.Minute))
}

// larger is what the rerun of a task that ran out of memory in r asks for,
// and its size, or why there is none; away: only that its machine is not in
// the pool now.
func (o agentTaskOptions) larger(ctx context.Context, c *client.Client, r jobResult) (_ computeclient.BoxWant, _ computeapi.RunTargetSize, why string, away bool) {
	had := cmp.Or(r.size.MemoryMB, r.Lost.LimitMB)
	if had <= 0 {
		return o.want, r.size, "it ran out of memory, and nothing says how much its sandbox had, so no size is known to be larger", false
	}
	for tries := 1; ; tries++ {
		actx, cancel := context.WithTimeout(ctx, o.budget.ending(time.Minute))
		want, size, ok, err := computeclient.LargerBox(actx, c, o.want, o.image, r.host, had)
		cancel()
		switch {
		case ok:
			return want, size, "", false
		case err == nil:
			where := ""
			if o.want.On != "" {
				where = " on the machine --on names"
			}
			return want, size, fmt.Sprintf("it ran out of memory on %s (%d MB), and no larger size is offered%s", cmp.Or(r.size.Name, "its size"), had, where), false
		case awayNow(err):
			return want, size, "it ran out of memory, and the sizes offered are not known: " + err.Error(), true
		case tries == 3 || clockSleep(ctx, 10*time.Second) != nil:
			return want, size, "it ran out of memory, and the sizes offered could not be read: " + err.Error(), false
		}
	}
}
