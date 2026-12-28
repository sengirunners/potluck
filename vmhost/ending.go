package vmhost

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A box's end has two steps: its record says how and when it ended
// (State, End, or stopped), and its VM goes. Between them the record is
// Ending: on the wire the box is still up (wireState), and it holds its slot
// and volumes. The VM is known to be gone when the layer's Destroy or PowerOff
// says so. Three things delete it: the verb that ended it, its supervisor
// (finish), and, once that is dead, the sweep before every verb. A run that
// finished is told with its exit at once (unsaid): only its release waits.

var (
	// releaseFor is how long after its call began (its sweep counts) a
	// release or stop answers that the VM is not gone yet: inside the 30 s a
	// daemon gives the verb.
	releaseFor = 22 * time.Second
	// sweepLookFor is how long a sweep waits for the engine to say who it is,
	// and with sweepEndFor how long until it has said what it holds. A slow
	// engine must fit, and a verb must answer in its daemon's 30 s.
	sweepLookFor = 10 * time.Second
	// sweepEndFor bounds each part of a sweep that deletes, all its deletes
	// together: the boxes that ended, then what was left behind.
	sweepEndFor = 5 * time.Second
	// sweepTryFor is one box's part of it.
	sweepTryFor = 2 * time.Second
	// sweepEndPace is how often sweeps try the same VM again.
	sweepEndPace = 30 * time.Second
	// finishFor is how long a supervisor keeps trying; then the sweep does.
	finishFor = time.Hour
)

const (
	// destroyFor is one try's time where nobody waits for the answer.
	destroyFor = 15 * time.Second
	// failedGoneFor is how long an acquire waits for a failed start's VM to go.
	failedGoneFor = 5 * time.Second
	// movedFor is how long sweeps try a box whose engine is gone while its
	// binding uses another one. keepFor is the limit otherwise.
	movedFor = 15 * time.Minute
)

// ends records a box's end at at; its VM is still to go.
func (r *record) ends(state string, at time.Time, why cause) {
	r.ending()
	r.State, r.End, r.cause = state, at, why
}

// ending marks r's VM as still to go, before its State says how it ended.
func (r *record) ending() {
	r.MidStart = r.State == stStarting || r.Ending && r.MidStart
	if !r.Ending {
		r.EndTried, r.EndFails, r.EndWhy = time.Time{}, time.Time{}, ""
	}
	r.Ending = true
}

// up says whether r's VM may still run.
func (r record) up() bool { return r.live() || r.Ending }

// unsaid says whether callers are still told r is up. A finished run's exit
// is its caller's at once: nothing more of it is to come.
func (r record) unsaid() bool { return r.Ending && r.State != stEnded }

// wireDeadline is expires_at. A box whose end is unsaid gives the time it
// ended: a daemon asks again only past expires_at.
func (r record) wireDeadline() time.Time {
	if r.unsaid() {
		return r.cutAt()
	}
	return r.Deadline
}

// mayMake says whether r's supervisor may still be making its VM: "no such
// VM" then proves nothing, and only the supervisor's own delete does.
func (r record) mayMake() bool {
	return r.MidStart && r.Finished != r.Starts+1 && alive(r.Supervisor)
}

// endVM is one try to bring r's VM where its record says: off for a stopped
// box, else deleted.
func (r record) endVM(l vmLayer, runPID int, until time.Time) error {
	if r.State == stStopped {
		if k, ok := l.(keeper); ok {
			return k.PowerOff(r.VM, runPID, until)
		}
	}
	return l.Destroy(r.VM, runPID, until)
}

// gone records that the VM of o, a record read before the try that ended it,
// is gone. A box started again or released meanwhile is left as it is
// (false).
func (s store) gone(o record) bool {
	ok := false
	_, _ = s.update(o.ID, func(r *record) error {
		if ok = r.Starts == o.Starts && (r.State == stStopped) == (o.State == stStopped); ok && !r.live() {
			r.Ending = false
		}
		return nil
	})
	return ok
}

