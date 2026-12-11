package vmhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// publicSource is a source that answers body, counting its requests. An
// empty body is a source that is down.
func publicSource(t *testing.T, body *string, asked *atomic.Int32) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		if *body == "" {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, *body)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func addrs(ss ...string) []netip.Addr {
	out := make([]netip.Addr, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParseAddr(s)
	}
	return out
}

// What the sources say is this machine's public addresses: every source
// counts, in either answer form, an answer is used for a while without
// asking, an address said before stays blocked, and what was said last on
// this network stands in for sources that are out of reach.
func TestPublicAddresses(t *testing.T) {
	var asked atomic.Int32
	plain, trace := "198.51.100.7\n", "fl=1\nh=1.1.1.1\nip=198.51.100.8\nts=1\n"
	sources := []string{publicSource(t, &trace, &asked), publicSource(t, &plain, &asked)}
	path := filepath.Join(t.TempDir(), "kept", "public.json")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ask := func(at time.Time) PublicAddrs {
		t.Helper()
		got, err := publicAddresses(context.Background(), path, sources, "192.168.1.20", at)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := ask(now); !slices.Equal(got.Block, addrs("198.51.100.8", "198.51.100.7")) || !slices.Equal(got.Current, got.Block) || asked.Load() != 2 {
		t.Fatalf("first: %v after %d questions, want both sources' answers", got, asked.Load())
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the kept file: %v %v", fi, err)
	}
	if left, _ := filepath.Glob(path + ".*"); !slices.Equal(left, []string{path + ".lock"}) {
		t.Fatalf("files beside the kept one: %v, want its lock alone", left)
	}
	// Within publicAddrFresh nobody is asked.
	if got := ask(now.Add(publicAddrFresh - time.Second)); len(got.Block) != 2 || len(got.Current) != 2 || asked.Load() != 2 {
		t.Fatalf("a fresh answer was asked for again: %v, %d questions", got, asked.Load())
	}
	// The address changed: the one the sources say is the current one, and
	// the old ones stay blocked.
	plain, trace = "198.51.100.9", "ip=198.51.100.9\n"
	got := ask(now.Add(publicAddrFresh))
	if !slices.Equal(got.Block, addrs("198.51.100.8", "198.51.100.7", "198.51.100.9")) || !slices.Equal(got.Current, addrs("198.51.100.9")) || asked.Load() != 4 {
		t.Fatalf("after a change: %v, %d questions", got, asked.Load())
	}
	// One source down: the other's answer is enough.
	plain, trace = "", "ip=198.51.100.10"
	if got := ask(now.Add(time.Hour)); !slices.Equal(got.Block, addrs("198.51.100.8", "198.51.100.7", "198.51.100.9", "198.51.100.10")) {
		t.Fatalf("with one source down: %v", got)
	}
	// Both down: what was said before on this network stands, however old.
	trace = ""
	if got := ask(now.Add(1000 * time.Hour)); len(got.Block) != 4 || !slices.Equal(got.Current, addrs("198.51.100.10")) {
		t.Fatalf("with every source down: %v", got)
	}
	// Sources that did not answer are left alone for publicAddrRetry, then
	// asked again.
	down := asked.Load()
	if got := ask(now.Add(1000*time.Hour + publicAddrRetry - time.Second)); len(got.Block) != 4 || asked.Load() != down {
		t.Fatalf("sources that were just down were asked again: %v, %d questions more", got, asked.Load()-down)
	}
	if ask(now.Add(1000*time.Hour + publicAddrRetry)); asked.Load() == down {
		t.Fatal("sources that were down were never asked again")
	}
	// A clock set back does not make an answer fresh for ever.
	before := asked.Load()
	if ask(now.Add(-time.Hour)); asked.Load() == before {
		t.Fatal("an answer dated after now was used without asking")
	}
	// Only the last publicAddrKept are remembered, the newest among them.
	for i := 0; i < publicAddrKept+3; i++ {
		plain = fmt.Sprintf("198.51.100.%d", 100+i)
		ask(now.Add(time.Duration(2+i) * time.Hour))
	}
	got = ask(now.Add(100 * time.Hour))
	if len(got.Block) != publicAddrKept || got.Block[len(got.Block)-1] != netip.MustParseAddr(plain) || slices.Contains(got.Block, netip.MustParseAddr("198.51.100.8")) {
		t.Fatalf("kept %v, want the last %d", got, publicAddrKept)
	}
}

// What was said on one network is no answer on another: a machine carried
// to another network asks again at once, and while the sources are out of
// reach there its address is not known, whatever is kept. Once they answer,
// the old network's address stays blocked beside the new one.
func TestPublicAddressesAreOfOneNetwork(t *testing.T) {
	var asked atomic.Int32
	said := "198.51.100.7"
	sources := []string{publicSource(t, &said, &asked)}
	path := filepath.Join(t.TempDir(), "public.json")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err := publicAddresses(context.Background(), path, sources, "192.168.1.20", now); err != nil {
		t.Fatal(err)
	}
	// A minute later, on another network, with the sources out of reach.
	said = ""
	if got, err := publicAddresses(context.Background(), path, sources, "10.0.5.7", now.Add(time.Minute)); err == nil || len(got.Block) != 0 ||
		!strings.Contains(err.Error(), "public address is not known") {
		t.Fatalf("on another network with the sources down: %v, %v", got, err)
	}
	if asked.Load() != 2 {
		t.Fatalf("%d questions, want one on each network", asked.Load())
	}
	// The sources answer on the other network: its address is the current
	// one, and the first network's stays blocked.
	said = "198.51.100.99"
	got, err := publicAddresses(context.Background(), path, sources, "10.0.5.7", now.Add(2*time.Minute))
	if err != nil || !slices.Equal(got.Block, addrs("198.51.100.7", "198.51.100.99")) || !slices.Equal(got.Current, addrs("198.51.100.99")) {
		t.Fatalf("on the other network: %v, %v", got, err)
	}
	// Back on the first network inside publicAddrFresh of its answer: what is
	// kept is the other network's, so the sources are asked.
	before := asked.Load()
	said = "198.51.100.7"
	got, err = publicAddresses(context.Background(), path, sources, "192.168.1.20", now.Add(3*time.Minute))
	if err != nil || asked.Load() == before || !slices.Equal(got.Current, addrs("198.51.100.7")) || len(got.Block) != 2 {
		t.Fatalf("back on the first network: %v, %v, %d questions", got, err, asked.Load()-before)
	}
	// Sources that did not answer on one network are not left alone on
	// another: a minute's pause is for the network it was taken on.
	said = ""
	if _, err := publicAddresses(context.Background(), path, sources, "192.168.1.20", now.Add(9*time.Minute)); err != nil {
		t.Fatalf("on the first network with the sources down, an answer kept: %v", err)
	}
	before = asked.Load()
	if got, err := publicAddresses(context.Background(), path, sources, "10.0.5.7", now.Add(9*time.Minute+10*time.Second)); err == nil || asked.Load() == before {
		t.Fatalf("on the other network 10 s after the first's sources did not answer: %v, %d questions", got, asked.Load()-before)
	}
	now = now.Add(10 * time.Minute)
	// A machine with no route to the internet is on no network: nothing kept
	// is its answer, even fresh (a route may come a moment later, with a
	// router at an address not kept), and an answer given while it had none
	// is asked for again.
	said = ""
	if got, err := publicAddresses(context.Background(), path, sources, "", now.Add(3*time.Minute+time.Second)); err == nil || len(got.Block) != 0 ||
		!strings.Contains(err.Error(), "public address is not known") {
		t.Fatalf("with no route, the sources down: %v, %v", got, err)
	}
	said = "198.51.100.7"
	for i := 0; i < 2; i++ {
		before = asked.Load()
		if _, err := publicAddresses(context.Background(), path, sources, "", now.Add(4*time.Minute)); err != nil || asked.Load() == before {
			t.Fatalf("with no route, the sources answering: %v, %d questions", err, asked.Load()-before)
		}
	}
	said = ""
	if got, err := publicAddresses(context.Background(), path, sources, "", now.Add(4*time.Minute+time.Second)); err == nil {
		t.Fatalf("with no route, a second after an answer, the sources down: %v", got)
	}
}

// A boot whose sources did not answer does not write over what another boot
// learned while it asked: it reads the file again, under the file's lock,
// and is kept from what the other was told.
func TestPublicAddressesKeepWhatAnotherBootLearned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "public.json")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	// A boot's source here answers only after another whole boot has run, so
	// each is given long to answer in: no source in this test is silent.
	oldWait := publicAddrWait
	publicAddrWait = time.Minute
	defer func() { publicAddrWait = oldWait }()
	var asked atomic.Int32
	said := "198.51.100.7"
	answering := []string{publicSource(t, &said, &asked)}
	if _, err := publicAddresses(context.Background(), path, answering, "192.168.1.20", now); err != nil {
		t.Fatal(err)
	}
	// Ten minutes on the router has another address. One boot's source is
	// down, and while that boot waits for it another boot is told the
	// address.
	said = "203.0.113.9"
	later := now.Add(10 * time.Minute)
	other := func(w http.ResponseWriter, _ *http.Request) {
		if got, err := publicAddresses(context.Background(), path, answering, "192.168.1.20", later); err != nil || !slices.Equal(got.Current, addrs("203.0.113.9")) {
			t.Errorf("the other boot: %v, %v", got, err)
		}
		http.Error(w, "down", http.StatusBadGateway)
	}
	down := httptest.NewServer(http.HandlerFunc(other))
	defer down.Close()
	got, err := publicAddresses(context.Background(), path, []string{down.URL}, "192.168.1.20", later)
	if err != nil || !slices.Equal(got.Current, addrs("203.0.113.9")) || !slices.Equal(got.Block, addrs("198.51.100.7", "203.0.113.9")) {
		t.Fatalf("the boot whose source was down: %v, %v", got, err)
	}
	// A boot a moment later asks nobody and is kept from the same.
	before := asked.Load()
	got, err = publicAddresses(context.Background(), path, nil, "192.168.1.20", later.Add(20*time.Second))
	if err != nil || asked.Load() != before || !slices.Equal(got.Block, addrs("198.51.100.7", "203.0.113.9")) || !slices.Equal(got.Current, addrs("203.0.113.9")) {
		t.Fatalf("a boot 20 s later: %v, %v", got, err)
	}
	// Two boots told different addresses while each asked: both stay
	// blocked, whichever wrote last.
	said = "203.0.113.10"
	evenLater := later.Add(10 * time.Minute)
	both := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := publicAddresses(context.Background(), path, answering, "192.168.1.20", evenLater); err != nil {
			t.Errorf("the other boot: %v", err)
		}
		fmt.Fprint(w, "203.0.113.11")
	}))
	defer both.Close()
	got, err = publicAddresses(context.Background(), path, []string{both.URL}, "192.168.1.20", evenLater)
	if err != nil || !slices.Equal(got.Block, addrs("198.51.100.7", "203.0.113.9", "203.0.113.10", "203.0.113.11")) || !slices.Equal(got.Current, addrs("203.0.113.11")) {
		t.Fatalf("two boots told two addresses: %v, %v", got, err)
	}
	// The lock is a file beside the kept one, and is the user's alone.
	if fi, err := os.Stat(path + ".lock"); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the lock file: %v, %v", fi, err)
	}
}

