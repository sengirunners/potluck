package e2bgateway

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
)

// keyUse is one line of `potluck-e2b usage`: the ended sandboxes one API key
// made at one size, and the minutes the daemon's usage record bills for them.
type keyUse struct {
	Key           string `json:"key"` // the key's tag; "" for sandboxes no key of the file made
	Size          string `json:"size,omitempty"`
	Sandboxes     int    `json:"sandboxes"`
	BilledMinutes int    `json:"billed_minutes"`
}

// keyUsage sums the daemon's usage rows (docs/daemon.md "Usage") per API key
// and size, for boxes that ended at or after since and before until (the
// zero time: no bound). A row is a key's as a live box is (madeBy): the
// address the key acts as acquired the box, with a request id that starts
// with the key's tag. Each key's client reads only its own address's rows, so a box
// that no key's address acquired is no part of the sums.
func keyUsage(ctx context.Context, keys []*apiKey, since, until time.Time) ([]keyUse, error) {
	rows := map[string]computeapi.BoxUsage{} // by handle: two keys' tokens may act as one address
	actors := map[*client.Client]string{}    // the address each client acts as, by the daemon that keeps the rows
	for _, k := range keys {
		if _, asked := actors[k.c]; asked {
			continue
		}
		us, actor, err := usageRows(ctx, k.c, since, until)
		if err != nil {
			return nil, err
		}
		actors[k.c] = actor
		for _, u := range us {
			rows[u.Handle] = u
		}
	}
	sum := map[[2]string]*keyUse{}
	for _, u := range rows {
		tag := ""
		for _, k := range keys {
			if madeBy(u.Actor, u.RequestID, actors[k.c], k) {
				tag = k.name
				break
			}
		}
		at := [2]string{tag, u.Size}
		if sum[at] == nil {
			sum[at] = &keyUse{Key: tag, Size: u.Size}
		}
		sum[at].Sandboxes++
		if u.Billed {
			sum[at].BilledMinutes += u.BillableMinutes
		}
	}
	out := make([]keyUse, 0, len(sum))
	for _, s := range sum {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key != "" && (out[j].Key == "" || out[i].Key < out[j].Key)
		}
		return out[i].Size < out[j].Size
	})
	return out, nil
}

// usageRows is every usage row of the boxes c's own address acquired that
// ended at or after since and before until (the zero time: no bound, and no
// clock of this machine's in the answer), and that address, as the daemon
// that keeps the rows says it. One read of the record lists its newest 1000
// rows, so a span with more is read as its two halves. It never gives a
// part for the whole, or a row to no key that a key made: a read that does
// not say whose rows it is or goes past until (computeclient.OwnUsage
// refuses both), a row of another address, a row with no request id (a
// daemon that does not record them, or has yet to fill in the rows it wrote
// before it did), or more rows in one instant than a read lists, refuses.
func usageRows(ctx context.Context, c *client.Client, since, until time.Time) ([]computeapi.BoxUsage, string, error) {
	bound := ""
	if !until.IsZero() {
		bound = until.UTC().Format(time.RFC3339Nano)
	}
	l, err := computeclient.OwnUsage(ctx, c, since.UTC().Format(time.RFC3339Nano), bound)
	if err != nil {
		return nil, "", err
	}
	var newest time.Time
	for _, u := range l.Boxes {
		at, _ := time.Parse(time.RFC3339Nano, u.Ended)
		if u.Actor != l.Actor {
			return nil, "", api.Errorf(api.CodeUnavailable, "the daemon's usage record gave %s, a box of %s, among the boxes of %s", u.Handle, u.Actor, l.Actor)
		}
		if u.RequestID == "" {
			return nil, "", api.Errorf(api.CodeUnavailable, "the daemon's usage record does not say which request made %s: it has not yet read its ended boxes again since it was upgraded (it does as it starts)", u.Handle)
		}
		if at.After(newest) {
			newest = at
		}
	}
	if !l.Truncated {
		return l.Boxes, l.Actor, nil
	}
	if bound == "" {
		until = newest.Add(time.Nanosecond) // rows that end from here on are the next report's
	}
	half := since.Add(until.Sub(since) / 2)
	if !half.After(since) {
		return nil, "", api.Errorf(api.CodeUnavailable, "more sandboxes ended at %s than one read of the usage record lists", since.UTC().Format(time.RFC3339Nano))
	}
	early, _, err := usageRows(ctx, c, since, half)
	if err != nil {
		return nil, "", err
	}
	late, _, err := usageRows(ctx, c, half, until)
	return append(early, late...), l.Actor, err
}

// usage is `potluck-e2b usage`: keyUsage for the keys file, a line per key
// and size on out.
func usage(args []string, out io.Writer, dial dialer) int {
	fs := flag.NewFlagSet("potluck-e2b usage", flag.ContinueOnError)
	state := fs.String("state", "", "state directory (default $"+config.HomeEnv()+"/e2b; with another program's daemon, required)")
	keysFile := fs.String("keys", "", "API keys file (default <state>/keys)")
	project := fs.String("project", "", "project (default $ZM_PROJECT, then the repo you are in)")
	since := fs.String("since", "", "only sandboxes that ended at or after this time (RFC 3339; default: every one)")
	until := fs.String("until", "", "only sandboxes that ended before this time (RFC 3339; default: every one)")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	dir, base, err := dial(*state, *project)
	if err != nil {
		return fail(err)
	}
	if *keysFile == "" {
		*keysFile = filepath.Join(dir, "keys")
	}
	keys, err := loadKeys(*keysFile, base)
	if err != nil {
		return fail(err)
	}
	from, to := time.Unix(0, 0), time.Time{}
	for _, b := range []struct {
		name, v string
		at      *time.Time
	}{{"--since", *since, &from}, {"--until", *until, &to}} {
		if b.v == "" {
			continue
		}
		if *b.at, err = time.Parse(time.RFC3339Nano, b.v); err != nil {
			return fail(fmt.Errorf("%s: want an RFC 3339 time (2026-12-01T00:00:00Z): %v", b.name, err))
		}
	}
	if !to.IsZero() && !from.Before(to) {
		return fail(fmt.Errorf("--since must be before --until"))
	}
	sums, err := keyUsage(context.Background(), keys, from, to)
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		_ = json.NewEncoder(out).Encode(sums)
		return 0
	}
	for _, u := range sums {
		key, size := u.Key, u.Size
		if key == "" {
			key = "(no key's)"
		}
		if size == "" {
			size = "-"
		}
		fmt.Fprintf(out, "key %s size %s sandboxes %d billed_minutes %d\n", key, size, u.Sandboxes, u.BilledMinutes)
	}
	return 0
}
