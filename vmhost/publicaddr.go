package vmhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A machine behind a router (a home, an office) is seen by the internet at
// the router's public address, and that address is the router itself: a
// packet a box sends there leaves through this machine like any other, and
// the router answers it as it answers the LAN, with its admin page, its
// resolver, its port-forwarding service. It is a global address, so no list
// of private ranges covers it, and it is no address of this machine, so the
// rule for this machine's own addresses does not either. Every layer that
// gives a box a network therefore blocks it by name (docs/network.md, "The
// public address").
//
// Nothing on the machine says what that address is, so it is asked for:
// publicAddrSources each answer the address a request came from. What they
// said is kept in a file, with the network it was said on, so a boot does not
// wait for them each time, a boot while they are out of reach uses what they
// said last on this network (and does not wait for them again for a while),
// and an address seen before stays blocked after the network moves to
// another.

// PublicAddrs is the IPv4 addresses the internet has seen this machine at.
type PublicAddrs struct {
	// Block is every address a box is kept from: Current, and the ones the
	// sources said before (the last publicAddrKept in all, oldest first).
	Block []netip.Addr
	// Current is what the sources said when they last answered on this
	// network: where the router in front of this machine is.
	Current []netip.Addr
}

// PublicAddresses asks. It fails when the address is not known: no source
// answers, and none has answered on the network this machine is on. A box
// with a network must not boot then. A machine with no route to the internet
// is on no network: nothing kept is an answer there. Tests replace it (the
// real one asks the internet).
var PublicAddresses = func(ctx context.Context) (PublicAddrs, error) {
	if testing.Testing() {
		return PublicAddrs{}, errors.New("a test asked the internet for this machine's public address: replace vmhost.PublicAddresses")
	}
	return publicAddressesOf(ctx, os.UserCacheDir, publicAddrSources, publicAddrRoute, time.Now())
}

// publicAddressesOf is PublicAddresses for a user whose cache directory
// cacheDir answers, asked of sources, on the network this machine's packets
// to route leave from.
func publicAddressesOf(ctx context.Context, cacheDir func() (string, error), sources []string, route string, now time.Time) (PublicAddrs, error) {
	dir, err := cacheDir()
	if err != nil {
		return PublicAddrs{}, fmt.Errorf("this machine's public address cannot be kept (no cache directory: %v), so a box could not be kept from the router in front of it", err)
	}
	return publicAddresses(ctx, publicAddrPath(dir), sources, publicAddrNetwork(route), now)
}

// publicAddrPath is the kept file under the cache directory dir.
func publicAddrPath(dir string) string { return filepath.Join(dir, "potluck", "public-addresses.json") }

// PublicAddrFile is the file the driver the daemon runs keeps this user's
// addresses in on Linux: the one the root unit of Potluck's oci network reads
// (hostprobe boxpublic.go). The daemon hands the driver HOME and not
// XDG_CACHE_HOME, so it is under HOME's .cache whatever this shell sets.
func PublicAddrFile() (string, error) {
	home := os.Getenv("HOME")
	if home == "" || !filepath.IsAbs(home) {
		return "", errors.New("HOME is not set to an absolute path")
	}
	return publicAddrPath(filepath.Join(home, ".cache")), nil
}

const (
	// publicAddrFresh is how long an answer is used without asking again.
	publicAddrFresh = 5 * time.Minute
	// publicAddrRetry is how long sources that did not answer are left
	// alone, while an answer from this network is kept.
	publicAddrRetry = time.Minute
	// publicAddrKept is how many addresses are remembered.
	publicAddrKept = 8
)

// publicAddrWait is how long the sources are given to answer. Tests shorten
// it.
var publicAddrWait = 4 * time.Second

// publicBlock is the addresses a box about to boot is kept from
// (PublicAddresses' Block). It fails when there is none: the layers that
// block them boot no box with a network then.
func publicBlock(ctx context.Context) ([]netip.Addr, error) {
	pub, err := PublicAddresses(ctx)
	if err != nil {
		return nil, err
	}
	if len(pub.Block) == 0 {
		return nil, errors.New("this machine's public address is not known, so a box could not be kept from the router in front of it")
	}
	return pub.Block, nil
}

