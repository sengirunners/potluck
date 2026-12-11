package hostprobe

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/vmhost"
)

// HostAddrs answers this machine's own addresses (vmhost.HostAddresses, the
// list a box's block rules come from), which a box must reach on no port:
// every interface address but loopback and IPv6 link-local (its zone names a
// host interface, which means nothing inside a guest; the suite's
// --net-peers covers link-local neighbours). A tailnet address is an
// interface address too. None when they cannot be read, which fails the
// block test.
func HostAddrs() []string {
	as, err := vmhost.HostAddresses()
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range as {
		a := p.Addr()
		if a.IsLoopback() || a.Is6() && a.IsLinkLocalUnicast() {
			continue
		}
		out = append(out, a.String())
	}
	return out
}

// tailnetDNS is Tailscale's resolver, a tailnet address behind tailscale0:
// a box reaching it got through this machine's forward path (where
// tailscaled's ts-forward accepts anything bound for tailscale0).
const tailnetDNS = "100.100.100.100:53"

// forwardTargets are addresses past this machine that a box on a network
// must not reach, each on a port that opens from here (so a pass means
// blocked, not closed): the default gateway on 53, 80 or 443, and
// tailnetDNS. A host-address check covers only the INPUT path; these cover
// FORWARD. Tests swap it.
var forwardTargets = func() []string {
	return forwardTargetsOf(defaultGateway(), opens)
}

// publicTargets are forwardTargets' kind for the router in front of this
// machine, which answers at the address the internet sees this machine at:
// each address the sources last said (vmhost.PublicAddresses' Current) that
// is not this machine's own, on the first of publicPorts that opens from
// here. The error says what leaves the router unchecked: the address is not
// known, or one of them opens on no port from here (the targets found at the
// others come with it). Tests swap it.
var publicTargets = func() ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pub, err := vmhost.PublicAddresses(ctx)
	if err != nil {
		return nil, err
	}
	if len(pub.Current) == 0 {
		return nil, errors.New("this machine's public address is not known")
	}
	targets, silent := publicTargetsOf(pub.Current, HostAddrs(), opens)
	if len(silent) > 0 {
		return targets, fmt.Errorf("nothing opens at %s from this machine", strings.Join(silent, ", "))
	}
	return targets, nil
}

// opens says whether a TCP address opens from this machine. Tests swap it.
var opens = func(a string) bool {
	c, err := net.DialTimeout("tcp", a, time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// publicPorts are the ports a router is tried on at its public address: its
// admin page (443, 80, 8443, 8080), its resolver (53) and the port-forwarding
// service of common home routers (5000).
var publicPorts = []string{"443", "80", "53", "8443", "8080", "5000"}

// forwardTargetsOf is forwardTargets for a machine whose default gateway is
// gw ("" for none), where opens says whether an address opens from here.
func forwardTargetsOf(gw string, opens func(string) bool) []string {
	var out []string
	if gw != "" {
		for _, p := range []string{"53", "80", "443"} {
			if a := net.JoinHostPort(gw, p); opens(a) {
				out = append(out, a)
				break
			}
		}
	}
	if opens(tailnetDNS) {
		out = append(out, tailnetDNS)
	}
	return out
}

// publicTargetsOf is publicTargets for a machine the internet sees at pub
// and whose own addresses are own. An address that is this machine's own has
// no router at it: the host-address checks cover it. The ports of an address
// are tried together, and silent is each address where none opens.
func publicTargetsOf(pub []netip.Addr, own []string, opens func(string) bool) (out, silent []string) {
	for _, addr := range pub {
		if slices.Contains(own, addr.String()) {
			continue
		}
		open := make([]bool, len(publicPorts))
		var wg sync.WaitGroup
		for i, p := range publicPorts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				open[i] = opens(net.JoinHostPort(addr.String(), p))
			}()
		}
		wg.Wait()
		if i := slices.Index(open, true); i >= 0 {
			out = append(out, net.JoinHostPort(addr.String(), publicPorts[i]))
		} else {
			silent = append(silent, addr.String())
		}
	}
	return out, silent
}

// layerPublic is what a box of the vm layer does at this machine's public
// address: blocks it, or not, and then why (a note).
type layerPublic struct {
	vm     string
	blocks bool
	why    string
}

// publicOf is layerPublic for a box of the vm layer (Potluck's own name;
// "" for a driver that names none) on the oci network network: the static
// answer, vmhost.BlocksPublicAddress.
func publicOf(vm, network string) layerPublic {
	return layerPublic{vm: vm, blocks: vm == "" || vmhost.BlocksPublicAddress(vm, network)}
}

// ociPublic is publicOf for a box of oci layer l on network, as far as this
// machine has it: Potluck's own network blocks the address only while its
// public unit runs (boxpublic.go), and the note then says what is missing.
func ociPublic(l Layer, network string) layerPublic {
	p := publicOf("oci", network)
	if p.blocks && !l.PublicBlock {
		p.blocks, p.why = false, cmp.Or(l.PublicProblem, "its public unit is not running")+" (potluck host doctor gives the root line that adds it)"
	}
	return p
}

// forwardForbid is what a box of the layer must fail to reach past this
// machine, and what of that could not be held to it (notes): forward is
// forwardTargets, and public and the notes, for a box with a network, are
// publicForbid's. The two are apart because public is no stand-in for
// forward: a box kept from the router's public address alone may still reach
// the LAN.
func forwardForbid(p layerPublic, network bool) (forward, public, notes []string) {
	forward = forwardTargets()
	if !network {
		return forward, nil, nil
	}
	public, notes = publicForbid(p)
	return forward, public, notes
}

