// Package attach is the one rule for which daemon a Potluck client uses: one
// daemon per machine (docs/daemon.md "One daemon per machine"). A daemon built
// on Potluck's kit is the machine's Potluck daemon, whichever program runs it;
// with no home of its own (none, or one that holds nothing: Holds), a client
// of Potluck's (the potluck command, the E2B gateway) uses a running one of
// another program (its machine record, kit/daemonrecord), or waits for one
// that is down (its record kept: Home.Down), and never starts, or makes a
// home for, a second daemon beside it.
package attach

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/daemonrecord"
	"github.com/sengirunners/potluck/wiring"
)

// Home is where one run's commands find the daemon.
type Home struct {
	// Cfg is the client config: potluck's own home's, or (Other or Down
	// set) the other program's home's, read only.
	Cfg *config.Config
	// Other is the running daemon of another program this run uses; nil:
	// potluck's own daemon on Cfg's home, or Down's.
	Other *daemonrecord.Record
	// Down is the record of the machine's daemon when it is another
	// program's and does not run now (stopped, crashed, restarting): this
	// run uses that daemon once it runs again, and starts no daemon of
	// potluck's beside it. Cfg names its socket. nil: none.
	Down *daemonrecord.Record
	// Owner is the program, not potluck, whose home Cfg is ("": potluck's
	// or no program's yet): Other's, Down's, or the program that claimed the
	// home POTLUCK_HOME names while its daemon is not running.
	Owner string
	// Existed: Cfg's home was there before this run.
	Existed bool
	// PassedOver is potluck's own home when this run uses Other or Down
	// because that home holds nothing (Holds); "" when none was passed over.
	// What manages potluck itself (its upgrade, its removal, a daemon of its
	// still running there: Stray) is about this home.
	PassedOver string
}

// Daemon is the other program's daemon this run uses, running (Other) or
// down (Down); nil: potluck's own. What that daemon owns (its drivers, the
// directories it runs them from) is that program's while it is down too.
func (h Home) Daemon() *daemonrecord.Record {
	if h.Other != nil {
		return h.Other
	}
	return h.Down
}

// Facts are what Choose decides from, read from the
// environment and the disk by Resolve.
type Facts struct {
	BoxCredential bool   // POTLUCK_BOX_CREDENTIAL is set
	HomeEnv       string // POTLUCK_HOME's directory, absolute ("" when unset)
	OwnHome       bool   // potluck's own home directory (~/.potluck) exists
	OwnHolds      bool   // that home holds something of its own (Holds)
}

// ProbeFunc lists the daemons' records that keep accepts: those whose
// daemon runs, and those whose daemon is down while its program is still
// on this machine (daemonrecord.Probe).
type ProbeFunc func(keep func(daemonrecord.Record) bool) (live, down []daemonrecord.Record, err error)