// publicAddrSources are asked together, and every answer counts: two
// operators, so one that is down, blocked or wrong does not leave the
// address unknown. The first is an address, not a name, so it needs no
// resolver.
var publicAddrSources = []string{"https://1.1.1.1/cdn-cgi/trace", "https://checkip.amazonaws.com/"}

// publicAddrRoute is an address on the internet: the route to it is the
// route a box's packets take.
const publicAddrRoute = "1.1.1.1:53"

// publicAddrNetwork names the network this machine is on, as far as the
// machine can tell without asking anyone: the address its packets to route
// (publicAddrRoute) leave from, "" with no route there. A machine carried to
// another network has another, and what was said on the old network is not
// an answer on this one. Connecting a UDP socket sends nothing: it asks the
// kernel for the route.
func publicAddrNetwork(route string) string {
	c, err := net.Dial("udp4", route)
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

// publicAddrFile is what is kept: when a source last answered, when the
// sources were last asked and none did, the network both happened on, what
// the sources said then, and every address, oldest first.
type publicAddrFile struct {
	Asked   time.Time    `json:"asked"`
	Tried   time.Time    `json:"tried"`
	Network string       `json:"network"`
	Current []netip.Addr `json:"current"`
	Addrs   []netip.Addr `json:"addrs"`
}

// publicAddrList is as without what cannot be a public address, each once
// (the last of a repeat), the last publicAddrKept.
func publicAddrList(as []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, a := range as {
		if PublicAddressOK(a) {
			out = append(slices.DeleteFunc(out, func(k netip.Addr) bool { return k == a }), a)
		}
	}
	if n := len(out) - publicAddrKept; n > 0 {
		out = out[n:]
	}
	return out
}

// publicAddrRead is the kept file at path. One that is missing or is not
// JSON is empty, and of one whose values are of the wrong kind the values
// that are right are read. What the sources last said is among what is
// blocked, whatever the file says.
func publicAddrRead(path string) publicAddrFile {
	var kept publicAddrFile
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &kept)
	}
	kept.Current = publicAddrList(kept.Current)
	kept.Addrs = publicAddrList(append(kept.Addrs, kept.Current...))
	return kept
}

// publicAddrLock holds the lock of the kept file at path, a file beside it,
// until the function it answers is called. A boot that asked the sources
// holds it to read the file again and write it, never while the sources are
// asked. The read before the sources are asked takes no lock: the file is
// replaced whole, so a read sees one whole file or another. Where the lock
// file cannot be made or opened, nothing is held.
func publicAddrLock(path string) (unlock func()) {
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return func() {}
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != syscall.EINTR {
			break
		}
	}
	return func() { _ = f.Close() }
}

// publicAddresses is PublicAddresses over the file at path and the sources,
// on the network named network.
func publicAddresses(ctx context.Context, path string, sources []string, network string, now time.Time) (PublicAddrs, error) {
	// What was said on another network says nothing of the router here, and
	// neither does a file that does not say what the sources said. A machine
	// with no route to the internet is on no network: a route may come a
	// moment after a box boots, with a router at an address not kept, so
	// nothing kept stands in for an answer there.
	here := func(kept publicAddrFile) bool {
		return network != "" && kept.Network == network && len(kept.Current) > 0
	}
	// A time after now is a clock that was set back: it makes nothing fresh.
	within := func(t time.Time, d time.Duration) bool { return !t.After(now) && now.Sub(t) < d }
	kept := publicAddrRead(path)
	if here(kept) && (within(kept.Asked, publicAddrFresh) || within(kept.Tried, publicAddrRetry)) {
		return PublicAddrs{Block: kept.Addrs, Current: kept.Current}, nil
	}
	said, why := askPublicAddrs(ctx, sources)
	// Another boot may have asked in the meantime. The file is read again
	// under its lock, and what is written starts from that, so what the other
	// learned is neither written over nor left unused.
	defer publicAddrLock(path)()
	kept = publicAddrRead(path)
	switch {
	case len(said) > 0:
		kept.Asked, kept.Tried, kept.Network, kept.Current = now, time.Time{}, network, said
		kept.Addrs = publicAddrList(append(kept.Addrs, said...))
	case here(kept): // what the file says by then: another boot's answer, where one was just given
		kept.Tried = now
	default:
		return PublicAddrs{}, fmt.Errorf("this machine's public address is not known, so a box could not be kept from the router in front of it: %s", why)
	}
	// A file that cannot be written costs the next boot a question, and an
	// address seen before is forgotten: the answer in hand still stands.
	if b, err := json.Marshal(kept); err == nil && os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		if f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*"); err == nil {
			_, werr := f.Write(b)
			if cerr := f.Close(); werr != nil || cerr != nil || os.Rename(f.Name(), path) != nil {
				_ = os.Remove(f.Name())
			}
		}
	}
	return PublicAddrs{Block: kept.Addrs, Current: kept.Current}, nil
}

