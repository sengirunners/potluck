package runtarget_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/cli"
	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/conformance/refdriver"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/server"
	"github.com/sengirunners/potluck/kit/tailnet"
	"github.com/sengirunners/potluck/kit/tailnet/tailnettest"
	"github.com/sengirunners/potluck/kit/teamlink"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/wiring"
)

// joinedPool is the path of zm -P pool sandbox create --on box@factory: the
// command speaks to its own machine's daemon (laptop), which forwards over a
// loopback tailnet to the pool's (mini), whose target another machine
// (factory, behind a fake relay) lends. Nothing leaves 127.0.0.1.
type joinedPool struct {
	t      *testing.T
	home   *runtarget.Service // the pool's own
	link   *teamlink.Service  // the joined machine's proxy
	dir    string             // the lending machine's driver's (counting)
	member http.Handler       // the joined machine's socket
	cfg    *config.Config

	mu    sync.Mutex
	calls []string // what the command asked its daemon of acquires
}

const factory = "c4m16@factory"

func tailDaemon(t *testing.T, tn *tailnettest.Net, machine string, id tailnettest.Identity) (*server.Daemon, *config.Config, *client.Client) {
	t.Helper()
	home, err := os.MkdirTemp("", "zm")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFrom(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Human, cfg.Machine = machine+"-human", machine
	ctx, cancel := context.WithCancel(context.Background())
	dm, err := server.New(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), wiring.Compute)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	for _, m := range dm.Modules() {
		if s, ok := m.(*tailnet.Service); ok {
			s.NewNode = tn.NodeFunc(id)
		}
	}
	done := make(chan error, 1)
	go func() { done <- dm.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Errorf("daemon %s did not stop", machine)
		}
		os.RemoveAll(home)
	})
	if err := client.NewUnix(cfg.SocketPath()).WaitReady(ctx, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	c := client.WithHandler(dm.SocketHandler())
	if st, err := c.TailnetUp(ctx, api.TailnetUpRequest{}); err != nil || !st.Running {
		t.Fatalf("%s: tailnet up: %+v %v", machine, st, err)
	}
	return dm, cfg, c
}

func newJoinedPool(t *testing.T) *joinedPool {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	tn := tailnettest.New()
	ad, _, a := tailDaemon(t, tn, "mini", tailnettest.Identity{NodeID: "nMINI", NodeKey: "nodekey:mini", Login: "judy@example.com", Host: "mini"})
	md, cfg, m := tailDaemon(t, tn, "laptop", tailnettest.Identity{NodeID: "nLAPTOP", NodeKey: "nodekey:laptop", Login: "ana@example.com", Host: "laptop"})
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	p := &joinedPool{t: t, dir: dir, member: md.SocketHandler(), cfg: cfg}
	state := filepath.Join(dir, "state")
	drv, err := refdriver.Install(dir, state, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refdriver.KillAll(state) })
	wrap := filepath.Join(dir, "zm-run-counting")
	// The reference driver leases an hour at most; the command asks for two.
	script := "#!/bin/sh\nin=$(sed 's/\"ttl_s\":7200/\"ttl_s\":3600/')\ncase $in in\n" +
		`*'"verb":"describe"'*) printf %s "$in" | '` + drv + `' | sed 's/"ttl_max_s":3600/"ttl_max_s":14400/' ;;` + "\n" + strings.NewReplacer("DIR", "'"+dir+"'", "REF", "'"+drv+"'").Replace(counting) +
		"\n*) printf %s \"$in\" | exec '" + drv + "' ;;\nesac\n"
	if err := os.WriteFile(wrap, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, x := range ad.Modules() {
		if s, ok := x.(*runtarget.Service); ok {
			p.home = s
			s.SetLookPath(func(string) (string, error) { return wrap, nil })
			s.SetAcquireLimit(30 * time.Second)
		}
	}
	for _, x := range md.Modules() {
		if s, ok := x.(*teamlink.Service); ok {
			p.link = s
		}
	}
	pr, err := a.CreateProject(ctx, api.NewProjectRequest{Slug: "pool"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ProjectTeam(ctx, "pool"); err != nil {
		t.Fatal(err)
	}
	if _, err := computeclient.BindRunTarget(ctx, a, computeapi.BindRunTargetRequest{Host: true, Share: []string{pr.ID}, Target: computeapi.RunTarget{
		Name: "c4m16", Driver: "ref", Kind: "box", Isolation: "ephemeral", Images: []string{refPin}}}); err != nil {
		t.Fatal(err)
	}
	var ads []computeapi.RunTargetAdvert
	for by := time.Now().Add(20 * time.Second); len(ads) != 1; time.Sleep(20 * time.Millisecond) {
		if ads = p.home.HostAdverts(ctx, pr.ID); time.Now().After(by) {
			t.Fatalf("adverts: %+v", ads)
		}
	}
	p.home.FakeHost(pr.ID, "factory", ads, func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		res, err := p.home.HostCall(ctx, pr.ID, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	})
	inv, err := a.Invite(ctx, api.InviteRequest{Project: "pool", As: "ana", Role: api.RoleMember})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Join(ctx, api.JoinRequest{Code: inv.Code}); err != nil {
		t.Fatal(err)
	}
	return p
}

// client is the command's client of its own machine's daemon; lose, when set,
// drops a POST's reply.
func (p *joinedPool) client(lose bool) *client.Client {
	c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if strings.Contains(q.URL.Path, "/acquire") {
			p.mu.Lock()
			p.calls = append(p.calls, q.Method)
			p.mu.Unlock()
			if lose && q.Method == http.MethodPost {
				p.member.ServeHTTP(httptest.NewRecorder(), q)
				lostReply(w)
				return
			}
		}
		p.member.ServeHTTP(w, q)
	}))
	c.Project, c.ProjectFrom = "pool", "flag"
	return c
}

