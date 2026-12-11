package hostprobe

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/vmhost"
)

func checksJSON(t *testing.T, cs ...BlockCheck) string {
	b, err := json.Marshal(cs)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The block test runs conformance's net group on the binding's own driver
// and config, forbidding this machine's addresses on an open port, the
// router and the tailnet; it passes only when every net check ran and passed.
func TestBlockTest(t *testing.T) {
	withForward(t, "192.168.1.1:53", tailnetDNS)
	passing := []BlockCheck{
		{Name: "describe", OK: true},
		{Name: "a box cannot reach 192.168.1.1:53", OK: true, Group: "net"},
		{Name: "two boxes cannot reach each other", OK: true, Group: "net"},
	}
	o := BlockTestOptions{Binding: "mac-c2m4", DriverName: "tart", DriverSHA256: sumA, Driver: "/drivers/potluck-driver-tart", Suite: "potluck-conformance",
		Images: []string{pinB}, HostAddrs: []string{"192.0.2.10"},
		Config: map[string]string{"vm": "tart", "size": "c2m4", "runner_dir": "actions-runner", "reclaim_idle_s": "600",
			"image_name": "macos", "macos_slots": "1", "linux_slots": "1"}}
	for _, c := range []struct {
		name   string
		out    Result
		passed bool
		want   string
	}{
		{"all passed", Result{Stdout: checksJSON(t, passing...)}, true, ""},
		{"a net check skipped", Result{Stdout: checksJSON(t, append(passing, BlockCheck{Name: "a box cannot reach 100.100.100.100:53", OK: true, Skipped: true, Group: "net", Detail: "does not open from here"})...)}, false, "proves nothing"},
		{"a net check failed", Result{Exit: 1, Stdout: checksJSON(t, append(passing, BlockCheck{Name: "a box cannot reach 192.168.1.1:53", Group: "net", Detail: "it opened"})...)}, false, "failed: a box cannot reach 192.168.1.1:53: it opened"},
		{"describe failed", Result{Exit: 1, Stdout: checksJSON(t, BlockCheck{Name: "describe", Detail: "isolation none"})}, false, "failed: describe"},
		{"a nonzero exit", Result{Exit: 1, Stdout: checksJSON(t, passing...), Stderr: "boom"}, false, "exited 1: boom"},
		{"no net check", Result{Stdout: checksJSON(t, passing[0])}, false, "no network check"},
		{"not JSON", Result{Stdout: "PASS everything"}, false, "not its JSON results"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var line string
			run := &fakeRunner{on: func(l string) (Result, bool) { line = l; return c.out, true }}
			r := BlockTest(context.Background(), run, o)
			if r.Passed != c.passed || !strings.Contains(r.Error, c.want) || c.passed && r.Error != "" {
				t.Fatalf("passed %v error %q, want %v %q", r.Passed, r.Error, c.passed, c.want)
			}
			for _, w := range []string{"potluck-conformance /drivers/potluck-driver-tart --kind box ", "--config images=" + pinB, "--config vm=tart",
				"--only net --json", "--net-forbid 192.168.1.1:53", "--net-forbid " + tailnetDNS, "--net-forbid 192.0.2.10:", "--net-peers"} {
				if !strings.Contains(line, w) {
					t.Errorf("command lacks %q: %s", w, line)
				}
			}
			for _, k := range []string{"runner_dir", "reclaim_idle_s", "image_name", "macos_slots", "linux_slots"} {
				if strings.Contains(line, k+"=") {
					t.Errorf("command carries the bind-only key %s: %s", k, line)
				}
			}
		})
	}
}

