package cli

// Which driver binaries potluck upgrade leaves as they are: those where a
// daemon of another program built on Potluck runs its drivers from. Such a
// daemon pins each driver by checksum, so replacing one under it would make
// it refuse the driver until that program re-pins it with its own command.

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sengirunners/potluck/attach"
	"github.com/sengirunners/potluck/kit/daemonrecord"
	"github.com/sengirunners/potluck/protocol"
)

// driverHolds are the daemons whose drivers an upgrade leaves as they are:
// every other program's that serves compute, running or down (attach.Others),
// whichever daemon this run uses. unread: the records could not be read, so
// whose drivers sit where is not known and every driver stays.
type driverHolds struct {
	others []daemonrecord.Record
	unread error
}

// heldDrivers reads this machine's daemon records for an upgrade.
func heldDrivers(ctx context.Context) driverHolds {
	others, err := attach.Others(ctx)
	return driverHolds{others: others, unread: err}
}

// driversHeld are the drivers an upgrade left in a directory, and why: the
// programs whose daemons run them from there, or the records it could not
// read.
type driversHeld struct {
	names    []string
	programs []string
	unread   error
}

// split is names (file names or paths in dir) without the drivers that stay
// in dir, and those.
func (k driverHolds) split(names []string, dir string) (place []string, held driversHeld) {
	if k.unread != nil {
		place, held.names = splitDrivers(names)
		if len(held.names) > 0 {
			held.unread = k.unread
		}
		return place, held
	}
	place = names
	for i := range k.others {
		var h []string
		if place, h = withoutAttachedDrivers(place, dir, &k.others[i]); len(h) > 0 {
			held.names = append(held.names, h...)
			if p := k.others[i].Program; !slices.Contains(held.programs, p) {
				held.programs = append(held.programs, p)
			}
		}
	}
	return place, held
}

// withoutAttachedDrivers drops the driver binaries from names (file names
// or paths in dir) when dir is a directory other's daemon (running or down)
// runs its drivers from: its binary's directory, or its home's drivers.
func withoutAttachedDrivers(names []string, dir string, other *daemonrecord.Record) (place, held []string) {
	if other == nil {
		return names, nil
	}
	dirs := []string{filepath.Join(other.Home, protocol.DriversDir)}
	if other.Exe != "" {
		dirs = append(dirs, filepath.Dir(other.Exe))
	}
	if slices.ContainsFunc(dirs, func(d string) bool { return daemonrecord.SameHome(d, dir) }) {
		return splitDrivers(names)
	}
	return names, nil
}

// splitDrivers is names without the driver binaries, and those.
func splitDrivers(names []string) (place, drivers []string) {
	for _, n := range names {
		if strings.HasPrefix(filepath.Base(n), "potluck-driver-") {
			drivers = append(drivers, n)
		} else {
			place = append(place, n)
		}
	}
	return place, drivers
}

// sayHeldDrivers says which drivers the upgrade left, and why.
func (a *app) sayHeldDrivers(held driversHeld) {
	switch {
	case len(held.names) == 0:
	case held.unread != nil:
		a.say("left %s as they are: %v, so whether another program's daemon runs them from there and pins them is not known; fix that and run %s again to replace them",
			strings.Join(held.names, ", "), held.unread, a.cmd("upgrade"))
	default:
		a.say("left %s as they are: the daemon of %s runs its drivers from there and pins them; replace them with that program's own upgrade",
			strings.Join(held.names, ", "), strings.Join(held.programs, " and "))
	}
}
