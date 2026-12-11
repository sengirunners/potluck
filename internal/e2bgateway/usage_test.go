package e2bgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
	rows  []computeapi.BoxUsage
	page  int
	deaf  bool
	bare  bool
	old   bool
	leaky bool
	reads int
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

// ended is a usage row of a box that actor acquired with key of's tag in
// its request id (nil: no key's) and that ended after into the day.
func (d *usageRecord) ended(actor string, of *apiKey, after time.Duration, size string, minutes int, billed bool) {
	request := "by-hand"
	if of != nil {
		request = "tag-" + keyTag(of) + "x"
	}
	d.rows = append(d.rows, computeapi.BoxUsage{Handle: fmt.Sprintf("box:b/h%d", len(d.rows)), Actor: actor, RequestID: request, Size: size,
		Ended: usageDay.Add(after).Format("2006-01-02T15:04:05.000000000Z"), BillableMinutes: minutes, Billed: billed})
}

// TestKeyUsageSums: each usage row is counted once, for the key whose
// address made the box with a request id that starts with its tag, at its
// size; a row that is not billed adds a sandbox and no minutes; a box a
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
	got, err := keyUsage(context.Background(), keys, usageDay, usageDay.Add(24*time.Hour))
	want := []keyUse{{"aaaa", "large", 1, 60}, {"aaaa", "small", 3, 7}, {"bbbb", "small", 1, 2}, {"cccc", "large", 1, 5}, {"dddd", "large", 1, 8},
		{"", "small", 3, 39}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage: %+v, %v; want %+v", got, err, want)
	}
	if d.reads != 3 {
		t.Fatalf("the record was read %d times for three tokens", d.reads)
	}
	// A daemon that lists another address's boxes among the caller's, or does not say whose it listed (it does
	// not read mine, and lists everyone's), gives no sums.
	d.leaky = true
	if got, err := keyUsage(context.Background(), keys, usageDay, usageDay.Add(24*time.Hour)); err == nil || got != nil || !strings.Contains(err.Error(), "among the boxes of") {
		t.Fatalf("a daemon that lists everyone's boxes as the caller's: %+v, %v", got, err)
	}
	d.leaky, d.old = false, true
	if got, err := keyUsage(context.Background(), keys, usageDay, usageDay.Add(24*time.Hour)); err == nil || got != nil || !strings.Contains(err.Error(), "whose boxes") {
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
	n, minutes := 0, 0
	add := func(after time.Duration) {
		n++
		minutes += n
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
	want := []keyUse{{"aaaa", "small", n, minutes}}
	if got, err := keyUsage(ctx, []*apiKey{k}, usageDay, usageDay.Add(24*time.Hour)); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage over %d rows read 7 at a time: %+v, %v; want %+v", n, got, err, want)
	}
	// With no bounds, as the command asks with no --since and no --until.
	if got, err := keyUsage(ctx, []*apiKey{k}, time.Unix(0, 0), time.Time{}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage with no bounds: %+v, %v; want %+v", got, err, want)
	}
	// A daemon that has yet to fill in the rows an older build wrote: they say no request ids, and no sums come
	// of it. With no until it gives no row outside what was asked, so that is what refuses.
	d.deaf, d.bare, d.page = true, true, 1000
	if got, err := keyUsage(ctx, []*apiKey{k}, time.Unix(0, 0), time.Time{}); err == nil || got != nil || !strings.Contains(err.Error(), "which request made") {
		t.Fatalf("a daemon whose rows say no request ids: %+v, %v", got, err)
	}
	d.deaf, d.bare, d.page = false, false, 7
	stranger := &apiKey{name: "aaaa", c: d.client("stranger")}
	if got, err := keyUsage(ctx, []*apiKey{stranger}, usageDay, usageDay.Add(24*time.Hour)); err != nil || len(got) != 0 {
		t.Fatalf("usage read by another address with the same tag: %+v, %v", got, err)
	}
	if got, err := keyUsage(ctx, []*apiKey{k}, usageDay.Add(24*time.Hour), usageDay); err != nil || len(got) != 0 {
		t.Fatalf("usage of a span that ends before it starts: %+v, %v", got, err)
	}
	d.deaf = true
	if got, err := keyUsage(ctx, []*apiKey{k}, usageDay, usageDay.Add(24*time.Hour)); err == nil || got != nil || !strings.Contains(err.Error(), "older than this client") {
		t.Fatalf("a daemon that does not take until: %+v, %v", got, err)
	}
	d.deaf = false
	add(23*time.Hour + 59*time.Minute) // an eighth in that instant
	if got, err := keyUsage(ctx, []*apiKey{k}, usageDay, usageDay.Add(24*time.Hour)); err == nil || got != nil || !strings.Contains(err.Error(), "one read of the usage record") {
		t.Fatalf("eight rows in one instant, read 7 at a time: %+v, %v", got, err)
	}
	if got, err := keyUsage(ctx, []*apiKey{{name: "aaaa", c: client.WithHandler(http.NotFoundHandler())}}, usageDay, usageDay.Add(time.Hour)); err == nil || got != nil || strings.Contains(err.Error(), "older than") {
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
			if u.BilledMinutes != u.Sandboxes { // each ran under a minute, and a started minute is billed
				t.Fatalf("usage line %+v: want a minute a sandbox", u)
			}
		}
		return m
	}
	want := map[string]int{h.g.keys[0].name: 2, h.g.keys[1].name: 1, "": 1}
	var got map[string]int
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) { // rows are written as boxes end
		us, err := keyUsage(ctx, h.g.keys, time.Unix(0, 0), time.Time{})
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
	if us, err := keyUsage(ctx, h.g.keys, time.Unix(0, 0), start); err != nil || len(us) != 0 {
		t.Fatalf("usage until before the first sandbox: %+v, %v", us, err)
	}
}

// TestUsageCommand: `potluck-e2b usage` prints a line per key of the keys
// file and size, and one for the boxes the keys' address made that are no
// key's, a box with a key's tag past the start of its request id among
// them; --since and --until bound it, --json prints the same sums, and a
// time that is none, or a span that ends before it starts, is refused.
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
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) { // rows are written as boxes end
		all, err := computeclient.Usage(ctx, h.owner, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(all.Boxes) == 2 {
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
	lines := "key " + k.name + " size micro sandboxes 1 billed_minutes 1\nkey (no key's) size micro sandboxes 1 billed_minutes 1\n"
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
	want := []keyUse{{Key: k.name, Size: "micro", Sandboxes: 1, BilledMinutes: 1}, {Size: "micro", Sandboxes: 1, BilledMinutes: 1}}
	if code, out := run("--json"); code != 0 || json.Unmarshal([]byte(out), &sums) != nil || !reflect.DeepEqual(sums, want) {
		t.Fatalf("usage --json: exit %d\n%s\nwant %+v", code, out, want)
	}
	for _, args := range [][]string{{"--since", "yesterday"}, {"--until", "tomorrow"}, {"--since", soon, "--until", soon}, {"--since", soon, "--until", "2026-01-01T00:00:00Z"}} {
		if code, out := run(args...); code != 1 || out != "" {
			t.Fatalf("usage %v: exit %d\n%s", args, code, out)
		}
	}
}
