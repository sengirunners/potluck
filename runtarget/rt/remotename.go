package rt

import (
	"regexp"
	"strings"
)

// A box binding another machine serves has the name <binding>@<machine> at
// its pool's machine (SPEC 20 "Across machines"); a local binding's name
// never holds an @. Handles, placement, the runner broker's rows and the pool
// view all read a machine from such a name with SplitRemoteName.

// machineName is the <machine> of a remote binding's name: path-safe, so it
// is no more than a handle's or a URL's segment.
var machineName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// RemoteName is the name a host's binding has at an authority.
func RemoteName(binding, machine string) string { return binding + "@" + machine }

// SplitRemoteName takes <binding>@<machine> apart; ok is false for any other
// name (a local binding's name never holds an @).
func SplitRemoteName(name string) (binding, machine string, ok bool) {
	binding, machine, ok = strings.Cut(name, "@")
	if !ok || !ValidName(binding) || !machineName.MatchString(machine) {
		return "", "", false
	}
	return binding, machine, true
}