// notGone records why a try to end o's VM failed, for the lender (job's
// Stuck).
func (s store) notGone(o record, err error) {
	why := endWhy(err)
	if !o.Ending || o.EndWhy == why {
		return
	}
	_, _ = s.update(o.ID, func(r *record) error {
		if r.Starts == o.Starts && r.Ending {
			r.EndWhy = why
		}
		return nil
	})
}

// endWhy is err as a record keeps it and a release's refusal says it.
func endWhy(err error) string { return redact(firstLine(err.Error(), 600)) }

// layerOf is the VM layer r's VM was made with. Bindings of other layers
// share a state directory, and another layer's "no such VM" says nothing.
// Nor does another engine's.
func (d *drv) layerOf(r record) (vmLayer, error) {
	l := d.vm
	if r.Config["vm"] != "" { // records made before they kept it are this binding's
		c, err := parseConfig(r.Config)
		switch {
		case err == nil:
			l = newLayer(c)
		case r.Config["vm"] != d.cfg.VM:
			return nil, fmt.Errorf("its binding cannot be read: %w", err)
		}
	}
	l = r.bindLayer(l)
	o, ok := l.(ociCLI)
	if !ok {
		return l, nil
	}
	switch {
	case r.Engine == nil && d.engine == nil:
		return nil, errors.New("the engine it was made on is not known, and its binding's does not answer")
	case r.Engine == nil, d.engine != nil && d.engine.engineID == r.Engine.EngineID: // the same engine, maybe at another socket
		o.engineHost = d.engine.endpoint
	}
	return o, nil
}

