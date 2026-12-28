package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/admitd"
)

// syncBuffer is an output two goroutines may use.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type emptyEngine struct{}

func (emptyEngine) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("[]")), Request: r}, nil
}

const admissionConfig = `
[listen]
addr = "ADDR"
token_file = "DIR/lease-token"
[leases]
file = "DIR/leases.json"
[docker]
list_wait_s = 1
[readings]
look_every_s = 60
max_age_s = 90
[[guard]]
name = "mem"
close = 80
reopen = 70
[boxes]
share_mem_pct = 50
share_vcpu_pct = 50
usage_max_age_s = 90
ttl_max_s = 600
retry_s = 7
`

// admissionFixture is a host of 64 GiB and 16 processors in a directory.
type admissionFixture struct {
	t                 *testing.T
	dir, config, addr string
}

func newAdmissionFixture(t *testing.T) admissionFixture {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := admissionFixture{t: t, dir: t.TempDir(), addr: l.Addr().String()}
	l.Close()
	f.config = filepath.Join(f.dir, "admission.toml")
	f.write("lease-token", "lease-secret\n")
	f.write("proc/stat", "cpu  1 1 1 1 1 1 1 1\n"+strings.Repeat("cpu0 1 1 1 1 1 1 1 1\n", 16))
	f.write("proc/meminfo", "MemTotal: 67108864 kB\nMemAvailable: 62914560 kB\n")
	f.write("admission.toml", admissionConfig)
	old := admissionHost
	t.Cleanup(func() { admissionHost = old })
	admissionHost = func() admitd.Host {
		return admitd.Host{Root: os.DirFS(f.dir), Cgroups: os.DirFS(f.dir), Engine: &http.Client{Transport: emptyEngine{}}}
	}
	return f
}

func (f admissionFixture) write(name, s string) {
	f.t.Helper()
	path := filepath.Join(f.dir, name)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.WriteFile(path, []byte(strings.NewReplacer("ADDR", f.addr, "DIR", f.dir).Replace(s)), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f admissionFixture) run(args ...string) (code int, out, errs string) {
	var o, e bytes.Buffer
	code = Run(f.t.Context(), append([]string{"admission"}, args...), strings.NewReader(""), &o, &e)
	return code, o.String(), e.String()
}

// serve starts potluck admission serve and waits until it answers and has
// looked at the host.
func (f admissionFixture) serve() (log *syncBuffer, ended chan int) {
	f.t.Helper()
	log, ended = &syncBuffer{}, make(chan int, 1)
	// What the program does to a command's context on SIGHUP.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	go func() {
		ended <- Run(ctx, []string{"admission", "serve", "--config", f.config}, strings.NewReader(""), io.Discard, log)
	}()
	f.until("serving", func() bool { s, err := f.status(); return err == nil && !s.LookedAt.IsZero() })
	return log, ended
}

func (f admissionFixture) status() (s admitd.Status, err error) {
	code, out, errs := f.run("status", "--config", f.config, "--json")
	if code != 0 {
		return s, os.NewSyscallError(errs, syscall.ECONNREFUSED)
	}
	return s, json.Unmarshal([]byte(out), &s)
}

func (f admissionFixture) until(what string, do func() bool) {
	f.t.Helper()
	for end := time.Now().Add(15 * time.Second); !do(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatal("never:", what)
		}
	}
}

func (f admissionFixture) lease(method, path, body string) (int, string) {
	f.t.Helper()
	req, _ := http.NewRequest(method, "http://"+f.addr+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer lease-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func signalSelf(t *testing.T, s syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), s); err != nil {
		t.Fatal(err)
	}
}

