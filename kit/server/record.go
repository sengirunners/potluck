package server

import (
	"context"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/daemonrecord"
)

// writeRecord writes this daemon's machine record (daemonrecord), listening
// on sock: its program, binary (and the path it was started by), home,
// socket, process, build and the modules its routes come from. ok: written
// (Serve marks it stopped on the way out). A record that cannot be written is
// logged: the daemon serves on, and clients with no home of their own do not
// find it.
func (dm *Daemon) writeRecord(ctx context.Context, sock string) (daemonrecord.Record, bool) {
	d := dm.Deps
	exe, invoked, _ := daemonrecord.Executable()
	rec := daemonrecord.Record{Program: dm.program, Exe: exe, Invoked: invoked, Home: d.Config.Home, Socket: sock, PID: os.Getpid(),
		Protocol: api.WireProtocol, Version: api.Version, Modules: dm.routeModules(), Started: d.Started}
	if err := daemonrecord.Write(ctx, daemonrecord.Dir(), rec); err != nil {
		d.Log.Warn("could not write this daemon's machine record", "dir", daemonrecord.Dir(), "err", err)
		return rec, false
	}
	return rec, daemonrecord.Dir() != ""
}

// markRecordStopped marks rec stopped if it is still this daemon's: the
// record stays, so while no daemon of this program runs (a restart, a stop)
// a client still finds whose daemon the machine's is and starts no other.
func (dm *Daemon) markRecordStopped(rec daemonrecord.Record) {
	if err := daemonrecord.MarkStopped(daemonrecord.Dir(), rec, time.Now()); err != nil {
		dm.Deps.Log.Warn("could not mark this daemon's machine record stopped", "err", err)
	}
}

// routeModules are the modules the router's routes come from, sorted.
func (dm *Daemon) routeModules() []string {
	set := map[string]bool{}
	if dm.Router != nil {
		for _, r := range dm.Router.Routes() {
			if r.Module != "" {
				set[r.Module] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(set))
}
