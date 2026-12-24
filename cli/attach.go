package cli

// Which daemon the potluck command uses: one daemon per machine
// (docs/daemon.md "One daemon per machine"). A daemon built on Potluck's kit
// is the machine's Potluck daemon, whichever program runs it; with no home
// of its own (none, or one that holds nothing: attach.Holds), potluck uses a
// running one of another program (its machine record, kit/daemonrecord), or
// waits for or names one that is down (attach.Home.Down), and never starts a
// second daemon beside it.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/sengirunners/potluck/attach"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/daemonrecord"
	"github.com/sengirunners/potluck/protocol"
)

// daemonHome is where one run's commands find the daemon (package attach).
type daemonHome = attach.Home

// home is this run's daemonHome, decided once per run: attach.Choose's in
// the potluck program's own run; in a mounted run, the home of the host's
// client config (the host's client decides which daemon, so this rule is
// the potluck program's alone).
func (a *app) home() (daemonHome, error) {
	if a.homeDone {
		return a.homeV, a.homeErr
	}
	a.homeDone = true
	if !a.own {
		_, cfg, err := a.host.Client()
		if err == nil && (cfg == nil || cfg.Home == "") {
			err = errors.New("the host's client gave no home")
		}
		a.homeV, a.homeErr = daemonHome{Cfg: cfg, Existed: true}, err
		return a.homeV, a.homeErr
	}
	ctx := context.Background()
	if a.running != nil && a.running.Context() != nil {
		ctx = a.running.Context()
	}
	a.homeV, a.homeErr = attach.Resolve(ctx, attach.Vars{Home: EnvHome, BoxCredential: EnvBoxCredential})
	return a.homeV, a.homeErr
}

// loadClient is this run's client config (home): potluck's own home's, or
// the home of the other program's daemon it uses.
func (a *app) loadClient() (*config.Config, error) {
	h, err := a.home()
	return h.Cfg, err
}

// attachedTo is the other program's daemon this run uses (nil: potluck's own).
func (a *app) attachedTo() *daemonrecord.Record {
	h, err := a.home()
	if err != nil {
		return nil
	}
	return h.Other
}

// othersDaemon is the other program's daemon this run uses, running or down
// (attach.Home.Daemon; nil: potluck's own).
func (a *app) othersDaemon() *daemonrecord.Record {
	h, err := a.home()
	if err != nil {
		return nil
	}
	return h.Daemon()
}

// stray is potluck's own daemon still running on the own home the rule
// passed over for holding nothing (attach.Stray; nil: none).
func (a *app) stray(ctx context.Context) *daemonrecord.Record {
	h, err := a.home()
	if err != nil {
		return nil
	}
	return attach.Stray(ctx, h)
}

// asOwnHome makes this run's home potluck's own home when the rule passed
// it over for holding nothing (attach.Home.PassedOver): for daemon stop, to
// stop a daemon of potluck's still running there (stray). Only that: upgrade
// stays as on a machine with no own home, since the machine's daemon is the
// other program's and runs drivers and reads files it would replace, and
// uninstall decides its home itself (ownBesideDown, ownLeftover). Nothing
// changes when none was passed over, or the rule could not choose (the
// command says so itself).
func (a *app) asOwnHome() error {
	h, err := a.home()
	if err != nil || h.PassedOver == "" {
		return nil
	}
	cfg, err := config.LoadClientFrom(h.PassedOver)
	a.homeV, a.homeErr = daemonHome{Cfg: cfg, Existed: true}, err
	return err
}

// othersHome says, when this run's home is another program's, whose and
// whether its daemon runs ("" when the home is potluck's).
func othersHome(h daemonHome) string {
	switch {
	case h.Other != nil:
		return fmt.Sprintf("this machine's Potluck daemon is %s's (home %s, pid %d), and potluck's commands use it",
			h.Other.Program, attach.Tilde(h.Other.Home), h.Other.PID)
	case h.Down != nil:
		return fmt.Sprintf("this machine's Potluck daemon is %s's (home %s), and it is not running; potluck's commands use it when it runs, and potluck starts no daemon beside it",
			h.Down.Program, attach.Tilde(h.Down.Home))
	case h.Owner != "":
		return fmt.Sprintf("%s is %s's home, and no daemon of it that serves potluck's commands runs there; potluck never starts a daemon on it",
			attach.Tilde(h.Cfg.Home), h.Owner)
	}
	return ""
}