func TestAdmissionServe(t *testing.T) {
	f := newAdmissionFixture(t)
	log, ended := f.serve()
	if code, out := f.lease("POST", "/leases", `{"vcpu": 2, "memory_mib": 4096, "holder": "zm:t/r1", "ttl_s": 300}`); code != http.StatusCreated {
		t.Fatal(code, out)
	}
	if code, out := f.lease("POST", "/leases", `{"vcpu": 2, "memory_mib": 40000, "holder": "zm:t/big", "ttl_s": 300}`); code != http.StatusConflict {
		t.Fatal(code, out)
	}
	if code, _, errs := f.run("serve", "--config", f.config); code == 0 || !strings.Contains(errs, "another admission controller") || strings.Contains(errs, "in effect") {
		t.Fatal("a second controller:", code, errs)
	}
	code, out, errs := f.run("status", "--config", f.config)
	for _, want := range []string{"sha256 ", "looked at ", "hold 4096 MiB, 2 vCPU, may hold 32768 MiB, 8 vCPU", "zm:t/big (40000 MiB, 2 vCPU): ", "mem    open   6.2", "zm:t/r1"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q", want)
		}
	}
	if code != 0 || strings.Contains(out, "secret") || t.Failed() {
		t.Fatal(code, out, errs)
	}

	// SIGHUP reloads. A bad file keeps the last good config, and status finds
	// the controller all the same.
	before, _ := f.status()
	f.write("admission.toml", strings.Replace(admissionConfig, "ttl_max_s = 600", "ttl_max_s = 0", 1))
	signalSelf(t, syscall.SIGHUP)
	f.until("the bad config is said", func() bool { s, _ := f.status(); return strings.Contains(s.Config.Error, "ttl_max_s") })
	if s, _ := f.status(); s.Config.SHA256 != before.Config.SHA256 || len(s.Leases) != 1 {
		t.Fatalf("%+v", s)
	}
	if _, out, _ := f.run("status", "--config", f.config); !strings.Contains(out, "NO NEW LEASES: the config as it is now is not in effect: ") {
		t.Fatal(out)
	}
	f.write("admission.toml", "not TOML")
	if code, _, errs := f.run("status", "--config", f.config); code == 0 || !strings.Contains(errs, "--url does") {
		t.Fatal(code, errs)
	}
	if code, out, errs := f.run("status", "--url", "http://"+f.addr, "--token-file", filepath.Join(f.dir, "lease-token")); code != 0 || !strings.Contains(out, "zm:t/r1") {
		t.Fatal(code, out, errs)
	}
	if code, _, errs := f.run("status", "--url", "http://"+f.addr); code == 0 || !strings.Contains(errs, "401") {
		t.Fatal("no token:", code, errs)
	}
	f.write("admission.toml", strings.Replace(admissionConfig, "retry_s = 7", "retry_s = 8", 1))
	signalSelf(t, syscall.SIGHUP)
	f.until("the good config is in effect", func() bool {
		s, err := f.status()
		return err == nil && s.Config.Error == "" && s.Config.SHA256 != before.Config.SHA256
	})

	signalSelf(t, syscall.SIGTERM)
	if code := <-ended; code != 0 || !strings.Contains(log.String(), "its leases stay") || strings.Contains(log.String(), "secret") {
		t.Fatal(code, log)
	}
	if code, _, errs := f.run("status", "--config", f.config); code == 0 || !strings.Contains(errs, "no admission controller answers") {
		t.Fatal(code, errs)
	}
	_, ended = f.serve()
	if s, err := f.status(); err != nil || len(s.Leases) != 1 || s.Leases[0].Lease != before.Leases[0].Lease {
		t.Fatalf("after a restart: %+v %v", s, err)
	}
	signalSelf(t, syscall.SIGTERM)
	if code := <-ended; code != 0 {
		t.Fatal(code)
	}
}

// A taken address leaves no lock behind and says what is wrong.
func TestAdmissionServeAddressTaken(t *testing.T) {
	f := newAdmissionFixture(t)
	l, err := net.Listen("tcp", f.addr)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if code, _, errs := f.run("serve", "--config", f.config); code == 0 || !strings.Contains(errs, "address already in use") {
			t.Fatal(code, errs)
		}
	}
	l.Close()
}

func TestAdmissionCheck(t *testing.T) {
	f := newAdmissionFixture(t)
	if code, out, errs := f.run("check", "--config", f.config); code != 0 || !strings.HasPrefix(out, "an admission controller can run here with ") {
		t.Fatal(code, out, errs)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "leases.json")); err == nil {
		t.Fatal("check wrote a lease file")
	}
	f.write("lease-token", "")
	f.write("proc/meminfo", "")
	code, out, errs := f.run("check", "--config", f.config)
	if code != 1 || strings.Count(out, "\n") < 2 || !strings.Contains(out, "[listen]: token_file: ") || !strings.Contains(out, "this host's size cannot be read") || errs != "" {
		t.Fatal(code, out, errs)
	}
	if code, out, errs := f.run("check", "--config", f.config, "--file-only"); code != 0 || !strings.Contains(out, "is a valid config") {
		t.Fatal(code, out, errs)
	}
	f.write("admission.toml", strings.NewReplacer("ttl_max_s = 600", "ttl_max_s = 0", "close = 80", "close = 60").Replace(admissionConfig))
	for _, more := range [][]string{nil, {"--file-only"}} {
		if code, out, errs := f.run(append([]string{"check", "--config", f.config}, more...)...); code != 1 || strings.Count(out, "\n") != 2 || errs != "" {
			t.Fatal(code, out, errs)
		}
	}
	code, out, _ = f.run("check", "--config", f.config, "--json")
	var got struct {
		OK       bool
		Problems []string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 1 || got.OK || len(got.Problems) != 2 {
		t.Fatal(code, out, err)
	}
}

func TestAdmissionSimulate(t *testing.T) {
	f := newAdmissionFixture(t)
	const config = "../admitd/testdata/uplink.toml"
	if code, out, errs := f.run("simulate", "--config", config, "--scenario", "../admitd/testdata/uplink.jsonl"); code != 0 || strings.Count(out, "\n") != 15 || errs != "" {
		t.Fatal(code, out, errs)
	}
	f.write("scenario", `{"host": {"memory_mib": 131072, "vcpu": 32}} {"look": true, "expect": {"cooldown_s": 3}}`)
	if code, out, errs := f.run("simulate", "--config", config, "--scenario", filepath.Join(f.dir, "scenario")); code != 1 || !strings.Contains(out, `"expected":{"cooldown_s":3}`) || !strings.Contains(errs, "1 of its steps") {
		t.Fatal(code, out, errs)
	}
}

func TestAdmissionStatusSaysAPause(t *testing.T) {
	var out bytes.Buffer
	a := &app{host: Host{Prefix: "potluck", Stdout: &out}}
	now := time.Now()
	a.sayAdmission(admitd.Status{At: now, Tenants: []admitd.TenantStatus{{Name: "the pool", Pause: "40 machines are starting", PausedSince: now.Add(-time.Hour)}}})
	if !strings.Contains(out.String(), "1h0m0s ago: 40 machines are starting") {
		t.Fatal(out.String())
	}
}
