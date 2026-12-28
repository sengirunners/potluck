package vmhost_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/admitd"
	"github.com/sengirunners/potluck/vmhost"
)

// lendingHost is a host of 64 GiB and 16 processors with an admission
// controller: /proc in a directory, a Docker engine in this process.
type lendingHost struct {
	t                                *testing.T
	dir, config, leaseToken, ciToken string
	addr                             string

	mu    sync.Mutex
	boxes string // the engine's container list
	hangs bool
	log   strings.Builder
}

const lendingConfig = `
[listen]
addr = "ADDR"
token_file = "DIR/lease-token"
[leases]
file = "DIR/leases.json"
[docker]
list_wait_s = 1
[readings]
look_every_s = 1
max_age_s = 3
[[guard]]
name = "mem"
close = 80
reopen = 70
[[tenant]]
name = "the CI pool"
token_file = "DIR/ci-token"
max_age_s = 3
[boxes]
share_mem_pct = 50
share_vcpu_pct = 50
gap_mem_mib = 1024
usage_max_age_s = 3
ttl_max_s = 600
retry_s = 1
`

func newLendingHost(t *testing.T) *lendingHost {
	h := &lendingHost{t: t, dir: t.TempDir(), boxes: "[]"}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = l.Addr().String()
	l.Close()
	h.config, h.leaseToken, h.ciToken = filepath.Join(h.dir, "admission.toml"), filepath.Join(h.dir, "lease-token"), filepath.Join(h.dir, "ci-token")
	h.write("lease-token", "lease-secret\n")
	h.write("ci-token", "ci-secret\n")
	h.write("proc/stat", "cpu  1 1 1 1 1 1 1 1\n"+strings.Repeat("cpu0 1 1 1 1 1 1 1 1\n", 16))
	h.write("proc/meminfo", fmt.Sprintf("MemTotal: %d kB\nMemAvailable: %d kB\n", 64<<20, 60<<20))
	h.setConfig(lendingConfig)
	return h
}

// write replaces a file whole, as the controller may be reading it.
func (h *lendingHost) write(name, s string) {
	h.t.Helper()
	path := filepath.Join(h.dir, name)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.WriteFile(path+".new", []byte(s), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		h.t.Fatal(err)
	}
}

func (h *lendingHost) setConfig(s string) {
	h.t.Helper()
	h.write("admission.toml", strings.NewReplacer("ADDR", h.addr, "DIR", h.dir).Replace(s))
}

// RoundTrip is the Docker engine.
func (h *lendingHost) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	body, hangs := h.boxes, h.hangs
	h.mu.Unlock()
	if hangs {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	code := http.StatusOK
	if r.URL.Path != "/containers/json" {
		code, body = http.StatusNotFound, "{}"
	}
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (h *lendingHost) open() (*admitd.Controller, error) {
	root := os.DirFS(h.dir)
	return admitd.OpenOn(admitd.Host{Root: root, Cgroups: root, Engine: &http.Client{Transport: h}}, h.config, func(f string, a ...any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		fmt.Fprintf(&h.log, f+"\n", a...)
	})
}

// serve runs a controller until stop.
func (h *lendingHost) serve(reload <-chan os.Signal) (stop func()) {
	h.t.Helper()
	c, err := h.open()
	if err != nil {
		h.t.Fatal(err)
	}
	l, err := net.Listen("tcp", h.addr)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Serve(ctx, l, reload) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				h.t.Error(err)
			}
		})
	}
	h.t.Cleanup(stop)
	return stop
}

// state is the CI pool saying what it needs, and what it is told.
func (h *lendingHost) state(needMiB int) string {
	h.t.Helper()
	req, _ := http.NewRequest("PUT", "http://"+h.addr+"/statement", strings.NewReader(fmt.Sprintf(
		`{"held": {"memory_mib": 0, "vcpu": 0}, "need": {"memory_mib": %d, "vcpu": 0}, "spare": {"memory_mib": 0, "vcpu": 0},
		"room": {"memory_mib": 60000, "vcpu": 16}, "grow_mib": 0}`, needMiB)))
	req.Header.Set("Authorization", "Bearer ci-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("statement: %s %s", resp.Status, b)
	}
	return string(b)
}

// eventually runs do every 100 ms until it is true.
func eventually(t *testing.T, what string, do func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !do(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never:", what)
		}
	}
}