// What cannot be proven fails before conformance runs.
func TestBlockTestRefusesUnproven(t *testing.T) {
	never := &fakeRunner{on: func(l string) (Result, bool) { t.Errorf("ran %s", l); return Result{}, true }}
	base := BlockTestOptions{Binding: "b", DriverName: "tart", DriverSHA256: sumA, Driver: "d", Images: []string{pinA}, HostAddrs: []string{"192.0.2.10"}}
	withForward(t)
	if r := BlockTest(context.Background(), never, base); r.Passed || !strings.Contains(r.Error, "cannot reach the LAN or the tailnet") {
		t.Errorf("nothing past this machine opens: %+v", r)
	}
	withForward(t, "192.168.1.1:53")
	for name, mut := range map[string]func(*BlockTestOptions){
		"no address": func(o *BlockTestOptions) { o.HostAddrs = []string{} },
		"no image":   func(o *BlockTestOptions) { o.Images = nil },
		"no pin":     func(o *BlockTestOptions) { o.DriverSHA256 = "" },
		"bad forbid": func(o *BlockTestOptions) { o.NetForbid = []string{"nas"} },
	} {
		o := base
		mut(&o)
		if r := BlockTest(context.Background(), never, o); r.Passed || r.Error == "" {
			t.Errorf("%s: %+v", name, r)
		}
	}
	// The owner's own target counts when nothing past this machine opens by itself.
	withForward(t)
	o := base
	o.NetForbid = []string{"192.168.1.20:445"}
	var line string
	run := &fakeRunner{on: func(l string) (Result, bool) {
		line = l
		return Result{Stdout: checksJSON(t, BlockCheck{Name: "n", OK: true, Group: "net"})}, true
	}}
	if r := BlockTest(context.Background(), run, o); !r.Passed || !strings.Contains(line, "--net-forbid 192.168.1.20:445") || len(r.Notes) != 1 || r.Notes[0] != forwardUnchecked {
		t.Errorf("an owner's target: %+v %s", r, line)
	}
}

func TestRecordBlockTest(t *testing.T) {
	dir := t.TempDir()
	if _, ok, err := LoadBlockTest(dir, "mac-c2m4"); ok || err != nil {
		t.Fatalf("none recorded: %v %v", ok, err)
	}
	want := BlockTestResult{Binding: "mac-c2m4", Passed: true, Forbid: []string{tailnetDNS}}
	if err := RecordBlockTest(dir, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := LoadBlockTest(dir, "mac-c2m4")
	if !ok || err != nil || !got.Passed || got.Binding != want.Binding {
		t.Fatalf("got %+v %v %v", got, ok, err)
	}
	for _, bad := range []string{"../x", "a/b", "", ".hidden"} {
		if err := RecordBlockTest(dir, BlockTestResult{Binding: bad}); err == nil {
			t.Errorf("binding %q: recorded", bad)
		}
	}
	// A record that cannot be read, or names another binding, is never a pass.
	p := filepath.Join(dir, "isolation", "mac-c2m4.json")
	for _, body := range []string{"{", `{"binding":"other","passed":true}`} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if r, ok, err := LoadBlockTest(dir, "mac-c2m4"); err == nil || ok || r.Passed {
			t.Errorf("%s: %+v %v %v", body, r, ok, err)
		}
	}
}

func TestGatewayFromRouteGet(t *testing.T) {
	const out = "   route to: default\ndestination: default\n       mask: default\n    gateway: 192.168.1.1\n  interface: en0\n"
	if g := gatewayFromRouteGet(out); g != "192.168.1.1" {
		t.Errorf("got %q", g)
	}
	for _, s := range []string{"    gateway: utun4\n", "    gateway: fe80::1%en0\n", "interface: en0\n", ""} {
		if g := gatewayFromRouteGet(s); g != "" {
			t.Errorf("%q: got %q", s, g)
		}
	}
}

