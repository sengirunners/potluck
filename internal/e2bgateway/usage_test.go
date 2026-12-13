package e2bgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// usageRecord is a daemon's usage record as GET /v0/usage?mine=1 answers
// it: the newest page rows of the caller's own boxes that ended at or after
// since and before until, whose they are, and whether more matched. deaf is
// a daemon that does not take until, bare one whose rows do not say their
// request ids, old one that does not read mine (it lists everyone's rows and
// does not say whose), and leaky one that lists everyone's as the caller's.
type usageRecord struct {
	rows   []computeapi.BoxUsage
	page   int
	deaf   bool
	bare   bool
	old    bool
	leaky  bool
	reads  int
	mangle func(*computeapi.BoxUsage) // what the daemon does to each row it lists
}

// client reads the record as actor.
func (d *usageRecord) client(actor string) *client.Client {
	return client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(api.HeaderProtocol, api.Protocol)
		if r.URL.Path != "/v0/usage" || r.URL.Query().Get("mine") != "1" {
			api.WriteError(w, api.Errorf(api.CodeNotFound, "the usage report read %s", r.URL))
			return
		}
		d.reads++
		at := func(name string) (time.Time, bool) {
			t, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get(name))
			return t, err == nil
		}
		since, _ := at("since")
		until, bounded := at("until")
		var match []computeapi.BoxUsage
		for _, u := range d.rows {
			ended, _ := time.Parse(time.RFC3339Nano, u.Ended)
			if !ended.Before(since) && (d.deaf || !bounded || ended.Before(until)) && (u.Actor == actor || d.old || d.leaky) {
				if d.bare {
					u.RequestID = ""
				}
				if d.mangle != nil {
					d.mangle(&u)
				}
				match = append(match, u)
			}
		}
		sort.SliceStable(match, func(i, j int) bool { return match[i].Ended > match[j].Ended })
		l := computeapi.UsageList{Boxes: match, Truncated: len(match) > d.page, Actor: actor}
		if d.old {
			l.Actor = ""
		}
		if l.Truncated {
			l.Boxes = match[:d.page]
		}
		api.WriteJSON(w, http.StatusOK, l)
	}))
}

var usageDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// usageTime is how a usage row writes a time.
const usageTime = "2006-01-02T15:04:05.000000000Z"

// ended is a usage row of a box that actor acquired with key of's tag in
// its request id (nil: no key's), that ended after into the day and had
// lived for seconds by then.
func (d *usageRecord) ended(actor string, of *apiKey, after time.Duration, size string, seconds int, billed bool) {
	request := "by-hand"
	if of != nil {
		request = "tag-" + keyTag(of) + "x"
	}
	d.rows = append(d.rows, computeapi.BoxUsage{Handle: fmt.Sprintf("box:b/h%d", len(d.rows)), Actor: actor, RequestID: request, Size: size,
		Acquired: usageDay.Add(after - time.Duration(seconds)*time.Second).Format(usageTime),
		Ended:    usageDay.Add(after).Format(usageTime), LeaseS: seconds, Billed: billed})
}