func (p *joinedPool) asked(method string) (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range p.calls {
		if m == method {
			n++
		}
	}
	return n
}

func (p *joinedPool) set(name, v string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, name), []byte(v), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *joinedPool) creates() int {
	b, _ := os.ReadFile(filepath.Join(p.dir, "calls"))
	return strings.Count(string(b), "acquire")
}

// zm runs the command line zm -P pool sandbox <args>.
func (p *joinedPool) zm(ctx context.Context, lose bool, args ...string) (out, errs string, err error) {
	var o, e bytes.Buffer
	pool := ""
	root := &cobra.Command{Use: "zm", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().StringVarP(&pool, "project", "P", "", "")
	root.AddCommand(cli.Commands(cli.Host{Prefix: "zm", Stdout: &o, Stderr: &e, Pool: func() string { return pool }, JSON: func() bool { return true },
		Client: func() (*client.Client, *config.Config, error) {
			c := p.client(lose)
			c.Project, c.ProjectFrom = pool, "flag"
			return c, p.cfg, nil
		}})...)
	root.SetArgs(append([]string{"-P", "pool", "sandbox"}, args...))
	root.SetOut(&o)
	root.SetErr(&e)
	err = root.ExecuteContext(ctx)
	return o.String(), e.String(), err
}

// createArgs is the scheduler's command with --detached.
func createArgs(wait string) []string {
	return []string{"create", "--on", factory, "--ttl", "2h", "--wait", wait, "--request-id", "job-1", "--detached"}
}

// TestJoinedRoutes: every route a detached create and its follow-up use is
// forwarded, each row registered once.
func TestJoinedRoutes(t *testing.T) {
	s := teamlink.New(&core.Deps{Config: &config.Config{Machine: "laptop"}})
	s.RegisterRoutes("runtarget", runtarget.RelayRoutes()...)
	for _, q := range [][2]string{{"GET", ""}, {"POST", "/acquires"}, {"GET", "/acquires/k"}, {"POST", "/acquires/k/cancel"}, {"GET", "/handles/h"}} {
		if !s.Proxies(q[0], "/v0/run_targets/"+factory+q[1]) {
			t.Errorf("%s %s is not forwarded", q[0], q[1])
		}
	}
	if err := s.CheckRoutes(); err != nil {
		t.Error(err)
	}
}

// TestJoinedSlowGrant: from a joined machine, a start slower than the
// acknowledgement, its reply delivered or lost: one POST, one acquire at the
// lending machine's driver, and the box.
func TestJoinedSlowGrant(t *testing.T) {
	for _, lose := range []bool{false, true} {
		p := newJoinedPool(t)
		p.home.SetDetachedWaits(300*time.Millisecond, 20*time.Second)
		p.set("slow", "3")
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		out, errs, err := p.zm(ctx, lose, createArgs("90m")...)
		var h computeapi.RunTargetHandle
		_ = json.Unmarshal([]byte(out), &h)
		if err != nil || h.State != "ready" || !strings.HasPrefix(h.Handle, "box:"+factory+"/") {
			t.Errorf("lose %t: %v\n%s%s", lose, err, out, errs)
		}
		if p.asked("POST") != 1 || p.asked("GET") == 0 || p.creates() != 1 {
			t.Errorf("lose %t: %d POSTs, %d GETs, %d driver acquires", lose, p.asked("POST"), p.asked("GET"), p.creates())
		}
		out, errs, err = p.zm(ctx, false, "request", "job-1", "--on", factory)
		if err != nil || !strings.Contains(out, `"outcome": "ready"`) && !strings.Contains(out, `"outcome":"ready"`) {
			t.Errorf("request: %v\n%s%s", err, out, errs)
		}
		// The same caller only: this machine's own address is another one.
		other := p.client(false)
		other.As = "machine:laptop"
		if got, err := computeclient.RunTargetAcquireProgress(ctx, other, factory, "job-1", ""); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("as another caller: %+v %v", got, err)
		}
		if got, err := computeclient.CancelRunTargetAcquire(ctx, p.client(false), factory, "job-1", ""); err != nil || got.Cancelled || got.Handle != h.Handle {
			t.Errorf("cancel once made: %+v %v", got, err)
		}
		if p.creates() != 1 {
			t.Errorf("%d driver acquires at the end", p.creates())
		}
	}
}

