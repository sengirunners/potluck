package vmhost

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The cloud-hypervisor layer's network (docs/cloudhv.md, "Network"). Each VM
// has one tap device on the host, a point-to-point /30 with the host at one
// end and the guest at the other. Nothing bridges two VMs. The host routes
// and masquerades what the fence lets through, and the fence is one nftables
// table, potluck_cloudhv, hooked before routing, where no other program's
// accept rule comes first. From a VM's tap it drops:
//
//   - every IPv6 packet;
//   - a source address that is not the VM's own, the guest's end of its
//     link: no spoofing, and no second address beside its own;
//   - any address of this machine, and broadcast;
//   - the private, shared, loopback, link-local (cloud metadata), benchmark
//     and multicast ranges (the list in docs/network.md), which covers the
//     LAN, tailnets and every other VM's link;
//   - the addresses the internet sees this machine at (publicaddr.go), where
//     the router in front of it answers;
//   - outbound mail (tcp 25, 465, 587, 2525).
//
// Nothing is forwarded to a VM but replies to what it started, and the
// kernel's record of what a link's last VM started is deleted before the
// link's next VM boots, so one VM's replies never reach another.
//
// Making a tap and loading a table need root, and the driver does not run as
// root. So those two steps are this file's helper: the driver re-executed as
// `potluck-driver-tart --cloudhv-net up|down ...` through `sudo -n`, which
// the host's owner allows for exactly that command (docs/cloudhv.md). It
// takes a tap name of the layer's own form, a user id, an address inside
// 10/8 and the public addresses its caller knows, keeps those addresses in
// files of its own (cloudhvPublicDir), and does nothing else.
// Boot refuses a VM whose helper call failed: without the fence the VM must
// not start.

var cloudhvTapName = regexp.MustCompile(`^pch[0-9a-f]{6}$`)

// cloudhvTapOf names the tap of the link whose guest address is guest: the
// address's low 24 bits, so the name and the address cannot be mixed.
func cloudhvTapOf(guest uint32) string { return fmt.Sprintf("pch%06x", guest&0xffffff) }

// cloudhvTapMAC is the hardware address of the host's end of a link, made
// from the tap's name: the helper gives it to the tap, and the hypervisor is
// told it (host_mac). A hypervisor told none takes the address the tap has
// when the VM starts, and sets it again at every restore if the tap's has
// changed, which it is not allowed to do. On a host with udev a new tap's
// address is rewritten a moment after the tap is made, so a VM started in
// that moment could never be woken. It is locally administered, and never
// the guest's (52:54:00).
func cloudhvTapMAC(tap string) string {
	if !cloudhvTapName.MatchString(tap) {
		return ""
	}
	return "02:70:63:" + tap[3:5] + ":" + tap[5:7] + ":" + tap[7:9]
}

// cloudhvTapAddr reads the tap's hardware address. Tests replace it.
var cloudhvTapAddr = func(tap string) (string, error) {
	b, err := os.ReadFile("/sys/class/net/" + tap + "/address")
	return strings.TrimSpace(string(b)), err
}

// cloudhvTapOwn says why the tap does not have its own address, or nil.
func cloudhvTapOwn(tap string) error {
	want := cloudhvTapMAC(tap)
	got, err := cloudhvTapAddr(tap)
	switch {
	case want == "":
		return fmt.Errorf("%q is no tap of this layer", tap)
	case err != nil:
		return fmt.Errorf("the hardware address of the tap %s cannot be read: %v", tap, err)
	case got != want:
		return fmt.Errorf("the tap %s has the hardware address %s, not its own %s: something on this host changed it, and the hypervisor may not set it back", tap, got, want)
	}
	return nil
}

// cloudhvTapLetGo is how long a down waits for a tap to be let go of.
const cloudhvTapLetGo = 10 * time.Second

// cloudhvTapBusy says whether a process holds the tap open: a tap has a
// carrier only while one does.
func cloudhvTapBusy(tap string) bool {
	b, err := os.ReadFile("/sys/class/net/" + tap + "/carrier")
	return err == nil && strings.TrimSpace(string(b)) == "1"
}

