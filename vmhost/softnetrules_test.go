package vmhost

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fakeHostAddrs makes this machine's interface addresses as (CIDRs), or err.
func fakeHostAddrs(t *testing.T, err error, as ...string) {
	t.Helper()
	var out []net.Addr
	for _, a := range as {
		ip, n, perr := net.ParseCIDR(a)
		if perr != nil {
			t.Fatal(perr)
		}
		n.IP = ip
		out = append(out, n)
	}
	old := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) { return out, err }
	t.Cleanup(func() { interfaceAddrs = old })
}

// A box cannot boot isolated when this Mac's addresses cannot be read: its
// rules would leave them open. Tart never runs.
func TestTartBootRefusedWithoutHostAddresses(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "tart")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = run ] && touch "+strconv.Quote(ran)+"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeHostAddrs(t, errors.New("route socket closed"))
	if _, _, err := (tartCLI{bin: bin}).Boot("zmrt-x-r1", true, io.Discard); err == nil {
		t.Fatal("an isolated boot went ahead without this Mac's addresses")
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("tart ran: %v", err)
	}
	if _, err := SoftnetBlockRules(); err == nil {
		t.Fatal("SoftnetBlockRules made rules without this Mac's addresses")
	}
	// A box with no network of Softnet's needs none of them.
	if _, err := TartBootArguments(false); err != nil {
		t.Fatal(err)
	}
}

// IPv4-mapped and IPv6 addresses come back as they are; a /31 or /32 has no
// network or broadcast address of its own to block.
func TestSoftnetBlockRulesShapes(t *testing.T) {
	fakeHostAddrs(t, nil, "198.51.100.4/31", "198.51.100.9/32", "2001:db8::9/128", "10.1.2.3/30")
	as, err := HostAddresses()
	if err != nil {
		t.Fatal(err)
	}
	if len(as) != 4 || as[2].String() != "2001:db8::9/128" || !as[0].Addr().Is4() {
		t.Fatalf("HostAddresses = %v", as)
	}
	got := softnetBlockRulesFor(as, nil)
	want := "@host,224.0.0.0/4,10.1.2.0/32,10.1.2.3/32,198.51.100.4/32,198.51.100.9/32," + softnetMailBlock
	if got != want {
		t.Fatalf("rules\n got %s\nwant %s", got, want)
	}
}

// The addresses the internet sees this Mac at are blocked like its own: the
// router in front of it answers there. One that is the Mac's own is named
// once, and one no machine can have is not named.
func TestSoftnetBlocksThePublicAddress(t *testing.T) {
	fakeHostAddrs(t, nil, "192.168.1.20/24", "198.51.100.9/32")
	fakePublicAddrs(t, nil, "203.0.113.50", "198.51.100.9", "198.51.100.200")
	got, err := SoftnetBlockRules()
	if err != nil {
		t.Fatal(err)
	}
	want := "@host,224.0.0.0/4,192.168.1.0/32,192.168.1.20/32,192.168.1.255/32,198.51.100.9/32,198.51.100.200/32,203.0.113.50/32," + softnetMailBlock
	if got != want {
		t.Fatalf("rules\n got %s\nwant %s", got, want)
	}
	as, _ := HostAddresses()
	if got := softnetBlockRulesFor(as, addrs("10.9.9.9", "203.0.113.50")); strings.Contains(got, "10.9.9.9") || !strings.Contains(got, "203.0.113.50/32") {
		t.Fatalf("rules %s", got)
	}
	// An answer that names no address is no answer: there are no rules.
	fakePublicAddrs(t, nil)
	if got, err := SoftnetBlockRules(); err == nil {
		t.Fatalf("rules with no public address: %s", got)
	}
}

// A box cannot boot isolated while this Mac's public address is not known:
// its rules would leave the router open there. Tart never runs.
func TestTartBootRefusedWithoutThePublicAddress(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	bin := filepath.Join(dir, "tart")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = run ] && touch "+strconv.Quote(ran)+"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeHostAddrs(t, nil, "192.168.1.20/24")
	fakePublicAddrs(t, errNoPublic)
	if _, _, err := (tartCLI{bin: bin}).Boot("zmrt-x-r1", true, io.Discard); err == nil || !strings.Contains(err.Error(), errNoPublic.Error()) {
		t.Fatalf("an isolated boot without this Mac's public address: %v", err)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("tart ran: %v", err)
	}
	// A box with no network of Softnet's needs none.
	if _, err := TartBootArguments(false); err != nil {
		t.Fatal(err)
	}
}

// The preflight's rules are a boot's with a documentation address for this
// Mac's public ones: they are made with the public address unknown, and so
// are the arguments a Tart is checked against, which are an isolated boot's.
func TestSoftnetProbeRulesNeedNoPublicAddress(t *testing.T) {
	fakeHostAddrs(t, nil, "192.168.1.20/24")
	fakePublicAddrs(t, errNoPublic)
	probe, err := SoftnetProbeRules()
	if err != nil {
		t.Fatal(err)
	}
	fakePublicAddrs(t, nil, softnetProbePublic.String())
	boot, err := SoftnetBlockRules()
	if err != nil || probe != boot || !strings.Contains(probe, softnetProbePublic.String()+"/32") {
		t.Fatalf("probe rules %q, a boot's at the same public address %q, %v", probe, boot, err)
	}
	want, err := TartBootArguments(true)
	if err != nil {
		t.Fatal(err)
	}
	fakePublicAddrs(t, errNoPublic)
	got, err := TartProbeArguments()
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("probe arguments %q, an isolated boot's %q, %v", got, want, err)
	}
}