// TestKeyUsageSums: each usage row is counted once, for the key whose
// address made the box with a request id that starts with its tag, at its
// size; a row that is not billed adds a sandbox and no seconds; a box a
// key's address made with no key's tag at the start of its request id, or
// with the tag of a key of another address, has a line of its own, and a box
// of an address that is no key's is in none; a row that ended at since is
// in and one that ended at until is not.
func TestKeyUsageSums(t *testing.T) {
	d := &usageRecord{page: 1000}
	door := d.client("door")
	a, b := &apiKey{name: "aaaa", c: door}, &apiKey{name: "bbbb", c: door}
	other := &apiKey{name: "cccc", c: d.client("cust")} // a key with a token of its own
	twin := &apiKey{name: "dddd", c: d.client("door")}  // a token that acts as the gateway's own address
	d.ended("door", a, 0, "small", 3, true)             // at since
	d.ended("door", a, time.Hour, "small", 4, true)
	d.ended("door", a, time.Hour, "large", 60, true)
	d.ended("door", a, 2*time.Hour, "small", 9, false)
	d.ended("door", b, 2*time.Hour, "small", 2, true)
	d.ended("door", nil, 3*time.Hour, "small", 7, true)
	d.ended("cust", other, 3*time.Hour, "large", 5, true)
	d.ended("door", twin, 3*time.Hour, "large", 8, true)
	d.ended("mallory", a, 4*time.Hour, "small", 11, true)   // another actor's, with a's tag
	d.ended("cust", a, 4*time.Hour, "small", 13, true)      // another key's address's, with a's tag
	d.ended("mallory", nil, 4*time.Hour, "small", 17, true) // another actor's
	d.ended("door", a, 5*time.Hour, "small", 19, true)      // the key's address's, with a's tag past its request id's start
	d.rows[len(d.rows)-1].RequestID = "tag-x-" + keyTag(a) + "y"
	d.ended("door", a, 24*time.Hour, "small", 100, true)     // at until
	d.ended("door", b, -time.Nanosecond, "small", 100, true) // before since
	keys := []*apiKey{a, b, other, twin}
	got, err := keyUsage(context.Background(), keys, usageDay, usageDay.Add(24*time.Hour), "")
	want := []keyUse{{"aaaa", "large", 1, 60, 0}, {"aaaa", "small", 3, 7, 0}, {"bbbb", "small", 1, 2, 0}, {"cccc", "large", 1, 5, 0}, {"dddd", "large", 1, 8, 0},
		{"", "small", 3, 39, 0}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage: %+v, %v; want %+v", got, err, want)
	}
	if d.reads != 3 {
		t.Fatalf("the record was read %d times for three tokens", d.reads)
	}
	// A daemon that lists another address's boxes among the caller's, or does not say whose it listed (it does
	// not read mine, and lists everyone's), gives no sums.
	d.leaky = true
	if got, err := keyUsage(context.Background(), keys, usageDay, usageDay.Add(24*time.Hour), ""); err == nil || got != nil || !strings.Contains(err.Error(), "among the boxes of") {
		t.Fatalf("a daemon that lists everyone's boxes as the caller's: %+v, %v", got, err)
	}
	d.leaky, d.old = false, true
	if got, err := keyUsage(context.Background(), keys, usageDay, usageDay.Add(24*time.Hour), ""); err == nil || got != nil || !strings.Contains(err.Error(), "whose boxes") {
		t.Fatalf("a daemon that does not read mine: %+v, %v", got, err)
	}
}

// TestKeyUsageSpans: a span with more rows than one read lists is read as
// smaller spans and every row is counted once, however the ends bunch up;
// more rows in one instant than a read lists, or a daemon that does not take
// until, gives no sums.
func TestKeyUsageSpans(t *testing.T) {
	ctx := context.Background()
	d := &usageRecord{page: 7}
	k := &apiKey{name: "aaaa", c: d.client("door")}
	n, seconds := 0, int64(0)
	add := func(after time.Duration) {
		n++
		seconds += int64(n)
		d.ended("door", k, after, "small", n, true)
	}
	for i := range 40 { // spread over the day
		add(time.Duration(i) * 36 * time.Minute)
	}
	for i := range 30 { // a burst within a millisecond
		add(5*time.Hour + time.Duration(i)*time.Microsecond)
	}
	for range 7 { // a full read's worth in one instant
		add(23*time.Hour + 59*time.Minute)
	}
	add(24*time.Hour - time.Nanosecond) // the last instant of the span
	want := []keyUse{{"aaaa", "small", n, seconds, 0}}
	if got, err := keyUsage(ctx, []*apiKey{k}, usageDay, usageDay.Add(24*time.Hour), ""); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage over %d rows read 7 at a time: %+v, %v; want %+v", n, got, err, want)
	}
	// With no bounds, as the command asks with no --since and no --until.
	if got, err := keyUsage(ctx, []*apiKey{k}, time.Unix(0, 0), time.Time{}, ""); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage with no bounds: %+v, %v; want %+v", got, err, want)
	}
	// A daemon that has yet to fill in the rows an older build wrote: they say no request ids, and no sums come
	// of it. With no until it gives no row outside what was asked, so that is what refuses.
	d.deaf, d.bare, d.page = true, true, 1000
	if got, err := keyUsage(ctx, []*apiKey{k}, time.Unix(0, 0), time.Time{}, ""); err == nil || got != nil || !strings.Contains(err.Error(), "which request made") {
		t.Fatalf("a daemon whose rows say no request ids: %+v, %v", got, err)
	}
	d.deaf, d.bare, d.page = false, false, 7
	stranger := &apiKey{name: "aaaa", c: d.client("stranger")}
	if got, err := keyUsage(ctx, []*apiKey{stranger}, usageDay, usageDay.Add(24*time.Hour), ""); err != nil || len(got) != 0 {
		t.Fatalf("usage read by another address with the same tag: %+v, %v", got, err)
	}
	if got, err := keyUsage(ctx, []*apiKey{k}, usageDay.Add(24*time.Hour), usageDay, ""); err != nil || len(got) != 0 {
		t.Fatalf("usage of a span that ends before it starts: %+v, %v", got, err)
	}
	d.deaf = true
	if got, err := keyUsage(ctx, []*apiKey{k}, usageDay, usageDay.Add(24*time.Hour), ""); err == nil || got != nil || !strings.Contains(err.Error(), "older than this client") {
		t.Fatalf("a daemon that does not take until: %+v, %v", got, err)
	}
	d.deaf = false
	add(23*time.Hour + 59*time.Minute) // an eighth in that instant
	if got, err := keyUsage(ctx, []*apiKey{k}, usageDay, usageDay.Add(24*time.Hour), ""); err == nil || got != nil || !strings.Contains(err.Error(), "one read of the usage record") {
		t.Fatalf("eight rows in one instant, read 7 at a time: %+v, %v", got, err)
	}
	if got, err := keyUsage(ctx, []*apiKey{{name: "aaaa", c: client.WithHandler(http.NotFoundHandler())}}, usageDay, usageDay.Add(time.Hour), ""); err == nil || got != nil || strings.Contains(err.Error(), "older than") {
		t.Fatalf("a daemon with no usage record: %+v, %v; want its own refusal", got, err)
	}
}