// cloudhvNetUp makes the VM's tap and loads the fence, which names public,
// this machine's public addresses (publicBlock); cloudhvNetDown removes the
// tap. Tests replace them. held is the VM's network lock (cloudhvNetLock):
// the helper is given it and holds it until it ends.
var (
	cloudhvNetUp = func(v cloudhvVM, held *os.File, public []netip.Addr) error {
		return cloudhvHelper(held, cloudhvUpArgs(v, public)...)
	}
	cloudhvNetDown = func(v cloudhvVM) {
		if cloudhvTapExists(v.Tap) {
			_ = cloudhvHelper(nil, "down", v.Tap)
		}
	}
)

// cloudhvUpArgs is the helper's arguments for v's link on a machine the
// internet sees at pub.
func cloudhvUpArgs(v cloudhvVM, pub []netip.Addr) []string {
	return append([]string{"up", v.Tap, strconv.Itoa(os.Getuid()), v.HostIP}, publicAddrStrings(pub)...)
}

// cloudhvNetLock takes the VM's network lock, waiting up to wait for it. The
// helper that makes the tap runs as root, so the driver cannot end it: a
// cancelled boot's helper can still be making the tap after the boot's own
// process is gone. The lock says when it is done. It is a lock on an open
// file, which the helper inherits as its standard input, so it is held until
// the last process of the helper has ended, whoever else died first. Whoever
// removes the tap takes the lock first, and so never looks for a tap that is
// about to appear. locked false: the wait ran out, or the file could not be
// opened (f is then nil).
func cloudhvNetLock(dir string, wait time.Duration) (f *os.File, locked bool) {
	f, err := os.OpenFile(filepath.Join(dir, "net.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	for end := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return f, true
		}
		if !time.Now().Before(end) {
			return f, false
		}
	}
}

// cloudhvNetWait is how long a boot or a stop waits for a helper still at
// work. Tests shorten it.
var cloudhvNetWait = 15 * time.Second

// cloudhvHelperCmd is the helper's command: the driver itself when it is
// already root, through sudo when not, with the network lock as its standard
// input.
func cloudhvHelperCmd(self string, root bool, held *os.File, args ...string) *exec.Cmd {
	a := append([]string{flagCloudHVNet}, args...)
	cmd := exec.Command(self, a...)
	if !root {
		cmd = exec.Command("sudo", append([]string{"-n", self}, a...)...)
	}
	if held != nil {
		cmd.Stdin = held
	}
	return cmd
}

