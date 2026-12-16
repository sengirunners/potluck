package vmhost

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeSoftnetTart is a tart whose run serves the Softnet control channel
// tart is handed at fd 4 as Softnet does (softnet.policy.set, one JSON-RPC
// request a line), and keeps running as a VM would. Each request goes to
// dir/reqs before it is answered. With dir/refuse it answers an error; with
// dir/close it closes the channel at the next request, unanswered, and runs
// on. With dir/old it is a Tart older than 2.34.0: its run --help lacks
// --net-softnet-control-fd, and a run given it exits 64 as such a Tart's
// does.
func fakeSoftnetTart(t *testing.T) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "tart")
	d := strconv.Quote(dir)
	script := `#!/bin/sh
d=` + d + `
[ "$1" = run ] || exit 0
if [ -e "$d/old" ]; then
	[ "$2" = --help ] && { echo "--net-softnet --net-softnet-block --net-softnet-allow"; exit 0; }
	case " $* " in *" --net-softnet-control-fd"*) echo "Error: Unknown option '--net-softnet-control-fd'" >&2; exit 64 ;; esac
	exec sleep 600
fi
[ "$2" = --help ] && { echo "--net-softnet --net-softnet-block --net-softnet-allow --net-softnet-control-fd"; exit 0; }
case " $* " in *" --net-softnet-control-fd=4 "*) ;; *) echo "no control channel at fd 4" >"$d/bad"; exit 3 ;; esac
while IFS= read -r line <&4; do
	if [ -e "$d/close" ]; then exec 4<&-; touch "$d/closed"; exec sleep 600; fi
	printf '%s\n' "$line" >>"$d/reqs"
	id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
	if [ -e "$d/refuse" ]; then
		printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"too many rules"}}\n' "$id" >&4
	else
		printf '{"jsonrpc":"2.0","id":%s,"result":{"ruleCount":9}}\n' "$id" >&4
	fi
done
exec sleep 600
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

// bootFakeSoftnet boots an isolated box on bin under the deadman guard and
// ends it when the test does: its held pipe is the box's control channel.
func bootFakeSoftnet(t *testing.T, bin string) (*exec.Cmd, softnetHeld) {
	t.Helper()
	cmd, held, err := (tartCLI{bin: bin}).Boot("zmrt-x-r1", true, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.Close(); _ = cmd.Wait() })
	h, ok := held.(softnetHeld)
	if !ok {
		t.Fatalf("an isolated Tart boot holds no Softnet control channel: %T", held)
	}
	return cmd, h
}

// reqs is the requests the fake Softnet in dir took.
func reqs(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "reqs"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func shortSoftnetWaits(t *testing.T) {
	oldEvery, oldWait := softnetWatchEvery, softnetReplyWait
	softnetWatchEvery, softnetReplyWait = 20*time.Millisecond, 3*time.Second
	t.Cleanup(func() { softnetWatchEvery, softnetReplyWait = oldEvery, oldWait })
}

// An address this Mac gains while a box runs is blocked for that box in
// place, through the control channel tart hands Softnet, and stays blocked
// when it goes and comes back. So is a new public address, asked for when
// the Mac's addresses change. An IPv6 address needs no rule: Softnet passes
// no IPv6 from a VM.
func TestRunningTartBoxBlocksAddressesTheMacGains(t *testing.T) {
	shortSoftnetWaits(t)
	bin, dir := fakeSoftnetTart(t)
	fakeHostAddrs(t, nil, "192.168.1.20/24")
	fakePublicAddrs(t, nil, "203.0.113.50")
	_, h := bootFakeSoftnet(t, bin)
	w := newRulesWatch(h.ctl)
	ctx := context.Background()

	if why := w.tick(ctx); why != "" || len(reqs(t, dir)) != 0 {
		t.Fatalf("nothing changed, yet %q, requests %q", why, reqs(t, dir))
	}
	fakeHostAddrs(t, nil, "192.168.1.20/24", "198.51.100.7/32")
	fakePublicAddrs(t, nil, "203.0.113.50", "203.0.113.60")
	if why := w.tick(ctx); why != "" {
		t.Fatal(why)
	}
	rs := reqs(t, dir)
	if len(rs) != 2 { // the Mac's own address at once, then the public one asked for
		t.Fatalf("requests %q", rs)
	}
	last := rs[len(rs)-1]
	for _, want := range []string{`"method":"softnet.policy.set"`, `"198.51.100.7/32"`, `"203.0.113.60/32"`, `"192.168.1.20/32"`,
		`"203.0.113.50/32"`, `"@host"`, `"224.0.0.0/4"`, `"out proto tcp port 25"`, `"out proto udp @host port 53"`} {
		if !strings.Contains(last, want) {
			t.Fatalf("the rules Softnet was sent lack %s: %s", want, last)
		}
	}
	if !strings.Contains(rs[0], `"198.51.100.7/32"`) {
		t.Fatalf("the Mac's own new address waited for its public address: %s", rs[0])
	}

	// IPv6 coming, the new address going and coming back: nothing to send.
	for _, as := range [][]string{
		{"192.168.1.20/24", "198.51.100.7/32", "2001:db8::5/64"},
		{"192.168.1.20/24", "2001:db8::5/64"},
		{"192.168.1.20/24", "198.51.100.7/32"},
	} {
		fakeHostAddrs(t, nil, as...)
		if why := w.tick(ctx); why != "" {
			t.Fatal(why)
		}
	}
	if got := reqs(t, dir); len(got) != 2 || strings.Contains(strings.Join(got, ""), "2001:db8") {
		t.Fatalf("requests %q", got)
	}
}

// When the Mac's addresses cannot be read, Softnet refuses the rules, or the
// watcher panics, the box keeps its rules, the watcher says why, and the
// next tick runs as any other; once Softnet takes the rules the report goes.
// When Softnet has closed the channel, that is said for good and the box
// runs on.
func TestTartRuleWatcherFailures(t *testing.T) {
	shortSoftnetWaits(t)
	bin, dir := fakeSoftnetTart(t)
	fakeHostAddrs(t, nil, "192.168.1.20/24")
	fakePublicAddrs(t, nil, "203.0.113.50")
	cmd, h := bootFakeSoftnet(t, bin)
	w := newRulesWatch(h.ctl)
	ctx := context.Background()

	fakeHostAddrs(t, errRouteSocket)
	if why := w.tick(ctx); !strings.Contains(why, "cannot be read") {
		t.Fatalf("a failed address read: %q", why)
	}
	old := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) { panic("route socket torn") }
	if why := w.tick(ctx); !strings.Contains(why, "watcher failed") || !strings.Contains(why, "route socket torn") {
		t.Fatalf("a panic: %q", why)
	}
	interfaceAddrs = old

	touch(t, filepath.Join(dir, "refuse"))
	fakeHostAddrs(t, nil, "192.168.1.20/24", "198.51.100.7/32")
	if why := w.tick(ctx); !strings.Contains(why, "too many rules") {
		t.Fatalf("refused rules: %q", why)
	}
	os.Remove(filepath.Join(dir, "refuse"))
	if why := w.tick(ctx); why != "" {
		t.Fatalf("Softnet took the rules, yet %q", why)
	}
	if rs := reqs(t, dir); !strings.Contains(rs[len(rs)-1], `"198.51.100.7/32"`) {
		t.Fatalf("requests %q", rs)
	}

	// No one can say the public address: asked again only a minute later,
	// while the Mac's own new addresses are blocked every tick.
	asked := 0
	oldPub := PublicAddresses
	PublicAddresses = func(ctx context.Context) (PublicAddrs, error) { asked++; return PublicAddrs{}, errNoPublic }
	clock := time.Now()
	w.now = func() time.Time { return clock }
	fakeHostAddrs(t, nil, "192.168.1.20/24", "198.51.100.7/32", "198.51.100.9/32")
	for range 3 {
		if why := w.tick(ctx); !strings.Contains(why, "public address is not known") || !strings.Contains(why, "1m0s") {
			t.Fatalf("an unknown public address: %q", why)
		}
	}
	if rs := reqs(t, dir); asked != 1 || !strings.Contains(rs[len(rs)-1], `"198.51.100.9/32"`) {
		t.Fatalf("asked %d times in a minute; requests %q", asked, rs)
	}
	clock = clock.Add(softnetPublicRetry)
	PublicAddresses = oldPub
	if why := w.tick(ctx); why != "" || asked != 1 {
		t.Fatalf("a minute later, the public address known again: %q", why)
	}

	touch(t, filepath.Join(dir, "close"))
	fakeHostAddrs(t, nil, "192.168.1.20/24", "198.51.100.8/32", "198.51.100.9/32")
	why := w.tick(ctx)
	if !strings.Contains(why, "can no longer change") {
		t.Fatalf("a closed channel: %q", why)
	}
	fakeHostAddrs(t, nil, "192.168.1.20/24", "198.51.100.10/32")
	if again := w.tick(ctx); again != why {
		t.Fatalf("a closed channel is said for good: %q, then %q", why, again)
	}
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the box was stopped: %v", err)
	}
}

// The supervisor runs the watcher once the box is up and records what it
// says, which the box's status answers as isolation while the box lives.
func TestSupervisorReportsTartRules(t *testing.T) {
	shortSoftnetWaits(t)
	bin, dir := fakeSoftnetTart(t)
	fakeHostAddrs(t, nil, "192.168.1.20/24")
	fakePublicAddrs(t, nil, "203.0.113.50")
	_, h := bootFakeSoftnet(t, bin)
	st := store{t.TempDir()}
	if err := os.MkdirAll(filepath.Join(st.dir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := record{ID: "r0123456789ab", Handle: "box:t/r0123456789ab", Target: "t", Kind: "box", State: stReady}
	if err := st.save(r); err != nil {
		t.Fatal(err)
	}
	d := &drv{cfg: config{VM: "tart", Kind: "box", Target: "t"}, st: st, vm: tartCLI{}}
	isolation := func() any {
		out, err := d.status(r.Handle)
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)["isolation"]
	}

	// The Mac gained an address since the boot; Softnet refuses it at first.
	touch(t, filepath.Join(dir, "refuse"))
	fakeHostAddrs(t, nil, "192.168.1.20/24", "198.51.100.7/32")
	exited, done := make(chan struct{}), make(chan struct{})
	s := &sup{st: st, id: r.ID, log: io.Discard, held: h}
	go func() { s.keepRules(exited); close(done) }()
	defer func() { close(exited); <-done }()
	waitFor(t, "the refusal reported", func() bool { s, _ := isolation().(string); return strings.Contains(s, "too many rules") })
	os.Remove(filepath.Join(dir, "refuse"))
	waitFor(t, "the report cleared", func() bool { return isolation() == nil })
	if rs := reqs(t, dir); !strings.Contains(rs[len(rs)-1], `"198.51.100.7/32"`) {
		t.Fatalf("requests %q", rs)
	}
}

// On a Tart older than --net-softnet-control-fd an isolated box boots as it
// did before the option, with its boot-time rules, and runs: a Mac that lent
// with it keeps lending. Its status says, under isolation, that an address
// the Mac gains is open to it, and how to get a Tart that changes that.
func TestOlderTartBootsWithBootTimeRules(t *testing.T) {
	shortSoftnetWaits(t)
	bin, dir := fakeSoftnetTart(t)
	touch(t, filepath.Join(dir, "old"))
	fakeHostAddrs(t, nil, "192.168.1.20/24")
	fakePublicAddrs(t, nil, "203.0.113.50")
	cmd, h := bootFakeSoftnet(t, bin)
	if h.ctl != nil {
		t.Fatal("a Tart without the option was handed a control channel")
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { h.Close(); <-exited })
	select {
	case <-exited:
		t.Fatalf("the box ended at boot: %v", cmd.ProcessState)
	case <-time.After(300 * time.Millisecond):
	}

	st := store{t.TempDir()}
	if err := os.MkdirAll(filepath.Join(st.dir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := record{ID: "r0123456789ab", Handle: "box:t/r0123456789ab", Target: "t", Kind: "box", State: stReady}
	if err := st.save(r); err != nil {
		t.Fatal(err)
	}
	s := &sup{st: st, id: r.ID, log: io.Discard, held: h}
	s.keepRules(exited) // returns at once: nothing can change the box's rules
	d := &drv{cfg: config{VM: "tart", Kind: "box", Target: "t"}, st: st, vm: tartCLI{}}
	out, err := d.status(r.Handle)
	if err != nil {
		t.Fatal(err)
	}
	why, _ := out.(map[string]any)["isolation"].(string)
	for _, want := range []string{"has no --net-softnet-control-fd", "Tart 2.34.0 or newer", "open to it until it ends", "releases/latest"} {
		if !strings.Contains(why, want) {
			t.Errorf("isolation %q lacks %q", why, want)
		}
	}
}

var errRouteSocket = &net.OpError{Op: "route", Err: os.ErrClosed}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
