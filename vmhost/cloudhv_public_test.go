package vmhost

import (
	"errors"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The fence names the public addresses in a set of their own, and is a
// table nft can load with none.
func TestCloudHVFenceNamesThePublicAddresses(t *testing.T) {
	if f := cloudhvFence(nil); !strings.Contains(f, "set public {\n\t\ttype ipv4_addr\n\t}") || strings.Contains(f, "elements = {  }") {
		t.Fatalf("the fence with no public address:\n%s", f)
	}
	if f := cloudhvFence(addrs("203.0.113.7")); !strings.Contains(f, "set public {\n\t\ttype ipv4_addr\n\t\telements = { 203.0.113.7 }\n\t}") {
		t.Fatalf("the fence with one public address:\n%s", f)
	}
	f := cloudhvFence(addrs("198.51.100.7", "203.0.113.7"))
	if !strings.Contains(f, "set public {\n\t\ttype ipv4_addr\n\t\telements = { 198.51.100.7, 203.0.113.7 }\n\t}") {
		t.Fatalf("the fence:\n%s", f)
	}
	// The drop comes before anything is accepted: with the other drops.
	if i, j := strings.Index(f, "ip daddr @forbidden drop"), strings.Index(f, "ip daddr @public drop"); i < 0 || j < i || j > strings.Index(f, "chain to_guest") {
		t.Fatalf("the public drop is not among the guest rules:\n%s", f)
	}
}

// The fence is a table nft takes, with public addresses and with none: the
// kernel parses it (nft -c, in a network namespace of this user's own), where
// this machine allows that.
func TestCloudHVFenceIsWhatNftTakes(t *testing.T) {
	nft, ok := cloudhvTool("nft")
	if _, err := exec.LookPath("unshare"); err != nil || !ok {
		t.Skip("no unshare or no nft here: the fence's syntax is unchecked")
	}
	if err := exec.Command("unshare", "-rn", "true").Run(); err != nil {
		t.Skipf("no unprivileged network namespace here (%v): the fence's syntax is unchecked", err)
	}
	for name, public := range map[string][]netip.Addr{"no public address": nil, "one": addrs("203.0.113.7"), "two": addrs("198.51.100.7", "203.0.113.7")} {
		f := filepath.Join(t.TempDir(), "fence.nft")
		if err := os.WriteFile(f, []byte(cloudhvFence(public)), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("unshare", "-rn", nft, "-c", "-f", f).CombinedOutput(); err != nil {
			t.Errorf("nft rejects the fence with %s: %v: %s", name, err, out)
		}
	}
}

// The helper's up loads a fence that blocks what its call names, and keeps
// those addresses for the user it was run for (sudo's SUDO_UID), whatever
// user id the call's arguments carry: a caller chooses its arguments.
func TestCloudHVHelperFenceBlocksWhatItsCallNames(t *testing.T) {
	old := cloudhvPublicDir
	defer func() { cloudhvPublicDir = old }()
	cloudhvPublicDir = filepath.Join(t.TempDir(), "potluck-cloudhv")
	t.Setenv("SUDO_UID", "1234")
	args := cloudhvUpArgs(cloudhvVM{Tap: "pchd50002", HostIP: "10.213.0.1"}, addrs("198.51.100.9", "203.0.113.7"))
	args[2] = "4321" // the user the tap is for
	var fence string
	var order []string
	load := func(f string) error { fence = f; order = append(order, "fence"); return nil }
	tap := func() error { order = append(order, "tap"); return nil }
	if err := cloudhvHelperFence(args, load, tap); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fence, "elements = { 198.51.100.9, 203.0.113.7 }") {
		t.Fatalf("the fence an up loaded on a machine that kept nothing:\n%s", fence)
	}
	if !slices.Equal(order, []string{"fence", "tap"}) {
		t.Fatalf("an up did %v, want the fence and then the tap", order)
	}
	// A fence that does not load leaves no tap, and the up fails; so does a
	// tap that cannot be made.
	noTap := func() error { t.Error("a tap was made without the fence"); return nil }
	if err := cloudhvHelperFence(args, func(string) error { return errors.New("nft said no") }, noTap); err == nil || !strings.Contains(err.Error(), "nft said no") {
		t.Fatalf("an up whose fence did not load: %v", err)
	}
	if err := cloudhvHelperFence(args, load, func() error { return errors.New("no tap") }); err == nil {
		t.Fatal("an up whose tap could not be made: no error")
	}
	if b, err := os.ReadFile(filepath.Join(cloudhvPublicDir, "public.1234")); err != nil || string(b) != "198.51.100.9\n203.0.113.7\n" {
		t.Fatalf("the list of the user the helper was run for: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(cloudhvPublicDir, "public.4321")); err == nil {
		t.Fatal("the addresses were kept for the user the arguments name")
	}
	// A call that is no up, or names no public address, loads nothing.
	for _, bad := range [][]string{{"down", "pchd50002"}, args[:4], append(slices.Clone(args[:4]), "192.168.1.1")} {
		if err := cloudhvHelperFence(bad, func(string) error { t.Errorf("%v loaded a fence", bad); return nil }, noTap); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
}

// An up waits cloudhvPublicLockWait for the fence another helper is loading,
// and no longer: it then fails with no fence loaded and no tap made, inside
// what the rest of an up is given.
func TestCloudHVHelperFenceWaitsForAnotherHelpersLoad(t *testing.T) {
	old := cloudhvPublicDir
	defer func() { cloudhvPublicDir = old }()
	cloudhvPublicDir = filepath.Join(t.TempDir(), "potluck-cloudhv")
	t.Setenv("SUDO_UID", "1234")
	args := cloudhvUpArgs(cloudhvVM{Tap: "pchd50002", HostIP: "10.213.0.1"}, addrs("203.0.113.7"))
	if err := cloudhvHelperFence(args, func(string) error { return nil }, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(cloudhvPublicDir, "lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = cloudhvHelperFence(args,
		func(string) error { t.Error("a fence was loaded while another helper held the lock"); return nil },
		func() error { t.Error("a tap was made without the fence"); return nil })
	if d := time.Since(start); err == nil || d < cloudhvPublicLockWait || d >= cloudhvHelperUpEnd {
		t.Fatalf("an up while another helper held the lock ended after %s (%v): want an error after %s, before %s", d, err, cloudhvPublicLockWait, cloudhvHelperUpEnd)
	}
}

// The helper keeps what each user named, the last publicAddrKept, and the
// fence blocks every user's: one user naming addresses never drops what
// another named.
func TestCloudHVPublicKeep(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run", "potluck-cloudhv")
	keep := func(user string, named ...string) []netip.Addr {
		t.Helper()
		all, lock, err := cloudhvPublicKeep(dir, user, addrs(named...), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		lock.Close()
		return all
	}
	if got := keep("1000"); len(got) != 0 {
		t.Fatalf("nothing named, yet %v", got)
	}
	if got := keep("1000", "203.0.113.7"); !slices.Equal(got, addrs("203.0.113.7")) {
		t.Fatalf("got %v", got)
	}
	// Another user's boot, with none of its own to name, keeps the first's.
	if got := keep("1001"); !slices.Equal(got, addrs("203.0.113.7")) {
		t.Fatalf("a boot that named none dropped another's: %v", got)
	}
	// An address two users named is in the fence once.
	if got := keep("1002", "203.0.113.7"); !slices.Equal(got, addrs("203.0.113.7")) {
		t.Fatalf("an address two users named: %v", got)
	}
	if err := os.Remove(filepath.Join(dir, "public.1002")); err != nil {
		t.Fatal(err)
	}
	// Another user fills its own list many times over: the first user's stays.
	for i := 0; i < 3*publicAddrKept; i++ {
		keep("1001", netip.AddrFrom4([4]byte{198, 51, 100, byte(i + 1)}).String())
	}
	got := keep("1001")
	if len(got) != publicAddrKept+1 || !slices.Contains(got, netip.MustParseAddr("203.0.113.7")) {
		t.Fatalf("after another user named %d addresses: %v", 3*publicAddrKept, got)
	}
	if !slices.Contains(got, netip.AddrFrom4([4]byte{198, 51, 100, byte(3 * publicAddrKept)})) || slices.Contains(got, netip.MustParseAddr("198.51.100.1")) {
		t.Fatalf("a user's list is not its last %d: %v", publicAddrKept, got)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "public.1001")); err != nil || len(strings.Fields(string(b))) != publicAddrKept {
		t.Fatalf("public.1001 holds %q, %v: want %d addresses", b, err, publicAddrKept)
	}
	// Naming one again keeps it among the last.
	keep("1000", "203.0.113.8")
	keep("1000", "203.0.113.7")
	b, err := os.ReadFile(filepath.Join(dir, "public.1000"))
	if err != nil || string(b) != "203.0.113.8\n203.0.113.7\n" {
		t.Fatalf("public.1000 = %q, %v", b, err)
	}
	// Whatever else is in the directory is not read as a list, and a list's
	// lines that cannot be a public address are not blocked.
	for name, body := range map[string]string{"public.x": "203.0.113.99\n", "other": "203.0.113.98\n", "public.": "203.0.113.97\n",
		"public.2000": "10.0.0.1\n0.0.0.0/0\n203.0.113.96\nnonsense\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A list longer than a user's may be counts for its last addresses alone.
	var long []string
	for i := 0; i < 3*publicAddrKept; i++ {
		long = append(long, netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)}).String())
	}
	if err := os.WriteFile(filepath.Join(dir, "public.3000"), []byte(strings.Join(long, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = keep("1000")
	if slices.Contains(got, netip.MustParseAddr("192.0.2.1")) || !slices.Contains(got, netip.MustParseAddr(long[len(long)-1])) {
		t.Errorf("a list of %d addresses is not read as its last %d: %v", len(long), publicAddrKept, got)
	}
	for _, no := range []string{"203.0.113.99", "203.0.113.98", "203.0.113.97", "10.0.0.1"} {
		if slices.Contains(got, netip.MustParseAddr(no)) {
			t.Errorf("%s is blocked: %v", no, got)
		}
	}
	if !slices.Contains(got, netip.MustParseAddr("203.0.113.96")) || !slices.IsSortedFunc(got, func(x, y netip.Addr) int { return x.Compare(y) }) {
		t.Fatalf("got %v", got)
	}
}

// The directory is its owner's alone, one made with another mode too, so no
// other user of the machine can hold the lock in it.
func TestCloudHVPublicDirIsItsOwnersAlone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "potluck-cloudhv")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, lock, err := cloudhvPublicKeep(dir, "1000", addrs("203.0.113.7"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the directory: %v %v", fi, err)
	}
	if fi, err := os.Stat(lock.Name()); err != nil || fi.Mode().Perm() != 0o600 || filepath.Dir(lock.Name()) != dir {
		t.Fatalf("the lock file %s: %v %v", lock.Name(), fi, err)
	}
	// What stands where the directory should, and is no directory, is not
	// written through.
	other := t.TempDir()
	link := filepath.Join(t.TempDir(), "potluck-cloudhv")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if _, lock, err := cloudhvPublicKeep(link, "1000", addrs("203.0.113.8"), time.Second); err == nil {
		lock.Close()
		t.Fatal("a symlink was taken for the helper's directory")
	}
	if left, err := os.ReadDir(other); err != nil || len(left) != 0 {
		t.Fatalf("written through the symlink: %v %v", left, err)
	}
	// Neither is a directory of another user's.
	user := cloudhvHelperUser
	defer func() { cloudhvHelperUser = user }()
	cloudhvHelperUser = func() int { return os.Geteuid() + 1 }
	if _, lock, err := cloudhvPublicKeep(other, "1000", addrs("203.0.113.8"), time.Second); err == nil {
		lock.Close()
		t.Fatal("another user's directory was taken for the helper's")
	}
	if left, err := os.ReadDir(other); err != nil || len(left) != 0 {
		t.Fatalf("written into another user's directory: %v %v", left, err)
	}
}

// An up's waits end inside what a stop waits for a helper, with room for the
// helper's commands: a tap is not made after the stop that removes it.
func TestCloudHVUpEndsInsideWhatAStopWaits(t *testing.T) {
	if cloudhvPublicLockWait+cloudhvUdevWait > cloudhvHelperUpEnd {
		t.Fatalf("the lock's wait (%s) and udev's (%s) do not fit before the up's waits end (%s)", cloudhvPublicLockWait, cloudhvUdevWait, cloudhvHelperUpEnd)
	}
	if cloudhvHelperUpEnd+2*time.Second > cloudhvNetWait {
		t.Fatalf("an up's waits end %s after it began, too near the %s a stop waits for it", cloudhvHelperUpEnd, cloudhvNetWait)
	}
}

// The fence is loaded under the lock: a second helper waits until the first
// has loaded its fence, then loads one that blocks what both named. A helper
// that cannot have the lock in time loads nothing.
func TestCloudHVFenceLoadsUnderTheLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "potluck-cloudhv")
	loading, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- cloudhvFenceLoad(dir, "1000", addrs("203.0.113.7"), time.Second, func(string) error {
			close(loading)
			<-release
			return nil
		})
	}()
	<-loading
	// While the first loads, one that waits a moment gives up, loading nothing.
	loaded, start := false, time.Now()
	err := cloudhvFenceLoad(dir, "1001", addrs("203.0.113.9"), 100*time.Millisecond, func(string) error { loaded = true; return nil })
	if err == nil || loaded || !strings.Contains(err.Error(), "could not be kept") || time.Since(start) > 2*time.Second {
		t.Fatalf("a load beside another's: loaded %v after %v, %v", loaded, time.Since(start), err)
	}
	// One that waits longer loads once the first is done.
	second := make(chan string, 1)
	go func() {
		var fence string
		if err := cloudhvFenceLoad(dir, "1001", addrs("203.0.113.8"), 10*time.Second, func(f string) error { fence = f; return nil }); err != nil {
			fence = err.Error()
		}
		second <- fence
	}()
	select {
	case f := <-second:
		t.Fatalf("a second load went ahead while the first was loading:\n%s", f)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	// What the helper that gave up named was never written, so it is not
	// blocked.
	if f := <-second; !strings.Contains(f, "elements = { 203.0.113.7, 203.0.113.8 }") {
		t.Fatalf("the second fence:\n%s", f)
	}
	// A load that fails says so and lets go of the lock.
	if err := cloudhvFenceLoad(dir, "1000", nil, time.Second, func(string) error { return errNoPublic }); err != errNoPublic {
		t.Fatalf("err = %v", err)
	}
	if err := cloudhvFenceLoad(dir, "1000", nil, time.Second, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

// A user's list is named for the user sudo ran the helper for.
func TestCloudHVPublicUser(t *testing.T) {
	t.Setenv("SUDO_UID", "1234")
	if got := cloudhvPublicUser(); got != "1234" {
		t.Fatalf("with SUDO_UID=1234: %s", got)
	}
	for _, bad := range []string{"", "-5", "../x", "12 34"} {
		t.Setenv("SUDO_UID", bad)
		if got := cloudhvPublicUser(); got != strconv.Itoa(os.Getuid()) {
			t.Fatalf("with SUDO_UID=%q: %s", bad, got)
		}
	}
}

// A boot hands the helper every public address a box is kept from, the ones
// seen before among them, and a VM is not started while none is known: the
// helper, and so the fence, is never reached. (A test that did reach the
// helper would be refused it: cloudhvHelper.)
func TestCloudHVBootNeedsThePublicAddress(t *testing.T) {
	c := cloudhvFixture(t, 0)
	if err := c.l.Clone("img", "vm1", 2, 512); err != nil {
		t.Fatal(err)
	}
	up := cloudhvNetUp
	defer func() { cloudhvNetUp = up }()
	var handed [][]netip.Addr
	cloudhvNetUp = func(_ cloudhvVM, _ *os.File, public []netip.Addr) error {
		handed = append(handed, public)
		return errors.New("the test starts no VM")
	}
	fakePublicAddrs(t, nil, "198.51.100.9", "203.0.113.7")
	if _, _, err := c.l.Boot("vm1", true, io.Discard); err == nil || len(handed) != 1 || !slices.Equal(handed[0], addrs("198.51.100.9", "203.0.113.7")) {
		t.Fatalf("a boot handed the helper %v, want the address seen before and the one said last: %v", handed, err)
	}
	for name, unknown := range map[string]func(){
		"no source answers":    func() { fakePublicAddrs(t, errNoPublic) },
		"an answer of nothing": func() { fakePublicAddrs(t, nil) },
	} {
		unknown()
		cmd, _, err := c.l.Boot("vm1", true, io.Discard)
		if err == nil || cmd != nil || !strings.Contains(err.Error(), "not started") || !strings.Contains(err.Error(), "public address is not known") {
			t.Errorf("%s: cmd %v, err %v", name, cmd, err)
		}
		if len(handed) != 1 {
			t.Fatalf("%s: the helper was reached: %v", name, handed)
		}
	}
	// The helper itself is refused to a test.
	if err := cloudhvNetUpReal(cloudhvVM{Tap: "pchd50002", HostIP: "10.213.0.1"}, nil, addrs("203.0.113.7")); err == nil || !strings.Contains(err.Error(), "a test ran the network helper") {
		t.Fatalf("the real helper call in a test: %v", err)
	}
}

// What the driver hands the helper is what the helper takes: the link, the
// driver's user and every public address, as many as are ever kept.
func TestCloudHVUpArgsCarryThePublicAddresses(t *testing.T) {
	var pub []netip.Addr
	for i := 0; i < publicAddrKept; i++ {
		pub = append(pub, netip.AddrFrom4([4]byte{203, 0, 113, byte(i + 1)}))
	}
	for _, want := range [][]netip.Addr{pub[:1], pub} {
		op, tap, uid, host, public, err := cloudhvNetArgs(cloudhvUpArgs(cloudhvVM{Tap: "pchd50002", HostIP: "10.213.0.1"}, want))
		if err != nil || op != "up" || tap != "pchd50002" || uid != os.Getuid() || host.String() != "10.213.0.1" || !slices.Equal(public, want) {
			t.Fatalf("%v: %s %s %d %v %v, %v", want, op, tap, uid, host, public, err)
		}
	}
}

// cloudhvNetUpReal is cloudhvNetUp as the program has it: TestMain replaces
// the variable (cloudhvTestStubs).
var cloudhvNetUpReal = cloudhvNetUp