// engineMoved says whether r's engine is gone while its binding's own is
// another one: nothing is at the endpoint r's VM was made through.
func (d *drv) engineMoved(r record) bool {
	if r.Target != d.cfg.Target || r.Engine == nil || d.engine == nil || d.engine.engineID == r.Engine.EngineID {
		return false
	}
	c, err := net.DialTimeout("unix", strings.TrimPrefix(r.Engine.Endpoint, "unix://"), time.Second)
	if err == nil {
		c.Close()
	}
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

// waitGone ends the VM of an Ending record, waiting until until for it to go.
// nil: it is gone, whoever ended it; else why not.
func (d *drv) waitGone(id string, runPID int, until time.Time) error {
	for ; ; time.Sleep(200 * time.Millisecond) {
		r, err := d.st.load(id)
		if errors.Is(err, os.ErrNotExist) || err == nil && !r.Ending {
			return nil
		}
		if err == nil {
			var l vmLayer
			if l, err = d.layerOf(r); err == nil {
				err = r.endVM(l, runPID, until)
			}
			runPID = 0 // killed once: the number may be another's by now
			switch {
			case err != nil:
				d.st.notGone(r, err)
			case !r.mayMake() && d.st.gone(r):
				return nil
			}
		}
		if !time.Now().Before(until) {
			if o, lerr := d.st.load(id); errors.Is(lerr, os.ErrNotExist) || lerr == nil && !o.Ending {
				return nil // its supervisor ended it while this try waited
			}
			if err == nil {
				return errors.New("its start is still being undone")
			}
			fmt.Fprintln(os.Stderr, "potluck-driver-tart:", r.VM, "is not gone yet:", err)
			return err
		}
	}
}

// ending is a box whose VM is the sweep's to end now. pid is its Boot's
// process, 0 when that may be another's by now.
type ending struct {
	record
	pid int
}

// dueEnds are the Ending records of rs whose supervisor is dead or has failed
// for movedFor (it asks only the engine it booted on; past finishFor its pid
// is another's), the longest untried first, so boxes that cannot be deleted
// do not keep the sweep from one that can.
func dueEnds(rs []record) []ending {
	var due []ending
	for _, r := range rs {
		over := time.Since(r.cutAt())
		if r.Ending && (!alive(r.Supervisor) || over > movedFor && !r.MidStart || over > finishFor+destroyFor) {
			due = append(due, ending{r, 0})
		}
	}
	slices.SortStableFunc(due, func(a, b ending) int { return a.EndTried.Compare(b.EndTried) })
	return due
}

// errNotDue leaves a record as it is.
var errNotDue = errors.New("not due")

// kept says whether e's VM is only to be powered off: it may be started
// again under the same name.
func (e ending) kept() bool { return e.State == stStopped }

// sweepEnd is the sweep's try, until by at most, at an Ending record's VM. The
// try is written down first, so of the sweeps that run at once one makes it,
// and none again for sweepEndPace. change is how a record is changed: for a
// kept box the caller holds the state lock over the whole try (store.change),
// so no start boots the VM the try then powers off. Any other VM never comes
// back, and is deleted without the lock (store.update). Once tries have failed
// for keepFor the record is final whatever the runtime says: one that never
// answers again holds nothing for ever.
func (d *drv) sweepEnd(e ending, by time.Time, change func(string, func(*record) error) (record, error)) {
	now := time.Now().UTC()
	same := func(o *record) bool {
		return o.Ending && o.Starts == e.Starts && (o.State == stStopped) == e.kept()
	}
	r, err := change(e.ID, func(o *record) error {
		if !same(o) || now.Sub(o.EndTried) < sweepEndPace {
			return errNotDue
		}
		o.EndTried = now
		return nil
	})
	if err != nil {
		return
	}
	l, err := d.layerOf(r)
	if err == nil {
		until := now.Add(sweepTryFor)
		if by.Before(until) {
			until = by
		}
		err = r.endVM(l, e.pid, until)
	}
	moved := err != nil && d.engineMoved(r)
	r, uerr := change(r.ID, func(o *record) error {
		if !same(o) {
			return errNotDue // gone meanwhile, or given up
		}
		if err == nil {
			o.Ending = false
			return nil
		}
		o.EndWhy = endWhy(err)
		if o.EndFails.IsZero() {
			o.EndFails = now
		}
		failing := now.Sub(o.EndFails)
		o.Ending = failing <= movedFor || failing <= keepFor && !moved
		return nil
	})
	if err == nil && uerr == nil && len(r.Volumes) > 0 && !e.kept() { // what it wrote, measured detached (volume.go)
		d.spawnDetached(flagMeasure, r.ID)
	}
}

// goneCmd is `potluck-driver-tart host gone`: the lender's word that an ended
// box's VM does not run, for a runtime that can no longer say so or end it.
// It asks the runtime nothing, which may hang, and stops nothing.
func goneCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("host gone", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	def, _ := StateDir(nil)
	dir := fs.String("state-dir", def, "")
	if fs.Parse(args) != nil || fs.NArg() != 1 {
		fmt.Fprint(stderr, hostUsage)
		return 2
	}
	h := fs.Arg(0)
	id := h[strings.LastIndex(h, "/")+1:]
	vm, err := "", fmt.Errorf("no box %s in %s", h, *dir)
	if idRe.MatchString(id) && isDir(filepath.Join(*dir, "runs")) {
		r, uerr := (store{*dir}).update(id, func(r *record) error {
			switch {
			case r.Handle != h:
				return err
			case !r.Ending:
				return fmt.Errorf("%s is %s: only a box that has ended and is not deleted yet is given up (release it first)", h, r.wireState())
			}
			r.Ending = false
			return nil
		})
		if !errors.Is(uerr, os.ErrNotExist) {
			err = uerr
		}
		vm = r.VM
	}
	if err != nil {
		fmt.Fprintln(stderr, "potluck-driver-tart host gone:", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s is given up: its slot and volumes are free. This stopped nothing: make sure that its VM (%s) is off\n", h, vm)
	return 0
}

func isDir(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }

// tryTime is what a layer's bounded command gets of the time to until: a try
// that starts late still gets a second.
func tryTime(until time.Time) time.Duration { return max(time.Until(until), time.Second) }