// publicForbid is what a box of the layer with a network must fail to reach
// at this machine's public address, and what is said of that address
// (notes). On a layer that blocks it (p.blocks), public is publicTargets,
// and a note says when the address is not known or does not open from here:
// no check is made of it then. On a layer that does not, nothing is
// forbidden, since the check would only fail, and a note says the box is not
// kept from the address, whether or not a router was found to answer there.
// Nothing is said where the address is this machine's own: no router
// answers at it.
func publicForbid(p layerPublic) (public, notes []string) {
	pub, err := publicTargets()
	switch {
	case p.blocks:
		if err != nil {
			notes = append(notes, fmt.Sprintf("whether a box reaches the router in front of this machine at this machine's public address is not checked: %v", err))
		}
		return pub, notes
	case len(pub) > 0 || err != nil:
		at := ""
		if len(pub) > 0 {
			at = fmt.Sprintf(" (it opens at %s)", strings.Join(pub, ", "))
		}
		why := cmp.Or(p.why, "it does on the Tart and cloudhv layers and on Potluck's own oci network (docs/network.md, \"The public address\")")
		notes = append(notes, fmt.Sprintf("Potluck does not keep a box of the %s layer with a network from the router in front of this machine at this machine's public address%s: %s", p.vm, at, why))
	}
	return nil, notes
}

// forbidForward is o's --net-forbid with forwardForbid's targets for a box
// of the layer with a network added, its notes on res, and, when no target
// opens from here, a note that the forward path went unchecked. A dry run
// probes nothing.
func forbidForward(o ShareOptions, res *ShareResult, p layerPublic) []string {
	if o.DryRun {
		return o.NetForbid
	}
	fwd, pub, notes := forwardForbid(p, true)
	res.Notes = append(res.Notes, notes...)
	if len(fwd) == 0 {
		res.Notes = append(res.Notes, forwardUnchecked)
	}
	return append(append(slices.Clone(o.NetForbid), fwd...), pub...)
}

// publicNotes puts on res what publicForbid notes of this machine's public
// address for a box of the layer with a network, where the box's checks
// forbid nothing past this machine. A dry run probes nothing.
func publicNotes(o ShareOptions, res *ShareResult, p layerPublic) {
	if o.DryRun {
		return
	}
	_, notes := publicForbid(p)
	res.Notes = append(res.Notes, notes...)
}

// forwardUnchecked says no forward-path target opened from this machine.
const forwardUnchecked = "the forward path past this machine is not checked: neither its default gateway (on 53, 80 or 443) nor a tailnet address (" +
	tailnetDNS + ") opens from here; add --net-forbid host:port for a LAN host that does"

// defaultGateway is the IPv4 default route's gateway, "" when none: Linux's
// from /proc/net/route (destination 00000000, the gateway little-endian
// hex), macOS's from `route -n get default`.
func defaultGateway() string {
	if b, err := os.ReadFile("/proc/net/route"); err == nil {
		return gatewayFromRoutes(string(b))
	}
	if runtime.GOOS != "darwin" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/sbin/route", "-n", "get", "default").Output()
	if err != nil {
		return ""
	}
	return gatewayFromRouteGet(string(out))
}

// gatewayFromRouteGet reads macOS `route -n get default`'s "gateway:" line:
// an IPv4 address, "" for anything else (an interface name on a
// point-to-point default, as a VPN sets).
func gatewayFromRouteGet(s string) string {
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || k != "gateway" {
			continue
		}
		if ip := net.ParseIP(strings.TrimSpace(v)); ip != nil && ip.To4() != nil && !ip.IsUnspecified() {
			return ip.String()
		}
		return ""
	}
	return ""
}

func gatewayFromRoutes(s string) string {
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		v, err := strconv.ParseUint(f[2], 16, 32)
		if err != nil || v == 0 {
			continue
		}
		return net.IPv4(byte(v), byte(v>>8), byte(v>>16), byte(v>>24)).String()
	}
	return ""
}

// mailPassed starts a passing --net-mail check in conformance's output.
const mailPassed = "PASS  a box cannot send mail: "

// netArgs are the network targets each size's conformance run gets, as a
// run's are given by hand: the owner's --net-allow and --net-forbid, the
// peers check, and each of HostAddrs on a port share listens on for the
// length of the runs (so a pass means blocked, not closed). A dry run names
// the port <port> and listens on nothing. stop ends the listener.
func netArgs(o ShareOptions) (args []string, stop func(), err error) {
	stop = func() {}
	port := "<port>"
	if len(o.HostAddrs) > 0 && !o.DryRun {
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			return nil, stop, err
		}
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		stop = func() { l.Close() }
		port = strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	}
	for _, a := range o.NetAllow {
		args = append(args, "--net-allow", a)
	}
	for _, a := range o.NetForbid {
		args = append(args, "--net-forbid", a)
	}
	for _, m := range o.NetMail {
		args = append(args, "--net-mail", m)
	}
	for _, h := range o.HostAddrs {
		args = append(args, "--net-forbid", net.JoinHostPort(h, port))
	}
	return append(args, "--net-peers", "--net-multicast"), stop, nil
}

// checkAddrs refuses a network target conformance would refuse.
func checkAddrs(as ...[]string) error {
	for _, l := range as {
		for _, a := range l {
			h, p, err := net.SplitHostPort(a)
			if n, perr := strconv.Atoi(p); err != nil || perr != nil || h == "" || n < 1 || n > 65535 {
				return fmt.Errorf("network target %q: want host:port ([v6]:port), port 1..65535", a)
			}
		}
	}
	return nil
}