// publicAddrClient is what the sources are asked with. IPv4 only: a box has
// no IPv6, and the address wanted is the one its packets leave from. No
// proxy: a proxy's answer is the proxy's address. And a source answers
// itself: one that sends the question elsewhere has not answered.
func publicAddrClient() *http.Client {
	dial := &net.Dialer{}
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dial.DialContext(ctx, "tcp4", addr)
			},
		}}
}

// askPublicAddrs asks every source at once and answers what they said, each
// address once in the sources' order, and, for when none said anything, why.
func askPublicAddrs(ctx context.Context, sources []string) ([]netip.Addr, string) {
	ctx, cancel := context.WithTimeout(ctx, publicAddrWait)
	defer cancel()
	client := publicAddrClient()
	type answer struct {
		addr netip.Addr
		err  error
	}
	got := make([]chan answer, len(sources))
	for i, u := range sources {
		got[i] = make(chan answer, 1)
		go func(u string, out chan<- answer) {
			a, err := askPublicAddr(ctx, client, u)
			out <- answer{a, err}
		}(u, got[i])
	}
	var said []netip.Addr
	var why []string
	for i, c := range got {
		a := <-c
		switch {
		case a.err != nil:
			why = append(why, fmt.Sprintf("%s: %v", sources[i], a.err))
		case !slices.Contains(said, a.addr):
			said = append(said, a.addr)
		}
	}
	return said, strings.Join(why, "; ")
}

// askPublicAddr asks one source. Its answer is the address alone, or lines
// of key=value with one "ip=" line.
func askPublicAddr(ctx context.Context, client *http.Client, u string) (netip.Addr, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return netip.Addr{}, err
	}
	res, err := client.Do(req)
	if err != nil {
		return netip.Addr{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return netip.Addr{}, fmt.Errorf("answered %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 4<<10))
	if err != nil {
		return netip.Addr{}, err
	}
	text := strings.TrimSpace(string(b))
	for _, line := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "ip="); ok {
			text = v
			break
		}
	}
	a, err := netip.ParseAddr(text)
	if err != nil || !PublicAddressOK(a) {
		return netip.Addr{}, errors.New("answered no public IPv4 address")
	}
	return a, nil
}

// PublicAddressOK says whether a can be a machine's public address: IPv4,
// and outside every range no box reaches anyway (boxForbidden).
func PublicAddressOK(a netip.Addr) bool {
	if !a.Is4() {
		return false
	}
	for _, p := range boxForbidden {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// BlocksPublicAddress says whether a box of the vm layer on network keeps it
// from this machine's public addresses: the layers whose fence Potluck writes
// at each boot do (Tart's Softnet rules, cloudhv's nftables table), and so
// does the oci layer on Potluck's own filtered networks (potluck-box, zm-box),
// whose public unit keeps the addresses in an nftables set (oci_public.go).
// An oci network its owner names, and an Incus box's ACL, are their owner's:
// neither names the address. A layer not known here is held to it.
func BlocksPublicAddress(vm, network string) bool {
	switch vm {
	case "incus":
		return false
	case "oci":
		_, own := ociBoxNets[network]
		return own
	}
	return true
}

// BoxForbidden is docs/network.md's list of ranges no box may reach: private,
// shared (tailnets), loopback, link-local (cloud metadata), benchmark,
// multicast and reserved. Every layer's filter that Potluck writes names
// these.
func BoxForbidden() []netip.Prefix { return slices.Clone(boxForbidden) }

var boxForbidden = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "168.63.129.16/32", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// publicAddrStrings is as, as text.
func publicAddrStrings(as []netip.Addr) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.String()
	}
	return out
}