// TestKeyUsage: on a daemon, the sandboxes each key made and ended are its
// own in the sums, and one made without the gateway is no key's; a live one
// is in none.
func TestKeyUsage(t *testing.T) {
	h := newHarness(t)
	h.twoKeys(t)
	ctx := context.Background()
	start := time.Now()
	for _, key := range []string{testKey, testKey, testKey2} {
		w, id, _ := h.createAs(t, key, "")
		if w.Code != 201 {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
		if w = h.do(t, "DELETE", "/sandboxes/"+id, "", map[string]string{"X-API-Key": key}, nil); w.Code != 204 {
			t.Fatalf("kill: %d %s", w.Code, w.Body)
		}
	}
	if w, _, _ := h.createAs(t, testKey2, ""); w.Code != 201 { // left live
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	_, byHand, err := computeclient.AcquireBox(ctx, h.owner, computeclient.BoxWant{}, computeapi.AcquireRunTargetRequest{TTLS: 60, RequestID: "by-hand"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	target, hid, _ := computeclient.SplitBoxHandle(byHand.Handle)
	if _, err := computeclient.ReleaseRunTarget(ctx, h.owner, target, hid); err != nil {
		t.Fatal(err)
	}
	sandboxes := func(us []keyUse) map[string]int {
		m := map[string]int{}
		for _, u := range us {
			m[u.Key] += u.Sandboxes
			if u.PausedSeconds != 0 {
				t.Fatalf("usage line %+v: want no second paused", u)
			}
		}
		return m
	}
	want := map[string]int{h.g.keys[0].name: 2, h.g.keys[1].name: 1, "": 1}
	var got map[string]int
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) { // rows are written as boxes end
		us, err := keyUsage(ctx, h.g.keys, time.Unix(0, 0), time.Time{}, "")
		if err != nil {
			t.Fatal(err)
		}
		if got = sandboxes(us); reflect.DeepEqual(got, want) {
			break
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("usage by key: %v, want %v", got, want)
	}
	if us, err := keyUsage(ctx, h.g.keys, time.Unix(0, 0), start, ""); err != nil || len(us) != 0 {
		t.Fatalf("usage until before the first sandbox: %+v, %v", us, err)
	}
}

// TestUsageCommand: `potluck-e2b usage` prints a line per key of the keys
// file and size, and one for the boxes the keys' address made that are no
// key's, a box with a key's tag past the start of its request id among
// them, each with the seconds its sandboxes ran; --since and --until bound
// it, --json prints the same sums, and a time that is none, or a span that
// ends before it starts, is refused.
func TestUsageCommand(t *testing.T) {
	h := capped(t, 1)
	ctx := context.Background()
	k := h.g.keys[0]
	hdr := map[string]string{"X-API-Key": testKey}
	w, own, _ := h.createAs(t, testKey, "")
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	_, byHand, err := computeclient.AcquireBox(ctx, h.owner, computeclient.BoxWant{}, computeapi.AcquireRunTargetRequest{TTLS: 60, RequestID: "x-" + keyTag(k) + "y"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if l := ids(t, h.do(t, "GET", "/v2/sandboxes", "", hdr, nil)); len(l) != 1 || l[0] != own {
		t.Fatalf("the key's list beside a box with its tag past the start of its request id: %v, want %s", l, own)
	}
	target, hid, _ := computeclient.SplitBoxHandle(byHand.Handle)
	if rel, err := computeclient.ReleaseRunTarget(ctx, h.owner, target, hid); err != nil || !rel.Released {
		t.Fatalf("release: %+v %v", rel, err)
	}
	if w := h.do(t, "DELETE", "/sandboxes/"+own, "", hdr, nil); w.Code != 204 {
		t.Fatalf("kill: %d %s", w.Code, w.Body)
	}
	// The whole seconds each box lived, by its row.
	var mine, other int64
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) { // rows are written as boxes end
		all, err := computeclient.Usage(ctx, h.owner, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(all.Boxes) == 2 {
			for _, u := range all.Boxes {
				if u.Handle == byHand.Handle {
					other = int64(u.LeaseS)
				} else {
					mine = int64(u.LeaseS)
				}
			}
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the usage record has %d rows, want the two boxes'", len(all.Boxes))
		}
	}
	run := func(args ...string) (int, string) {
		var out bytes.Buffer
		var code int
		stderrOf(t, func() { code = usage(args, &out, h.dial) })
		return code, out.String()
	}
	lines := fmt.Sprintf("key %s size micro sandboxes 1 running_seconds %d paused_seconds 0\nkey (no key's) size micro sandboxes 1 running_seconds %d paused_seconds 0\n", k.name, mine, other)
	if code, out := run(); code != 0 || out != lines {
		t.Fatalf("usage: exit %d\n%s\nwant\n%s", code, out, lines)
	}
	soon := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if code, out := run("--since", "2026-01-01T00:00:00Z", "--until", soon); code != 0 || out != lines {
		t.Fatalf("usage of a span that holds both ends: exit %d\n%s", code, out)
	}
	for _, args := range [][]string{{"--since", soon}, {"--until", "2026-01-01T00:00:00Z"}} {
		if code, out := run(args...); code != 0 || out != "" {
			t.Fatalf("usage %v, a span neither box ended in: exit %d\n%s", args, code, out)
		}
	}
	var sums []keyUse
	want := []keyUse{{Key: k.name, Size: "micro", Sandboxes: 1, RunningSeconds: mine}, {Size: "micro", Sandboxes: 1, RunningSeconds: other}}
	if code, out := run("--json"); code != 0 || json.Unmarshal([]byte(out), &sums) != nil || !reflect.DeepEqual(sums, want) {
		t.Fatalf("usage --json: exit %d\n%s\nwant %+v", code, out, want)
	}
	for _, args := range [][]string{{"--since", "yesterday"}, {"--until", "tomorrow"}, {"--since", soon, "--until", soon}, {"--since", soon, "--until", "2026-01-01T00:00:00Z"}} {
		if code, out := run(args...); code != 1 || out != "" {
			t.Fatalf("usage %v: exit %d\n%s", args, code, out)
		}
	}
}

// meter is `potluck-e2b usage --json` beside a daemon whose usage record is d
// and a state directory that holds one key, testKey, acting as the address
// door, and journal as its pauses.jsonl ("": no file).
func (d *usageRecord) meter(t *testing.T, journal string) (code int, sums []keyUse, said string) {
	t.Helper()
	code, out, said := d.meterIn(t, meterDir(t, journal), "--json")
	if code == 0 {
		if err := json.Unmarshal([]byte(out), &sums); err != nil {
			t.Fatalf("usage --json printed %q: %v", out, err)
		}
	}
	return code, sums, said
}

// meterDir is a state directory with one key, testKey, and journal as its
// pauses.jsonl ("": no file).
func meterDir(t *testing.T, journal string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keys"), []byte(testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if journal != "" {
		if err := os.WriteFile(filepath.Join(dir, "pauses.jsonl"), []byte(journal), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// meterIn is `potluck-e2b usage` with args beside a daemon whose usage record
// is d, read as the address door, over the state directory dir: its exit
// code, what it printed and what it said on stderr. A run that fails prints
// nothing.
func (d *usageRecord) meterIn(t *testing.T, dir string, args ...string) (code int, printed, said string) {
	t.Helper()
	var out bytes.Buffer
	said = stderrOf(t, func() {
		code = usage(args, &out, func(string, string) (string, *client.Client, error) { return dir, d.client("door"), nil })
	})
	if code != 0 && out.Len() != 0 {
		t.Fatalf("usage exited %d and printed %q", code, out.String())
	}
	return code, out.String(), said
}

// pauseLine is a line of pauses.jsonl as docs/daemon.md gives it: event of
// the box with handle, after into the day.
func pauseLine(event, handle string, after time.Duration) string {
	return fmt.Sprintf(`{"at":%q,"event":%q,"sandbox":%q,"handle":%q,"key":"k"}`+"\n", usageDay.Add(after).Format(time.RFC3339Nano), event, sandboxID(handle), handle)
}

// TestUsagePausedTime: a sandbox's life is its row's lease seconds from its
// acquire, whenever its row says it ended, and its paused seconds are the
// time between each pause line and the next resume line; the lines count by
// their times whatever their order, a pause with no resume lasts to the end,
// and a line outside the life is cut to it. An end line cuts the life where
// the gateway's clock ended the sandbox before its box, to the whole seconds
// before it. The paused seconds are the whole ones and the rest of the life
// ran, a started second counted. Another box's lines change nothing, a row
// that is not billed has no seconds whatever its lines, and the seconds of
// two sandboxes of one key and size add up. The lines the command prints say
// the same, as text and as JSON.
func TestUsagePausedTime(t *testing.T) {
	key := &apiKey{name: keyName(testKey)}
	s := time.Second
	type line struct {
		event string
		at    time.Duration
	}
	for _, c := range []struct {
		name            string
		lines           []line
		running, paused int64
	}{
		{"no lines", nil, 1000, 0},
		{"a pause and its resume", []line{{"pause", 100 * s}, {"resume", 300 * s}}, 800, 200},
		{"a pause with no resume", []line{{"pause", 100 * s}}, 100, 900},
		{"the resume written before its pause", []line{{"resume", 300 * s}, {"pause", 100 * s}}, 800, 200},
		{"a second pause line", []line{{"pause", 100 * s}, {"pause", 200 * s}, {"resume", 300 * s}}, 800, 200},
		{"resume lines with no pause", []line{{"resume", 50 * s}, {"pause", 100 * s}, {"resume", 300 * s}, {"resume", 400 * s}}, 800, 200},
		{"two pauses", []line{{"pause", 100 * s}, {"resume", 300 * s}, {"pause", 500 * s}, {"resume", 600 * s}}, 700, 300},
		{"a pause from before the acquire", []line{{"pause", -50 * s}, {"resume", 300 * s}}, 700, 300},
		{"a pause and resume before the acquire", []line{{"pause", -50 * s}, {"resume", -10 * s}}, 1000, 0},
		{"a resume after the end", []line{{"pause", 900 * s}, {"resume", 1100 * s}}, 900, 100},
		{"a pause and resume after the end", []line{{"pause", 1100 * s}, {"resume", 1200 * s}}, 1000, 0},
		{"an end line", []line{{"end", 600 * s}}, 600, 0},
		{"an end line while paused", []line{{"pause", 100 * s}, {"end", 600 * s}}, 100, 500},
		{"an end line, then lines past it", []line{{"end", 600 * s}, {"pause", 700 * s}, {"resume", 800 * s}}, 600, 0},
		{"an end line after the life", []line{{"end", 1200 * s}}, 1000, 0},
		{"an end line before the acquire", []line{{"pause", 100 * s}, {"end", -5 * s}}, 0, 0},
		{"two end lines", []line{{"end", 700 * s}, {"end", 600 * s}}, 600, 0},
		{"an end line within a second", []line{{"end", 600*s + 600*time.Millisecond}}, 600, 0},
		{"an end line within a second, while paused", []line{{"pause", 100*s + 700*time.Millisecond}, {"end", 600*s + 600*time.Millisecond}}, 101, 499},
		{"each line written twice", []line{{"pause", 100 * s}, {"pause", 100 * s}, {"resume", 300 * s}, {"resume", 300 * s}}, 800, 200},
		{"parts of a second", []line{{"pause", 100*s + 250*time.Millisecond}, {"resume", 300*s + 750*time.Millisecond}}, 800, 200},
	} {
		d := &usageRecord{page: 1000}
		d.ended("door", key, 1000*s, "small", 1000, true)
		d.ended("door", key, 1000*s, "large", 1000, true) // lives beside it, with no lines
		journal := pauseLine("pause", "box:b/h7", 10*s)   // a box that is in no row
		for _, l := range c.lines {
			journal += pauseLine(l.event, d.rows[0].Handle, l.at)
		}
		code, sums, said := d.meter(t, journal)
		want := []keyUse{{key.name, "large", 1, 1000, 0}, {key.name, "small", 1, c.running, c.paused}}
		if code != 0 || !reflect.DeepEqual(sums, want) {
			t.Errorf("%s: exit %d, %+v, %s; want %+v", c.name, code, sums, said, want)
		}
	}
	// The life is the row's lease seconds, wherever the row's end is; here with a pause from its 900th second on.
	for _, c := range []struct {
		name            string
		ended           time.Duration // the row's end, after its acquire
		lease           int
		running, paused int64
	}{
		{"a row that ended as its lease did", 1000 * s, 1000, 900, 100},
		{"a row that ended in the second after its lease's whole ones", 1000*s + 900*time.Millisecond, 1000, 900, 100},
		{"a row that ended long after its lease", 1500 * s, 1000, 900, 100},
		{"a row with no whole second of lease", 400 * time.Millisecond, 0, 0, 0},
	} {
		d := &usageRecord{page: 1000}
		d.ended("door", key, c.ended, "small", 0, true)
		d.rows[0].Acquired, d.rows[0].LeaseS = usageDay.Format(usageTime), c.lease
		want := []keyUse{{key.name, "small", 1, c.running, c.paused}}
		if code, sums, said := d.meter(t, pauseLine("pause", d.rows[0].Handle, 900*s)); code != 0 || !reflect.DeepEqual(sums, want) {
			t.Errorf("%s: exit %d, %+v, %s; want %+v", c.name, code, sums, said, want)
		}
		want[0].RunningSeconds, want[0].PausedSeconds = int64(c.lease), 0
		if code, sums, said := d.meter(t, ""); code != 0 || !reflect.DeepEqual(sums, want) {
			t.Errorf("%s, never paused: exit %d, %+v, %s; want %+v", c.name, code, sums, said, want)
		}
	}
	// A row that is not billed, with lines and without its times.
	d := &usageRecord{page: 1000}
	d.ended("door", key, 1000*s, "small", 1000, false)
	d.ended("door", key, 1000*s, "small", 0, false)
	d.rows[1].Acquired = ""
	want := []keyUse{{key.name, "small", 2, 0, 0}}
	if code, sums, said := d.meter(t, pauseLine("pause", d.rows[0].Handle, 100*s)); code != 0 || !reflect.DeepEqual(sums, want) {
		t.Errorf("rows that are not billed: exit %d, %+v, %s; want %+v", code, sums, said, want)
	}
	// Two sandboxes of one key and size.
	d = &usageRecord{page: 1000}
	d.ended("door", key, 1000*s, "small", 1000, true)
	d.ended("door", key, 1000*s, "small", 1000, true)
	want = []keyUse{{key.name, "small", 2, 800, 1200}}
	if code, sums, said := d.meter(t, pauseLine("pause", d.rows[0].Handle, 100*s)+pauseLine("pause", d.rows[1].Handle, 700*s)); code != 0 || !reflect.DeepEqual(sums, want) {
		t.Errorf("two paused sandboxes of one key and size: exit %d, %+v, %s; want %+v", code, sums, said, want)
	}
	// A billed row that does not say when it was acquired gives no sums.
	d = &usageRecord{page: 1000, mangle: func(u *computeapi.BoxUsage) { u.Acquired = "" }}
	d.ended("door", key, 1000*s, "small", 1000, true)
	if code, sums, said := d.meter(t, ""); code != 1 || sums != nil || !strings.Contains(said, "does not say when") || !strings.Contains(said, d.rows[0].Handle) {
		t.Errorf("a billed row with no acquire time: exit %d, %+v, %q", code, sums, said)
	}
	// The lines the command prints, and the journal it reads: the state directory's, wherever the keys file is.
	d = &usageRecord{page: 1000}
	d.ended("door", key, 1000*s, "small", 1000, true)
	state := meterDir(t, pauseLine("pause", d.rows[0].Handle, 100*s)+pauseLine("resume", d.rows[0].Handle, 300*s))
	keys := filepath.Join(meterDir(t, pauseLine("pause", d.rows[0].Handle, 500*s)), "keys")
	printed := "key " + key.name + " size small sandboxes 1 running_seconds 800 paused_seconds 200\n"
	for _, args := range [][]string{nil, {"--keys", keys}} {
		if code, out, said := d.meterIn(t, state, args...); code != 0 || out != printed {
			t.Errorf("usage %v: exit %d, %q, %s; want %q", args, code, out, said, printed)
		}
	}
	printed = `[{"key":"` + key.name + `","size":"small","sandboxes":1,"running_seconds":800,"paused_seconds":200}]` + "\n"
	if code, out, said := d.meterIn(t, state, "--json"); code != 0 || out != printed {
		t.Errorf("usage --json: exit %d, %q, %s; want %q", code, out, said, printed)
	}
}

// TestUsageJournal: the journal is <state>/pauses.jsonl. A line a failed
// write cut is passed over, in the middle of the file and at its end, and so
// is an empty one; a whole last line counts with no newline after it. A whole
// line that is not a gateway's, or a journal that cannot be read, gives no
// sums and names the file, and the line by its place among all the file's.
func TestUsageJournal(t *testing.T) {
	key := &apiKey{name: keyName(testKey)}
	s := time.Second
	d := &usageRecord{page: 1000}
	d.ended("door", key, 1000*s, "small", 1000, true)
	box := d.rows[0].Handle
	pause, resume := pauseLine("pause", box, 100*s), pauseLine("resume", box, 300*s)
	whole := []keyUse{{key.name, "small", 1, 1000, 0}}
	for _, c := range []struct {
		name, journal   string
		running, paused int64
	}{
		{"a cut line at the start", pause[:40] + "\n" + pause + resume, 800, 200},
		{"a cut line at the end", pause + resume + pauseLine("pause", box, 500*s)[:40], 800, 200},
		{"empty lines", "\n" + pause + "\n\n" + resume + "\n", 800, 200},
		{"a whole last line with no newline", pause + strings.TrimSuffix(resume, "\n"), 800, 200},
		{"a line cut to its first byte", pause + "{\n" + resume, 800, 200},
	} {
		want := []keyUse{{key.name, "small", 1, c.running, c.paused}}
		if code, sums, said := d.meter(t, c.journal); code != 0 || !reflect.DeepEqual(sums, want) {
			t.Errorf("%s: exit %d, %+v, %s; want %+v", c.name, code, sums, said, want)
		}
	}
	at, id := usageDay.Add(100*s).Format(time.RFC3339Nano), sandboxID(box)
	for name, bad := range map[string]string{
		"an event no gateway writes":         fmt.Sprintf(`{"at":%q,"event":"nap","sandbox":%q,"handle":%q,"key":"k"}`, at, id, box),
		"no event":                           fmt.Sprintf(`{"at":%q,"sandbox":%q,"handle":%q,"key":"k"}`, at, id, box),
		"a time that does not read":          fmt.Sprintf(`{"at":"noon","event":"pause","sandbox":%q,"handle":%q,"key":"k"}`, id, box),
		"no time":                            fmt.Sprintf(`{"event":"pause","sandbox":%q,"handle":%q,"key":"k"}`, id, box),
		"no handle":                          fmt.Sprintf(`{"at":%q,"event":"pause","sandbox":%q,"key":"k"}`, at, sandboxID("")),
		"a handle that is no box's":          fmt.Sprintf(`{"at":%q,"event":"pause","sandbox":%q,"handle":"h7","key":"k"}`, at, sandboxID("h7")),
		"no key":                             fmt.Sprintf(`{"at":%q,"event":"pause","sandbox":%q,"handle":%q}`, at, id, box),
		"a sandbox that is not its handle's": fmt.Sprintf(`{"at":%q,"event":"pause","sandbox":%q,"handle":%q,"key":"k"}`, at, sandboxID("box:b/h7"), box),
		"no sandbox":                         fmt.Sprintf(`{"at":%q,"event":"pause","handle":%q,"key":"k"}`, at, box),
		"a key that is a number":             fmt.Sprintf(`{"at":%q,"event":"pause","sandbox":%q,"handle":%q,"key":5}`, at, id, box),
		"a key that is a number and a name":  fmt.Sprintf(`{"at":%q,"event":"pause","sandbox":%q,"handle":%q,"key":5,"key":"k"}`, at, id, box),
		"a time that is a number":            fmt.Sprintf(`{"at":5,"event":"pause","sandbox":%q,"handle":%q,"key":"k"}`, id, box),
		"null":                               "null",
		"a number":                           "17",
		"a list":                             "[]",
	} {
		code, sums, said := d.meter(t, "\n"+resume[:40]+"\n"+bad+"\n"+pause)
		if code != 1 || sums != nil || !strings.Contains(said, "pauses.jsonl: line 3 ") {
			t.Errorf("a journal whose third line, after an empty one and a cut one, is %s: exit %d, %+v, %q", name, code, sums, said)
		}
	}
	// No journal: every second ran. A journal that is no file: no sums.
	if code, sums, said := d.meter(t, ""); code != 0 || !reflect.DeepEqual(sums, whole) {
		t.Errorf("no journal: exit %d, %+v, %s; want %+v", code, sums, said, whole)
	}
	dir := meterDir(t, "")
	if err := os.Mkdir(filepath.Join(dir, "pauses.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out, said := d.meterIn(t, dir, "--json"); code != 1 || out != "" || !strings.Contains(said, "pauses.jsonl") {
		t.Errorf("a journal that is a directory: exit %d, %q, %q", code, out, said)
	}
}

// TestUsageOfAPausedSandbox: on a daemon, with the gateway's own journal, the
// time a sandbox was paused past the nap time, and no more, is no part of
// its running seconds, and the two together are its row's lease seconds.
func TestUsageOfAPausedSandbox(t *testing.T) {
	h := newHarness(t)
	h.g.cfg.Pause, h.g.cfg.NapS = true, 1
	h.restart(t)
	w, id, _ := h.createAs(t, testKey, "")
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	asked := time.Now()
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	time.Sleep(2200 * time.Millisecond) // a second of nap time, which counts as running, and more than a second asleep
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":60}`); w.Code != 201 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	most := int64((time.Since(asked) - time.Second) / time.Second) // from the pause to the resume, less the nap time
	time.Sleep(1200 * time.Millisecond)                            // the resume is within the row's whole seconds
	if w := h.do(t, "DELETE", "/sandboxes/"+id, "", keyHdr, nil); w.Code != 204 {
		t.Fatalf("kill: %d %s", w.Code, w.Body)
	}
	lived := int64(-1)
	for end := time.Now().Add(30 * time.Second); lived < 0; time.Sleep(100 * time.Millisecond) { // the row is written as the box ends
		all, err := computeclient.Usage(context.Background(), h.owner, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range all.Boxes {
			lived = int64(u.LeaseS)
		}
		if lived < 0 && time.Now().After(end) {
			t.Fatal("the usage record has no row of the sandbox")
		}
	}
	var out bytes.Buffer
	var code int
	said := stderrOf(t, func() { code = usage([]string{"--json"}, &out, h.dial) })
	var sums []keyUse
	if code != 0 || json.Unmarshal(out.Bytes(), &sums) != nil || len(sums) != 1 {
		t.Fatalf("usage: exit %d, %s, %s", code, out.String(), said)
	}
	if u := sums[0]; u.Sandboxes != 1 || u.PausedSeconds < 1 || u.PausedSeconds > most || u.RunningSeconds < 1 || u.RunningSeconds+u.PausedSeconds != lived {
		b, _ := os.ReadFile(h.statePath("pauses.jsonl"))
		t.Fatalf("usage of a sandbox whose lease was %d s and that slept for more than a second of them and for %d s at most: %+v\n%s", lived, most, u, b)
	}
}