// downError says that the machine's daemon is d's program's and is not
// running, and which program to start (attach.Home.Down); and, when a daemon
// of potluck's own still runs on the home the rule passed over (stray,
// attach.Stray; nil: none), that one, which potluck's commands do not use,
// and how to stop it.
func (a *app) downError(d, stray *daemonrecord.Record) *api.Error {
	msg := fmt.Sprintf("this machine's Potluck daemon is %s's (home %s), and it is not running; %s starts no second daemon beside it",
		d.Program, attach.Tilde(d.Home), programName)
	if stray != nil {
		msg += fmt.Sprintf("; a %s daemon runs on %s (pid %d), which holds nothing, so %s's commands do not use it (stop it: %s)",
			programName, attach.Tilde(stray.Home), stray.PID, programName, a.cmd("daemon stop"))
	}
	return &api.Error{Code: api.CodeUnavailable,
		Message: msg,
		Hint: fmt.Sprintf("start %s (%s); %s's commands use its daemon once it runs (to use %s on its own instead, %s)",
			d.Program, attach.Tilde(cmp.Or(d.Binary(), d.Exe)), programName, programName, alone()),
		Plain: fmt.Sprintf("Potluck on this Mac is part of %s, which isn't running. Start %s, then try again.", d.Program, d.Program)}
}

// alone says how to run potluck's own daemon on its own home beside another
// program's: name that home with POTLUCK_HOME (attach.Choose rule 2).
func alone() string {
	own, err := config.HomeDir()
	if err != nil {
		return "set " + EnvHome + "=<dir>"
	}
	return "set " + EnvHome + "=" + attach.Tilde(own)
}

// waitDown is the client's Autostart where the machine's daemon is another
// program's and down (attach.Home.Down): it starts nothing, and waits a
// little for that daemon to run again (a restart, an upgrade's swap), so
// the request is sent to it; else it says which program to start.
func (a *app) waitDown(h daemonHome) func(context.Context) error {
	return func(ctx context.Context) error {
		if attach.Back(ctx, h) != nil {
			return nil
		}
		return a.downError(h.Down, attach.Stray(ctx, h))
	}
}

// notWhileAttached refuses a command that would start or stop a daemon, or
// write the home's files itself rather than through the daemon, while the
// home is another program's: that program owns them.
func (a *app) notWhileAttached(what string) error {
	h, err := a.home()
	if err != nil {
		return err
	}
	why := othersHome(h)
	if why == "" {
		return nil
	}
	return fmt.Errorf("%s: %s; that belongs to %s: use that program's command (or set %s=<dir> for a separate "+programName+" daemon)",
		what, why, h.Owner, EnvHome)
}

// driverDirs are the directories the daemon runs drivers from
// (protocol.DriverDirs): its program's directory, then <home>/drivers. For
// another program's daemon (running or down) that is its binary's
// directory, not potluck's.
func (a *app) driverDirs(cfg *config.Config) []string {
	if o := a.othersDaemon(); o != nil {
		var dirs []string
		if o.Exe != "" {
			dirs = append(dirs, filepath.Dir(o.Exe))
		}
		return append(dirs, filepath.Join(o.Home, protocol.DriversDir))
	}
	return protocol.DriverDirs(cfg.Home)
}

// refuseBesideOther refuses `potluck daemon` where potluck's commands use
// another program's daemon (the machine has its Potluck daemon already, or
// has one that is down: that program is the one to start), or on another
// program's home.
func (a *app) refuseBesideOther() error {
	h, err := a.home()
	if err != nil {
		return err
	}
	switch {
	case h.Other != nil:
		return fmt.Errorf("this machine already has a Potluck daemon: %s's (home %s, pid %d), and potluck's commands use it; "+
			"to run a separate "+programName+" daemon on purpose, set %s=<dir>", h.Other.Program, attach.Tilde(h.Other.Home), h.Other.PID, EnvHome)
	case h.Down != nil:
		return fmt.Errorf("%s; start %s (%s) instead, or, to use "+programName+" on its own, %s",
			othersHome(h), h.Down.Program, attach.Tilde(cmp.Or(h.Down.Binary(), h.Down.Exe)), alone())
	case h.Owner != "":
		return fmt.Errorf("%s; start it with that program's command, or set %s=<dir> for a separate "+programName+" daemon",
			othersHome(h), EnvHome)
	}
	return nil
}

// otherStarting is the daemon of another program that is restarting or still
// starting while potluck has no home yet (attach.Starting); nil: none.
func (a *app) otherStarting(ctx context.Context) *daemonrecord.Record {
	h, err := a.home()
	if err != nil {
		return nil
	}
	return attach.Starting(ctx, attach.Vars{Home: EnvHome, BoxCredential: EnvBoxCredential}, h)
}