// TestJoinedWait: zm sandbox create --wait 90m from a joined machine: full,
// then queued past the limit, then granted.
func TestJoinedWait(t *testing.T) {
	p := newJoinedPool(t)
	p.home.SetDetachedWaits(300*time.Millisecond, time.Second)
	p.set("full", "5")
	type res struct {
		out, errs string
		err       error
	}
	done := make(chan res, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	go func() {
		out, errs, err := p.zm(ctx, false, createArgs("90m")...)
		done <- res{out, errs, err}
	}()
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("never: " + what)
			}
		}
	}
	until("the first ask refused", func() bool { return p.creates() == 1 })
	time.Sleep(time.Second)
	_ = os.Remove(filepath.Join(p.dir, "full")) // room again, and another caller takes the queue
	p.set("slow", "8")
	other := p.client(false)
	other.As = "machine:laptop"
	first := make(chan error, 1)
	go func() {
		_, err := computeclient.AcquireRunTarget(ctx, other, factory, computeapi.AcquireRunTargetRequest{RequestID: "other", TTLS: 600})
		first <- err
	}()
	until("the other's acquire", func() bool { return p.creates() == 2 })
	p.set("slow", "0") // for the next
	got := <-done
	if err := <-first; err != nil {
		t.Error(err)
	}
	if got.err != nil || !strings.Contains(got.out, "box:"+factory+"/") || !strings.Contains(got.errs, "no room") || !strings.Contains(got.errs, "busy starting") {
		t.Errorf("%v\n%s%s", got.err, got.out, got.errs)
	}
	if p.creates() != 3 { // full, the other's, and the one that made it
		t.Errorf("%d driver acquires", p.creates())
	}
	t.Logf("%s", got.errs)
}

// TestJoinedBusyQueue: the command from a joined machine, its target kept
// busy by three other callers for longer than an ask may queue: its box, by
// one driver acquire, over more than one ask.
func TestJoinedBusyQueue(t *testing.T) {
	p := newJoinedPool(t)
	p.home.SetDetachedWaits(300*time.Millisecond, 5*time.Second)
	p.set("slow", "3")
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	busy, stop := context.WithCancel(ctx)
	defer stop()
	for i := range 3 {
		other := client.WithHandler(p.member) // not p.client: its POSTs are not the command's
		other.Project, other.ProjectFrom, other.As = "pool", "flag", "machine:laptop"
		go func() {
			for k := 0; busy.Err() == nil; k++ {
				if _, err := computeclient.AcquireRunTarget(busy, other, factory, computeapi.AcquireRunTargetRequest{RequestID: fmt.Sprintf("o%d-%d", i, k), TTLS: 600}); err != nil {
					time.Sleep(50 * time.Millisecond)
				}
			}
		}()
	}
	for end := time.Now().Add(20 * time.Second); p.creates() < 2; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never busy")
		}
	}
	out, errs, err := p.zm(ctx, false, createArgs("90m")...)
	b, _ := os.ReadFile(filepath.Join(p.dir, "ids"))
	n := strings.Count(string(b), "job-1")
	if err != nil || !strings.Contains(out, "box:"+factory+"/") || n != 1 || p.asked("POST") < 2 {
		t.Errorf("%v: %d POSTs, %d driver acquires of it\n%s%s", err, p.asked("POST"), n, out, errs)
	}
	t.Logf("%d POSTs, %d GETs; %s\n%s", p.asked("POST"), p.asked("GET"), errs, b)
}