// The network a machine is on is named by the address its packets to the
// route leave from, and by nothing where there is no route.
func TestPublicAddrNetwork(t *testing.T) {
	// The address packets to another loopback address leave from is this
	// machine's, not the one they go to.
	if got := publicAddrNetwork("127.0.0.2:53"); got != "127.0.0.1" {
		t.Fatalf("the network on the way to 127.0.0.2: %q", got)
	}
	// An IPv6 address is one no IPv4 packet has a route to.
	if got := publicAddrNetwork("[::1]:53"); got != "" {
		t.Fatalf("the network on the way to no address: %q", got)
	}
}

// A boot that was told the address waits for the kept file's lock, and what
// was written while it waited is in what it blocks and keeps.
func TestPublicAddressesWaitForTheKeptFilesLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "public.json")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	said := "203.0.113.9"
	source := publicSource(t, &said, &asked)
	type answer struct {
		got PublicAddrs
		err error
	}
	done := make(chan answer, 1)
	go func() {
		got, err := publicAddresses(context.Background(), path, []string{source}, "192.168.1.20", now)
		done <- answer{got, err}
	}()
	for end := time.Now().Add(10 * time.Second); asked.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the source was not asked while another held the lock")
		}
	}
	select {
	case a := <-done:
		t.Fatalf("a boot did not wait for the lock another holds: %v, %v", a.got, a.err)
	case <-time.After(300 * time.Millisecond):
	}
	// The holder writes what it was told, and lets go.
	b, err := json.Marshal(publicAddrFile{Asked: now, Network: "192.168.1.20", Current: addrs("198.51.100.7"), Addrs: addrs("198.51.100.7")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-done:
		if a.err != nil || !slices.Equal(a.got.Block, addrs("198.51.100.7", "203.0.113.9")) || !slices.Equal(a.got.Current, addrs("203.0.113.9")) {
			t.Fatalf("the boot that waited: %v, %v", a.got, a.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the boot that waited did not end once the lock was let go")
	}
	if kept := publicAddrRead(path); !slices.Equal(kept.Addrs, addrs("198.51.100.7", "203.0.113.9")) {
		t.Fatalf("kept after both: %v", kept.Addrs)
	}
}

// Boots told different addresses at the same moment each keep theirs: the
// lock is held from the read to the write, so none writes over another.
func TestPublicAddressesToldAtOnceAreAllKept(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	// Each boot's source answers only once every boot has asked, so the
	// boots are given long to ask in: a loaded machine starts them slowly.
	old := publicAddrWait
	publicAddrWait = time.Minute
	defer func() { publicAddrWait = old }()
	const boots = publicAddrKept
	for round := range 20 {
		path := filepath.Join(t.TempDir(), "public.json")
		var arrived, ended sync.WaitGroup
		answer := make(chan struct{})
		var sources []*httptest.Server
		for i := range boots {
			said := fmt.Sprintf("203.0.113.%d", i+1)
			var once sync.Once
			arrived.Add(1)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				once.Do(arrived.Done)
				<-answer
				fmt.Fprint(w, said)
			}))
			sources = append(sources, s)
			ended.Add(1)
			go func() {
				defer ended.Done()
				if _, err := publicAddresses(context.Background(), path, []string{s.URL}, "192.168.1.20", now); err != nil {
					t.Errorf("round %d, the boot told %s: %v", round, said, err)
				}
			}()
		}
		all := make(chan struct{})
		go func() { arrived.Wait(); close(all) }()
		select {
		case <-all:
		case <-time.After(30 * time.Second):
			close(answer)
			ended.Wait()
			t.Fatalf("round %d: not every boot had asked its source after 30 s", round)
		}
		close(answer)
		ended.Wait()
		for _, s := range sources {
			s.Close()
		}
		if kept := publicAddrRead(path); len(kept.Addrs) != boots {
			t.Fatalf("round %d: %d boots were each told an address, and %d are kept: %v", round, boots, len(kept.Addrs), kept.Addrs)
		}
	}
}