// The driver's client and the controller, over HTTP, through a box's life
// and everything that goes wrong beside it.
func TestAdmissionClientAndServer(t *testing.T) {
	t.Parallel()
	h := newLendingHost(t)
	hup := make(chan os.Signal, 1)
	stop := h.serve(hup)
	ctx := t.Context()
	cl, err := vmhost.NewAdmissionClient("http://"+h.addr, h.leaseToken, 120)
	if err != nil {
		t.Fatal(err)
	}
	needMiB := 0
	ask := func(run string, memGiB int) (lease, why string) {
		t.Helper()
		h.state(needMiB)
		lease, why, err := cl.Take(ctx, 2, memGiB<<10, "zm:t/"+run)
		if err != nil {
			t.Fatal(err)
		}
		return lease, why
	}
	granted := func(run string, memGiB int) (lease string) {
		t.Helper()
		eventually(t, "a lease for "+run, func() bool { lease, _ = ask(run, memGiB); return lease != "" })
		return lease
	}
	refused := func(run, reason string) {
		t.Helper()
		eventually(t, "refused: "+reason, func() bool {
			lease, why := ask(run, 1)
			if lease != "" { // too early: not refused yet
				_ = cl.Release(ctx, lease)
			}
			return strings.Contains(why, reason)
		})
	}
	kept := func(lease string) bool {
		t.Helper()
		ok, until, err := cl.Renew(ctx, lease)
		if err != nil {
			t.Fatal(err)
		}
		if ok && time.Until(until) < 100*time.Second {
			t.Fatal("renewed until", until)
		}
		return ok
	}

	r1, r2 := granted("r1", 8), granted("r2", 8)
	if again, _ := ask("r1", 8); again != r1 || !kept(r1) || !kept(r2) {
		t.Fatal("r1 again:", again, r1)
	}
	if told := h.state(0); !strings.Contains(told, `"held":{"memory_mib":16384,"vcpu":4}`) {
		t.Fatal("the pool is told", told)
	}

	// The pool needs room: the newest lease ends, and nothing new starts.
	needMiB = 39 << 10 // one box of the two too much
	eventually(t, "r2 wanted back", func() bool { h.state(needMiB); return !kept(r2) })
	if !kept(r1) {
		t.Fatal("r1 went too")
	}
	refused("r3", "the CI pool needs this host's room now")
	if err := cl.Release(ctx, r2); err != nil {
		t.Fatal(err)
	}
	if err := cl.Release(ctx, r2); err != nil {
		t.Fatal("released twice:", err)
	}
	needMiB = 0
	r3 := granted("r3", 8)

	// The pool goes silent for longer than its max_age_s.
	time.Sleep(3100 * time.Millisecond)
	if lease, why, err := cl.Take(ctx, 1, 1024, "zm:t/r4"); err != nil || !strings.Contains(why, "the CI pool has not said lately") {
		t.Fatal(lease, why, err)
	}
	if !kept(r1) || !kept(r3) {
		t.Fatal("a silent tenant cost a box its lease")
	}

	// Another token gets no answer about room, and no lease.
	h.write("wrong", "ci-secret")
	other, err := vmhost.NewAdmissionClient("http://"+h.addr, filepath.Join(h.dir, "wrong"), 120)
	if err != nil {
		t.Fatal(err)
	}
	if lease, why, err := other.Take(ctx, 1, 1024, "zm:t/r5"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatal(lease, why, err)
	}
	if ok, _, err := other.Renew(ctx, r1); ok || err == nil {
		t.Fatal("renewed with another token:", err)
	}

	// A config that does not load: the last good one goes on.
	h.setConfig(strings.Replace(lendingConfig, "retry_s = 1", "retry_s = soon", 1))
	hup <- os.Interrupt
	refused("r4", "config does not load")
	if !kept(r1) {
		t.Fatal("a bad config cost a box its lease")
	}
	h.setConfig(lendingConfig) // noticed without a signal
	granted("r4", 1)

	// The engine hangs: renewals go on, grants stop once the listing is old.
	h.mu.Lock()
	h.hangs = true
	h.mu.Unlock()
	refused("r5", "cannot list its boxes now")
	for range 15 {
		if !kept(r1) || !kept(r3) {
			t.Fatal("a hung engine cost a box its lease")
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.mu.Lock()
	h.hangs = false
	h.mu.Unlock()
	granted("r5", 1)

	// One controller at a time; the next one has the leases.
	if _, err := h.open(); err == nil || !strings.Contains(err.Error(), "another admission controller") {
		t.Fatal("a second controller:", err)
	}
	stop()
	if _, _, err := cl.Renew(ctx, r1); err == nil {
		t.Fatal("renewed with no controller")
	}
	h.serve(nil)
	if !kept(r1) || !kept(r3) {
		t.Fatal("the leases went with the controller")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if log := h.log.String(); strings.Contains(log, "secret") || !strings.Contains(log, "is wanted back: the CI pool needs") {
		t.Fatal(log)
	}
}

// Without a lease token the driver reaches the controller by an address or as
// localhost.
func TestAdmissionWithoutAToken(t *testing.T) {
	t.Parallel()
	h := newLendingHost(t)
	h.setConfig(strings.Replace(lendingConfig, "token_file = \"DIR/lease-token\"\n", "", 1))
	h.serve(nil)
	_, port, _ := net.SplitHostPort(h.addr)
	for _, url := range []string{"http://127.0.0.1:" + port, "http://localhost:" + port + "/"} {
		cl, err := vmhost.NewAdmissionClient(url, "", 120)
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "a lease from "+url, func() bool {
			h.state(0)
			lease, _, err := cl.Take(t.Context(), 1, 1024, "zm:t/r1")
			if err != nil {
				t.Fatal(url, err)
			}
			return lease != ""
		})
	}
}
