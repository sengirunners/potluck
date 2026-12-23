package cli

// runners jobs, ls and repos with the pool flag: the broker of the pool
// named, which the daemon asks on the machine that runs it (runners'
// named_pool.go). Only the flag names a pool here: a host's environment or
// the directory never does, so a broker's owner in a joined project's
// checkout still sees their own.

import (
	"context"
	"net/url"
	"strings"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/runners"
)

// namedRead is path asking for pool ("": path as it is).
func namedRead(path, pool string) string {
	if pool == "" {
		return path
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "project=" + url.QueryEscape(pool)
}

// namedAnswer is what a read of pool came to: err, or a refusal when the
// answer does not say which pool it is of. A daemon that does not know the
// name was given, here or on the pool's machine, answers with whatever its
// own broker holds, so those rows are never shown; one with no broker of its
// own says that instead, which no daemon that knows the name does.
func (a *app) namedAnswer(pool, answered string, err error) error {
	if pool == "" || (err != nil && !api.IsNoRoute(err) && !runners.IsOff(err)) || (err == nil && answered != "") {
		return err
	}
	return api.Errorf(api.CodeUnavailable, "pool %s's runner broker cannot be read from here yet: the daemon on this machine, or on the machine that runs the pool, is older than this command", pool).
		WithHint("update " + a.name() + " on both and restart their daemons; until then run " + a.cmd("runners jobs") + " on the machine that runs the pool")
}

// namedRunnersList is runnersList for the pool named: its slug, its setup
// (nil unless this machine's broker is that pool's, asked as its owner) and
// the links the caller may read.
func (a *app) namedRunnersList(ctx context.Context, cl *client.Client, pool string) (string, *runners.Setup, []runners.Link, error) {
	var out struct {
		Pool  string         `json:"pool"`
		Links []runners.Link `json:"links"`
	}
	err := cl.Do(ctx, "GET", namedRead("/v0/runners/links", pool), nil, &out)
	if err = a.namedAnswer(pool, out.Pool, err); err != nil {
		return "", nil, nil, err
	}
	if cl.Socket == "" || cl.Token != "" {
		return out.Pool, nil, out.Links, nil
	}
	st := &runners.Setup{}
	if err := cl.Do(ctx, "GET", namedRead("/v0/runners/setup", pool), nil, st); api.IsCode(err, api.CodeNotFound) {
		return out.Pool, nil, out.Links, nil // another machine's
	} else if err != nil {
		return "", nil, nil, err
	}
	return out.Pool, st, out.Links, nil
}