// Choose is the one rule for which daemon potluck's commands use:
//
//  1. POTLUCK_BOX_CREDENTIAL set: the authority it names (nil here: no
//     machine daemon at all).
//  2. POTLUCK_HOME set: that home; when a daemon of another program that
//     serves compute runs on it, that daemon (so POTLUCK_HOME chooses
//     between such daemons), else potluck's own on it (also when the
//     records cannot be read: the person named the home).
//  3. Potluck's own home exists and holds something of its own (Holds):
//     potluck's own.
//  4. Exactly one daemon of another program that serves compute runs: that
//     one, also when potluck's own home exists but holds nothing (a daemon
//     start made it, and nothing used it since). Two or more: refused,
//     naming them; with such an own home, potluck's own instead, as when
//     the records cannot be read.
//  5. None runs, and the records keep one or more such daemons that are
//     down (their programs still on this machine): the one that started
//     last, down true, also when potluck's own home exists but holds
//     nothing; potluck waits for it or says to start it, and never starts
//     its own beside it. The person may start another of them instead: once
//     that one runs, it is the machine's (4).
//  6. Else potluck's own home (made on first use).
//
// A program counts once, by the record in its first file: a daemon of it on a
// second home (Record.Second) is chosen only by POTLUCK_HOME, never in place
// of the program's daemon while that restarts, and is no reason to refuse.
// A record that cannot be read is an error only when the good ones choose
// none.
//
// probe is called only when the rule needs the records, and asked only
// about the daemons the rule could choose.
func Choose(f Facts, probe ProbeFunc) (other *daemonrecord.Record, down bool, err error) {
	if f.BoxCredential || (f.HomeEnv == "" && f.OwnHome && f.OwnHolds) {
		return nil, false, nil
	}
	live, downs, err := probe(func(r daemonrecord.Record) bool {
		if f.HomeEnv != "" {
			return othersCompute(r) && daemonrecord.SameHome(r.Home, f.HomeEnv)
		}
		return machines(r)
	})
	switch {
	case len(live) == 1 || (len(live) > 0 && f.HomeEnv != ""):
		return &live[0], false, nil
	case len(live) > 1 && f.OwnHome: // the person has a home, if an unused one: no refusal
		return nil, false, nil
	case len(live) > 1:
		return nil, false, &Many{Daemons: live}
	case err != nil && len(downs) == 0 && f.HomeEnv == "" && !f.OwnHome:
		return nil, false, fmt.Errorf("read this machine's daemon records: %w", err)
	case len(downs) == 0 || f.HomeEnv != "": // POTLUCK_HOME names a home: its own daemon's, started when needed
		return nil, false, nil
	}
	last := slices.MaxFunc(downs, func(a, b daemonrecord.Record) int { return a.Started.Compare(b.Started) })
	return &last, true, nil
}

// Many is Choose's refusal when two or more daemons of other programs run
// and potluck has no home of its own.
type Many struct {
	Daemons []daemonrecord.Record
}

func (e *Many) Error() string {
	var names []string
	for _, r := range e.Daemons {
		names = append(names, fmt.Sprintf("%s's at %s", r.Program, Tilde(r.Home)))
	}
	return fmt.Sprintf("this machine runs more than one Potluck daemon (%s) and potluck has no home of its own: "+
		"choose one with %s=<its home>, or set %s to a new directory for potluck's own daemon",
		strings.Join(names, ", "), config.HomeEnv(), config.HomeEnv())
}

// Vars name the environment variables Resolve reads: the one that sets the
// home (POTLUCK_HOME: potluck's commands and the gateway both take it from
// there) and the one that holds a box credential ("" when the caller has
// none).
type Vars struct{ Home, BoxCredential string }

// Resolve reads Choose's facts and loads the client config of the home it
// chooses. It creates nothing: a caller that writes state decides where, and
// never under another program's home (Home.Other, Home.Down, Home.Owner) but
// for potluck's own records of a run that it reads back from that home (a
// host run's lock, pid, log and stage record; the menu bar item's note).
func Resolve(ctx context.Context, v Vars) (Home, error) {
	own, err := config.HomeDir()
	if err != nil {
		return Home{}, err
	}
	isDir := func(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }
	f := Facts{BoxCredential: v.BoxCredential != "" && os.Getenv(v.BoxCredential) != ""}
	if v.Home != "" && os.Getenv(v.Home) != "" {
		f.HomeEnv = own
	} else {
		f.OwnHome = isDir(own)
		f.OwnHolds = f.OwnHome && Holds(own)
	}
	other, down, err := Choose(f, func(keep func(daemonrecord.Record) bool) ([]daemonrecord.Record, []daemonrecord.Record, error) {
		return daemonrecord.Probe(ctx, keep)
	})
	if err != nil {
		return Home{}, err
	}
	if other == nil {
		cfg, err := config.LoadClientFrom(own)
		h := Home{Cfg: cfg, Existed: isDir(own)}
		if o := config.HomeOwner(own); o != "" && o != config.Program {
			h.Owner = o
		}
		return h, err
	}
	cfg, err := config.LoadClientFrom(other.Home)
	if err != nil {
		return Home{}, err
	}
	cfg.Socket = other.Socket
	h := Home{Cfg: cfg, Owner: other.Program, Existed: true}
	if down {
		h.Down = other
	} else {
		h.Other = other
	}
	if f.OwnHome { // Choose passes an own home over only when it holds nothing
		h.PassedOver = own
	}
	return h, nil
}

