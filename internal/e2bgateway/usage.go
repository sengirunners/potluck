package e2bgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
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
// made at one size, and the seconds they ran and were paused (ran).
type keyUse struct {
	Key            string `json:"key"` // the key's tag; "" for sandboxes no key of the file made
	Size           string `json:"size,omitempty"`
	Sandboxes      int    `json:"sandboxes"`
	RunningSeconds int64  `json:"running_seconds"`
	PausedSeconds  int64  `json:"paused_seconds"`
}

// readPauses is the journal at path (lifecycle.go: <state>/pauses.jsonl), each
// box's lines by its handle, in the file's order; no file is no lines. A
// line that is not whole JSON is passed over: it is one the gateway is still
// writing, or one a crash or a failed write cut, which the gateway writes
// again whole. A whole line that is none of a gateway's (lifeEvent.written)
// refuses the file: sums over a journal read in part would count paused time
// as running.
func readPauses(path string) (map[string][]lifeEvent, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	by := map[string][]lifeEvent{}
	for n, line := range bytes.Split(b, []byte("\n")) {
		if !json.Valid(line) {
			continue
		}
		var e lifeEvent
		if err := json.Unmarshal(line, &e); err != nil || !e.written() {
			return nil, fmt.Errorf("%s: line %d is no line a gateway writes", path, n+1)
		}
		by[e.Handle] = append(by[e.Handle], e)
	}
	return by, nil
}

// ran is how long the box of usage row u ran and how long it was paused, in
// whole seconds. Its life is the row's lease seconds from its acquire (the
// daemon's count of them: docs/daemon.md "Usage"), cut to the whole seconds
// before the journal's end line where the gateway's clock ended the sandbox
// first. Within it the box is paused from each pause line to the next resume
// line, by the lines' times whatever their order in the file, and to its end
// after a pause with no resume. Its paused seconds are the whole ones, and
// the rest of its life, a started second counted, it ran: the two add up to
// the life. A row the record does not bill (usage.Compute: a box reclaimed,
// lost or never up, or one its driver counted no time for) ran for none.
func ran(u computeapi.BoxUsage, lines []lifeEvent) (running, paused int64, err error) {
	if !u.Billed {
		return 0, 0, nil
	}
	from, ok := parseAt(u.Acquired)
	if !ok {
		return 0, 0, api.Errorf(api.CodeUnavailable, "the daemon's usage record bills %s and does not say when it was acquired", u.Handle)
	}
	to := from.Add(time.Duration(u.LeaseS) * time.Second)
	lines = append([]lifeEvent(nil), lines...)
	at := func(e lifeEvent) time.Time { t, _ := parseAt(e.At); return t }
	sort.SliceStable(lines, func(i, j int) bool { return at(lines[i]).Before(at(lines[j])) })
	for _, e := range lines {
		if t := at(e); e.Event == "end" && t.Before(to) {
			to = from.Add(t.Sub(from).Truncate(time.Second))
		}
	}
	if !to.After(from) {
		return 0, 0, nil
	}
	var slept time.Duration
	var since time.Time // of the pause the box is in; zero while it runs
	for _, e := range lines {
		t := at(e)
		if t.Before(from) {
			t = from
		}
		if t.After(to) {
			t = to
		}
		switch {
		case e.Event == "pause" && since.IsZero():
			since = t
		case e.Event == "resume" && !since.IsZero():
			slept += t.Sub(since)
			since = time.Time{}
		}
	}
	if !since.IsZero() {
		slept += to.Sub(since)
	}
	awake := to.Sub(from) - slept
	return int64((awake + time.Second - 1) / time.Second), int64(slept / time.Second), nil
}

// keyUsage sums the daemon's usage rows (docs/daemon.md "Usage") per API key
// and size, for boxes that ended at or after since and before until (the
// zero time: no bound): how many, and the seconds they ran and were paused
// by the lines of the journal at path journal (ran). The journal is read
// after the rows: a line written before a box's row was read is counted. A
// row is a key's as a live box is (madeBy): the address the key acts as
// acquired the box, with a request id that starts with the key's tag. Each
// key's client reads only its own address's rows, so a box that no key's
// address acquired is no part of the sums.
func keyUsage(ctx context.Context, keys []*apiKey, since, until time.Time, journal string) ([]keyUse, error) {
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
	pauses, err := readPauses(journal)
	if err != nil {
		return nil, err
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
		running, paused, err := ran(u, pauses[u.Handle])
		if err != nil {
			return nil, err
		}
		sum[at].Sandboxes++
		sum[at].RunningSeconds += running
		sum[at].PausedSeconds += paused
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
	sums, err := keyUsage(context.Background(), keys, from, to, newLifecycle(dir).journal)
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
		fmt.Fprintf(out, "key %s size %s sandboxes %d running_seconds %d paused_seconds %d\n", key, size, u.Sandboxes, u.RunningSeconds, u.PausedSeconds)
	}
	return 0
}