// Every Tart box gets egress through Softnet, so share forbids the forward
// path on Tart too, or says that is unchecked.
func TestShareTartForbidsForwardPath(t *testing.T) {
	ociDefaultPin(t)
	withForward(t, "192.168.1.1:53", tailnetDNS)
	var line string
	run := &fakeRunner{on: func(l string) (Result, bool) {
		if strings.HasPrefix(l, "zm-run-conformance ") {
			line = l
		}
		return Result{}, true
	}}
	bind := binderFunc(func(context.Context, computeapi.BindRunTargetRequest) (computeapi.RunTargetView, error) {
		return computeapi.RunTargetView{}, nil
	})
	if _, err := shareOn(context.Background(), run, bind, ShareOptions{Report: macReport(), NamePrefix: "m", Sizes: []string{"c2m4"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, "--net-forbid 192.168.1.1:53") || !strings.Contains(line, "--net-forbid "+tailnetDNS) {
		t.Errorf("tart's conformance run does not forbid the forward path: %s", line)
	}
	// Softnet blocks this machine's public address, so the run forbids the
	// router there too.
	withPublic(t, "203.0.113.7:443")
	line = ""
	res, err := shareOn(context.Background(), run, bind, ShareOptions{Report: macReport(), NamePrefix: "m", Sizes: []string{"c2m4"}})
	if err != nil || !strings.Contains(line, "--net-forbid 203.0.113.7:443") || strings.Contains(strings.Join(res.Notes, "\n"), "public address (") {
		t.Errorf("tart's conformance run does not forbid the public address: %v %q: %s", err, res.Notes, line)
	}
	// The public address alone is forbidden, and is no stand-in for the
	// forward path, which the result says went unchecked.
	withForward(t)
	line = ""
	res, err = shareOn(context.Background(), run, bind, ShareOptions{Report: macReport(), NamePrefix: "m", Sizes: []string{"c2m4"}})
	if err != nil || !strings.Contains(line, "--net-forbid 203.0.113.7:443") || !strings.Contains(strings.Join(res.Notes, "\n"), forwardUnchecked) {
		t.Errorf("only the public address opens on tart: %v %q: %s", err, res.Notes, line)
	}
	withPublic(t)
	res, err = shareOn(context.Background(), &fakeRunner{on: func(string) (Result, bool) { return Result{}, true }}, bind,
		ShareOptions{Report: macReport(), NamePrefix: "m", Sizes: []string{"c2m4"}})
	if err != nil || !strings.Contains(strings.Join(res.Notes, "\n"), forwardUnchecked) {
		t.Errorf("no forward target on tart: %v %q", err, res.Notes)
	}
	// An address nobody could tell is said to have gone unchecked.
	unknown := publicTargets
	publicTargets = func() ([]string, error) { return nil, errors.New("no source answered") }
	res, err = shareOn(context.Background(), &fakeRunner{on: func(string) (Result, bool) { return Result{}, true }}, bind,
		ShareOptions{Report: macReport(), NamePrefix: "m", Sizes: []string{"c2m4"}})
	publicTargets = unknown
	if err != nil || !strings.Contains(strings.Join(res.Notes, "\n"), "public address is not checked: no source answered") {
		t.Errorf("tart with the public address unknown: %v %q", err, res.Notes)
	}
	// A dry run probes nothing: it dials no router and asks nobody where this
	// machine is seen.
	probed := 0
	oldForward, oldPublic := forwardTargets, publicTargets
	t.Cleanup(func() { forwardTargets, publicTargets = oldForward, oldPublic })
	forwardTargets = func() []string { probed++; return []string{"192.168.1.1:53"} }
	publicTargets = func() ([]string, error) { probed++; return []string{"203.0.113.7:443"}, nil }
	res, err = shareOn(context.Background(), &fakeRunner{on: func(string) (Result, bool) { return Result{}, true }}, bind,
		ShareOptions{Report: macReport(), NamePrefix: "m", Sizes: []string{"c2m4"}, DryRun: true})
	if err != nil || probed != 0 {
		t.Errorf("a dry run probed %d times: %v", probed, err)
	}
	if _, err := shareOn(context.Background(), &fakeRunner{on: func(string) (Result, bool) { return Result{}, true }}, bind,
		ShareOptions{Report: macReport(), NamePrefix: "m", Sizes: []string{"c2m4"}}); err != nil || probed != 2 {
		t.Errorf("a share for real probed %d times, want 2: %v", probed, err)
	}
}

// Check's conformance run config and suiteConfig agree: every key a size's
// binding carries beyond its run's is bind-only, so the block test runs
// exactly the config share checked.
func TestSuiteConfigMatchesShare(t *testing.T) {
	ociDefaultPin(t)
	for name, o := range map[string]ShareOptions{
		"oci runner":  {Report: withNet(bigReport(), BoxNet)},
		"mac":         {Report: macReport(), ReclaimIdleS: 600},
		"jobs only":   {Report: withNet(bigReport(), BoxNet), RunnerDir: "none"},
		"one at once": {Report: smallReport(), Images: []string{pinA}, RunnerDir: "none"},
	} {
		o.NamePrefix, o.DryRun = "h", true
		res, err := shareOn(context.Background(), &fakeRunner{}, nil, o)
		if err != nil || len(res.Sizes) == 0 {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
		for _, sr := range res.Sizes {
			ran := map[string]string{}
			for i, a := range sr.Conformance {
				if a == "--config" {
					k, v, _ := strings.Cut(sr.Conformance[i+1], "=")
					ran[k] = v
				}
			}
			got := suiteConfig(sr.Config, res.Images)
			if len(got) != len(ran) {
				t.Errorf("%s %s: suiteConfig %v, conformance ran %v", name, sr.Binding, got, ran)
			}
			for k, v := range ran {
				if got[k] != v {
					t.Errorf("%s %s: %s=%q, conformance ran %q", name, sr.Binding, k, got[k], v)
				}
			}
		}
	}
}

// Two driver programs' sums, as pinned.
const (
	sumA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sumB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// A record counts only for the binding it tested; link-local host
// addresses are not forbidden (the suite skips them, failing the test).
func TestBlockTestFingerprintAndLinkLocal(t *testing.T) {
	cfg := map[string]string{"vm": "tart", "size": "c2m4", "reclaim_idle_s": "600"}
	fp := BindingFingerprint("tart", sumA, cfg, []string{pinB})
	moved := map[string]string{"vm": "tart", "size": "c2m4", "reclaim_idle_s": "900"}
	if BindingFingerprint("tart", sumA, moved, []string{pinB}) != fp {
		t.Errorf("a bind-only key changed the fingerprint")
	}
	for name, other := range map[string]string{
		"driver":         BindingFingerprint("local", sumA, cfg, []string{pinB}),
		"config":         BindingFingerprint("tart", sumA, map[string]string{"vm": "oci", "size": "c2m4"}, []string{pinB}),
		"images":         BindingFingerprint("tart", sumA, cfg, []string{pinA}),
		"driver program": BindingFingerprint("tart", sumB, cfg, []string{pinB}),
	} {
		if other == fp {
			t.Errorf("another %s, same fingerprint", name)
		}
	}
	withForward(t, "192.168.1.1:53")
	var line string
	run := &fakeRunner{on: func(l string) (Result, bool) {
		line = l
		return Result{Stdout: checksJSON(t, BlockCheck{Name: "n", OK: true, Group: "net"})}, true
	}}
	r := BlockTest(context.Background(), run, BlockTestOptions{Binding: "b", DriverName: "tart", DriverSHA256: sumA, Driver: "d", Config: cfg, Images: []string{pinB},
		HostAddrs: []string{"169.254.3.4", "192.0.2.10"}})
	if !r.Passed || r.Fingerprint != fp || strings.Contains(line, "169.254.3.4") || !strings.Contains(line, "192.0.2.10:") {
		t.Errorf("%+v: %s", r, line)
	}
	if r := BlockTest(context.Background(), run, BlockTestOptions{Binding: "b", DriverName: "tart", DriverSHA256: sumA, Driver: "d", Images: []string{pinB}, HostAddrs: []string{"169.254.3.4"}}); r.Passed {
		t.Errorf("only a link-local address: passed")
	}
}

// The router's targets at this machine's public addresses are each address
// on the first port that opens from here: its admin page, its resolver or its
// port-forwarding service. An address where nothing opens gives none, and
// neither does one that is this machine's own: no router is at it.
func TestPublicTargets(t *testing.T) {
	open := map[string]bool{"192.168.1.1:80": true, "203.0.113.7:443": true, "203.0.113.7:5000": true, "198.51.100.9:5000": true, "198.51.100.20:443": true}
	opens := func(a string) bool { return open[a] }
	pub := []netip.Addr{netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("198.51.100.9"), netip.MustParseAddr("198.51.100.10"), netip.MustParseAddr("198.51.100.20")}
	got, silent := publicTargetsOf(pub, []string{"192.168.1.20", "198.51.100.20"}, opens)
	if want := []string{"203.0.113.7:443", "198.51.100.9:5000"}; !slices.Equal(got, want) || !slices.Equal(silent, []string{"198.51.100.10"}) {
		t.Fatalf("targets %v and silent %v, want %v and 198.51.100.10", got, silent, want)
	}
	if got, silent := publicTargetsOf(pub[3:], []string{"198.51.100.20"}, opens); len(got) != 0 || len(silent) != 0 {
		t.Fatalf("this machine's own address: targets %v, silent %v, want none", got, silent)
	}
	// This machine's own address before a router's: the router's is tried all
	// the same.
	if got, silent := publicTargetsOf([]netip.Addr{pub[3], pub[0], pub[2]}, []string{"198.51.100.20"}, opens); !slices.Equal(got, []string{"203.0.113.7:443"}) || !slices.Equal(silent, []string{"198.51.100.10"}) {
		t.Fatalf("an own address first: targets %v, silent %v", got, silent)
	}
	if got, want := forwardTargetsOf("192.168.1.1", opens), []string{"192.168.1.1:80"}; !slices.Equal(got, want) {
		t.Fatalf("forward targets %v, want %v", got, want)
	}
}

// The targets are where the sources last said this machine is, not every
// address a box is kept from: an address the network had before is another
// machine's by then, and is not dialled. An unknown address is an error.
func TestPublicTargetsAreTheCurrentAddress(t *testing.T) {
	oldAddrs, oldOpens := vmhost.PublicAddresses, opens
	t.Cleanup(func() { vmhost.PublicAddresses, opens = oldAddrs, oldOpens })
	var mu sync.Mutex
	var dialled []string
	opens = func(a string) bool {
		mu.Lock()
		defer mu.Unlock()
		dialled = append(dialled, a)
		return strings.HasSuffix(a, ":8443")
	}
	vmhost.PublicAddresses = func(context.Context) (vmhost.PublicAddrs, error) {
		return vmhost.PublicAddrs{Block: []netip.Addr{netip.MustParseAddr("198.51.100.9"), netip.MustParseAddr("203.0.113.7")}, Current: []netip.Addr{netip.MustParseAddr("203.0.113.7")}}, nil
	}
	got, err := publicTargetsReal()
	if err != nil || !slices.Equal(got, []string{"203.0.113.7:8443"}) {
		t.Fatalf("targets %v, %v", got, err)
	}
	if len(dialled) != len(publicPorts) || slices.ContainsFunc(dialled, func(a string) bool { return !strings.HasPrefix(a, "203.0.113.7:") }) {
		t.Fatalf("dialled %v, want the current address on each of %v", dialled, publicPorts)
	}
	// Of two addresses the sources said, the one that opens is a target and
	// the one that does not is said.
	vmhost.PublicAddresses = func(context.Context) (vmhost.PublicAddrs, error) {
		return vmhost.PublicAddrs{Current: []netip.Addr{netip.MustParseAddr("198.51.100.9"), netip.MustParseAddr("203.0.113.7")}}, nil
	}
	opens = func(a string) bool { return a == "203.0.113.7:8443" }
	if got, err := publicTargetsReal(); err == nil || !slices.Equal(got, []string{"203.0.113.7:8443"}) || !strings.Contains(err.Error(), "nothing opens at 198.51.100.9 from this machine") {
		t.Fatalf("one address open, one silent: %v, %v", got, err)
	}
	vmhost.PublicAddresses = func(context.Context) (vmhost.PublicAddrs, error) {
		return vmhost.PublicAddrs{Block: []netip.Addr{netip.MustParseAddr("198.51.100.9"), netip.MustParseAddr("203.0.113.7")}, Current: []netip.Addr{netip.MustParseAddr("203.0.113.7")}}, nil
	}
	// An address that opens on no port from here is said, not passed over.
	opens = func(string) bool { return false }
	if got, err := publicTargetsReal(); err == nil || len(got) != 0 || !strings.Contains(err.Error(), "nothing opens at 203.0.113.7 from this machine") {
		t.Fatalf("with nothing open at the address: %v, %v", got, err)
	}
	vmhost.PublicAddresses = func(context.Context) (vmhost.PublicAddrs, error) {
		return vmhost.PublicAddrs{}, errors.New("no source answered")
	}
	if got, err := publicTargetsReal(); err == nil || len(got) != 0 || !strings.Contains(err.Error(), "no source answered") {
		t.Fatalf("with the address unknown: %v, %v", got, err)
	}
	// An answer that does not say where the router is leaves it unknown.
	vmhost.PublicAddresses = func(context.Context) (vmhost.PublicAddrs, error) {
		return vmhost.PublicAddrs{Block: []netip.Addr{netip.MustParseAddr("198.51.100.9")}}, nil
	}
	if got, err := publicTargetsReal(); err == nil || len(got) != 0 || !strings.Contains(err.Error(), "public address is not known") {
		t.Fatalf("with no current address: %v, %v", got, err)
	}
	// An address the sources said that is this machine's own is no router's:
	// nothing is tried there, and nothing is said of it.
	own := slices.DeleteFunc(HostAddrs(), func(a string) bool {
		ip, err := netip.ParseAddr(a)
		return err != nil || !ip.Is4()
	})
	if len(own) > 0 {
		vmhost.PublicAddresses = func(context.Context) (vmhost.PublicAddrs, error) {
			return vmhost.PublicAddrs{Current: []netip.Addr{netip.MustParseAddr(own[0])}}, nil
		}
		opens = func(a string) bool { t.Errorf("this machine's own address was tried: %s", a); return false }
		if got, err := publicTargetsReal(); err != nil || len(got) != 0 {
			t.Fatalf("with this machine's own address %s the public one: %v, %v", own[0], got, err)
		}
	}
	// The ports tried are the ones docs/network.md names.
	if want := []string{"443", "80", "53", "8443", "8080", "5000"}; !slices.Equal(publicPorts, want) {
		t.Fatalf("the ports a router is tried on: %v, want %v", publicPorts, want)
	}
}

// publicTargetsReal is publicTargets as the program has it: TestMain
// replaces the variable.
var publicTargetsReal = publicTargets

// The block test forbids the router at this machine's public address on the
// layers that block it (Tart, cloudhv, oci on Potluck's own network, under
// either name) and for a driver that names no layer; on a layer that does
// not (Incus, oci on an owner's network) it forbids nothing there and says so.
// An oci box with no network is told nothing: it reaches nowhere.
func TestBlockTestForbidsThePublicAddress(t *testing.T) {
	withForward(t, "192.168.1.1:53")
	var asked int
	old := publicTargets
	publicTargets = func() ([]string, error) { asked++; return []string{"203.0.113.7:443"}, nil }
	t.Cleanup(func() { publicTargets = old })
	passing := checksJSON(t, BlockCheck{Name: "describe", OK: true}, BlockCheck{Name: "a box cannot reach 192.168.1.1:53", OK: true, Group: "net"})
	for _, c := range []struct {
		driver, vm, network string
		forbidden, noted    bool
	}{
		{"tart", "", "", true, false}, {"tart", "tart", "", true, false}, {"tart", "cloudhv", "", true, false}, {"tart", "incus", "", false, true},
		{"tart", "oci", BoxNet, true, false}, {"tart", "oci", LegacyBoxNet, true, false}, {"tart", "oci", "mine", false, true}, {"tart", "oci", "", false, false}, {"tart", "oci", "none", false, false},
		{"other", "oci", "", true, false},
	} {
		t.Run(c.driver+"/"+c.vm+"/"+c.network, func(t *testing.T) {
			var line string
			run := &fakeRunner{on: func(l string) (Result, bool) { line = l; return Result{Stdout: passing}, true }}
			cfg := map[string]string{}
			if c.vm != "" {
				cfg["vm"] = c.vm
			}
			if c.network != "" {
				cfg["oci_network"] = c.network
			}
			r := BlockTest(context.Background(), run, BlockTestOptions{Binding: "b", DriverName: c.driver, DriverSHA256: sumA, Driver: "d", Suite: "potluck-conformance",
				Images: []string{pinB}, HostAddrs: []string{"192.0.2.10"}, Config: cfg})
			if !r.Passed {
				t.Fatalf("not passed: %s", r.Error)
			}
			if got := strings.Contains(line, "--net-forbid 203.0.113.7:443") && slices.Contains(r.Forbid, "203.0.113.7:443"); got != c.forbidden {
				t.Errorf("public address forbidden %v, want %v: %s", got, c.forbidden, line)
			}
			if got := strings.Contains(strings.Join(r.Notes, "\n"), "public address (it opens at 203.0.113.7:443)"); got != c.noted {
				t.Errorf("note of the unblocked public address %v, want %v: %q", got, c.noted, r.Notes)
			}
			// A box with no network reaches nowhere: nobody is asked where
			// this machine is seen.
			if want := c.forbidden || c.noted; (asked > 0) != want {
				t.Errorf("the public address was asked for %d times, want asked %v", asked, want)
			}
			asked = 0
		})
	}
}

// What the block test could not hold a box to is in its notes whether it
// passes or fails: an unknown public address on a layer that blocks it, and
// on a layer that does not, that a box is not kept from it, said whether or
// not a router was found there, and even when nothing else opens from here
// and the test fails for that.
func TestBlockTestNotesWhatItCouldNotCheck(t *testing.T) {
	passing := checksJSON(t, BlockCheck{Name: "describe", OK: true}, BlockCheck{Name: "a box cannot reach 192.168.1.1:53", OK: true, Group: "net"})
	run := &fakeRunner{on: func(string) (Result, bool) { return Result{Stdout: passing}, true }}
	o := BlockTestOptions{Binding: "b", DriverName: "tart", DriverSHA256: sumA, Driver: "d", Suite: "potluck-conformance", Images: []string{pinB}, HostAddrs: []string{"192.0.2.10"}}
	withForward(t, "192.168.1.1:53")
	old := publicTargets
	publicTargets = func() ([]string, error) { return nil, errors.New("no source answered") }
	t.Cleanup(func() { publicTargets = old })
	const unchecked, unkept = "public address is not checked: ", "Potluck does not keep a box of the incus layer with a network from the router in front of this machine at this machine's public address"
	for _, vm := range []string{"tart", "incus"} {
		o.Config = map[string]string{"vm": vm}
		r := BlockTest(context.Background(), run, o)
		notes := strings.Join(r.Notes, "\n")
		// A layer that blocks the address says it went unchecked; one that
		// does not says a box is not kept from it, found or not.
		if !r.Passed || strings.Contains(notes, unchecked+"no source answered") != (vm == "tart") || strings.Contains(notes, unkept+": ") != (vm == "incus") {
			t.Errorf("%s with the public address unknown: passed %v, notes %q", vm, r.Passed, r.Notes)
		}
		// Nothing is said of a box reaching an address nobody found.
		if strings.Contains(notes, "it opens at") {
			t.Errorf("%s with the public address unknown: a note says where it opens: %q", vm, r.Notes)
		}
	}
	// The address is this machine's own: no router answers there, and
	// nothing is said on either kind of layer.
	publicTargets = func() ([]string, error) { return nil, nil }
	for _, vm := range []string{"tart", "incus"} {
		o.Config = map[string]string{"vm": vm}
		if r := BlockTest(context.Background(), run, o); !r.Passed || strings.Contains(strings.Join(r.Notes, "\n"), "public address") {
			t.Errorf("%s with the public address this machine's own: passed %v, notes %q", vm, r.Passed, r.Notes)
		}
	}
	// One address opens and another does not: the first is forbidden, and the
	// note says the second is not checked.
	publicTargets = func() ([]string, error) {
		return []string{"203.0.113.7:443"}, errors.New("nothing opens at 198.51.100.9 from this machine")
	}
	o.Config = map[string]string{"vm": "cloudhv"}
	if r := BlockTest(context.Background(), run, o); !r.Passed || !slices.Contains(r.Forbid, "203.0.113.7:443") ||
		!strings.Contains(strings.Join(r.Notes, "\n"), "public address is not checked: nothing opens at 198.51.100.9") {
		t.Errorf("one address open, one not: passed %v, forbid %v, notes %q", r.Passed, r.Forbid, r.Notes)
	}
	// On a layer that does not block it nothing is forbidden there, and the
	// note names the layer and the address that opens.
	o.Config = map[string]string{"vm": "incus"}
	if r := BlockTest(context.Background(), run, o); !r.Passed || slices.Contains(r.Forbid, "203.0.113.7:443") ||
		!strings.Contains(strings.Join(r.Notes, "\n"), unkept+" (it opens at 203.0.113.7:443): ") || strings.Contains(strings.Join(r.Notes, "\n"), unchecked) {
		t.Errorf("one address open, one not, on incus: passed %v, forbid %v, notes %q", r.Passed, r.Forbid, r.Notes)
	}
	withForward(t)
	withPublic(t, "203.0.113.7:443")
	o.Config = map[string]string{"vm": "incus"}
	r := BlockTest(context.Background(), run, o)
	if r.Passed || !strings.Contains(r.Error, "forward path past this machine is not checked") || !strings.Contains(strings.Join(r.Notes, "\n"), "public address (it opens at 203.0.113.7:443)") {
		t.Errorf("only the public address opens, on a layer that does not block it: passed %v, %q, notes %q", r.Passed, r.Error, r.Notes)
	}
	// On a layer that blocks it too, the public address is no stand-in for
	// the forward path: a box kept from it alone may still reach the LAN.
	o.Config = map[string]string{"vm": "cloudhv"}
	if r := BlockTest(context.Background(), run, o); r.Passed || !strings.Contains(r.Error, "forward path past this machine is not checked") {
		t.Errorf("only the public address opens, on cloudhv: passed %v, %q", r.Passed, r.Error)
	}
	// With a target of the owner's the test runs, forbids both, and says the
	// forward path went unchecked.
	o.NetForbid = []string{"192.168.1.50:80"}
	if r := BlockTest(context.Background(), run, o); !r.Passed || !slices.Equal(r.Forbid, []string{"192.168.1.50:80", "203.0.113.7:443"}) ||
		!strings.Contains(strings.Join(r.Notes, "\n"), forwardUnchecked) {
		t.Errorf("the owner's target and the public address, on cloudhv: passed %v, forbid %v, notes %q, %s", r.Passed, r.Forbid, r.Notes, r.Error)
	}
}