// The sources are asked over IPv4 and through no proxy: an answer over IPv6
// is no address a box's packets leave from, and a proxy's is the proxy's.
func TestPublicAddressesAreAskedOverIPv4ThroughNoProxy(t *testing.T) {
	tr, ok := publicAddrClient().Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("the sources are asked through a proxy, or by no plain transport: %T", publicAddrClient().Transport)
	}
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := tr.DialContext(ctx, "tcp", l.Addr().String()); err == nil {
		c.Close()
		t.Fatalf("an IPv6 address was dialled: %s", l.Addr())
	}
}

// With no source answering and nothing kept, the address is not known, and
// the error says who was asked. An answer that cannot be a public address is
// no answer, neither is one that sends the question elsewhere, and neither
// is a damaged file.
func TestPublicAddressesUnknown(t *testing.T) {
	var asked atomic.Int32
	for _, said := range []string{"", "10.1.2.3", "192.168.1.1", "100.64.3.4", "169.254.169.254", "2001:db8::1", "ip=127.0.0.1", "hello", "198.51.100.7 198.51.100.8"} {
		body := said
		src := publicSource(t, &body, &asked)
		path := filepath.Join(t.TempDir(), "public.json")
		if err := os.WriteFile(path, []byte(`{"asked":"2026-12-10T12:00:00Z","network":"192.168.1.20","addrs":["10.0.0.1","nonsense`), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := publicAddresses(context.Background(), path, []string{src}, "192.168.1.20", time.Date(2026, 12, 10, 12, 0, 1, 0, time.UTC))
		if err == nil || len(got.Block) != 0 || !strings.Contains(err.Error(), src) || !strings.Contains(err.Error(), "public address is not known") {
			t.Errorf("a source that said %q: %v, %v", said, got, err)
		}
	}
	// An address in an answer that is not a plain 200 is no answer, and
	// neither is one past the first 4 KiB of the answer.
	for name, h := range map[string]http.HandlerFunc{
		"an error status": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "198.51.100.7")
		},
		"a status that is not 200": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNonAuthoritativeInfo)
			fmt.Fprint(w, "198.51.100.7")
		},
		"an address after 4 KiB": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, strings.Repeat(" ", 5<<10)+"198.51.100.7")
		},
	} {
		s := httptest.NewServer(h)
		got, err := publicAddresses(context.Background(), filepath.Join(t.TempDir(), "p.json"), []string{s.URL}, "192.168.1.20", time.Now())
		s.Close()
		if err == nil {
			t.Errorf("a source that answered with %s: %v", name, got)
		}
	}
	// A source that redirects to one that would answer has not answered.
	good := "198.51.100.7"
	to := publicSource(t, &good, &asked)
	redirect := httptest.NewServer(http.RedirectHandler(to, http.StatusFound))
	defer redirect.Close()
	if got, err := publicAddresses(context.Background(), filepath.Join(t.TempDir(), "p.json"), []string{redirect.URL}, "192.168.1.20", time.Now()); err == nil {
		t.Errorf("a source that redirects: %v", got)
	}
	// A source whose certificate this machine does not trust has not
	// answered.
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "198.51.100.7") }))
	defer untrusted.Close()
	if got, err := publicAddresses(context.Background(), filepath.Join(t.TempDir(), "p.json"), []string{untrusted.URL}, "192.168.1.20", time.Now()); err == nil {
		t.Errorf("a source with a certificate nobody signed: %v", got)
	}
	// Kept addresses that cannot be public are dropped, not handed on, a
	// repeat is one, and a list longer than publicAddrKept is its last.
	path := filepath.Join(t.TempDir(), "public.json")
	kept := `{"asked":"2026-12-10T12:00:00Z","network":"192.168.1.20","current":["10.0.0.1","198.51.100.7"],"addrs":["10.0.0.1","198.51.100.7","198.51.100.7"`
	for i := 0; i < publicAddrKept+2; i++ {
		kept += fmt.Sprintf(`,"198.51.100.%d"`, 100+i)
	}
	if err := os.WriteFile(path, []byte(kept+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := publicAddresses(context.Background(), path, nil, "192.168.1.20", time.Date(2026, 12, 10, 12, 0, 1, 0, time.UTC))
	if err != nil || !slices.Equal(got.Current, addrs("198.51.100.7")) || len(got.Block) != publicAddrKept || slices.Contains(got.Block, netip.MustParseAddr("10.0.0.1")) ||
		got.Block[publicAddrKept-2] != netip.MustParseAddr(fmt.Sprintf("198.51.100.%d", 100+publicAddrKept+1)) || got.Block[publicAddrKept-1] != netip.MustParseAddr("198.51.100.7") {
		t.Fatalf("kept: %v, %v", got, err)
	}
	// What the sources said last is blocked, whatever the file's list of
	// addresses says: none, an empty one, one that cannot be read.
	for _, list := range []string{``, `,"addrs":[]`, `,"addrs":["nonsense"]`, `,"addrs":["198.51.100.9"]`} {
		if err := os.WriteFile(path, []byte(`{"asked":"2026-12-10T12:00:00Z","network":"192.168.1.20","current":["198.51.100.7"]`+list+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := publicAddresses(context.Background(), path, nil, "192.168.1.20", time.Date(2026, 12, 10, 12, 0, 1, 0, time.UTC))
		if err != nil || !slices.Contains(got.Block, netip.MustParseAddr("198.51.100.7")) {
			t.Fatalf("a kept file with the list %q: %v, %v", list, got, err)
		}
	}
	// A kept file that does not say what the sources said is no answer.
	if err := os.WriteFile(path, []byte(`{"asked":"2026-12-10T12:00:00Z","network":"192.168.1.20","addrs":["198.51.100.7"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := publicAddresses(context.Background(), path, nil, "192.168.1.20", time.Date(2026, 12, 10, 12, 0, 1, 0, time.UTC)); err == nil {
		t.Fatalf("a kept file with no current address: %v", got)
	}
}

// A source that never answers holds a boot for publicAddrWait and no longer,
// whatever time its caller gives.
func TestPublicAddressesDoNotWaitForASilentSource(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer s.Close()
	defer close(release)
	old := publicAddrWait
	publicAddrWait = 200 * time.Millisecond
	defer func() { publicAddrWait = old }()
	path := filepath.Join(t.TempDir(), "p.json")
	ended := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := publicAddresses(context.Background(), path, []string{s.URL}, "192.168.1.20", time.Now())
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("an address came from a source that said nothing")
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("waited %v for a silent source that was given 200 ms", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a boot still waits for a silent source, 10 s after it was given 200 ms")
	}
}

// PublicAddresses keeps what it learns in the user's cache directory, names
// the network by the route, and asks the sources it is given: the file is at
// potluck/public-addresses.json there, and what it holds is no answer once
// this machine has no route.
func TestPublicAddressesOfAUsersCacheDirectory(t *testing.T) {
	dir := t.TempDir()
	cache := func() (string, error) { return dir, nil }
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var asked atomic.Int32
	said := "203.0.113.9"
	sources := []string{publicSource(t, &said, &asked)}
	got, err := publicAddressesOf(context.Background(), cache, sources, "127.0.0.2:53", now)
	if err != nil || !slices.Equal(got.Current, addrs("203.0.113.9")) {
		t.Fatalf("asked: %v, %v", got, err)
	}
	var kept publicAddrFile
	b, err := os.ReadFile(filepath.Join(dir, "potluck", "public-addresses.json"))
	if err != nil || json.Unmarshal(b, &kept) != nil || kept.Network != "127.0.0.1" || !slices.Equal(kept.Current, addrs("203.0.113.9")) {
		t.Fatalf("kept in the cache directory: %s, %v", b, err)
	}
	// A minute on, on the same route, the kept answer is used and nobody is
	// asked.
	said = ""
	if got, err := publicAddressesOf(context.Background(), cache, sources, "127.0.0.2:53", now.Add(time.Minute)); err != nil || asked.Load() != 1 || !slices.Equal(got.Block, addrs("203.0.113.9")) {
		t.Fatalf("a minute on: %v, %v, asked %d times", got, err, asked.Load())
	}
	// With no route this machine is on no network, and the kept answer is
	// none.
	if got, err := publicAddressesOf(context.Background(), cache, sources, "[::1]:53", now.Add(time.Minute)); err == nil || asked.Load() != 2 {
		t.Fatalf("with no route: %v, %v, asked %d times", got, err, asked.Load())
	}
	// A user with no cache directory boots no box with a network.
	none := func() (string, error) { return "", errors.New("$HOME is not defined") }
	said = "203.0.113.9"
	if got, err := publicAddressesOf(context.Background(), none, sources, "127.0.0.2:53", now); err == nil || !strings.Contains(err.Error(), "no cache directory") {
		t.Fatalf("with no cache directory: %v, %v", got, err)
	}
}

// The real question is never asked by a test: the default refuses.
func TestPublicAddressesIsNotAskedByTests(t *testing.T) {
	if _, err := publicAddressesReal(context.Background()); err == nil || !strings.Contains(err.Error(), "a test asked") {
		t.Fatalf("err = %v", err)
	}
}

// publicAddressesReal is PublicAddresses as the program has it: TestMain
// replaces the variable (fake_test.go).
var publicAddressesReal = PublicAddresses

// fakePublicAddrs makes this machine's public addresses as, the last of them
// what the sources said last and the others seen before, or unknown (err).
func fakePublicAddrs(t *testing.T, err error, as ...string) {
	t.Helper()
	old := PublicAddresses
	PublicAddresses = func(context.Context) (PublicAddrs, error) {
		return PublicAddrs{Block: addrs(as...), Current: addrs(as[max(len(as)-1, 0):]...)}, err
	}
	t.Cleanup(func() { PublicAddresses = old })
}

var errNoPublic = errors.New("this machine's public address is not known")