// Stray is potluck's own daemon still running on h.PassedOver (nil: none,
// or no home was passed over): a second daemon beside the machine's, which
// nothing stops on its own. It probes the records, so only a command that
// reports or stops it asks.
func Stray(ctx context.Context, h Home) *daemonrecord.Record {
	if h.PassedOver == "" {
		return nil
	}
	live, _ := daemonrecord.Live(ctx, func(r daemonrecord.Record) bool { // a bad file (its error) hides no good record
		return r.Program == config.Program && daemonrecord.SameHome(r.Home, h.PassedOver)
	})
	if len(live) == 0 {
		return nil
	}
	return &live[0]
}

// StartWait bounds how long Starting and Back wait for a daemon of another
// program to run.
var StartWait = 3 * time.Second

// Starting is the daemon of another program that serves compute and appears
// in the records within StartWait, when potluck has no home yet (h.Existed
// false, no other chosen, the home variable unset) and the records directory
// exists (a daemon built on Potluck has run on this machine): one still
// starting for the first time, or one of a program built on a Potluck older
// than the kept record (Home.Down), whose record is gone while it restarts,
// must not lose the machine to a second daemon of potluck's on a new home. A
// caller that would make potluck's home asks first. nil: none, or potluck's
// home exists.
func Starting(ctx context.Context, v Vars, h Home) *daemonrecord.Record {
	if h.Existed || h.Other != nil || h.Down != nil || (v.Home != "" && os.Getenv(v.Home) != "") {
		return nil
	}
	if fi, err := os.Stat(daemonrecord.Dir()); err != nil || !fi.IsDir() {
		return nil
	}
	return waitLive(ctx, machines)
}

// othersCompute reports that r is a daemon of another program than potluck
// that serves compute: one that could be the machine's Potluck daemon, and
// that runs drivers.
func othersCompute(r daemonrecord.Record) bool {
	return r.Program != config.Program && r.Serves(wiring.ComputeModules...)
}

// machines reports that Choose may pick r for a potluck with no home named:
// another program's daemon that serves compute, not a second home's.
// Starting waits for the same ones, or it would refuse every command over a
// daemon Choose never picks.
func machines(r daemonrecord.Record) bool { return othersCompute(r) && !r.Second }

// Others is every daemon of another program that serves compute, running or
// down while its program is still on this machine (daemonrecord.Probe),
// whichever daemon Choose picks for this run: what is machine-wide or sits
// beside such a program's binary (the drivers it runs and pins) is in use by
// it, also while potluck's commands use a home of potluck's own. An error:
// the records could not be read, so who uses those is not known.
func Others(ctx context.Context) ([]daemonrecord.Record, error) {
	live, down, err := daemonrecord.Probe(ctx, othersCompute)
	if err != nil {
		return nil, fmt.Errorf("read this machine's daemon records: %w", err)
	}
	return append(live, down...), nil
}

// Back waits up to StartWait for h.Down's daemon to run again on its home
// (a restart, an upgrade's swap) and returns its record; nil: it did not,
// or h has no Down.
func Back(ctx context.Context, h Home) *daemonrecord.Record {
	if h.Down == nil {
		return nil
	}
	d := *h.Down
	return waitLive(ctx, func(r daemonrecord.Record) bool {
		return r.Program == d.Program && daemonrecord.SameHome(r.Home, d.Home)
	})
}

// waitLive is the first live record keep accepts within StartWait; nil:
// none, or ctx ended.
func waitLive(ctx context.Context, keep func(daemonrecord.Record) bool) *daemonrecord.Record {
	for deadline := time.Now().Add(StartWait); ; {
		if live, _ := daemonrecord.Live(ctx, keep); len(live) > 0 {
			return &live[0]
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Tilde shows p under the user's home as ~/...
func Tilde(p string) string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return p
	}
	if rel, err := filepath.Rel(h, p); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
		if rel == "." {
			return "~"
		}
		return "~/" + rel
	}
	return p
}