func cloudhvHelper(held *os.File, args ...string) error {
	if testing.Testing() {
		return errors.New("a test ran the network helper as root: replace cloudhvNetUp and cloudhvNetDown")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	out, err := cloudhvHelperCmd(self, os.Geteuid() == 0, held, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "a password is required") || strings.Contains(msg, "not allowed") {
			msg = "sudo refused. Allow this one command for this user (a line in /etc/sudoers.d, see docs/cloudhv.md): " +
				self + " " + flagCloudHVNet + " *"
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// cloudhvForbidden is docs/network.md's list (boxForbidden): what no guest
// may reach.
var cloudhvForbidden = func() []string {
	out := make([]string, len(boxForbidden))
	for i, p := range boxForbidden {
		out[i] = strings.TrimSuffix(p.String(), "/32")
	}
	return out
}()

// cloudhvFence is the nftables table, loaded whole in one transaction each
// time a VM boots, so a fence someone flushed is back before the next guest
// runs. It names no binding's range: every tap of the layer's is held to the
// same rules. A packet's source must be an address routed to the tap it
// came in on, which is that VM's own link and nothing else, and the guest's
// end of a link: every link is a /30 whose second address is the guest's
// (cloudhvNetArgs), so the two rules together leave one address. Root in a
// guest can give its link any address; the link's network and broadcast
// addresses are routed to the tap too, and replies to them would be the
// host's to receive, or the link's next VM's.
//
// public is the addresses the internet sees this machine at, which the
// router in front of it answers at (publicaddr.go): the ones the helper
// keeps for its callers (cloudhvPublicKeep).
func cloudhvFence(public []netip.Addr) string {
	elements := ""
	if len(public) > 0 {
		elements = "\n\t\telements = { " + strings.Join(publicAddrStrings(public), ", ") + " }"
	}
	return `table inet potluck_cloudhv
delete table inet potluck_cloudhv
table inet potluck_cloudhv {
	set forbidden {
		type ipv4_addr; flags interval
		elements = { ` + strings.Join(cloudhvForbidden, ", ") + ` }
	}
	set public {
		type ipv4_addr` + elements + `
	}
	chain from_guest {
		type filter hook prerouting priority raw; policy accept;
		iifname "pch*" jump guest_rules
	}
	chain guest_rules {
		meta nfproto ipv6 drop
		fib saddr . iif oif missing drop
		ip saddr & 0.0.0.3 != 0.0.0.2 drop
		fib daddr type { local, broadcast } drop
		ip daddr @forbidden drop
		ip daddr @public drop
		tcp dport { 25, 465, 587, 2525 } drop
	}
	chain to_guest {
		type filter hook forward priority filter; policy accept;
		oifname "pch*" ct state established,related accept
		oifname "pch*" drop
	}
	chain guest_nat {
		type nat hook postrouting priority srcnat; policy accept;
		iifname "pch*" oifname != "pch*" masquerade
	}
}
`
}

// cloudhvNetArgs reads the helper's arguments: up <tap> <uid> <host address>
// <public address>..., or down <tap>. The tap is one of the layer's own
// names, the host's address the first of a /30 inside 10.0.0.0/8, and a
// public address (one at least, publicAddrKept at most) one that can be a
// machine's (PublicAddressOK), so the helper can be allowed in sudoers for
// any arguments. An up that names no public address is refused: its caller
// does not know where the router is.
func cloudhvNetArgs(args []string) (op, tap string, uid int, host net.IP, public []netip.Addr, err error) {
	usage := fmt.Errorf("usage: %s up <tap> <uid> <host address> <public address>... | down <tap>", flagCloudHVNet)
	if len(args) < 2 || !cloudhvTapName.MatchString(args[1]) {
		return "", "", 0, nil, nil, usage
	}
	switch {
	case args[0] == "down" && len(args) == 2:
		return "down", args[1], 0, nil, nil, nil
	case args[0] == "up" && len(args) >= 5 && len(args) <= 4+publicAddrKept:
	default:
		return "", "", 0, nil, nil, usage
	}
	uid, err = strconv.Atoi(args[2])
	if err != nil || uid < 0 {
		return "", "", 0, nil, nil, errors.New("bad user id")
	}
	host = net.ParseIP(args[3]).To4()
	if host == nil || host[0] != 10 || host[3]&3 != 1 {
		return "", "", 0, nil, nil, errors.New("bad address: the host's end must be the first address of a /30 inside 10.0.0.0/8")
	}
	if args[1] != cloudhvTapOf(binary.BigEndian.Uint32(host)+1) {
		return "", "", 0, nil, nil, errors.New("bad tap: a link's tap is named for its guest address")
	}
	for _, s := range args[4:] {
		a, perr := netip.ParseAddr(s)
		if perr != nil || !PublicAddressOK(a) {
			return "", "", 0, nil, nil, fmt.Errorf("bad public address %q: want an IPv4 address outside the private and reserved ranges", s)
		}
		public = append(public, a)
	}
	return "up", args[1], uid, host, public, nil
}

// cloudhvPublicDir is where the helper keeps the public addresses its
// callers named, one file a user ("public.<uid>": the last publicAddrKept
// that user named, oldest first, a line each). It is root's alone (0700),
// under /run, so it starts empty when the machine does, as the VMs do, and
// only a user who may run the helper can hold its lock. Tests replace it.
var cloudhvPublicDir = "/run/potluck-cloudhv"

// cloudhvPublicLockWait is how long a helper waits for another to load its
// fence. With the rest of an up (cloudhvHelperUpEnd) it stays under what a
// stop waits for a helper (cloudhvNetWait).
const cloudhvPublicLockWait = 5 * time.Second

// cloudhvHelperUpEnd is how long after an up began its wait for udev is cut
// off: the up's two waits, for the fence's lock and for udev, end by then
// together, and udev's own limit (cloudhvUdevWait) fits after the longest
// wait for the lock.
const cloudhvHelperUpEnd = 12 * time.Second

// cloudhvUdevWait is how long udev is given to settle a tap just made.
const cloudhvUdevWait = 5 * time.Second

// cloudhvHelperUser is the user the helper runs as (root), whose own the
// helper's directory must be. Tests replace it.
var cloudhvHelperUser = os.Geteuid

// cloudhvHelperFence is the fence and the tap of the up that args is, in
// that order: the public addresses args names are added to the list of the
// user the helper was run for, load is handed the fence that blocks every
// user's (cloudhvFenceLoad), and only then is tap called. A tap never exists
// without the fence: when the fence is not loaded, tap is not called.
func cloudhvHelperFence(args []string, load func(fence string) error, tap func() error) error {
	op, _, _, _, public, err := cloudhvNetArgs(args)
	if err != nil {
		return err
	}
	if op != "up" {
		return errors.New("only an up loads the fence")
	}
	if err := cloudhvFenceLoad(cloudhvPublicDir, cloudhvPublicUser(), public, cloudhvPublicLockWait, load); err != nil {
		return err
	}
	return tap()
}

// cloudhvPublicUser is whose list a call adds to: the user sudo ran the
// helper for, else the helper's own (root's, when the driver runs as root).
func cloudhvPublicUser() string {
	if u, err := strconv.Atoi(os.Getenv("SUDO_UID")); err == nil && u >= 0 {
		return strconv.Itoa(u)
	}
	return strconv.Itoa(os.Getuid())
}

// cloudhvFenceLoad adds named to user's kept public addresses in dir and
// hands load the fence that blocks every user's. It holds dir's lock from
// before it reads until load has ended, so of two helpers the one that loads
// last has read what the other wrote. Without the lock inside wait it fails
// and loads nothing.
func cloudhvFenceLoad(dir, user string, named []netip.Addr, wait time.Duration, load func(fence string) error) error {
	all, lock, err := cloudhvPublicKeep(dir, user, named, wait)
	if err != nil {
		return fmt.Errorf("the public addresses the fence blocks could not be kept: %v", err)
	}
	defer lock.Close()
	return load(cloudhvFence(all))
}

// cloudhvPublicKeep adds named to user's list in dir and answers every
// user's addresses, sorted, each once: what the fence blocks. A user's list
// is that user's alone, so one user naming addresses never drops what
// another named, and each list holds publicAddrKept. The lock it answers is
// held on a file in dir, waited for up to wait; the caller keeps it until
// the fence is loaded.
func cloudhvPublicKeep(dir, user string, named []netip.Addr, wait time.Duration) (all []netip.Addr, lock *os.File, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	// The directory is the helper's own: a real one, and its user's. What is
	// anything else is not written into.
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, nil, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !fi.IsDir() || !ok || int(st.Uid) != cloudhvHelperUser() {
		return nil, nil, fmt.Errorf("%s is not a directory of the helper's own user", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil { // one made with another mode
		return nil, nil, err
	}
	lock, err = os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) ([]netip.Addr, *os.File, error) {
		lock.Close()
		return nil, nil, err
	}
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			return fail(err)
		}
		if time.Since(start) > wait {
			return fail(fmt.Errorf("%s was not free for %s: other helpers held it", lock.Name(), wait))
		}
	}
	read := func(name string) []netip.Addr {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		if len(b) > 4<<10 {
			b = b[:4<<10]
		}
		var out []netip.Addr
		for _, line := range strings.Fields(string(b)) {
			if a, err := netip.ParseAddr(line); err == nil {
				out = append(out, a)
			}
		}
		return publicAddrList(out)
	}
	if len(named) > 0 {
		mine, file := publicAddrList(append(read("public."+user), named...)), filepath.Join(dir, "public."+user)
		if err := os.WriteFile(file+".new", []byte(strings.Join(publicAddrStrings(mine), "\n")+"\n"), 0o644); err != nil {
			return fail(err)
		}
		if err := os.Rename(file+".new", file); err != nil {
			return fail(err)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return fail(err)
	}
	for _, f := range files {
		if u, ok := strings.CutPrefix(f.Name(), "public."); ok && u != "" && strings.Trim(u, "0123456789") == "" {
			all = append(all, read(f.Name())...)
		}
	}
	slices.SortFunc(all, func(x, y netip.Addr) int { return x.Compare(y) })
	return slices.Compact(all), lock, nil
}

// cloudhvNetHelper is the --cloudhv-net process (root). It prints nothing on
// success and one plain line on failure.
func cloudhvNetHelper(args []string) int {
	began := time.Now()
	fail := func(f string, a ...any) int {
		fmt.Fprintf(os.Stderr, f+"\n", a...)
		return 1
	}
	op, tap, uid, host, _, err := cloudhvNetArgs(args)
	if err != nil {
		return fail("%v", err)
	}
	if os.Geteuid() != 0 {
		return fail("the network helper must run as root")
	}
	run := func(name string, a ...string) error {
		out, err := toolCmd(name, a...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %s: %v: %s", name, strings.Join(a, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// A tap a hypervisor holds open is a running VM's link. It is never
	// taken over or removed, whoever asks: two bindings given one range
	// would otherwise cut each other's VMs off.
	// A hypervisor that was just killed lets go of its tap a moment after
	// its process is seen gone, so a down waits for that.
	for end := time.Now().Add(cloudhvTapLetGo); op == "down" && cloudhvTapBusy(tap) && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	if cloudhvTapBusy(tap) {
		return fail("%s is the link of a running VM. Two bindings on one host need two ranges (ch_net)", tap)
	}
	if op == "down" {
		if cloudhvTapExists(tap) {
			if err := run("ip", "link", "del", tap); err != nil && cloudhvTapExists(tap) {
				return fail("%v", err)
			}
		}
		return 0
	}
	guest := make(net.IP, 4)
	copy(guest, host)
	guest[3]++
	// The link must be this layer's alone: an address this host already
	// routes somewhere (its LAN, a VPN) would be taken from there.
	routes, err := toolCmd("ip", "-4", "route", "show", "match", guest.String()).Output()
	if err != nil {
		return fail("ip route: %v", err)
	}
	if clash := cloudhvRouteClash(string(routes), tap); clash != "" {
		return fail("%s is already routed on this host (%s): give the binding another ch_net", guest, clash)
	}
	if _, ok := cloudhvTool("conntrack"); !ok {
		return fail("conntrack is not installed (the conntrack package): it clears what a link's last VM left before the next VM uses it")
	}
	// The fence first: a tap never exists without it. It blocks every
	// public address any caller has named, this one's among them.
	load := func(fence string) error {
		nft := toolCmd("nft", "-f", "-")
		nft.Stdin = strings.NewReader(fence)
		if out, err := nft.CombinedOutput(); err != nil {
			return fmt.Errorf("nft: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	err = cloudhvHelperFence(args, load, func() error {
		if cloudhvTapExists(tap) {
			return nil
		}
		if err := run("ip", "tuntap", "add", "dev", tap, "mode", "tap", "user", strconv.Itoa(uid)); err != nil {
			return err
		}
		// udev gives a new device an address of its choosing a moment after
		// the device is made, and leaves alone one a program has set. It is
		// given its turn first, so the address set below is not set under
		// it; the address is read back at the end either way.
		if _, ok := cloudhvTool("udevadm"); ok {
			settle := toolCmd("udevadm", "settle", "--timeout="+strconv.Itoa(int(cloudhvUdevWait/time.Second)))
			if settle.Start() == nil {
				kill := time.AfterFunc(time.Until(began.Add(cloudhvHelperUpEnd)), func() { _ = settle.Process.Kill() })
				_ = settle.Wait()
				kill.Stop()
			}
		}
		return nil
	})
	if err != nil {
		return fail("%v", err)
	}
	if err := run("ip", "link", "set", "dev", tap, "address", cloudhvTapMAC(tap)); err != nil {
		return fail("%v", err)
	}
	// A link's last VM may have left connections in the kernel's table,
	// which would pass their far end's packets on to this VM.
	for _, dir := range []string{"-s", "-d"} {
		out, err := toolCmd("conntrack", "-D", dir, guest.String()).CombinedOutput()
		if err != nil && !strings.Contains(string(out), "flow entries have been deleted") { // it exits 1 when there were none
			return fail("conntrack: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	_ = os.WriteFile("/proc/sys/net/ipv6/conf/"+tap+"/disable_ipv6", []byte("1\n"), 0o644)
	// Answer ARP on the tap for the tap's own address only: by default a
	// host answers for every address it has, and a guest could list them.
	if err := os.WriteFile("/proc/sys/net/ipv4/conf/"+tap+"/arp_ignore", []byte("1\n"), 0o644); err != nil {
		return fail("%v", err)
	}
	// And only to a sender whose address is routed to the tap, which is an
	// address of the link. A guest's root can send ARP from any address, and
	// the host keeps a neighbour for each sender it answers: without this one
	// guest could fill the neighbour table every guest's traffic needs.
	if err := os.WriteFile("/proc/sys/net/ipv4/conf/"+tap+"/arp_filter", []byte("1\n"), 0o644); err != nil {
		return fail("%v", err)
	}
	for _, a := range [][]string{
		{"addr", "replace", host.String() + "/30", "dev", tap},
		{"link", "set", "dev", tap, "up"},
	} {
		if err := run("ip", a...); err != nil {
			return fail("%v", err)
		}
	}
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0o644); err != nil {
		return fail("could not turn on forwarding: %v", err)
	}
	// Docker sets the forward chain's policy to drop; DOCKER-USER is where
	// it asks others to put their accepts. The fence above has already
	// dropped what a VM may not reach.
	if _, ok := cloudhvTool("iptables"); ok && toolCmd("iptables", "-w", "-n", "-L", "DOCKER-USER").Run() == nil {
		for _, r := range [][]string{
			{"DOCKER-USER", "-i", "pch+", "-j", "ACCEPT"},
			{"DOCKER-USER", "-o", "pch+", "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
		} {
			if toolCmd("iptables", append([]string{"-w", "-C"}, r...)...).Run() != nil {
				if err := run("iptables", append([]string{"-w", "-I"}, r...)...); err != nil {
					return fail("%v", err)
				}
			}
		}
	}
	if err := cloudhvTapOwn(tap); err != nil { // read last: after everything else here had its time
		return fail("%v", err)
	}
	return 0
}

// cloudhvRouteClash reads `ip route show match <address>`: the first route,
// other than the default one and the tap's own, that already covers the
// address. Empty: none.
func cloudhvRouteClash(routes, tap string) string {
	for _, line := range strings.Split(routes, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] == "default" {
			continue
		}
		own := false
		for i := 0; i+1 < len(f); i++ {
			own = own || (f[i] == "dev" && f[i+1] == tap)
		}
		if !own {
			return strings.Join(f, " ")
		}
	}
	return ""
}

// cloudhvTool finds a system tool where root's tools live. The helper runs
// as root for another user, so it never looks a tool up in PATH, and its
// tools get an environment of its own making.
func cloudhvTool(name string) (string, bool) {
	for _, d := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
		if st, err := os.Stat(d + "/" + name); err == nil && st.Mode().IsRegular() {
			return d + "/" + name, true
		}
	}
	return "", false
}

func toolCmd(name string, a ...string) *exec.Cmd {
	path, ok := cloudhvTool(name)
	if !ok {
		path = "/usr/sbin/" + name // not there: the command fails saying so
	}
	cmd := exec.Command(path, a...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	return cmd
}
